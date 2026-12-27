package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// ToolbeltSweep counts the records one SweepToolbelt pass deleted.
type ToolbeltSweep struct {
	Tokens, Replays, Files int
}

// Every other write waits for the sweep's, a delivery's included, so one
// transaction of it deletes at most sweepPiece records, or as many as it can
// in sweepHold on a host so busy that those would take seconds (#1719).
const (
	sweepPiece = 50
	sweepHold  = 250 * time.Millisecond
)

// SweepToolbelt deletes toolbelt records nothing can use any more, at most
// limit of each kind per pass:
//
//   - an execution token revoked or expired more than grace ago, with its ID
//     and per-execution index rows. A deleted token is unknown, which every
//     check refuses as it refused the revoked or expired one.
//   - a call's replay record older than grace whose execution has finished
//     (or no longer exists). Only that execution's tokens can replay it, and
//     they are revoked when it finishes. Replay records written before they
//     named their execution are kept.
//   - a record of a file an execution holds (PutFile, or an operation's
//     file result), older than grace, once its execution has finished. The
//     file's content, which the record kept from collection, is collected
//     after ArtifactGrace once no attempt references it and no execution
//     still holds it (Scheduler.CollectArtifacts).
//
// The token, replay and file namespaces then hold the live executions' records and
// those within grace, not every call ever made.
//
// It looks for them without the writer, a sixteenth of a kind at a time. The
// transactions that delete them read only those it chose, and decide again,
// so a record that came back into use in between is kept. It gives way
// before each piece (ToolbeltOptions.Pause); one that stops part-way has
// deleted whole records, and the next pass goes on from there.
func (t *Toolbelt) SweepToolbelt(ctx context.Context, grace time.Duration, limit int) (result ToolbeltSweep, err error) {
	if grace < 0 || limit < 1 || limit > 1000 {
		return result, storage.ErrInvalid
	}
	cutoff := t.now().Add(-grace)
	for _, kind := range []struct {
		namespace string
		dead      deadRecord
		deleted   *int
	}{
		{tokenNamespace, deadToken, &result.Tokens},
		{requestNamespace, deadReplay, &result.Replays},
		{fileNamespace, deadFile, &result.Files},
	} {
		keys, err := t.findDead(ctx, kind.namespace, kind.dead, cutoff, limit)
		if err != nil {
			return result, err
		}
		for len(keys) > 0 {
			if err = t.pause(ctx); err != nil {
				return result, err
			}
			done, deleted, err := t.deleteDead(ctx, kind.namespace, kind.dead, cutoff, keys)
			if err != nil {
				return result, err
			}
			keys = keys[done:]
			*kind.deleted += deleted
		}
	}
	return result, nil
}

// findDead is the keys of up to limit records of namespace that are dead.
func (t *Toolbelt) findDead(ctx context.Context, namespace string, dead deadRecord, cutoff time.Time, limit int) (keys []string, err error) {
	for _, prefix := range "0123456789abcdef" { // every key is a hex digest
		if err = t.pause(ctx); err != nil {
			return nil, err
		}
		var found []string
		if err = storage.View(ctx, t.store, t.now(), func(tx storage.Tx) error {
			found = nil
			rows, err := tx.List(namespace, string(prefix))
			if err != nil {
				return err
			}
			finished := finishedInTx(tx)
			for _, row := range rows {
				if len(keys)+len(found) >= limit {
					break
				}
				gone, _, err := dead(row.Value, cutoff, finished)
				if err != nil {
					return err
				}
				if gone {
					found = append(found, row.Key)
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
		if keys = append(keys, found...); len(keys) >= limit {
			break
		}
	}
	return keys, nil
}

// deleteDead deletes, in one transaction, those of the next piece of keys
// whose records are still dead, each with its index rows. done is how many
// keys it got through, at least one of any.
func (t *Toolbelt) deleteDead(ctx context.Context, namespace string, dead deadRecord, cutoff time.Time, keys []string) (done, deleted int, err error) {
	err = t.store.Transact(ctx, storage.Guard{Now: t.now()}, func(tx storage.Tx) error {
		done, deleted = 0, 0
		began := t.now()
		finished := finishedInTx(tx)
		for _, key := range keys[:min(len(keys), sweepPiece)] {
			if done > 0 && t.now().Sub(began) >= sweepHold {
				break
			}
			done++
			value, err := tx.Get(namespace, key)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			gone, index, err := dead(value, cutoff, finished)
			if err != nil {
				return err
			}
			if !gone {
				continue
			}
			if namespace == fileNamespace {
				if err = leaveFileInTx(tx, value, t.now()); err != nil {
					return err
				}
			}
			for _, row := range append(index, recordKey{namespace, key}) {
				if err = tx.Delete(row.namespace, row.key); err != nil {
					return err
				}
			}
			deleted++
		}
		return nil
	})
	return done, deleted, err
}

type recordKey struct{ namespace, key string }

// deadRecord reports whether nothing can use a record of its kind any more,
// and the index rows to delete with it. finished reports whether an execution
// has finished or no longer exists.
type deadRecord func(value []byte, cutoff time.Time, finished func(domain.ID) (bool, error)) (dead bool, index []recordKey, err error)

func deadToken(value []byte, cutoff time.Time, _ func(domain.ID) (bool, error)) (bool, []recordKey, error) {
	var record tokenRecord
	if err := json.Unmarshal(value, &record); err != nil {
		return false, nil, err
	}
	revoked := record.Revoked && record.RevokedAt.Before(cutoff)
	expired := !record.Authority.ExpiresAt.IsZero() && record.Authority.ExpiresAt.Before(cutoff)
	if !revoked && !expired {
		return false, nil, nil
	}
	if record.TokenID == "" {
		return true, nil, nil
	}
	return true, []recordKey{
		{tokenIDNamespace, record.TokenID},
		{tokenNamespace + ".execution", identity(string(record.Authority.ExecutionID)) + "/" + record.TokenID},
	}, nil
}

func deadReplay(value []byte, cutoff time.Time, finished func(domain.ID) (bool, error)) (bool, []recordKey, error) {
	var replay toolbeltReplay
	if err := json.Unmarshal(value, &replay); err != nil {
		return false, nil, err
	}
	if replay.Execution == "" || !replay.At.Before(cutoff) {
		return false, nil, nil
	}
	dead, err := finished(replay.Execution)
	return dead, nil, err
}

func deadFile(value []byte, cutoff time.Time, finished func(domain.ID) (bool, error)) (bool, []recordKey, error) {
	var held toolbeltFile
	if err := json.Unmarshal(value, &held); err != nil {
		return false, nil, err
	}
	if !held.At.Before(cutoff) {
		return false, nil, nil
	}
	dead, err := finished(held.Execution)
	return dead, []recordKey{
		{fileNamespace + ".content", contentKey(held.Execution, held.File)},
		{fileRefNamespace, fileRefKey(held.File.ID, held.Execution)},
	}, err
}

// finishedInTx is a deadRecord's finished as tx sees it, which reads each
// execution once.
func finishedInTx(tx storage.Tx) func(domain.ID) (bool, error) {
	seen := map[domain.ID]bool{}
	return func(id domain.ID) (bool, error) {
		done, ok := seen[id]
		if ok {
			return done, nil
		}
		x, err := tx.Execution(id)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return false, err
		}
		done = err != nil || x.State.Terminal()
		seen[id] = done
		return done, nil
	}
}

// pause gives way between two pieces of the sweep (ToolbeltOptions.Pause).
func (t *Toolbelt) pause(ctx context.Context) error {
	if t.options.Pause == nil {
		return ctx.Err()
	}
	return t.options.Pause(ctx)
}

// leaveFileInTx records whose the content of a swept file record was
// (leaveContentInTx).
func leaveFileInTx(tx storage.Tx, value []byte, now time.Time) error {
	var held toolbeltFile
	if err := json.Unmarshal(value, &held); err != nil {
		return err
	}
	x, err := tx.Execution(held.Execution)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return leaveContentInTx(tx, x.WorkID, held.File.Ref(), now)
}
