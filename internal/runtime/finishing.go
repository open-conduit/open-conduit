package runtime

import (
	"errors"
	"slices"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// A finishing turn is one that only has to end what its Work handed back
// (#1562): every input it would read is marked by the route that queued it
// (extension.RouteDecision.Finishing), and the Work's latest attempt handed
// back rather than failed or was stopped with its work undone. While longer
// turns fill a scope, finishing turns may use the scope's finishing slots
// (SchedulerOptions.FinishingSlots), so news that takes seconds to read
// doesn't wait for a turn that takes most of an hour.
//
// The bound is on what runs, whatever started when: a scope never starts an
// attempt beyond its limit unless the turn is a finishing one, and never one
// beyond its limit and its slots together. No attempt is marked as holding a
// slot: finishing turns count against the limit like any other, so while one
// is over it, the next ordinary start waits for the count to fall below it.
//
// What a turn turns out to do is its own affair. One that proves long keeps
// its place until it ends, which costs later finishing turns their slot and
// never lets the scope past the bound.

// finishingTurnInTx reports whether the next turn of w, ready Work whose
// scope chain is chain, is a finishing turn that a scope over it has slots
// for. Without slots it reads nothing.
func (s *Scheduler) finishingTurnInTx(tx storage.Tx, w domain.Work, chain []domain.ID) (bool, error) {
	if !slices.ContainsFunc(chain, func(scope domain.ID) bool { return s.options.FinishingSlots[scope] > 0 }) {
		return false, nil
	}
	inputs, err := pendingInputs(tx, w.ID)
	if err != nil || len(inputs) == 0 || slices.ContainsFunc(inputs, func(in QueuedInput) bool { return !in.Finishing }) {
		return false, err
	}
	// Work whose hold job is all that ran has yet to start (finish first
	// counts it as new too).
	if had, err := s.hadTurnInTx(tx, w); err != nil || !had {
		return false, err
	}
	latest, err := latestAttemptInTx(tx, w.ID)
	if err != nil || latest == nil {
		return false, err
	}
	switch latest.State {
	case domain.ExecutionCompleted, domain.ExecutionHandoff, domain.ExecutionWaiting, domain.ExecutionParked:
		return true, nil
	}
	return false, nil
}

// markFinishingInTx marks input a Wait took in as its route says
// (extension.RouteDecision.Finishing), unless an attempt has read it.
func markFinishingInTx(tx storage.Tx, work domain.ID, sequence uint64) error {
	key := queueKey(work, sequence)
	var input QueuedInput
	if err := getJSON(tx, queueNamespace, key, &input); errors.Is(err, storage.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	input.Finishing = true
	return putJSON(tx, queueNamespace, key, input)
}
