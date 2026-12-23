package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

// poolRuntime is a container provider whose machine is destroyed with the
// run's container.
type poolRuntime struct {
	sitePlacer
	id     string
	labels map[string]string
	gone   bool
}

func (p *poolRuntime) List(context.Context, extension.ResourceOwner) ([]extension.ContainerState, error) {
	if p.gone {
		return nil, nil
	}
	return []extension.ContainerState{{Ref: extension.ContainerRef{ID: p.id, Labels: p.labels}}}, nil
}
func (p *poolRuntime) Remove(context.Context, extension.ContainerRef) error {
	p.gone = true
	return nil
}
func (p *poolRuntime) SiteRun(context.Context, string, extension.SiteCommand) (extension.SiteResult, error) {
	if p.gone {
		return extension.SiteResult{}, extension.ErrSiteGone
	}
	return extension.SiteResult{}, nil
}

// siteWorkspaces is a resource provider with one lease, at the pool's
// machine, holding an unsaved edit it knows of only once it has looked.
type siteWorkspaces struct {
	pool   *poolRuntime
	owner  extension.ResourceOwner
	looked bool
	done   bool
}

func (w *siteWorkspaces) Acquire(context.Context, extension.ResourceAcquisition) (extension.Resource, error) {
	return extension.Resource{}, extension.ErrUnsupported
}
func (w *siteWorkspaces) Lookup(context.Context, extension.ResourceOwner, string) (extension.Resource, error) {
	return extension.Resource{}, extension.ErrResourceNotFound
}
func (w *siteWorkspaces) NeedsSite(json.RawMessage) bool { return true }
func (w *siteWorkspaces) Reconcile(ctx context.Context, status extension.ResourceStatusFunc) (extension.ResourceReport, error) {
	var report extension.ResourceReport
	if w.done {
		return report, nil
	}
	st, err := status(ctx, w.owner)
	if err != nil {
		return report, err
	}
	_, err = w.pool.SiteRun(ctx, "m1", extension.SiteCommand{Argv: []string{"look"}})
	switch {
	case errors.Is(err, extension.ErrSiteGone):
		reason := extension.LossUnchecked
		if w.looked {
			reason = extension.LossUncommitted
		}
		w.done = true
		report.Lost = []extension.ResourceLoss{{Owner: w.owner, Ref: "clone-1", Site: "pool/m1", Reason: reason, Summary: "lost 1 uncommitted path"}}
		report.Gone = []string{"pool/m1"}
		// The rest of a pass failing doesn't take what it said with it.
		return report, errors.New("another lease failed")
	case st.SiteLeaving:
		w.looked = true
	}
	report.Active = 1
	return report, nil
}

// TestMachineGoesAfterItsWorkspaceIsSettled (#1159): a run ends on a
// machine that is destroyed with its container. The resource pass alone
// leaves the container, since its workspace is still there; the container
// pass has the provider look at the workspace, then removes it. The next
// resource pass finds the site gone: what was lost is in the run's
// history, the host forgets the site, and doctor is quiet from then on.
func TestMachineGoesAfterItsWorkspaceIsSettled(t *testing.T) {
	ctx := context.Background()
	f, executor := runtimetest.SchedulerFixture(t, runtimetest.Store(t, "direct"), runtimetest.Options(runtimetest.HandlerFunc(runtimetest.Decision), "queue"))
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "remote"}
	runtimetest.RequireAccept(t, f, "trigger/remote", &key)
	runtimetest.RequireRoute(t, f.Driver, "trigger/remote")
	s := runtimetest.NewScheduler(t, f, runtime.SchedulerOptions{Owner: "daemon", LeaseDuration: time.Minute, Generation: "fixture-generation", Executors: map[string]extension.Executor{"fixture": executor},
		Container: func(_ context.Context, _ runtime.AttemptState, r extension.ResourceBroker, _ map[string]string, pin func(extension.ContainerPin) error) (runtime.ContainerBinding, error) {
			return runtime.ContainerBinding{Resources: r}, pin(extension.ContainerPin{Digest: "sha256:plan", Image: "img@sha256:1", Daemon: "m1", ID: "c1", Site: "pool/m1", Workspace: "/ws"})
		}})
	a, err := s.Start(ctx, "work/remote")
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.InspectAttempt(ctx, a.Lease.ExecutionID)
	if err != nil || !state.AtSite() {
		t.Fatalf("attempt %+v %v, want its container pinned at the site", state.Segments, err)
	}
	if err := s.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}); err != nil {
		t.Fatal(err)
	}

	d := &daemon{o: Options{StateDir: t.TempDir(), ResourceInterval: time.Second}, coord: f.Store, now: f.Clock.Now, log: slog.New(slog.DiscardHandler),
		reported: map[string]string{}, reportedAt: map[string]time.Time{}, ctx: ctx}
	d.sites.dir = filepath.Join(d.o.StateDir, "sites")
	control, err := runtime.NewControl(f.Store, f.Clock.Now, f.Driver.(*runtimetest.SchedulerDriver).Router, s, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	c := &components{scheduler: s, control: control}
	d.current.Store(c)
	pool := &poolRuntime{id: "c1"}
	d.containers.providers.set(map[string]extension.ContainerProvider{"pool": pool})
	if err := d.openContainers(ctx); err != nil {
		t.Fatal(err)
	}
	pool.labels = map[string]string{extension.ContainerLabelHost: d.containerHost(), extension.ContainerLabelExecution: string(a.Lease.ExecutionID), extension.ContainerLabelSegment: "1"}
	ws := &siteWorkspaces{pool: pool, owner: extension.ResourceOwner{ScopeID: state.ScopeID, WorkID: state.WorkID, ExecutionID: a.Lease.ExecutionID}}
	d.resources.providers.set(map[string]extension.ResourceProvider{"scratch": ws})
	served := runtime.SiteProvider{Provider: "scratch", Site: "pool/m1"}
	if err := f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
		return runtime.ServedAtSiteInTx(tx, a.Lease.ExecutionID, served)
	}); err != nil {
		t.Fatal(err)
	}
	for _, site := range []string{"pool/m1", "pool/m2"} {
		if err := d.sites.give("scratch", site); err != nil {
			t.Fatal(err)
		}
	}

	d.reconcileProviders(ctx, c, nil)
	if pool.gone || ws.looked {
		t.Fatalf("a resource pass removed the machine (%v) or called it leaving (%v)", pool.gone, ws.looked)
	}
	d.reconcileContainersPass(ctx)
	if !ws.looked || !pool.gone {
		t.Fatalf("the container pass: looked %v, removed %v; want both", ws.looked, pool.gone)
	}
	d.reconcileProviders(ctx, c, nil)
	d.reconcileProviders(ctx, c, nil)
	if check := d.resourceCheck(ctx); check.Status != runtime.CheckOK {
		t.Fatalf("doctor's resources check is %+v, want it quiet", check)
	}
	if d.sites.given("scratch", "pool/m1") || !d.sites.given("scratch", "pool/m2") {
		t.Fatal("want the gone site forgotten and the other kept")
	}
	var run runtime.Run
	if err := storage.View(ctx, f.Store, f.Clock.Now(), func(tx storage.Tx) (err error) {
		run, err = runtime.RunInTx(tx, a.Lease.ExecutionID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(run.Losses, []runtime.WorkspaceLoss{{At: f.Clock.Now().UTC(), Ref: "clone-1", Site: "pool/m1", Reason: extension.LossUncommitted, Summary: "lost 1 uncommitted path"}}) {
		t.Fatalf("the run's losses are %+v", run.Losses)
	}
	// A provider can't write on a run of another Work, one another provider
	// served, or one it served at another site.
	other := ws.owner
	other.WorkID = "work/other"
	for name, c := range map[string]struct {
		provider, bound, site string
		owner                 extension.ResourceOwner
	}{
		"another Work":                      {"scratch", "", "pool/m1", other},
		"another provider":                  {"rogue", "", "pool/m1", ws.owner},
		"another provider the config names": {"rogue", "rogue", "pool/m1", ws.owner},
		"another site":                      {"scratch", "scratch", "pool/m2", ws.owner},
	} {
		if err := f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
			return runtime.RecordLossInTx(tx, f.Clock.Now(), c.provider, extension.ResourceLoss{Owner: c.owner, Site: c.site}, c.bound)
		}); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("a loss from %s: %v, want not found", name, err)
		}
	}
}

// An attempt with no record of the providers it had, from before the host
// kept one, takes a loss only from the provider its binding names.
func TestLossOfAnUnrecordedAttempt(t *testing.T) {
	ctx := context.Background()
	f, executor := runtimetest.SchedulerFixture(t, runtimetest.Store(t, "direct"), runtimetest.Options(runtimetest.HandlerFunc(runtimetest.Decision), "queue"))
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "old"}
	runtimetest.RequireAccept(t, f, "trigger/old", &key)
	runtimetest.RequireRoute(t, f.Driver, "trigger/old")
	s := runtimetest.NewScheduler(t, f, runtime.SchedulerOptions{Owner: "daemon", LeaseDuration: time.Minute, Generation: "fixture-generation", Executors: map[string]extension.Executor{"fixture": executor}})
	a, err := s.Start(ctx, "work/old")
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.InspectAttempt(ctx, a.Lease.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	loss := extension.ResourceLoss{Owner: extension.ResourceOwner{ScopeID: state.ScopeID, WorkID: state.WorkID, ExecutionID: state.ExecutionID}, Site: "pool/m1"}
	record := func(provider, bound string) error {
		return f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
			return runtime.RecordLossInTx(tx, f.Clock.Now(), provider, loss, bound)
		})
	}
	if err := record("rogue", "scratch"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("a loss from another provider: %v, want not found", err)
	}
	if err := record("scratch", ""); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("a loss with no binding to answer for it: %v, want not found", err)
	}
	if err := record("scratch", "scratch"); err != nil {
		t.Errorf("a loss from the binding's provider: %v", err)
	}
}
