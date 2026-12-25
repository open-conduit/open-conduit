package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime/debug"
	"slices"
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
// Waiting Work is the exception: its Wait takes the input in at once, as
// context, so a failing route never holds up input the Wait is for. The
// failure stays on record and the route is asked again on the same terms
// (askAgain), since its answer may be that the input wakes the Work.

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
	// TakenIn is set when the Event is input its Work's Wait took in without
	// the route's answer (askAgain), so the failure holds nothing up.
	TakenIn bool
	// DeadLettered is set once routing gave up on the Event: it was routed
	// as failed or, when TakenIn, stays the input it already is.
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

// RouteFailure is the durable count of an Event's failures while a route has
// yet to answer about it: one still unrouted, or one its Work's Wait took in
// (takenInWork).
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
// earlier input evaluated again in another's batch) is not counted again.
func (r *Router) fail(ctx context.Context, re *RouteError) error {
	counted := *re
	return r.transact(ctx, nil, func(tx storage.Tx) error {
		*re = counted
		return r.failInTx(tx, re, false)
	})
}

// failInTx is fail in the caller's transaction. took says the transaction has
// just had a Wait take the Event in without its route's answer.
func (r *Router) failInTx(tx storage.Tx, re *RouteError, took bool) error {
	a, e := tx.Event(re.EventID)
	if e != nil {
		return e
	}
	key := routeFailureKey(re.EventID)
	f, failing, e := RouteFailureInTx(tx, re.EventID)
	if e != nil {
		return e
	}
	if a.Routed {
		// With no failure on record, another caller has its answer.
		w, open, e := takenInWork(tx, a)
		if e != nil || !open || !failing && !took {
			return e
		}
		re.WorkID, re.TakenIn = w.ID, true
	} else {
		w, e := inputOwner(tx, a)
		if e == nil {
			re.WorkID = w.ID
		}
		if re.Code == RouteIdentityConflict && !routeIdentityConflict(e) {
			// A key attached since makes them agree: the next try routes it.
			return nil
		}
	}
	now := r.now()
	if !failing {
		f = RouteFailure{EventID: re.EventID, First: now}
	} else if re.Retryable && f.Generation == r.options.Generation && now.Before(f.Next) {
		re.Attempts = f.Attempts
		return nil
	}
	if f.Code == RouteHandlerNotRunning && re.Code != RouteHandlerNotRunning {
		// The package runs now. How long it was gone is no part of how
		// long its handler has been failing.
		f.Attempts, f.First = 0, now
	}
	f.Attempts++
	f.WorkID, f.Route, f.Code, f.Last, f.Generation = re.WorkID, re.Route, re.Code, now, r.options.Generation
	f.Error = re.Code
	if re.Err != nil {
		f.Error = truncateRouteError(re.Err.Error())
	}
	limit := routeBackoffCap
	if re.Code == RouteHandlerNotRunning {
		limit = routeNotRunningCap
	}
	f.Next = now.Add(min(routeBackoffBase<<min(f.Attempts-1, 10), limit))
	re.Attempts = f.Attempts
	if re.Retryable && (re.Code == RouteHandlerNotRunning || f.Attempts < r.maxRouteFailures() || now.Sub(f.First) < r.routeFailureWindow()) {
		return putJSON(tx, routeFailureNamespace, key, f)
	}
	re.DeadLettered = true
	if re.TakenIn {
		// It is the Work's input already, and stays so: only why its route
		// never answered is left to record.
		return settleTakenInTx(tx, RouteRecord{EventID: re.EventID, WorkID: re.WorkID, Route: f.Route, Generation: r.options.Generation, Policy: a.Disposition, Reason: f.Code, Error: f.Error, Attempts: f.Attempts})
	}
	return r.deadLetterInTx(tx, a, f)
}

// deadLetterInTx routes a as failed, on the Work it targets when there is
// one, so it shows in that Work's history and no longer holds its input. One
// whose names disagree is routed on no Work, as it is input to none: it needn't
// follow the earlier input of the Work it names, whose history has it anyway
// (storage.Tx's WorkEvents).
func (r *Router) deadLetterInTx(tx storage.Tx, a domain.AcceptedEvent, f RouteFailure) error {
	var work, named domain.ID
	w, e := inputOwner(tx, a)
	var re *RouteError
	if e == nil {
		work, named = w.ID, w.ID
	} else if errors.As(e, &re) {
		named = re.WorkID
	}
	rec := RouteRecord{EventID: a.Event.ID, WorkID: named, Route: f.Route, Generation: r.options.Generation, Policy: DispositionFailed, Reason: f.Code, Error: f.Error, Attempts: f.Attempts}
	if e := putJSON(tx, routeNamespace, identity(string(a.Event.ID)), rec); e != nil {
		return e
	}
	if e := tx.Delete(routeFailureNamespace, routeFailureKey(a.Event.ID)); e != nil {
		return e
	}
	return tx.MarkRouted(a.Event.ID, work, DispositionFailed)
}

// takenInWork is the Work whose Wait took routed Event a in as input, and
// whether that Work is still open. With a RouteFailure on record, a's route
// has yet to answer about it.
func takenInWork(tx storage.Tx, a domain.AcceptedEvent) (domain.Work, bool, error) {
	if a.RoutedWorkID == "" || a.Disposition != dispositionWaitContext && a.Disposition != dispositionWake {
		return domain.Work{}, false, nil
	}
	w, err := tx.Work(a.RoutedWorkID)
	return w, err == nil && !w.State.Terminal(), err
}

// settleTakenInTx records rec about input a Wait took in and stops asking its
// routes about it.
func settleTakenInTx(tx storage.Tx, rec RouteRecord) error {
	if err := putJSON(tx, routeNamespace, identity(string(rec.EventID)), rec); err != nil {
		return err
	}
	return tx.Delete(routeFailureNamespace, routeFailureKey(rec.EventID))
}

// Unanswered lists, in acceptance order, the routed Events with a route
// failure still on record: input a Wait took in without its route's answer.
// The host passes each to Route, which asks again once its backoff is over
// and forgets the failure of any that no longer needs an answer.
func (r *Router) Unanswered(ctx context.Context) ([]domain.ID, error) {
	var events []domain.AcceptedEvent
	err := r.view(ctx, func(tx storage.Tx) (e error) { events, e = unansweredInTx(tx); return e })
	ids := make([]domain.ID, len(events))
	for i, a := range events {
		ids[i] = a.Event.ID
	}
	return ids, err
}

func unansweredInTx(tx storage.Tx) (events []domain.AcceptedEvent, err error) {
	rows, err := tx.List(routeFailureNamespace, "")
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		var f RouteFailure
		if err = json.Unmarshal(row.Value, &f); err != nil {
			return nil, err
		}
		a, err := tx.Event(f.EventID)
		if err != nil {
			return nil, err
		}
		if a.Routed {
			events = append(events, a)
		}
	}
	slices.SortFunc(events, func(a, b domain.AcceptedEvent) int { return cmp.Compare(a.Sequence, b.Sequence) })
	return events, nil
}

// askAgain asks the routes about input a Wait took in while they were
// failing, and applies what they say now. Until they answer, are given up on
// or the Work ends, each failure is counted as an unrouted Event's is.
func (r *Router) askAgain(ctx context.Context, id domain.ID) error {
	for {
		var s routeSnapshot
		var open bool
		if err := r.view(ctx, func(tx storage.Tx) (e error) { s, open, e = takenInSnapshot(tx, id); return e }); err != nil {
			return err
		}
		if !open {
			return r.transact(ctx, nil, func(tx storage.Tx) error {
				return tx.Delete(routeFailureNamespace, routeFailureKey(id))
			})
		}
		p, err := r.evaluate(ctx, s, nil)
		if err != nil {
			return err
		}
		err = r.transact(ctx, nil, func(tx storage.Tx) error { return r.answerInTx(tx, s, p) })
		if !errors.Is(err, errRouteRetry) {
			return err
		}
	}
}

// takenInSnapshot is what the routes are asked again about Event id with, and
// whether they still need asking. The Event is as it was when they failed:
// not yet routed.
func takenInSnapshot(tx storage.Tx, id domain.ID) (s routeSnapshot, open bool, err error) {
	if _, failing, e := RouteFailureInTx(tx, id); e != nil || !failing {
		return s, false, e
	}
	if s.event, err = tx.Event(id); err != nil {
		return s, false, err
	}
	w, open, err := takenInWork(tx, s.event)
	if err != nil || !open {
		return s, false, err
	}
	if err = routeContext(tx, &s); err != nil {
		return s, false, err
	}
	s.work = &w
	s.event.Routed, s.event.RoutedWorkID, s.event.Disposition = false, "", ""
	s.addressed, err = addressedBindingInTx(tx, s.event.Event, s.work)
	return s, err == nil, err
}

// answerInTx applies the routes' late answer p about input a Wait took in
// (askAgain). Input that wakes the Work wakes it, from this Wait or, if
// something else woke it first, from the next one it enters without having
// read the input. What turns out not to be its input is taken back out of the
// waiting Work's queue. A match that only attaches gives the Work its keys.
// The display stays as it is: later input may have set it since.
func (r *Router) answerInTx(tx storage.Tx, s routeSnapshot, p routePlan) error {
	id := s.event.Event.ID
	fresh, open, err := takenInSnapshot(tx, id)
	if err != nil || !open {
		return err
	}
	if !reflect.DeepEqual(fresh.scopes, s.scopes) || !reflect.DeepEqual(fresh.work, s.work) {
		return errRouteRetry
	}
	w := *fresh.work
	key := queueKey(w.ID, s.event.Sequence)
	if p.selected != nil && p.decision.Deliver != extension.DeliverNone {
		if err = tx.Delete(routeFailureNamespace, routeFailureKey(id)); err != nil || !p.decision.Wake {
			return err
		}
		var input QueuedInput
		if err = getJSON(tx, queueNamespace, key, &input); errors.Is(err, storage.ErrNotFound) {
			return nil // an attempt has read it
		} else if err != nil {
			return err
		}
		input.Wake = true
		if err = putJSON(tx, queueNamespace, key, input); err != nil || w.State != domain.WorkWaiting {
			return err
		}
		wait, err := activeWaitInTx(tx, w.ID)
		if err != nil {
			return err
		}
		_, err = WakeWaitInTx(tx, r.now(), r.options.CausalLimits, wait.ID)
		return err
	}
	rec := RouteRecord{EventID: id, WorkID: w.ID, Generation: r.options.Generation, Policy: "unmatched", Reason: "no_match", Refusals: p.refusals}
	if p.selected != nil {
		rec.Route, rec.Policy, rec.Reason, rec.Refusals = p.selected.Name, extension.DispositionAttach, "attached", nil
		owned := len(w.CorrelationKeys)
		w.CorrelationKeys = slices.Clone(w.CorrelationKeys)
		appendKeys(&w, p.decision.AttachKeys)
		if len(w.CorrelationKeys) > owned {
			if err = tx.PutWork(w, w.Revision); errors.Is(err, storage.ErrConflict) {
				// Another Work owns one, and may for good.
				return &RouteError{EventID: id, Route: p.selected.Name, Code: RouteHandlerFailed, Retryable: true, Err: fmt.Errorf("attach the route's keys: %w", err)}
			} else if err != nil {
				return err
			}
		}
	}
	if w.State == domain.WorkWaiting {
		if err = tx.Delete(queueNamespace, key); err != nil {
			return err
		}
	}
	return settleTakenInTx(tx, rec)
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
