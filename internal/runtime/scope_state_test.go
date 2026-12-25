package runtime_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

// A source whose scope is inactive isn't scanned, due or behind, and its
// provider isn't asked about a delivery. Enabled again, it carries on.
func TestIngressTakesNothingForAnInactiveScope(t *testing.T) {
	clock := &ingressClock{at: ingressTime}
	db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	f.pushed = extension.PushResult{Observations: []extension.Observation{fixtureObservation(source, "item", "v1")}}
	f.pages[""] = extension.Snapshot{ScanID: "scan", Complete: true, Checkpoint: "done"}
	registerIngress(t, r, "source_a", source, f)
	ctx := context.Background()
	sync := func(enabled map[domain.ID]bool) {
		t.Helper()
		if err := db.Transact(ctx, storage.Guard{Now: clock.Now()}, func(tx storage.Tx) error {
			return runtime.SyncScopeStatesInTx(tx, enabled)
		}); err != nil {
			t.Fatal(err)
		}
	}

	for name, enabled := range map[string]map[domain.ID]bool{
		"disabled": {"scope_a": false, "scope_b": true},
		"removed":  {"scope_b": true},
	} {
		sync(enabled)
		if _, err := r.Push(ctx, "source_a", extension.Delivery{ID: "push_" + name, ReceivedAt: ingressTime}); !errors.Is(err, runtime.ErrScopeInactive) {
			t.Fatalf("%s: delivery: %v", name, err)
		}
		if due, err := r.DueSources(ctx); err != nil || len(due) != 0 {
			t.Fatalf("%s: due %v %v", name, due, err)
		}
		if res, err := r.ReconcileSource(ctx, "source_a"); err != nil || res.ErrorCode != "scope_inactive" {
			t.Fatalf("%s: reconcile %+v %v", name, res, err)
		}
		status := ingressStatus(t, r, "source_a")
		if failing, lagging := runtime.SourceLag(status, ingressTime.Add(1000*status.Interval), 2); !status.Inactive || failing || lagging {
			t.Fatalf("%s: status %+v failing=%v lagging=%v", name, status, failing, lagging)
		}
	}
	if len(f.calls) != 0 || len(ingressEvents(t, db)) != 0 {
		t.Fatalf("an inactive scope's source was read: %d scans, %d events", len(f.calls), len(ingressEvents(t, db)))
	}

	sync(map[domain.ID]bool{"scope_a": true, "scope_b": true})
	if due, err := r.DueSources(ctx); err != nil || len(due) != 1 {
		t.Fatalf("enabled again: due %v %v", due, err)
	}
	if _, err := r.Push(ctx, "source_a", extension.Delivery{ID: "push_back", ReceivedAt: ingressTime}); err != nil {
		t.Fatalf("enabled again: delivery: %v", err)
	}
}

// Routing opens no Work in an inactive scope. A disabled scope keeps the
// Event for when it is enabled again, a removed one records why it went
// nowhere, and input to Work that already exists is still routed.
func TestRoutingOpensNoWorkInAnInactiveScope(t *testing.T) {
	const scope = domain.ID("routing-scope")
	f, _ := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(runtimetest.Decision), "queue"))
	driver := f.Driver.(*schedulerDriver)
	control, err := runtime.NewControl(f.Store, f.Clock.Now, driver.Router, driver.Scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sync := func(enabled map[domain.ID]bool) {
		t.Helper()
		routingRead(t, f, func(tx storage.Tx) error { return runtime.SyncScopeStatesInTx(tx, enabled) })
	}
	submit := func(id string, work domain.ID) domain.ID {
		t.Helper()
		a, _, err := control.SubmitEvent(ctx, runtime.ManualEvent{ScopeID: scope, WorkID: work, Type: "operator.note", DeliveryID: id})
		if err != nil {
			t.Fatal(err)
		}
		return a.Event.ID
	}
	workFor := func(event domain.ID) (w domain.Work, found bool) {
		routingRead(t, f, func(tx storage.Tx) error {
			var e error
			w, e = tx.Work(domain.ID("work/" + string(event)))
			if found = e == nil; errors.Is(e, storage.ErrNotFound) {
				return nil
			}
			return e
		})
		return
	}
	routed := func(event domain.ID) (a domain.AcceptedEvent) {
		routingRead(t, f, func(tx storage.Tx) error { var e error; a, e = tx.Event(event); return e })
		return
	}

	existing, _, err := control.CreateWork(ctx, runtime.ManualWork{ScopeID: scope, Kind: "fixture.manual", Binding: "fixture", DeliveryID: "before"})
	if err != nil {
		t.Fatal(err)
	}

	sync(map[domain.ID]bool{scope: false})
	if _, _, err = control.CreateWork(ctx, runtime.ManualWork{ScopeID: scope, Kind: "fixture.manual", Binding: "fixture", DeliveryID: "while-disabled"}); !errors.Is(err, runtime.ErrScopeInactive) {
		t.Fatalf("creating Work in a disabled scope: %v", err)
	}
	held := submit("held", "")
	if err = driver.Router.Route(ctx, held); !errors.Is(err, runtime.ErrScopeInactive) {
		t.Fatalf("routing in a disabled scope: %v", err)
	}
	if _, found := workFor(held); found || routed(held).Routed {
		t.Fatal("a disabled scope opened Work or let go of the Event")
	}
	if input := submit("to-existing", existing.ID); !routed(input).Routed {
		t.Fatal("input to Work that exists wasn't routed in a disabled scope")
	}

	sync(map[domain.ID]bool{scope: true})
	if err = driver.Router.Route(ctx, held); err != nil {
		t.Fatalf("routing once enabled again: %v", err)
	}
	if _, found := workFor(held); !found {
		t.Fatal("the held Event opened no Work once the scope was enabled again")
	}

	sync(map[domain.ID]bool{})
	dropped := submit("dropped", "")
	if err = driver.Router.Route(ctx, dropped); err != nil {
		t.Fatalf("routing in a removed scope: %v", err)
	}
	if _, found := workFor(dropped); found || !routed(dropped).Routed {
		t.Fatal("a removed scope opened Work or kept the Event pending")
	}
	if rec, err := driver.Router.Decision(ctx, dropped); err != nil || rec.Policy != "unmatched" || rec.Reason != "scope_removed" {
		t.Fatalf("decision %+v %v", rec, err)
	}
}

// askedExecutor calls asked when the scheduler asks what it can do, which a
// claim does between choosing its Work and claiming it.
type askedExecutor struct {
	*schedulerExecutor
	asked func()
}

func (e *askedExecutor) Capabilities() domain.Capabilities {
	if e.asked != nil {
		e.asked()
	}
	return e.schedulerExecutor.Capabilities()
}

// Ready Work in a disabled scope isn't claimed, also when the generation that
// disables the scope commits while the claim is being made. It keeps its
// input, and is claimed once the scope is enabled.
func TestNoAttemptIsClaimedInADisabledScope(t *testing.T) {
	const scope = domain.ID("routing-scope")
	for _, during := range []bool{false, true} {
		f, base := schedulerFixture(t, "direct", routingOptions(routingHandlerFunc(runtimetest.Decision), "queue"))
		ctx := context.Background()
		sync := func(on bool) {
			t.Helper()
			routingRead(t, f, func(tx storage.Tx) error { return runtime.SyncScopeStatesInTx(tx, map[domain.ID]bool{scope: on}) })
		}
		executor := &askedExecutor{schedulerExecutor: base}
		s, err := runtime.NewScheduler(f.Store, f.Clock.Now, f.Driver.(*schedulerDriver).Router, schedulerDefaultOptions(f, executor))
		if err != nil {
			t.Fatal(err)
		}
		work := seedSchedulerWork(t, f, "a")
		disabled := 0
		if during {
			executor.asked = func() {
				if disabled++; disabled == 1 {
					sync(false)
				}
			}
		} else {
			sync(false)
		}
		if _, err = s.Claim(ctx, work); !errors.Is(err, runtime.ErrScopeInactive) {
			t.Fatalf("during=%v: claim in a disabled scope: %v", during, err)
		}
		if during && disabled == 0 {
			t.Fatal("control: the scope wasn't disabled during the claim")
		}
		routingRead(t, f, func(tx storage.Tx) error {
			xs, err := tx.ListExecutions(work)
			if err != nil {
				return err
			}
			inputs, err := runtime.PendingInputsInTx(tx, work)
			if len(xs) != 0 || len(inputs) != 1 {
				t.Errorf("during=%v: %d attempts and %d inputs, want 0 and 1", during, len(xs), len(inputs))
			}
			return err
		})
		sync(true)
		if _, err = s.Claim(ctx, work); err != nil {
			t.Fatalf("during=%v: claim once enabled: %v", during, err)
		}
	}
}
