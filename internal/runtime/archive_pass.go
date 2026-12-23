package runtime

import (
	"context"
	"errors"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

const (
	archiveNamespace = "core.archive"
	archiveCursorKey = "cursor"
	archiveRecordKey = "record"
)

// Why the archive pass left an Event live, beside RetirementGuard's reasons.
const (
	ArchiveKeptRecent          = "within_horizon"
	ArchiveKeptScopeUnrecorded = "scope_unrecorded"
	ArchiveKeptChanged         = "changed_since_copied"
	ArchiveKeptConflict        = "archive_conflict"
)

// ArchivePolicy is what is old enough to leave the live log: Events of Work
// that finished by FinishedBefore, and Events that opened no Work and were
// received by UnmatchedBefore.
type ArchivePolicy struct {
	FinishedBefore, UnmatchedBefore time.Time
}

// ArchivePass is what one pass did. Kept counts the Events it left live, by
// reason; Wrapped says it reached the end of the live log.
type ArchivePass struct {
	Scanned, Archived int
	Kept              map[string]int
	Wrapped           bool
}

// ArchiveRecord is the trail the live database keeps of the archive passes:
// when one last ran, how many Events have moved, and why Events stayed live.
// Lap counts the current trip over the log and LastLap the last whole one, so
// the reasons (a Wait pinning old Events, say) are of the whole log rather
// than whichever page ran last.
type ArchiveRecord struct {
	At       time.Time
	Archived uint64
	Lap      map[string]int `json:",omitempty"`
	LastLap  map[string]int `json:",omitempty"`
}

// ArchiveRecordInTx reads the trail; none yet is the zero record.
func ArchiveRecordInTx(tx storage.Tx) (ArchiveRecord, error) {
	var r ArchiveRecord
	if err := getJSON(tx, archiveNamespace, archiveRecordKey, &r); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return ArchiveRecord{}, err
	}
	return r, nil
}

// ArchiveEvents moves up to limit Events' worth of finished history to the
// archive. It reads a page from a rotating cursor, so an Event kept today is
// looked at again and the cost of a pass doesn't follow the log's size. Each
// record is durable in the archive before the transaction that retires it, one
// for every archivePiece of them, which rebuilds the guard and decides again, so a crash at any point leaves
// the Event live or archived and the next pass completes it.
func (s *Scheduler) ArchiveEvents(ctx context.Context, policy ArchivePolicy, limit int) (ArchivePass, error) {
	if limit < 1 || limit > 200 || s.options.EventArchive == nil || policy.FinishedBefore.IsZero() || policy.UnmatchedBefore.IsZero() {
		return ArchivePass{}, storage.ErrInvalid
	}
	var page, candidates []domain.AcceptedEvent
	var kept map[string]int
	// Choosing the page only reads, and the transaction that retires it
	// decides again, so the choice reads a View, off the writer lock (#1130).
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		page, candidates, kept = nil, nil, map[string]int{}
		var cursor uint64
		if er := getJSON(tx, archiveNamespace, archiveCursorKey, &cursor); er != nil && !errors.Is(er, storage.ErrNotFound) {
			return er
		}
		var er error
		if page, er = tx.Events(cursor, limit); er != nil {
			return er
		}
		guard, er := NewRetirementGuardInTx(tx)
		if er != nil {
			return er
		}
		for _, a := range page {
			why, er := archiveBlockedInTx(tx, guard, policy, a)
			if er != nil {
				return er
			}
			if why != "" {
				kept[why]++
				continue
			}
			candidates = append(candidates, a)
		}
		return nil
	}); err != nil {
		return ArchivePass{}, err
	}
	copied, err := s.copyToArchive(ctx, candidates, kept)
	if err != nil {
		return ArchivePass{}, err
	}
	pass := ArchivePass{Scanned: len(page), Wrapped: len(page) < limit}
	late := map[string]int{}
	// The last piece, which may be empty, moves the cursor: a pass that stops
	// before it reads the same page again and retires what is left of it.
	for first := true; first || len(copied) > 0; first = false {
		if !first {
			if err = s.pause(ctx); err != nil {
				return ArchivePass{}, err
			}
		}
		piece := copied[:min(len(copied), archivePiece)]
		copied = copied[len(piece):]
		var retired int
		var changed map[string]int
		if err = s.transact(ctx, nil, func(tx storage.Tx) error {
			var er error
			if retired, changed, er = retireInTx(tx, policy, piece); er != nil {
				return er
			}
			record, er := ArchiveRecordInTx(tx)
			if er != nil {
				return er
			}
			record.At, record.Archived = s.now().UTC(), record.Archived+uint64(retired)
			if record.Lap == nil {
				record.Lap = map[string]int{}
			}
			for why, n := range changed {
				record.Lap[why] += n
			}
			if len(copied) == 0 {
				var next uint64
				if !pass.Wrapped {
					next = page[len(page)-1].Sequence
				}
				if er = putJSON(tx, archiveNamespace, archiveCursorKey, next); er != nil {
					return er
				}
				for why, n := range kept {
					record.Lap[why] += n
				}
				if pass.Wrapped {
					record.LastLap, record.Lap = record.Lap, nil
				}
			}
			return putJSON(tx, archiveNamespace, archiveRecordKey, record)
		}); err != nil {
			return ArchivePass{}, err
		}
		pass.Archived += retired
		for why, n := range changed {
			late[why] += n
		}
	}
	for why, n := range late {
		kept[why] += n
	}
	pass.Kept = kept
	return pass, nil
}

// archivePiece is the most Events one transaction of a pass retires, so that
// other writes go in between.
const archivePiece = 20

// retireInTx retires those of copied that may still go, deciding again from
// what the live system needs now, and counts why the rest stay.
func retireInTx(tx storage.Tx, policy ArchivePolicy, copied []domain.AcceptedEvent) (retired int, late map[string]int, err error) {
	late = map[string]int{}
	if len(copied) == 0 {
		return 0, late, nil
	}
	guard, err := NewRetirementGuardInTx(tx)
	if err != nil {
		return 0, nil, err
	}
	for _, held := range copied {
		current, err := tx.Event(held.Event.ID)
		if err != nil {
			return 0, nil, err
		}
		if current.Retired {
			continue
		}
		if !storage.SameAcceptedEvent(current, held) {
			late[ArchiveKeptChanged]++
			continue
		}
		why, err := archiveBlockedInTx(tx, guard, policy, current)
		if err != nil {
			return 0, nil, err
		}
		if why != "" {
			late[why]++
			continue
		}
		if err = tx.RetireEvent(current.Event.ID); err != nil {
			return 0, nil, err
		}
		retired++
	}
	return retired, late, nil
}

// copyToArchive stores candidates durably and returns those the archive
// holds. A record that differs from the archive's copy stays live and is
// counted, so one conflict doesn't stop the rest of the page moving.
func (s *Scheduler) copyToArchive(ctx context.Context, candidates []domain.AcceptedEvent, kept map[string]int) ([]domain.AcceptedEvent, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	err := s.options.EventArchive.PutEvents(ctx, candidates)
	if err == nil {
		return candidates, nil
	}
	if !errors.Is(err, storage.ErrConflict) {
		return nil, err
	}
	copied := make([]domain.AcceptedEvent, 0, len(candidates))
	for _, a := range candidates {
		switch err = s.options.EventArchive.PutEvents(ctx, []domain.AcceptedEvent{a}); {
		case err == nil:
			copied = append(copied, a)
		case errors.Is(err, storage.ErrConflict):
			kept[ArchiveKeptConflict]++
		default:
			return nil, err
		}
	}
	return copied, nil
}

// archiveBlockedInTx is why a must stay live under policy, empty when it may
// go. Only an Event whose scope is recorded goes: recording it later would
// change the record the archive holds.
func archiveBlockedInTx(tx storage.Tx, guard *RetirementGuard, policy ArchivePolicy, a domain.AcceptedEvent) (string, error) {
	if why := guard.Blocked(a); why != "" {
		return why, nil
	}
	if a.ScopeID == "" {
		return ArchiveKeptScopeUnrecorded, nil
	}
	owners := make([]domain.ID, 0, 2)
	for _, id := range []domain.ID{a.Event.WorkID, a.RoutedWorkID} {
		if id != "" {
			owners = append(owners, id)
		}
	}
	if len(owners) == 0 {
		if a.Event.ReceivedAt.After(policy.UnmatchedBefore) {
			return ArchiveKeptRecent, nil
		}
		return "", nil
	}
	for _, id := range owners {
		w, err := tx.Work(id)
		if err != nil {
			return "", err
		}
		if !w.State.Terminal() {
			return RetireBlockedLiveWork, nil
		}
		if w.UpdatedAt.After(policy.FinishedBefore) {
			return ArchiveKeptRecent, nil
		}
	}
	return "", nil
}
