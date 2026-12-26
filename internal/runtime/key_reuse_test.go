package runtime_test

import (
	"context"
	"errors"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// keyedProvider's one action produces an Event addressed by a correlation
// key, which so doesn't name the Work it was invoked on, when keyed is set.
type keyedProvider struct{ keyed bool }

func (keyedProvider) Actions(context.Context, extension.ActionTarget) ([]extension.Action, error) {
	return []extension.Action{{ID: "answer", Label: "Answer"}}, nil
}

func (p keyedProvider) Invoke(context.Context, extension.ActionCall) (extension.ActionPlan, error) {
	e := domain.Event{Type: "fixture.answered"}
	if p.keyed {
		e.CorrelationKey = &domain.CorrelationKey{Source: "fixture/account", ExternalID: "ask"}
	}
	return extension.ActionPlan{Event: e}, nil
}

// One key reused across two targets is refused on the second, for every
// control that takes one, and changes nothing there. The control: the same
// request again on the first target still gets the first answer.
func TestControlKeyReusedOnAnotherTargetConflicts(t *testing.T) {
	ctx := context.Background()
	f, _ := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	driver := f.Driver.(*schedulerDriver)
	control, err := runtime.NewControl(f.Store, f.Clock.Now, driver.Router, driver.Scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	const scope, now = domain.ID("routing-scope"), runtime.CurrentRevision
	a, b := seedSchedulerWork(t, f, "a"), seedSchedulerWork(t, f, "b")
	if err := f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
		return tx.PutScope(domain.Scope{ID: "other-scope", Name: "other-scope"}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	event := func(id domain.ID) (e domain.AcceptedEvent) {
		t.Helper()
		routingRead(t, f, func(tx storage.Tx) (err error) { e, err = tx.Event(id); return err })
		return e
	}
	execution := func(id domain.ID) (x domain.Execution) {
		t.Helper()
		routingRead(t, f, func(tx storage.Tx) (err error) { x, err = tx.Execution(id); return err })
		return x
	}
	// reuse acts on the first target, retries it, and then tries the key on
	// the second.
	reuse := func(name string, first, second domain.ID, act func(target domain.ID) (string, error)) {
		t.Helper()
		want, err := act(first)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got, err := act(second); !errors.Is(err, storage.ErrConflict) {
			t.Fatalf("%s: the key reused on another target: %q %v, want a conflict", name, got, err)
		}
		if got, err := act(first); err != nil || got != want {
			t.Fatalf("%s: a retry: %q %v, want %q", name, got, err, want)
		}
	}
	plain := func(id domain.ID, err error) (string, error) { return string(id), err }

	reuse("rebind", a, b, func(w domain.ID) (string, error) {
		return plain(control.Rebind(ctx, w, now, "fixture", "", "k"))
	})
	reuse("hold", a, b, func(w domain.ID) (string, error) { return plain(control.HoldWork(ctx, w, now, "", "k")) })
	reuse("release", a, b, func(w domain.ID) (string, error) {
		released, err := control.ReleaseWork(ctx, w, now, "", "k")
		return string(released.EventID), err
	})
	reuse("clear continuity", a, b, func(w domain.ID) (string, error) {
		return plain(control.ClearContinuity(ctx, w, now, "", "k", func(context.Context) error { return nil }))
	})
	reuse("reconcile", scope, "other-scope", func(s domain.ID) (string, error) {
		id, _, err := control.RequestReconcile(ctx, s, now, "k")
		return string(id), err
	})

	// A second clearing that takes the key while the first runs.
	if _, err := control.ClearContinuity(ctx, b, now, "", "race", func(ctx context.Context) error {
		_, err := control.ClearContinuity(ctx, a, now, "", "race", func(context.Context) error { return nil })
		return err
	}); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("clear continuity: the key taken for other Work meanwhile: %v", err)
	}

	var attempts []domain.ID
	for _, w := range []domain.ID{a, b} {
		at, err := driver.Scheduler.Start(ctx, w)
		if err != nil {
			t.Fatal(err)
		}
		attempts = append(attempts, at.Lease.ExecutionID)
	}
	reuse("cancel execution", attempts[0], attempts[1], func(x domain.ID) (string, error) {
		id, work, err := control.CancelExecution(ctx, x, now, "", "k")
		return string(id) + " " + string(work), err
	})
	if x := execution(attempts[1]); x.State.Terminal() {
		t.Fatalf("the refused cancel ended the other attempt: %s", x.State)
	}
	if _, _, err := control.CancelExecution(ctx, attempts[1], now, "", "k2"); err != nil {
		t.Fatalf("a key of its own: %v", err)
	}
	reuse("retry", a, b, func(w domain.ID) (string, error) { return plain(control.RetryWork(ctx, w, now, "", "k")) })

	submit := func(m runtime.ManualEvent) (string, error) {
		m.ScopeID, m.Type, m.DeliveryID = scope, "operator.reply", "k"
		e, _, err := control.SubmitEvent(ctx, m)
		return string(e.Event.ID), err
	}
	reuse("submit event", a, b, func(w domain.ID) (string, error) { return submit(runtime.ManualEvent{WorkID: w}) })
	if _, err := submit(runtime.ManualEvent{CorrelationKey: &domain.CorrelationKey{Source: "fixture/account", ExternalID: "b"}}); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("submit event: the delivery reused for a key: %v", err)
	}

	if _, _, err := control.Wake(ctx, b, now, runtime.ManualEvent{Type: "operator.reply", DeliveryID: "k", CorrelationKey: &domain.CorrelationKey{Source: "fixture/account", ExternalID: "b"}}); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("wake: the delivery reused on other Work: %v", err)
	}

	for name, p := range map[string]keyedProvider{"plain": {}, "keyed": {keyed: true}} {
		reuse(name+" action", a, b, func(id domain.ID) (string, error) {
			var target extension.ActionTarget
			routingRead(t, f, func(tx storage.Tx) error {
				w, err := tx.Work(id)
				if err != nil {
					return err
				}
				target.Work = &w
				target.Scope, err = tx.Scope(w.ScopeID)
				return err
			})
			e, _, _, err := control.Act(ctx, name, p, extension.ActionCall{Target: target, Action: "answer", Caller: extension.LocalOperator}, "k")
			return string(e.Event.ID), err
		})
	}

	reuse("cancel work", a, b, func(w domain.ID) (string, error) { return plain(control.CancelWork(ctx, w, now, "", "k")) })

	stuck := []domain.ID{"stuck-1", "stuck-2"}
	for _, id := range stuck {
		requireAccept(t, f, string(id), &domain.CorrelationKey{Source: "fixture/account", ExternalID: string(id)})
	}
	reuse("skip", stuck[0], stuck[1], func(e domain.ID) (string, error) { return plain(control.SkipEvent(ctx, e, "", "k")) })
	if event(stuck[1]).Routed {
		t.Fatal("the refused skip routed the other event")
	}
	if _, err := control.SkipEvent(ctx, stuck[1], "", "k2"); err != nil {
		t.Fatalf("a key of its own: %v", err)
	}
	reuse("reroute", stuck[0], stuck[1], func(e domain.ID) (string, error) {
		id, routed, err := control.RerouteEvent(ctx, e, "", "k")
		return string(id) + " " + string(routed), err
	})
}
