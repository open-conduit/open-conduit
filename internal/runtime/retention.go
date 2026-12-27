package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

const retentionNamespace = "core.retention"

// retentionDoneNamespace marks a finished Work all of whose attempts have
// expired. A finished Work can't run again, so later sweeps skip it without
// reading it or its ledger entries, and the sweep's cost stays with the Work
// that still have content to release.
const retentionDoneNamespace = "core.retention.done"

// retentionCountedNamespace marks a finished Work, not yet old enough to
// expire whole, whose attempts beyond kept_executions have all expired. The
// value is that kept_executions: a lower setting makes the sweep read the
// Work again.
const retentionCountedNamespace = "core.retention.counted"

// retentionThroughNamespace holds, for a Work that isn't done, the number of
// the attempt up to which every one has a ledger entry. A sweep reads only
// those after it, so sweeping live Work costs the attempts it keeps and not
// every attempt it ever had.
const retentionThroughNamespace = "core.retention.through"

// retentionPendingNamespace lists the ledger entries whose content is not
// yet fully released, keyed like the ledger, so a sweep reads those and not
// every expiration ever made. retentionIndexKey in retentionIndexNamespace
// records that a ledger written before the list existed has been indexed.
const (
	retentionPendingNamespace = "core.retention.pending"
	retentionIndexNamespace   = "core.retention.index"
	retentionIndexKey         = "pending"
)

// retentionReleasedNamespace holds a claim on each artifact ID whose content
// is being deleted or was deleted recently, keyed by identity of the ID. It
// is committed before the delete, in the transaction that finds no attempt
// keeping the content, and a result naming the ID while it stands doesn't
// attach it (withoutReleased). Serializable transactions order the two, so
// an attempt either holds the ID before the claim, which then leaves it, or
// doesn't come to hold it. A claim is pruned retentionClaimKept after it was
// last made, and a delete still being retried renews it, so the namespace
// follows recent releases rather than every release ever made.
const retentionReleasedNamespace = "core.retention.released"

// Claims are pruned in the order they were made, from a queue: an entry per
// claim keyed by its sequence number, with the next sequence to prune and
// to assign in the cursor namespace. A prune reads from the head and stops
// at the first entry not yet due, so a sweep with nothing due reads the two
// cursors and one entry, however many claims stand. Renewing a claim queues
// a new entry; the old one, whose sequence the claim no longer carries,
// removes nothing when it reaches the head.
const (
	retentionClaimQueueNamespace  = "core.retention.released.queue"
	retentionClaimCursorNamespace = "core.retention.released.cursor"
	retentionClaimHead            = "head"
	retentionClaimTail            = "tail"
)

// retentionClaimKept is how long a claim outlives its delete: long enough
// for a result already on its way when the content went to be refused.
const retentionClaimKept = 7 * 24 * time.Hour

type retentionClaim struct {
	At  time.Time
	Seq uint64
}

// retentionClaimEntry is one claim's place in the queue.
type retentionClaimEntry struct {
	Key string
	At  time.Time
}

func retentionClaimSeq(seq uint64) string { return fmt.Sprintf("%020d", seq) }

// claimCursor reads a queue cursor, zero before the first claim.
func claimCursor(tx storage.Tx, name string) (uint64, error) {
	var n uint64
	if e := getJSON(tx, retentionClaimCursorNamespace, name, &n); e != nil && !errors.Is(e, storage.ErrNotFound) {
		return 0, e
	}
	return n, nil
}

// putClaim claims id at now. A claim less than half its window old stands
// as it is, so a delete retried every sweep queues a bounded number of
// entries and its claim never comes due while the retries continue.
func putClaim(tx storage.Tx, id string, now time.Time) error {
	key := identity(id)
	var current retentionClaim
	e := getJSON(tx, retentionReleasedNamespace, key, &current)
	if e == nil && now.Sub(current.At) < retentionClaimKept/2 {
		return nil
	}
	if e != nil && !errors.Is(e, storage.ErrNotFound) {
		return e
	}
	seq, e := claimCursor(tx, retentionClaimTail)
	if e != nil {
		return e
	}
	at := now.UTC()
	if e = putJSON(tx, retentionClaimQueueNamespace, retentionClaimSeq(seq), retentionClaimEntry{Key: key, At: at}); e != nil {
		return e
	}
	if e = putJSON(tx, retentionClaimCursorNamespace, retentionClaimTail, seq+1); e != nil {
		return e
	}
	return putJSON(tx, retentionReleasedNamespace, key, retentionClaim{At: at, Seq: seq})
}

// retentionDroppedNamespace records, per attempt, the artifact IDs its
// results named that were not attached because their content had been
// released. Run history and telemetry report them, and a repeated result
// is refused the same IDs after the claim has been pruned.
const retentionDroppedNamespace = "core.retention.dropped"

type droppedArtifacts struct {
	ExecutionID domain.ID
	IDs         []string
}

// retentionCursorNamespace keeps the sweep's cursors (retentionCursor), so
// a sweep reads the Work that can have something to expire, not every Work
// ever made.
const (
	retentionCursorNamespace = "core.retention.cursor"
	retentionCursorKey       = "works"
)

// retentionHeldNamespace lists the finished Work a sweep could not settle
// because an attempt's resource hold is uncertain, keyed like the other
// markers. The cursors pass it, and each sweep reads it from this list
// until it settles, so one stuck attempt costs one read a sweep, not a
// re-read of everything after it.
const retentionHeldNamespace = "core.retention.held"

// retentionCursor is where the sweep reads finished Work from. Changed is
// the change cursor (storage.NextChangeCursor) of Work that finished since
// the last sweeps, which a sweep expires by count; Aged is the last
// finished Work, in order of its last change (storage.WorkUpdated), that
// the sweep has expired whole once older than kept_finished_days (nil
// before any). Neither passes finished Work a sweep left unsettled. Kept is
// the kept_executions they were read with.
type retentionCursor struct {
	Changed time.Time
	Aged    *storage.WorkKey
	Kept    int
}

// retentionAgedPage is the most finished Work one read of the aged list
// takes. The first read takes one, and each after it twice as many, so a
// sweep with nothing aged reads one record.
const retentionAgedPage = 256

// retentionCandidates is the Work a sweep looks at, in ID order: the live
// Work and the finished Work changed since cur.Changed (changed), the
// finished Work last changed after cur.Aged and by finishedBefore (aged,
// in that order, at most limit of them), and the held Work (held, by ID).
// Each is read through the store's indexes or by ID, so the sweep's cost
// follows them, not every Work ever made.
func retentionCandidates(tx storage.Tx, cur retentionCursor, finishedBefore time.Time, limit int) (works, changed, aged []domain.Work, held map[domain.ID]bool, err error) {
	if changed, err = storage.LiveOrChanged(tx, storage.WorkQuery{}, cur.Changed); err != nil {
		return nil, nil, nil, nil, err
	}
	rows, err := tx.List(retentionHeldNamespace, "")
	if err != nil {
		return nil, nil, nil, nil, err
	}
	held = make(map[domain.ID]bool, len(rows))
	var heldWorks []domain.Work
	for _, row := range rows {
		var id domain.ID
		if err = json.Unmarshal(row.Value, &id); err != nil {
			return nil, nil, nil, nil, err
		}
		w, err := tx.Work(id)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, nil, nil, err
		}
		held[id] = true
		heldWorks = append(heldWorks, w)
	}
	q := storage.WorkQuery{States: []domain.WorkState{domain.WorkCompleted, domain.WorkFailed, domain.WorkCancelled}, Order: storage.WorkUpdated, After: cur.Aged, Limit: 1}
	// At most limit aged Work a sweep: it can expire no more than that, and
	// the cursor carries on from the last one next sweep.
	for len(aged) < limit {
		q.Limit = min(q.Limit, limit-len(aged))
		page, err := tx.QueryWorks(q)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		for _, w := range page {
			if w.UpdatedAt.After(finishedBefore) {
				page = nil
				break
			}
			aged = append(aged, w)
		}
		if len(page) < q.Limit {
			break
		}
		k := q.Order.Key(page[len(page)-1])
		q.After, q.Limit = &k, min(2*q.Limit, retentionAgedPage)
	}
	seen := map[domain.ID]bool{}
	for _, w := range append(append(slices.Clone(changed), aged...), heldWorks...) {
		if !seen[w.ID] {
			seen[w.ID] = true
			works = append(works, w)
		}
	}
	sort.Slice(works, func(i, j int) bool { return works[i].ID < works[j].ID })
	return works, changed, aged, held, nil
}

// nextAgedCursor is the aged cursor after a sweep read aged after since:
// the last of them before the first it left unsettled. Finished Work does
// not change again, so the cursor needs no lag behind it.
func nextAgedCursor(since *storage.WorkKey, aged []domain.Work, unsettled map[domain.ID]bool) *storage.WorkKey {
	next := since
	for _, w := range aged {
		if unsettled[w.ID] {
			break
		}
		k := storage.WorkUpdated.Key(w)
		next = &k
	}
	return next
}

// hasKey says whether namespace holds key.
func hasKey(tx storage.Tx, namespace, key string) (bool, error) {
	_, err := tx.Get(namespace, key)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// retentionHoldNamespace holds the retention holds, each keyed by its ID
// with its expiry as the value. While one is live the sweep releases no
// content (HoldRetention).
const retentionHoldNamespace = "core.retention.hold"

type retentionHold struct{ Until time.Time }

// HoldRetention commits, or renews, the retention hold id until until, in
// tx. While a hold is live, SweepRetention deletes no artifact content: it
// records expirations as ever and leaves their content pending until no
// hold is live. A backup takes one in its own transaction before it
// snapshots, renews it while it copies and releases it when done. That is
// enough under serializable transactions: a release whose pending list was
// read before the hold committed acts only on expirations committed before
// the hold, and so before the snapshot, which then records those attempts
// as expired and has no need of their content; one read after it sees the
// hold. A hold its holder never releases (it crashed) delays the sweep
// only until until. An empty ID, or a zero until, is ErrInvalid.
func HoldRetention(tx storage.Tx, id string, until time.Time) error {
	if id == "" || until.IsZero() {
		return storage.ErrInvalid
	}
	return putJSON(tx, retentionHoldNamespace, id, retentionHold{Until: until.UTC()})
}

// ReleaseRetention removes the retention hold id, in tx. An absent hold is
// nil.
func ReleaseRetention(tx storage.Tx, id string) error {
	if id == "" {
		return storage.ErrInvalid
	}
	return tx.Delete(retentionHoldNamespace, id)
}

// retentionHeld reports whether a retention hold is live at now, and which
// have lapsed.
func retentionHeld(tx storage.Tx, now time.Time) (held bool, lapsed []string, err error) {
	rows, err := tx.List(retentionHoldNamespace, "")
	if err != nil {
		return false, nil, err
	}
	for _, row := range rows {
		var h retentionHold
		if err = json.Unmarshal(row.Value, &h); err != nil {
			return false, nil, err
		}
		if now.Before(h.Until) {
			held = true
			continue
		}
		lapsed = append(lapsed, row.Key)
	}
	return held, lapsed, nil
}

// dropLapsedHolds removes the holds lapsed names, unless one was renewed
// since.
func (s *Scheduler) dropLapsedHolds(ctx context.Context, lapsed []string) error {
	if len(lapsed) == 0 {
		return nil
	}
	return s.transact(ctx, nil, func(tx storage.Tx) error {
		_, still, err := retentionHeld(tx, s.now())
		if err != nil {
			return err
		}
		for _, id := range still {
			if err = tx.Delete(retentionHoldNamespace, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// indexRetentionPending adds every unreleased ledger entry to the pending
// list, once per store.
func indexRetentionPending(tx storage.Tx) error {
	if _, err := tx.Get(retentionIndexNamespace, retentionIndexKey); err == nil || !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	rows, err := tx.List(retentionNamespace, "")
	if err != nil {
		return err
	}
	for _, row := range rows {
		var r retentionRecord
		if err = json.Unmarshal(row.Value, &r); err != nil {
			return err
		}
		if !r.ArtifactsReleased || !r.Forgotten {
			if err = putJSON(tx, retentionPendingNamespace, row.Key, true); err != nil {
				return err
			}
		}
	}
	return putJSON(tx, retentionIndexNamespace, retentionIndexKey, true)
}

// pendingRetention lists the ledger entries whose content is not yet fully
// released: from the pending list once it is indexed, else from the whole
// ledger.
func pendingRetention(tx storage.Tx) ([]retentionRecord, error) {
	ns := retentionPendingNamespace
	if _, err := tx.Get(retentionIndexNamespace, retentionIndexKey); errors.Is(err, storage.ErrNotFound) {
		ns = retentionNamespace
	} else if err != nil {
		return nil, err
	}
	rows, err := tx.List(ns, "")
	if err != nil {
		return nil, err
	}
	var pending []retentionRecord
	for _, row := range rows {
		var r retentionRecord
		if err = getJSON(tx, retentionNamespace, row.Key, &r); errors.Is(err, storage.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		if !r.ArtifactsReleased || !r.Forgotten {
			pending = append(pending, r)
		}
	}
	return pending, nil
}

// claimRelease commits a claim on whichever of refs no attempt still keeps,
// and returns them for deleting. Content no attempt has ever held is free
// whatever the holds: a hold protects what a backup's snapshot names, and no
// snapshot names it. Content whose every holder has expired is free unless
// a retention hold is live, which reports held. Called again after a failed
// delete, it returns the same refs.
func (s *Scheduler) claimRelease(ctx context.Context, refs []domain.ArtifactRef) (free []domain.ArtifactRef, held bool, err error) {
	return s.claimContent(ctx, refs, true)
}

// claimOrphans is claimRelease for content no attempt holds at all, expired
// or not, and nothing else holds (contentHeldInTx): collection's share,
// leaving the rest to retention.
func (s *Scheduler) claimOrphans(ctx context.Context, refs []domain.ArtifactRef) ([]domain.ArtifactRef, error) {
	free, _, err := s.claimContent(ctx, refs, false)
	return free, err
}

func (s *Scheduler) claimContent(ctx context.Context, refs []domain.ArtifactRef, expiredHolders bool) (free []domain.ArtifactRef, held bool, err error) {
	err = s.transact(ctx, nil, func(tx storage.Tx) error {
		free, held = nil, false
		holdRead, holdLive := false, false
	next:
		for _, ref := range refs {
			holders, e := tx.ArtifactHolders(ref.ID)
			if e != nil {
				return e
			}
			if len(holders) > 0 && !expiredHolders {
				continue
			}
			if !expiredHolders {
				// A file a live execution holds is a reference too, kept
				// until SweepToolbelt drops its record, and so is a
				// Work's saved home.
				kept, e := contentHeldInTx(tx, ref.ID)
				if e != nil {
					return e
				}
				if kept {
					continue
				}
			}
			for _, holder := range holders {
				expired, e := hasKey(tx, retentionNamespace, retentionKey(holder))
				if e != nil {
					return e
				}
				if !expired {
					continue next
				}
			}
			if len(holders) > 0 {
				if !holdRead {
					if holdLive, _, e = retentionHeld(tx, s.now()); e != nil {
						return e
					}
					holdRead = true
				}
				if holdLive {
					held = true
					continue
				}
			}
			if e = putClaim(tx, ref.ID, s.now()); e != nil {
				return e
			}
			free = append(free, ref)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return free, held, nil
}

// deleteClaimed deletes content claimRelease or claimOrphans claimed. A ref
// that doesn't match what is stored deleted nothing, so its claim goes and
// the ID's real content stays attachable.
func (s *Scheduler) deleteClaimed(ctx context.Context, artifacts storage.Artifacts, ref domain.ArtifactRef) error {
	err := artifacts.Delete(ctx, ref)
	if errors.Is(err, storage.ErrInvalid) {
		return errors.Join(err, s.transact(ctx, nil, func(tx storage.Tx) error {
			return tx.Delete(retentionReleasedNamespace, identity(ref.ID))
		}))
	}
	return err
}

// pruneClaims removes the claims older than retentionClaimKept, at most
// limit queue entries a transaction. It carries on until nothing is due, so
// a burst of claims can't outrun the sweeps, and its cost follows what is
// due rather than the claims standing.
func (s *Scheduler) pruneClaims(ctx context.Context, limit int) error {
	cutoff := s.now().Add(-retentionClaimKept)
	for {
		more := false
		if err := s.transact(ctx, nil, func(tx storage.Tx) error {
			more = false
			head, e := claimCursor(tx, retentionClaimHead)
			if e != nil {
				return e
			}
			tail, e := claimCursor(tx, retentionClaimTail)
			if e != nil {
				return e
			}
			n := 0
			for head < tail && n < limit {
				var entry retentionClaimEntry
				if e = getJSON(tx, retentionClaimQueueNamespace, retentionClaimSeq(head), &entry); e != nil {
					return e
				}
				if entry.At.After(cutoff) {
					break
				}
				var claim retentionClaim
				e = getJSON(tx, retentionReleasedNamespace, entry.Key, &claim)
				if e != nil && !errors.Is(e, storage.ErrNotFound) {
					return e
				}
				if e == nil && claim.Seq == head {
					if e = tx.Delete(retentionReleasedNamespace, entry.Key); e != nil {
						return e
					}
				}
				if e = tx.Delete(retentionClaimQueueNamespace, retentionClaimSeq(head)); e != nil {
					return e
				}
				head++
				n++
			}
			if n == 0 {
				return nil
			}
			more = n == limit && head < tail
			return putJSON(tx, retentionClaimCursorNamespace, retentionClaimHead, head)
		}); err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
}

// withoutReleased drops from result the artifacts whose content has been
// released, so attempt execution doesn't come to hold content that is going
// or gone, and records what it dropped on the attempt.
func withoutReleased(tx storage.Tx, execution domain.ID, result *extension.Result) error {
	if len(result.Artifacts) == 0 {
		return nil
	}
	key := retentionKey(execution)
	dropped := droppedArtifacts{ExecutionID: execution}
	if e := getJSON(tx, retentionDroppedNamespace, key, &dropped); e != nil && !errors.Is(e, storage.ErrNotFound) {
		return e
	}
	known := len(dropped.IDs)
	kept := make([]domain.ArtifactRef, 0, len(result.Artifacts))
	for _, ref := range result.Artifacts {
		if slices.Contains(dropped.IDs, ref.ID) {
			continue
		}
		released, err := hasKey(tx, retentionReleasedNamespace, identity(ref.ID))
		if err != nil {
			return err
		}
		if released {
			dropped.IDs = append(dropped.IDs, ref.ID)
			continue
		}
		kept = append(kept, ref)
	}
	if len(kept) != len(result.Artifacts) {
		result.Artifacts = kept
	}
	if len(dropped.IDs) != known {
		return putJSON(tx, retentionDroppedNamespace, key, dropped)
	}
	return nil
}

// DroppedArtifactsInTx lists the artifact IDs execution's results named
// that were not attached because their content had been released.
func DroppedArtifactsInTx(tx storage.Tx, execution domain.ID) ([]string, error) {
	var dropped droppedArtifacts
	err := getJSON(tx, retentionDroppedNamespace, retentionKey(execution), &dropped)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	return dropped.IDs, err
}

// releaseGuarded is the artifact store with Delete going through
// claimRelease, for a path that discards content it was handed: the content
// stays while an attempt keeps it.
type releaseGuarded struct {
	storage.Artifacts
	s *Scheduler
}

func (a releaseGuarded) Delete(ctx context.Context, ref storage.ArtifactRef) error {
	free, _, err := a.s.claimRelease(ctx, []domain.ArtifactRef{ref})
	if err != nil || len(free) == 0 {
		return err
	}
	return a.s.deleteClaimed(ctx, a.Artifacts, ref)
}

// DefaultKeptExecutions is the B05 kept_executions default (per Work).
const DefaultKeptExecutions = 20

// DefaultKeptFinished is the kept_finished_days default: a finished Work's
// attempts keep their content for 14 days after the Work last changed.
const DefaultKeptFinished = 14 * 24 * time.Hour

// Retention reasons say which rule expired an attempt.
const (
	// RetentionCount: newer attempts of the same Work pushed it past kept_executions.
	RetentionCount = "kept_executions"
	// RetentionFinished: its Work finished longer ago than kept_finished_days.
	RetentionFinished = "kept_finished_days"
	// RetentionErased: an operator had its Work erased.
	RetentionErased = "erased"
)

// retentionRecord is the durable expiration ledger entry. It is committed
// before any content is deleted, so a crash between phases is resumed rather
// than leaving references to silently missing content.
type retentionRecord struct {
	ExecutionID, WorkID           domain.ID
	Generation, Executor          string
	Artifacts                     []domain.ArtifactRef
	Kept                          int
	Reason                        string `json:",omitempty"`
	ExpiredAt                     time.Time
	ArtifactsReleased, Forgotten  bool
	ArtifactFailures, ForgetError int
}

// RetentionStatus reports whether an execution's retained content expired.
type RetentionStatus struct {
	Expired   bool
	ExpiredAt time.Time
	// Reason is RetentionCount or RetentionFinished; records written before
	// age-based expiry have none and were expired by count.
	Reason            string `json:",omitempty"`
	ArtifactsReleased bool
	Forgotten         bool
}

// RetentionResult summarizes one sweep.
type RetentionResult struct {
	Expired  []domain.ID
	Released []domain.ID
	Pending  int
	// Held is set when a retention hold was live, so the sweep released no
	// content (HoldRetention).
	Held bool
}

func retentionKey(id domain.ID) string { return identity(string(id)) }

// RetentionInTx reads the expiration ledger for one execution.
func RetentionInTx(tx storage.Tx, id domain.ID) (RetentionStatus, error) {
	var r retentionRecord
	err := getJSON(tx, retentionNamespace, retentionKey(id), &r)
	if errors.Is(err, storage.ErrNotFound) {
		return RetentionStatus{}, nil
	}
	if err != nil {
		return RetentionStatus{}, err
	}
	return RetentionStatus{Expired: true, ExpiredAt: r.ExpiredAt, Reason: r.Reason, ArtifactsReleased: r.ArtifactsReleased, Forgotten: r.Forgotten}, nil
}

// retentionPiece is the most attempts one transaction of a sweep expires, so
// a sweep with many to expire lets other writers in between.
const retentionPiece = 20

// expireAttempts is one piece of a sweep: it commits the expiration of up to
// limit attempts and moves the cursors past the Work it settled. more says it
// reached limit, in what it expired or in the aged Work it read, so there may
// be more to do.
func (s *Scheduler) expireAttempts(ctx context.Context, limit int) (expired []domain.ID, more bool, err error) {
	kept := s.options.KeptExecutions
	now := s.now()
	finishedBefore := now.Add(-s.options.KeptFinished)
	err = s.transact(ctx, nil, func(tx storage.Tx) error {
		expired = nil
		if e := indexRetentionPending(tx); e != nil {
			return e
		}
		var cur retentionCursor
		if e := getJSON(tx, retentionCursorNamespace, retentionCursorKey, &cur); e != nil && !errors.Is(e, storage.ErrNotFound) {
			return e
		}
		if kept < cur.Kept {
			// A lower kept_executions has more to expire on finished Work
			// already counted: read it all again, once.
			cur.Changed = time.Time{}
		}
		works, changed, aged, held, e := retentionCandidates(tx, cur, finishedBefore, limit)
		if e != nil {
			return e
		}
		// unsettled is the finished Work this sweep's limit left work on;
		// the cursors stay before it, so the next sweep reads it again.
		// Finished Work an uncertain hold leaves goes on the held list
		// instead, which the cursors pass.
		unsettled := map[domain.ID]bool{}
		hold := func(w domain.Work, on bool) error {
			switch {
			case on && !held[w.ID]:
				return putJSON(tx, retentionHeldNamespace, retentionKey(w.ID), w.ID)
			case !on && held[w.ID]:
				return tx.Delete(retentionHeldNamespace, retentionKey(w.ID))
			}
			return nil
		}
		for i, w := range works {
			work := w.ID
			if len(expired) >= limit {
				for _, rest := range works[i:] {
					unsettled[rest.ID] = true
				}
				break
			}
			if done, e := hasKey(tx, retentionDoneNamespace, retentionKey(work)); e != nil {
				return e
			} else if done {
				if e := hold(w, false); e != nil {
					return e
				}
				continue
			}
			finishedAge := w.State.Terminal() && !w.UpdatedAt.After(finishedBefore)
			var n int
			if e := getJSON(tx, retentionCountedNamespace, retentionKey(work), &n); e == nil && w.State.Terminal() && !finishedAge && n <= kept {
				if e := hold(w, false); e != nil {
					return e
				}
				continue // Nothing more to expire until it reaches kept_finished_days.
			} else if e != nil && !errors.Is(e, storage.ErrNotFound) {
				return e
			}
			// Every attempt up to through has a ledger entry, so only those
			// after it are read: live Work is read every sweep, and a
			// scheduled job's has an attempt for every time it ever ran.
			var through uint32
			if e := getJSON(tx, retentionThroughNamespace, retentionKey(work), &through); e != nil && !errors.Is(e, storage.ErrNotFound) {
				return e
			}
			before := through
			attempts, e := tx.QueryExecutions(storage.ExecutionQuery{WorkID: work, Order: storage.ExecutionAttempt, After: &storage.ExecutionKey{Attempt: through}})
			if e != nil {
				return e
			}
			if len(attempts) == 0 && through == 0 {
				if e := hold(w, false); e != nil {
					return e
				}
				continue
			}
			// A Work whose newest attempt is still live has not finished.
			finished := finishedAge && (len(attempts) == 0 || attempts[len(attempts)-1].State.Terminal())
			// expiredTo moves through past x, which has a ledger entry, unless
			// one before it has none.
			expiredTo := func(x domain.Execution) {
				if x.Attempt == through+1 {
					through = x.Attempt
				}
			}
			// allExpired stays true while every attempt has a ledger entry,
			// countSettled while every attempt beyond kept has one.
			allExpired, countSettled := finished, true
			for i, x := range attempts {
				newer := len(attempts) - 1 - i
				if newer < kept && !finished {
					allExpired = false
					continue
				}
				if !x.State.Terminal() || len(expired) >= limit {
					allExpired, countSettled = false, false
					continue
				}
				reason := RetentionCount
				if newer < kept {
					reason = RetentionFinished
				}
				if _, e := tx.Get(retentionNamespace, retentionKey(x.ID)); e == nil {
					expiredTo(x)
					continue
				} else if !errors.Is(e, storage.ErrNotFound) {
					return e
				}
				state, e := attemptState(tx, x.ID)
				if e != nil && !errors.Is(e, storage.ErrNotFound) {
					return e
				}
				if e == nil && !state.Excluded {
					allExpired, countSettled = false, false
					continue // Uncertain resource hold: never release private state.
				}
				record := retentionRecord{ExecutionID: x.ID, WorkID: x.WorkID, Generation: state.Generation, Executor: state.Executor, Artifacts: append([]domain.ArtifactRef(nil), x.AllArtifacts()...), Kept: kept, Reason: reason, ExpiredAt: now}
				if e = putJSON(tx, retentionNamespace, retentionKey(x.ID), record); e != nil {
					return e
				}
				if e = putJSON(tx, retentionPendingNamespace, retentionKey(x.ID), true); e != nil {
					return e
				}
				expired = append(expired, x.ID)
				expiredTo(x)
			}
			if allExpired {
				// The done marker says it from here on.
				if e := tx.Delete(retentionThroughNamespace, retentionKey(work)); e != nil {
					return e
				}
			} else if through != before {
				if e := putJSON(tx, retentionThroughNamespace, retentionKey(work), through); e != nil {
					return e
				}
			}
			counted := w.State.Terminal() && !finished && countSettled
			switch {
			case allExpired:
				if e := tx.Put(retentionDoneNamespace, retentionKey(work), []byte("{}")); e != nil {
					return e
				}
				if e := tx.Delete(retentionCountedNamespace, retentionKey(work)); e != nil {
					return e
				}
			case counted:
				// A finished Work gets no new attempts, so until it is old
				// enough to expire whole, later sweeps need not read it.
				if e := putJSON(tx, retentionCountedNamespace, retentionKey(work), kept); e != nil {
					return e
				}
			}
			if !w.State.Terminal() {
				continue // Live Work is read every sweep.
			}
			left := !allExpired && !counted
			if left && len(expired) >= limit {
				// The limit stopped it: the cursors wait for it.
				unsettled[work] = true
				continue
			}
			// What is left is held by an uncertain resource: the held list
			// reads it again until it settles.
			if e := hold(w, left); e != nil {
				return e
			}
		}
		cur.Changed = storage.NextChangeCursor(cur.Changed, now, changed, func(w domain.Work) bool { return unsettled[w.ID] })
		cur.Aged = nextAgedCursor(cur.Aged, aged, unsettled)
		cur.Kept = kept
		more = len(expired) >= limit || len(aged) >= limit
		return putJSON(tx, retentionCursorNamespace, retentionCursorKey, cur)
	})
	return expired, more, err
}

// SweepRetention applies the single retention policy shared by every
// executor: per Work, the newest KeptExecutions attempts keep their artifact
// content and executor-private state; older terminal attempts whose resource
// exclusion is confirmed expire. Once a Work has finished and not changed for
// KeptFinished, all its attempts expire the same way. Coordination history
// (records, outcomes, usage and artifact metadata) is never deleted. Expiration is committed
// first; content deletion and executor Forget follow outside the transaction
// and are retried by later sweeps until both are released. The sweep works in
// pieces, each its own transaction, and gives way between them
// (SchedulerOptions.Pause).
func (s *Scheduler) SweepRetention(ctx context.Context, limit int) (result RetentionResult, err error) {
	if limit < 1 || limit > 1000 {
		return result, storage.ErrInvalid
	}
	// Each piece reads at most its size in aged Work, so together they read
	// at most limit.
	for left := limit; left > 0; {
		if left < limit {
			if err = s.pause(ctx); err != nil {
				return result, err
			}
		}
		piece := min(retentionPiece, left)
		left -= piece
		expired, more, e := s.expireAttempts(ctx, piece)
		if e != nil {
			return result, e
		}
		result.Expired = append(result.Expired, expired...)
		if !more {
			break
		}
	}
	if err = s.pause(ctx); err != nil {
		return result, err
	}
	// The holds are read in the snapshot that reads what to release
	// (HoldRetention says why that is enough).
	var pending []retentionRecord
	var lapsed []string
	if err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) (e error) {
		if result.Held, lapsed, e = retentionHeld(tx, s.now()); e != nil {
			return e
		}
		pending, e = pendingRetention(tx)
		return e
	}); err != nil {
		return result, err
	}
	if err = s.dropLapsedHolds(ctx, lapsed); err != nil {
		return result, err
	}
	for _, r := range pending {
		if len(result.Released) >= limit {
			result.Pending++
			continue
		}
		if err = s.pause(ctx); err != nil {
			return result, err
		}
		released, held, e := s.releaseAttempt(ctx, r, result.Held)
		result.Held = result.Held || held
		if e != nil {
			return result, e
		}
		if released {
			result.Released = append(result.Released, r.ExecutionID)
		} else {
			result.Pending++
		}
	}
	return result, errors.Join(s.pruneClaims(ctx, limit), s.pruneLeftContent(ctx))
}

// releaseAttempt deletes what is left of an expired attempt's content and has
// its executor forget the attempt, and records how far it got. held says a
// retention hold is live, or was found to be, which leaves the content. One
// release runs at a time, and each goes on from what the ledger says then.
func (s *Scheduler) releaseAttempt(ctx context.Context, r retentionRecord, held bool) (released, stillHeld bool, err error) {
	s.releasing.Lock()
	defer s.releasing.Unlock()
	var latest retentionRecord
	if err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		latest = retentionRecord{}
		return getJSON(tx, retentionNamespace, retentionKey(r.ExecutionID), &latest)
	}); err != nil {
		return false, held, err
	}
	r = latest
	artifactsDone := r.ArtifactsReleased
	// While a hold is live, content waits; private state does not, as
	// a backup copies none of it.
	if !artifactsDone && !held {
		artifactsDone = true
		if s.options.Artifacts != nil && len(r.Artifacts) > 0 {
			// A hold taken since the list was read stops this release.
			// Content another attempt keeps stays, and goes with the
			// last attempt to hold it.
			free, busy, e := s.claimRelease(ctx, r.Artifacts)
			held = held || busy
			if e != nil || busy {
				artifactsDone = false
			}
			for _, ref := range free {
				if e := s.deleteClaimed(ctx, s.options.Artifacts, ref); e != nil && !errors.Is(e, storage.ErrNotFound) {
					artifactsDone = false
				}
			}
		}
	}
	forgotten := r.Forgotten
	if !forgotten {
		forgotten = true
		if executor, e := s.executorFor(AttemptState{Generation: r.Generation, Executor: r.Executor}); e == nil {
			if f, ok := executor.(extension.ForgetExecutor); ok {
				// ErrUnsupported is an executor that keeps no private
				// state for the attempt, so there is nothing to forget.
				if e = f.Forget(ctx, r.ExecutionID); e != nil && !errors.Is(e, extension.ErrUnsupported) {
					forgotten = false
				}
			}
		}
	}
	key := retentionKey(r.ExecutionID)
	if e := s.transact(ctx, nil, func(tx storage.Tx) error {
		var current retentionRecord
		if e := getJSON(tx, retentionNamespace, key, &current); e != nil {
			return e
		}
		current.ArtifactsReleased = artifactsDone
		current.Forgotten = forgotten
		if !artifactsDone && !held {
			current.ArtifactFailures++
		}
		if !forgotten {
			current.ForgetError++
		}
		if e := putJSON(tx, retentionNamespace, key, current); e != nil {
			return e
		}
		if artifactsDone && forgotten {
			return tx.Delete(retentionPendingNamespace, key)
		}
		return nil
	}); e != nil {
		return false, held, e
	}
	return artifactsDone && forgotten, held, nil
}
