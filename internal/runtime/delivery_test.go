package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// A route that delivers to the Work's current binding (DeliverCurrent)
// queues its input on the binding the Work last ran on, not its own; the
// same route without it queues on its own binding (the negative control).
func TestRouteDeliversOnTheWorksCurrentBinding(t *testing.T) {
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "report"}
	start := routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if in.Work != nil {
			return extension.Skip("owned"), nil
		}
		return routingDecision(in)
	})
	reply := routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		d := extension.RouteDecision{Match: true, Kind: "fixture.work"}
		if in.Event.Event.Type == "fixture.reply" {
			d.Deliver = extension.DeliverCurrent
		}
		return d, nil
	})
	o := conformance.RuntimeOptions{Routes: []conformance.RuntimeRoute{
		{Route: domain.Route{Name: "start", Binding: "job"}, Handler: start},
		{Route: domain.Route{Name: "reply"}, Handler: reply},
	}}
	f, executor := schedulerFixture(t, "reopen", o)
	executor.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "turn ended"}}}, nil
	}
	routingRead(t, f, func(tx storage.Tx) error {
		scope, e := tx.Scope("routing-scope")
		if e != nil {
			return e
		}
		scope.Bindings = append(scope.Bindings, domain.Binding{Name: "job", Executor: "fixture"})
		return tx.PutScope(scope, scope.Revision)
	})
	driver := f.Driver.(*schedulerDriver)
	ctx := context.Background()
	requireAccept(t, f, "started", &key)
	requireRoute(t, f.Driver, "started")
	a, err := driver.Scheduler.Start(ctx, "work/report")
	if err != nil {
		t.Fatal(err)
	}
	if err = driver.Scheduler.Observe(ctx, a); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		id, typ, binding string
	}{{"answer", "fixture.reply", "job"}, {"plain", "fixture.changed", "fixture"}} {
		e := routingEvent(f, c.id, &key)
		e.Type = c.typ
		if err := f.Driver.Accept(e); err != nil {
			t.Fatal(err)
		}
		requireRoute(t, f.Driver, e.ID)
		rec, err := driver.Router.Decision(ctx, e.ID)
		if err != nil || rec.Route != "reply" || rec.Policy != "queue" || rec.Binding != c.binding {
			t.Fatalf("%s: want queued on %s, got %+v %v", c.id, c.binding, rec, err)
		}
	}
	pending, err := driver.Router.PendingInputs(ctx, "work/report")
	if err != nil || len(pending) != 2 || pending[0].Binding != "job" || pending[1].Binding != "fixture" {
		t.Fatalf("pending input %+v %v", pending, err)
	}
	trace, err := driver.Router.Trace(ctx, "routing-scope", domain.Event{Type: "fixture.reply", Source: "fixture/account", CorrelationKey: &key}, nil)
	if err != nil || trace.Effect.Binding != "job" {
		t.Fatalf("trace does not show the Work's binding: %+v %v", trace.Effect, err)
	}
}

// A match that only attaches keys (DeliverNone) to waiting Work leaves it
// waiting: it isn't input, so its Wait has nothing to decide.
func TestAttachOnlyLeavesWaitingWorkWaiting(t *testing.T) {
	opened := domain.CorrelationKey{Source: "fixture/account", ExternalID: "opened"}
	o := waitOptions(false)
	base := o.Routes[0].Handler
	o.Routes[0].Handler = routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		d, err := base.Match(context.Background(), in)
		if in.Event.Event.Type == "fixture.opened" {
			d.AttachKeys, d.Deliver = []domain.CorrelationKey{opened}, extension.DeliverNone
		}
		return d, err
	})
	f := waitFixture(t, "reopen", o)
	id, ref, key := waitForWork(t, f, "job", false)
	registerWait(t, f, ref, id, key, false, 1)
	e := routingEvent(f, "opened", nil)
	e.Type, e.WorkID = "fixture.opened", id
	if err := f.Driver.Accept(e); err != nil {
		t.Fatal(err)
	}
	requireRoute(t, f.Driver, e.ID)
	routingRead(t, f, func(tx storage.Tx) error {
		a, err := tx.Event(e.ID)
		if err != nil {
			return err
		}
		if !a.Routed || a.Disposition != extension.DispositionAttach || a.RoutedWorkID != "work/job" {
			t.Fatalf("attach not recorded: %+v", a)
		}
		w, err := tx.WorkByCorrelation(opened)
		if err != nil || w.ID != "work/job" || w.State != domain.WorkWaiting {
			t.Fatalf("waiting Work did not get the key and stay waiting: %+v %v", w, err)
		}
		inputs, err := runtime.PendingInputsInTx(tx, w.ID)
		if err != nil || len(inputs) != 0 {
			t.Fatalf("attach-only event became input: %+v %v", inputs, err)
		}
		return nil
	})
}

// A decision with a delivery the runtime does not know fails the route as
// invalid input, never guessing.
func TestUnknownDeliveryFailsTheRoute(t *testing.T) {
	bogus := routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		d, err := routingDecision(in)
		d.Deliver = "sideways"
		return d, err
	})
	f := routingFixture(t, "persistent", routingOptions(bogus, "queue"))
	requireAccept(t, f, "e", &domain.CorrelationKey{Source: "fixture/account", ExternalID: "x"})
	var re *runtime.RouteError
	if err := f.Driver.Route("e"); !errors.As(err, &re) || re.Code != runtime.RouteHandlerInvalid {
		t.Fatalf("unknown delivery was not refused: %v", err)
	}
}

// A decision whose Work can't be stored (storage.CheckNewWork) fails the
// route at once: it would be refused again however often it was tried.
func TestUnstorableDecisionFailsTheRoute(t *testing.T) {
	deep := domain.Payload{Schema: "fixture.deep.v1", Data: []byte(strings.Repeat("[", storage.MaxPayloadDepth+1) + strings.Repeat("]", storage.MaxPayloadDepth+1))}
	for name, change := range map[string]func(*extension.RouteDecision){
		"work ID": func(d *extension.RouteDecision) {
			d.CreateID = domain.ID(strings.Repeat("w", storage.MaxWorkIDBytes+1))
		},
		"key": func(d *extension.RouteDecision) {
			d.AttachKeys = append(d.AttachKeys, domain.CorrelationKey{Source: "fixture/account", ExternalID: strings.Repeat("k", storage.MaxTextBytes+1)})
		},
		"context": func(d *extension.RouteDecision) { d.Context = deep },
	} {
		t.Run(name, func(t *testing.T) {
			handler := routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
				d, err := routingDecision(in)
				change(&d)
				return d, err
			})
			f := routingFixture(t, "persistent", routingOptions(handler, "queue"))
			requireAccept(t, f, "e", &domain.CorrelationKey{Source: "fixture/account", ExternalID: "x"})
			var re *runtime.RouteError
			if err := f.Driver.Route("e"); !errors.As(err, &re) || re.Code != runtime.RouteHandlerInvalid || re.Retryable {
				t.Fatalf("a decision that can't be stored was not refused: %v", err)
			}
		})
	}
}

// A successor a route opens with DeliverCurrent has not run, so it takes
// its first input on the binding its predecessor ran on; a successor
// delivered on the route's binding (DeliverRoute, the negative control)
// takes it there. The trace shows the same.
func TestSuccessorDeliversOnItsPredecessorsBinding(t *testing.T) {
	keys := map[string]domain.CorrelationKey{
		"report": {Source: "fixture/account", ExternalID: "report"},
		"plain":  {Source: "fixture/account", ExternalID: "plain"},
	}
	start := routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if in.Work != nil {
			return extension.Skip("owned"), nil
		}
		return routingDecision(in)
	})
	reply := routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if in.Work == nil || !in.Work.State.Terminal() {
			return extension.Skip("not finished Work"), nil
		}
		next := in.Work.ID + "/g2"
		d := extension.RouteDecision{Match: true, Successor: true, CreateID: next, Kind: in.Work.Kind,
			AttachKeys: []domain.CorrelationKey{{Source: "fixture/account", ExternalID: string(next)}}}
		if in.Work.ID == "work/report" {
			d.Deliver = extension.DeliverCurrent
		}
		return d, nil
	})
	o := conformance.RuntimeOptions{Routes: []conformance.RuntimeRoute{
		{Route: domain.Route{Name: "start", Binding: "job"}, Handler: start},
		{Route: domain.Route{Name: "reply"}, Handler: reply},
	}}
	f, executor := schedulerFixture(t, "reopen", o)
	executor.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "reported"}}}, nil
	}
	routingRead(t, f, func(tx storage.Tx) error {
		scope, e := tx.Scope("routing-scope")
		if e != nil {
			return e
		}
		scope.Bindings = append(scope.Bindings, domain.Binding{Name: "job", Executor: "fixture"})
		return tx.PutScope(scope, scope.Revision)
	})
	driver := f.Driver.(*schedulerDriver)
	ctx := context.Background()
	for _, c := range []struct{ name, binding string }{{"report", "job"}, {"plain", "fixture"}} {
		key := keys[c.name]
		requireAccept(t, f, "started-"+c.name, &key)
		requireRoute(t, f.Driver, domain.ID("started-"+c.name))
		work := domain.ID("work/" + c.name)
		a, err := driver.Scheduler.Start(ctx, work)
		if err != nil {
			t.Fatal(err)
		}
		if err = driver.Scheduler.Observe(ctx, a); err != nil {
			t.Fatal(err)
		}
		trace, err := driver.Router.Trace(ctx, "routing-scope", domain.Event{Type: "fixture.reply", Source: "fixture/account", CorrelationKey: &key}, nil)
		if err != nil || trace.Effect.Kind != runtime.EffectStart || trace.Effect.Binding != c.binding {
			t.Fatalf("%s: trace does not start the successor on %s: %+v %v", c.name, c.binding, trace.Effect, err)
		}
		e := routingEvent(f, "reply-"+c.name, &key)
		e.Type = "fixture.reply"
		if err := f.Driver.Accept(e); err != nil {
			t.Fatal(err)
		}
		requireRoute(t, f.Driver, e.ID)
		pending, err := driver.Router.PendingInputs(ctx, work+"/g2")
		if err != nil || len(pending) != 1 || pending[0].Binding != c.binding {
			t.Fatalf("%s: the successor's input is not on %s: %+v %v", c.name, c.binding, pending, err)
		}
	}
}

// TestTerminalInputRecordsWhyNoSuccessor: input for finished Work that
// opens no successor is terminal, and its route record says why: each
// route's reason for declining it, the route that matched without asking
// for one, or the failure that asking again can't mend (issue #639).
func TestTerminalInputRecordsWhyNoSuccessor(t *testing.T) {
	start := routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if in.Work != nil {
			return extension.Skip("owned"), nil
		}
		return routingDecision(in)
	})
	reply := routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		switch in.Work.ID {
		case "work/declined":
			return extension.Skip("binding job's post config does not let a reply follow up"), nil
		case "work/matched":
			return extension.RouteDecision{Match: true, Reason: "a later message"}, nil
		}
		return extension.RouteDecision{}, fmt.Errorf("%w: work kind not declared", extension.ErrInvalid)
	})
	o := conformance.RuntimeOptions{Routes: []conformance.RuntimeRoute{
		{Route: domain.Route{Name: "start"}, Handler: start},
		{Route: domain.Route{Name: "reply"}, Handler: reply},
	}}
	f, executor := schedulerFixture(t, "reopen", o)
	executor.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "done"}}}, nil
	}
	driver := f.Driver.(*schedulerDriver)
	ctx := context.Background()
	want := map[string]runtime.RouteRecord{
		"declined": {Refusals: []runtime.RouteRefusal{{Route: "start", Reason: "owned"}, {Route: "reply", Reason: "binding job's post config does not let a reply follow up"}}},
		"matched":  {Refusals: []runtime.RouteRefusal{{Route: "start", Reason: "owned"}, {Route: "reply", Reason: "matched without opening a successor (a later message)"}}},
		"failed":   {Refusals: []runtime.RouteRefusal{{Route: "start", Reason: "owned"}}},
	}
	for name := range want {
		key := domain.CorrelationKey{Source: "fixture/account", ExternalID: name}
		requireAccept(t, f, "started-"+name, &key)
		requireRoute(t, f.Driver, domain.ID("started-"+name))
		a, err := driver.Scheduler.Start(ctx, domain.ID("work/"+name))
		if err != nil {
			t.Fatal(err)
		}
		if err = driver.Scheduler.Observe(ctx, a); err != nil {
			t.Fatal(err)
		}
		requireAccept(t, f, "late-"+name, &key)
		requireRoute(t, f.Driver, domain.ID("late-"+name))
	}
	routingRead(t, f, func(tx storage.Tx) error {
		for name, w := range want {
			rec, ok, err := runtime.RouteDecisionInTx(tx, domain.ID("late-"+name))
			if err != nil || !ok {
				return fmt.Errorf("%s: no decision: %v", name, err)
			}
			if rec.Policy != "terminal" || rec.Reason != "terminal_work" || rec.WorkID != domain.ID("work/"+name) || !reflect.DeepEqual(rec.Refusals, w.Refusals) {
				return fmt.Errorf("%s: %+v", name, rec)
			}
			if failed := name == "failed"; failed != strings.Contains(rec.Error, "work kind not declared") {
				return fmt.Errorf("%s: error %q", name, rec.Error)
			}
		}
		return nil
	})
}

// TestAPassingFailureOnFinishedWorkIsAskedAgain: a route that fails for a
// reason that may pass, such as an extension at its request limit, is asked
// again about finished Work's input, which may open a successor. It was
// recorded as terminal at once, so the successor never opened (#1361). One
// that keeps failing is given up on, as for any other Work.
func TestAPassingFailureOnFinishedWorkIsAskedAgain(t *testing.T) {
	refused := errors.New("too many requests in flight")
	failures := map[domain.ID]int{"passing": 1, "lasting": 1 << 30}
	f, _ := schedulerFixture(t, "persistent", routingOptions(routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if in.Work == nil || !in.Work.State.Terminal() {
			return routingDecision(in)
		}
		if id := in.Event.Event.ID; failures[id] > 0 {
			failures[id]--
			return extension.RouteDecision{}, refused
		}
		next := in.Work.ID + "/g2"
		return extension.RouteDecision{Match: true, Successor: true, CreateID: next, Kind: in.Work.Kind,
			AttachKeys: []domain.CorrelationKey{{Source: "fixture/account", ExternalID: string(next)}}}, nil
	}), "queue"))
	driver := f.Driver.(*schedulerDriver)
	event := func(id domain.ID) (a domain.AcceptedEvent) {
		routingRead(t, f, func(tx storage.Tx) (err error) { a, err = tx.Event(id); return err })
		return a
	}
	for _, name := range []string{"passing", "lasting"} {
		key := domain.CorrelationKey{Source: "fixture/account", ExternalID: name}
		id, work := domain.ID(name), domain.ID("work/"+name)
		requireAccept(t, f, "started-"+name, &key)
		requireRoute(t, driver, domain.ID("started-"+name))
		ref, err := driver.Start(work)
		if err == nil {
			err = driver.Complete(ref)
		}
		if err != nil {
			t.Fatal(err)
		}
		requireAccept(t, f, name, &key)
		var re *runtime.RouteError
		if err := driver.Route(id); !errors.As(err, &re) || !errors.Is(err, refused) || re.WorkID != work || re.Attempts != 1 || re.DeadLettered {
			t.Fatalf("%s: a failure that may pass was not left to be asked again: %+v", name, err)
		}
		if a := event(id); a.Routed {
			t.Fatalf("%s: settled as %s while its route may yet answer", name, a.Disposition)
		}
	}
	f.Clock.Advance(time.Minute)
	requireRoute(t, driver, "passing")
	if a := event("passing"); a.RoutedWorkID != "work/passing/g2" {
		t.Fatalf("no successor was opened: %+v", a)
	}
	for !event("lasting").Routed {
		f.Clock.Advance(runtime.DefaultRouteFailureWindow)
		var re *runtime.RouteError
		if err := driver.Route("lasting"); !errors.As(err, &re) || re.Attempts > runtime.DefaultMaxRouteFailures {
			t.Fatalf("never given up on: %v", err)
		}
	}
	if a := event("lasting"); a.Disposition != runtime.DispositionFailed || a.RoutedWorkID != "work/lasting" {
		t.Fatalf("given up on as %+v", a)
	}
}
