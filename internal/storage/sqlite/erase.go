package sqlite

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
	modernsqlite "modernc.org/sqlite"
)

// EraseEvent implements storage.Tx.
func (t *transaction) EraseEvent(id domain.ID, by domain.Erasure) error {
	a, err := t.Event(id)
	if err != nil {
		return err
	}
	if !storage.ValidErasure(by) || !a.Routed {
		return storage.ErrInvalid
	}
	if a.Erased != nil {
		return nil
	}
	b, err := encode(storage.ErasedEvent(a, by))
	if err != nil {
		return err
	}
	table := "events"
	if a.Retired {
		table = "event_tombstones"
	}
	_, err = t.exec("UPDATE "+table+" SET record=? WHERE id=?", b, id)
	return err
}

// endedWork is the Work named, refused unless it has ended and by can mark it.
func (t *transaction) endedWork(id domain.ID, by domain.Erasure) (domain.Work, error) {
	w, err := t.Work(id)
	if err != nil {
		return w, err
	}
	if !storage.ValidErasure(by) || !w.State.Terminal() {
		return w, storage.ErrInvalid
	}
	return w, nil
}

// EraseWork implements storage.Tx.
func (t *transaction) EraseWork(id domain.ID, by domain.Erasure) error {
	w, err := t.endedWork(id, by)
	if err != nil || w.Erased != nil {
		return err
	}
	b, err := encode(storage.ErasedWork(w, by))
	if err != nil {
		return err
	}
	_, err = t.exec("UPDATE works SET record=? WHERE id=?", b, id)
	return err
}

// EraseExecution implements storage.Tx.
func (t *transaction) EraseExecution(id domain.ID, by domain.Erasure) error {
	x, err := t.Execution(id)
	if err != nil {
		return err
	}
	if _, err = t.endedWork(x.WorkID, by); err != nil || x.Erased != nil {
		return err
	}
	return t.writeExecution(storage.ErasedExecution(x, by), true)
}

// EraseWait implements storage.Tx.
func (t *transaction) EraseWait(id domain.ID, by domain.Erasure) error {
	w, err := t.Wait(id)
	if err != nil {
		return err
	}
	if _, err = t.endedWork(w.WorkID, by); err != nil || w.Erased != nil {
		return err
	}
	b, err := encode(storage.ErasedWait(w, by))
	if err != nil {
		return err
	}
	_, err = t.exec("UPDATE waits SET record=? WHERE id=?", b, id)
	return err
}

// Every connection that writes overwrites what it deletes with zeros
// (secure_delete), so a row changed or deleted leaves nothing in the pages it
// was on. A database an earlier binary wrote can still hold old text in pages
// it moved or freed, so the first Scrub of one rewrites it. scrubbedKey is the
// metadata entry of a database that has been written so since it was made or
// last rewritten.
const scrubbedKey = "secure_delete"

const secureDelete = "secure_delete(1)"

var _ storage.Scrubber = (*Store)(nil)

// scrubWait is how long, in milliseconds, a Scrub waits for a reader of an
// older state. It keeps the writer meanwhile.
const scrubWait = 1000

// rewriteRetry is how long after a rewrite that failed Scrub tries another.
// One holds up every write while it runs and needs room for two copies of the
// database, so on a full disk it isn't tried by every pass over an erasure.
const rewriteRetry = time.Hour

// failedRewrite is the last rewrite that failed since the database was opened.
type failedRewrite struct {
	err error
	at  time.Time
}

// Scrub implements storage.Scrubber. The rows are already overwritten, so what
// is left is the WAL, whose frames hold the pages as they were: it is copied
// into the database and cut to nothing, in the writer's turn.
func (s *Store) Scrub(ctx context.Context) error {
	ctx = storage.WithTransactionName(storage.WithBackground(ctx), "sqlite.Scrub")
	return s.inTurn(ctx, func() (int64, error) {
		var clean int
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM metadata WHERE key=?", scrubbedKey).Scan(&clean); err != nil {
			return 0, mapError(err)
		}
		if clean == 0 {
			if last := s.failedRewrite; last.err != nil && time.Since(last.at) < rewriteRetry {
				return 0, last.err
			}
			if err := s.rebuild(ctx); err != nil {
				if ctx.Err() == nil { // a shutdown says nothing of the next try
					s.failedRewrite = failedRewrite{err, time.Now()}
				}
				return 0, err
			}
			s.failedRewrite = failedRewrite{}
			if _, err := s.db.ExecContext(ctx, "INSERT INTO metadata VALUES (?,'1') ON CONFLICT(key) DO NOTHING", scrubbedKey); err != nil {
				return 0, mapError(err)
			}
		}
		return 0, s.truncateWAL(ctx)
	})
}

// truncateWAL copies the whole WAL into the database and empties the file. A
// reader still on an older state, a backup's or a replicator's, stops it.
func (s *Store) truncateWAL(ctx context.Context) error {
	work := context.WithoutCancel(ctx)
	conn, err := s.checkpoints.db.Conn(work)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(work, fmt.Sprintf("PRAGMA busy_timeout=%d", scrubWait)); err != nil {
		return mapError(err)
	}
	defer conn.ExecContext(work, fmt.Sprintf("PRAGMA busy_timeout=%d", busyTimeout.Milliseconds()))
	var busy, log, copied int
	err = conn.QueryRowContext(work, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &copied)
	var e *modernsqlite.Error
	if errors.As(err, &e) && e.Code()&255 == 5 || err == nil && busy != 0 {
		return fmt.Errorf("sqlite: the write-ahead log is still being read: %w", storage.ErrTransient)
	}
	if err != nil {
		return fmt.Errorf("sqlite: checkpoint: %w", err)
	}
	return nil
}
