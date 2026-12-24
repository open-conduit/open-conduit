package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

const controlNamespace = "core.scheduler.controls"

var ErrControlBusy = errors.New("control intent is being dispatched")
var ErrControlDispatch = errors.New("control dispatch failed or was ambiguous")

type ControlState struct {
	IntentID, Status, Reason, EffectivePolicy string
	Attempts                                  uint64
	Fenced                                    bool
	Token                                     string
	LeaseUntil                                time.Time
}

func controlState(tx storage.Tx, id string) (ControlState, error) {
	var state ControlState
	err := getJSON(tx, controlNamespace, id, &state)
	return state, err
}
func (s *Scheduler) ControlStatus(ctx context.Context, id string) (state ControlState, err error) {
	err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error { var er error; state, er = controlState(tx, id); return er })
	return
}

// DispatchControl retries only the persisted target/epoch and original Event
// identity. Executor I/O occurs after the dispatch claim commits. Inject success
// does not consume input. Interrupt fences first and keeps the physical resource
// hold until ConfirmStopped or observation proves the old process has finished.
func (s *Scheduler) DispatchControl(ctx context.Context, id string) error {
	var intent ControlIntent
	var state ControlState
	var attempt AttemptState
	var event domain.Event
	var executor extension.Executor
	var dispatch bool
	err := s.transact(ctx, nil, func(tx storage.Tx) error {
		intent, state, attempt, event, executor, dispatch = ControlIntent{}, ControlState{}, AttemptState{}, domain.Event{}, nil, false
		if err := getJSON(tx, intentNamespace, id, &intent); err != nil {
			return err
		}
		x, err := tx.Execution(intent.ExecutionID)
		if err != nil {
			return err
		}
		attempt, err = attemptState(tx, x.ID)
		if err != nil {
			return err
		}
		state, err = controlState(tx, id)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		if state.Status == "accepted" || state.Status == "stale" || state.Status == "fallback" || state.Status == "consumed" || state.Status == "not_accepting" {
			return nil
		}
		now := s.now()
		if state.Status == "dispatching" && now.Before(state.LeaseUntil) {
			return ErrControlBusy
		}
		if x.Lease.Epoch != intent.Epoch || attempt.Epoch != intent.Epoch || x.State != domain.ExecutionRunning && !(intent.Policy == "interrupt" && state.Fenced && x.State == domain.ExecutionCancelled) {
			state.IntentID = id
			state.Status = "stale"
			state.Reason = "target_finished_or_superseded"
			return putJSON(tx, controlNamespace, id, state)
		}
		if !state.Fenced && (x.Lease.Owner == "" || !now.Before(x.Lease.ExpiresAt)) {
			state.IntentID = id
			state.Status = "stale"
			state.Reason = "target_authority_lost"
			return putJSON(tx, controlNamespace, id, state)
		}
		if intent.Policy == "inject" && attempt.Declaration != nil {
			// The segment declared a wait or an outcome, and the toolbelt
			// refuses its every call since: it can't act on the input. The
			// input is still pending, so it wakes the wait or starts the next
			// attempt. An earlier ambiguous dispatch may have reached the
			// process, so this is not a refusal: its proof still counts.
			state.IntentID = id
			state.Status = "stale"
			state.Reason = "target_declared_input_retained"
			return putJSON(tx, controlNamespace, id, state)
		}
		if !state.Fenced && (attempt.LaunchState == "launching" || attempt.LaunchState == "resuming" || attempt.LaunchState == "recovering") {
			// The launch runs off the host's pass: the intent waits for it
			// to finish (or fail) and is dispatched on a later pass.
			return nil
		}
		executor, err = s.executorFor(attempt)
		if err != nil {
			return err
		}
		a, err := tx.Event(intent.EventID)
		if err != nil {
			return err
		}
		event = a.Event
		switch intent.Policy {
		case "inject":
			if _, ok := executor.(extension.InjectExecutor); !ok || !attempt.Capabilities.Inject {
				return extension.ErrUnsupported
			}
		case "interrupt":
			if _, ok := executor.(extension.InterruptExecutor); !ok || !attempt.Capabilities.Interrupt {
				return extension.ErrUnsupported
			}
			if !state.Fenced {
				if _, er := fenceInterruptInTx(tx, &x, &attempt, intent.EventID); er != nil {
					return er
				}
				state.Fenced = true
			}
		default:
			return storage.ErrInvalid
		}
		token, err := randomToken()
		if err != nil {
			return err
		}
		state.IntentID = id
		state.Status = "dispatching"
		state.Reason = ""
		state.EffectivePolicy = intent.Policy
		state.Attempts++
		state.Token = token
		state.LeaseUntil = now.Add(s.options.LeaseDuration)
		dispatch = true
		return putJSON(tx, controlNamespace, id, state)
	})
	if err != nil || !dispatch {
		return err
	}
	// The call has a deadline of its own, half the dispatch lease, so its
	// acknowledgement commits while the claim is still this dispatch's. A
	// call that runs out of time is ambiguous like any other failure: the
	// executor may have taken the input, so it is retried or falls back,
	// never taken as refused.
	call, cancel := context.WithTimeout(ctx, s.controlTimeout())
	var callErr error
	if intent.Policy == "inject" {
		callErr = executor.(extension.InjectExecutor).Inject(call, intent.ExecutionID, event)
	} else {
		if s.options.Signalled != nil {
			s.options.Signalled(call, intent.ExecutionID, "term")
		}
		callErr = executor.(extension.InterruptExecutor).Interrupt(call, intent.ExecutionID)
	}
	cancel()
	// Commit dispatch acknowledgement independently of caller cancellation. The
	// durable claim remains retryable if this transaction cannot finish.
	commitErr := s.transact(context.WithoutCancel(ctx), nil, func(tx storage.Tx) error {
		current, err := controlState(tx, id)
		if err != nil {
			return err
		}
		if current.Token != state.Token || !s.now().Before(current.LeaseUntil) {
			return ErrControlBusy
		}
		if current.Status == "consumed" {
			// The finished result proved consumption while this dispatch was
			// in flight: that proof is final.
			current.Token, current.LeaseUntil = "", time.Time{}
			return putJSON(tx, controlNamespace, id, current)
		}
		x, err := tx.Execution(intent.ExecutionID)
		if err != nil {
			return err
		}
		if x.Lease.Epoch != intent.Epoch || intent.Policy == "inject" && (x.State != domain.ExecutionRunning || x.Lease.Owner == "" || !s.now().Before(x.Lease.ExpiresAt)) {
			current.Status = "stale"
			current.Reason = "target_finished_or_superseded"
		} else if intent.Policy == "inject" && errors.Is(callErr, extension.ErrNotAccepting) {
			// Definitely not delivered: stop dispatching. The input was
			// never removed from the Work's pending input, so the next
			// attempt or wake presents it (no queue is inferred; nothing is
			// dropped).
			current.Status = "not_accepting"
			current.Reason = "executor_not_accepting_input_retained"
		} else if callErr == nil {
			current.Status = "accepted"
			current.Reason = "accepted_not_consumed"
			if intent.Policy == "interrupt" {
				current.Reason = "stop_confirmation_required"
			}
		} else {
			// The executor's own error text is not kept: it may carry
			// provider output or credentials.
			current.Status = "retryable"
			current.Reason = "dispatch_failed_or_ambiguous"
			fallback := attempt.ControlErrorFallback
			// An operator's interrupt has no input of its own to fall back
			// on: it fails closed, never becoming a queue or a drop.
			if fallback != "" && !intent.Operator {
				current.Status = "fallback"
				current.Reason = "configured_dispatch_error_fallback"
				current.EffectivePolicy = fallback
				if fallback == "drop" {
					a, er := tx.Event(intent.EventID)
					if er != nil {
						return er
					}
					if er = tx.Delete(queueNamespace, queueKey(intent.WorkID, a.Sequence)); er != nil {
						return er
					}
				}
			}
		}
		current.Token = ""
		current.LeaseUntil = time.Time{}
		return putJSON(tx, controlNamespace, id, current)
	})
	if commitErr != nil {
		return commitErr
	}
	if callErr != nil && !(intent.Policy == "inject" && errors.Is(callErr, extension.ErrNotAccepting)) {
		return ErrControlDispatch
	}
	return nil
}

// TakenIn is which of the execution's pending injected input its process has
// taken in so far, as its executor shows it (extension.IntakeExecutor). It
// asks only when some of the Work's input is pending. Executor I/O is outside
// storage.
func (s *Scheduler) TakenIn(ctx context.Context, id domain.ID) ([]domain.ID, error) {
	var executor extension.Executor
	var pending []QueuedInput
	err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		executor, pending = nil, nil
		x, err := tx.Execution(id)
		if err != nil {
			return err
		}
		state, err := attemptState(tx, id)
		if err != nil {
			return err
		}
		if executor, err = s.executorFor(state); err != nil {
			return err
		}
		pending, err = PendingInputsInTx(tx, x.WorkID)
		return err
	})
	if err != nil || len(pending) == 0 {
		return nil, err
	}
	intake, ok := executor.(extension.IntakeExecutor)
	if !ok {
		return nil, extension.ErrUnsupported
	}
	taken, err := intake.TakenIn(ctx, id)
	if err != nil {
		return nil, err
	}
	var out []domain.ID
	for _, in := range pending {
		if slices.Contains(taken, in.EventID) {
			out = append(out, in.EventID)
		}
	}
	return out, nil
}

// controlTimeout bounds one inject or interrupt call: half the lease a
// dispatch claim holds (LeaseDuration), so a call that hangs ends in time
// for its outcome to be recorded against the same claim.
func (s *Scheduler) controlTimeout() time.Duration { return s.options.LeaseDuration / 2 }

// handoffType is the type of the Event that continues a handed-off Work.
const handoffType = "core.execution.handoff"

// handoffContinuationInTx gives Work whose attempt handed off its next input
// at once. When the causal limits refuse it, the continuation waits for the
// next minute on a Timer (the per-minute budget) or the Work is held with the
// reason (anything else).
func (s *Scheduler) handoffContinuationInTx(tx storage.Tx, x domain.Execution, now time.Time) error {
	work, err := tx.Work(x.WorkID)
	if err != nil {
		return err
	}
	trigger, err := executionTriggerInTx(tx, x)
	if err != nil {
		return err
	}
	event := domain.Event{ID: domain.ID("handoff-event/" + identity(string(x.ID))), Type: handoffType, Source: "core.execution", DeliveryID: "handoff/" + string(x.ID), CausationID: trigger, WorkID: x.WorkID, ExecutionID: x.ID, OccurredAt: now, ReceivedAt: now}
	accepted, _, err := AcceptDerivedInTx(tx, now, s.options.CausalLimits, work.ScopeID, trigger, event)
	if errors.Is(err, ErrCausalRejected) {
		timer := domain.Timer{ID: domain.ID("handoff/" + string(x.ID)), FireAt: nextMinute(now), Event: event}
		if rateRefused(err) {
			return armDeclaredTimerInTx(tx, now, work.ScopeID, timer)
		}
		return holdContinuationInTx(tx, now, timer, err)
	}
	if err != nil {
		return err
	}
	return queueHandoffInTx(tx, accepted)
}

// queueHandoffInTx queues an accepted handoff Event as its Work's next input.
// One that came late (its Timer fired after the limits put it off) is stale
// once the Work has ended or another attempt has carried it on.
func queueHandoffInTx(tx storage.Tx, a domain.AcceptedEvent) error {
	if a.Routed {
		return nil
	}
	work, err := tx.Work(a.Event.WorkID)
	if err != nil {
		return err
	}
	latest, err := latestAttemptInTx(tx, work.ID)
	if err != nil {
		return err
	}
	if work.State.Terminal() || latest == nil || latest.ID != a.Event.ExecutionID {
		return tx.MarkRouted(a.Event.ID, "", "stale_handoff")
	}
	if err = putJSON(tx, queueNamespace, queueKey(work.ID, a.Sequence), QueuedInput{EventID: a.Event.ID, Sequence: a.Sequence, Binding: latest.ExecutorBinding}); err != nil {
		return err
	}
	return tx.MarkRouted(a.Event.ID, work.ID, "handoff")
}

// consumeInjectedInTx applies an executor's consumption proof (the generic
// inject acknowledgement) for injected input, atomically with the result that
// carries it. Only an Event with an inject intent targeting this execution (at
// any of its lease epochs) whose dispatch was attempted and not definitively
// refused, and that is still pending for its Work, is consumed, with the same
// durable consumed-input history as a claim; anything else is ignored, so the
// executor's claim cannot remove input it was never given. A dispatch still
// in flight (its acknowledgement not yet committed) counts: the proof shows
// the process took the input in. The intent is marked consumed, so neither a
// late acknowledgement nor a retry dispatches it again.
//
// declared is what the segment declared through the toolbelt, if anything.
// Input it was not shown to have taken in by then (its TakenIn) may have
// reached a process that could no longer act on it, so it stays pending: it
// wakes the wait or starts the next attempt.
func consumeInjectedInTx(tx storage.Tx, x domain.Execution, declared *ToolbeltDeclaration, ids []domain.ID) error {
	for _, id := range ids {
		injected := false
		var intentID string
		var control ControlState
		for epoch := uint64(1); epoch <= x.Lease.Epoch && !injected; epoch++ {
			intentID = identity(string(id), string(x.ID), fmt.Sprint(epoch), "inject")
			var intent ControlIntent
			if err := getJSON(tx, intentNamespace, intentID, &intent); err != nil {
				if errors.Is(err, storage.ErrNotFound) {
					continue
				}
				return err
			}
			state, err := controlState(tx, intentID)
			if err != nil {
				if errors.Is(err, storage.ErrNotFound) {
					continue
				}
				return err
			}
			control = state
			injected = intent.ExecutionID == x.ID && intent.WorkID == x.WorkID && intent.Policy == "inject" && state.Attempts > 0 && state.Status != "not_accepting" && state.Status != "consumed"
		}
		if !injected {
			continue
		}
		a, err := tx.Event(id)
		if err != nil {
			return err
		}
		key := queueKey(x.WorkID, a.Sequence)
		var input QueuedInput
		if err = getJSON(tx, queueNamespace, key, &input); err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			return err
		}
		if input.EventID != id {
			continue
		}
		if declared != nil && !slices.Contains(declared.TakenIn, id) {
			control.Reason = "not_shown_taken_in_before_declaration_input_retained"
			if err = putJSON(tx, controlNamespace, intentID, control); err != nil {
				return err
			}
			continue
		}
		if err = putJSON(tx, consumedNamespace, key+"/"+identity(string(x.ID)), struct {
			Input       QueuedInput
			ExecutionID domain.ID
		}{input, x.ID}); err != nil {
			return err
		}
		if err = tx.Delete(queueNamespace, key); err != nil {
			return err
		}
		control.Status, control.Reason = "consumed", "consumption_proved"
		if err = putJSON(tx, controlNamespace, intentID, control); err != nil {
			return err
		}
	}
	return nil
}

// consumedInTx reports whether the Work's input at sequence has consumed-input
// history (claimed by an attempt or proved consumed by an injection).
func consumedInTx(tx storage.Tx, work domain.ID, sequence uint64) (bool, error) {
	rows, err := tx.List(consumedNamespace, queueKey(work, sequence)+"/")
	return len(rows) > 0, err
}

// fenceInterruptInTx fences a running attempt for an interrupt by eventID:
// the execution is cancelled, its Work (unless terminal) goes back to
// ready, and the attempt records the interrupting Event. Every interrupt
// goes through here, whether an operator's, an input's or a turn's
// deadline, so they all fence the same way. The attempt stays unexcluded, so
// it holds its Work and its slot until its process is proved stopped: the
// fence alone stops nothing. It returns the Work.
func fenceInterruptInTx(tx storage.Tx, x *domain.Execution, attempt *AttemptState, eventID domain.ID) (domain.Work, error) {
	work, err := tx.Work(x.WorkID)
	if err != nil {
		return domain.Work{}, err
	}
	x.State = domain.ExecutionCancelled
	x.Outcome = nil
	if err = tx.PutExecution(*x, x.Revision); err != nil {
		return domain.Work{}, err
	}
	if !work.State.Terminal() {
		work.State = domain.WorkReady
		if err = tx.PutWork(work, work.Revision); err != nil {
			return domain.Work{}, err
		}
	}
	attempt.Excluded = false
	attempt.InterruptEventID = eventID
	if err = putAttemptState(tx, *attempt); err != nil {
		return domain.Work{}, err
	}
	return work, nil
}
