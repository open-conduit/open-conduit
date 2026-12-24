package bootstrap

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
)

// countedContainers and countedWorkspaces count the passes that reach them.
type countedContainers struct {
	extension.ContainerProvider
	passes int
}

func (c *countedContainers) List(context.Context, extension.ResourceOwner) ([]extension.ContainerState, error) {
	c.passes++
	return nil, nil
}

type countedWorkspaces struct {
	extension.ResourceProvider
	passes int
	// during runs inside each pass.
	during func()
}

func (w *countedWorkspaces) Reconcile(context.Context, extension.ResourceStatusFunc) (extension.ResourceReport, error) {
	w.passes++
	if w.during != nil {
		w.during()
	}
	return extension.ResourceReport{}, nil
}

// TestARunsEndAsksForThePassesThatReleaseWhatItHeld (#1294): the container
// and resource passes run once as a run ends, long before their interval, and
// a run that ends during a pass gets another. The control: until a run ends,
// neither runs.
func TestARunsEndAsksForThePassesThatReleaseWhatItHeld(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f, executor := runtimetest.SchedulerFixture(t, runtimetest.Store(t, "direct"), runtimetest.Options(runtimetest.HandlerFunc(runtimetest.Decision), "queue"))
	base := f.Driver.(*runtimetest.SchedulerDriver).RoutingDriver
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "ends"}
	runtimetest.RequireAccept(t, f, "trigger/ends", &key)
	runtimetest.RequireRoute(t, f.Driver, "trigger/ends")
	executor.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &runtimetest.Handle{WaitFn: func(context.Context) (extension.Result, error) {
			return extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}, nil
		}}, nil
	}
	s := runtimetest.NewScheduler(t, f, runtime.SchedulerOptions{Owner: "daemon", LeaseDuration: time.Hour, Generation: "fixture-generation", Executors: map[string]extension.Executor{"fixture": executor}})
	d := &daemon{o: Options{StateDir: t.TempDir(), LeaseDuration: time.Hour, ResourceInterval: time.Hour}, coord: f.Store, now: f.Clock.Now, log: slog.New(slog.DiscardHandler), ingress: base.Ingress,
		reported: map[string]string{}, reportedAt: map[string]time.Time{}, inflight: map[attemptKey]domain.LeaseRef{}, ctx: ctx, nudge: make(chan struct{}, 1)}
	control, err := runtime.NewControl(f.Store, f.Clock.Now, base.Router, s, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	c := &components{scheduler: s, router: base.Router, control: control}
	d.current.Store(c)
	if err := d.openContainers(ctx); err != nil {
		t.Fatal(err)
	}
	containers, workspaces := &countedContainers{}, &countedWorkspaces{}
	d.containers.providers.set(map[string]extension.ContainerProvider{"pool": containers})
	d.resources.providers.set(map[string]extension.ResourceProvider{"scratch": workspaces})
	d.containers.last, d.resources.last = d.now(), d.now()
	// loop is what the host loop does of these each time round.
	loop := func() {
		d.reconcileContainers(ctx)
		d.reconcileResources(c)
		d.wg.Wait()
	}
	want := func(when string, n int) {
		t.Helper()
		if containers.passes != n || workspaces.passes != n {
			t.Fatalf("%s: %d container and %d resource passes, want %d of each", when, containers.passes, workspaces.passes, n)
		}
	}

	loop()
	want("before the run ended", 0)
	a, err := s.Start(ctx, "work/ends")
	if err != nil {
		t.Fatal(err)
	}
	d.attend(c, a, "work/ends", "")
	d.wg.Wait()
	select {
	case <-d.nudge:
	default:
		t.Fatal("the loop wasn't woken as the run ended")
	}
	// Another run ends while the resource pass is under way.
	workspaces.during = func() {
		workspaces.during = nil
		d.releaseSoon()
		<-d.nudge
	}
	loop()
	want("as the run ended", 1)
	select {
	case <-d.nudge:
	default:
		t.Fatal("the loop wasn't woken for the run that ended during a pass")
	}
	loop()
	want("for the run that ended during a pass", 2)
	loop()
	want("with nothing more ended", 2)
}
