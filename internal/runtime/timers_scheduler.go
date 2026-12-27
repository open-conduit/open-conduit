package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

func ExecutionDeadlineTimerID(id domain.ID) domain.ID {
	return domain.ID("execution-deadline/" + identity(string(id)))
}
func executionTimeoutEvent(state AttemptState, parent domain.ID) domain.Event {
	key := identity(string(state.ExecutionID), state.Deadline.UTC().Format(time.RFC3339Nano), string(parent))
	data, _ := json.Marshal(domain.ExecutionTimeout{ExecutionID: state.ExecutionID, Deadline: state.Deadline, TimeoutSeconds: int64(state.TurnTimeout / time.Second)})
	return domain.Event{ID: domain.ID("execution-timeout/" + key), Type: domain.TypeExecutionTimeout, Source: "core.execution", DeliveryID: "timeout/" + key, OccurredAt: state.Deadline, ReceivedAt: state.Deadline, WorkID: state.WorkID, ExecutionID: state.ExecutionID, CausationID: parent, Data: domain.Payload{Schema: domain.SchemaExecutionTimeout, Data: data}}
}

// ArmExecutionDeadlineInTx pins the active segment deadline to a durable Event
// template. Recovery retains its identity; Resume's new active segment gets a new
// identity. A fired, already accepted timeout is never rearmed during recovery.
func ArmExecutionDeadlineInTx(tx storage.Tx, now time.Time, state AttemptState, ref domain.LeaseRef) error {
	if state.Deadline.IsZero() {
		return CancelExecutionDeadlineInTx(tx, ref.ExecutionID)
	}
	x, err := tx.Execution(ref.ExecutionID)
	if err != nil {
		return err
	}
	parent, err := executionTriggerInTx(tx, x)
	if err != nil {
		return err
	}
	event := executionTimeoutEvent(state, parent)
	if _, err = tx.Event(event.ID); err == nil {
		return nil
	} else if !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	id := ExecutionDeadlineTimerID(ref.ExecutionID)
	old, err := tx.Timer(id)
	var revision domain.Revision
	if err == nil {
		if old.FireAt.Equal(state.Deadline) && old.Event.ID == event.ID {
			return nil
		}
		revision = old.Revision
	} else if !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if err = tx.PutTimer(domain.Timer{ID: id, FireAt: state.Deadline, Event: event}, revision); err != nil {
		return err
	}
	return putJSON(tx, timerNamespace, timerKey(id), timerMetadata{ScopeID: state.ScopeID})
}
func CancelExecutionDeadlineInTx(tx storage.Tx, id domain.ID) error {
	timerID := ExecutionDeadlineTimerID(id)
	timer, err := tx.Timer(timerID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = tx.DeleteTimer(timerID, timer.Revision); err != nil {
		return err
	}
	return tx.Delete(timerNamespace, timerKey(timerID))
}
func executionTimeoutMatchesInTx(tx storage.Tx, event domain.Event, state AttemptState) (bool, error) {
	if event.Type != domain.TypeExecutionTimeout || event.Source != "core.execution" || event.ExecutionID != state.ExecutionID || state.Deadline.IsZero() {
		return false, nil
	}
	x, err := tx.Execution(state.ExecutionID)
	if err != nil {
		return false, err
	}
	parent, err := executionTriggerInTx(tx, x)
	if err != nil {
		return false, err
	}
	expected := executionTimeoutEvent(state, parent)
	return event.ID == expected.ID && event.WorkID == state.WorkID && event.CausationID == parent, nil
}

// rejectExecutionTimeoutInTx still fences expired execution authority when the
// causal event budget refuses the branch. It emits no runnable Event or retry
// Timer; a fresh authorized manual retry is required to clear this hold.
func rejectExecutionTimeoutInTx(tx storage.Tx, now time.Time, event domain.Event) error {
	if event.Type != domain.TypeExecutionTimeout || event.ExecutionID == "" {
		return nil
	}
	state, err := attemptState(tx, event.ExecutionID)
	if err != nil {
		return err
	}
	matches, err := executionTimeoutMatchesInTx(tx, event, state)
	if err != nil || !matches {
		return err
	}
	x, err := tx.Execution(event.ExecutionID)
	if err != nil {
		return err
	}
	if x.State.Terminal() {
		return nil
	}
	if now.Before(state.Deadline) {
		return storage.ErrInvalid
	}
	old, err := retryState(tx, x.WorkID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if old.TimerID != "" {
		timer, e := tx.Timer(old.TimerID)
		if e == nil {
			if e = tx.DeleteTimer(timer.ID, timer.Revision); e != nil {
				return e
			}
		} else if !errors.Is(e, storage.ErrNotFound) {
			return e
		}
	}
	result := extension.Result{Outcome: domain.FailedOutcome(domain.FailureTimeout, "execution timed out; causal continuation refused")}
	x.State = domain.ExecutionFailed
	x.Outcome = &result.Outcome
	if err = tx.PutExecution(x, x.Revision); err != nil {
		return err
	}
	w, err := tx.Work(x.WorkID)
	if err != nil {
		return err
	}
	w.State = domain.WorkReady
	if err = tx.PutWork(w, w.Revision); err != nil {
		return err
	}
	state.Excluded = false
	state.LaunchState, state.Origin = "timed_out", &byHost
	state.carryUsage()
	state.Result = &result
	if err = putAttemptState(tx, state); err != nil {
		return err
	}
	boundary, err := tx.LatestSequence()
	if err != nil {
		return err
	}
	retry := RetryState{WorkID: w.ID, FailedExecutionID: x.ID, Binding: x.ExecutorBinding, FailureCount: old.FailureCount + 1, FailureSequence: boundary, Blocked: true, BlockedReason: "causal_rejection"}
	if err = returnInputsInTx(tx, x, state, nil, &retry); err != nil {
		return err
	}
	if err = putJSON(tx, retryNamespace, identity(string(w.ID)), retry); err != nil {
		return err
	}
	return childFailedInTx(tx, now, x.ID)
}

// ProcessExecutionTimeout applies an accepted deadline Event under current
// attempt authority. Recovery of an expired lease occurs outside transactions;
// it never launches a replacement. The control audit uses an empty routed Work
// association so earlier unrouted runnable input cannot delay lease fencing;
// immutable Event.WorkID/ExecutionID retain the target association.
func (s *Scheduler) ProcessExecutionTimeout(ctx context.Context, eventID domain.ID) error {
	var event domain.AcceptedEvent
	var state AttemptState
	var x domain.Execution
	var stale bool
	err := s.transact(ctx, nil, func(tx storage.Tx) error {
		stale = false
		var e error
		event, e = tx.Event(eventID)
		if e != nil {
			return e
		}
		if event.Routed {
			return nil
		}
		if event.Event.Type != domain.TypeExecutionTimeout || event.Event.ExecutionID == "" {
			return storage.ErrInvalid
		}
		x, e = tx.Execution(event.Event.ExecutionID)
		if e != nil {
			return e
		}
		state, e = attemptState(tx, x.ID)
		if e != nil {
			return e
		}
		matches, e := executionTimeoutMatchesInTx(tx, event.Event, state)
		if e != nil {
			return e
		}
		if !matches || x.State != domain.ExecutionRunning {
			stale = true
			return tx.MarkRouted(eventID, "", "stale_execution_timeout")
		}
		acceptedScope, e := scopeForEvent(tx, event)
		if e != nil {
			return e
		}
		if acceptedScope != state.ScopeID {
			return storage.ErrConflict
		}
		if s.now().Before(state.Deadline) {
			return storage.ErrInvalid
		}
		return nil
	})
	if err != nil || event.Routed || stale {
		return err
	}
	if x.State.Terminal() {
		return s.transact(ctx, nil, func(tx storage.Tx) error { return tx.MarkRouted(eventID, "", "stale_execution_timeout") })
	}
	now := s.now()
	if x.Lease.Owner == "" || !now.Before(x.Lease.ExpiresAt) {
		// Recovery here only regains authority to time the attempt out, so
		// it adopts whatever there is rather than relaunching.
		recovered, e := s.claimRecovery(ctx, x.ID, false)
		if e == nil {
			recovered, e = s.Launch(ctx, recovered)
		}
		// Timing it out takes only the lease, which the recovery holds. The
		// process it couldn't adopt is stopped as any ended attempt's is.
		if e != nil && !errors.Is(e, ErrAdoptionPending) {
			// Recovery may have atomically failed an unverifiable attempt. Its durable
			// hold and retry policy remain authoritative; timeout cannot resurrect it.
			if errors.Is(e, extension.ErrNotAdoptable) || errors.Is(e, ErrExecutorCall) {
				var terminal bool
				inspectErr := s.transact(ctx, nil, func(tx storage.Tx) error {
					latest, readErr := tx.Execution(x.ID)
					if readErr != nil {
						return readErr
					}
					terminal = latest.State.Terminal()
					if terminal {
						return tx.MarkRouted(eventID, "", "stale_execution_timeout")
					}
					return nil
				})
				if inspectErr != nil {
					return inspectErr
				}
				if terminal {
					return nil
				}
			}
			return e
		}
		x = recovered.Request.Execution
		x.Lease.Owner = recovered.Lease.Owner
		x.Lease.Epoch = recovered.Lease.Epoch
	} else if x.Lease.Owner != s.options.Owner {
		return storage.ErrClaimed
	}
	ref := domain.LeaseRef{ExecutionID: x.ID, Owner: x.Lease.Owner, Epoch: x.Lease.Epoch}
	var intent string
	err = s.transact(ctx, &ref, func(tx storage.Tx) error {
		intent = ""
		a, e := tx.Event(eventID)
		if e != nil {
			return e
		}
		if a.Routed {
			return nil
		}
		current, e := attemptState(tx, x.ID)
		if e != nil {
			return e
		}
		matches, e := executionTimeoutMatchesInTx(tx, a.Event, current)
		if e != nil {
			return e
		}
		if !matches {
			return tx.MarkRouted(eventID, "", "stale_execution_timeout")
		}
		if s.now().Before(current.Deadline) {
			return storage.ErrInvalid
		}
		execution, e := tx.Execution(x.ID)
		if e != nil {
			return e
		}
		intent, e = s.expireInTx(tx, execution, current, a)
		return e
	})
	if err == nil && intent != "" {
		// Dispatch now rather than on the host's next pass; the attempt is
		// already fenced, so its holder stops the process either way.
		_ = s.DispatchControl(ctx, intent)
	}
	return err
}

// Turn-limit dispositions of a core.execution.timeout Event: the turn was
// ended and the Work continues, or the attempt failed.
const (
	RoutedTurnLimit        = "turn_time_limit"
	RoutedExecutionTimeout = "execution_timeout"
)

// endsTurnAtLimit says whether a deadline ends the attempt's turn rather
// than failing it (#564): the attempt was pinned with interrupt and resume
// and its executor can be interrupted. The core asks only the pinned
// capabilities, never what kind of executor it is.
func (s *Scheduler) endsTurnAtLimit(state AttemptState) bool {
	if !state.Capabilities.Interrupt || !state.Capabilities.Resume {
		return false
	}
	executor, err := s.executorFor(state)
	if err != nil {
		return false
	}
	_, ok := executor.(extension.InterruptExecutor)
	return ok
}

// expireInTx applies an accepted deadline Event to the running attempt it
// times. An attempt that can be interrupted and resumed has its turn ended
// through the interrupt path: it is fenced (cancelled, with the Event as
// its InterruptEventID), the Event is queued as the Work's next input so
// the next attempt carries on with it, and no failure is counted or backoff
// waited. It returns the interrupt intent for the caller to dispatch once
// the transaction commits. Any other attempt fails under retry policy.
func (s *Scheduler) expireInTx(tx storage.Tx, x domain.Execution, state AttemptState, event domain.AcceptedEvent) (string, error) {
	if err := CancelExecutionDeadlineInTx(tx, x.ID); err != nil {
		return "", err
	}
	if !s.endsTurnAtLimit(state) {
		result := extension.Result{Outcome: domain.FailedOutcome(domain.FailureTimeout, "execution timed out")}
		state.Excluded = false
		state.LaunchState, state.Origin = "timed_out", &byHost
		state.carryUsage()
		state.Result = &result
		if err := putAttemptState(tx, state); err != nil {
			return "", err
		}
		if err := s.failureInTx(tx, x, result, s.now()); err != nil {
			return "", err
		}
		return "", tx.MarkRouted(event.Event.ID, "", RoutedExecutionTimeout)
	}
	if state.LaunchState == "launching" || state.LaunchState == "resuming" {
		// The time went on the launch, so nothing was given the turn's
		// input: the next attempt is, before the deadline's Event.
		unread, err := unreadInputsInTx(tx, state, nil)
		if err != nil {
			return "", err
		}
		if _, err = requeueInputsInTx(tx, x.WorkID, x.ID, unread); err != nil {
			return "", err
		}
	}
	state.LaunchState = "turn_time_limit"
	w, err := fenceInterruptInTx(tx, &x, &state, event.Event.ID)
	if err != nil {
		return "", err
	}
	if err = putJSON(tx, queueNamespace, queueKey(w.ID, event.Sequence), QueuedInput{EventID: event.Event.ID, Sequence: event.Sequence, Binding: x.ExecutorBinding}); err != nil {
		return "", err
	}
	if err = tx.MarkRouted(event.Event.ID, w.ID, RoutedTurnLimit); err != nil {
		return "", err
	}
	// The deadline is the runtime's own control, with no input of its own
	// to fall back on: like an operator's interrupt, a failed dispatch
	// never takes the binding's control_error_fallback (whose drop would
	// discard the queued deadline Event).
	intent := ControlIntent{ID: identity(string(event.Event.ID), string(x.ID), fmt.Sprint(x.Lease.Epoch), "interrupt"), EventID: event.Event.ID, WorkID: w.ID, ExecutionID: x.ID, Epoch: x.Lease.Epoch, Policy: "interrupt", Binding: x.ExecutorBinding, Operator: true}
	if err = putJSON(tx, intentNamespace, intent.ID, intent); err != nil {
		return "", err
	}
	// Fenced here, atomically with the deadline, so the dispatch only
	// delivers the interrupt to the process.
	if err = putJSON(tx, controlNamespace, intent.ID, ControlState{IntentID: intent.ID, Fenced: true}); err != nil {
		return "", err
	}
	return intent.ID, nil
}

type PollDiagnostic struct {
	ID   domain.ID
	Code string
	// Detail says more where the error does in words safe to show an operator
	// (NotRunningError).
	Detail string
}
type SchedulerPoll struct {
	Timers []TimerFire
	// Recovered are the attempts the pass recovered: launched by Poll,
	// claimed but not yet launched by PollClaims.
	Recovered   []Attempt
	Diagnostics []PollDiagnostic
	// Stops are the finished attempts whose stop is unconfirmed and whose
	// follow-up is due: the host stops each at its epoch and confirms it
	// (ConfirmStopped), and the runtime hands it over again, with backoff,
	// until it is confirmed.
	Stops []StopDue
}

// RecoveryDiagnostic is the poll diagnostic code for a recovery's error
// ("" when the error is not one a pass reports and carries on from).
func RecoveryDiagnostic(err error) string { return pollDiagnostic(err) }

// DiagnosticExtensionNotRunning is the code of ErrExtensionNotRunning: the one
// a call to an extension that isn't running is refused with.
const DiagnosticExtensionNotRunning = "extension_not_running"

// WaitingFor is what a start refused with ErrExtensionNotRunning waits for, ""
// for any other error.
func WaitingFor(err error) string {
	var down *NotRunningError
	if errors.As(err, &down) {
		return down.Waiting
	}
	return ""
}

func rotateIDs(ids []domain.ID, cursor string, limit int) []domain.ID {
	sort.Slice(ids, func(i, j int) bool {
		a, b := string(ids[i]), string(ids[j])
		aa, bb := a > cursor, b > cursor
		if aa != bb {
			return aa
		}
		return a < b
	})
	if len(ids) > limit {
		ids = ids[:limit]
	}
	return ids
}
func pollDiagnostic(err error) string {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, part := range joined.Unwrap() {
			if pollDiagnostic(part) == "" {
				return ""
			}
		}
	}
	switch {
	case errors.Is(err, storage.ErrConflict):
		return "identity_or_revision_conflict"
	case errors.Is(err, storage.ErrInvalid):
		return "invalid_state"
	case errors.Is(err, storage.ErrNotFound):
		return "not_found"
	case errors.Is(err, storage.ErrClaimed), errors.Is(err, storage.ErrLeaseLost):
		return "authority_unavailable"
	case errors.Is(err, ErrNotEligible):
		return "not_eligible"
	case errors.Is(err, ErrExtensionNotRunning):
		return DiagnosticExtensionNotRunning
	case errors.Is(err, extension.ErrUnsupported):
		return "executor_unavailable"
	case errors.Is(err, ErrAdoptionPending):
		return "adoption_pending"
	case errors.Is(err, extension.ErrNotAdoptable), errors.Is(err, ErrExecutorCall):
		return "executor_recovery_failed"
	}
	return ""
}

// Poll performs bounded host-driven passes for due timers, the scheduler's
// own accepted Events (SchedulerEvent), active Waits, expired leases and the
// stop follow-ups of finished, unconfirmed attempts. Each pass uses a durable fair cursor.
// Recovered handles are returned for host observation; Poll never blocks in Wait.
func (s *Scheduler) Poll(ctx context.Context, timers *Timers, limit int) (SchedulerPoll, error) {
	return s.poll(ctx, timers, limit, true)
}

// PollClaims is Poll for a host that launches recoveries itself, off its
// pass and holding each lease from its claim: Recovered are claimed
// (ClaimRecovery) but not launched, and the host calls Launch on each.
func (s *Scheduler) PollClaims(ctx context.Context, timers *Timers, limit int) (SchedulerPoll, error) {
	return s.poll(ctx, timers, limit, false)
}

func (s *Scheduler) poll(ctx context.Context, timers *Timers, limit int, launch bool) (result SchedulerPoll, err error) {
	if timers == nil || limit < 1 || limit > 200 {
		return result, storage.ErrInvalid
	}
	result.Timers, err = timers.Due(ctx, limit)
	if err != nil {
		return result, err
	}
	if err = s.transact(ctx, nil, indexUnexcluded); err != nil {
		return result, err
	}
	phases := []string{"events", "waits", "executions"}
	for _, phase := range phases {
		var ids []domain.ID
		// Choosing the phase's items only reads, and each item's own
		// transaction checks it again, so the choice reads a View, off
		// the writer lock (#1033).
		err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
			ids = nil
			var cursor string
			e := getJSON(tx, timerNamespace, "poll_"+phase, &cursor)
			if e != nil && !errors.Is(e, storage.ErrNotFound) {
				return e
			}
			switch phase {
			case "events":
				events, e := tx.UnroutedOfType(schedulerEventTypes)
				if e != nil {
					return e
				}
				for _, a := range events {
					ids = append(ids, a.Event.ID)
				}
			case "waits":
				waits, e := tx.ActiveWaits()
				if e != nil {
					return e
				}
				for _, w := range waits {
					ids = append(ids, w.ID)
				}
			case "executions":
				xs, e := tx.LiveExecutions()
				if e != nil {
					return e
				}
				for _, x := range xs {
					if x.State == domain.ExecutionRunning && (x.Lease.Owner == "" || !s.now().Before(x.Lease.ExpiresAt)) {
						ids = append(ids, x.ID)
					}
				}
			}
			ids = rotateIDs(ids, cursor, limit)
			return nil
		})
		if err != nil {
			return result, err
		}
		// The cursor moves past each item as it is handled, and is written
		// once the phase stops, however it stops, rather than in a
		// transaction of its own after every item. A crash before then
		// only starts the phase's round again from where it last began:
		// its items are each checked again, so none is handled twice.
		var last domain.ID
		saveCursor := func() error {
			if last == "" {
				return nil
			}
			return s.transact(ctx, nil, func(tx storage.Tx) error { return putJSON(tx, timerNamespace, "poll_"+phase, string(last)) })
		}
		for _, id := range ids {
			var itemErr error
			switch phase {
			case "events":
				var a domain.AcceptedEvent
				itemErr = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error { var e error; a, e = tx.Event(id); return e })
				if itemErr == nil {
					itemErr = s.processEvent(ctx, a.Event)
				}
			case "waits":
				itemErr = s.Wake(ctx, id)
			case "executions":
				var recovered Attempt
				if launch {
					recovered, itemErr = s.Recover(ctx, id)
				} else {
					recovered, itemErr = s.ClaimRecovery(ctx, id)
				}
				if itemErr == nil {
					result.Recovered = append(result.Recovered, recovered)
				}
			}
			if itemErr != nil {
				code := pollDiagnostic(itemErr)
				if code == "" {
					if e := saveCursor(); e != nil {
						return result, errors.Join(itemErr, e)
					}
					return result, itemErr
				}
				result.Diagnostics = append(result.Diagnostics, PollDiagnostic{ID: id, Code: code, Detail: WaitingFor(itemErr)})
			}
			last = id
		}
		if err = saveCursor(); err != nil {
			return result, err
		}
	}
	result.Stops, err = s.dueStops(ctx, limit)
	return result, err
}
