package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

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

// failureNews is what parent has been told of its children failing for good,
// oldest first.
func failureNews(t *testing.T, f conformance.RuntimeFixture, parent domain.ID) (news []domain.AcceptedEvent) {
	t.Helper()
	routingRead(t, f, func(tx storage.Tx) error {
		all, err := tx.WorkEvents(parent, 0, 0)
		news = slices.DeleteFunc(all, func(a domain.AcceptedEvent) bool { return a.Event.Type != domain.TypeChildFailed })
		return err
	})
	return news
}

// failChild starts child's next attempt and ends it with result, which failed.
func failChild(t *testing.T, f conformance.RuntimeFixture, child domain.ID, result extension.Result) domain.LeaseRef {
	t.Helper()
	ref, err := f.Driver.Start(child)
	if err != nil {
		t.Fatal(err)
	}
	result.Outcome.Kind = domain.OutcomeFailed
	if err = f.Driver.(*waitDriver).Scheduler.Complete(context.Background(), ref, result); err != nil {
		t.Fatal(err)
	}
	return ref
}

// retryDue moves the clock to child's armed retry and applies it.
func retryDue(t *testing.T, f conformance.RuntimeFixture, child domain.ID) {
	t.Helper()
	state, err := f.Driver.(*waitDriver).Scheduler.RetryStatus(context.Background(), child)
	if err != nil || state.EligibleAt.IsZero() {
		t.Fatalf("no retry is due: %+v %v", state, err)
	}
	f.Clock.Advance(state.EligibleAt.Sub(f.Clock.Now()))
	pollOnce(t, f)
}

func retryByOperator(t *testing.T, f conformance.RuntimeFixture, work domain.ID, key string) {
	t.Helper()
	driver := f.Driver.(*waitDriver)
	control, err := runtime.NewControl(f.Store, f.Clock.Now, driver.Router, driver.Scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	var revision domain.Revision
	routingRead(t, f, func(tx storage.Tx) error {
		w, err := tx.Work(work)
		revision = w.Revision
		return err
	})
	if _, err = control.RetryWork(context.Background(), work, revision, "", key); err != nil {
		t.Fatal(err)
	}
}

// Child Work whose run failed with its retries spent stays open, so the parent
// is told that it failed, once, and not while a retry is due. That ends any Wait
// for news of a child, whether or not it names the failure. The child can still
// be retried: its answer is then told as any other, and so is failing for good
// again.
func TestChildFailureWakesItsParentAndLeavesTheChildOpen(t *testing.T) {
	for name, types := range map[string][]string{
		"waiting for its end":           {domain.TypeChildEnded},
		"waiting for a report":          {domain.TypeChildReported},
		"waiting for either":            {domain.TypeChildEnded, domain.TypeChildReported},
		"waiting for the failure":       {domain.TypeChildFailed},
		"waiting for its end or others": {"fixture.changed", domain.TypeChildEnded},
		"waiting for anything":          nil,
	} {
		t.Run(name, func(t *testing.T) {
			o := childOptions()
			o.MaxAttempts = 2
			f := waitFixture(t, "reopen", o)
			parent, child := askChildFor(t, f, "stuck", false, types...)
			wait := func() (w domain.Wait) {
				routingRead(t, f, func(tx storage.Tx) (e error) { w, e = tx.Wait("wait/stuck"); return e })
				return w
			}
			failChild(t, f, child, extension.Result{Outcome: domain.Outcome{Summary: "no disk"}})
			if news := failureNews(t, f, parent); len(news) != 0 || wait().State != domain.WaitActive {
				t.Fatalf("the parent heard of a failure that is tried again: %+v", news)
			}
			retryDue(t, f, child)
			failChild(t, f, child, extension.Result{Outcome: domain.Outcome{Summary: "still no disk"}})
			news := failureNews(t, f, parent)
			if len(news) != 1 {
				t.Fatalf("the parent was told %d times that its child failed for good, want once", len(news))
			}
			e := news[0].Event
			var c domain.ChildFailed
			if err := json.Unmarshal(e.Data.Data, &c); err != nil {
				t.Fatal(err)
			}
			if e.Source != domain.LineageSource || e.CorrelationKey == nil || *e.CorrelationKey != domain.LineageKey(parent) || e.CausationID == "" {
				t.Fatalf("the failure is not addressed to the parent: %+v", e)
			}
			if c.Work != string(child) || c.Kind != "fixture.child" || c.State != domain.WorkReady || c.Summary != "still no disk" {
				t.Fatalf("the failure = %+v", c)
			}
			requireRoute(t, f.Driver, e.ID)
			if w := wait(); w.State != domain.WaitWoken || w.WakeEventID != e.ID {
				t.Fatalf("the parent was not woken by its child's failure: %+v", w)
			}
			f.Driver = f.Restart()
			pollOnce(t, f)
			if news = failureNews(t, f, parent); len(news) != 1 {
				t.Fatalf("told %d times after a restart, want once", len(news))
			}

			retryByOperator(t, f, child, "again")
			failChild(t, f, child, extension.Result{Outcome: domain.Outcome{Summary: "a new disk, broken"}, Permanent: true})
			if news = failureNews(t, f, parent); len(news) != 2 {
				t.Fatalf("a retry that failed for good was told %d times in all, want 2", len(news))
			}
			retryByOperator(t, f, child, "once more")
			ref, err := f.Driver.Start(child)
			if err != nil {
				t.Fatal(err)
			}
			turn := domain.Payload{Schema: domain.TurnSchema, Data: []byte(`{"status":"finished","result":"42"}`)}
			if err = f.Driver.(*waitDriver).Scheduler.Complete(context.Background(), ref, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Data: turn}}); err != nil {
				t.Fatal(err)
			}
			if _, c := childEnded(t, f, child); c.State != domain.WorkCompleted || string(c.Result) != `"42"` {
				t.Fatalf("the retried child's end = %+v", c)
			}
		})
	}
}

// schedulerWith is another scheduler of the fixture's, with options.
func schedulerWith(t *testing.T, f conformance.RuntimeFixture, options runtime.SchedulerOptions) *runtime.Scheduler {
	t.Helper()
	s, err := runtime.NewScheduler(f.Store, f.Clock.Now, f.Driver.(*waitDriver).Router, options)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A child held for something the runtime carries on from by itself hasn't
// failed, though the attempt that met it is over, so the parent hears nothing.
func TestAHeldChildTellsItsParentNothing(t *testing.T) {
	failed := domain.Outcome{Kind: domain.OutcomeFailed, Summary: "stopped"}
	for kind, hold := range map[string]func(t *testing.T, f conformance.RuntimeFixture, child domain.ID){
		runtime.HoldKindUsageLimit: func(t *testing.T, f conformance.RuntimeFixture, child domain.ID) {
			failChild(t, f, child, extension.Result{Outcome: failed, Limit: &extension.UsageLimit{}})
		},
		runtime.HoldKindOutage: func(t *testing.T, f conformance.RuntimeFixture, child domain.ID) {
			failChild(t, f, child, extension.Result{Outcome: failed, Outage: &extension.Outage{Service: "Fixture"}})
		},
		runtime.HoldKindSecret: func(t *testing.T, f conformance.RuntimeFixture, child domain.ID) {
			o := f.Driver.(*waitDriver).Options
			o.Secrets = func(context.Context, runtime.AttemptState) (map[string]string, error) {
				return nil, &runtime.MissingSecretError{Name: "token"}
			}
			if _, err := schedulerWith(t, f, o).Start(context.Background(), child); !errors.Is(err, runtime.ErrSecretHeld) {
				t.Fatalf("started without its secret: %v", err)
			}
		},
		runtime.HoldKindCapacity: func(t *testing.T, f conformance.RuntimeFixture, child domain.ID) {
			f.Driver.(*waitDriver).Executor.OnRun = func(context.Context, extension.RunRequest) (extension.RunHandle, error) {
				return nil, &extension.NoCapacityError{Executor: true}
			}
			if _, err := f.Driver.Start(child); !errors.Is(err, runtime.ErrExecutorCapacity) {
				t.Fatalf("started without capacity: %v", err)
			}
		},
	} {
		t.Run(kind, func(t *testing.T) {
			o := childOptions()
			o.MaxAttempts = 1 // so a failure would be for good
			f := waitFixture(t, "reopen", o)
			parent, child := askChild(t, f, "held")
			hold(t, f, child)
			if h, held := holdOf(t, f, child); !held || h.Kind != kind {
				t.Fatalf("the child's hold = %+v (%v), want %s", h, held, kind)
			}
			if news := failureNews(t, f, parent); len(news) != 0 {
				t.Fatalf("the parent heard that a held child failed: %+v", news)
			}
		})
	}
}

// Standing child Work has no retries: its next input is its next attempt. So a
// failure is for good only while nothing is queued for it.
func TestAStandingChildThatFailsTellsItsParentUnlessItGoesOn(t *testing.T) {
	f := waitFixture(t, "reopen", childOptions())
	driver := f.Driver.(*waitDriver)
	parent, child := askChild(t, f, "standing")
	options := driver.Options
	options.WorkKinds = map[string]runtime.WorkKindPolicy{"fixture.child": {Standing: true}}
	driver.Scheduler = schedulerWith(t, f, options)
	control, err := runtime.NewControl(f.Store, f.Clock.Now, driver.Router, driver.Scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := f.Driver.Start(child)
	if err != nil {
		t.Fatal(err)
	}
	e, _, err := control.SubmitEvent(context.Background(), runtime.ManualEvent{ScopeID: "routing-scope", WorkID: child, Type: "operator.reply", DeliveryID: "meanwhile"})
	if err != nil {
		t.Fatal(err)
	}
	requireRoute(t, f.Driver, e.Event.ID)
	if err = driver.Fail(ref); err != nil {
		t.Fatal(err)
	}
	if news := failureNews(t, f, parent); len(news) != 0 {
		t.Fatalf("the parent heard of a failure that is followed at once: %+v", news)
	}
	failChild(t, f, child, extension.Result{})
	if news := failureNews(t, f, parent); len(news) != 1 {
		t.Fatalf("the parent was told %d times, want once", len(news))
	}
}

// A child with retries left that won't get one has failed as much as one whose
// retries are spent, so the parent hears it then: an operator skipped the retry
// that was due, or the causal limits refused the Event of a run's time limit,
// which leaves the run failed with no retry armed.
func TestAChildWhoseRetryWontComeTellsItsParent(t *testing.T) {
	ctx := context.Background()
	told := func(t *testing.T, f conformance.RuntimeFixture, parent domain.ID, want int, when string) {
		t.Helper()
		if news := failureNews(t, f, parent); len(news) != want {
			t.Fatalf("%s: the parent was told %d times, want %d", when, len(news), want)
		}
	}
	t.Run("skipped", func(t *testing.T) {
		f := waitFixture(t, "reopen", childOptions())
		parent, child := askChild(t, f, "skipped")
		driver := f.Driver.(*waitDriver)
		failChild(t, f, child, extension.Result{})
		state, err := driver.Scheduler.RetryStatus(ctx, child)
		if err != nil {
			t.Fatal(err)
		}
		f.Clock.Advance(state.EligibleAt.Sub(f.Clock.Now()))
		if _, err = driver.Timers.Due(ctx, 10); err != nil {
			t.Fatal(err)
		}
		told(t, f, parent, 0, "due")
		control, err := runtime.NewControl(f.Store, f.Clock.Now, driver.Router, driver.Scheduler, runtime.CausalLimits{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = control.SkipEvent(ctx, state.RetryEventID, "not now", "skip"); err != nil {
			t.Fatal(err)
		}
		told(t, f, parent, 1, "skipped")
	})
	t.Run("timed out", func(t *testing.T) {
		o := childOptions()
		o.PerMinute = 2
		f := waitFixture(t, "reopen", o)
		parent, child := askChild(t, f, "late")
		options := f.Driver.(*waitDriver).Options
		options.Timeout = 30 * time.Second
		scheduler := schedulerWith(t, f, options)
		attempt, err := scheduler.Start(ctx, child)
		if err != nil {
			t.Fatal(err)
		}
		f.Clock.Advance(30 * time.Second)
		spend(t, f, attempt.Request.Trigger.ID, 1) // asking for the child was the other
		polled, err := scheduler.Poll(ctx, f.Driver.(*waitDriver).Timers, 10)
		if err != nil || len(polled.Timers) != 1 || !polled.Timers[0].Rejected {
			t.Fatalf("the time limit's Event was not refused: %+v %v", polled.Timers, err)
		}
		told(t, f, parent, 1, "timed out")
	})
}

// What went wrong with a child is told in the child's words, so erasing the
// child takes them out of its parent's Events too.
func TestErasingAChildTakesItsFailureFromItsParent(t *testing.T) {
	ctx := context.Background()
	f := waitFixture(t, "reopen", childOptions())
	driver := f.Driver.(*waitDriver)
	parent, child := askChild(t, f, "erased")
	failChild(t, f, child, extension.Result{Outcome: domain.Outcome{Summary: erasedWord}, Permanent: true})
	news := failureNews(t, f, parent)
	if len(news) != 1 || !strings.Contains(string(news[0].Event.Data.Data), erasedWord) {
		t.Fatalf("the parent was not told what went wrong: %+v", news)
	}
	requireRoute(t, f.Driver, news[0].Event.ID)
	if err := driver.Cancel(child); err != nil {
		t.Fatal(err)
	}
	ended, _ := childEnded(t, f, child)
	requireRoute(t, f.Driver, ended.Event.ID)
	if _, err := driver.Scheduler.RequestErasure(ctx, child, eraser, true, func(storage.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if done, err := driver.Scheduler.Erase(ctx, child); err != nil || done.DoneAt.IsZero() {
		t.Fatalf("the erasure isn't done: %+v %v", done, err)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		all, err := tx.WorkEvents(parent, 0, 0)
		for _, a := range all {
			if strings.Contains(string(a.Event.Data.Data), erasedWord) {
				t.Errorf("%s still says what the erased child did", a.Event.Type)
			}
		}
		return err
	})
}

// Negative controls: an attempt an operator cancelled didn't fail, and neither
// a parent that has ended nor one that never asked is told anything.
func TestNoParentHearsOfAFailureThatIsNotItsNews(t *testing.T) {
	o := childOptions()
	o.MaxAttempts = 1
	t.Run("ended", func(t *testing.T) {
		f := waitFixture(t, "reopen", o)
		parent, child := askChild(t, f, "gone")
		if err := f.Driver.(*waitDriver).Cancel(parent); err != nil {
			t.Fatal(err)
		}
		failChild(t, f, child, extension.Result{})
		if news := failureNews(t, f, parent); len(news) != 0 {
			t.Fatalf("a parent that has ended was told: %+v", news)
		}
	})
	t.Run("unasked", func(t *testing.T) {
		f := waitFixture(t, "reopen", o)
		driver := f.Driver.(*waitDriver)
		parent := seedSchedulerWork(t, f, "operator-parent")
		control, err := runtime.NewControl(f.Store, f.Clock.Now, driver.Router, driver.Scheduler, runtime.CausalLimits{})
		if err != nil {
			t.Fatal(err)
		}
		child, _, err := control.CreateWork(context.Background(), runtime.ManualWork{ScopeID: "routing-scope", ParentID: parent, Kind: "fixture.manual", Binding: "fixture", DeliveryID: "unasked"})
		if err != nil {
			t.Fatal(err)
		}
		failChild(t, f, child.ID, extension.Result{})
		if news := failureNews(t, f, parent); len(news) != 0 {
			t.Fatalf("a parent that never asked was told: %+v", news)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		f := waitFixture(t, "reopen", o)
		driver := f.Driver.(*waitDriver)
		parent, child := askChild(t, f, "stopped")
		ref, err := f.Driver.Start(child)
		if err != nil {
			t.Fatal(err)
		}
		control, err := runtime.NewControl(f.Store, f.Clock.Now, driver.Router, driver.Scheduler, runtime.CausalLimits{})
		if err != nil {
			t.Fatal(err)
		}
		var revision domain.Revision
		routingRead(t, f, func(tx storage.Tx) error {
			x, err := tx.Execution(ref.ExecutionID)
			revision = x.Revision
			return err
		})
		if _, _, err = control.CancelExecution(context.Background(), ref.ExecutionID, revision, "", "stop"); err != nil {
			t.Fatal(err)
		}
		if news := failureNews(t, f, parent); len(news) != 0 {
			t.Fatalf("a parent was told that a cancelled run failed: %+v", news)
		}
	})
}
