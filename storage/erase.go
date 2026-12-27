package storage

import (
	"context"

	"github.com/open-conduit/open-conduit/domain"
)

// ValidErasure says whether by can mark a record: it says who and when.
func ValidErasure(by domain.Erasure) bool { return by.By != "" && !by.At.IsZero() }

// erased is a copy of by as a record keeps it.
func erased(by domain.Erasure) *domain.Erasure {
	by.At = by.At.UTC().Truncate(0)
	return &by
}

// ErasedEvent is what Tx.EraseEvent makes of a: domain.ErasedEvent, marked. An
// Event erased before is returned as it is, so a live record and an archive's
// copy of it erased with one mark are the same record whichever went first.
func ErasedEvent(a domain.AcceptedEvent, by domain.Erasure) domain.AcceptedEvent {
	if a.Erased != nil {
		return a
	}
	a.Event, a.Erased = domain.ErasedEvent(a.Event), erased(by)
	return a
}

// ErasedWork is what Tx.EraseWork makes of w: its Display, who asked for it and
// what its Context said are gone.
func ErasedWork(w domain.Work, by domain.Erasure) domain.Work {
	if w.Erased != nil {
		return w
	}
	w.Display, w.RequestedBy, w.Context, w.Erased = nil, "", domain.ErasedPayload(w.Context), erased(by)
	w.Revision++
	return w
}

// ErasedExecution is what Tx.EraseExecution makes of x: its Outcome says only
// how it ended (domain.ErasedOutcome). Its artifacts' references stay, without
// their content, as they do when the content expires.
func ErasedExecution(x domain.Execution, by domain.Erasure) domain.Execution {
	if x.Erased != nil {
		return x
	}
	x.Outcome, x.Erased = domain.ErasedOutcome(x.Outcome), erased(by)
	x.Revision++
	return x
}

// ErasedWait is what Tx.EraseWait makes of w: its Description and Progress are
// gone.
func ErasedWait(w domain.Wait, by domain.Erasure) domain.Wait {
	if w.Erased != nil {
		return w
	}
	w.Description, w.Progress, w.Erased = "", "", erased(by)
	w.Revision++
	return w
}

// EventArchiveEraser is an EventArchive that can take the words out of what it
// holds. It is optional: without it the host refuses to erase Work rather than
// leave the archive's copy of its Events behind.
type EventArchiveEraser interface {
	// EraseEvents makes the record held under each of ids what ErasedEvent
	// makes of it, durably before it returns. An ID the archive doesn't hold
	// is nil, and a record erased before keeps its mark. What a record said
	// is then in nothing the archive reads back and, for an archive that
	// keeps files of its own, in none of those files either; that holds for
	// the records of ids erased before too, so a call that failed or crashed
	// is completed by making it again.
	EraseEvents(ctx context.Context, ids []domain.ID, by domain.Erasure) error
}

// Scrubber is a Database whose files can still hold what a record said after
// the record has been changed or deleted: in pages it has yet to reuse, or in
// a log of its recent writes. It is optional: a backend on a database server
// leaves that to the server.
type Scrubber interface {
	// Scrub leaves in the database's own files nothing that a transaction
	// committed before the call deleted or replaced. It changes no record. It
	// returns ErrTransient when something still reads an older state (a
	// backup's copy, a replicator), and calling it again later completes it.
	Scrub(context.Context) error
}
