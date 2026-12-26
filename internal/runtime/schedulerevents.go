package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// The scheduler's own Events. Each is accepted in one transaction (its Timer
// firing, an operator's request) and applied in another (ProcessRetry,
// ProcessCapacityDue, ProcessLimitDue, ProcessOutageDue,
// ProcessExecutionTimeout), and in between it is durable only as an unrouted
// Event. So only the scheduler may settle one: Route
// leaves it alone, and Poll applies every one still unrouted, whichever
// daemon accepted it (#1165).

const (
	typeRetryRequested = "core.retry.requested"
	typeManualRetry    = extension.TypeManualRetry
)

// Dispositions of a retry Event the scheduler applied, and of one that had
// nothing left to do.
const (
	routedRetry      = "retry"
	routedStaleRetry = "stale_retry"
)

// schedulerEventTypes are the types Poll applies and Route leaves alone.
var schedulerEventTypes = []string{retryDueType, typeRetryRequested, typeManualRetry, typeCapacityDue, typeLimitDue, typeOutageDue, domain.TypeExecutionTimeout}

// SchedulerEvent reports whether e is the scheduler's own, which routing
// leaves for Scheduler.Poll. It is a control, never a Work's input until the
// scheduler makes it so.
func SchedulerEvent(e domain.Event) bool { return slices.Contains(schedulerEventTypes, e.Type) }

// processEvent applies one of the scheduler's own accepted Events.
func (s *Scheduler) processEvent(ctx context.Context, e domain.Event) error {
	switch e.Type {
	case retryDueType, typeRetryRequested, typeManualRetry:
		return s.ProcessRetry(ctx, e.ID)
	case typeCapacityDue:
		return s.ProcessCapacityDue(ctx, e.ID)
	case typeLimitDue:
		return s.ProcessLimitDue(ctx, e.ID)
	case typeOutageDue:
		return s.ProcessOutageDue(ctx, e.ID)
	case domain.TypeExecutionTimeout:
		return s.ProcessExecutionTimeout(ctx, e.ID)
	}
	return storage.ErrInvalid
}

// RepairedEvent is a scheduler Event routing had taken, and the Work it left
// stuck.
type RepairedEvent struct {
	WorkID, EventID domain.ID
	Type            string
}

// RepairLostEvents recovers Work left stuck by a release whose router took
// the scheduler's own Events (#1165): a retry, a capacity release, a turn's
// deadline or an operator's retry that was routed before the scheduler
// applied it. Routing is final, so each is armed again, due now, as a new
// Event with the same cause, which Poll then applies like any other.
//
// What is stuck is read from the state the Event should have changed, not
// from how it was routed (a route may have matched it), so Work that has
// moved on since is left alone and a second call finds nothing. An Event an
// operator skipped stays skipped. Its cost follows the Work with a failure
// or a hold and the running attempts, not retained history.
func (s *Scheduler) RepairLostEvents(ctx context.Context) ([]RepairedEvent, error) {
	type candidate struct {
		id     domain.ID
		repair func(storage.Tx, time.Time, domain.ID) (*RepairedEvent, error)
	}
	var candidates []candidate
	err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		candidates = nil
		rows, err := tx.List(retryNamespace, "")
		if err != nil {
			return err
		}
		for _, row := range rows {
			var state RetryState
			if err = json.Unmarshal(row.Value, &state); err != nil {
				return err
			}
			if state.Blocked {
				candidates = append(candidates, candidate{state.WorkID, repairRetryInTx})
			}
		}
		if rows, err = tx.List(holdNamespace, ""); err != nil {
			return err
		}
		for _, row := range rows {
			var h Hold
			if err = json.Unmarshal(row.Value, &h); err != nil {
				return err
			}
			if h.Kind != HoldKindCapacity {
				continue
			}
			held, err := tx.Event(h.EventID)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			candidates = append(candidates, candidate{held.Event.WorkID, repairCapacityInTx})
		}
		xs, err := tx.LiveExecutions()
		if err != nil {
			return err
		}
		for _, x := range xs {
			if x.State == domain.ExecutionRunning {
				candidates = append(candidates, candidate{x.ID, repairDeadlineInTx})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var repaired []RepairedEvent
	var failed error
	for _, c := range candidates {
		var r *RepairedEvent
		err := s.transact(ctx, nil, func(tx storage.Tx) error {
			var e error
			r, e = c.repair(tx, s.now(), c.id)
			return e
		})
		if err != nil {
			if ctx.Err() != nil {
				return repaired, err
			}
			// One that can't be repaired leaves the others to be.
			failed = errors.Join(failed, err)
			continue
		}
		if r != nil {
			repaired = append(repaired, *r)
		}
	}
	return repaired, failed
}

// lostInTx is Event id when something other than the scheduler routed it, or
// nil. pending is whether it is still unrouted, so Poll has yet to apply it.
// The caller has checked that its effect is missing.
func lostInTx(tx storage.Tx, id domain.ID) (lost *domain.AcceptedEvent, pending bool, err error) {
	a, err := tx.Event(id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !a.Routed {
		return nil, true, nil
	}
	if a.Disposition == DispositionSkipped {
		return nil, false, nil
	}
	return &a, false, nil
}

// timerArmedInTx reports whether Timer id is armed.
func timerArmedInTx(tx storage.Tx, id domain.ID) (bool, error) {
	_, err := tx.Timer(id)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// againEvent is lost Event e to fire again at now: the same cause and data
// under an identity of its own.
func againEvent(e domain.Event, now time.Time) domain.Event {
	e.ID += "/again"
	e.DeliveryID += "/again"
	e.OccurredAt, e.ReceivedAt = now, now
	return e
}

// manualAgainEventID is the retry armed for a lost operator's request, by the
// request's identity.
func manualAgainEventID(key string) domain.ID { return domain.ID("retry-event/" + key) }

// repairRetryInTx arms work's retry again when its due Event, or an
// operator's retry since its failure, was lost.
func repairRetryInTx(tx storage.Tx, now time.Time, work domain.ID) (*RepairedEvent, error) {
	state, err := retryState(tx, work)
	if errors.Is(err, storage.ErrNotFound) || err == nil && !state.Blocked {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	w, err := tx.Work(work)
	if err != nil || w.State != domain.WorkReady {
		return nil, err
	}
	timer := domain.ID("retry/" + string(work))
	if armed, err := timerArmedInTx(tx, timer); err != nil || armed {
		return nil, err
	}
	var event domain.Event
	var lost *domain.AcceptedEvent
	if state.RetryEventID != "" {
		var pending bool
		if lost, pending, err = lostInTx(tx, state.RetryEventID); err != nil || pending {
			return nil, err
		}
		if lost != nil && lost.Event.Type == retryDueType && !state.Exhausted && state.BlockedReason == "" {
			event = againEvent(lost.Event, now)
		} else {
			lost = nil
		}
	}
	manual, pending, err := lostManualRetryInTx(tx, work, state.FailureSequence)
	if err != nil || pending {
		return nil, err
	}
	var key string
	if manual != nil {
		// Armed again before, the request is spent: what became of the retry
		// that stood in for it (an operator skipped it, say) is judged above.
		key = identity(string(manual.Event.ID))
		if _, err = tx.Event(manualAgainEventID(key)); err == nil {
			manual = nil
		} else if !errors.Is(err, storage.ErrNotFound) {
			return nil, err
		}
	}
	if manual != nil {
		// The operator's request is final as an Event, so the retry it asked
		// for is armed with it as the cause, on the fresh budget it gives.
		lost = manual
		data, err := json.Marshal(struct{ WorkID, FailedExecutionID domain.ID }{work, state.FailedExecutionID})
		if err != nil {
			return nil, err
		}
		event = domain.Event{ID: manualAgainEventID(key), Type: retryDueType, Source: extension.RetrySource, DeliveryID: "due/" + key, OccurredAt: now, ReceivedAt: now, CausationID: manual.Event.ID, WorkID: work, Data: domain.Payload{Schema: "core.retry.due.v1", Data: data}}
		state.FailureCount, state.Exhausted, state.BlockedReason = 0, false, ""
	}
	if lost == nil {
		return nil, nil
	}
	state.TimerID, state.RetryEventID, state.EligibleAt = timer, event.ID, now
	if err = putJSON(tx, retryNamespace, identity(string(work)), state); err != nil {
		return nil, err
	}
	if err = tx.PutTimer(domain.Timer{ID: timer, FireAt: now, Event: event}, 0); err != nil {
		return nil, err
	}
	return &RepairedEvent{WorkID: work, EventID: lost.Event.ID, Type: lost.Event.Type}, nil
}

// lostManualRetryInTx is the latest retry an operator asked of work after
// sequence after that the scheduler never applied, or nil. pending is
// whether one is still unrouted.
func lostManualRetryInTx(tx storage.Tx, work domain.ID, after uint64) (lost *domain.AcceptedEvent, pending bool, err error) {
	const page = 200
	for {
		events, err := tx.WorkEvents(work, after, page)
		if err != nil {
			return nil, false, err
		}
		for _, a := range events {
			after = a.Sequence
			if a.Event.Type != typeManualRetry || a.Event.WorkID != work {
				continue
			}
			switch {
			case !a.Routed:
				return nil, true, nil
			case a.Disposition == DispositionSkipped, a.Disposition == routedRetry, a.Disposition == routedStaleRetry:
				lost = nil
			default:
				lost = &a
			}
		}
		if len(events) < page {
			return lost, false, nil
		}
	}
}

// repairCapacityInTx arms the end of work's capacity hold again when its due
// Event was lost.
func repairCapacityInTx(tx storage.Tx, now time.Time, work domain.ID) (*RepairedEvent, error) {
	h, held, err := HoldInTx(tx, work)
	if err != nil || !held || h.Kind != HoldKindCapacity {
		return nil, err
	}
	w, err := tx.Work(work)
	if err != nil || w.State.Terminal() {
		return nil, err
	}
	timer := capacityTimerID(work)
	if armed, err := timerArmedInTx(tx, timer); err != nil || armed {
		return nil, err
	}
	var last *domain.AcceptedEvent
	// Follow the Event armed with the hold through any armed again since.
	for id := capacityDueEventID(h.EventID); ; {
		lost, pending, err := lostInTx(tx, id)
		if err != nil || pending {
			return nil, err
		}
		if lost == nil {
			break
		}
		last = lost
		id = againEvent(lost.Event, now).ID
	}
	if last == nil {
		return nil, nil
	}
	again := againEvent(last.Event, now)
	if _, err = tx.Event(again.ID); err == nil {
		return nil, nil // skipped by an operator
	} else if !errors.Is(err, storage.ErrNotFound) {
		return nil, err
	}
	if err = tx.PutTimer(domain.Timer{ID: timer, FireAt: now, Event: again}, 0); err != nil {
		return nil, err
	}
	return &RepairedEvent{WorkID: work, EventID: last.Event.ID, Type: last.Event.Type}, nil
}

// repairDeadlineInTx arms a running attempt's turn deadline again when its
// Event was lost. A deadline Event's identity is its segment's deadline, so
// the segment's becomes now.
func repairDeadlineInTx(tx storage.Tx, now time.Time, execution domain.ID) (*RepairedEvent, error) {
	x, err := tx.Execution(execution)
	if err != nil || x.State != domain.ExecutionRunning {
		return nil, err
	}
	state, err := attemptState(tx, execution)
	if errors.Is(err, storage.ErrNotFound) || err == nil && (state.Deadline.IsZero() || !now.After(state.Deadline)) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if armed, err := timerArmedInTx(tx, ExecutionDeadlineTimerID(execution)); err != nil || armed {
		return nil, err
	}
	parent, err := executionTriggerInTx(tx, x)
	if err != nil {
		return nil, err
	}
	lost, _, err := lostInTx(tx, executionTimeoutEvent(state, parent).ID)
	if err != nil || lost == nil {
		return nil, err
	}
	state.Deadline = now
	if err = putAttemptState(tx, state); err != nil {
		return nil, err
	}
	if err = ArmExecutionDeadlineInTx(tx, now, state, domain.LeaseRef{ExecutionID: execution}); err != nil {
		return nil, err
	}
	return &RepairedEvent{WorkID: x.WorkID, EventID: lost.Event.ID, Type: lost.Event.Type}, nil
}
