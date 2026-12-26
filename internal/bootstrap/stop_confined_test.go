package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
)

// runningContainer is a container provider with one container, running until
// it is stopped.
type runningContainer struct {
	extension.ContainerProvider
	mu      sync.Mutex
	stopped int
}

func (p *runningContainer) Inspect(_ context.Context, ref extension.ContainerRef) (extension.ContainerState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return extension.ContainerState{Ref: ref, Daemon: "pool", Running: p.stopped == 0}, nil
}

func (p *runningContainer) Stop(ctx context.Context, _ extension.ContainerRef, _ time.Duration) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped++
	return ctx.Err()
}

func (p *runningContainer) stops() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopped
}

// inContainer is an attempt running in the provider's container, and the
// daemon that launched it.
type inContainer struct {
	d        *daemon
	c        *components
	p        *runningContainer
	executor *stoppingExecutor
	first    runtime.Attempt
	// other is another daemon's scheduler on the same state.
	other *runtime.Scheduler
	clock func(time.Duration)
	lease time.Duration
}

func newInContainer(t *testing.T, executors func(*stoppingExecutor) extension.Executor) *inContainer {
	t.Helper()
	ctx := context.Background()
	f, base := runtimetest.SchedulerFixture(t, runtimetest.Store(t, "direct"), runtimetest.Options(runtimetest.HandlerFunc(runtimetest.Decision), "queue"))
	r := &inContainer{p: &runningContainer{}, executor: &stoppingExecutor{Executor: base}, lease: time.Minute, clock: func(by time.Duration) { f.Clock.Advance(by) }}
	base.OnRun = func(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		_, err := r.Context.Container.Launch(ctx, extension.SandboxNeeds{}, extension.SandboxLaunch{Argv: []string{"x"}})
		return &runtimetest.Handle{}, err
	}
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "contained"}
	runtimetest.RequireAccept(t, f, "trigger/contained", &key)
	runtimetest.RequireRoute(t, f.Driver, "trigger/contained")
	pool := &onePool{}
	scheduler := func(owner string) *runtime.Scheduler {
		return runtimetest.NewScheduler(t, f, runtime.SchedulerOptions{Owner: owner, LeaseDuration: r.lease, Generation: "fixture-generation",
			Executors: map[string]extension.Executor{"fixture": executors(r.executor)}, Container: pool.bind})
	}
	s := scheduler("daemon")
	r.other = scheduler("successor")
	r.d = &daemon{o: Options{StateDir: t.TempDir(), LeaseDuration: r.lease}, coord: f.Store, now: f.Clock.Now, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		reported: map[string]string{}, reportedAt: map[string]time.Time{}, inflight: map[attemptKey]domain.LeaseRef{}, ctx: ctx, nudge: make(chan struct{}, 1),
		external: externalState{executors: map[string]extension.Executor{"fixture": executors(r.executor)}}}
	endpoints, err := management.NewEndpoints(nil, r.d.o.StateDir, "", func(domain.ID) http.Handler { return http.NotFoundHandler() })
	if err != nil {
		t.Fatal(err)
	}
	r.d.endpoints = endpoints
	r.d.containers.providers.set(map[string]extension.ContainerProvider{"pool": r.p})
	r.c = &components{scheduler: s}
	r.d.current.Store(r.c)
	if r.first, err = s.Claim(ctx, "work/contained"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Launch(ctx, r.first); err != nil {
		t.Fatal(err)
	}
	state, err := s.InspectAttempt(ctx, r.first.Lease.ExecutionID)
	if err != nil || state.ContainerPin() == nil {
		t.Fatalf("attempt %+v (%v), want one pinned to a container", state, err)
	}
	return r
}

// noStop is an executor with no way to prove a stop.
type noStop struct{ extension.Executor }

// TestStopEndsTheContainerUnproven: when an operator cancels a run whose
// executor can't show its process stopped, whether it refuses, hangs or has no
// way to, the host stops the container itself. The attempt is still reported
// as unverified and holds its Work, since the executor's part isn't known. The
// control is an executor that shows it, whose attempt is released.
func TestStopEndsTheContainerUnproven(t *testing.T) {
	same := func(e *stoppingExecutor) extension.Executor { return e }
	for _, c := range []struct {
		name, code string
		refuse     bool
		executor   func(*stoppingExecutor) extension.Executor
	}{
		{"the executor refuses", "stop_unverified", true, same},
		{"the executor hangs", "stop_unverified", false, func(e *stoppingExecutor) extension.Executor {
			return &blockingStopper{Executor: e.Executor, release: make(chan struct{})}
		}},
		{"the executor can't prove a stop", "executor_cannot_prove_stop", false, func(e *stoppingExecutor) extension.Executor { return noStop{e.Executor} }},
		{"control: the executor proves it", "", false, same},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newInContainer(t, c.executor)
			r.executor.refuse = c.refuse
			if err := r.c.scheduler.Cancel(context.Background(), "work/contained"); err != nil {
				t.Fatal(err)
			}
			// A stop that hangs uses up the time it was given.
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			if c.code == "" {
				ctx = context.Background()
			}
			id := r.first.Lease.ExecutionID
			r.d.confirmStopped(ctx, r.c, id, r.first.Lease.Epoch)
			if n := r.p.stops(); n != 1 {
				t.Fatalf("the container was stopped %d times, want once", n)
			}
			if code := r.d.reportedCode("stop", string(id)); code != c.code {
				t.Fatalf("stop diagnostic %q, want %q", code, c.code)
			}
			if state, err := r.c.scheduler.InspectAttempt(context.Background(), id); err != nil || state.Excluded != (c.code == "") {
				t.Fatalf("excluded %v (%v), want it only once the executor's part is proven", state.Excluded, err)
			}
		})
	}
}

// TestStopLeavesASuccessorsContainer: once another daemon has adopted the
// attempt, the one it superseded leaves the container alone, whichever epoch
// it asks about and whatever its executor answers. The control is the
// successor's own stop, which ends it.
func TestStopLeavesASuccessorsContainer(t *testing.T) {
	for _, refuse := range []bool{true, false} {
		ctx := context.Background()
		r := newInContainer(t, func(e *stoppingExecutor) extension.Executor { return e })
		r.executor.refuse = refuse
		r.clock(2 * r.lease)
		timers, err := runtime.NewTimers(r.d.coord, r.d.now, runtime.TimerOptions{})
		if err != nil {
			t.Fatal(err)
		}
		poll, err := r.other.PollClaims(ctx, timers, passLimit)
		if err != nil || len(poll.Recovered) != 1 {
			t.Fatalf("the successor recovered %+v (%v), want the attempt", poll.Recovered, err)
		}
		id := r.first.Lease.ExecutionID
		state, err := r.other.InspectAttempt(ctx, id)
		if err != nil || state.Epoch <= r.first.Lease.Epoch || state.ContainerPin() == nil {
			t.Fatalf("attempt %+v (%v), want it held at a later epoch in the same container", state, err)
		}
		for _, epoch := range []uint64{r.first.Lease.Epoch, 0} {
			r.d.confirmStopped(ctx, r.c, id, epoch)
			if n := r.p.stops(); n != 0 {
				t.Fatalf("refuse %v, epoch %d: the superseded daemon stopped the successor's container", refuse, epoch)
			}
		}
		if err := r.other.Cancel(ctx, "work/contained"); err != nil {
			t.Fatal(err)
		}
		r.d.confirmStopped(ctx, &components{scheduler: r.other}, id, state.Epoch)
		if n := r.p.stops(); n != 1 {
			t.Fatalf("refuse %v: the successor's own stop reached the container %d times, want once", refuse, n)
		}
	}
}

// jail is a sandbox provider that runs a launch as it is, and says whether a
// process is one of its own.
type jail struct{ refuse error }

func (*jail) Plan(_ context.Context, _ extension.ResourceOwner, _ extension.SandboxPolicy, _ extension.SandboxNeeds, l extension.SandboxLaunch) (extension.SandboxPlan, error) {
	return extension.SandboxPlan{Argv: l.Argv, Env: l.Env, Signals: extension.SandboxTerm, Data: domain.Payload{Schema: "jail.v1", Data: json.RawMessage(`{}`)}}, nil
}
func (p *jail) Adopt(context.Context, extension.SandboxPlan, int, int) error { return p.refuse }

// TestStopEndsTheSandbox: the daemon finds the sandbox it bound for an attempt
// again, by the binding's provider and its own records, and stops it without
// the executor. One its provider can't prove is left running, and said to be.
func TestStopEndsTheSandbox(t *testing.T) {
	ctx := context.Background()
	root, _ := filepath.EvalSymlinks(t.TempDir())
	state, path := filepath.Join(root, "state"), filepath.Join(root, "config.json")
	run, workspace := filepath.Join(state, "executors", "jailed", "runs", "k", "n"), filepath.Join(root, "ws")
	for _, dir := range []string{run, workspace} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, []byte(`{"version":1,"settings":{},"connections":[],"scopes":[{"id":"eng","name":"eng","bindings":[{"name":"b","executor":"jailed","sandbox":{"provider":"jail","config":{}}}]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(ctx, filepath.Join(state, "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	configs, err := management.OpenConfig(ctx, store, time.Now, config.Registry{Executors: map[string]extension.Executor{"jailed": &stoppingExecutor{Executor: &runtimetest.Executor{Caps: domain.Capabilities{Sandbox: true}}}},
		Sandboxes: map[string]func(json.RawMessage) error{"jail": nil}}, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	endpoints, err := management.NewEndpoints(nil, state, "", func(domain.ID) http.Handler { return http.NotFoundHandler() })
	if err != nil {
		t.Fatal(err)
	}
	p := &jail{}
	d := &daemon{o: Options{StateDir: state, ConfigPath: path}, coord: store, configs: configs, endpoints: endpoints, now: time.Now, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	d.sandboxes.providers.set(map[string]extension.SandboxProvider{"jail": p})

	// The attempt launches in its sandbox, as an executor's wrapper does it.
	attempt := runtime.AttemptState{WorkID: "w", ScopeID: "eng", ExecutionID: "x", Executor: "jailed", Binding: domain.Binding{Name: "b"}, Capabilities: domain.Capabilities{Sandbox: true}}
	hosted := attempt
	hosted.Segments = []runtime.Segment{{}}
	d.hosted.add(hosted)
	broker, _, err := d.bindSandbox(ctx, attempt, nil, func(plan extension.SandboxPlan) error {
		attempt.Segments = []runtime.Segment{{Sandbox: &runtime.SegmentSandbox{Digest: plan.Digest}}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := extension.WrapLaunch(ctx, broker, extension.SandboxNeeds{}, extension.SandboxLaunch{Argv: []string{"/bin/sleep", "60"}, Dir: workspace, Env: []string{"PATH=/usr/bin:/bin"}, RunDir: run})
	if err != nil {
		t.Fatal(err)
	}
	// The daemon knows what to stop without the store, should it be superseded.
	if pin := d.hosted.all()[0].SandboxPin(); pin == nil || pin.Digest != plan.Digest {
		t.Fatalf("the run it hosts is pinned to %+v, want the plan %s", pin, plan.Digest)
	}
	cmd := exec.Command("/bin/sh", append([]string{"-c", `"$@"; :`, "wrapper"}, plan.Argv...)...)
	cmd.Dir, cmd.Env, cmd.SysProcAttr = workspace, plan.Env, &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() { _ = cmd.Wait(); close(ended) }()
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); <-ended })
	for until := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if found, _ := filepath.Glob(filepath.Join(d.sandboxRecords("x"), "*", "root")); len(found) == 1 {
			break
		}
		if time.Now().After(until) {
			t.Fatal("the sandbox never started")
		}
	}

	p.refuse = errors.New("not one of the jail's")
	if err := d.stopConfined(ctx, attempt); !errors.Is(err, p.refuse) {
		t.Fatalf("a sandbox its provider can't prove: %v", err)
	}
	select {
	case <-ended:
		t.Fatal("a process nothing proved was the sandbox was stopped")
	default:
	}
	p.refuse = nil
	if err := d.stopConfined(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	<-ended
}
