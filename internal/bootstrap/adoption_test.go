package bootstrap

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
)

// adoptingDaemon is a daemon restarted over a run that is still going, whose
// secrets can't be resolved while down is set.
type adoptingDaemon struct {
	*daemon
	c        *components
	f        conformance.RuntimeFixture
	executor *stoppingExecutor
	run      domain.LeaseRef
	down     atomic.Bool
	asked    chan struct{}
}

// lease is the scheduler's, which paces the tries; renew is how long the host
// takes the lease to be, which paces its renewals.
func newAdoptingDaemon(t *testing.T, ctx context.Context, lease, renew time.Duration) *adoptingDaemon {
	t.Helper()
	f, base := runtimetest.SchedulerFixture(t, runtimetest.Store(t, "direct"), runtimetest.Options(runtimetest.HandlerFunc(runtimetest.Decision), "queue"))
	x := &adoptingDaemon{f: f, executor: &stoppingExecutor{Executor: base}, asked: make(chan struct{}, 100)}
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "kept"}
	runtimetest.RequireAccept(t, f, "trigger/kept", &key)
	runtimetest.RequireRoute(t, f.Driver, "trigger/kept")
	executors := map[string]extension.Executor{"fixture": x.executor}
	s := runtimetest.NewScheduler(t, f, runtime.SchedulerOptions{Owner: "daemon", LeaseDuration: lease, Generation: "fixture-generation", Executors: executors,
		Secrets: func(context.Context, runtime.AttemptState) (map[string]string, error) {
			x.asked <- struct{}{}
			if x.down.Load() {
				return nil, errors.New("the provider timed out")
			}
			return nil, nil
		}})
	a, err := s.Start(context.Background(), "work/kept")
	if err != nil {
		t.Fatal(err)
	}
	<-x.asked
	// The daemon before this one released the run as it stopped.
	if err = s.Release(context.Background(), a.Lease); err != nil {
		t.Fatal(err)
	}
	x.run = a.Lease
	timers, err := runtime.NewTimers(f.Store, f.Clock.Now, runtime.TimerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	x.daemon = &daemon{o: Options{LeaseDuration: renew}, coord: f.Store, now: f.Clock.Now, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		reported: map[string]string{}, reportedAt: map[string]time.Time{}, inflight: map[attemptKey]domain.LeaseRef{}, ctx: ctx, nudge: make(chan struct{}, 1),
		external: externalState{executors: executors}}
	x.c = &components{scheduler: s, timers: timers, router: f.Driver.(*runtimetest.SchedulerDriver).Router}
	x.current.Store(x.c)
	x.down.Store(true)
	return x
}

func (x *adoptingDaemon) state(t *testing.T) runtime.AttemptState {
	t.Helper()
	state, err := x.c.scheduler.InspectAttempt(context.Background(), x.run.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// TestRestartKeepsARunItCannotLookUpFor (#1425): a daemon that can't resolve a
// running agent's secret as it restarts says so, gives the run back to
// recovery without stopping it, and adopts the same run once it can.
func TestRestartKeepsARunItCannotLookUpFor(t *testing.T) {
	ctx := context.Background()
	x := newAdoptingDaemon(t, ctx, 12*time.Millisecond, time.Hour)
	for try := 1; try <= 2; try++ {
		x.pollPass(ctx, x.c)
		x.wg.Wait()
		if state := x.state(t); state.Result != nil || state.Adoption == nil || state.Adoption.Tries != try {
			t.Fatalf("try %d: attempt %+v, want it running and still to be adopted", try, state)
		}
		if code := x.reportedCode("poll", string(x.run.ExecutionID)); code != domain.FailureSecret {
			t.Fatalf("diagnostic %q, want what was missing", code)
		}
	}
	x.down.Store(false)
	x.pollPass(ctx, x.c)
	x.wg.Wait()
	if state := x.state(t); state.Result == nil || state.Result.Outcome.Kind != domain.OutcomeCompleted {
		t.Fatalf("attempt %+v, want the run's own result", state)
	}
	if code := x.reportedCode("poll", string(x.run.ExecutionID)); code != "" {
		t.Fatalf("diagnostic %q once adopted, want it cleared", code)
	}
	if runs, recoveries, _, _ := x.executor.Counts(); runs != 1 || recoveries != 1 || len(x.executor.stopped()) != 0 {
		t.Fatalf("%d runs, %d recoveries and stops %v, want one, one and none", runs, recoveries, x.executor.stopped())
	}
}

// TestRestartKeepsARunItsExecutorCannotDecide (#1549): the same daemon, with
// every lookup made and an executor whose container provider doesn't answer.
func TestRestartKeepsARunItsExecutorCannotDecide(t *testing.T) {
	ctx := context.Background()
	x := newAdoptingDaemon(t, ctx, 12*time.Millisecond, time.Hour)
	x.down.Store(false)
	for try := 1; try <= 2; try++ {
		x.executor.OnRecover = func(context.Context, extension.RunRequest, domain.Payload) (extension.RunHandle, error) {
			return nil, errors.Join(extension.ErrAdoptionUnavailable, errors.New("docker is slow"))
		}
		x.pollPass(ctx, x.c)
		x.wg.Wait()
		if state := x.state(t); state.Result != nil || state.Adoption == nil || state.Adoption.Tries != try {
			t.Fatalf("try %d: attempt %+v, want it running and still to be adopted", try, state)
		}
		if code := x.reportedCode("poll", string(x.run.ExecutionID)); code != domain.FailureExecutor {
			t.Fatalf("diagnostic %q, want what was missing", code)
		}
	}
	x.executor.OnRecover = nil
	x.pollPass(ctx, x.c)
	x.wg.Wait()
	if state := x.state(t); state.Result == nil || state.Result.Outcome.Kind != domain.OutcomeCompleted {
		t.Fatalf("attempt %+v, want the run's own result", state)
	}
	if runs, recoveries, _, _ := x.executor.Counts(); runs != 1 || recoveries != 3 || len(x.executor.stopped()) != 0 {
		t.Fatalf("%d runs, %d recoveries and stops %v, want one, three and none", runs, recoveries, x.executor.stopped())
	}
}

// TestARunEndedBeforeItsAdoptionIsStopped: the host's hold on a run it is
// waiting to adopt still ends with the attempt, and the run, which has been
// going all along, is stopped then. A daemon that stops while it waits
// leaves the run going, for the next one.
func TestARunEndedBeforeItsAdoptionIsStopped(t *testing.T) {
	t.Run("cancelled", func(t *testing.T) {
		ctx := context.Background()
		x := newAdoptingDaemon(t, ctx, 24*time.Hour, 3*time.Millisecond)
		x.pollPass(ctx, x.c)
		<-x.asked
		if err := x.c.scheduler.Cancel(ctx, "work/kept"); err != nil {
			t.Fatal(err)
		}
		x.wg.Wait()
		if stops := x.executor.stopped(); len(stops) != 1 || !x.state(t).Excluded {
			t.Fatalf("stops %v, want the one that proves the run gone", stops)
		}
		if code := x.reportedCode("poll", string(x.run.ExecutionID)); code != "" {
			t.Fatalf("diagnostic %q for an attempt that has ended, want it cleared", code)
		}
	})
	t.Run("the daemon stops", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		x := newAdoptingDaemon(t, ctx, 24*time.Hour, time.Hour)
		x.pollPass(ctx, x.c)
		<-x.asked
		cancel()
		x.wg.Wait()
		if stops := x.executor.stopped(); len(stops) != 0 || x.state(t).Result != nil {
			t.Fatalf("stops %v, want the run left going", stops)
		}
		if len(x.leftForNext) != 1 {
			t.Fatalf("leases left for the next daemon %v, want the run's", x.leftForNext)
		}
	})
}
