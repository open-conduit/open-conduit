package integration_test

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// Route failures (issue #342): one Event whose route errs, hangs or panics
// is given up on and routed as failed, so the Work it targets takes its
// later input instead of being held forever.

// poisonHandler routes every Event as routingDecision does, except those
// named "poison", which bad decides.
func poisonHandler(bad func(context.Context) (extension.RouteDecision, error)) extension.RouteHandler {
	return routeHandlerCtx(func(ctx context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
		if strings.HasPrefix(string(in.Event.Event.ID), "poison") {
			return bad(ctx)
		}
		return routingDecision(in)
	})
}

type routeHandlerCtx func(context.Context, extension.RouteInput) (extension.RouteDecision, error)

func (f routeHandlerCtx) Match(ctx context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	return f(ctx, in)
}

// failureRouter is the production router on f's store with h as the
// fixture's only route handler.
func failureRouter(t *testing.T, f conformance.RuntimeFixture, h extension.RouteHandler, timeout time.Duration, max int) *runtime.Router {
	t.Helper()
	r, err := runtime.NewRouter(f.Store, f.Clock.Now, runtime.RouterOptions{Generation: "fixture-generation", Handlers: map[string]extension.RouteHandler{"handler-0": h},
		Bindings:     map[string]runtime.RouteBinding{"fixture": {Executor: routingFixtureExecutor{}}},
		RouteTimeout: timeout, MaxRouteFailures: max})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// stuckWork accepts and routes "first" (making the Work), then accepts
// "poison" and "later" for the same Work.
func stuckWork(t *testing.T, f conformance.RuntimeFixture, r *runtime.Router) {
	t.Helper()
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "stuck"}
	requireAccept(t, f, "first", &key)
	if err := r.Route(context.Background(), "first"); err != nil {
		t.Fatal(err)
	}
	requireAccept(t, f, "poison", &key)
	requireAccept(t, f, "later", &key)
}

func eventState(t *testing.T, f conformance.RuntimeFixture, id domain.ID) domain.AcceptedEvent {
	t.Helper()
	var a domain.AcceptedEvent
	routingRead(t, f, func(tx storage.Tx) error { var e error; a, e = tx.Event(id); return e })
	return a
}

func routeErr(t *testing.T, err error) *runtime.RouteError {
	t.Helper()
	var re *runtime.RouteError
	if !errors.As(err, &re) {
		t.Fatalf("want a route error, got %v", err)
	}
	return re
}

// TestRouteAlwaysFailingGivesUp: a route that always errs is retried after
// a backoff, holding the Work's later input, and after MaxRouteFailures
// the Event is routed as failed with the error in its decision; the later
// input then routes. The control: before the limit, the Event is still
// unrouted and the later input is still refused.
func TestRouteAlwaysFailingGivesUp(t *testing.T) {
	ctx := context.Background()
	f := routingFixture(t, "persistent", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	r := failureRouter(t, f, poisonHandler(func(context.Context) (extension.RouteDecision, error) {
		return extension.RouteDecision{}, errors.New("boom")
	}), time.Second, 3)
	stuckWork(t, f, r)

	if err := r.Route(ctx, "later"); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("later input overtook the pending one: %v", err)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		re := routeErr(t, r.Route(ctx, "poison"))
		if re.Code != runtime.RouteHandlerFailed || re.Attempts != attempt || re.DeadLettered != (attempt == 3) {
			t.Fatalf("attempt %d: %+v", attempt, re)
		}
		if attempt == 3 {
			break
		}
		// Control: short of the limit the Event holds the Work.
		if a := eventState(t, f, "poison"); a.Routed {
			t.Fatalf("attempt %d: routed before the limit: %+v", attempt, a)
		}
		if err := r.Route(ctx, "later"); !errors.Is(err, storage.ErrConflict) {
			t.Fatalf("attempt %d: later input routed while the failing one is pending: %v", attempt, err)
		}
		// Within the backoff it is not tried, and not counted, again.
		if re := routeErr(t, r.Route(ctx, "poison")); !re.Backoff || re.Attempts != attempt {
			t.Fatalf("attempt %d: retried inside its backoff: %+v", attempt, re)
		}
		f.Clock.Advance(time.Hour)
	}
	a := eventState(t, f, "poison")
	if !a.Routed || a.Disposition != runtime.DispositionFailed || a.RoutedWorkID != "work/stuck" {
		t.Fatalf("not routed as failed on its Work: %+v", a)
	}
	d, err := r.Decision(ctx, "poison")
	if err != nil || d.Policy != runtime.DispositionFailed || d.Reason != runtime.RouteHandlerFailed || d.Error != "boom" || d.Attempts != 3 || d.Route != "default" {
		t.Fatalf("decision: %+v %v", d, err)
	}
	if err := r.Route(ctx, "later"); err != nil {
		t.Fatalf("later input still held: %v", err)
	}
	if a := eventState(t, f, "later"); !a.Routed || a.RoutedWorkID != "work/stuck" {
		t.Fatalf("later input: %+v", a)
	}
}

// TestRouteMissingHandlerGivesUpAtOnce: a route whose handler is gone (its
// extension removed) can't be helped by retrying, so its Event is routed
// as failed on the first try.
func TestRouteMissingHandlerGivesUpAtOnce(t *testing.T) {
	ctx := context.Background()
	f := routingFixture(t, "persistent", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	stuckWork(t, f, failureRouter(t, f, routingHandlerFunc(routingDecision), time.Second, 3))
	gone, err := runtime.NewRouter(f.Store, f.Clock.Now, runtime.RouterOptions{Generation: "removed", Handlers: map[string]extension.RouteHandler{},
		Bindings: map[string]runtime.RouteBinding{"fixture": {Executor: routingFixtureExecutor{}}}})
	if err != nil {
		t.Fatal(err)
	}
	re := routeErr(t, gone.Route(ctx, "poison"))
	if re.Code != runtime.RouteHandlerMissing || !re.DeadLettered || re.Attempts != 1 {
		t.Fatalf("%+v", re)
	}
}

// TestRouteMatchThatNeverReturns: a handler that ignores its context and
// never returns is abandoned at the route deadline, counted as a failure,
// and given up on at the limit. The control: the handler really is still
// blocked when routing returns.
func TestRouteMatchThatNeverReturns(t *testing.T) {
	ctx := context.Background()
	f := routingFixture(t, "persistent", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	release, entered := make(chan struct{}), make(chan struct{}, 4)
	t.Cleanup(func() { close(release) })
	r := failureRouter(t, f, poisonHandler(func(context.Context) (extension.RouteDecision, error) {
		entered <- struct{}{}
		<-release
		return extension.RouteDecision{}, nil
	}), 20*time.Millisecond, 2)
	stuckWork(t, f, r)
	for attempt := 1; attempt <= 2; attempt++ {
		done := make(chan error, 1)
		go func() { done <- r.Route(ctx, "poison") }()
		var err error
		select {
		case err = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("routing is held by a handler that never returns")
		}
		select {
		case <-entered:
		default:
			t.Fatal("the handler was never called")
		}
		re := routeErr(t, err)
		if re.Code != runtime.RouteHandlerTimeout || !re.Retryable || re.DeadLettered != (attempt == 2) {
			t.Fatalf("attempt %d: %+v", attempt, re)
		}
		f.Clock.Advance(time.Hour)
	}
	if a := eventState(t, f, "poison"); a.Disposition != runtime.DispositionFailed {
		t.Fatalf("%+v", a)
	}
	if err := r.Route(ctx, "later"); err != nil {
		t.Fatal(err)
	}
}

// TestRouteHandlerPanicIsRecovered: a handler that panics doesn't take
// routing (and the daemon) down. The panic, with its stack, is the failed
// decision's error, and the Event is routed as failed at once, so a
// restart doesn't meet it again. The control: the handler does panic
// when called directly.
func TestRouteHandlerPanicIsRecovered(t *testing.T) {
	ctx := context.Background()
	f := routingFixture(t, "persistent", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	h := poisonHandler(func(context.Context) (extension.RouteDecision, error) {
		panic("route handler panic")
	})
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("control: the handler did not panic")
			}
		}()
		_, _ = h.Match(ctx, extension.RouteInput{Event: domain.AcceptedEvent{Event: domain.Event{ID: "poison-control"}}})
	}()
	r := failureRouter(t, f, h, time.Second, 5)
	stuckWork(t, f, r)
	re := routeErr(t, r.Route(ctx, "poison"))
	if re.Code != runtime.RouteHandlerPanic || !re.DeadLettered {
		t.Fatalf("%+v", re)
	}
	d, err := r.Decision(ctx, "poison")
	if err != nil || d.Policy != runtime.DispositionFailed || !strings.Contains(d.Error, "route handler panic") || !strings.Contains(d.Error, "goroutine") {
		t.Fatalf("decision lacks the panic and its stack: %+v %v", d, err)
	}
	if err := r.Route(ctx, "later"); err != nil {
		t.Fatal(err)
	}
}

// TestRouteFailureBatchedEarlierInput: when the failing Event is an earlier
// input a later Event's key brings in, giving up on it lets the later one
// route in the same call.
func TestRouteFailureBatchedEarlierInput(t *testing.T) {
	ctx := context.Background()
	f := routingFixture(t, "persistent", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "batched"}
	requireAccept(t, f, "poison-early", &key)
	requireAccept(t, f, "creator", &key)
	r := failureRouter(t, f, poisonHandler(func(context.Context) (extension.RouteDecision, error) {
		return extension.RouteDecision{}, extension.ErrInvalid
	}), time.Second, 5)
	// creator makes the Work; poison-early, already pending for its key,
	// is evaluated in creator's batch, fails as malformed and is given up
	// on, and creator then routes.
	if err := r.Route(ctx, "creator"); err != nil {
		t.Fatal(err)
	}
	if a := eventState(t, f, "poison-early"); a.Disposition != runtime.DispositionFailed {
		t.Fatalf("earlier input: %+v", a)
	}
	if a := eventState(t, f, "creator"); !a.Routed {
		t.Fatalf("creator: %+v", a)
	}
}

// TestManagementEventSkipAndReroute drives the operator's controls through
// the CLI and the management server: doctor's routing check warns about an
// Event left unrouted (and not before it is old, the control), skip routes
// it as skipped and clears the warning, a second skip is refused, and
// reroute accepts it again as a copy that routes like new input.
func TestManagementEventSkipAndReroute(t *testing.T) {
	h := newManagementHarness(t)
	ctx := context.Background()
	// An Event accepted but not routed, as one whose route keeps failing
	// is.
	key := domain.CorrelationKey{Source: "fixture", ExternalID: "request/9"}
	now := h.clock.Now()
	if err := h.store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		_, _, e := runtime.AcceptInTx(tx, "ops", domain.Event{ID: "stuck-1", Type: "fixture.approved", Source: "fixture/source", DeliveryID: "stuck-1", OccurredAt: now, ReceivedAt: now, CorrelationKey: &key})
		return e
	}); err != nil {
		t.Fatal(err)
	}
	var posted client.Event
	h.mustCLI(&posted, "events", "get", "stuck-1")
	if posted.Routed {
		t.Fatalf("control: the event is already routed: %+v", posted)
	}
	doctor := func() string {
		out, errOut, _ := h.cli("doctor")
		return out + errOut
	}
	if d := doctor(); strings.Contains(d, "unrouted_events") {
		t.Fatalf("control: a new event is reported as stuck:\n%s", d)
	}
	h.clock.Advance(11 * time.Minute)
	if d := doctor(); !strings.Contains(d, "unrouted_events") || !strings.Contains(d, posted.ID) {
		t.Fatalf("doctor misses the stuck event:\n%s", d)
	}

	var skipped client.ControlResult
	h.mustCLI(&skipped, "events", "skip", posted.ID, "--reason", "bad payload", "--key", "s1")
	if skipped.EventID == "" || skipped.RoutedEventID != posted.ID {
		t.Fatalf("skip: %+v", skipped)
	}
	var ev client.Event
	h.mustCLI(&ev, "events", "get", posted.ID)
	if !ev.Routed || ev.Disposition != runtime.DispositionSkipped {
		t.Fatalf("skipped event: %+v", ev)
	}
	var control client.Event
	h.mustCLI(&control, "events", "get", skipped.EventID)
	if control.Type != "core.manual.skip_event" || control.Disposition != "control" || !strings.Contains(string(control.Data.Data), posted.ID) {
		t.Fatalf("control event: %+v", control)
	}
	if _, errOut, code := h.cli("events", "skip", posted.ID, "--key", "s2"); code == 0 {
		t.Fatalf("a routed event was skipped again: %s", errOut)
	}
	if d := doctor(); strings.Contains(d, "unrouted_events") {
		t.Fatalf("doctor still warns after the skip:\n%s", d)
	}

	var rerouted client.ControlResult
	h.mustCLI(&rerouted, "events", "reroute", posted.ID, "--key", "r1")
	if rerouted.RoutedEventID == "" || rerouted.RoutedEventID == posted.ID {
		t.Fatalf("reroute made no copy: %+v", rerouted)
	}
	var again client.ControlResult
	h.mustCLI(&again, "events", "reroute", posted.ID, "--key", "r1")
	if again != rerouted {
		t.Fatalf("retried reroute differs: %+v %+v", again, rerouted)
	}
	// The same keys on another event are refused, not answered as done.
	if err := h.store.Transact(ctx, storage.Guard{Now: h.clock.Now()}, func(tx storage.Tx) error {
		other := domain.CorrelationKey{Source: "fixture", ExternalID: "request/10"}
		_, _, e := runtime.AcceptInTx(tx, "ops", domain.Event{ID: "stuck-2", Type: "fixture.approved", Source: "fixture/source", DeliveryID: "stuck-2", OccurredAt: now, ReceivedAt: now, CorrelationKey: &other})
		return e
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.operatorClient().SkipEvent(ctx, "stuck-2", "", "s1"); !isStatus(err, 409) {
		t.Fatalf("skip under a used key: %v", err)
	}
	if _, err := h.operatorClient().RerouteEvent(ctx, "stuck-2", "", "r1"); !isStatus(err, 409) {
		t.Fatalf("reroute under a used key: %v", err)
	}
	if err := h.router.Route(ctx, domain.ID(rerouted.RoutedEventID)); err != nil {
		t.Fatal(err)
	}
	var copied client.Event
	h.mustCLI(&copied, "events", "get", rerouted.RoutedEventID)
	if !copied.Routed || copied.Type != posted.Type || copied.CorrelationKey == nil || copied.CorrelationKey.ExternalID != "request/9" {
		t.Fatalf("copy: %+v", copied)
	}
	if _, _, code := h.cli("events", "reroute", rerouted.RoutedEventID, "--key", "r2"); code == 0 {
		t.Fatal("an event routed as usual was rerouted")
	}
}

// TestManagementEventWhoseNamesDisagree: POST /v1/events refuses an Event
// whose Work doesn't own its correlation key and says which two disagree, and
// one already in the store is settled as failed with the reason, in the Work's
// history and in events get (#1354).
func TestManagementEventWhoseNamesDisagree(t *testing.T) {
	h := newManagementHarness(t)
	ctx := context.Background()
	c := h.operatorClient()
	root, err := c.SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.requested", DeliveryID: "root", CorrelationKey: &client.Key{Source: "ops", ExternalID: "thread-1"}}, "root")
	if err != nil || root.RoutedWorkID == "" {
		t.Fatalf("root: %+v %v", root, err)
	}
	work := root.RoutedWorkID
	emit := []string{"events", "emit", "--scope-id", "ops", "--type", "operator.reply", "--delivery-id", "both", "--work-id", work, "--key-source", "ops", "--key-external-id", "unowned", "--key", "both"}
	_, errOut, code := h.cli(emit...)
	if code == 0 {
		t.Fatal("an event whose names disagree was accepted")
	}
	for _, want := range []string{"identity_conflict", "work_id and correlation_key disagree", work, "ops/unowned"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("the refusal doesn't say %q: %s", want, errOut)
		}
	}
	_, err = c.SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.reply", DeliveryID: "both", WorkID: work, CorrelationKey: &client.Key{Source: "ops", ExternalID: "unowned"}}, "both-again")
	if !isStatus(err, 409) {
		t.Fatalf("refused with %v, want 409", err)
	}
	// Dropping one of the two is all it takes: the refusal kept nothing.
	if e, err := c.SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.reply", DeliveryID: "both", WorkID: work}, "one"); err != nil || e.RoutedWorkID != work {
		t.Fatalf("with only the Work: %+v %v", e, err)
	}

	now := h.clock.Now()
	if err := h.store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		_, _, e := tx.AcceptEvent(domain.Event{ID: "stored", Type: "operator.reply", Source: "fixture/source", DeliveryID: "stored", OccurredAt: now, ReceivedAt: now, WorkID: domain.ID(work), CorrelationKey: &domain.CorrelationKey{Source: "ops", ExternalID: "unowned"}})
		return e
	}); err != nil {
		t.Fatal(err)
	}
	if e, err := c.SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.reply", DeliveryID: "later", WorkID: work}, "later"); err != nil || e.RoutedWorkID != work {
		t.Fatalf("held by the stored event: %+v %v", e, err)
	}
	stored, err := c.EventWithRoute(ctx, "stored")
	if err != nil || stored.Disposition != runtime.DispositionFailed || stored.Route == nil || stored.Route.Reason != runtime.RouteIdentityConflict || !strings.Contains(stored.Route.Error, "work_id and correlation_key disagree") {
		t.Fatalf("events get: %+v route %+v, %v", stored, stored.Route, err)
	}
	history, err := c.Events(ctx, url.Values{"work_id": {work}})
	if err != nil || !slices.ContainsFunc(history.Items, func(e client.Event) bool { return e.ID == "stored" }) {
		t.Fatalf("not in the Work's history: %+v %v", history.Items, err)
	}
	// Sending it again as it is meets the same door.
	if _, errOut, code := h.cli("events", "reroute", "stored", "--key", "again"); code == 0 || !strings.Contains(errOut, "identity_conflict") {
		t.Fatalf("rerouted: %d %s", code, errOut)
	}
}

// TestRouteFailureWindow: a route failing past MaxRouteFailures within the
// failure window (an extension restarting) is not given up on; once the
// window has passed since its first failure, the next failure gives up.
// The control: past the window the same failure routes the Event as failed.
func TestRouteFailureWindow(t *testing.T) {
	ctx := context.Background()
	f := routingFixture(t, "persistent", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	r := failureRouter(t, f, poisonHandler(func(context.Context) (extension.RouteDecision, error) {
		return extension.RouteDecision{}, errors.New("extension restarting")
	}), time.Second, 2)
	stuckWork(t, f, r)
	for attempt := 1; attempt <= 4; attempt++ {
		if re := routeErr(t, r.Route(ctx, "poison")); re.DeadLettered || re.Attempts != attempt {
			t.Fatalf("attempt %d inside the window: %+v", attempt, re)
		}
		f.Clock.Advance(3 * time.Minute)
	}
	if a := eventState(t, f, "poison"); a.Routed {
		t.Fatalf("given up on inside the window: %+v", a)
	}
	f.Clock.Advance(runtime.DefaultRouteFailureWindow)
	if re := routeErr(t, r.Route(ctx, "poison")); !re.DeadLettered {
		t.Fatalf("control: not given up on past the window: %+v", re)
	}
}

// TestRouteOfAPackageThatIsNotRunningIsKept: the host knowing that a route's
// package isn't running is no verdict on the Event, so it is kept past the
// limit and the window that give up on any other failure (the control, at the
// end). It is due at once when the host has started the package, and how long
// the package was gone doesn't count against its handler.
func TestRouteOfAPackageThatIsNotRunningIsKept(t *testing.T) {
	ctx := context.Background()
	f := routingFixture(t, "persistent", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	failure := runtime.ErrHandlerNotRunning
	r := failureRouter(t, f, poisonHandler(func(context.Context) (extension.RouteDecision, error) {
		return extension.RouteDecision{}, failure
	}), time.Second, 3)
	stuckWork(t, f, r)
	for attempt := 1; attempt <= 12; attempt++ {
		re := routeErr(t, r.Route(ctx, "poison"))
		if re.Code != runtime.RouteHandlerNotRunning || !re.Retryable || re.Attempts != attempt || re.DeadLettered {
			t.Fatalf("attempt %d: %+v", attempt, re)
		}
		f.Clock.Advance(time.Hour)
	}
	if a := eventState(t, f, "poison"); a.Routed {
		t.Fatalf("given up on: %+v", a)
	}

	// Tried once more, it waits out its backoff, until the host says the
	// package runs.
	if re := routeErr(t, r.Route(ctx, "poison")); re.Backoff {
		t.Fatalf("not tried: %+v", re)
	}
	if re := routeErr(t, r.Route(ctx, "poison")); !re.Backoff {
		t.Fatalf("tried inside its backoff: %+v", re)
	}
	failure = errors.New("boom")
	if err := r.RetryNotRunning(ctx); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		re := routeErr(t, r.Route(ctx, "poison"))
		if re.Code != runtime.RouteHandlerFailed || re.Backoff || re.Attempts != attempt || re.DeadLettered != (attempt == 3) {
			t.Fatalf("failure %d of a package that runs: %+v", attempt, re)
		}
		// Only what waited for a package is made due.
		if attempt == 1 {
			if err := r.RetryNotRunning(ctx); err != nil {
				t.Fatal(err)
			}
			if re := routeErr(t, r.Route(ctx, "poison")); !re.Backoff {
				t.Fatalf("another failure's backoff was dropped: %+v", re)
			}
		}
		f.Clock.Advance(time.Hour)
	}
}

// TestRouteOfAWaitsInputStillToBeAnswered: an operator who asks how an Event was
// routed is told that it is unanswered, for which Work, and why the route failed
// (#1393, #1686). It is in that Work's list of Events.
func TestRouteOfAWaitsInputStillToBeAnswered(t *testing.T) {
	h := newManagementHarness(t)
	ctx := context.Background()
	key := domain.CorrelationKey{Source: "fixture", ExternalID: "request/9"}
	accept := func(id domain.ID) {
		t.Helper()
		now := h.clock.Now()
		if err := h.store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
			_, _, e := runtime.AcceptInTx(tx, "ops", domain.Event{ID: id, Type: "fixture.approved", Source: "fixture/source", DeliveryID: string(id), OccurredAt: now, ReceivedAt: now, CorrelationKey: &key})
			return e
		}); err != nil {
			t.Fatal(err)
		}
	}
	accept("first")
	if err := h.router.Route(ctx, "first"); err != nil {
		t.Fatal(err)
	}
	first, err := h.operatorClient().EventRoute(ctx, "first")
	if err != nil || first.RoutedWorkID == "" || first.Error != "" {
		t.Fatalf("control: %+v %v", first, err)
	}
	a, err := h.scheduler.Start(ctx, domain.ID(first.RoutedWorkID))
	if err != nil {
		t.Fatal(err)
	}
	if err = h.scheduler.Wait(ctx, a.Lease, domain.Wait{ID: "wait", AfterSequence: 1, Match: domain.EventMatch{Keys: []domain.CorrelationKey{key}, Types: []string{"fixture.other"}}}, false); err != nil {
		t.Fatal(err)
	}
	accept("poison")
	failing, err := runtime.NewRouter(h.store, h.clock.Now, runtime.RouterOptions{Generation: "1", Handlers: map[string]extension.RouteHandler{"manual": poisonHandler(func(context.Context) (extension.RouteDecision, error) {
		return extension.RouteDecision{}, errors.New("extension restarting")
	})}, Bindings: map[string]runtime.RouteBinding{"fixture": {Executor: h.executor, Capabilities: h.executor.Capabilities()}}})
	if err != nil {
		t.Fatal(err)
	}
	if re := routeErr(t, failing.Route(ctx, "poison")); re.DeadLettered || re.WorkID != domain.ID(first.RoutedWorkID) {
		t.Fatalf("not to be asked again: %+v", re)
	}
	got, err := h.operatorClient().EventRoute(ctx, "poison")
	if err != nil || got.Routed || got.Disposition != storage.DispositionUnanswered || got.RoutedWorkID != first.RoutedWorkID || got.Route != "incoming" || got.Error != "extension restarting" || got.Attempts != 1 {
		t.Fatalf("the route explains nothing: %+v %v", got, err)
	}
	page, err := h.operatorClient().Events(ctx, url.Values{"work_id": {first.RoutedWorkID}})
	if err != nil || !slices.ContainsFunc(page.Items, func(e client.Event) bool {
		return e.ID == "poison" && !e.Routed && e.Disposition == storage.DispositionUnanswered
	}) {
		t.Fatalf("not in the Work's history: %+v %v", page.Items, err)
	}
}
