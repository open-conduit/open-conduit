package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Route failures. A route that errs, hangs or panics must not
// hold its Event, and with it the Work it targets, pending forever: each
// failure is counted on the Event, retried after a growing backoff, and
// after MaxRouteFailures (or straight away when retrying cannot help) the
// Event is routed with the "failed" disposition. It stays in the Work's
// history and in telemetry, and an operator can route a copy again.
//
// Work's later input waits meanwhile, so it is read in order. Waiting Work is
// the exception, as a failing route must not hold up what its Wait is for: the
// Event is set aside (storage.Tx.SetAside). The Wait isn't judged on it, since
// only the route says whether it is input. Once the route answers, the Event is
// routed like any other, by the state its Work is in by then.

const routeFailureNamespace = "core.routing.failures"

const (
	// DefaultRouteTimeout bounds one route handler's decision.
	DefaultRouteTimeout = 5 * time.Second
	// DefaultMaxRouteFailures is how many retryable failures an Event is
	// given before it is routed as failed.
	DefaultMaxRouteFailures = 5
	// DefaultRouteFailureWindow is the least time between an Event's first
	// retryable failure and routing giving up on it, so an extension
	// restarting or a dependency down for a while doesn't lose good input.
	DefaultRouteFailureWindow = 15 * time.Minute
	// routeBackoffCap bounds the wait between tries.
	routeBackoffCap = 5 * time.Minute
	// routeBackoffBase is the wait after the first failure; it doubles
	// with each one after.
	routeBackoffBase = 2 * time.Second
	// routeNotRunningCap bounds it for RouteHandlerNotRunning, so an Event
	// that RetryNotRunning just missed isn't left long once its package runs.
	routeNotRunningCap = 30 * time.Second
	routeErrorLimit    = 2048
)

// ErrHandlerNotRunning is a route handler whose package the host knows isn't
// running. It says nothing about the Event, so the Event is kept however long
// it lasts (RouteHandlerNotRunning), never given up on.
var ErrHandlerNotRunning = errors.New("the route's package isn't running")

// ErrHandlerPanicked is a route handler that panicked in a process of its own,
// where match can't recover it. It is given up on like one that panicked here.
var ErrHandlerPanicked = errors.New("the route's handler panicked")

// DispositionFailed marks an Event routing gave up on.
const DispositionFailed = "failed"

// DispositionSkipped marks an Event an operator told routing to skip.
const DispositionSkipped = "skipped"

// Route failure codes.
const (
	RouteHandlerMissing = "handler_missing"
	RouteBindingInvalid = "binding_invalid"
	RoutePolicyInvalid  = "policy_invalid"
	RouteHandlerFailed  = "handler_failed"
	RouteHandlerInvalid = "handler_invalid"
	RouteHandlerTimeout = "handler_timeout"
	RouteHandlerPanic   = "handler_panic"
	// RouteHandlerNotRunning is ErrHandlerNotRunning: retried until the
	// package runs or the configuration changes, whatever MaxRouteFailures
	// and RouteFailureWindow say.
	RouteHandlerNotRunning = "handler_not_running"
	// RouteIdentityConflict is an IdentityError: what the Event names
	// disagrees, so it is input to no Work and no route was asked about it.
	RouteIdentityConflict = "identity_conflict"
)

// RouteError is a route's failure to decide an Event. Retryable failures
// count towards MaxRouteFailures; the rest are given up on at once.
type RouteError struct {
	EventID domain.ID
	// WorkID is the Work the Event is for, if there is one yet. It is set
	// once the failure is counted.
	WorkID    domain.ID
	Route     string
	Code      string
	Retryable bool
	// Attempts is how many failures the Event has had, this one included.
	Attempts int
	// DeadLettered is set once routing gave up on the Event and routed it as
	// failed.
	DeadLettered bool
	// Backoff is set when the Event was not tried because its last
	// failure's backoff has not passed.
	Backoff bool
	Err     error
}

func (e *RouteError) Error() string {
	if e.Err == nil {
		return "route " + e.Code
	}
	return "route " + e.Code + ": " + e.Err.Error()
}
func (e *RouteError) Unwrap() error { return e.Err }

// RouteFailure is the durable count of an unrouted Event's failures.
type RouteFailure struct {
	EventID domain.ID
	// WorkID is the Work the Event is for, if there was one.
	WorkID      domain.ID `json:",omitempty"`
	Route, Code string
	Error       string
	// Generation is the configuration the failures were under: a new one
	// is tried at once, since it may have fixed the route.
	Generation  string
	Attempts    int
	First, Last time.Time
	Next        time.Time
}

func routeFailureKey(event domain.ID) string { return identity(string(event)) }

func truncateRouteError(s string) string {
	if len(s) > routeErrorLimit {
		return s[:routeErrorLimit]
	}
	return s
}

func (r *Router) routeTimeout() time.Duration {
	if r.options.RouteTimeout > 0 {
		return r.options.RouteTimeout
	}
	return DefaultRouteTimeout
}

func (r *Router) routeFailureWindow() time.Duration {
	if r.options.RouteFailureWindow > 0 {
		return r.options.RouteFailureWindow
	}
	return DefaultRouteFailureWindow
}

func (r *Router) maxRouteFailures() int {
	if r.options.MaxRouteFailures > 0 {
		return r.options.MaxRouteFailures
	}
	return DefaultMaxRouteFailures
}

// match asks one handler for its decision under the route deadline. The
// handler runs on its own goroutine, so one that ignores its context or
// never returns cannot hold routing, and a panic is turned into an error
// carrying the stack.
func (r *Router) match(ctx context.Context, event domain.ID, route domain.Route, h extension.RouteHandler, in extension.RouteInput) (extension.RouteDecision, error) {
	cx, cancel := context.WithTimeout(ctx, r.routeTimeout())
	defer cancel()
	type result struct {
		d   extension.RouteDecision
		err error
	}
	done := make(chan result, 1)
	go func() {
		defer func() {
			if v := recover(); v != nil {
				done <- result{err: &RouteError{EventID: event, Route: route.Name, Code: RouteHandlerPanic, Err: fmt.Errorf("panic: %v\n%s", v, debug.Stack())}}
			}
		}()
		d, err := h.Match(cx, in)
		done <- result{d, err}
	}()
	var res result
	select {
	case res = <-done:
	case <-cx.Done():
		if ctx.Err() != nil {
			return extension.RouteDecision{}, ctx.Err()
		}
		return extension.RouteDecision{}, &RouteError{EventID: event, Route: route.Name, Code: RouteHandlerTimeout, Retryable: true, Err: fmt.Errorf("no decision within %s", r.routeTimeout())}
	}
	if res.err == nil {
		return res.d, nil
	}
	var re *RouteError
	if errors.As(res.err, &re) {
		return res.d, re
	}
	if ctx.Err() != nil {
		return res.d, ctx.Err()
	}
	if errors.Is(res.err, ErrHandlerNotRunning) {
		return res.d, &RouteError{EventID: event, Route: route.Name, Code: RouteHandlerNotRunning, Retryable: true, Err: res.err}
	}
	if errors.Is(res.err, ErrHandlerPanicked) {
		return res.d, &RouteError{EventID: event, Route: route.Name, Code: RouteHandlerPanic, Err: res.err}
	}
	if errors.Is(res.err, context.DeadlineExceeded) {
		return res.d, &RouteError{EventID: event, Route: route.Name, Code: RouteHandlerTimeout, Retryable: true, Err: res.err}
	}
	if errors.Is(res.err, extension.ErrInvalid) {
		// The handler says the input itself is malformed: it will say so
		// again.
		return res.d, &RouteError{EventID: event, Route: route.Name, Code: RouteHandlerInvalid, Err: res.err}
	}
	return res.d, &RouteError{EventID: event, Route: route.Name, Code: RouteHandlerFailed, Retryable: true, Err: res.err}
}

// routeFailedForGood reports whether err is a route's failure that asking
// again can't mend.
func routeFailedForGood(err error) bool {
	var re *RouteError
	return errors.As(err, &re) && !re.Retryable
}

// routeConfigError is a route that cannot be evaluated as configured (its
// handler or binding is gone): retrying the same generation cannot help.
func routeConfigError(event domain.ID, route domain.Route, code string, err error) error {
	return &RouteError{EventID: event, Route: route.Name, Code: code, Err: err}
}

// backoffInTx reports a not-yet-due retry of event as a RouteError.
func (r *Router) backoffInTx(tx storage.Tx, event domain.ID) error {
	var f RouteFailure
	err := getJSON(tx, routeFailureNamespace, routeFailureKey(event), &f)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if f.Generation == r.options.Generation && r.now().Before(f.Next) {
		return &RouteError{EventID: event, WorkID: f.WorkID, Route: f.Route, Code: f.Code, Retryable: true, Attempts: f.Attempts, Backoff: true, Err: fmt.Errorf("retried after %s: %s", f.Next.Format(time.RFC3339), f.Error)}
	}
	return nil
}

// RetryNotRunning makes every Event kept because its route's package wasn't
// running (RouteHandlerNotRunning) due at once. The host calls it when it has
// started such a package, so its Events don't wait out a backoff that grew
// while it was gone.
func (r *Router) RetryNotRunning(ctx context.Context) error {
	return r.transact(ctx, nil, func(tx storage.Tx) error {
		rows, err := tx.List(routeFailureNamespace, "")
		if err != nil {
			return err
		}
		for _, row := range rows {
			var f RouteFailure
			if err = json.Unmarshal(row.Value, &f); err != nil {
				return err
			}
			if f.Code != RouteHandlerNotRunning || f.Next.IsZero() {
				continue
			}
			f.Next = time.Time{}
			if err = putJSON(tx, routeFailureNamespace, row.Key, f); err != nil {
				return err
			}
		}
		return nil
	})
}

// fail counts re against its Event and, once it may not be retried, routes
// the Event as failed. A failure inside the backoff of the last one (an
// earlier input evaluated again in another's batch) is not counted again. An
// Event still to be retried is set aside when its Work is waiting.
func (r *Router) fail(ctx context.Context, re *RouteError) error {
	counted := *re
	return r.transact(ctx, nil, func(tx storage.Tx) error {
		*re = counted
		return r.failInTx(tx, re)
	})
}

func (r *Router) failInTx(tx storage.Tx, re *RouteError) error {
	a, e := tx.Event(re.EventID)
	if e != nil || a.Routed {
		return e
	}
	key := routeFailureKey(re.EventID)
	f, failing, e := RouteFailureInTx(tx, re.EventID)
	if e != nil {
		return e
	}
	w, e := inputOwner(tx, a)
	if e == nil {
		re.WorkID = w.ID
	}
	if re.Code == RouteIdentityConflict && !routeIdentityConflict(e) {
		// A key attached since makes them agree: the next try routes it.
		return nil
	}
	waiting := e == nil && w.State == domain.WorkWaiting
	retried := func() error {
		if !waiting {
			return nil
		}
		return tx.SetAside(a.Event.ID, w.ID)
	}
	now := r.now()
	if !failing {
		f = RouteFailure{EventID: re.EventID, First: now}
	} else if re.Retryable && f.Generation == r.options.Generation && now.Before(f.Next) {
		re.Attempts = f.Attempts
		return retried()
	}
	f.count(re, now, r.options.Generation)
	limit := routeBackoffCap
	if re.Code == RouteHandlerNotRunning {
		limit = routeNotRunningCap
	}
	f.Next = now.Add(min(routeBackoffBase<<min(f.Attempts-1, 10), limit))
	re.Attempts = f.Attempts
	if re.Retryable && (re.Code == RouteHandlerNotRunning || f.Attempts < r.maxRouteFailures() || now.Sub(f.First) < r.routeFailureWindow()) {
		if e := putJSON(tx, routeFailureNamespace, key, f); e != nil {
			return e
		}
		return retried()
	}
	re.DeadLettered = true
	return deadLetterInTx(tx, now, a, f)
}

// count adds failure re, under configuration generation, to f.
func (f *RouteFailure) count(re *RouteError, now time.Time, generation string) {
	if f.Code == RouteHandlerNotRunning && re.Code != RouteHandlerNotRunning {
		// The package runs now. How long it was gone is no part of how
		// long its handler has been failing.
		f.Attempts, f.First = 0, now
	}
	f.Attempts++
	f.WorkID, f.Route, f.Code, f.Last, f.Generation = re.WorkID, re.Route, re.Code, now, generation
	f.Error = re.Code
	if re.Err != nil {
		f.Error = truncateRouteError(re.Err.Error())
	}
}

// deadLetterInTx routes a as failed, on the Work it targets when there is
// one, so it shows in that Work's history and no longer holds its input. One
// whose names disagree is routed on no Work, as it is input to none: it needn't
// follow the earlier input of the Work it names, whose history has it anyway
// (storage.Tx's WorkEvents).
func deadLetterInTx(tx storage.Tx, now time.Time, a domain.AcceptedEvent, f RouteFailure) error {
	var work, named domain.ID
	w, e := inputOwner(tx, a)
	var re *RouteError
	if e == nil {
		work, named = w.ID, w.ID
	} else if errors.As(e, &re) {
		named = re.WorkID
	}
	rec := RouteRecord{EventID: a.Event.ID, WorkID: named, Route: f.Route, Generation: f.Generation, Policy: DispositionFailed, Reason: f.Code, Error: f.Error, Attempts: f.Attempts}
	if e := putJSON(tx, routeNamespace, identity(string(a.Event.ID)), rec); e != nil {
		return e
	}
	if e := tx.Delete(routeFailureNamespace, routeFailureKey(a.Event.ID)); e != nil {
		return e
	}
	if e := tx.MarkRouted(a.Event.ID, work, DispositionFailed); e != nil || work == "" || w.State.Terminal() {
		return e
	}
	return tellFailedInTx(tx, now, w, a, f.Code)
}

// inputFailedID is the domain.TypeInputFailed Event that tells a Work that event
// was given up on.
func inputFailedID(event domain.ID) domain.ID {
	return domain.ID("input-failed/" + identity(string(event)))
}

// tellFailedInTx tells Work w that a, an Event for it, was given up on for the
// reason code. The Work never gets a, as no route said that it may, but it must
// know that something didn't reach it: it may be waiting for just that. Like a
// child's end, it is a fact, recorded whatever the causal limits say. No route is
// asked about it (Router.evaluate), so it can't fail as a did, and it carries no
// key, so only a Wait that a matches takes it (waitWinnerInTx).
func tellFailedInTx(tx storage.Tx, now time.Time, w domain.Work, a domain.AcceptedEvent, code string) error {
	data, err := json.Marshal(domain.InputFailed{Type: a.Event.Type, Sequence: a.Sequence, Reason: code})
	if err != nil {
		return err
	}
	id := inputFailedID(a.Event.ID)
	_, _, err = AcceptInTx(tx, w.ScopeID, domain.Event{ID: id, Type: domain.TypeInputFailed, Source: domain.LineageSource, DeliveryID: string(id),
		WorkID: w.ID, CausationID: a.Event.ID, OccurredAt: now, ReceivedAt: now, Data: domain.Payload{Schema: domain.SchemaInputFailed, Data: data}})
	return err
}

// toldFailed reports whether e tells its Work of an Event that was given up on.
func toldFailed(e domain.Event) bool {
	_, ok := domain.InputFailedOf(e)
	return ok
}

// awaitedAsInTx is the Event a Wait is judged by when a is the Work's input: for
// news that an Event was given up on, that Event, since a Wait for it can't be met
// any other way, else a itself.
func awaitedAsInTx(tx storage.Tx, a domain.AcceptedEvent) (domain.AcceptedEvent, error) {
	if !toldFailed(a.Event) {
		return a, nil
	}
	return tx.Event(a.Event.CausationID)
}

// settleUnmatchedInTx records rec about an Event for waiting Work that no route
// took once they could all answer, and that no Wait asked for. It stays in the
// Work's history, where it has been since a route failed, and is not its input.
func settleUnmatchedInTx(tx storage.Tx, rec RouteRecord, work domain.ID) error {
	rec.WorkID = work
	if err := putJSON(tx, routeNamespace, identity(string(rec.EventID)), rec); err != nil {
		return err
	}
	if err := tx.Delete(routeFailureNamespace, routeFailureKey(rec.EventID)); err != nil {
		return err
	}
	return tx.MarkRouted(rec.EventID, work, rec.Policy)
}

// RepairTakenIn settles what an earlier release left half decided (#1686):
// Events a Wait took in as context while their route was failing, with the
// route still to be asked whether they were input at all. Routing is final, so
// one its waiting Work hasn't read is taken back and accepted again as a copy,
// as an operator's reroute is, and the copy is routed like any new Event. Work
// that has moved on read the Event with the rest, so only the failure is
// forgotten. A second call finds nothing.
func (r *Router) RepairTakenIn(ctx context.Context) ([]RepairedEvent, error) {
	var rows []storage.Entry
	if err := r.view(ctx, func(tx storage.Tx) (e error) { rows, e = tx.List(routeFailureNamespace, ""); return e }); err != nil {
		return nil, err
	}
	var repaired []RepairedEvent
	var failed error
	for _, row := range rows {
		var f RouteFailure
		if err := json.Unmarshal(row.Value, &f); err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		var again *RepairedEvent
		if err := r.transact(ctx, nil, func(tx storage.Tx) (e error) { again, e = r.repairTakenInTx(tx, f.EventID); return e }); err != nil {
			if ctx.Err() != nil {
				return repaired, err
			}
			// One that can't be repaired leaves the others to be.
			failed = errors.Join(failed, err)
			continue
		}
		if again != nil {
			repaired = append(repaired, *again)
		}
	}
	return repaired, failed
}

func (r *Router) repairTakenInTx(tx storage.Tx, id domain.ID) (*RepairedEvent, error) {
	a, err := tx.Event(id)
	if err != nil || !a.Routed {
		return nil, err
	}
	if err = tx.Delete(routeFailureNamespace, routeFailureKey(id)); err != nil || a.Disposition != dispositionWaitContext {
		return nil, err
	}
	w, err := tx.Work(a.RoutedWorkID)
	if err != nil || w.State != domain.WorkWaiting {
		return nil, err
	}
	key := queueKey(w.ID, a.Sequence)
	if _, err = tx.Get(queueNamespace, key); errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if err = tx.Delete(queueNamespace, key); err != nil {
		return nil, err
	}
	copied, err := acceptCopyInTx(tx, r.now(), a, "taken-in")
	if err != nil {
		return nil, err
	}
	return &RepairedEvent{WorkID: w.ID, EventID: copied.Event.ID, Type: a.Event.Type}, nil
}

// RouteFailureInTx reads the failure count of an Event whose route has yet to
// answer about it.
func RouteFailureInTx(tx storage.Tx, event domain.ID) (RouteFailure, bool, error) {
	var f RouteFailure
	err := getJSON(tx, routeFailureNamespace, routeFailureKey(event), &f)
	if errors.Is(err, storage.ErrNotFound) {
		return f, false, nil
	}
	return f, err == nil, err
}
