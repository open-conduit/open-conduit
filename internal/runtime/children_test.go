package runtime_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// childOptions routes a child's creation to its existing Work (as the
// bundled work route does) and leaves its end to the parent's Wait;
// everything else creates Work as usual.
func childOptions() conformance.RuntimeOptions { return childOptionsResuming(false) }

func childOptionsResuming(resume bool) conformance.RuntimeOptions {
	return waitOptionsWith(resume, routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		e := in.Event.Event
		if e.Type == "core.work.created" && in.Work != nil && in.Work.ParentID != "" {
			return extension.RouteDecision{Match: true, Reason: "child Work"}, nil
		}
		if e.Source == domain.LineageSource {
			return extension.Skip("a child's end"), nil
		}
		return routingDecision(in)
	}))
}

func waitOptionsWith(resume bool, h extension.RouteHandler) conformance.RuntimeOptions {
	o := waitOptions(resume)
	o.Routes[0].Handler = h
	return o
}

// askChild starts the parent's turn, asks for child Work in it and parks the
// parent on its children's ends. It returns the parent, the child and the
// child's creation Event.
func askChild(t *testing.T, f conformance.RuntimeFixture, name string) (domain.ID, domain.ID) {
	t.Helper()
	return askChildResuming(t, f, name, false)
}

func askChildResuming(t *testing.T, f conformance.RuntimeFixture, name string, resume bool) (domain.ID, domain.ID) {
	t.Helper()
	return askChildFor(t, f, name, resume, domain.TypeChildEnded)
}

// askChildFor is askChild with the parent's wait naming types.
func askChildFor(t *testing.T, f conformance.RuntimeFixture, name string, resume bool, types ...string) (domain.ID, domain.ID) {
	t.Helper()
	ctx := context.Background()
	parent, ref, _ := waitForWork(t, f, name, false)
	driver := f.Driver.(*waitDriver)
	child, err := driver.Router.CreateChild(ctx, ref, runtime.ChildRequest{ID: domain.ID("child/" + name), Kind: "fixture.child",
		Context: domain.Payload{Schema: "fixture.child.v1", Data: []byte(`{"task":"what is six times seven?"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	var created domain.AcceptedEvent
	var after uint64
	routingRead(t, f, func(tx storage.Tx) error {
		w, e := tx.Work(parent)
		if e != nil {
			return e
		}
		owns := false
		for _, k := range w.CorrelationKeys {
			owns = owns || k == domain.LineageKey(parent)
		}
		if !owns {
			t.Fatalf("the parent did not get its lineage key: %+v", w.CorrelationKeys)
		}
		if created, e = tx.EventByDelivery("core.work", "created/"+string(child.ID)); e != nil {
			return e
		}
		var data struct {
			Kind    string
			Context *domain.Payload
		}
		if e = json.Unmarshal(created.Event.Data.Data, &data); e != nil || data.Kind != "fixture.child" || data.Context == nil || string(data.Context.Data) != `{"task":"what is six times seven?"}` {
			t.Fatalf("the child's creation lost what it was asked: %s", created.Event.Data.Data)
		}
		after, e = tx.LatestSequence()
		return e
	})
	requireRoute(t, f.Driver, created.Event.ID)
	wait := domain.Wait{ID: domain.ID("wait/" + name), AfterSequence: after, Match: domain.EventMatch{Keys: []domain.CorrelationKey{domain.LineageKey(parent)}, Types: types}}
	if err = f.Driver.Wait(ref, wait, resume); err != nil {
		t.Fatal(err)
	}
	return parent, child.ID
}

// childEnded is the parent's TypeChildEnded Event for child, decoded.
func childEnded(t *testing.T, f conformance.RuntimeFixture, child domain.ID) (domain.AcceptedEvent, domain.ChildEnded) {
	t.Helper()
	var a domain.AcceptedEvent
	var c domain.ChildEnded
	routingRead(t, f, func(tx storage.Tx) error {
		var e error
		if a, e = tx.EventByDelivery(domain.LineageSource, "child-ended/"+string(child)); e != nil {
			return e
		}
		return json.Unmarshal(a.Event.Data.Data, &c)
	})
	return a, c
}

// A Work asks for child Work and parks on its end. The child runs, answers
// with a result, and the parent is woken by an Event carrying it, derived
// from the child's run so the chain stays one causal chain.
func TestChildResultWakesItsParent(t *testing.T) {
	f := waitFixture(t, "reopen", childOptions())
	ctx := context.Background()
	parent, child := askChild(t, f, "front")
	driver := f.Driver.(*waitDriver)
	cref, err := f.Driver.Start(child)
	if err != nil {
		t.Fatalf("the routed child did not start: %v", err)
	}
	turn := domain.Payload{Schema: domain.TurnSchema, Data: []byte(`{"status":"finished","result":"42"}`)}
	if err = driver.Scheduler.Complete(ctx, cref, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "answered", Data: turn}}); err != nil {
		t.Fatal(err)
	}
	ended, c := childEnded(t, f, child)
	if ended.Event.WorkID != parent || ended.Event.CorrelationKey == nil || *ended.Event.CorrelationKey != domain.LineageKey(parent) || ended.Event.CausationID == "" {
		t.Fatalf("the child's end is not addressed to its parent: %+v", ended.Event)
	}
	if c.Work != string(child) || c.Kind != "fixture.child" || c.State != domain.WorkCompleted || c.Outcome != domain.OutcomeCompleted || c.Summary != "answered" || string(c.Result) != `"42"` {
		t.Fatalf("the child's end = %+v", c)
	}
	requireRoute(t, f.Driver, ended.Event.ID)
	routingRead(t, f, func(tx storage.Tx) error {
		w, e := tx.Work(parent)
		if e != nil {
			return e
		}
		wait, e := tx.Wait("wait/front")
		if e != nil {
			return e
		}
		if w.State != domain.WorkReady || wait.State != domain.WaitWoken || wait.WakeEventID != ended.Event.ID {
			t.Fatalf("the parent was not woken by its child's end: work %s, wait %+v", w.State, wait)
		}
		return nil
	})
}

// Child Work that hands back with a result and stays open (a pull request
// it still answers for) reports it: the parent, waiting on its child's
// news, is woken with the result while the child stays open; the child's
// later end is told as before. A hand-back without a result reports
// nothing (negative control).
func TestChildReportWakesItsParentAndLeavesTheChildOpen(t *testing.T) {
	f := waitFixture(t, "reopen", childOptions())
	ctx := context.Background()
	parent, child := askChildFor(t, f, "reporter", false, domain.TypeChildEnded, domain.TypeChildReported)
	driver := f.Driver.(*waitDriver)
	cref, err := f.Driver.Start(child)
	if err != nil {
		t.Fatal(err)
	}
	silent := domain.Payload{Schema: domain.TurnSchema, Data: []byte(`{"status":"building"}`)}
	if err = driver.Scheduler.Complete(ctx, cref, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "pushed", Data: silent}}); err != nil {
		t.Fatal(err)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		if _, e := tx.EventByDelivery(domain.LineageSource, "child-reported/"+string(cref.ExecutionID)+"/1"); e == nil {
			t.Fatal("a hand-back without a result reported to the parent")
		}
		wait, e := tx.Wait("wait/reporter")
		if e == nil && wait.State == domain.WaitWoken {
			t.Fatal("a hand-back without a result woke the parent")
		}
		return e
	})
	control, err := runtime.NewControl(f.Store, f.Clock.Now, driver.Router, driver.Scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	nudge := func(id string) {
		t.Helper()
		e, _, er := control.SubmitEvent(ctx, runtime.ManualEvent{ScopeID: "routing-scope", WorkID: child, Type: "operator.reply", DeliveryID: id})
		if er != nil {
			t.Fatal(er)
		}
		requireRoute(t, f.Driver, e.Event.ID)
		if cref, er = f.Driver.Start(child); er != nil {
			t.Fatalf("the handed-back child did not start again: %v", er)
		}
	}
	nudge("checks-passed")
	turn := domain.Payload{Schema: domain.TurnSchema, Data: []byte(`{"status":"review","result":"PR opened"}`)}
	if err = driver.Scheduler.Complete(ctx, cref, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "awaiting review", Data: turn}}); err != nil {
		t.Fatal(err)
	}
	var reported domain.AcceptedEvent
	routingRead(t, f, func(tx storage.Tx) error {
		var e error
		if reported, e = tx.EventByDelivery(domain.LineageSource, fmt.Sprintf("child-reported/%s/%d", cref.ExecutionID, cref.Epoch)); e != nil {
			return e
		}
		var c domain.ChildReported
		if e = json.Unmarshal(reported.Event.Data.Data, &c); e != nil {
			return e
		}
		if reported.Event.Type != domain.TypeChildReported || reported.Event.WorkID != parent || reported.Event.CorrelationKey == nil || *reported.Event.CorrelationKey != domain.LineageKey(parent) || reported.Event.CausationID == "" {
			t.Fatalf("the child's report is not addressed to its parent: %+v", reported.Event)
		}
		if c.Work != string(child) || c.Kind != "fixture.child" || c.State.Terminal() || c.Status != "review" || c.Summary != "awaiting review" || string(c.Result) != `"PR opened"` {
			t.Fatalf("the child's report = %+v", c)
		}
		w, e := tx.Work(child)
		if e != nil {
			return e
		}
		if w.State.Terminal() {
			t.Fatalf("the reporting child ended: %s", w.State)
		}
		if _, e = tx.EventByDelivery(domain.LineageSource, "child-ended/"+string(child)); e == nil {
			t.Fatal("the parent heard an open child end")
		}
		return nil
	})
	requireRoute(t, f.Driver, reported.Event.ID)
	routingRead(t, f, func(tx storage.Tx) error {
		wait, e := tx.Wait("wait/reporter")
		if e != nil {
			return e
		}
		if wait.State != domain.WaitWoken || wait.WakeEventID != reported.Event.ID {
			t.Fatalf("the parent was not woken by its child's report: %+v", wait)
		}
		return nil
	})
	nudge("merged")
	done := domain.Payload{Schema: domain.TurnSchema, Data: []byte(`{"status":"finished","result":"merged"}`)}
	if err = driver.Scheduler.Complete(ctx, cref, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "merged", Data: done}}); err != nil {
		t.Fatal(err)
	}
	_, c := childEnded(t, f, child)
	if c.State != domain.WorkCompleted || string(c.Result) != `"merged"` {
		t.Fatalf("the child's end = %+v", c)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		if _, e := tx.EventByDelivery(domain.LineageSource, fmt.Sprintf("child-reported/%s/%d", cref.ExecutionID, cref.Epoch)); e == nil {
			t.Fatal("the turn that ended the child reported as well as ending")
		}
		return nil
	})
}

// Child Work that completes without a result fails its attempt instead, so
// the parent never hears an empty success; when it fails for good, the
// parent hears that, with no result.
func TestChildWithoutResultFails(t *testing.T) {
	f := waitFixture(t, "reopen", childOptions())
	ctx := context.Background()
	_, child := askChild(t, f, "silent")
	driver := f.Driver.(*waitDriver)
	cref, err := f.Driver.Start(child)
	if err != nil {
		t.Fatal(err)
	}
	turn := domain.Payload{Schema: domain.TurnSchema, Data: []byte(`{"status":"finished"}`)}
	if err = driver.Scheduler.Complete(ctx, cref, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "answered as text", Data: turn}, Permanent: false}); err != nil {
		t.Fatal(err)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		x, e := tx.Execution(cref.ExecutionID)
		if e != nil {
			return e
		}
		w, e := tx.Work(child)
		if e != nil {
			return e
		}
		if x.Outcome == nil || x.Outcome.Kind != domain.OutcomeFailed || x.Outcome.Summary != runtime.MissingResultSummary || w.State == domain.WorkCompleted {
			t.Fatalf("a child without a result completed: execution %+v, work %s", x.Outcome, w.State)
		}
		requireOrigin(t, tx, x.ID, runtime.OutcomeOrigin{HostSaid: true})
		if w.State == domain.WorkFailed {
			return nil
		}
		if _, e = tx.EventByDelivery(domain.LineageSource, "child-ended/"+string(child)); e == nil {
			t.Fatal("the parent heard from a child that has not ended")
		}
		return nil
	})
	if err = driver.Cancel(child); err != nil {
		t.Fatal(err)
	}
	_, c := childEnded(t, f, child)
	if c.State != domain.WorkCancelled || len(c.Result) != 0 {
		t.Fatalf("the cancelled child's end = %+v", c)
	}
}

// Negative control: Work an operator made a child of another, without the
// parent asking for it, neither tells the parent nor needs a result.
func TestUnaskedChildNeedsNoResult(t *testing.T) {
	f := waitFixture(t, "reopen", childOptions())
	ctx := context.Background()
	driver := f.Driver.(*waitDriver)
	parent := seedSchedulerWork(t, f, "operator-parent")
	control, err := runtime.NewControl(f.Store, f.Clock.Now, driver.Router, driver.Scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	child, _, err := control.CreateWork(ctx, runtime.ManualWork{ScopeID: "routing-scope", ParentID: parent, Kind: "fixture.manual", Binding: "fixture", DeliveryID: "unasked"})
	if err != nil {
		t.Fatal(err)
	}
	cref, err := f.Driver.Start(child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = driver.Scheduler.Complete(ctx, cref, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}); err != nil {
		t.Fatal(err)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		w, e := tx.Work(child.ID)
		if e == nil && w.State != domain.WorkCompleted {
			t.Fatalf("an unasked child was refused: %s", w.State)
		}
		if _, er := tx.EventByDelivery(domain.LineageSource, "child-ended/"+string(child.ID)); er == nil {
			t.Fatal("a parent that never asked heard its child end")
		}
		return e
	})
}

// A child's end is recorded whatever the causal limits say, with its
// causation, so the parent's answer is never lost. When the end is too deep
// for the parked parent's wake, the parent is held with core.wait.blocked,
// visibly and releasably, rather than left waiting.
func TestChildEndBeyondTheDepthLimitHoldsItsParent(t *testing.T) {
	o := childOptionsResuming(true)
	// The trigger is depth 0 and the child's creation 1, within the limit;
	// the child's end, 2, and the parked parent's wake bridge, 3, are over
	// it.
	o.MaxDepth = 1
	f := waitFixture(t, "reopen", o)
	ctx := context.Background()
	parent, child := askChildResuming(t, f, "deep", true)
	driver := f.Driver.(*waitDriver)
	cref, err := f.Driver.Start(child)
	if err != nil {
		t.Fatal(err)
	}
	turn := domain.Payload{Schema: domain.TurnSchema, Data: []byte(`{"status":"finished","result":"42"}`)}
	if err = driver.Scheduler.Complete(ctx, cref, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Data: turn}}); err != nil {
		t.Fatal(err)
	}
	ended, c := childEnded(t, f, child)
	if string(c.Result) != `"42"` || ended.Event.CausationID == "" {
		t.Fatalf("the child's end was not recorded with its result and causation: %+v %+v", ended.Event, c)
	}
	requireRoute(t, f.Driver, ended.Event.ID)
	routingRead(t, f, func(tx storage.Tx) error {
		h, held, e := runtime.HoldInTx(tx, parent)
		if e != nil {
			return e
		}
		if !held || h.EventID == "" {
			t.Fatalf("a parent whose wake the limits refused is not held: %v %+v", held, h)
		}
		a, e := tx.Event(h.EventID)
		if e != nil || a.Event.Type != "core.wait.blocked" {
			t.Fatalf("the hold is not in history: %+v %v", a, e)
		}
		return nil
	})
}
