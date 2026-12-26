package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// TestSupersededDaemonStopsItsRuns (#1356): a daemon that another instance has
// taken over from stops the run it was observing, at the epoch it held, with
// no use of the store, and says so. The controls: the shutdown alone stops
// nothing, since the next daemon adopts the run, and a run that had finished
// isn't stopped.
func TestSupersededDaemonStopsItsRuns(t *testing.T) {
	executor := &stoppingExecutor{}
	d, f, base := startFixture(t, runtimetest.Store(t, "direct"), func(o *runtime.SchedulerOptions) {
		executor.Executor = o.Executors["fixture"].(*runtimetest.Executor)
		o.Executors = map[string]extension.Executor{"fixture": executor}
		o.GlobalLimit = 2
	})
	var log bytes.Buffer
	d.log = slog.New(slog.NewTextHandler(&log, nil))
	d.external.executors = map[string]extension.Executor{"fixture": executor}
	ctx, cancel := context.WithCancel(d.ctx)
	defer cancel()
	d.ctx = ctx
	observed := make(chan struct{}, 1)
	base.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		if r.Work.ID == "work/finishes" {
			return &runtimetest.Handle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}}, nil
		}
		return &runtimetest.Handle{WaitFn: func(ctx context.Context) (extension.Result, error) {
			observed <- struct{}{}
			<-ctx.Done()
			return extension.Result{}, ctx.Err()
		}}, nil
	}
	start := func(name string) runtime.Attempt {
		t.Helper()
		id := arrive(t, f, name)
		a, err := d.current.Load().scheduler.Claim(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		d.attend(d.current.Load(), a, id, "")
		return a
	}
	start("finishes")
	d.wg.Wait()
	running := start("runs")
	<-observed

	cancel()
	d.wg.Wait()
	if got := executor.stopped(); len(got) != 0 {
		t.Fatalf("the shutdown stopped runs at epochs %v, want them left for adoption", got)
	}
	// The state is the successor's: anything that asked the store would panic.
	d.coord = nil
	d.current.Store(nil)
	d.stopHosted()
	if got := executor.stopped(); !slices.Equal(got, []uint64{running.Lease.Epoch}) {
		t.Fatalf("stops at epochs %v, want only the running attempt's, %d", got, running.Lease.Epoch)
	}
	if want := "execution=" + string(running.Lease.ExecutionID); strings.Count(log.String(), "stopped a run on this host") != 1 || !strings.Contains(log.String(), want) {
		t.Fatalf("the log names no stopped run %s:\n%s", want, log.String())
	}
}

// reattachable is a container provider whose runs outlive their wrapper.
type reattachable struct{ *runningContainer }

func (reattachable) Reattach(context.Context, extension.ContainerRef, extension.ContainerReattach) (extension.ContainerCreated, error) {
	return extension.ContainerCreated{}, errors.New("not in this test")
}

// TestSupersededDaemonStopsWhatHoldsARun: a run in a container on this host
// goes with it, even when its executor can't show that it stopped, which is
// then logged as an error. One in a container the successor can reattach to is
// touched by neither its executor nor its provider.
func TestSupersededDaemonStopsWhatHoldsARun(t *testing.T) {
	stops := func(e *stoppingExecutor) extension.Executor { return e }
	for _, c := range []struct {
		name              string
		reattaches        bool
		refuse, noProcess bool
		executor          func(*stoppingExecutor) extension.Executor
		pinned            bool
		inExecutor        int
		inProvider        int
		says              string
	}{
		{name: "in a container", pinned: true, executor: stops, inExecutor: 1, inProvider: 1, says: "stopped a run on this host"},
		{name: "in a container, its executor refusing", pinned: true, refuse: true, executor: stops, inExecutor: 1, inProvider: 1, says: "could not show that a run on this host stopped"},
		{name: "in a container the successor can reattach to", pinned: true, reattaches: true, executor: stops, says: "left a run off this host"},
		{name: "not yet in its container", reattaches: true, executor: stops, inExecutor: 1, says: "stopped a run on this host"},
		{name: "an executor that can't stop", executor: func(e *stoppingExecutor) extension.Executor { return noStop{e.Executor} }, says: "could not show that a run on this host stopped"},
		{name: "an executor with no process and no stop", noProcess: true, executor: func(e *stoppingExecutor) extension.Executor { return noStop{e.Executor} }, says: "stopped a run on this host"},
	} {
		t.Run(c.name, func(t *testing.T) {
			state := t.TempDir()
			endpoints, err := management.NewEndpoints(nil, state, "", func(domain.ID) http.Handler { return http.NotFoundHandler() })
			if err != nil {
				t.Fatal(err)
			}
			var log bytes.Buffer
			executor, container := &stoppingExecutor{Executor: &runtimetest.Executor{}, refuse: c.refuse}, &runningContainer{}
			d := &daemon{o: Options{StateDir: state}, endpoints: endpoints, log: slog.New(slog.NewTextHandler(&log, nil)),
				external: externalState{executors: map[string]extension.Executor{"fixture": c.executor(executor)}}}
			var provider extension.ContainerProvider = container
			if c.reattaches {
				provider = reattachable{container}
			}
			d.containers.providers.set(map[string]extension.ContainerProvider{"pool": provider})
			d.hosted.add(runtime.AttemptState{ExecutionID: "x", WorkID: "w", Executor: "fixture", Epoch: 3, Capabilities: domain.Capabilities{NoProcess: c.noProcess}, Segments: []runtime.Segment{{}}})
			if c.pinned {
				d.hosted.confined("x", func(g *runtime.Segment) {
					g.Container = &extension.ContainerPin{Provider: "pool", Daemon: "pool", ID: "c"}
				})
			}
			d.stopHosted()
			if got := len(executor.stopped()); got != c.inExecutor {
				t.Errorf("the executor was asked to stop it %d times, want %d", got, c.inExecutor)
			}
			if got := container.stops(); got != c.inProvider {
				t.Errorf("the container was stopped %d times, want %d", got, c.inProvider)
			}
			if !strings.Contains(log.String(), c.says) || strings.Count(log.String(), "\n") != 1 {
				t.Errorf("log %q, want one line saying %q", log.String(), c.says)
			}
		})
	}
}

// TestSupersededDaemonKeepsARunItsSuccessorWroteOff (#1356): a successor
// confirms the stop of a run it finds nothing of on its own host. A pass of the
// old daemon that reads that record before the daemon has learned it was
// superseded lets go of nothing: the run keeps its toolbelt directory, and is
// stopped. The control: the same record, written while the daemon still held
// the state, is let go of.
func TestSupersededDaemonKeepsARunItsSuccessorWroteOff(t *testing.T) {
	for _, superseded := range []bool{true, false} {
		t.Run(fmt.Sprintf("superseded=%v", superseded), func(t *testing.T) {
			ctx := context.Background()
			_, path := sharedState(t)
			open := func() *sqlite.Store {
				t.Helper()
				db, err := sqlite.Open(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				return db
			}
			// Its lease lapses at once, as a paused holder's has.
			held, err := holdInstance(ctx, open(), "old", time.Nanosecond, nil)
			if err != nil {
				t.Fatal(err)
			}
			var lost error
			held.(*heldDatabase).onLost(func(err error) { lost = err })

			executor := &stoppingExecutor{}
			var options runtime.SchedulerOptions
			d, f, base := startFixture(t, held, func(o *runtime.SchedulerOptions) {
				executor.Executor = o.Executors["fixture"].(*runtimetest.Executor)
				o.Executors = map[string]extension.Executor{"fixture": executor}
				options = *o
			})
			d.external.executors = map[string]extension.Executor{"fixture": executor}
			var stop context.CancelFunc
			d.ctx, stop = context.WithCancel(d.ctx)
			defer stop()
			if d.endpoints, err = management.NewEndpoints(nil, shortDir(t), "", func(domain.ID) http.Handler { return http.NotFoundHandler() }); err != nil {
				t.Fatal(err)
			}
			d.git = management.NewGitTransport(nil, nil)
			observed := make(chan struct{}, 1)
			base.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
				if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
					return nil, err
				}
				return &runtimetest.Handle{WaitFn: func(ctx context.Context) (extension.Result, error) {
					observed <- struct{}{}
					<-ctx.Done()
					return extension.Result{}, ctx.Err()
				}}, nil
			}
			work := arrive(t, f, "runs")
			a, err := d.current.Load().scheduler.Claim(ctx, work)
			if err != nil {
				t.Fatal(err)
			}
			id := a.Lease.ExecutionID
			d.attend(d.current.Load(), a, work, "")
			<-observed
			if _, _, err = d.endpoints.Serve(ctx, id, "token"); err != nil {
				t.Fatal(err)
			}

			// The attempt ends, and its stop is confirmed.
			writer, epoch := d.current.Load().scheduler, a.Lease.Epoch
			if superseded {
				db := open()
				ref, err := db.AcquireInstance(ctx, "successor", time.Hour)
				if err != nil {
					t.Fatal(err)
				}
				options.Owner = "successor"
				options.Executors = map[string]extension.Executor{"fixture": &runtimetest.Executor{Caps: base.Caps, NotAdoptable: true}}
				store := storage.Holding(db, ref)
				if writer, err = runtime.NewScheduler(store, d.now, d.current.Load().router, options); err != nil {
					t.Fatal(err)
				}
				timers, err := runtime.NewTimers(store, d.now, runtime.TimerOptions{})
				if err != nil {
					t.Fatal(err)
				}
				poll, err := writer.PollClaims(ctx, timers, passLimit)
				if err != nil || len(poll.Recovered) != 1 {
					t.Fatalf("the successor recovered %+v (%v), want the attempt", poll.Recovered, err)
				}
				if _, err = writer.Launch(ctx, poll.Recovered[0]); !errors.Is(err, extension.ErrNotAdoptable) {
					t.Fatalf("the successor's recovery: %v, want it not adoptable", err)
				}
				epoch = poll.Recovered[0].Lease.Epoch
			} else if err = writer.Cancel(ctx, work); err != nil {
				t.Fatal(err)
			}
			if err = writer.ConfirmStopped(ctx, id, epoch); err != nil {
				t.Fatal(err)
			}

			d.reconcileEndpoints(ctx)
			_, gone := os.Stat(d.endpoints.Dir(id))
			// The daemon stops, and every attendance ends.
			stop()
			d.wg.Wait()
			d.stopHosted()
			if superseded {
				if !errors.Is(lost, storage.ErrInstanceFenced) {
					t.Errorf("the pass didn't tell the daemon it was superseded: %v", lost)
				}
				if gone != nil {
					t.Errorf("the run's toolbelt directory went: %v", gone)
				}
				if got := executor.stopped(); !slices.Equal(got, []uint64{a.Lease.Epoch}) {
					t.Errorf("stops at epochs %v, want the run's, %d", got, a.Lease.Epoch)
				}
				return
			}
			if lost != nil || !errors.Is(gone, os.ErrNotExist) || len(executor.stopped()) != 0 {
				t.Errorf("lost %v, directory %v, stops %v: want the run let go of", lost, gone, executor.stopped())
			}
		})
	}
}

// TestHostedRunsAreForgottenOnceOver: an attempt is kept until its own epoch's
// run ends or nothing of it holds a process, and an epoch it has moved on from
// changes nothing.
func TestHostedRunsAreForgottenOnceOver(t *testing.T) {
	var h hostedRuns
	epochs := func() []uint64 {
		var out []uint64
		for _, state := range h.all() {
			out = append(out, state.Epoch)
		}
		return out
	}
	at := func(epoch uint64) runtime.AttemptState {
		return runtime.AttemptState{ExecutionID: "x", Epoch: epoch}
	}
	h.add(at(2))
	h.add(at(1))
	h.ended("x", 1)
	if got := epochs(); !slices.Equal(got, []uint64{2}) {
		t.Fatalf("after an earlier epoch's end: %v, want the attempt at 2", got)
	}
	holding := func(held bool, err error) func([]domain.ID) (map[domain.ID]bool, error) {
		return func([]domain.ID) (map[domain.ID]bool, error) { return map[domain.ID]bool{"x": held}, err }
	}
	failed := errors.New("no answer")
	if err := h.Reconcile(holding(false, failed)); !errors.Is(err, failed) || len(epochs()) != 1 {
		t.Fatalf("after a failed look: %v, %v", epochs(), err)
	}
	if err := h.Reconcile(holding(true, nil)); err != nil || len(epochs()) != 1 {
		t.Fatalf("while it holds a process: %v, %v", epochs(), err)
	}
	if err := h.Reconcile(holding(false, nil)); err != nil || len(epochs()) != 0 {
		t.Fatalf("once it holds none: %v, %v", epochs(), err)
	}
	h.add(at(3))
	h.ended("x", 3)
	if got := epochs(); len(got) != 0 {
		t.Fatalf("after its run ended: %v", got)
	}
}
