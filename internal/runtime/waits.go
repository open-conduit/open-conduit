package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

const waitNamespace = "core.waits"
const wakeReadyNamespace = "core.waits.ready"

// waitTimeoutType is the type of a Wait's timeout timer's Event.
const waitTimeoutType = domain.TypeWaitTimeout
const subscriptionNamespace = "core.waits.subscriptions"

// subscriptionSource is the source of the alias Events dependency
// subscriptions publish to their Wait.
const subscriptionSource = "core.subscription"

// ErrDependencyFilterUnavailable is what every DependencyFilterError is
// (errors.Is): an extension's dependency filter could not answer about an
// Event (it timed out, its process was restarting, or it failed on it).
var ErrDependencyFilterUnavailable = errors.New("dependency filter unavailable")

// A subscription whose filter can't answer about an Event stops before it
// and is asked again on later passes. While the filter can't be reached it
// holds for as long as that lasts: an outage never passes a one-time
// occurrence by. Only when the live extension itself fails on the Event
// (extension.ErrFilterFailed), on at least failedPasses passes over at least
// failedFor, does it pass the Event by as a non-match and record that, so an
// Event the filter always fails on can't hold the wait for good.
const (
	failedPasses = 20
	failedFor    = time.Hour
)

// DependencyFilterError names a subscription whose dependency filter could
// not answer about an Event in a subscription pass. Held: the subscription
// stopped before the Event and asks again on a later pass. Otherwise it
// gave up after the bounds and passed the Event by. ReconcileSubscriptions
// returns them joined (errors.Join), each errors.Is
// ErrDependencyFilterUnavailable.
type DependencyFilterError struct {
	WaitID, WorkID domain.ID
	// Namespace is the registration whose filter was asked; Label the
	// dependency (for example "pr:12:merged").
	Namespace, Label string
	EventID          domain.ID
	Sequence         uint64
	// Passes is how many passes have asked about the Event, since Since;
	// Failures how many of them the extension answered with a failure of
	// its own (extension.ErrFilterFailed), which alone count towards
	// passing it by.
	Passes, Failures int
	Since            time.Time
	// Unreachable: this time the filter couldn't be reached at all, so the
	// pass asks the namespace's filter no more.
	Unreachable bool
	Held        bool
	Err         error
}

func (e *DependencyFilterError) Error() string {
	what := "holds " + string(e.WaitID) + " before"
	if !e.Held {
		what = "gave up and passed by"
	}
	return fmt.Sprintf("%s: %s's filter for %s could not answer about %s (sequence %d, %d passes since %s, %d of them its own failure); %s it: %v", ErrDependencyFilterUnavailable, e.Namespace, e.Label, e.EventID, e.Sequence, e.Passes, e.Since.UTC().Format(time.RFC3339), e.Failures, what, e.Err)
}

func (e *DependencyFilterError) Unwrap() []error {
	return []error{ErrDependencyFilterUnavailable, e.Err}
}

const pendingSubscriptionNamespace = "core.waits.pending_subscriptions"

// pendingSubscriptions are a registered Wait's translated dependencies not
// yet installed. Registration persists them atomically with the Wait, so a
// crash before installation only delays it to the next reconcile pass;
// installation backscans source history, so nothing is missed meanwhile.
type pendingSubscriptions struct {
	WaitID   domain.ID
	Requests []SubscriptionRequest
}

// RefusedDependency is a dependency of a Wait that can never be installed,
// and why: nothing it names will wake the Wait.
type RefusedDependency struct {
	ID        string
	Label     string `json:",omitempty"`
	AliasType string
	Reason    string
}

// errSubscriptionRefused is a conflict no later pass can cure: an ID already
// taken by another request, or a source in another scope than the request
// names. Any other storage.ErrConflict (a scope a config apply is changing) is
// a race, and the next pass tries again.
var errSubscriptionRefused = fmt.Errorf("%w: the subscription does not match its source", storage.ErrConflict)

type waitMetadata struct {
	Timer   domain.Timer
	Binding string
	// Blocked is set when the causal limits refused, for good, the wait's
	// timeout, a dependency's Event or the wake bridge, or when none of its
	// dependencies could be installed and nothing else can wake it. The Work
	// is then held with Reason until an operator releases it, which clears
	// Blocked and records the release as Released, the parent of the next
	// wake.
	Blocked  bool
	Reason   string    `json:",omitempty"`
	Released domain.ID `json:",omitempty"`
	// RetryAt is when a wake the per-minute causal budget refused is tried
	// again.
	RetryAt time.Time `json:",omitzero"`
	// Refused are the dependencies that could not be installed. Dependencies
	// are those to install once a Blocked wait is released.
	Refused      []RefusedDependency   `json:",omitempty"`
	Dependencies []SubscriptionRequest `json:",omitempty"`
	// Scanned is the highest accepted sequence a wake scan has already
	// evaluated without finding a winner. Whether an Event wakes the Wait
	// never changes once it has been judged (its key, type and origin are
	// fixed, and consumed input stays consumed), so the next scan starts
	// after it and a wait that stays active reads only what arrived since.
	Scanned uint64 `json:",omitempty"`
	// Cancelled is the sequence of the operator's Event that cancelled the
	// attempt parked on the Wait, and the Wait with it. An Event accepted
	// after it came when the Wait was over (awaitedInTx).
	Cancelled uint64 `json:",omitempty"`
}
type wakeReady struct {
	WaitID, ExecutionID, EventID domain.ID
	Binding                      string
}

// executionTriggerInTx preserves immutable Execution.TriggerID while derived
// activity follows the most recent accepted wake/continuation trigger.
func executionTriggerInTx(tx storage.Tx, x domain.Execution) (domain.ID, error) {
	state, err := attemptState(tx, x.ID)
	if errors.Is(err, storage.ErrNotFound) {
		return x.TriggerID, nil
	}
	if err != nil {
		return "", err
	}
	if state.CausalTriggerID != "" {
		return state.CausalTriggerID, nil
	}
	if state.CurrentTriggerID != "" {
		return state.CurrentTriggerID, nil
	}
	return x.TriggerID, nil
}

// Wait atomically releases authority, registers an owned-key predicate and scans
// accepted history strictly after the acknowledged observation watermark.
// This is trusted host authority after a finished or cooperative suspension
// acknowledgement, not proof derived from an untrusted toolbelt request.
func (s *Scheduler) Wait(ctx context.Context, ref domain.LeaseRef, wait domain.Wait, resume bool) error {
	return s.WaitWithResult(ctx, ref, wait, resume, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeWaiting}})
}

// WaitWithResult publishes the waiting outcome and artifact references in the
// same transition as registration. Terminal waiting history is immutable.
func (s *Scheduler) WaitWithResult(ctx context.Context, ref domain.LeaseRef, wait domain.Wait, resume bool, result extension.Result) error {
	if result.Outcome.Kind != domain.OutcomeWaiting {
		return extension.ErrInvalid
	}
	if err := extension.ValidateResult(result); err != nil {
		return err
	}
	return s.transact(ctx, &ref, func(tx storage.Tx) error { return s.waitInTx(tx, ref, wait, resume, result) })
}

// registerDeclaredWait applies a toolbelt wait declaration after the trusted
// host observed the segment finish or suspend. The timeout timer is armed in
// the same registration transaction. Resume-capable executors park.
func (s *Scheduler) registerDeclaredWait(ctx context.Context, ref domain.LeaseRef, declared ToolbeltDeclaration, result extension.Result) error {
	return s.transact(ctx, &ref, func(tx storage.Tx) error {
		state, err := attemptState(tx, ref.ExecutionID)
		if err != nil {
			return err
		}
		if declared.Timer != nil {
			if err = armDeclaredTimerInTx(tx, s.now(), state.ScopeID, *declared.Timer); err != nil {
				return err
			}
		}
		if err = s.waitInTx(tx, ref, *declared.Wait, state.Capabilities.Resume, result); err != nil {
			return err
		}
		if len(declared.Subscriptions) == 0 {
			return nil
		}
		current, err := tx.Wait(declared.Wait.ID)
		if err != nil || current.State != domain.WaitActive {
			return err // an own-key match already woke it: nothing to install
		}
		requests, err := withUnreadInTx(tx, current, declared.Subscriptions)
		if err != nil {
			return err
		}
		return putJSON(tx, pendingSubscriptionNamespace, identity(string(declared.Wait.ID)), pendingSubscriptions{WaitID: declared.Wait.ID, Requests: requests})
	})
}

// withUnreadInTx is wait's dependencies, each that counts only "from now"
// (SubscriptionRequest.After) also given the Work's own unread input it is
// about. Such input was accepted before the wait was asked for, but it came
// too late for the turn: after its prompt was made, or to a process that
// wasn't shown to have taken it in. To the Work it is as new as whatever
// comes next, and nothing brings it again, so a dependency that passed it by
// would leave it unread for as long as the Work waits (#1520). It is read
// once what the turn did take in is consumed.
func withUnreadInTx(tx storage.Tx, wait domain.Wait, requests []SubscriptionRequest) ([]SubscriptionRequest, error) {
	if !slices.ContainsFunc(requests, func(r SubscriptionRequest) bool { return r.After > wait.AfterSequence }) {
		return requests, nil
	}
	inputs, err := UnreadInputsInTx(tx, wait.WorkID)
	if err != nil || len(inputs) == 0 {
		return requests, err
	}
	requests = slices.Clone(requests)
	for _, in := range inputs {
		if in.Sequence <= wait.AfterSequence && !in.Late && !in.Unrouted {
			continue // what the turn already had
		}
		a, err := tx.Event(in.EventID)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for i := range requests {
			r := &requests[i]
			if in.Sequence > r.After || a.Event.CorrelationKey == nil || *a.Event.CorrelationKey != r.SourceKey || len(r.Types) > 0 && !slices.Contains(r.Types, a.Event.Type) {
				continue
			}
			r.Unread = append(r.Unread, in.Sequence)
		}
	}
	return requests, nil
}

// installPendingSubscriptions installs registered Waits' translated
// dependencies through Subscribe (authorization, atomic install and
// backscan). One that can never be installed is recorded on its Wait
// (refuseDependenciesInTx); anything else leaves the entry for the next pass,
// a conflict with a config apply included. A blocked Wait keeps its own until
// it is released. It installs at least one, then stops at limit or once more
// answers false.
func (s *Scheduler) installPendingSubscriptions(ctx context.Context, limit int, more func() bool) error {
	var rows []storage.Entry
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		var er error
		rows, er = tx.List(pendingSubscriptionNamespace, "")
		return er
	}); err != nil {
		return err
	}
	for i, row := range rows {
		if i >= limit || i > 0 && !more() {
			break
		}
		var p pendingSubscriptions
		if err := json.Unmarshal(row.Value, &p); err != nil {
			return err
		}
		var refused []RefusedDependency
		var requests []SubscriptionRequest
		var active bool
		if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
			w, er := tx.Wait(p.WaitID)
			active = er == nil && w.State == domain.WaitActive
			if errors.Is(er, storage.ErrNotFound) {
				return nil
			}
			return er
		}); err != nil {
			return err
		}
		for active && len(p.Requests) > 0 {
			err := s.Subscribe(ctx, p.Requests[0])
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			if err != nil {
				reason := dependencyRefusal(err)
				if reason == "" {
					break // transient, or the Wait is blocked or over
				}
				refused = append(refused, RefusedDependency{ID: p.Requests[0].ID, Label: p.Requests[0].Label, AliasType: p.Requests[0].AliasType, Reason: reason})
				requests = append(requests, p.Requests[0])
			}
			p.Requests = p.Requests[1:]
		}
		if err := s.transact(ctx, nil, func(tx storage.Tx) error {
			return s.settlePendingInTx(tx, row.Key, p, refused, requests)
		}); err != nil {
			return err
		}
	}
	return nil
}

// errWaitOver is a subscription for a Wait that is no longer active.
var errWaitOver = fmt.Errorf("%w: the wait is over", storage.ErrInvalid)

// dependencyRefusal is the code for an error Subscribe can never get past, or
// "" when the next pass may.
func dependencyRefusal(err error) string {
	switch {
	case errors.Is(err, errWaitOver), errors.Is(err, ErrCausalRejected):
		return ""
	case errors.Is(err, extension.ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, errSubscriptionRefused):
		return "conflict"
	case errors.Is(err, storage.ErrInvalid):
		return "invalid"
	case errors.Is(err, storage.ErrNotFound):
		return "source_not_found"
	}
	return ""
}

// settlePendingInTx records what a pass made of a Wait's pending
// dependencies: p holds those still to install, refused those that can't be
// (requests, in the same order).
func (s *Scheduler) settlePendingInTx(tx storage.Tx, key string, p pendingSubscriptions, refused []RefusedDependency, requests []SubscriptionRequest) error {
	drop := func() error {
		if err := tx.Delete(pendingSubscriptionNamespace, key); err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		return nil
	}
	wait, err := tx.Wait(p.WaitID)
	if errors.Is(err, storage.ErrNotFound) || err == nil && wait.State != domain.WaitActive {
		return drop()
	}
	if err != nil {
		return err
	}
	work, err := tx.Work(wait.WorkID)
	if err != nil {
		return err
	}
	if work.State.Terminal() {
		return drop()
	}
	var meta waitMetadata
	if err = getJSON(tx, waitNamespace, identity(string(wait.ID)), &meta); err != nil {
		return err
	}
	if meta.Blocked || len(p.Requests) == 0 {
		if err = drop(); err != nil {
			return err
		}
	} else if err = putJSON(tx, pendingSubscriptionNamespace, key, p); err != nil {
		return err
	}
	if meta.Blocked {
		meta.Dependencies = append(meta.Dependencies, append(p.Requests, requests...)...)
		return putJSON(tx, waitNamespace, identity(string(wait.ID)), meta)
	}
	if len(refused) == 0 {
		return nil
	}
	return refuseDependenciesInTx(tx, s.now(), work, wait, meta, refused, requests)
}

// refuseDependenciesInTx records dependencies that can't be installed on
// their Wait and, with a root core.wait.dependency_refused Event, in the
// Work's history. When nothing else can wake the Wait the Work is held, and
// releasing it tries them again.
func refuseDependenciesInTx(tx storage.Tx, now time.Time, work domain.Work, wait domain.Wait, meta waitMetadata, refused []RefusedDependency, requests []SubscriptionRequest) error {
	names := make([]string, len(refused))
	for i, r := range refused {
		names[i] = r.String()
		meta.Refused = slices.DeleteFunc(meta.Refused, func(old RefusedDependency) bool { return old.ID == r.ID })
	}
	meta.Refused = append(meta.Refused, refused...)
	if err := putJSON(tx, waitNamespace, identity(string(wait.ID)), meta); err != nil {
		return err
	}
	able, err := wakeableInTx(tx, wait, meta, subscribedWaits(tx))
	if err != nil {
		return err
	}
	if !able {
		meta.Dependencies = append(meta.Dependencies, requests...)
		return stopWaitInTx(tx, now, work, wait, meta, "", "it can't wait on "+strings.Join(names, ", ")+", and nothing else can wake it; release the hold to try again")
	}
	data, _ := json.Marshal(struct {
		WaitID  domain.ID
		Refused []RefusedDependency
	}{wait.ID, refused})
	delivery := "dependency-refused/" + identity(string(wait.ID), string(meta.Released), string(data))
	accepted, _, err := AcceptInTx(tx, work.ScopeID, domain.Event{ID: domain.ID("wait-" + delivery), Type: "core.wait.dependency_refused", Source: "core.wait", DeliveryID: delivery, WorkID: work.ID, OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: "core.wait.dependency_refused.v1", Data: data}})
	if err != nil || accepted.Routed {
		return err
	}
	return tx.MarkRouted(accepted.Event.ID, "", "control")
}

func (r RefusedDependency) String() string {
	name := r.Label
	if name == "" {
		name = r.ID
	}
	return name + " (" + r.Reason + ")"
}

// wakeableInTx reports whether anything can still wake an active Wait: its
// timeout, a dependency installed or to be, or input on one of its keys of a
// type that isn't only a refused dependency's alias. subscribed is tx's
// subscribedWaits, shared by a caller that asks about many Waits.
func wakeableInTx(tx storage.Tx, wait domain.Wait, meta waitMetadata, subscribed func() (map[domain.ID]bool, error)) (bool, error) {
	if meta.Timer.ID != "" {
		if _, err := tx.Timer(meta.Timer.ID); err == nil {
			return true, nil
		} else if !errors.Is(err, storage.ErrNotFound) {
			return false, err
		}
		if _, err := tx.Event(meta.Timer.Event.ID); err == nil {
			return true, nil
		} else if !errors.Is(err, storage.ErrNotFound) {
			return false, err
		}
	}
	if len(wait.Match.Keys) == 0 {
		return false, nil
	}
	if len(wait.Match.Types) == 0 {
		return true, nil
	}
	if _, err := tx.Get(pendingSubscriptionNamespace, identity(string(wait.ID))); err == nil {
		return true, nil
	} else if !errors.Is(err, storage.ErrNotFound) {
		return false, err
	}
	for _, typ := range wait.Match.Types {
		if !slices.ContainsFunc(meta.Refused, func(r RefusedDependency) bool { return r.AliasType == typ }) {
			return true, nil
		}
	}
	waits, err := subscribed()
	return waits[wait.ID], err
}

// subscribedWaits returns the Waits with an active subscription. It reads
// every one in the store, so it does that once, when first asked.
func subscribedWaits(tx storage.Tx) func() (map[domain.ID]bool, error) {
	return sync.OnceValues(func() (map[domain.ID]bool, error) {
		active, err := activeSubscriptionsInTx(tx)
		if err != nil {
			return nil, err
		}
		waits := make(map[domain.ID]bool, len(active))
		for _, a := range active {
			waits[a.sub.Request.WaitID] = true
		}
		return waits, nil
	})
}

func (s *Scheduler) waitInTx(tx storage.Tx, ref domain.LeaseRef, wait domain.Wait, resume bool, result extension.Result) error {
	if err := withoutReleased(tx, ref.ExecutionID, &result); err != nil {
		return err
	}
	{
		x, err := tx.Execution(ref.ExecutionID)
		if err != nil {
			return err
		}
		work, err := tx.Work(x.WorkID)
		if err != nil {
			return err
		}
		state, err := attemptState(tx, x.ID)
		if err != nil {
			return err
		}
		if wait.ID == "" || wait.WorkID != "" && wait.WorkID != work.ID || wait.ExecutionID != "" && wait.ExecutionID != x.ID || wait.Revision != 0 || wait.WakeEventID != "" || wait.State != "" && wait.State != domain.WaitActive {
			return storage.ErrInvalid
		}
		if resume && !state.Capabilities.Resume {
			return extension.ErrUnsupported
		}
		max, err := tx.LatestSequence()
		if err != nil {
			return err
		}
		if wait.AfterSequence > max || wait.AfterSequence < state.ObservedSequence {
			return storage.ErrInvalid
		}
		active, err := tx.ListWaits(work.ID)
		if err != nil {
			return err
		}
		for _, existing := range active {
			if existing.State == domain.WaitActive {
				return storage.ErrConflict
			}
		}
		wait.WorkID, wait.ExecutionID, wait.State = work.ID, x.ID, domain.WaitActive
		meta := waitMetadata{Binding: x.ExecutorBinding}
		if wait.TimeoutTimerID != "" {
			timer, er := tx.Timer(wait.TimeoutTimerID)
			if er != nil {
				return er
			}
			trigger, er := executionTriggerInTx(tx, x)
			if er != nil {
				return er
			}
			if timer.Event.Type != waitTimeoutType || timer.Event.WorkID != work.ID || timer.Event.ExecutionID != "" && timer.Event.ExecutionID != x.ID || timer.Event.CausationID != trigger {
				return storage.ErrInvalid
			}
			if _, duplicate, er := deliveryDuplicate(tx, timer.Event); er != nil {
				return er
			} else if duplicate {
				return storage.ErrConflict
			}
			if _, er = resolveScope(tx, timer.Event, work.ScopeID); er != nil {
				return er
			}
			if _, er = routeOwner(tx, timer.Event); er != nil {
				return er
			}
			meta.Timer = timer
		}
		x.State = domain.ExecutionWaiting
		if resume {
			x.State = domain.ExecutionParked
		}
		x.Outcome = &result.Outcome
		publishArtifacts(&x, result.Artifacts)
		if err = tx.PutExecution(x, x.Revision); err != nil {
			return err
		}
		work.State = domain.WorkWaiting
		if err = tx.PutWork(work, work.Revision); err != nil {
			return err
		}
		// A turn past its deadline cannot park: the deadline ends it. A
		// park ends the turn, and the resume after a wake gets a fresh
		// limit (#564).
		if !state.Deadline.IsZero() && !s.now().Before(state.Deadline) {
			return storage.ErrInvalid
		}
		state.Deadline = time.Time{}
		if resume {
			state.endSegment(s.now(), true)
		}
		if err = CancelExecutionDeadlineInTx(tx, x.ID); err != nil {
			return err
		}
		state.ObservedSequence = wait.AfterSequence
		state.LaunchState = "waiting"
		state.WaitID = wait.ID
		state.WakeEventID = ""
		// Parking is a cooperative executor suspension, not an uncertain failed
		// process. It releases scheduling capacity while preserving the same attempt.
		state.Excluded = true
		state.Result, state.landedAt = &result, s.now()
		state.turnOutput(result)
		declared := state.Declaration
		state.Declaration = nil
		if err = putAttemptState(tx, state); err != nil {
			return err
		}
		if err = putJSON(tx, waitNamespace, identity(string(wait.ID)), meta); err != nil {
			return err
		}
		// Proved injections are consumed before the registration scan, so the
		// parked turn is never woken by (or handed again) what it took in
		// while it could still act on it.
		if err = consumeInjectedInTx(tx, x, declared, result.ConsumedInputs); err != nil {
			return err
		}
		if err = tx.PutWait(wait, 0); err != nil {
			return err
		}
		if err = s.turnEndedInTx(tx, x, s.now()); err != nil {
			return err
		}
		_, err = WakeWaitInTx(tx, s.now(), s.options.CausalLimits, wait.ID)
		return err
	}
}

func waitMatches(wait domain.Wait, a domain.AcceptedEvent) bool {
	return a.Sequence > wait.AfterSequence && waitSelects(wait, a)
}

// waitSelects is waitMatches wherever a is in the log: whether a is what wait
// asks for.
func waitSelects(wait domain.Wait, a domain.AcceptedEvent) bool {
	if a.Event.CorrelationKey == nil {
		return false
	}
	// What a Work's own executions published (its turn ending, an Event it
	// emitted) never wakes it: a Work isn't news to itself.
	if a.Event.ExecutionID != "" && a.Event.WorkID == wait.WorkID {
		return false
	}
	matched := false
	for _, key := range wait.Match.Keys {
		if key == *a.Event.CorrelationKey {
			matched = true
		}
	}
	if !matched {
		return false
	}
	return len(wait.Match.Types) == 0 || typesSelect(wait.Match.Types, a.Event)
}

// typesSelect reports whether types, those a Wait names, ask for e. A Wait for a
// child's end or report asks for the news that the child failed for good too,
// whether or not it names it: what it waits for may never come after that, and
// an agent that didn't know to ask would be left waiting.
func typesSelect(types []string, e domain.Event) bool {
	return slices.Contains(types, e.Type) ||
		e.Type == domain.TypeChildFailed && e.Source == domain.LineageSource && slices.ContainsFunc(types, domain.IsChildNews)
}
func timeoutMatches(meta waitMetadata, a domain.AcceptedEvent) bool {
	t := meta.Timer.Event
	return meta.Timer.ID != "" && a.Event.ID == t.ID && a.Event.Source == t.Source && a.Event.DeliveryID == t.DeliveryID && a.Event.CausationID == t.CausationID
}

// WakeWaitInTx arbitrates accepted history first, including a timeout whose
// timer has already been deleted. A due clock may accept the timeout but never
// wakes directly. The caller commits the entire transition or none of it.
//
// Only routing can say whether an Event is input or was merely attached
// (DeliverNone), so a wake holds while its winner or any earlier input of the
// Work is still for the router to decide (awaitsRouteInTx). The scan stays
// where it was, so a later one finds the winner once they are routed. An Event
// whose route has failed holds no wake, and is no winner until the route
// answers: it is set aside (answerDueInTx).
func WakeWaitInTx(tx storage.Tx, now time.Time, limits CausalLimits, id domain.ID) (domain.ID, error) {
	return wakeWaitInTx(tx, now, limits, id, "")
}

// wakeWaitInTx is WakeWaitInTx for a caller routing the Event deciding ("" for
// none), whose routes have been asked and made it input the Wait may take.
func wakeWaitInTx(tx storage.Tx, now time.Time, limits CausalLimits, id, deciding domain.ID) (domain.ID, error) {
	wait, err := tx.Wait(id)
	if err != nil {
		return "", err
	}
	if wait.State != domain.WaitActive {
		return wait.WakeEventID, nil
	}
	work, err := tx.Work(wait.WorkID)
	if err != nil {
		return "", err
	}
	if work.State.Terminal() {
		return "", nil
	}
	var meta waitMetadata
	if err = getJSON(tx, waitNamespace, identity(string(id)), &meta); err != nil {
		return "", err
	}
	if meta.Blocked || now.Before(meta.RetryAt) {
		return "", nil
	}
	inherited, err := inheritedKeysInTx(tx, work)
	if err != nil {
		return "", err
	}
	all, through, err := waitCandidatesInTx(tx, wait, meta, inherited)
	if err != nil {
		return "", err
	}
	// The scan passes these by, so the mark is what later says they were
	// never judged.
	for i := range all {
		if all[i], err = setAsideFailedInTx(tx, now, wait, meta, work.ID, all[i]); err != nil {
			return "", err
		}
	}
	if err = askAgainInTx(tx, now, wait, work, inherited, all); err != nil {
		return "", err
	}
	winner, err := waitWinnerInTx(tx, wait, meta, work, inherited, all)
	if err != nil {
		return "", err
	}
	if winner.Event.ID == "" {
		if err = advanceWaitScanInTx(tx, wait.ID, &meta, through); err != nil {
			return "", err
		}
	}
	if winner.Event.ID == "" && meta.Timer.ID != "" && !now.Before(meta.Timer.FireAt) {
		timer, er := tx.Timer(meta.Timer.ID)
		if er == nil {
			if timer.Revision != meta.Timer.Revision || timer.Event.ID != meta.Timer.Event.ID {
				return "", storage.ErrConflict
			}
			fired, er := FireTimerInTx(tx, now, limits, work.ScopeID, timer.ID, timer.Revision, nil)
			if er != nil {
				return "", er
			}
			if fired.Deferred {
				if meta.Timer, er = tx.Timer(timer.ID); er != nil {
					return "", er
				}
				return "", putJSON(tx, waitNamespace, identity(string(wait.ID)), meta)
			}
			if fired.Rejected {
				return "", blockWaitInTx(tx, now, work, wait, meta, timer.Event.ID, fired.refusal)
			}
			winner = fired.Event
		} else if !errors.Is(er, storage.ErrNotFound) {
			return "", er
		} else if er = rearmRefusedTimeoutInTx(tx, now, work, wait, meta); er != nil {
			return "", er
		}
	}
	if winner.Event.ID == "" {
		return "", nil
	}
	if winner.Event.ID != deciding {
		held, er := awaitsRouteInTx(tx, meta, winner)
		if er != nil || held {
			return "", er
		}
	}
	// Earlier ordinary input is durable context, not a reason to miss the wake.
	// Only unrouted input can join, and the scan cursor may have passed it, so
	// read it from the boundary rather than from the candidates. The Event being
	// routed is held for too when it is earlier: its own routing records it.
	unrouted, err := unroutedInputTo(tx, work, 0, winner.Sequence)
	if err != nil {
		return "", err
	}
	var earlier []domain.AcceptedEvent
	for _, a := range unrouted {
		if a, err = setAsideFailedInTx(tx, now, wait, meta, work.ID, a); err != nil {
			return "", err
		}
		if a.Routed || setAside(a) || a.Sequence <= wait.AfterSequence {
			continue
		}
		held, er := awaitsRouteInTx(tx, meta, a)
		if er != nil || held {
			return "", er
		}
		earlier = append(earlier, a)
	}
	state, err := attemptState(tx, wait.ExecutionID)
	if err != nil {
		return "", err
	}
	x, err := tx.Execution(wait.ExecutionID)
	if err != nil {
		return "", err
	}
	if x.State == domain.ExecutionParked {
		parent, step, bridge, er := wakeBridgeInTx(tx, now, wait, x, winner.Event.ID, true)
		if er != nil {
			return "", er
		}
		accepted, _, er := acceptCausalInTx(tx, now, limits, work.ScopeID, parent, "", step, bridge)
		if rateRefused(er) {
			// The winner stays unjudged, so the scan finds it again.
			meta.RetryAt = nextMinute(now)
			return "", putJSON(tx, waitNamespace, identity(string(wait.ID)), meta)
		}
		if errors.Is(er, ErrCausalRejected) {
			return "", blockWaitInTx(tx, now, work, wait, meta, winner.Event.ID, er)
		}
		if er != nil {
			return "", er
		}
		// This is a causal/audit bridge, not another route input. Its only
		// effect is the atomic wake transition, so checkpoint it independently
		// of ordinary Work input ordering.
		if er = tx.MarkRouted(accepted.Event.ID, "", "wake_causation"); er != nil {
			return "", er
		}
		state.CausalTriggerID = accepted.Event.ID
	}
	// Join earlier input's route checkpoints in acceptance order before the
	// winner checkpoint.
	for _, a := range earlier {
		scope, er := scopeForEvent(tx, a)
		if er != nil {
			return "", er
		}
		if scope != "" && scope != work.ScopeID {
			return "", storage.ErrConflict
		}
		owner, er := routeOwner(tx, a.Event)
		if er != nil {
			return "", er
		}
		if owner.ID != work.ID {
			return "", storage.ErrInvalid
		}
		if er = queueWaitInput(tx, work.ID, a, dispositionWaitContext, QueuedInput{Binding: meta.Binding}); er != nil {
			return "", er
		}
	}
	if err = queueWaitInput(tx, work.ID, winner, dispositionWake, QueuedInput{Binding: meta.Binding}); err != nil {
		return "", err
	}
	if wait.TimeoutTimerID != "" {
		timer, er := tx.Timer(wait.TimeoutTimerID)
		if er == nil {
			if er = tx.DeleteTimer(timer.ID, timer.Revision); er != nil {
				return "", er
			}
			if er = tx.Delete(timerNamespace, timerKey(timer.ID)); er != nil {
				return "", er
			}
		} else if !errors.Is(er, storage.ErrNotFound) {
			return "", er
		}
	}
	wait.State, wait.WakeEventID = domain.WaitWoken, winner.Event.ID
	if err = tx.PutWait(wait, wait.Revision); err != nil {
		return "", err
	}
	work.State = domain.WorkReady
	if err = tx.PutWork(work, work.Revision); err != nil {
		return "", err
	}
	state.WakeEventID = winner.Event.ID
	if err = putAttemptState(tx, state); err != nil {
		return "", err
	}
	if err = putJSON(tx, wakeReadyNamespace, identity(string(work.ID)), wakeReady{wait.ID, wait.ExecutionID, winner.Event.ID, meta.Binding}); err != nil {
		return "", err
	}
	if err = disableWaitSubscriptionsInTx(tx, wait.ID); err != nil {
		return "", err
	}
	return winner.Event.ID, nil
}

// awaitsRouteInTx reports whether the router has yet to decide a, so whether
// it is input at all isn't known. Not so for what no route decides: the wait's
// own timeout, the alias of a dependency it subscribed to, and the scheduler's
// Events. Nor for an Event a route has failed on, whose retry may be a while
// off: that one is set aside instead (setAsideFailedInTx).
func awaitsRouteInTx(tx storage.Tx, meta waitMetadata, a domain.AcceptedEvent) (bool, error) {
	if a.Routed || timeoutMatches(meta, a) || a.Event.Source == subscriptionSource || SchedulerEvent(a.Event) {
		return false, nil
	}
	_, failing, err := RouteFailureInTx(tx, a.Event.ID)
	return !failing, err
}

// heardAnyway reports whether a is news no route can refuse its Work, so a
// Wait that matches it needn't wait for a route that is failing: the wait's own
// timeout, a dependency's alias, and what the Work's children or the resources
// it asked for came to.
func heardAnyway(meta waitMetadata, a domain.AcceptedEvent) bool {
	return timeoutMatches(meta, a) || a.Event.Source == subscriptionSource || a.Event.Source == domain.LineageSource && addressedEvent(a.Event)
}

// notInputInTx reports whether a has been decided to be no input of its Work's,
// so that no Wait is judged on it: a route only attached its keys (DeliverNone),
// no route took it and only a route may make it input (domain.Event.RouteOnly),
// an operator skipped it, or routing gave up on it. A Wait for one given up on
// ends with the news of that instead (domain.TypeInputFailed). An earlier release
// gave up without telling the Work: a Wait then still hears what no route could
// have refused, or it would wait for good. That no route took it (extension.Skip)
// keeps it from no Wait of the Work the routes were asked about it for. They
// haven't decided it for any other: not for one that has come to own its key
// since, nor for the successor of the Work it was routed to.
func notInputInTx(tx storage.Tx, meta waitMetadata, work domain.ID, a domain.AcceptedEvent) (bool, error) {
	if a.Routed && a.RoutedWorkID != "" && a.RoutedWorkID != work {
		return true, nil
	}
	switch a.Disposition {
	case extension.DispositionUnmatched:
		return decidedUnownedInTx(tx, a)
	case extension.DispositionAttach, DispositionSkipped:
		return true, nil
	case DispositionFailed:
		if !heardAnyway(meta, a) {
			return true, nil
		}
		_, err := tx.Event(inputFailedID(a.Event.ID))
		if errors.Is(err, storage.ErrNotFound) {
			return false, nil
		}
		return true, err
	}
	return false, nil
}

// decidedUnownedInTx reports whether a was recorded as unmatched while no Work
// owned its key (RouteRecord.Unowned).
func decidedUnownedInTx(tx storage.Tx, a domain.AcceptedEvent) (bool, error) {
	if !a.Routed || a.Disposition != extension.DispositionUnmatched || a.RoutedWorkID != "" {
		return false, nil
	}
	rec, _, err := RouteDecisionInTx(tx, a.Event.ID)
	return rec.Unowned, err
}

// askAgainInTx has the routes asked again about each of all that wait would take
// and that was decided before work owned its key, as when the key is attached
// during a turn, after its news has begun to arrive. Routing is final, so the
// Event is accepted again as a copy, once, and the Wait is judged on that when
// the routes have decided it for work. What no Wait asks for stays history, and
// so does what was erased, which has nothing left to tell.
func askAgainInTx(tx storage.Tx, now time.Time, wait domain.Wait, work domain.Work, inherited []domain.CorrelationKey, all []domain.AcceptedEvent) error {
	const key = "unowned"
	for _, a := range all {
		if a.Erased != nil || !waitMatches(wait, asSuccessorInput(inherited, work, a)) {
			continue
		}
		unowned, err := decidedUnownedInTx(tx, a)
		if err != nil {
			return err
		}
		if !unowned {
			continue
		}
		if _, err = tx.Event(copyID(a.Event.ID, key)); errors.Is(err, storage.ErrNotFound) {
			_, err = acceptCopyInTx(tx, now, a, key)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// awaitedInTx reports whether a Wait of work's would have taken a, an Event set
// aside, had its routes answered at once and none taken it: one a matches that
// was open when a arrived, or began before any turn had seen a. A Wait that has
// ended since counts too. What the Work was waiting for is still news to it when
// something else woke it first, because a route's failure may delay what happens
// to an Event and never change it. No Wait takes one that only a route may make
// input (domain.Event.RouteOnly).
func awaitedInTx(tx storage.Tx, work domain.Work, a domain.AcceptedEvent) (bool, error) {
	if !setAside(a) || a.Event.RouteOnly || work.State.Terminal() {
		return false, nil
	}
	inherited, err := inheritedKeysInTx(tx, work)
	if err != nil {
		return false, err
	}
	waits, err := tx.ListWaits(work.ID)
	if err != nil {
		return false, err
	}
	for _, w := range waits {
		if !waitMatches(w, asSuccessorInput(inherited, work, a)) {
			continue
		}
		if w.State == domain.WaitActive {
			return true, nil
		}
		if ended, err := waitEndedInTx(tx, w); err != nil || ended > a.Sequence {
			return err == nil, err
		}
	}
	return false, nil
}

// waitEndedInTx is the sequence of the Event that ended w, by waking it or by
// cancelling the attempt parked on it, or 0 when that isn't known.
func waitEndedInTx(tx storage.Tx, w domain.Wait) (uint64, error) {
	if w.State == domain.WaitWoken {
		by, err := tx.Event(w.WakeEventID)
		if errors.Is(err, storage.ErrNotFound) {
			return 0, nil
		}
		return by.Sequence, err
	}
	var meta waitMetadata
	err := getJSON(tx, waitNamespace, identity(string(w.ID)), &meta)
	if errors.Is(err, storage.ErrNotFound) {
		return 0, nil
	}
	return meta.Cancelled, err
}

// recordWaitCancelledInTx records on wait that the Event accepted at sequence by
// cancelled it.
func recordWaitCancelledInTx(tx storage.Tx, wait domain.ID, by uint64) error {
	var meta waitMetadata
	if err := getJSON(tx, waitNamespace, identity(string(wait)), &meta); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	meta.Cancelled = by
	return putJSON(tx, waitNamespace, identity(string(wait)), meta)
}

// answerDueInTx reports whether a's route has failed and has yet to answer.
// Only the answer says whether a is input, so until then wait isn't judged on
// it and it joins no turn's input. News wait hears anyway needs no answer, but
// wait hears none from before its boundary: that is due one as any other Event
// is, or it would hold up what wait is for and then not wake it.
func answerDueInTx(tx storage.Tx, wait domain.Wait, meta waitMetadata, a domain.AcceptedEvent) (bool, error) {
	if a.Routed || a.Sequence > wait.AfterSequence && heardAnyway(meta, a) || SchedulerEvent(a.Event) {
		return false, nil
	}
	if setAside(a) {
		return true, nil
	}
	_, failing, err := RouteFailureInTx(tx, a.Event.ID)
	return failing, err
}

// setAsideFailedInTx sets a aside when it is input to Work work, parked on wait,
// whose route has failed and has yet to answer, and returns it as it then is.
//
// One whose names have come to disagree since, as when Work in another Scope
// took the key it carries, is input to no Work whatever its route would say.
// Storage finds it by that key all the same and routes nothing of the Work's
// ahead of it (storage.Tx.MarkRouted), so it is given up on here, as routing
// would once its retry was due.
func setAsideFailedInTx(tx storage.Tx, now time.Time, wait domain.Wait, meta waitMetadata, work domain.ID, a domain.AcceptedEvent) (domain.AcceptedEvent, error) {
	if setAside(a) {
		return a, nil
	}
	due, err := answerDueInTx(tx, wait, meta, a)
	if err != nil || !due {
		return a, err
	}
	owner, err := inputOwner(tx, a)
	var conflict *RouteError
	if errors.As(err, &conflict) && conflict.Code == RouteIdentityConflict {
		f, _, err := RouteFailureInTx(tx, a.Event.ID)
		if err != nil {
			return a, err
		}
		f.count(conflict, now, f.Generation)
		if err = deadLetterInTx(tx, now, a, f); err != nil {
			return a, err
		}
		return tx.Event(a.Event.ID)
	}
	if err != nil || owner.ID != work {
		return a, err
	}
	if err = tx.SetAside(a.Event.ID, work); err != nil {
		return a, err
	}
	return tx.Event(a.Event.ID)
}

// blockWaitInTx stops a wait the causal limits refused for good: the wake
// bridge, a dependency's Event or the timeout itself (refusal). The wait stops
// resolving, its timeout is disarmed and the Work is held with the reason, so
// it shows as stuck rather than waiting on a wait that can never fire. A root
// core.wait.blocked Event records it. Releasing the hold unblocks the wait
// (unblockWaitsInTx).
func blockWaitInTx(tx storage.Tx, now time.Time, work domain.Work, wait domain.Wait, meta waitMetadata, winner domain.ID, refusal error) error {
	return stopWaitInTx(tx, now, work, wait, meta, winner, refusalText("its wake", refusal)+"; release the hold to wake it on what has arrived")
}

func stopWaitInTx(tx storage.Tx, now time.Time, work domain.Work, wait domain.Wait, meta waitMetadata, winner domain.ID, reason string) error {
	key := string(wait.ID)
	if meta.Released != "" {
		// Blocked again after a release, which is its own record.
		key += "/" + string(meta.Released)
	}
	meta.Blocked, meta.Reason, meta.Released, meta.RetryAt = true, reason, "", time.Time{}
	if err := disableWaitSubscriptionsInTx(tx, wait.ID); err != nil {
		return err
	}
	if err := putJSON(tx, waitNamespace, identity(string(wait.ID)), meta); err != nil {
		return err
	}
	if timer, err := tx.Timer(wait.TimeoutTimerID); err == nil {
		if err = tx.DeleteTimer(timer.ID, timer.Revision); err != nil {
			return err
		}
		if err = tx.Delete(timerNamespace, timerKey(timer.ID)); err != nil {
			return err
		}
	} else if !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	data, _ := json.Marshal(struct {
		WaitID, WinnerID domain.ID
		Reason           string
	}{wait.ID, winner, meta.Reason})
	return holdRefusedInTx(tx, now, work, domain.Event{ID: domain.ID("wait-blocked/" + identity(key)), Type: "core.wait.blocked", Source: "core.wait", DeliveryID: "blocked/" + key, Data: domain.Payload{Schema: "core.wait.blocked.v1", Data: data}}, "Its wait is blocked: "+meta.Reason)
}

// rearmRefusedTimeoutInTx arms an active wait's timeout again when an earlier
// release deleted its timer because the causal limits refused it, so Work that
// release left waiting for ever goes on. Any other missing timer was cancelled.
func rearmRefusedTimeoutInTx(tx storage.Tx, now time.Time, work domain.Work, wait domain.Wait, meta waitMetadata) error {
	var fired timerFiring
	err := getJSON(tx, timerFiringNamespace, firingKey(meta.Timer.ID, meta.Timer.Revision), &fired)
	if errors.Is(err, storage.ErrNotFound) || err == nil && !fired.Rejected {
		return nil
	}
	if err != nil {
		return err
	}
	timer := meta.Timer
	timer.Revision = 0
	if err = armDeclaredTimerInTx(tx, now, work.ScopeID, timer); err != nil {
		return err
	}
	if meta.Timer, err = tx.Timer(timer.ID); err != nil {
		return err
	}
	return putJSON(tx, waitNamespace, identity(string(wait.ID)), meta)
}

// unblockWaitsInTx reopens the Work's active wait that the causal limits
// blocked, once an operator released the hold (release is that control
// Event): its subscriptions and timeout are rearmed, any dependency not yet
// installed is tried again, and it is arbitrated again, with the release as
// the parent of its timeout, its dependencies' Events and its wake, since the
// operator's decision is the outside input that lets it go on.
func unblockWaitsInTx(tx storage.Tx, now time.Time, limits CausalLimits, work, release domain.ID) error {
	waits, err := tx.ListWaits(work)
	if err != nil {
		return err
	}
	for _, wait := range waits {
		if wait.State != domain.WaitActive {
			continue
		}
		var meta waitMetadata
		if err = getJSON(tx, waitNamespace, identity(string(wait.ID)), &meta); err != nil {
			return err
		}
		if !meta.Blocked {
			continue
		}
		meta.Blocked, meta.Reason, meta.Released = false, "", release
		if len(meta.Dependencies) > 0 {
			if err = putJSON(tx, pendingSubscriptionNamespace, identity(string(wait.ID)), pendingSubscriptions{WaitID: wait.ID, Requests: meta.Dependencies}); err != nil {
				return err
			}
			meta.Dependencies, meta.Refused = nil, nil
		}
		rows, err := tx.List(subscriptionNamespace, "")
		if err != nil {
			return err
		}
		for _, row := range rows {
			var sub subscription
			if err = json.Unmarshal(row.Value, &sub); err != nil {
				return err
			}
			if sub.Request.WaitID == wait.ID && !sub.Active {
				sub.Active = true
				if err = putSubscriptionInTx(tx, row.Key, sub); err != nil {
					return err
				}
			}
		}
		if meta.Timer.ID != "" {
			if _, err = tx.Timer(meta.Timer.ID); errors.Is(err, storage.ErrNotFound) {
				if _, dup, er := deliveryDuplicate(tx, meta.Timer.Event); er != nil {
					return er
				} else if !dup {
					w, er := tx.Work(work)
					if er != nil {
						return er
					}
					timer := meta.Timer
					timer.Revision, timer.Event.CausationID = 0, release
					if er = armDeclaredTimerInTx(tx, now, w.ScopeID, timer); er != nil {
						return er
					}
					if meta.Timer, er = tx.Timer(timer.ID); er != nil {
						return er
					}
				}
			} else if err != nil {
				return err
			}
		}
		if err = putJSON(tx, waitNamespace, identity(string(wait.ID)), meta); err != nil {
			return err
		}
		if _, err = WakeWaitInTx(tx, now, limits, wait.ID); err != nil {
			return err
		}
	}
	return nil
}

// wakeBridgeInTx is the core.wait.woken bridge that wakes the parked attempt
// x with winner, and the parent it derives from. A wake is charged to the
// Event that woke it, not to the attempt's previous wake: a fresh root (a
// check finishing, a person's comment) starts a shallow chain, while a winner
// the attempt's own output caused descends from its trigger and so still
// deepens it, which keeps loop protection. Two exceptions derive from
// elsewhere: the wait's own timeout, which the attempt scheduled, derives
// from the attempt's trigger and, being a clock's, adds no depth to it
// (clockStep), and a wait an operator released after the causal limits
// refused its wake derives from the release. A winner that is
// not accepted (accepted false: a route trace's hypothetical Event) also
// derives from the trigger; wakeRefusalInTx treats it as the new root it is.
func wakeBridgeInTx(tx storage.Tx, now time.Time, wait domain.Wait, x domain.Execution, winner domain.ID, accepted bool) (domain.ID, int, domain.Event, error) {
	parent, err := executionTriggerInTx(tx, x)
	if err != nil {
		return "", 0, domain.Event{}, err
	}
	var meta waitMetadata
	if err = getJSON(tx, waitNamespace, identity(string(wait.ID)), &meta); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return "", 0, domain.Event{}, err
	}
	step := causedStep
	switch {
	case meta.Released != "":
		parent = meta.Released
	case accepted:
		a, err := tx.Event(winner)
		if err != nil {
			return "", 0, domain.Event{}, err
		}
		if timeoutMatches(meta, a) {
			step = clockStep
		} else {
			parent = winner
		}
	}
	data, _ := json.Marshal(struct{ WaitID, WinnerID domain.ID }{wait.ID, winner})
	bridge := domain.Event{ID: domain.ID("wait-woken/" + identity(string(wait.ID))), Type: "core.wait.woken", Source: "core.wait", DeliveryID: "woken/" + string(wait.ID), WorkID: wait.WorkID, ExecutionID: x.ID, CausationID: parent, OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: "core.wait.woken.v1", Data: data}}
	return parent, step, bridge, nil
}

// wakeRefusalInTx is, without writing, the causal-limit reason
// WakeWaitInTx would refuse the bridge that wakes wait's attempt with winner
// ("depth_limit", "rate_limit"), or "" when the wake would go through or the
// attempt is not parked (only a parked attempt needs a bridge). A winner that
// is not accepted is a new root, whose chain and budget are both empty, so
// its wake is never refused.
func wakeRefusalInTx(tx storage.Tx, now time.Time, limits CausalLimits, wait domain.Wait, winner domain.ID, accepted bool) (string, error) {
	x, err := tx.Execution(wait.ExecutionID)
	if err != nil || x.State != domain.ExecutionParked {
		return "", err
	}
	parent, step, bridge, err := wakeBridgeInTx(tx, now, wait, x, winner, accepted)
	if err != nil {
		return "", err
	}
	if !accepted {
		var meta waitMetadata
		if err = getJSON(tx, waitNamespace, identity(string(wait.ID)), &meta); err != nil {
			return "", err
		}
		if meta.Released == "" {
			return "", nil
		}
	}
	_, _, _, err = checkCausal(tx, now, limits, parent, "", step, bridge)
	var refused *causalError
	if errors.As(err, &refused) {
		return refused.diagnostic.Reason, nil
	}
	return "", err
}

// waitCandidatesInTx is the accepted input that may wake wait, in acceptance
// order: what carries one of the keys it could match (its own, or one work
// inherited, which waitWinnerInTx reads as work's) after its boundary that no
// earlier scan has already judged (meta.Scanned), and its timeout Event. It
// reads each key's own Events, never the log, since it runs while holding the
// writer (#1191). through is the sequence it judged everything up to.
func waitCandidatesInTx(tx storage.Tx, wait domain.Wait, meta waitMetadata, inherited []domain.CorrelationKey) (all []domain.AcceptedEvent, through uint64, err error) {
	start := max(wait.AfterSequence, meta.Scanned)
	if through, err = tx.LatestSequence(); err != nil {
		return nil, 0, err
	}
	read := map[domain.CorrelationKey]bool{}
	for _, key := range slices.Concat(wait.Match.Keys, inherited) {
		if read[key] {
			continue
		}
		read[key] = true
		events, er := tx.CorrelationEvents(key, start, 0)
		if er != nil {
			return nil, 0, er
		}
		all = append(all, events...)
	}
	if meta.Timer.ID != "" {
		t, er := tx.Event(meta.Timer.Event.ID)
		if er != nil && !errors.Is(er, storage.ErrNotFound) {
			return nil, 0, er
		}
		if er == nil && !slices.ContainsFunc(all, func(a domain.AcceptedEvent) bool { return a.Sequence == t.Sequence }) {
			all = append(all, t)
		}
	}
	slices.SortFunc(all, func(a, b domain.AcceptedEvent) int { return cmp.Compare(a.Sequence, b.Sequence) })
	return all, max(through, start), nil
}

// advanceWaitScanInTx records that everything up to through was judged and
// none woke the Wait, so the next scan starts after it.
func advanceWaitScanInTx(tx storage.Tx, id domain.ID, meta *waitMetadata, through uint64) error {
	if through <= meta.Scanned {
		return nil
	}
	meta.Scanned = through
	return putJSON(tx, waitNamespace, identity(string(id)), *meta)
}

// waitWinnerInTx picks, without writing, the first input that wakes wait, in
// acceptance order: a candidate that matches it, its timeout, queued input
// whose route wakes the Work from any Wait, or queued input that matches it
// and whose route answered late, or that says that what it asks for was given
// up on or won't come (QueuedInput.Late). It is empty when there is none.
func waitWinnerInTx(tx storage.Tx, wait domain.Wait, meta waitMetadata, work domain.Work, inherited []domain.CorrelationKey, all []domain.AcceptedEvent) (domain.AcceptedEvent, error) {
	matched, err := waitMatchInTx(tx, wait, meta, work, inherited, all)
	if err != nil {
		return domain.AcceptedEvent{}, err
	}
	inputs, err := pendingInputs(tx, work.ID)
	if err != nil {
		return domain.AcceptedEvent{}, err
	}
	first := QueuedInput{}
	for _, in := range inputs {
		if !in.Late && in.Sequence <= wait.AfterSequence {
			continue // what the turn already had
		}
		wakes := in.Wake
		if !wakes && in.Late {
			a, err := tx.Event(in.EventID)
			if err != nil {
				return domain.AcceptedEvent{}, err
			}
			if wakes, err = lateSelectsInTx(tx, wait, work, inherited, a); err != nil {
				return domain.AcceptedEvent{}, err
			}
		}
		if wakes && (first.EventID == "" || in.Sequence < first.Sequence) {
			first = in
		}
	}
	if first.EventID == "" || matched.Event.ID != "" && matched.Sequence <= first.Sequence {
		return matched, nil
	}
	return tx.Event(first.EventID)
}

// lateSelectsInTx reports whether wait takes a, input that it takes from before
// its boundary too (QueuedInput.Late). News that an Event was given up on is
// taken as that Event would have been, and news that a source won't be heard from
// as anything of what the Work followed there would (unheardEndsInTx).
func lateSelectsInTx(tx storage.Tx, wait domain.Wait, work domain.Work, inherited []domain.CorrelationKey, a domain.AcceptedEvent) (bool, error) {
	if u, ok := domain.SourceUnheardOf(a.Event); ok {
		return unheardEndsInTx(tx, wait, work, inherited, u)
	}
	a, err := awaitedAsInTx(tx, a)
	return err == nil && waitSelects(wait, asSuccessorInput(inherited, work, a)), err
}

// waitMatchInTx is the first candidate that matches wait and that the Work
// has not already consumed, or its timeout.
func waitMatchInTx(tx storage.Tx, wait domain.Wait, meta waitMetadata, work domain.Work, inherited []domain.CorrelationKey, all []domain.AcceptedEvent) (domain.AcceptedEvent, error) {
	for _, a := range all {
		if !waitMatches(wait, asSuccessorInput(inherited, work, a)) && !timeoutMatches(meta, a) {
			continue
		}
		if not, er := notInputInTx(tx, meta, work.ID, a); er != nil {
			return domain.AcceptedEvent{}, er
		} else if not {
			continue
		}
		if due, er := answerDueInTx(tx, wait, meta, a); er != nil {
			return domain.AcceptedEvent{}, er
		} else if due {
			continue
		}
		if !timeoutMatches(meta, a) {
			// Input this Work already consumed (an injection the parked
			// attempt proved it took in) is history, not news.
			consumed, er := consumedInTx(tx, work.ID, a.Sequence)
			if er != nil {
				return domain.AcceptedEvent{}, er
			}
			if consumed {
				continue
			}
		}
		owner, er := inputOwner(tx, a)
		if routeIdentityConflict(er) {
			// It carries a key the Wait matches and is input to no Work.
			continue
		}
		if er != nil {
			return domain.AcceptedEvent{}, er
		}
		scope, er := scopeForEvent(tx, a)
		if er != nil {
			return domain.AcceptedEvent{}, er
		}
		if scope != "" && scope != work.ScopeID {
			return domain.AcceptedEvent{}, storage.ErrConflict
		}
		if owner.ID != work.ID {
			return domain.AcceptedEvent{}, storage.ErrInvalid
		}
		return a, nil
	}
	return domain.AcceptedEvent{}, nil
}

// How a Wait's Work took input in: the input that woke it, or context it
// reads when something does.
const (
	dispositionWake        = "wake"
	dispositionWaitContext = "wait_context"
)

// queueWaitInput queues a for work as input says, and routes it as disposition
// when it isn't routed yet.
func queueWaitInput(tx storage.Tx, work domain.ID, a domain.AcceptedEvent, disposition string, input QueuedInput) error {
	input.EventID, input.Sequence = a.Event.ID, a.Sequence
	if err := putJSON(tx, queueNamespace, queueKey(work, a.Sequence), input); err != nil || a.Routed {
		return err
	}
	if err := tx.Delete(routeFailureNamespace, routeFailureKey(a.Event.ID)); err != nil {
		return err
	}
	return tx.MarkRouted(a.Event.ID, work, disposition)
}
func (s *Scheduler) Wake(ctx context.Context, id domain.ID) error {
	return s.transact(ctx, nil, func(tx storage.Tx) error { _, err := WakeWaitInTx(tx, s.now(), s.options.CausalLimits, id); return err })
}

// ErrNotWaiting refuses progress for Work with no active Wait.
var ErrNotWaiting = fmt.Errorf("%w: no active wait", storage.ErrNotFound)

// SetWaitProgressInTx sets the progress line of work's active Wait ("3 of 7
// checks finished"), cut to one line within extension.MaxWaitProgress; ""
// clears it. Only the extension whose operation declared the Wait (its
// Owner) may: another's or a builtin Wait is extension.ErrUnauthorized, and
// Work with no active Wait is ErrNotWaiting, so a woken or cancelled Wait's
// progress stays as it was. Core never reads the text.
func SetWaitProgressInTx(tx storage.Tx, owner string, work domain.ID, progress string) error {
	waits, err := tx.ListWaits(work)
	if err != nil {
		return err
	}
	progress = extension.Clip(progress, extension.MaxWaitProgress)
	for _, w := range waits {
		if w.State != domain.WaitActive {
			continue
		}
		if owner == "" || w.Owner != owner {
			return extension.ErrUnauthorized
		}
		if w.Progress == progress {
			return nil
		}
		w.Progress = progress
		return tx.PutWait(w, w.Revision)
	}
	return ErrNotWaiting
}

// AliasAuthorization is supplied to trusted composition policy. The callback is
// outside transactions and is rechecked against Scope revisions before publish.
type AliasAuthorization struct {
	SourceScopeID, TargetScopeID domain.ID
	Generation                   string
}
type SubscriptionRequest struct {
	Namespace     string
	ID            string
	WaitID        domain.ID
	SourceScopeID domain.ID
	SourceKey     domain.CorrelationKey
	Types         []string
	TargetKey     domain.CorrelationKey
	AliasType     string
	// After is the exclusive acceptance sequence the source scan starts
	// from: zero scans all accepted history (an already-met state counts).
	After uint64 `json:",omitempty"`
	// Unread are the sequences at or before After that count all the same:
	// the waiting Work's own input that no turn of it had read when it
	// parked (withUnreadInTx).
	Unread []uint64 `json:",omitempty"`
	// Filter is opaque; SchedulerOptions.AliasFilter evaluates it for the
	// namespace. Label is a short secret-free description for the alias.
	Filter *domain.Payload `json:",omitempty"`
	Label  string          `json:",omitempty"`
	// ItemKey is what the dependency is about, for views
	// (extension.Dependency.ItemKey); nil is SourceKey.
	ItemKey *domain.CorrelationKey `json:",omitempty"`
}

// checkpoint is where the source scan starts: After, or before the earliest
// Unread.
func (r SubscriptionRequest) checkpoint() uint64 {
	from := r.After
	for _, seq := range r.Unread {
		from = min(from, seq-1)
	}
	return from
}

// counts reports whether the Event at sequence seq is one the dependency is
// about at all: accepted after After, or Unread.
func (r SubscriptionRequest) counts(seq uint64) bool {
	return seq > r.After || slices.Contains(r.Unread, seq)
}

type subscription struct {
	Request               SubscriptionRequest
	WorkID, TargetScopeID domain.ID
	Checkpoint            uint64
	Active                bool
	// Unanswered is the Event the filter could not answer about, which the
	// subscription is held before; PassedBy the last one it gave up on.
	Unanswered *unansweredEvent `json:",omitempty"`
	PassedBy   *unansweredEvent `json:",omitempty"`
	// RetryAt is when the Event after Checkpoint, whose alias the per-minute
	// causal budget refused, is tried again.
	RetryAt time.Time `json:",omitzero"`
}

// unansweredEvent is an Event a subscription's filter could not answer
// about: since when, how many passes asked, how many of them the extension
// failed on it itself and since when, and the last error.
type unansweredEvent struct {
	EventID     domain.ID
	Sequence    uint64
	Since       time.Time
	Passes      int
	Failures    int        `json:",omitempty"`
	FailedSince *time.Time `json:",omitempty"`
	Error       string
}

func disableWaitSubscriptionsInTx(tx storage.Tx, id domain.ID) error {
	active, err := activeSubscriptionsInTx(tx)
	if err != nil {
		return err
	}
	for _, a := range active {
		if a.sub.Request.WaitID == id {
			a.sub.Active = false
			if err = putSubscriptionInTx(tx, a.key, a.sub); err != nil {
				return err
			}
		}
	}
	return nil
}
func (s *Scheduler) Subscribe(ctx context.Context, request SubscriptionRequest) error {
	request.Types = append([]string(nil), request.Types...)
	if request.Namespace == "" {
		request.Namespace = "core.waits"
	}
	if len(request.Namespace) > 1024 {
		return storage.ErrInvalid
	}
	if len(request.Label) > 200 || request.ID == "" || len(request.ID) > 1024 || request.SourceKey.Source == "" || request.SourceKey.ExternalID == "" || request.WaitID == "" || !validType(request.AliasType) || strings.HasPrefix(request.AliasType, "core.") {
		return storage.ErrInvalid
	}
	for _, typ := range request.Types {
		if !validType(typ) {
			return storage.ErrInvalid
		}
	}
	var sub subscription
	var scopes []domain.Scope
	var duplicate bool
	err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		sub, duplicate = subscription{}, false
		var old subscription
		er := getJSON(tx, subscriptionNamespace, identity(request.Namespace)+"/"+identity(request.ID), &old)
		if er == nil {
			candidate := request
			if candidate.SourceScopeID == "" {
				candidate.SourceScopeID = old.Request.SourceScopeID
			}
			if !reflect.DeepEqual(candidate, old.Request) {
				return errSubscriptionRefused
			}
			duplicate = true
			sub = old
			return nil
		}
		if !errors.Is(er, storage.ErrNotFound) {
			return er
		}
		return nil
	})
	if err != nil {
		return err
	}
	if duplicate {
		return s.authorizeAlias(ctx, sub)
	}
	requested := request
	err = storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		request = requested
		wait, er := tx.Wait(request.WaitID)
		if er != nil {
			return er
		}
		if wait.State != domain.WaitActive {
			return errWaitOver
		}
		var meta waitMetadata
		if er = getJSON(tx, waitNamespace, identity(string(wait.ID)), &meta); er != nil {
			return er
		}
		if meta.Blocked {
			return ErrCausalRejected
		}
		work, er := tx.Work(wait.WorkID)
		if er != nil {
			return er
		}
		if !containsKey(work, request.TargetKey) {
			return storage.ErrInvalid
		}
		found := false
		for _, key := range wait.Match.Keys {
			if key == request.TargetKey {
				found = true
			}
		}
		if !found {
			return storage.ErrInvalid
		}
		if len(wait.Match.Types) > 0 {
			allowed := false
			for _, typ := range wait.Match.Types {
				if typ == request.AliasType {
					allowed = true
				}
			}
			if !allowed {
				return storage.ErrInvalid
			}
		}
		if owner, er := tx.WorkByCorrelation(request.SourceKey); er == nil {
			if request.SourceScopeID != "" && request.SourceScopeID != owner.ScopeID {
				return errSubscriptionRefused
			}
			request.SourceScopeID = owner.ScopeID
		} else if !errors.Is(er, storage.ErrNotFound) {
			return er
		}
		if request.SourceScopeID == "" {
			owner, er := tx.WorkByCorrelation(request.SourceKey)
			if er != nil {
				return er
			}
			request.SourceScopeID = owner.ScopeID
		}
		scopes, er = captureAliasScopesInTx(tx, request.SourceScopeID, work.ScopeID)
		if er != nil {
			return er
		}
		sub = subscription{Request: request, WorkID: work.ID, TargetScopeID: work.ScopeID, Checkpoint: request.checkpoint(), Active: true}
		return nil
	})
	if err != nil {
		return err
	}
	if err = s.authorizeAlias(ctx, sub); err != nil {
		return err
	}
	key := identity(request.Namespace) + "/" + identity(request.ID)
	if err = s.transact(ctx, nil, func(tx storage.Tx) error {
		for _, old := range scopes {
			now, er := tx.Scope(old.ID)
			if er != nil {
				return er
			}
			if !reflect.DeepEqual(old, now) {
				return storage.ErrConflict
			}
		}
		var old subscription
		er := getJSON(tx, subscriptionNamespace, key, &old)
		if er == nil {
			if !reflect.DeepEqual(old.Request, request) {
				return errSubscriptionRefused
			}
			return nil
		}
		if !errors.Is(er, storage.ErrNotFound) {
			return er
		}
		wait, er := tx.Wait(request.WaitID)
		if er != nil {
			return er
		}
		if wait.State != domain.WaitActive {
			return errWaitOver
		}
		if er = indexSourceInTx(tx, key, sub); er != nil {
			return er
		}
		return putSubscriptionInTx(tx, key, sub)
	}); err != nil {
		return err
	}
	// The scan runs once this has committed, off the writer. Installed, the
	// subscription pins every Event after its checkpoint in the live log
	// (RetirementGuard), so what it needs from the archive can no longer
	// change. A failed archive read leaves it installed at its checkpoint,
	// and the next pass reads again and reports it.
	_, err = s.reconcileSubscription(ctx, key)
	if errors.Is(err, ErrDependencyArchiveUnavailable) {
		return nil
	}
	return err
}

// ErrDependencyArchiveUnavailable is a dependency that couldn't read the
// event archive. Its checkpoint stays put: scanning only the live log would
// pass an archived Event by for good.
var ErrDependencyArchiveUnavailable = errors.New("runtime: dependency could not read the event archive")

// subscriptionPage bounds the source Events one step of a scan reads.
const subscriptionPage = 100

// sourceStep is one step of a subscription's scan, decided without the
// writer: everything after the checkpoint from up to through was judged, and
// none matched but event, or event is where the filter couldn't answer (err).
type sourceStep struct {
	from, through uint64
	event         *domain.AcceptedEvent
	err           error
	// ended is a subscription whose Wait or Work is over; done one with
	// nothing after through.
	ended, done bool
	scopes      []domain.Scope
}

// reconcileSubscription scans an installed subscription's source from its
// checkpoint to the end of the log. Each step reads the source key's own
// Events in a View, and the archive's, and asks the dependency filter outside
// any transaction: only what a step found is written, in a short transaction
// that checks the subscription hasn't moved since. So neither a long log nor
// a slow filter holds up a write (#1191). A step that found nothing new
// writes nothing.
func (s *Scheduler) reconcileSubscription(ctx context.Context, key string) ([]*DependencyFilterError, error) {
	var failed []*DependencyFilterError
	for {
		step, err := s.scanSource(ctx, key)
		if err != nil {
			return failed, err
		}
		if !step.ended && step.event == nil && step.through <= step.from {
			return failed, nil
		}
		var f *DependencyFilterError
		var active bool
		if err = s.transact(ctx, nil, func(tx storage.Tx) error {
			f, active = nil, false
			for _, old := range step.scopes {
				current, er := tx.Scope(old.ID)
				if er != nil {
					return er
				}
				if !reflect.DeepEqual(old, current) {
					return storage.ErrConflict
				}
			}
			var current subscription
			if er := getJSON(tx, subscriptionNamespace, key, &current); er != nil {
				return er
			}
			if !current.Active || current.Checkpoint != step.from {
				return nil // Another scan of it moved it on.
			}
			var er error
			f, er = s.applySourceStepInTx(tx, key, &current, step)
			active = current.Active
			return er
		}); err != nil {
			return failed, err
		}
		if f != nil {
			failed = append(failed, f)
		}
		if !active || step.done || f != nil && f.Held {
			return failed, nil
		}
	}
}

// scanSource decides the next step of the subscription at key.
func (s *Scheduler) scanSource(ctx context.Context, key string) (sourceStep, error) {
	var step sourceStep
	var sub subscription
	var live []domain.AcceptedEvent
	var idle bool // over, or refused until the minute turns
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		step, sub, live = sourceStep{}, subscription{}, nil
		if er := getJSON(tx, subscriptionNamespace, key, &sub); er != nil {
			return er
		}
		step.from, step.through = sub.Checkpoint, sub.Checkpoint
		if idle = !sub.Active || s.now().Before(sub.RetryAt); idle {
			return nil
		}
		wait, er := tx.Wait(sub.Request.WaitID)
		if er != nil {
			return er
		}
		work, er := tx.Work(sub.WorkID)
		if er != nil {
			return er
		}
		if step.scopes, er = captureAliasScopesInTx(tx, sub.Request.SourceScopeID, sub.TargetScopeID); er != nil {
			return er
		}
		if step.ended = wait.State != domain.WaitActive || work.State.Terminal(); step.ended {
			return nil
		}
		latest, er := tx.LatestSequence()
		if er != nil {
			return er
		}
		if latest <= sub.Checkpoint {
			return nil
		}
		if live, er = tx.CorrelationEvents(sub.Request.SourceKey, sub.Checkpoint, subscriptionPage); er != nil {
			return er
		}
		step.through, step.done = latest, true
		if len(live) == subscriptionPage {
			step.through, step.done = live[len(live)-1].Sequence, false
		}
		return nil
	}); err != nil {
		return step, err
	}
	if idle {
		return step, nil
	}
	if err := s.authorizeAlias(ctx, sub); err != nil {
		return step, err
	}
	if step.ended || step.through <= step.from {
		return step, nil
	}
	var archived []domain.AcceptedEvent
	if s.options.EventArchive != nil {
		var err error
		if archived, err = s.options.EventArchive.CorrelationEvents(ctx, sub.Request.SourceKey, sub.Checkpoint, 0); err != nil {
			if ctx.Err() != nil {
				return step, ctx.Err()
			}
			return step, fmt.Errorf("%w: wait %s: %w", ErrDependencyArchiveUnavailable, sub.Request.WaitID, err)
		}
	}
	for _, source := range mergeArchivedEvents(live, archived, sub.Checkpoint) {
		if source.Sequence > step.through {
			break
		}
		if !sub.Request.counts(source.Sequence) || len(sub.Request.Types) > 0 && !slices.Contains(sub.Request.Types, source.Event.Type) {
			continue
		}
		if sub.Request.Filter != nil {
			if s.options.AliasFilter == nil {
				continue
			}
			match, err := s.options.AliasFilter(sub.Request.Namespace, *sub.Request.Filter, source.Event)
			if err == nil && !match {
				continue
			}
			step.err = err
		}
		step.event = &source
		step.through, step.done = source.Sequence, false
		break
	}
	return step, nil
}

// mergeArchivedEvents adds to the live page the archived records after the
// checkpoint, in sequence order. A record in both, from a pass that stopped
// between copying and retiring, is answered from the live log.
func mergeArchivedEvents(live, archived []domain.AcceptedEvent, checkpoint uint64) []domain.AcceptedEvent {
	if len(archived) == 0 {
		return live
	}
	held := make(map[uint64]bool, len(live))
	for _, a := range live {
		held[a.Sequence] = true
	}
	out := append(make([]domain.AcceptedEvent, 0, len(live)+len(archived)), live...)
	for _, a := range archived {
		if a.Sequence > checkpoint && !held[a.Sequence] {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b domain.AcceptedEvent) int { return cmp.Compare(a.Sequence, b.Sequence) })
	return out
}
func (s *Scheduler) authorizeAlias(ctx context.Context, sub subscription) error {
	if sub.Request.SourceScopeID == sub.TargetScopeID {
		return nil
	}
	if s.options.AuthorizeAlias == nil {
		return extension.ErrUnauthorized
	}
	return s.options.AuthorizeAlias(ctx, AliasAuthorization{SourceScopeID: sub.Request.SourceScopeID, TargetScopeID: sub.TargetScopeID, Generation: s.options.Generation})
}

// SubscriptionPass is what one pass over the active subscriptions covered,
// by Wait: those active when it began, and those it scanned.
type SubscriptionPass struct {
	Active, Scanned map[domain.ID]bool
}

// ReconcileSubscriptions is ReconcileSubscriptionsWhile with no bound but
// limit.
func (s *Scheduler) ReconcileSubscriptions(ctx context.Context, limit int) error {
	_, err := s.ReconcileSubscriptionsWhile(ctx, limit, func() bool { return true })
	return err
}

// ReconcileSubscriptionsWhile scans up to limit active subscriptions,
// stopping early once more answers false. It scans at least one, and its
// durable cursor starts the next pass after the last one scanned, so
// however short each pass is, every subscription has its turn. One it leaves
// behind accepted history keeps the daemon from being quiescent
// (QuiescenceInTx), so that next pass comes.
func (s *Scheduler) ReconcileSubscriptionsWhile(ctx context.Context, limit int, more func() bool) (SubscriptionPass, error) {
	pass := SubscriptionPass{Active: map[domain.ID]bool{}, Scanned: map[domain.ID]bool{}}
	if limit < 1 || limit > 200 {
		return pass, storage.ErrInvalid
	}
	if err := s.indexSubscriptions(ctx); err != nil {
		return pass, err
	}
	if err := s.installPendingSubscriptions(ctx, limit, more); err != nil {
		return pass, err
	}
	var rows []activeSubscription
	var cursor string
	// Choosing what to scan only reads, and each scan's own transaction
	// checks its subscription again, so the choice reads a View, off the
	// writer lock (#1130).
	if err := storage.View(ctx, s.store, s.now(), func(tx storage.Tx) error {
		cursor = ""
		var er error
		rows, er = activeSubscriptionsInTx(tx)
		if er != nil {
			return er
		}
		er = getJSON(tx, waitNamespace, "subscription_cursor", &cursor)
		if errors.Is(er, storage.ErrNotFound) {
			return nil
		}
		return er
	}); err != nil {
		return pass, err
	}
	ordered := make([]activeSubscription, 0, len(rows))
	for _, row := range rows {
		if row.key > cursor {
			ordered = append(ordered, row)
		}
	}
	for _, row := range rows {
		if row.key <= cursor {
			ordered = append(ordered, row)
		}
	}
	rows = ordered
	for _, row := range rows {
		pass.Active[row.sub.Request.WaitID] = true
	}
	count := 0
	var unanswered []error
	// down is the namespaces whose filter couldn't be reached in this pass:
	// their other filtered subscriptions wait for the next pass rather than
	// each spend the in-transaction deadline on a filter that isn't
	// answering. A failure the extension returned about one Event says
	// nothing about the others, so it doesn't trip it. skipped is the first
	// row it held back: the next pass starts with it.
	down := map[string]bool{}
	skipped := -1
	for i, row := range rows {
		sub := row.sub
		if sub.Request.Filter != nil && down[sub.Request.Namespace] {
			if skipped < 0 {
				skipped = i
			}
			continue
		}
		if count >= limit || count > 0 && !more() {
			break
		}
		count++
		if err := s.transact(ctx, nil, func(tx storage.Tx) error {
			return putJSON(tx, waitNamespace, "subscription_cursor", row.key)
		}); err != nil {
			return pass, err
		}
		failed, err := s.reconcileSubscription(ctx, row.key)
		if errors.Is(err, ErrDependencyArchiveUnavailable) {
			unanswered = append(unanswered, err)
			continue
		}
		if err != nil {
			return pass, err
		}
		pass.Scanned[sub.Request.WaitID] = true
		for _, f := range failed {
			unanswered = append(unanswered, f)
			if f.Held && f.Unreachable {
				down[f.Namespace] = true
			}
		}
	}
	if skipped > 0 {
		// Rows after the skipped ones moved the cursor past them; put it
		// back just before the first, so they aren't always behind the
		// subscription that tripped the breaker.
		if err := s.transact(ctx, nil, func(tx storage.Tx) error {
			return putJSON(tx, waitNamespace, "subscription_cursor", rows[skipped-1].key)
		}); err != nil {
			return pass, err
		}
	}
	return pass, errors.Join(unanswered...)
}

// applySourceStepInTx applies one step of the subscription's scan: it aliases
// the Event that matched onto the waiting Work and moves the checkpoint past
// what the step judged. When the dependency filter couldn't answer about an
// Event, the checkpoint stays before it, so a later pass asks again rather
// than passing a one-time occurrence (a merge) by, and failed names it
// (Held). Past the bounds (failedPasses, failedFor) the Event is passed by
// instead, recorded on the subscription and in failed.
func (s *Scheduler) applySourceStepInTx(tx storage.Tx, key string, sub *subscription, step sourceStep) (failed *DependencyFilterError, err error) {
	wait, err := tx.Wait(sub.Request.WaitID)
	if err != nil {
		return nil, err
	}
	work, err := tx.Work(sub.WorkID)
	if err != nil {
		return nil, err
	}
	if wait.State != domain.WaitActive || work.State.Terminal() {
		sub.Active = false
		return nil, putSubscriptionInTx(tx, key, *sub)
	}
	var meta waitMetadata
	if err = getJSON(tx, waitNamespace, identity(string(wait.ID)), &meta); err != nil {
		return nil, err
	}
	sub.RetryAt = time.Time{}
	sub.Checkpoint = step.through
	if step.err != nil {
		if failed = s.unansweredInTx(sub, *step.event, step.err); failed.Held {
			sub.Checkpoint = max(step.from, step.event.Sequence-1)
		}
		return failed, putSubscriptionInTx(tx, key, *sub)
	}
	if sub.Unanswered != nil && sub.Unanswered.Sequence <= step.through {
		sub.Unanswered = nil
	}
	if step.event == nil {
		return nil, putSubscriptionInTx(tx, key, *sub)
	}
	source := *step.event
	scope, err := scopeForEvent(tx, source)
	if err != nil {
		return nil, err
	}
	if scope != sub.Request.SourceScopeID {
		return nil, errSubscriptionRefused
	}
	data, _ := json.Marshal(struct {
		Subscription string `json:"subscription"`
		Event        string `json:"event"`
		SourceType   string `json:"source_type"`
		Label        string `json:"label,omitempty"`
	}{sub.Request.ID, string(source.Event.ID), source.Event.Type, sub.Request.Label})
	parent := source.Event.ID
	if meta.Released != "" {
		parent = meta.Released
	}
	event := domain.Event{ID: domain.ID("alias/" + identity(sub.Request.Namespace, sub.Request.ID, string(source.Event.ID))), Source: subscriptionSource, DeliveryID: identity(sub.Request.Namespace, sub.Request.ID, string(source.Event.ID)), Type: sub.Request.AliasType, WorkID: sub.WorkID, CorrelationKey: &sub.Request.TargetKey, CausationID: parent, OccurredAt: source.Event.OccurredAt, ReceivedAt: s.now(), Data: domain.Payload{Schema: "core.subscription.alias.v1", Data: data}}
	_, _, err = AcceptDerivedInTx(tx, s.now(), s.options.CausalLimits, work.ScopeID, parent, event)
	if errors.Is(err, ErrCausalRejected) {
		// The source may happen only once (a merge), so a refusal never
		// passes it by: the checkpoint stays before it.
		sub.Checkpoint = max(step.from, source.Sequence-1)
		if rateRefused(err) {
			sub.RetryAt = nextMinute(s.now())
			return nil, putSubscriptionInTx(tx, key, *sub)
		}
		if e := putSubscriptionInTx(tx, key, *sub); e != nil {
			return nil, e
		}
		sub.Active = false // Blocking the wait ends its scans.
		return nil, blockWaitInTx(tx, s.now(), work, wait, meta, source.Event.ID, err)
	}
	if err != nil {
		return nil, err
	}
	if err = putSubscriptionInTx(tx, key, *sub); err != nil {
		return nil, err
	}
	if _, err = WakeWaitInTx(tx, s.now(), s.options.CausalLimits, wait.ID); err != nil {
		return nil, err
	}
	current, err := tx.Wait(wait.ID)
	if err != nil {
		return nil, err
	}
	if current.State != domain.WaitActive {
		sub.Active = false
		return nil, putSubscriptionInTx(tx, key, *sub)
	}
	if err = getJSON(tx, waitNamespace, identity(string(wait.ID)), &meta); err != nil {
		return nil, err
	}
	if meta.Blocked {
		sub.Active = false // The alias is accepted; blocking the wait ended its scan.
	}
	return nil, nil
}

// unansweredInTx counts one more pass whose filter couldn't answer about
// source and decides whether the subscription holds before it or passes it
// by (recorded as PassedBy). An unreachable filter always holds; only the
// extension's own failures on the Event, past both bounds, pass it by.
func (s *Scheduler) unansweredInTx(sub *subscription, source domain.AcceptedEvent, cause error) *DependencyFilterError {
	now := s.now()
	u := sub.Unanswered
	if u == nil || u.Sequence != source.Sequence {
		u = &unansweredEvent{EventID: source.Event.ID, Sequence: source.Sequence, Since: now}
	}
	u.Passes++
	u.Error = cause.Error()
	unreachable := !errors.Is(cause, extension.ErrFilterFailed)
	if !unreachable {
		u.Failures++
		if u.FailedSince == nil {
			at := now
			u.FailedSince = &at
		}
	}
	f := &DependencyFilterError{WaitID: sub.Request.WaitID, WorkID: sub.WorkID, Namespace: sub.Request.Namespace, Label: sub.Request.Label, EventID: u.EventID, Sequence: u.Sequence, Passes: u.Passes, Failures: u.Failures, Since: u.Since, Unreachable: unreachable, Held: true, Err: cause}
	if !unreachable && u.Failures >= failedPasses && now.Sub(*u.FailedSince) >= failedFor {
		f.Held = false
		sub.Unanswered, sub.PassedBy = nil, u
		return f
	}
	sub.Unanswered = u
	return f
}

// activeWaitInTx is the Wait that waiting Work is parked on.
func activeWaitInTx(tx storage.Tx, work domain.ID) (domain.Wait, error) {
	waits, err := tx.ListWaits(work)
	if err != nil {
		return domain.Wait{}, err
	}
	for _, w := range waits {
		if w.State == domain.WaitActive {
			return w, nil
		}
	}
	return domain.Wait{}, storage.ErrInvalid
}

// waitAnswer is what the routes said about an Event for waiting Work.
type waitAnswer struct {
	// skip records that no route passes it to the Work; nil when one does.
	skip *RouteRecord
	// wake: its route wakes the Work whatever the Wait matches.
	wake bool
	// failed is why the routes gave no answer.
	failed error
}

// routeWaitingInTx handles predicates before ordinary route policy. It queues
// input that doesn't wake the Work as context without making it ready, unless
// no route passes it to the Work: then, unless it matches the wait, it is
// recorded as that, as routing a Work that isn't waiting would.
//
// Without an answer from its routes it is left for them (answer.failed), unless
// it is news that wakes the Wait whatever they say (heardAnyway). The answer that
// follows a failure is judged as a first one is, wherever the wait's scan has got
// to (QueuedInput.Late), except that what is recorded as no input stays in the
// Work's history, where it has been since the failure.
func routeWaitingInTx(tx storage.Tx, now time.Time, limits CausalLimits, id domain.ID, answer waitAnswer) (bool, error) {
	a, err := tx.Event(id)
	if err != nil {
		return false, err
	}
	if a.Routed {
		return true, nil
	}
	work, err := routeOwner(tx, a.Event)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if work.State != domain.WorkWaiting {
		return false, nil
	}
	active, err := activeWaitInTx(tx, work.ID)
	if err != nil {
		return false, err
	}
	var meta waitMetadata
	if err = getJSON(tx, waitNamespace, identity(string(active.ID)), &meta); err != nil {
		return false, err
	}
	inherited, err := inheritedKeysInTx(tx, work)
	if err != nil {
		return false, err
	}
	matches := waitMatches(active, asSuccessorInput(inherited, work, a)) || timeoutMatches(meta, a)
	if !matches && toldOfLoss(a.Event) {
		if matches, err = lateSelectsInTx(tx, active, work, inherited, a); err != nil {
			return false, err
		}
	}
	anyway := matches && heardAnyway(meta, a)
	if answer.failed != nil && !anyway {
		return false, answer.failed
	}
	late, err := answerDueInTx(tx, active, meta, a)
	if err != nil {
		return false, err
	}
	late = late || setAside(a) || toldOfLoss(a.Event)
	if late && answer.skip != nil && !matches {
		return true, settleUnmatchedInTx(tx, *answer.skip, work.ID)
	}
	input := QueuedInput{EventID: a.Event.ID, Sequence: a.Sequence, Binding: meta.Binding, Wake: answer.wake, Late: late}
	queued := queueKey(work.ID, a.Sequence)
	if input.Wake || input.Late {
		scope, er := scopeForEvent(tx, a)
		if er != nil {
			return false, er
		}
		if scope != "" && scope != work.ScopeID {
			return false, storage.ErrConflict
		}
		// Queued first, so the wake below picks it up as it does input
		// queued before the wait.
		if err = putJSON(tx, queueNamespace, queued, input); err != nil {
			return false, err
		}
	}
	if _, err = wakeWaitInTx(tx, now, limits, active.ID, id); err != nil {
		return false, err
	}
	a, err = tx.Event(id)
	if err != nil {
		return false, err
	}
	if a.Routed {
		return true, nil
	}
	current, err := tx.Work(work.ID)
	if err != nil {
		return false, err
	}
	if current.State != domain.WorkWaiting {
		// Something earlier woke the Work: this is routed as its ordinary
		// input next.
		if input.Wake || input.Late {
			err = tx.Delete(queueNamespace, queued)
		}
		return false, err
	}
	// The Work's earlier input, then the Event itself, in acceptance order.
	all, err := unroutedInputTo(tx, work, 0, a.Sequence)
	if err != nil {
		return false, err
	}
	for _, prior := range all {
		if prior, err = setAsideFailedInTx(tx, now, active, meta, work.ID, prior); err != nil {
			return false, err
		}
		if prior.Routed || setAside(prior) {
			continue
		}
		if held, er := awaitsRouteInTx(tx, meta, prior); er != nil {
			return false, er
		} else if held {
			// Its route hasn't been asked, so it isn't known to be input.
			return false, storage.ErrConflict
		}
		if err = queueContextInTx(tx, work, prior, QueuedInput{Binding: meta.Binding}); err != nil {
			return false, err
		}
	}
	// A matching input that didn't wake the Work (its wake is blocked) stays
	// context: it is what the wait is for.
	if answer.skip != nil && !matches {
		if err = putJSON(tx, routeNamespace, identity(string(id)), *answer.skip); err != nil {
			return false, err
		}
		return true, tx.MarkRouted(id, "", answer.skip.Policy)
	}
	return true, queueContextInTx(tx, work, a, input)
}

// queueContextInTx queues a for waiting Work as context, once a is checked to be
// that Work's input.
func queueContextInTx(tx storage.Tx, work domain.Work, a domain.AcceptedEvent, input QueuedInput) error {
	scope, err := scopeForEvent(tx, a)
	if err != nil {
		return err
	}
	if scope != "" && scope != work.ScopeID {
		return storage.ErrConflict
	}
	owner, err := inputOwner(tx, a)
	if err != nil {
		return err
	}
	if owner.ID != work.ID {
		return storage.ErrInvalid
	}
	return queueWaitInput(tx, work.ID, a, dispositionWaitContext, input)
}

func captureAliasScopesInTx(tx storage.Tx, source, target domain.ID) ([]domain.Scope, error) {
	var scopes []domain.Scope
	seen := map[domain.ID]bool{}
	for _, id := range []domain.ID{source, target} {
		chain, err := scopeChain(tx, id)
		if err != nil {
			return nil, err
		}
		for _, scopeID := range chain {
			if seen[scopeID] {
				continue
			}
			scope, err := tx.Scope(scopeID)
			if err != nil {
				return nil, err
			}
			seen[scopeID] = true
			scopes = append(scopes, scope)
		}
	}
	return scopes, nil
}

// acknowledgeWaiting records a finished/suspended executor observation after the
// registration transaction has already released its lease. It cannot register
// predicates, wake Work or acknowledge a later resumed epoch.
func (s *Scheduler) acknowledgeWaiting(ctx context.Context, ref domain.LeaseRef, result extension.Result) error {
	return s.transact(ctx, nil, func(tx storage.Tx) error {
		state, err := attemptState(tx, ref.ExecutionID)
		if err != nil {
			return err
		}
		result := result
		if err := withoutReleased(tx, ref.ExecutionID, &result); err != nil {
			return err
		}
		x, err := tx.Execution(ref.ExecutionID)
		if err != nil {
			return err
		}
		if state.Epoch != ref.Epoch || x.Lease.Epoch != ref.Epoch {
			return storage.ErrLeaseLost
		}
		if state.WaitID == "" || x.State != domain.ExecutionParked && x.State != domain.ExecutionWaiting {
			return extension.ErrUnsupported
		}
		wait, err := tx.Wait(state.WaitID)
		if err != nil {
			return err
		}
		if wait.ExecutionID != x.ID {
			return storage.ErrInvalid
		}
		if x.State == domain.ExecutionParked {
			x.Outcome = &result.Outcome
			publishArtifacts(&x, result.Artifacts)
			if err = tx.PutExecution(x, x.Revision); err != nil {
				return err
			}
			if err = s.turnEndedInTx(tx, x, s.now()); err != nil {
				return err
			}
		} else if x.Outcome == nil || !reflect.DeepEqual(*x.Outcome, result.Outcome) || !(len(x.Artifacts) == 0 && len(result.Artifacts) == 0 || reflect.DeepEqual(x.Artifacts, result.Artifacts)) {
			return storage.ErrConflict
		}
		state.Result, state.landedAt = &result, s.now()
		state.turnOutput(result)
		return putAttemptState(tx, state)
	})
}
