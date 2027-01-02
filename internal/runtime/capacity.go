package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Capacity holds (#702). A container provider whose pool is full refuses a
// launch with extension.ErrNoCapacity. Nothing ran and nothing is wrong, so
// the host returns the claim instead of failing the attempt: the inputs go
// back on the queue, the budget charge is refunded, the retry count is left
// alone, and the Work is held with a hold of kind "capacity", recorded by a
// core.capacity.held Event. A Timer armed with the hold fires at the
// provider's hinted time or the host's backoff; its core.capacity.due Event
// ends the hold with a core.capacity.released Event, and the next pass tries
// again. An operator's release tries again at once, and the Timer then finds
// the hold gone and does nothing.
//
// The hold keeps whose capacity it waits for, why and until when, as the
// refusal gave them (Hold.Capacity, #1678, #1848). The end of the cause is
// never cut to the next try's time: trying at least hourly finds a cause lifted
// early, and a person who waits wants the whole time.
//
// When the provider said its containers in use were why, the hold names it
// (Hold.Provider), and the host ends the hold of the Work that has waited
// longest as soon as it removes one (WakeCapacity, #1294). The Timer stays
// for room that comes free where the host can't see it. A try made before the
// Timer was due, by a wake or an operator, isn't one the backoff asked for:
// refused, it leaves the count of refusals alone and never moves the Timer
// later, or a run of wasted wakes would hold the Work for longer than none.
//
// A refused fresh attempt ends as cancelled, since an Execution can't go
// back to pending; a refused resume goes back to parked, the same attempt.
// The refusal is recorded in the attempt state, whose launch stays launching
// or resuming with nothing pinned: an attempt that loses its daemon before
// the claim is returned is relaunched (relaunchable), so it spends no retry.

const (
	// HoldKindCapacity marks a hold placed because a container provider had
	// no room for the launch.
	HoldKindCapacity = "capacity"

	// typeCapacityDue is the Event a capacity hold's Timer fires.
	typeCapacityDue = "core.capacity.due"

	capacityBackoffBase = 30 * time.Second
	capacityBackoffMax  = 5 * time.Minute
	// capacityHintMin and capacityHintMax bound a provider's RetryAt, so a
	// hint can neither spin the scheduler nor park Work out of reach.
	capacityHintMin = 5 * time.Second
	capacityHintMax = time.Hour

	maxCapacityReason = 500

	// capacityLaunchState is the LaunchState of a fresh attempt ended by a
	// refusal. It tells one from a cancelled attempt: client.Run.NoCapacity
	// reads it.
	capacityLaunchState = "no_capacity"
)

// ErrContainerCapacity is a launch refused because the container provider
// had no room: the claim was returned and the Work is held.
var ErrContainerCapacity = fmt.Errorf("%w: held for container capacity", ErrNotEligible)

// StartCharge is what a claim took for its start, so a launch refused for
// capacity can give it back: when it was charged, whether it was a new
// attempt, and the budget release whose one-turn pass it used, if any. A
// start gate's pass needs no giving back: a gate only asks about a Work's
// first attempt, which the refused attempt was.
type StartCharge struct {
	At         time.Time
	NewAttempt bool      `json:",omitempty"`
	BudgetPass domain.ID `json:",omitempty"`
	// LimitPass is the operator's release that let the start past its
	// account's usage limit, if one did.
	LimitPass domain.ID `json:",omitempty"`
	// OutagePass is the outage the start was let past (outage.go), if one was.
	OutagePass string `json:",omitempty"`
	// FinishingSlot is the scope whose limit the start went over as a
	// finishing turn (finishing.go), if it went over one.
	FinishingSlot domain.ID `json:",omitempty"`
}

// capacityDue is the data of a core.capacity.due Event: the hold it ends.
type capacityDue struct {
	HeldEventID domain.ID `json:"held_event_id"`
	Execution   domain.ID `json:"execution"`
	Refusals    int       `json:"refusals"`
	// Executor says the executor's extension refused rather than a container
	// provider, so the release names the same capacity as the hold.
	Executor bool `json:"executor,omitempty"`
}

// capacityNoun names what a capacity hold is waiting on in the Work's history.
func capacityNoun(executor bool) string {
	if executor {
		return "executor"
	}
	return "container"
}

// CapacityHold is what a capacity hold waits for.
type CapacityHold struct {
	// Of is whose capacity it is: "container" for a container provider's,
	// "executor" for the executor's own. "" on a hold an earlier version placed.
	Of string `json:"of,omitempty"`
	// Refusal is the refusal's text for an operator, whether or not a code says
	// that the person who asked may see it too.
	Refusal string `json:"refusal,omitempty"`
	// ReasonCode is the refusal's own word for why and Detail its text, which
	// the code says is fit to show to the person who asked. A refusal that
	// named no code has neither.
	ReasonCode string `json:"reason_code,omitempty"`
	Detail     string `json:"detail,omitempty"`
	// RetryAt is when the launch is next tried, and EndsAt when the cause
	// ends, nil when the refusal didn't say.
	RetryAt time.Time  `json:"retry_at"`
	EndsAt  *time.Time `json:"ends_at,omitempty"`
}

// capacityHold is what the hold for refusal keeps. A code that isn't one is
// left out, and its text with it. An end that has passed says nothing about a
// cause that still stands.
func capacityHold(refusal *extension.NoCapacityError, detail string, now, retryAt time.Time) *CapacityHold {
	h := &CapacityHold{Of: capacityNoun(refusal.Executor), Refusal: detail, RetryAt: retryAt}
	if domain.ValidTurnStatus(refusal.ReasonCode) {
		h.ReasonCode, h.Detail = refusal.ReasonCode, detail
	}
	if refusal.EndsAt != nil && refusal.EndsAt.After(now) {
		ends := refusal.EndsAt.UTC()
		h.EndsAt = &ends
	}
	return h
}

// CapacityNotice is the data of a core.capacity.* Event.
type CapacityNotice struct {
	Reason     string     `json:"reason"`
	Execution  domain.ID  `json:"execution,omitempty"`
	Refusals   int        `json:"refusals,omitempty"`
	RetryAt    *time.Time `json:"retry_at,omitempty"`
	ReasonCode string     `json:"reason_code,omitempty"`
	EndsAt     *time.Time `json:"ends_at,omitempty"`
}

// capacityDelay is how long to hold after the n-th refusal in a row: the
// provider's hint, bounded, or a doubling backoff.
func capacityDelay(now time.Time, hint *time.Time, n int) time.Duration {
	if hint != nil {
		return min(max(hint.Sub(now), capacityHintMin), capacityHintMax)
	}
	delay := capacityBackoffBase
	for i := 1; i < n && delay < capacityBackoffMax; i++ {
		delay *= 2
	}
	return min(delay, capacityBackoffMax)
}

func capacityEventInTx(tx storage.Tx, now time.Time, w domain.Work, typ string, n CapacityNotice) (domain.ID, error) {
	data, _ := json.Marshal(n)
	delivery := strings.TrimPrefix(typ, "core.capacity.") + "/" + identity(string(w.ID), now.UTC().Format(time.RFC3339Nano), string(n.Execution), strconv.Itoa(n.Refusals))
	e := domain.Event{ID: domain.ID("capacity-" + delivery), Type: typ, Source: "core.capacity", DeliveryID: delivery, WorkID: w.ID, OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: "core.capacity.v1", Data: data}}
	accepted, _, err := AcceptInTx(tx, w.ScopeID, e)
	if err != nil {
		return "", err
	}
	return accepted.Event.ID, tx.MarkRouted(accepted.Event.ID, "", "control")
}

// requeueInputsInTx puts the inputs this claim took (claimed, the attempt's
// InputEventIDs) back on the Work's queue: the launch never saw them. What
// the execution consumed in earlier segments it has handled, and stays
// consumed.
func requeueInputsInTx(tx storage.Tx, work, execution domain.ID, claimed []domain.ID) ([]QueuedInput, error) {
	rows, err := tx.List(consumedNamespace, identity(string(work))+"/")
	if err != nil {
		return nil, err
	}
	suffix := "/" + identity(string(execution))
	var inputs []QueuedInput
	for _, row := range rows {
		if !strings.HasSuffix(row.Key, suffix) {
			continue
		}
		var consumed struct {
			Input       QueuedInput
			ExecutionID domain.ID
		}
		if err = getJSON(tx, consumedNamespace, row.Key, &consumed); err != nil {
			return nil, err
		}
		if !slices.Contains(claimed, consumed.Input.EventID) {
			continue
		}
		if err = putJSON(tx, queueNamespace, queueKey(work, consumed.Input.Sequence), consumed.Input); err != nil {
			return nil, err
		}
		if err = tx.Delete(consumedNamespace, row.Key); err != nil {
			return nil, err
		}
		inputs = append(inputs, consumed.Input)
	}
	return inputs, nil
}

// refundBudgetInTx gives back what a start took: one turn, one attempt for
// a new attempt, from the ledgers of the moment it was charged, never below
// zero, and the budget release's pass it used.
func refundBudgetInTx(tx storage.Tx, charge *StartCharge, budgets []Budget, w domain.Work, binding string) error {
	if charge == nil {
		return nil
	}
	if charge.BudgetPass != "" {
		if err := putJSON(tx, budgetPassNamespace, identity(string(w.ID)), charge.BudgetPass); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	c, err := chargedForInTx(tx, budgets, w, binding)
	if err != nil {
		return err
	}
	for _, b := range c.budgets(budgets) {
		key := b.ledgerKey(c, charge.At)
		if seen[key] {
			continue
		}
		seen[key] = true
		l, err := ledgerInTx(tx, key)
		if err != nil {
			return err
		}
		after := make(ledger, len(l))
		for unit, v := range l {
			after[unit] = v
		}
		after["turns"] = max(after["turns"]-1, 0)
		if charge.NewAttempt {
			after["attempts"] = max(after["attempts"]-1, 0)
		}
		if err = putJSON(tx, budgetLedgerNamespace, key, after); err != nil {
			return err
		}
	}
	return nil
}

// returnClaimInTx gives back the claim of attempt x, whose launch was refused
// before anything ran, and returns its ready Work for the caller to hold. The
// inputs it took are back on the queue, what its start was charged and let past
// is given back and the retry count is as it was. A fresh attempt ends as
// cancelled with launchState, since an Execution can't go back to pending; one
// that was resuming is parked again, with its wake ready, and parked is its
// outcome's summary if its wait left none.
func (s *Scheduler) returnClaimInTx(tx storage.Tx, now time.Time, x domain.Execution, state AttemptState, launchState, parked string) (domain.Work, error) {
	w, err := tx.Work(x.WorkID)
	if err != nil {
		return w, err
	}
	if err = CancelExecutionDeadlineInTx(tx, x.ID); err != nil {
		return w, err
	}
	inputs, err := requeueInputsInTx(tx, w.ID, x.ID, state.InputEventIDs)
	if err != nil {
		return w, err
	}
	if err = refundBudgetInTx(tx, state.StartCharge, s.options.Budgets, w, state.Binding.Name); err != nil {
		return w, err
	}
	if c := state.StartCharge; c != nil && c.LimitPass != "" {
		// The refused start never tried the limit it was let past.
		if err = putJSON(tx, limitPassNamespace, identity(string(w.ID)), c.LimitPass); err != nil {
			return w, err
		}
	}
	if c := state.StartCharge; c != nil && c.OutagePass != "" {
		if err = putJSON(tx, outagePassNamespace, identity(string(w.ID)), c.OutagePass); err != nil {
			return w, err
		}
	}
	state.StartCharge, state.NoCapacity = nil, nil
	state.Excluded, state.Deadline = true, time.Time{}
	n := len(state.Segments)
	// An attempt that has parked before was resuming.
	if state.WaitID != "" {
		// Back to parked, with its wake ready again: the segment never ran.
		if n > 0 && state.Segments[n-1].EndedAt == nil {
			state.Segments = state.Segments[:n-1]
		}
		outcome := domain.Outcome{Kind: domain.OutcomeWaiting, Summary: parked}
		if state.Result != nil && state.Result.Outcome.Kind == domain.OutcomeWaiting {
			outcome = state.Result.Outcome
		}
		x.State, x.Outcome = domain.ExecutionParked, &outcome
		state.LaunchState = "waiting"
		if state.WakeEventID != "" {
			binding := x.ExecutorBinding
			for _, in := range inputs {
				if in.EventID == state.WakeEventID {
					binding = in.Binding
				}
			}
			if err = putJSON(tx, wakeReadyNamespace, identity(string(w.ID)), wakeReady{WaitID: state.WaitID, ExecutionID: x.ID, EventID: state.WakeEventID, Binding: binding}); err != nil {
				return w, err
			}
			state.WakeEventID = ""
		}
	} else {
		if n > 0 && state.Segments[n-1].EndedAt == nil {
			state.Segments[n-1].Unmetered = true
		}
		state.endSegment(now, false)
		x.State, x.Outcome = domain.ExecutionCancelled, nil
		state.LaunchState = launchState
	}
	if err = tx.PutExecution(x, x.Revision); err != nil {
		return w, err
	}
	if err = putAttemptState(tx, state); err != nil {
		return w, err
	}
	w.State = domain.WorkReady
	if err = tx.PutWork(w, w.Revision); err != nil {
		return w, err
	}
	return tx.Work(w.ID)
}

// holdForCapacity returns a refused attempt's claim and holds its Work. It
// is fenced by the attempt's lease.
func (s *Scheduler) holdForCapacity(ctx context.Context, ref domain.LeaseRef, refusal *extension.NoCapacityError) error {
	return s.transact(ctx, &ref, func(tx storage.Tx) error {
		now := s.now()
		x, err := tx.Execution(ref.ExecutionID)
		if err != nil {
			return err
		}
		state, err := attemptState(tx, x.ID)
		if err != nil {
			return err
		}
		refusals, due, err := priorRefusalsInTx(tx, x, state)
		if err != nil {
			return err
		}
		early := due != nil && now.Before(*due)
		if !early {
			refusals++
		}
		retryAt := now.Add(capacityDelay(now, refusal.RetryAt, refusals)).UTC()
		if early && due.Before(retryAt) {
			retryAt = *due
		}
		state.CapacityRefusals, state.CapacityRetryAt = refusals, &retryAt
		w, err := s.returnClaimInTx(tx, now, x, state, capacityLaunchState, "held for "+capacityNoun(refusal.Executor)+" capacity")
		if err != nil {
			return err
		}
		// A hold someone else placed meanwhile stands: it says when the
		// Work may start.
		if _, held, e := HoldInTx(tx, w.ID); e != nil {
			return e
		} else if held {
			return nil
		}
		detail := strings.ToValidUTF8(refusal.Reason, "")
		if len(detail) > maxCapacityReason {
			detail = strings.ToValidUTF8(detail[:maxCapacityReason], "")
		}
		noun := capacityNoun(refusal.Executor)
		reason := "Waiting for " + noun + " capacity"
		if detail != "" {
			reason += ": " + detail
		}
		reason += ". Next try at " + clockText(retryAt, now) + "."
		waits := capacityHold(refusal, detail, now, retryAt)
		event, err := capacityEventInTx(tx, now, w, domain.EventCapacityHeld, CapacityNotice{Reason: reason, Execution: x.ID, Refusals: refusals, RetryAt: &retryAt, ReasonCode: waits.ReasonCode, EndsAt: waits.EndsAt})
		if err != nil {
			return err
		}
		hold := Hold{EventID: event, Reason: reason, At: now.UTC(), Kind: HoldKindCapacity, Capacity: waits}
		if refusal.InUse {
			hold.Provider = refusal.Provider
		}
		if err = putJSON(tx, holdNamespace, identity(string(w.ID)), hold); err != nil {
			return err
		}
		if err = armCapacityTimerInTx(tx, w, x.ID, event, refusals, refusal.Executor, retryAt); err != nil {
			return err
		}
		// Advance the revision, as an operator hold does, so views see it.
		current, err := tx.Work(w.ID)
		if err != nil {
			return err
		}
		return tx.PutWork(current, current.Revision)
	})
}

// priorRefusalsInTx is the Work's run of refusals before this one, and when
// the last of them was to be tried again: the attempt's own for a resume, the
// attempt before's when that one was refused too. A launch that gets a
// container ends the run.
func priorRefusalsInTx(tx storage.Tx, x domain.Execution, state AttemptState) (int, *time.Time, error) {
	if state.WaitID != "" {
		return state.CapacityRefusals, state.CapacityRetryAt, nil
	}
	before := storage.KeyOf(x)
	xs, err := tx.QueryExecutions(storage.ExecutionQuery{WorkID: x.WorkID, Order: storage.ExecutionAttemptDesc, After: &before, Limit: 1})
	if err != nil || len(xs) == 0 {
		return 0, nil, err
	}
	prior, err := attemptState(tx, xs[0].ID)
	if errors.Is(err, storage.ErrNotFound) {
		return 0, nil, nil
	}
	if err != nil || prior.LaunchState != capacityLaunchState {
		return 0, nil, err
	}
	return prior.CapacityRefusals, prior.CapacityRetryAt, nil
}

// capacityTimerID is the Timer that ends work's capacity hold.
func capacityTimerID(work domain.ID) domain.ID { return domain.ID("capacity/" + string(work)) }

// capacityDueEventID is the Event that Timer fires for the hold event
// recorded.
func capacityDueEventID(event domain.ID) domain.ID {
	return domain.ID("capacity-due/" + identity(string(event)))
}

// armCapacityTimerInTx arms the Timer that ends the hold event recorded,
// replacing one left by a hold an operator released early.
func armCapacityTimerInTx(tx storage.Tx, w domain.Work, execution, event domain.ID, refusals int, executor bool, at time.Time) error {
	if _, err := disarmCapacityTimerInTx(tx, w.ID); err != nil {
		return err
	}
	id := capacityTimerID(w.ID)
	data, err := json.Marshal(capacityDue{HeldEventID: event, Execution: execution, Refusals: refusals, Executor: executor})
	if err != nil {
		return err
	}
	return tx.PutTimer(domain.Timer{ID: id, FireAt: at, Event: domain.Event{ID: capacityDueEventID(event), Type: typeCapacityDue, Source: "core.capacity", DeliveryID: "due/" + identity(string(event)), OccurredAt: at, ReceivedAt: at, CausationID: event, WorkID: w.ID, Data: domain.Payload{Schema: "core.capacity.due.v1", Data: data}}}, 0)
}

// disarmCapacityTimerInTx takes away the Timer of work's capacity hold and
// returns what it would have ended; nothing when none is armed.
func disarmCapacityTimerInTx(tx storage.Tx, work domain.ID) (due capacityDue, err error) {
	old, err := tx.Timer(capacityTimerID(work))
	if errors.Is(err, storage.ErrNotFound) {
		return due, nil
	}
	if err != nil {
		return due, err
	}
	if err = json.Unmarshal(old.Event.Data.Data, &due); err != nil {
		return due, storage.ErrInvalid
	}
	if err = tx.DeleteTimer(old.ID, old.Revision); err != nil {
		return due, err
	}
	return due, tx.Delete(timerNamespace, timerKey(old.ID))
}

// endCapacityHoldInTx ends w's capacity hold, and says why in its history.
func endCapacityHoldInTx(tx storage.Tx, now time.Time, w domain.Work, due capacityDue, reason string) error {
	if err := tx.Delete(holdNamespace, identity(string(w.ID))); err != nil {
		return err
	}
	if _, err := capacityEventInTx(tx, now, w, domain.EventCapacityReleased, CapacityNotice{Reason: reason, Execution: due.Execution, Refusals: due.Refusals}); err != nil {
		return err
	}
	return tx.PutWork(w, w.Revision)
}

// WakeCapacity ends the capacity holds of up to n Works, for as many
// containers the host has removed from provider, and returns them. They are
// the first, in the order starts are claimed in (StartOrderInTx), of the
// Work held because the provider's containers were in use (Hold.Provider).
// While the daemon drains it wakes none, since nothing would start.
func (s *Scheduler) WakeCapacity(ctx context.Context, provider string, n int) ([]domain.ID, error) {
	var waiting []domain.ID
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		waiting = nil
		if _, draining, err := DrainInTx(tx); err != nil || draining {
			return err
		}
		rows, err := tx.List(holdNamespace, "")
		if err != nil {
			return err
		}
		held := map[string]bool{}
		for _, row := range rows {
			var h Hold
			if err = json.Unmarshal(row.Value, &h); err != nil {
				return err
			}
			if h.waitsFor(provider) {
				held[row.Key] = true
			}
		}
		// Usually nothing waits, so the rest is read only when something does.
		if len(held) == 0 {
			return nil
		}
		works, err := tx.LiveWorks()
		if err != nil {
			return err
		}
		order, err := s.StartOrderInTx(tx, works)
		if err != nil {
			return err
		}
		for _, id := range order.Held {
			if held[identity(string(id))] {
				waiting = append(waiting, id)
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var woken []domain.ID
	for _, id := range waiting {
		if len(woken) == n {
			break
		}
		ended := false
		if err := s.transact(ctx, nil, func(tx storage.Tx) error {
			ended = false
			h, held, err := HoldInTx(tx, id)
			if err != nil || !held || !h.waitsFor(provider) {
				return err
			}
			w, err := tx.Work(id)
			if err != nil || w.State.Terminal() {
				return err
			}
			due, err := disarmCapacityTimerInTx(tx, id)
			if err != nil {
				return err
			}
			ended = true
			return endCapacityHoldInTx(tx, s.now(), w, due, "A container was freed. Trying for container capacity again.")
		}); err != nil {
			return woken, err
		}
		if ended {
			woken = append(woken, id)
		}
	}
	return woken, nil
}

// CapacityProvider is the container provider whose containers in use Work is
// held for, "" when it is held for anything else or not at all.
func (s *Scheduler) CapacityProvider(ctx context.Context, work domain.ID) (provider string, err error) {
	err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		h, _, err := HoldInTx(tx, work)
		provider = h.Provider
		return err
	})
	return provider, err
}

// ProcessCapacityDue consumes a capacity hold's fired Timer Event. It ends
// the hold the Event names; a hold since released or replaced, or Work
// since finished, is left as it is.
func (s *Scheduler) ProcessCapacityDue(ctx context.Context, eventID domain.ID) error {
	return s.transact(ctx, nil, func(tx storage.Tx) error {
		a, err := tx.Event(eventID)
		if err != nil {
			return err
		}
		if a.Event.Type != typeCapacityDue || a.Event.WorkID == "" {
			return storage.ErrInvalid
		}
		if a.Routed {
			return nil
		}
		var due capacityDue
		if err = json.Unmarshal(a.Event.Data.Data, &due); err != nil {
			return storage.ErrInvalid
		}
		w, err := tx.Work(a.Event.WorkID)
		if err != nil {
			return err
		}
		h, held, err := HoldInTx(tx, w.ID)
		if err != nil {
			return err
		}
		if w.State.Terminal() || !held || h.Kind != HoldKindCapacity || h.EventID != due.HeldEventID {
			return tx.MarkRouted(eventID, w.ID, "stale_capacity")
		}
		if err = endCapacityHoldInTx(tx, s.now(), w, due, "Trying for "+capacityNoun(due.Executor)+" capacity again."); err != nil {
			return err
		}
		return tx.MarkRouted(eventID, w.ID, "capacity")
	})
}

// recordRefusal keeps a launch's refusal in its attempt state, with the
// launch still launching or resuming, so it survives this daemon.
func recordRefusal(state *AttemptState, r *extension.NoCapacityError) {
	state.NoCapacity = r
	state.LaunchState = "launching"
	if state.WaitID != "" {
		state.LaunchState = "resuming"
	}
}
