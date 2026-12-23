package bootstrap

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

var landingKey = domain.CorrelationKey{Source: "fixture/account", ExternalID: "landing"}

const landingWork = domain.ID("work/landing")

// landing is a daemon observing one attempt whose result lands while input
// for its Work is still unrouted (#1167).
type landing struct {
	t *testing.T
	f conformance.RuntimeFixture
	d *daemon
	c *components
	a runtime.Attempt
}

// startLanding starts the Work's first attempt, which accepts the Events
// named and then ends with result. An Event named other/… is routed to the
// binding "other", with injection, and the rest to the attempt's own by
// handler.
func startLanding(t *testing.T, handler runtimetest.HandlerFunc, result func(now time.Time) extension.Result, events ...string) *landing {
	t.Helper()
	other := runtimetest.HandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if !strings.HasPrefix(string(in.Event.Event.ID), "other/") {
			return extension.RouteDecision{}, nil
		}
		return runtimetest.Decision(in)
	})
	f, executor := runtimetest.SchedulerFixture(t, runtimetest.Store(t, "direct"), conformance.RuntimeOptions{Routes: []conformance.RuntimeRoute{
		{Route: domain.Route{Name: "other", ActivePolicy: "inject", Binding: "other"}, Handler: other},
		{Route: domain.Route{Name: "default", ActivePolicy: "queue"}, Handler: handler},
	}})
	runtimetest.Read(t, f, func(tx storage.Tx) error {
		scope, err := tx.Scope("routing-scope")
		if err != nil {
			return err
		}
		scope.Bindings = append(scope.Bindings, domain.Binding{Name: "other", Executor: "fixture"})
		return tx.PutScope(scope, scope.Revision)
	})
	inject := domain.Capabilities{Inject: true}
	executor.Caps = inject
	binding := runtime.RouteBinding{Capabilities: inject, Executor: runtimetest.RouterExecutor{Caps: inject}}
	router, err := runtime.NewRouter(f.Store, f.Clock.Now, runtime.RouterOptions{Generation: "fixture-generation",
		Handlers: map[string]extension.RouteHandler{"handler-0": other, "handler-1": handler},
		Bindings: map[string]runtime.RouteBinding{"fixture": binding, "other": binding}})
	if err != nil {
		t.Fatal(err)
	}
	executor.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &runtimetest.Handle{WaitFn: func(context.Context) (extension.Result, error) {
			for _, id := range events {
				runtimetest.RequireAccept(t, f, id, &landingKey)
			}
			return result(f.Clock.Now()), nil
		}}, nil
	}
	s, err := runtime.NewScheduler(f.Store, f.Clock.Now, router, runtime.SchedulerOptions{Owner: "daemon", LeaseDuration: time.Hour, Generation: "fixture-generation", Executors: map[string]extension.Executor{"fixture": executor}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	d := &daemon{o: Options{LeaseDuration: time.Hour}, coord: f.Store, now: f.Clock.Now, log: slog.New(slog.NewTextHandler(io.Discard, nil)), ingress: f.Driver.(*runtimetest.SchedulerDriver).Ingress,
		reported: map[string]string{}, reportedAt: map[string]time.Time{}, inflight: map[attemptKey]domain.LeaseRef{}, ctx: ctx, nudge: make(chan struct{}, 1)}
	c := &components{scheduler: s, router: router}
	d.current.Store(c)
	runtimetest.RequireAccept(t, f, "trigger", &landingKey)
	if err = router.Route(ctx, "trigger"); err != nil {
		t.Fatal(err)
	}
	a, err := s.Start(ctx, landingWork)
	if err != nil {
		t.Fatal(err)
	}
	l := &landing{t, f, d, c, a}
	d.observe(ctx, c, a, make(chan struct{}))
	return l
}

// pass is the daemon's routing and settling, as each loop pass runs them.
func (l *landing) pass() {
	l.d.routePending(l.d.ctx, l.c)
	l.d.settle(l.d.ctx, l.c)
}

// require checks the Work's state, and that it has had one attempt only,
// ended as x.
func (l *landing) require(when string, w domain.WorkState, x domain.ExecutionState) {
	l.t.Helper()
	runtimetest.Read(l.t, l.f, func(tx storage.Tx) error {
		work, err := tx.Work(landingWork)
		if err != nil {
			return err
		}
		xs, err := tx.ListExecutions(landingWork)
		if err != nil {
			return err
		}
		if work.State != w || len(xs) != 1 || xs[0].State != x {
			l.t.Fatalf("%s: work %s with attempts %+v, want %s after one %s", when, work.State, xs, w, x)
		}
		return nil
	})
}

func (l *landing) requireUnrouted(id domain.ID) {
	l.t.Helper()
	runtimetest.Read(l.t, l.f, func(tx storage.Tx) error {
		a, err := tx.Event(id)
		if err == nil && a.Routed {
			l.t.Fatalf("control: %s was already routed as %s when the result landed", id, a.Disposition)
		}
		return err
	})
}

// requireNext starts the next attempt, which must be the second and take id.
func (l *landing) requireNext(id domain.ID, binding string) {
	l.t.Helper()
	next, err := l.c.scheduler.Start(l.d.ctx, landingWork)
	if err != nil {
		l.t.Fatal(err)
	}
	if x := next.Request.Execution; x.Attempt != 2 || x.TriggerID != id || x.ExecutorBinding != binding {
		l.t.Fatalf("next attempt %+v, want the second, for %s on %s", x, id, binding)
	}
}

func completed(time.Time) extension.Result {
	return extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}
}

// TestResultLandsWithInputForAnotherBinding: input for another binding can't
// be routed while the attempt runs, so the attempt's result must not wait
// for it. It starts the next attempt, on its own binding.
func TestResultLandsWithInputForAnotherBinding(t *testing.T) {
	l := startLanding(t, runtimetest.Decision, completed, "other/input")
	l.requireUnrouted("other/input")
	l.require("result landed", domain.WorkReady, domain.ExecutionCompleted)
	l.pass()
	l.require("input routed", domain.WorkReady, domain.ExecutionCompleted)
	l.requireNext("other/input", "other")
	// The next attempt drops the settlement rather than being completed by it.
	l.pass()
	runtimetest.Read(t, l.f, func(tx storage.Tx) error {
		w, err := tx.Work(landingWork)
		if err == nil && w.State != domain.WorkRunning {
			t.Fatalf("work %s under its second attempt", w.State)
		}
		return err
	})
}

// failingOnce fails the first decision on "late", and then decides it.
func failingOnce(decide runtimetest.HandlerFunc) runtimetest.HandlerFunc {
	failed := false
	return func(in extension.RouteInput) (extension.RouteDecision, error) {
		if in.Event.Event.ID != "late" {
			return runtimetest.Decision(in)
		}
		if !failed {
			failed = true
			return extension.RouteDecision{}, errors.New("dependency down")
		}
		return decide(in)
	}
}

// TestResultLandsWhileARouteHandlerBacksOff: a route handler's failure on
// late input doesn't hold the result. Once it recovers, input it passes to
// the Work starts the next attempt.
func TestResultLandsWhileARouteHandlerBacksOff(t *testing.T) {
	l := startLanding(t, failingOnce(runtimetest.Decision), completed, "late")
	l.requireUnrouted("late")
	l.pass()
	l.requireUnrouted("late")
	l.require("backing off", domain.WorkReady, domain.ExecutionCompleted)
	l.f.Clock.Advance(3 * time.Second)
	l.pass()
	l.require("input routed", domain.WorkReady, domain.ExecutionCompleted)
	l.requireNext("late", "fixture")
}

// TestWorkSettlesWhenItsLastInputIsNotForIt: with late input no route takes
// in the end, the Work completes without another attempt, and the daemon
// isn't quiescent until it has.
func TestWorkSettlesWhenItsLastInputIsNotForIt(t *testing.T) {
	l := startLanding(t, failingOnce(func(extension.RouteInput) (extension.RouteDecision, error) {
		return extension.RouteDecision{}, nil
	}), completed, "late")
	l.require("result landed", domain.WorkReady, domain.ExecutionCompleted)
	l.f.Clock.Advance(3 * time.Second)
	unsettled := func() (found bool) {
		runtimetest.Read(t, l.f, func(tx storage.Tx) error {
			reasons, _, err := runtime.QuiescenceInTx(tx)
			for _, r := range reasons {
				found = found || r.Code == runtime.QuiescentUnsettledWork
			}
			return err
		})
		return found
	}
	l.d.routePending(l.d.ctx, l.c)
	if !unsettled() {
		t.Fatal("a daemon with a completion to settle reported nothing in flight")
	}
	if err := l.c.scheduler.SettleCompleted(l.d.ctx); err != nil {
		t.Fatal(err)
	}
	l.require("settled", domain.WorkCompleted, domain.ExecutionCompleted)
	if unsettled() {
		t.Fatal("the settlement outlived its Work")
	}
}

// TestUsageLimitResetWhileAsleepLands: a usage limit whose reset passed an
// hour ago (the laptop slept through it) is recorded, and retried shortly.
func TestUsageLimitResetWhileAsleepLands(t *testing.T) {
	l := startLanding(t, runtimetest.Decision, func(now time.Time) extension.Result {
		reset := now.Add(-time.Hour)
		return extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed, Summary: "usage limit"}, RetryHint: &extension.RetryHint{ResetAt: &reset}}
	})
	l.require("result landed", domain.WorkReady, domain.ExecutionFailed)
	state, err := l.c.scheduler.RetryStatus(l.d.ctx, landingWork)
	if err != nil {
		t.Fatal(err)
	}
	if want := l.f.Clock.Now().Add(2 * time.Second); state.FailureCount != 1 || !state.EligibleAt.Equal(want) {
		t.Fatalf("retry %+v, want one failure eligible at %v", state, want)
	}
}
