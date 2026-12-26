package runtime

import (
	"errors"
	"slices"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// A finishing turn is one that only has to end what its Work handed back
// (#1562): every input it would read is marked by the route that queued it
// (extension.RouteDecision.Finishing) or is on a topic another Event settled
// (extension.RouteDecision.Settles), and the Work's latest attempt handed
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
	if err != nil || len(inputs) == 0 {
		return false, err
	}
	for _, in := range inputs {
		if done, err := asksNoMoreInTx(tx, w.ID, in); err != nil || !done {
			return false, err
		}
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

// settledNamespace holds the topics settled for each Work that hasn't ended
// (extension.RouteDecision.Settles), each with the Event that settled it.
// They are kept apart from the queue because the Event may be no input, may
// have been read, or may come before the input it settles.
const settledNamespace = "core.routing.settled"

// topicKey is a topic as one source's Events mean it, so that no other
// source's can settle it; "" for none.
func topicKey(source, topic string) string {
	if topic == "" {
		return ""
	}
	return identity(source, topic)
}

func settledKey(work domain.ID, topic string) string { return identity(string(work)) + "/" + topic }

// settleTopicsInTx records what event settles for work.
func settleTopicsInTx(tx storage.Tx, work domain.ID, event domain.Event, topics []string) error {
	for _, t := range topics {
		if t == "" {
			continue
		}
		if err := putJSON(tx, settledNamespace, settledKey(work, topicKey(event.Source, t)), event.ID); err != nil {
			return err
		}
	}
	return nil
}

// asksNoMoreInTx reports whether in, unread input of work, asks for nothing
// more to be done: its route said so, or another Event settled its topic.
func asksNoMoreInTx(tx storage.Tx, work domain.ID, in QueuedInput) (bool, error) {
	if in.Finishing || in.Topic == "" {
		return in.Finishing, nil
	}
	_, err := tx.Get(settledNamespace, settledKey(work, in.Topic))
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// dropSettledInTx forgets the topics settled for work, which has ended.
func dropSettledInTx(tx storage.Tx, work domain.ID) error {
	entries, err := tx.List(settledNamespace, identity(string(work))+"/")
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := tx.Delete(settledNamespace, e.Key); err != nil {
			return err
		}
	}
	return nil
}

// markFinishingInTx records what decision, a route's about event, says of
// finishing: what it settles for work and, unless an attempt has read it,
// what it makes of event as input, which a Wait took in.
func markFinishingInTx(tx storage.Tx, work domain.ID, event domain.AcceptedEvent, decision extension.RouteDecision) error {
	if err := settleTopicsInTx(tx, work, event.Event, decision.Settles); err != nil {
		return err
	}
	if !decision.Finishing && decision.Topic == "" {
		return nil
	}
	key := queueKey(work, event.Sequence)
	var input QueuedInput
	if err := getJSON(tx, queueNamespace, key, &input); errors.Is(err, storage.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	input.Finishing, input.Topic = decision.Finishing, topicKey(event.Event.Source, decision.Topic)
	return putJSON(tx, queueNamespace, key, input)
}
