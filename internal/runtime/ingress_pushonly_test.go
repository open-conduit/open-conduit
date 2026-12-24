package runtime_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

func pushOnlyIngress() *fixtureIngress {
	f := newFixtureIngress()
	f.spec.Families = f.spec.Families[1:]
	return f
}

// A source with no re-derivable family is never scanned, so it is never due
// and never behind, however long it goes, and it still takes pushes. Negative
// control: a source beside it with one re-derivable family is due throughout.
func TestIngressPushOnlySourceIsNeverDue(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	hook, mixed := pushOnlyIngress(), newFixtureIngress()
	source := extension.Source{Namespace: "fixture/hook", ScopeID: "scope_a"}
	registerIngress(t, r, "hook", source, hook)
	registerIngress(t, r, "mixed", extension.Source{Namespace: "fixture/mixed", ScopeID: "scope_a"}, mixed)

	for _, after := range []time.Duration{0, 30 * 24 * time.Hour} {
		clock.Set(ingressTime.Add(after))
		if due, err := r.DueSources(ctx); err != nil || !slices.Equal(due, []string{"mixed"}) {
			t.Fatalf("due after %s: %v %v, want only mixed", after, due, err)
		}
		if _, err := r.ReconcileSource(ctx, "hook"); !errors.Is(err, runtime.ErrIngressBusy) {
			t.Fatalf("scan after %s: %v", after, err)
		}
		s := ingressStatus(t, r, "hook")
		if failing, lagging := runtime.SourceLag(s, clock.Now(), 2); !s.PushOnly || !s.NextDue.IsZero() || failing || lagging {
			t.Fatalf("status after %s: %+v, failing %v, lagging %v", after, s, failing, lagging)
		}
	}
	if s := ingressStatus(t, r, "mixed"); s.PushOnly {
		t.Fatalf("a source with a re-derivable family: %+v", s)
	}
	for _, c := range runtime.Diagnose(ctx, db, clock.Now(), runtime.DoctorOptions{Ingress: r}) {
		if c.Name == "reconcile_lag" && (c.Code != "lagging" || strings.Contains(strings.Join(c.Items, " "), "hook")) {
			t.Fatalf("doctor: %+v", c)
		}
	}

	hook.pushed = extension.PushResult{Events: []domain.Event{{ID: "hook-1", Source: source.Namespace, Type: oneShotFamily, DeliveryID: "1", OccurredAt: ingressTime, ReceivedAt: ingressTime}}}
	if accepted, err := r.Push(ctx, "hook", extension.Delivery{ID: "1"}); err != nil || len(accepted) != 1 {
		t.Fatalf("push: %v %v", accepted, err)
	}
	if len(hook.calls) != 0 {
		t.Fatalf("scanned %d times", len(hook.calls))
	}
}

// What a host that scanned every source left stored (a due time, a failed
// scan) is gone once the source registers as push only, and a source whose
// package later declares a re-derivable family is due at once.
func TestIngressPushOnlySourceDropsAStoredSchedule(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	_, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	source := extension.Source{Namespace: "fixture/hook", ScopeID: "scope_a"}
	scanned := newFixtureIngress()
	registerIngress(t, r, "hook", source, scanned)
	scanned.failure = errIngressFailure
	if _, err := r.Reconcile(ctx, "hook"); !errors.Is(err, runtime.ErrIngressProvider) {
		t.Fatal(err)
	}
	if s := ingressStatus(t, r, "hook"); s.LastError == "" || s.NextDue.IsZero() {
		t.Fatalf("nothing stored to drop: %+v", s)
	}

	r.Unregister("hook")
	registerIngress(t, r, "hook", source, pushOnlyIngress())
	if s := ingressStatus(t, r, "hook"); s.LastError != "" || !s.NextDue.IsZero() || !s.PushOnly {
		t.Fatalf("status as push only: %+v", s)
	}

	r.Unregister("hook")
	registerIngress(t, r, "hook", source, newFixtureIngress())
	if s := ingressStatus(t, r, "hook"); s.LastError != "" || !s.NextDue.Equal(clock.Now()) {
		t.Fatalf("status once it can be read back: %+v", s)
	}
}

// An operator's reconcile makes due, and names, only what can be read back.
func TestRequestReconcileLeavesOutPushOnlySources(t *testing.T) {
	ctx := context.Background()
	const scope domain.ID = "routing-scope"
	f, _ := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	driver := f.Driver.(*schedulerDriver)
	control, err := runtime.NewControl(f.Store, f.Clock.Now, driver.Router, driver.Scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := runtime.NewIngress(f.Store, f.Clock.Now, runtime.IngressOptions{})
	if err != nil {
		t.Fatal(err)
	}
	registerIngress(t, r, "hook", extension.Source{Namespace: "fixture/hook", ScopeID: scope}, pushOnlyIngress())
	registerIngress(t, r, "mixed", extension.Source{Namespace: "fixture/mixed", ScopeID: scope}, newFixtureIngress())
	if _, sources, err := control.RequestReconcile(ctx, scope, runtime.CurrentRevision, "k"); err != nil || !slices.Equal(sources, []string{"mixed"}) {
		t.Fatalf("made due: %v %v, want only mixed", sources, err)
	}
	if s := ingressStatus(t, r, "hook"); !s.NextDue.IsZero() {
		t.Fatalf("push-only source made due: %+v", s)
	}
}
