package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

const retryNamespace = "core.scheduler.eligibility"

// retryDueType is the type of the Event an automatic retry's Timer fires.
const retryDueType = extension.TypeRetryDue
const retryEventsNamespace = "core.scheduler.retry.events"

// permanentFailure is the BlockedReason of Work whose attempt failed in a
// way its executor says trying again can't cure (extension.Result.Permanent).
const permanentFailure = "permanent_failure"

var ErrNotEligible = errors.New("work is not eligible for an attempt")

type RetryPolicy struct {
	MaxAttempts          int
	Delays               []time.Duration
	TerminalOnExhaustion bool
}

func normalizeRetryPolicy(p RetryPolicy) (RetryPolicy, error) {
	if p.MaxAttempts == 0 {
		if p.Delays != nil {
			p.MaxAttempts = len(p.Delays) + 1
		} else {
			p.MaxAttempts = 3
		}
	}
	if p.MaxAttempts < 1 || p.MaxAttempts > 101 {
		return p, storage.ErrInvalid
	}
	if p.Delays == nil {
		p.Delays = make([]time.Duration, p.MaxAttempts-1)
		for i := range p.Delays {
			p.Delays[i] = time.Duration(i+1) * 5 * time.Minute
		}
	}
	if len(p.Delays) != p.MaxAttempts-1 {
		return p, storage.ErrInvalid
	}
	p.Delays = append([]time.Duration(nil), p.Delays...)
	for _, delay := range p.Delays {
		if delay <= 0 || delay > 365*24*time.Hour {
			return p, storage.ErrInvalid
		}
	}
	return p, nil
}

// The margin a retry leaves past a known reset: a quarter of the wait,
// within these bounds.
const (
	minRetryMargin = 2 * time.Second
	maxRetryMargin = 2 * time.Minute
)

// RetryHint is generic executor classification: when a retryable limit
// lifts, or that nobody knows.
type RetryHint = extension.RetryHint
type RetryHintProvider = extension.RetryHintProvider

// RetryDelay is how long to wait after the Work's failures-th consecutive
// failure, one carrying the hint. A known reset is retried a margin after it,
// scaled to the wait so a reset seconds away is retried seconds after it. A
// Work that had already failed gets the whole margin: resets that keep
// coming too soon neither spend its budget in seconds nor retry standing
// Work, which has no budget, in a tight loop. A reset already past, however
// long ago (the host slept through it), has lifted: only the margin is left
// to wait. An unknown reset waits thirty minutes. It reports false for a hint
// that says nothing usable (a zero reset, or one a year or more away), which
// the caller treats as no hint.
func RetryDelay(now time.Time, h RetryHint, failures int) (time.Duration, bool) {
	if h.ResetAt == nil {
		return 30 * time.Minute, true
	}
	wait := max(h.ResetAt.Sub(now), 0)
	if h.ResetAt.IsZero() || wait > 365*24*time.Hour-maxRetryMargin {
		return 0, false
	}
	if failures > 1 {
		return wait + maxRetryMargin, true
	}
	return wait + min(max(wait/4, minRetryMargin), maxRetryMargin), true
}

type RetryState struct {
	WorkID, FailedExecutionID domain.ID
	Binding                   string
	FailureCount              int
	FailureSequence           uint64
	Blocked, Exhausted        bool
	BlockedReason             string
	EligibleAt                time.Time
	TimerID, RetryEventID     domain.ID
	// Returned is the input FailedExecutionID left for the next attempt:
	// what it was started with, less what its executor says it took in
	// (returnInputsInTx). It is back on the Work's queue, unless Kept.
	Returned []domain.ID `json:",omitempty"`
	// Kept says Returned isn't on the queue: the failure armed no retry, and
	// queued input would start one. An operator's retry puts it back.
	Kept bool `json:",omitempty"`
	// ReturnedTrigger is the one of Returned the failed attempt was for,
	// which its retry is for too.
	ReturnedTrigger domain.ID `json:",omitempty"`
}

func retryState(tx storage.Tx, work domain.ID) (RetryState, error) {
	var state RetryState
	err := getJSON(tx, retryNamespace, identity(string(work)), &state)
	return state, err
}

// RetryStateInTx is what the runtime will do about work's latest failure,
// and false when it has none (its latest attempt didn't fail).
func RetryStateInTx(tx storage.Tx, work domain.ID) (RetryState, bool, error) {
	state, err := retryState(tx, work)
	if errors.Is(err, storage.ErrNotFound) {
		return RetryState{}, false, nil
	}
	return state, err == nil, err
}
func retryEligibleInTx(tx storage.Tx, work domain.ID) error {
	if err := heldInTx(tx, work); err != nil {
		return err
	}
	state, err := retryState(tx, work)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if state.Blocked || state.Exhausted {
		return ErrNotEligible
	}
	return nil
}

// returnedKeysInTx is how much input the last failure of each Work it keeps
// from starting put back on the queue, by the identity its retry state is
// filed under, in one read. Work that has none there is left out.
func returnedKeysInTx(tx storage.Tx) (map[string]int, error) {
	rows, err := tx.List(retryNamespace, "")
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, row := range rows {
		var state RetryState
		if err = json.Unmarshal(row.Value, &state); err != nil {
			return nil, err
		}
		if (state.Blocked || state.Exhausted) && !state.Kept && len(state.Returned) > 0 {
			out[row.Key] = len(state.Returned)
		}
	}
	return out, nil
}
func resetRetryInTx(tx storage.Tx, work domain.ID) error {
	state, err := retryState(tx, work)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if state.TimerID != "" {
		timer, er := tx.Timer(state.TimerID)
		if er == nil {
			if er = tx.DeleteTimer(timer.ID, timer.Revision); er != nil {
				return er
			}
			if er = tx.Delete(timerNamespace, timerKey(timer.ID)); er != nil {
				return er
			}
		} else if !errors.Is(er, storage.ErrNotFound) {
			return er
		}
	}
	return tx.Delete(retryNamespace, identity(string(work)))
}

// retriesSpent reports whether state is Work whose automatic retries are
// spent, which only a retry or renewing input starts again. An operator's
// cancellation and a causal refusal block it for another reason.
func (state RetryState) retriesSpent() bool {
	return state.Exhausted && (state.BlockedReason == "" || state.BlockedReason == permanentFailure)
}

// renewRetryInTx gives Work whose automatic retries are spent a fresh retry
// budget for input a, which asked for one (extension.RouteDecision.Renew),
// and reports whether it did. Input accepted before the failure renews
// nothing, as a manual retry from before it doesn't. A hold is its own
// record, so held Work stays held.
func renewRetryInTx(tx storage.Tx, work domain.ID, a domain.AcceptedEvent) (bool, error) {
	state, err := retryState(tx, work)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !state.retriesSpent() || a.Sequence <= state.FailureSequence {
		return false, nil
	}
	// The rest of the record stays: it fences a duplicate failure of the
	// same attempt. The input's ID links the renewal to it in telemetry.
	state.Blocked, state.Exhausted, state.BlockedReason, state.FailureCount = false, false, "", 0
	state.TimerID, state.EligibleAt, state.RetryEventID = "", time.Time{}, a.Event.ID
	return true, putJSON(tx, retryNamespace, identity(string(work)), state)
}
func (s *Scheduler) failureInTx(tx storage.Tx, x domain.Execution, result extension.Result, now time.Time) error {
	return s.failureWithHintInTx(tx, x, result, now, nil)
}
func (s *Scheduler) failureWithHintInTx(tx storage.Tx, x domain.Execution, result extension.Result, now time.Time, hint *RetryHint) error {
	if err := withoutReleased(tx, x.ID, &result); err != nil {
		return err
	}
	policy := s.options.Retry
	pinned, pinErr := attemptState(tx, x.ID)
	if pinErr == nil && pinned.Retry.MaxAttempts != 0 {
		policy = pinned.Retry
	} else if pinErr != nil && !errors.Is(pinErr, storage.ErrNotFound) {
		return pinErr
	}
	policy, err := normalizeRetryPolicy(policy)
	if err != nil {
		return err
	}
	old, err := retryState(tx, x.WorkID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	failures := old.FailureCount + 1
	var hinted time.Duration
	if hint != nil {
		// A hint only says when to retry, so a bad one never costs the
		// result: the failure is retried as one without a hint.
		var ok bool
		if hinted, ok = RetryDelay(now, *hint, failures); !ok {
			hint = nil
		}
	}
	if old.FailedExecutionID == x.ID {
		return storage.ErrConflict
	}
	w, err := tx.Work(x.WorkID)
	if err != nil {
		return err
	}
	result.Outcome.Kind = domain.OutcomeFailed
	x.State = domain.ExecutionFailed
	x.Outcome = &result.Outcome
	publishArtifacts(&x, result.Artifacts)
	if err = tx.PutExecution(x, x.Revision); err != nil {
		return err
	}
	if err = stageFinishedInTx(tx, x.ID); err != nil {
		return err
	}
	failureSequence, err := tx.LatestSequence()
	if err != nil {
		return err
	}
	state := RetryState{FailureSequence: failureSequence, WorkID: w.ID, FailedExecutionID: x.ID, Binding: x.ExecutorBinding, FailureCount: failures, Blocked: true, Exhausted: failures >= policy.MaxAttempts, TimerID: domain.ID("retry/" + string(w.ID))}
	standing := s.options.WorkKinds[w.Kind].Standing
	retryable := !standing || hint != nil
	if standing && hint == nil {
		// Standing Work arms no automatic budget retry: its next routed
		// input is its next attempt. The record still fences a duplicate
		// failure.
		state.Blocked, state.Exhausted, state.TimerID = false, false, ""
	} else if standing {
		// An executor's retry hint is honoured for every Work kind (05-02):
		// it is the executor saying when to try again, not a failure budget,
		// so standing Work is never exhausted by it.
		state.Exhausted = false
	}
	if result.Permanent && !standing {
		// The executor says trying again would fail the same way (a
		// misconfigured binding or resource): spend the budget now rather
		// than arm retries that cannot help, and say so: one failure of a
		// longer budget is otherwise indistinguishable from a policy bug. A
		// manual retry still runs, and clears the reason.
		state.Exhausted, state.BlockedReason = true, permanentFailure
	}
	w.State = domain.WorkReady
	if state.Exhausted && policy.TerminalOnExhaustion {
		w.State = domain.WorkFailed
	}
	if !w.State.Terminal() {
		if err = returnInputsInTx(tx, x, pinned, result.ConsumedInputs, &state); err != nil {
			return err
		}
	}
	if err = tx.PutWork(w, w.Revision); err != nil {
		return err
	}
	if err = workEndedInTx(tx, now, w); err != nil {
		return err
	}
	if old.TimerID != "" {
		timer, er := tx.Timer(old.TimerID)
		if er == nil {
			if er = tx.DeleteTimer(timer.ID, timer.Revision); er != nil {
				return er
			}
			if er = tx.Delete(timerNamespace, timerKey(timer.ID)); er != nil {
				return er
			}
		} else if !errors.Is(er, storage.ErrNotFound) {
			return er
		}
	}
	retried := !state.Exhausted && retryable
	if retried {
		var delay time.Duration
		if hint != nil {
			delay = hinted
		} else {
			delay = policy.Delays[failures-1]
		}
		state.EligibleAt = now.Add(delay)
		state.RetryEventID = domain.ID("retry-event/" + identity(string(x.ID)))
		data, er := json.Marshal(struct{ WorkID, FailedExecutionID domain.ID }{w.ID, x.ID})
		if er != nil {
			return er
		}
		trigger, er := executionTriggerInTx(tx, x)
		if er != nil {
			return er
		}
		event := domain.Event{ID: state.RetryEventID, Type: retryDueType, Source: extension.RetrySource, DeliveryID: "due/" + string(x.ID), OccurredAt: state.EligibleAt, ReceivedAt: state.EligibleAt, CausationID: trigger, WorkID: w.ID, Data: domain.Payload{Schema: "core.retry.due.v1", Data: data}}
		if err = tx.PutTimer(domain.Timer{ID: state.TimerID, FireAt: state.EligibleAt, Event: event}, 0); err != nil {
			return err
		}
	}
	if err = putJSON(tx, retryNamespace, identity(string(w.ID)), state); err != nil {
		return err
	}
	if !retried && !state.Blocked {
		// Standing Work isn't blocked, so what is queued starts it again.
		queued, err := pendingInputs(tx, w.ID)
		if err != nil {
			return err
		}
		retried = len(queued) > 0
	}
	if !retried {
		if err = childFailedInTx(tx, now, x.ID); err != nil {
			return err
		}
	}
	return s.turnEndedInTx(tx, x, now)
}

// asksRetry reports whether an Event of a type asks for an attempt after a
// failure. The attempt it started has answered it.
func asksRetry(eventType string) bool {
	return eventType == retryDueType || eventType == typeRetryRequested || eventType == typeManualRetry
}

// returnInputsInTx leaves for the next attempt the input that x, which failed
// or was cancelled, was started with (#1409), and notes it in state, x's own,
// in place of what an earlier attempt left there. An executor that has the
// input where its next attempt goes on from (a conversation it resumes) names
// it in its result's ConsumedInputs. Everything else goes back: input nothing
// was given, because the launch failed first, and input whose executor can't
// say or remembers nothing, as a new process doesn't. Presenting input twice
// is recoverable and losing it is not. It goes back in its place, before
// anything accepted since. When state doesn't keep the Work from starting, it
// stays off the queue, where it would start an attempt nothing asked for.
func returnInputsInTx(tx storage.Tx, x domain.Execution, attempt AttemptState, consumed []domain.ID, state *RetryState) (err error) {
	state.ReturnedTrigger, state.Kept = "", false
	if state.Returned, err = unreadInputsInTx(tx, attempt, consumed); err != nil || len(state.Returned) == 0 {
		return err
	}
	if trigger := cmp.Or(attempt.RetriedTriggerID, attempt.CurrentTriggerID); slices.Contains(state.Returned, trigger) {
		state.ReturnedTrigger = trigger
	}
	if state.Kept = !state.Blocked && !state.Exhausted; state.Kept {
		return nil
	}
	_, err = requeueInputsInTx(tx, x.WorkID, x.ID, state.Returned)
	return err
}

// unreadInputsInTx is what attempt was started with that consumed doesn't
// name, but for a retry it was started by, which it has answered.
func unreadInputsInTx(tx storage.Tx, attempt AttemptState, consumed []domain.ID) (unread []domain.ID, err error) {
	for _, id := range attempt.InputEventIDs {
		if slices.Contains(consumed, id) {
			continue
		}
		a, err := tx.Event(id)
		if err != nil {
			return nil, err
		}
		if !asksRetry(a.Event.Type) {
			unread = append(unread, id)
		}
	}
	return unread, nil
}

// requeueKeptInTx puts the input a failure kept off the queue back on it, for
// the retry an operator asked for, on the binding that retry runs on.
func requeueKeptInTx(tx storage.Tx, state *RetryState) error {
	if !state.Kept {
		return nil
	}
	inputs, err := requeueInputsInTx(tx, state.WorkID, state.FailedExecutionID, state.Returned)
	if err != nil {
		return err
	}
	for _, in := range inputs {
		in.Binding = state.Binding
		if err = putJSON(tx, queueNamespace, queueKey(state.WorkID, in.Sequence), in); err != nil {
			return err
		}
	}
	state.Kept = false
	return nil
}

// startsAttempt is the one of inputs, a Work's queue in order, that starts
// its next attempt: the oldest that came since its last failure, such as the
// retry coming due, and the oldest of all when there is none. What the
// failure put back goes with it. retried is the one of those the attempt is
// for, "" when that is the input that starts it.
func startsAttempt(inputs []QueuedInput, failed RetryState) (input QueuedInput, retried domain.ID) {
	input = inputs[0]
	for _, in := range inputs {
		if !slices.Contains(failed.Returned, in.EventID) {
			input = in
			break
		}
	}
	if failed.ReturnedTrigger != input.EventID && slices.ContainsFunc(inputs, func(in QueuedInput) bool { return in.EventID == failed.ReturnedTrigger }) {
		retried = failed.ReturnedTrigger
	}
	return input, retried
}

// ProcessRetry consumes an accepted trusted retry Event. Timer dispatch must
// first use AcceptDerivedInTx and remove the timer atomically; a due clock alone
// cannot make Work eligible. The B05 operator family and B04 family are aliases.
func (s *Scheduler) ProcessRetry(ctx context.Context, eventID domain.ID) error {
	return s.transact(ctx, nil, func(tx storage.Tx) error {
		a, err := tx.Event(eventID)
		if err != nil {
			return err
		}
		if !asksRetry(a.Event.Type) {
			return storage.ErrInvalid
		}
		manual := a.Event.Type != retryDueType
		if a.Event.WorkID == "" {
			return storage.ErrInvalid
		}
		work, err := tx.Work(a.Event.WorkID)
		if err != nil {
			return err
		}
		if acceptedScope, er := scopeForEvent(tx, a); er != nil {
			return er
		} else if acceptedScope != work.ScopeID {
			return storage.ErrConflict
		}
		var prior domain.ID
		err = getJSON(tx, retryEventsNamespace, identity(string(eventID)), &prior)
		if err == nil {
			return nil
		}
		if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		if a.Routed && a.Disposition == routedStaleRetry {
			return nil
		}
		state, err := retryState(tx, work.ID)
		if errors.Is(err, storage.ErrNotFound) || work.State.Terminal() {
			return tx.MarkRouted(eventID, work.ID, routedStaleRetry)
		}
		if err != nil {
			return err
		}
		if manual && a.Sequence <= state.FailureSequence {
			return tx.MarkRouted(eventID, work.ID, routedStaleRetry)
		}
		if !manual && eventID != state.RetryEventID {
			return tx.MarkRouted(eventID, work.ID, routedStaleRetry)
		}
		if !manual && s.now().Before(state.EligibleAt) {
			return ErrNotEligible
		}
		// An operator's retry asks for an attempt after the failure. With one
		// live or parked already, another retry got there first and it has
		// what it asked for: settle it, since unrouted it would hold back the
		// Work's later input, the input that ends a Wait included.
		unmet := func() error {
			if manual {
				return tx.MarkRouted(eventID, work.ID, routedStaleRetry)
			}
			return ErrNotEligible
		}
		if x, err := unfinishedAttemptInTx(tx, work.ID); err != nil {
			return err
		} else if x != nil {
			return unmet()
		}
		waits, err := tx.ListWaits(work.ID)
		if err != nil {
			return err
		}
		for _, wait := range waits {
			if wait.State == domain.WaitActive {
				return unmet()
			}
		}
		if a.Routed {
			return storage.ErrConflict
		}
		if state.TimerID != "" {
			timer, er := tx.Timer(state.TimerID)
			if er == nil {
				if er = tx.DeleteTimer(timer.ID, timer.Revision); er != nil {
					return er
				}
			} else if !errors.Is(er, storage.ErrNotFound) {
				return er
			}
		}
		state.Blocked = false
		state.BlockedReason = ""
		state.Exhausted = false
		state.TimerID = ""
		state.RetryEventID = ""
		state.EligibleAt = time.Time{}
		if manual {
			state.FailureCount = 0
		}
		if err = requeueKeptInTx(tx, &state); err != nil {
			return err
		}
		if err = putJSON(tx, retryNamespace, identity(string(work.ID)), state); err != nil {
			return err
		}
		if err = putJSON(tx, retryEventsNamespace, identity(string(eventID)), state.FailedExecutionID); err != nil {
			return err
		}
		if err = putJSON(tx, queueNamespace, queueKey(work.ID, a.Sequence), QueuedInput{EventID: eventID, Sequence: a.Sequence, Binding: state.Binding}); err != nil {
			return err
		}
		return tx.MarkRouted(eventID, work.ID, routedRetry)
	})
}
func (s *Scheduler) RetryStatus(ctx context.Context, work domain.ID) (state RetryState, err error) {
	err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error { var er error; state, er = retryState(tx, work); return er })
	return
}
