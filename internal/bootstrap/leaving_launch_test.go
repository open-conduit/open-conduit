package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

// launchMachine is a oneRunMachine that launches go through: placing a run
// makes the machine, which is listed from then on as something made for the
// execution, and removing the run's container destroys it.
type launchMachine struct {
	*oneRunMachine
	created   bool
	createErr error
}

func (m *launchMachine) Place(context.Context, extension.ResourceOwner, extension.ContainerPolicy, string) (extension.Placement, error) {
	return extension.Placement{ID: "m1", Daemon: "m1"}, nil
}

func (m *launchMachine) SiteRun(ctx context.Context, _ string, cmd extension.SiteCommand) (extension.SiteResult, error) {
	return m.Run(ctx, cmd)
}

func (m *launchMachine) List(ctx context.Context, o extension.ResourceOwner) ([]extension.ContainerState, error) {
	if o.ExecutionID != "" && !m.created {
		return nil, nil
	}
	return m.oneRunMachine.List(ctx, o)
}

func (m *launchMachine) Plan(_ context.Context, _ extension.ResourceOwner, p extension.ContainerPolicy, _ extension.SandboxNeeds, _ extension.SandboxLaunch) (extension.ContainerPlan, error) {
	cfg, err := extension.ParseContainerConfig(p.Config.Data)
	return extension.ContainerPlan{Image: cfg.Image, Data: domain.Payload{Schema: "fake.v1", Data: json.RawMessage(`{}`)}}, err
}

func (m *launchMachine) Create(_ context.Context, _ extension.ContainerPlan, labels map[string]string) (extension.ContainerCreated, error) {
	if m.createErr != nil {
		return extension.ContainerCreated{}, m.createErr
	}
	m.created = true
	return extension.ContainerCreated{Ref: extension.ContainerRef{ID: "c1", Labels: labels}, Daemon: "m1", Argv: []string{"run", "c1"}}, nil
}

// cutLaunch is a run whose launch never got as far as starting anything,
// and when its Work is cancelled, if it is.
type cutLaunch struct {
	cloned    bool // once the clone is made
	pinning   bool // once the container is created, as it is pinned
	noLaunch  bool // the executor gives up before it launches
	createErr error
	edited    bool // the clone holds an edit, as one an earlier attempt used may
}

// newCutLaunch launches a run on a machine of its own as the daemon does:
// the git provider makes a clone at the machine, and BoundContainer.Launch
// creates and pins the container there.
func newCutLaunch(t *testing.T, cut cutLaunch) *leavingRun {
	t.Helper()
	ctx := context.Background()
	f, executor := runtimetest.SchedulerFixture(t, runtimetest.Store(t, "direct"), runtimetest.Options(runtimetest.HandlerFunc(runtimetest.Decision), "queue"))
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "remote"}
	runtimetest.RequireAccept(t, f, "trigger/remote", &key)
	runtimetest.RequireRoute(t, f.Driver, "trigger/remote")
	r := &leavingRun{f: f, machine: &oneRunMachine{}}
	machine := &launchMachine{oneRunMachine: r.machine, createErr: cut.createErr}
	config := gitConfig(t)
	cancel := func() {
		t.Helper()
		var w domain.Work
		if err := storage.View(ctx, f.Store, f.Clock.Now(), func(tx storage.Tx) (err error) {
			w, err = tx.Work("work/remote")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.c.control.CancelWork(ctx, w.ID, w.Revision, "stop", "cancel"); err != nil {
			t.Fatal(err)
		}
	}
	runs := ""
	s := runtimetest.NewScheduler(t, f, runtime.SchedulerOptions{Owner: "daemon", LeaseDuration: time.Minute, Generation: "fixture-generation", Executors: map[string]extension.Executor{"fixture": executor},
		Container: func(_ context.Context, state runtime.AttemptState, _ extension.ResourceBroker, _ map[string]string, pin func(extension.ContainerPin) error) (runtime.ContainerBinding, error) {
			r.execution = state.ExecutionID
			r.machine.labels = r.labels()
			owner := extension.ResourceOwner{ScopeID: state.ScopeID, WorkID: state.WorkID, ExecutionID: state.ExecutionID}
			git := r.resources.providers.all()["git"]
			b := extension.BindContainer(extension.ContainerBinding{Provider: machine, Name: "pool", Owner: owner, Host: r.containerHost(), Segment: 1,
				Config:  domain.Payload{Schema: extension.ContainerConfigSchema, Data: json.RawMessage(`{"image":"img@sha256:` + strings.Repeat("0", 64) + `","write":["{workspace}"]}`)},
				RunRoot: runs, Records: filepath.Join(r.o.StateDir, "records"), Now: f.Clock.Now,
				Pin: func(c extension.ContainerPin) error {
					if cut.pinning {
						cancel()
					}
					return pin(c)
				},
				AtSite: func(site extension.Site) extension.ResourceBroker {
					r.served(t)
					return extension.BindResourcesAt(git, owner, config, nil, site)
				}})
			return runtime.ContainerBinding{Broker: b, Resources: b.Resources(extension.BindResources(git, owner, config))}, nil
		}})
	r.serve(t, s, machine)
	runs = filepath.Join(r.o.StateDir, "runs")
	executor.OnRun = func(ctx context.Context, req extension.RunRequest) (extension.RunHandle, error) {
		ws, err := req.Context.Resources.Acquire(ctx, extension.ResourceRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if cut.edited {
			if err := os.WriteFile(filepath.Join(ws.Dir, "edit.txt"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		r.machine.looks = 0
		if cut.cloned {
			cancel()
		}
		if cut.noLaunch {
			return nil, errors.New("gave up")
		}
		run := filepath.Join(runs, "one")
		if err := os.MkdirAll(run, 0o700); err != nil {
			t.Fatal(err)
		}
		_, err = req.Context.Container.Launch(ctx, extension.SandboxNeeds{Write: []string{ws.Dir}}, extension.SandboxLaunch{Argv: []string{"agent"}, Dir: ws.Dir, RunDir: run})
		if err == nil {
			t.Fatal("launched, want it cut off")
		}
		return nil, err
	}
	if _, err := s.Start(ctx, "work/remote"); err == nil {
		t.Fatal("the attempt started, want it cut off")
	}
	if machine.created == (cut.noLaunch || cut.createErr != nil) {
		t.Fatalf("container created: %v", machine.created)
	}
	return r
}

// A run cut off while it launches has its clone looked at before the machine
// goes, wherever the launch had got to, though no container was pinned: a
// clean clone isn't said to be lost, and one that holds something is (#1940).
func TestCloneOfACutLaunchIsChecked(t *testing.T) {
	for name, cut := range map[string]cutLaunch{
		"cancelled before the container is created, and the executor gives up": {cloned: true, noLaunch: true},
		"cancelled before the container is created, and the launch goes on":    {cloned: true},
		"cancelled as the container is pinned":                                 {pinning: true},
		"the container can't be created":                                       {createErr: errors.New("no image")},
	} {
		for _, edited := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				cut.edited = edited
				r := newCutLaunch(t, cut)
				if r.machine.removing || r.machine.looks != 0 {
					t.Fatalf("the launch removed the machine (%v), or looked at the clone %d times itself", r.machine.removing, r.machine.looks)
				}
				r.machine.refusals = 1 // The first look fails, so the machine waits for another.
				r.pass()
				if r.machine.removing || !strings.Contains(r.logged.String(), "keeping the machine to try again") {
					t.Fatalf("removed %v after a look that failed:\n%s", r.machine.removing, r.logged)
				}
				for range 3 {
					r.pass()
				}
				if !r.machine.gone {
					t.Fatalf("the machine was never removed:\n%s", r.logged)
				}
				lost := r.losses(t)
				switch {
				case !edited && (len(lost) != 0 || strings.Contains(r.logged.String(), "work was lost")):
					t.Fatalf("a clean clone is said to be lost: %+v\n%s", lost, r.logged)
				case edited && (len(lost) != 1 || lost[0].Reason != extension.LossUncommitted):
					t.Fatalf("losses %+v, want the uncommitted edit", lost)
				}
			})
		}
	}
}
