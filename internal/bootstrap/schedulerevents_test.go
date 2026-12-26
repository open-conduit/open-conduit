package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

var errDaemonStopped = errors.New("the daemon stopped")

// stoppedStore is the store of a daemon that has stopped: nothing commits.
type stoppedStore struct{ storage.Store }

func (stoppedStore) Transact(context.Context, storage.Guard, func(storage.Tx) error) error {
	return errDaemonStopped
}

// schedulerEventRig is a daemon whose Work each waits for one of the
// scheduler's own Events (#1165).
type schedulerEventRig struct {
	d        *daemon
	f        conformance.RuntimeFixture
	executor *runtimetest.Executor
	works    []domain.ID
	attempts map[domain.ID]domain.ID
}

// schedulerEventCase is one of the four Events: how Work comes to wait for
// it, how it is accepted without being applied, and whether it was applied.
type schedulerEventCase struct {
	name, event string
	options     func(*runtime.SchedulerOptions)
	prepare     func(*testing.T, *schedulerEventRig, domain.ID)
	accept      func(*testing.T, *schedulerEventRig)
	applied     func(*testing.T, *schedulerEventRig, domain.ID) bool
}

func (r *schedulerEventRig) scheduler() *runtime.Scheduler { return r.d.current.Load().scheduler }

func (r *schedulerEventRig) start(t *testing.T, work domain.ID) runtime.Attempt {
	t.Helper()
	a, err := r.scheduler().Start(context.Background(), work)
	if err != nil {
		t.Fatalf("start %s: %v", work, err)
	}
	r.attempts[work] = a.Lease.ExecutionID
	return a
}

func (r *schedulerEventRig) fail(t *testing.T, work domain.ID, permanent bool) {
	t.Helper()
	a := r.start(t, work)
	if err := r.scheduler().Complete(context.Background(), a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed}, Permanent: permanent}); err != nil {
		t.Fatal(err)
	}
	if err := r.scheduler().ConfirmStopped(context.Background(), a.Lease.ExecutionID, a.Lease.Epoch); err != nil {
		t.Fatal(err)
	}
}

// fire accepts every due Timer's Event and stops there.
func (r *schedulerEventRig) fire(t *testing.T) {
	t.Helper()
	r.f.Clock.Advance(10 * time.Minute)
	fired, err := r.d.current.Load().timers.Due(context.Background(), passLimit)
	if err != nil || len(fired) != len(r.works) {
		t.Fatalf("fired %d timers (%v), want %d", len(fired), err, len(r.works))
	}
}

func (r *schedulerEventRig) retried(t *testing.T, work domain.ID) bool {
	t.Helper()
	state, err := r.scheduler().RetryStatus(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	return !state.Blocked
}

func (r *schedulerEventRig) read(t *testing.T, fn func(storage.Tx) error) {
	t.Helper()
	if err := storage.View(context.Background(), r.f.Store, r.f.Clock.Now(), fn); err != nil {
		t.Fatal(err)
	}
}

// retryWork asks for work's retry as an operator does, on a control whose
// scheduler runs on store.
func (r *schedulerEventRig) retryWork(t *testing.T, work domain.ID, store storage.Store) (domain.ID, error) {
	t.Helper()
	driver := r.f.Driver.(*runtimetest.SchedulerDriver)
	s, err := runtime.NewScheduler(store, r.f.Clock.Now, driver.Router, driver.Options)
	if err != nil {
		t.Fatal(err)
	}
	c, err := runtime.NewControl(r.f.Store, r.f.Clock.Now, driver.Router, s, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	var w domain.Work
	r.read(t, func(tx storage.Tx) error { var e error; w, e = tx.Work(work); return e })
	return c.RetryWork(context.Background(), work, w.Revision, "again", "again/"+string(work))
}

var schedulerEventCases = []schedulerEventCase{
	{
		name: "retry", event: "core.retry.due",
		prepare: func(t *testing.T, r *schedulerEventRig, w domain.ID) { r.fail(t, w, false) },
		accept:  func(t *testing.T, r *schedulerEventRig) { r.fire(t) },
		applied: func(t *testing.T, r *schedulerEventRig, w domain.ID) bool { return r.retried(t, w) },
	},
	{
		name: "capacity", event: "core.capacity.due",
		prepare: func(t *testing.T, r *schedulerEventRig, w domain.ID) {
			r.executor.Mu.Lock()
			r.executor.OnRun = func(context.Context, extension.RunRequest) (extension.RunHandle, error) {
				return nil, &extension.NoCapacityError{Reason: "full", Executor: true}
			}
			r.executor.Mu.Unlock()
			if _, err := r.scheduler().Start(context.Background(), w); !errors.Is(err, runtime.ErrExecutorCapacity) {
				t.Fatalf("start on a full executor: %v", err)
			}
			r.executor.Mu.Lock()
			r.executor.OnRun = nil
			r.executor.Mu.Unlock()
		},
		accept: func(t *testing.T, r *schedulerEventRig) { r.fire(t) },
		applied: func(t *testing.T, r *schedulerEventRig, w domain.ID) (free bool) {
			r.read(t, func(tx storage.Tx) error {
				_, held, err := runtime.HoldInTx(tx, w)
				free = !held
				return err
			})
			return free
		},
	},
	{
		name: "deadline", event: domain.TypeExecutionTimeout,
		// The lease outlives the deadline, so only the deadline ends the turn.
		options: func(o *runtime.SchedulerOptions) { o.Timeout, o.LeaseDuration = 30*time.Second, time.Hour },
		prepare: func(t *testing.T, r *schedulerEventRig, w domain.ID) { r.start(t, w) },
		accept:  func(t *testing.T, r *schedulerEventRig) { r.fire(t) },
		applied: func(t *testing.T, r *schedulerEventRig, w domain.ID) (ended bool) {
			r.read(t, func(tx storage.Tx) error {
				x, err := tx.Execution(r.attempts[w])
				ended = x.State == domain.ExecutionFailed
				return err
			})
			return ended
		},
	},
	{
		name: "manual retry", event: "core.manual.retry",
		prepare: func(t *testing.T, r *schedulerEventRig, w domain.ID) { r.fail(t, w, true) },
		accept: func(t *testing.T, r *schedulerEventRig) {
			for _, w := range r.works {
				if _, err := r.retryWork(t, w, stoppedStore{r.f.Store}); !errors.Is(err, errDaemonStopped) {
					t.Fatalf("retry on a daemon that stops: %v", err)
				}
			}
		},
		applied: func(t *testing.T, r *schedulerEventRig, w domain.ID) bool { return r.retried(t, w) },
	},
}

func newSchedulerEventRig(t *testing.T, store storage.Store, c schedulerEventCase, works int) *schedulerEventRig {
	t.Helper()
	d, f, executor := startFixture(t, store, func(o *runtime.SchedulerOptions) {
		o.GlobalLimit = 100
		if c.options != nil {
			c.options(o)
		}
	})
	r := &schedulerEventRig{d: d, f: f, executor: executor, attempts: map[domain.ID]domain.ID{}}
	for i := range works {
		w := arrive(t, f, fmt.Sprintf("w%02d", i))
		c.prepare(t, r, w)
		r.works = append(r.works, w)
	}
	return r
}

func (r *schedulerEventRig) requireApplied(t *testing.T, c schedulerEventCase, want bool) {
	t.Helper()
	for _, w := range r.works {
		if got := c.applied(t, r, w); got != want {
			t.Fatalf("%s of %s applied: %v, want %v", c.event, w, got, want)
		}
	}
}

// eachSchedulerEvent runs test for each of the four Events on SQLite.
func eachSchedulerEvent(t *testing.T, test func(*testing.T, storage.Store, schedulerEventCase)) {
	for _, c := range schedulerEventCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			test(t, runtimetest.Store(t, "direct"), c)
		})
	}
}

// eachPostgresSchedulerEvent is eachSchedulerEvent on PostgreSQL.
func eachPostgresSchedulerEvent(t *testing.T, test func(*testing.T, storage.Store, schedulerEventCase)) {
	for _, c := range schedulerEventCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			store, err := postgres.Backend.Open(context.Background(), postgresLocation(t))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			test(t, store, c)
		})
	}
}

// survivesARestart: a daemon that stops after accepting a scheduler Event and
// before applying it leaves it for the next, whose loop routes before it
// polls.
func survivesARestart(t *testing.T, store storage.Store, c schedulerEventCase) {
	r := newSchedulerEventRig(t, store, c, 1)
	c.accept(t, r)
	r.requireApplied(t, c, false)
	r.d.routePending(r.d.ctx, r.d.current.Load())
	r.requireApplied(t, c, false)
	r.d.pollPass(r.d.ctx, r.d.current.Load())
	r.requireApplied(t, c, true)
}

func TestSchedulerEventsSurviveARestart(t *testing.T) { eachSchedulerEvent(t, survivesARestart) }

// outageEventCase is an outage's Event, which no earlier release's router took,
// so there is none to repair.
var outageEventCase = schedulerEventCase{
	name: "outage", event: "core.outage.due",
	prepare: func(t *testing.T, r *schedulerEventRig, w domain.ID) {
		a := r.start(t, w)
		if err := r.scheduler().Complete(context.Background(), a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed}, Outage: &extension.Outage{Service: "Anthropic"}}); err != nil {
			t.Fatal(err)
		}
		if err := r.scheduler().ConfirmStopped(context.Background(), a.Lease.ExecutionID, a.Lease.Epoch); err != nil {
			t.Fatal(err)
		}
	},
	accept: func(t *testing.T, r *schedulerEventRig) { r.fire(t) },
	applied: func(t *testing.T, r *schedulerEventRig, w domain.ID) (free bool) {
		r.read(t, func(tx storage.Tx) error {
			_, held, err := runtime.HoldInTx(tx, w)
			free = !held
			return err
		})
		return free
	},
}

func TestOutageEventSurvives(t *testing.T) {
	t.Run("a restart", func(t *testing.T) { survivesARestart(t, runtimetest.Store(t, "direct"), outageEventCase) })
	t.Run("routing", func(t *testing.T) { survivesRouting(t, runtimetest.Store(t, "direct"), outageEventCase) })
}

func TestPostgresSchedulerEventsSurviveARestart(t *testing.T) {
	eachPostgresSchedulerEvent(t, survivesARestart)
}

// survivesRouting: attempts' goroutines route while the loop polls, and the
// scheduler still gets every Event of its own.
func survivesRouting(t *testing.T, store storage.Store, c schedulerEventCase) {
	r := newSchedulerEventRig(t, store, c, 4)
	stop, routing, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			r.d.routePending(r.d.ctx, r.d.current.Load())
			if i == 0 {
				close(routing)
			}
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	defer func() { close(stop); <-done }()
	<-routing
	if c.event == "core.manual.retry" {
		for _, w := range r.works {
			if _, err := r.retryWork(t, w, r.f.Store); err != nil {
				t.Fatal(err)
			}
		}
	} else {
		r.f.Clock.Advance(10 * time.Minute)
	}
	// The second pass takes what lost a revision race in the first.
	for range 2 {
		r.d.pollPass(r.d.ctx, r.d.current.Load())
	}
	r.requireApplied(t, c, true)
}

func TestSchedulerEventsSurviveRouting(t *testing.T) { eachSchedulerEvent(t, survivesRouting) }
func TestPostgresSchedulerEventsSurviveRouting(t *testing.T) {
	eachPostgresSchedulerEvent(t, survivesRouting)
}

// repair runs the startup repair and requires it to arm want Events again,
// each lost as an event.
func (r *schedulerEventRig) repair(t *testing.T, event string, want int) {
	t.Helper()
	repaired, err := r.scheduler().RepairLostEvents(context.Background())
	if err != nil || len(repaired) != want {
		t.Fatalf("repaired %+v (%v), want %d", repaired, err, want)
	}
	for _, e := range repaired {
		if e.Type != event {
			t.Fatalf("repaired %+v, want a %s", e, event)
		}
	}
}

// unrouted is the accepted Event of type event each Work waits for.
func (r *schedulerEventRig) unrouted(t *testing.T, event string) (events []domain.AcceptedEvent) {
	t.Helper()
	r.read(t, func(tx storage.Tx) error {
		var err error
		events, err = tx.UnroutedOfType([]string{event})
		return err
	})
	if len(events) != len(r.works) {
		t.Fatalf("%d unrouted %s, want %d", len(events), event, len(r.works))
	}
	return events
}

// take routes each accepted event as an earlier release's router did: with
// disposition, to its own Work when a route matched it.
func (r *schedulerEventRig) take(t *testing.T, event, disposition string) {
	t.Helper()
	events := r.unrouted(t, event)
	if err := r.f.Store.Transact(context.Background(), storage.Guard{Now: r.f.Clock.Now()}, func(tx storage.Tx) error {
		for _, a := range events {
			var work domain.ID
			if disposition != "unmatched" {
				work = a.Event.WorkID
			}
			if err := tx.MarkRouted(a.Event.ID, work, disposition); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// skip has an operator skip each accepted event.
func (r *schedulerEventRig) skip(t *testing.T, event string) {
	t.Helper()
	driver := r.f.Driver.(*runtimetest.SchedulerDriver)
	c, err := runtime.NewControl(r.f.Store, r.f.Clock.Now, driver.Router, r.scheduler(), runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range r.unrouted(t, event) {
		if _, err := c.SkipEvent(context.Background(), a.Event.ID, "not wanted", "skip/"+string(a.Event.ID)); err != nil {
			t.Fatal(err)
		}
	}
}

// pass is one pass of the daemon's loop, which routes before it polls.
func (r *schedulerEventRig) pass() {
	r.d.routePending(r.d.ctx, r.d.current.Load())
	r.d.pollPass(r.d.ctx, r.d.current.Load())
}

// stuckWorkIsRepaired: Work an earlier release left stuck, its Event routed
// with disposition, recovers at the next start, once.
func stuckWorkIsRepaired(disposition string) func(*testing.T, storage.Store, schedulerEventCase) {
	return func(t *testing.T, store storage.Store, c schedulerEventCase) {
		r := newSchedulerEventRig(t, store, c, 2)
		r.repair(t, c.event, 0) // waiting as it should
		c.accept(t, r)
		r.repair(t, c.event, 0) // accepted, and the next poll's to apply
		r.take(t, c.event, disposition)
		// The control: without the repair no pass applies it.
		r.pass()
		r.requireApplied(t, c, false)

		r.f.Clock.Advance(time.Second)
		r.repair(t, c.event, 2)
		r.repair(t, c.event, 0)
		r.pass()
		r.requireApplied(t, c, true)
		r.repair(t, c.event, 0)
		if c.event == domain.TypeExecutionTimeout {
			return
		}
		for _, w := range r.works {
			r.start(t, w)
		}
	}
}

func TestStuckWorkIsRepaired(t *testing.T) {
	eachSchedulerEvent(t, stuckWorkIsRepaired("unmatched"))
}

func TestPostgresStuckWorkIsRepaired(t *testing.T) {
	eachPostgresSchedulerEvent(t, stuckWorkIsRepaired("unmatched"))
}

// A route that matches everything took the Event, rather than none.
func TestStuckWorkARouteMatchedIsRepaired(t *testing.T) {
	eachSchedulerEvent(t, stuckWorkIsRepaired(extension.DispositionAttach))
}

func TestPostgresStuckWorkARouteMatchedIsRepaired(t *testing.T) {
	eachPostgresSchedulerEvent(t, stuckWorkIsRepaired(extension.DispositionAttach))
}

// skippedEventStaysSkipped: the repair never arms again an Event an operator
// skipped. stuckWorkIsRepaired is its control: routed any other way, the same
// Event is armed again.
func skippedEventStaysSkipped(t *testing.T, store storage.Store, c schedulerEventCase) {
	r := newSchedulerEventRig(t, store, c, 2)
	c.accept(t, r)
	r.skip(t, c.event)
	r.f.Clock.Advance(time.Second)
	r.repair(t, c.event, 0)
	r.pass()
	r.requireApplied(t, c, false)
}

func TestSkippedSchedulerEventStaysSkipped(t *testing.T) {
	eachSchedulerEvent(t, skippedEventStaysSkipped)
}

func TestPostgresSkippedSchedulerEventStaysSkipped(t *testing.T) {
	eachPostgresSchedulerEvent(t, skippedEventStaysSkipped)
}

// skippedRepairStaysSkipped: nor does the repair arm again one it armed
// itself, once an operator has skipped that, though the Event it stood in for
// is still lost.
func skippedRepairStaysSkipped(t *testing.T, store storage.Store, c schedulerEventCase) {
	r := newSchedulerEventRig(t, store, c, 2)
	c.accept(t, r)
	r.take(t, c.event, "unmatched")
	r.f.Clock.Advance(time.Second)
	r.repair(t, c.event, 2)
	r.fire(t)
	armed := c.event
	if armed == "core.manual.retry" {
		armed = "core.retry.due" // what the request asked for
	}
	r.skip(t, armed)
	r.f.Clock.Advance(time.Second)
	r.repair(t, c.event, 0)
	r.pass()
	r.requireApplied(t, c, false)
}

func TestSkippedRepairStaysSkipped(t *testing.T) {
	eachSchedulerEvent(t, skippedRepairStaysSkipped)
}

func TestPostgresSkippedRepairStaysSkipped(t *testing.T) {
	eachPostgresSchedulerEvent(t, skippedRepairStaysSkipped)
}

// TestReplayedRetryFinishesTheRequest: an operator's retry interrupted
// between accepting and applying is finished by the same request again, even
// once routing has been by.
func TestReplayedRetryFinishesTheRequest(t *testing.T) {
	c := schedulerEventCases[3]
	r := newSchedulerEventRig(t, runtimetest.Store(t, "direct"), c, 1)
	c.accept(t, r)
	r.d.routePending(r.d.ctx, r.d.current.Load())
	for range 2 {
		if _, err := r.retryWork(t, r.works[0], r.f.Store); err != nil {
			t.Fatal(err)
		}
	}
	r.requireApplied(t, c, true)
}

// TestAcceptedDeadlineDoesNotHoldBackAResult: a turn that finishes after its
// deadline's Event is accepted and before it is applied keeps its result, and
// the deadline then finds nothing to end.
func TestAcceptedDeadlineDoesNotHoldBackAResult(t *testing.T) {
	c := schedulerEventCases[2]
	r := newSchedulerEventRig(t, runtimetest.Store(t, "direct"), c, 0)
	w := arrive(t, r.f, "late")
	a := r.start(t, w)
	r.works = append(r.works, w)
	c.accept(t, r)
	if err := r.scheduler().Complete(context.Background(), a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}); err != nil {
		t.Fatalf("complete with the deadline accepted: %v", err)
	}
	r.d.pollPass(r.d.ctx, r.d.current.Load())
	r.read(t, func(tx storage.Tx) error {
		work, err := tx.Work(w)
		if err != nil {
			return err
		}
		left, err := tx.UnroutedOfType([]string{c.event})
		if work.State != domain.WorkCompleted || len(left) != 0 {
			t.Fatalf("work is %s with %d deadlines unsettled, want completed with none", work.State, len(left))
		}
		return err
	})
}

// TestManualRetryOvertakenByAnotherIsSettled: an operator's retry applied
// once another retry's attempt is already running has nothing left to ask
// for. It is settled, so it doesn't hold back the Work's later input.
func TestManualRetryOvertakenByAnotherIsSettled(t *testing.T) {
	c := schedulerEventCases[0]
	r := newSchedulerEventRig(t, runtimetest.Store(t, "direct"), c, 1)
	w := r.works[0]
	c.accept(t, r)
	manual, err := r.retryWork(t, w, stoppedStore{r.f.Store})
	if !errors.Is(err, errDaemonStopped) {
		t.Fatal(err)
	}
	var due domain.ID
	r.read(t, func(tx storage.Tx) error {
		events, e := tx.UnroutedOfType([]string{c.event})
		if e == nil {
			due = events[0].Event.ID
		}
		return e
	})
	if err = r.scheduler().ProcessRetry(context.Background(), due); err != nil {
		t.Fatal(err)
	}
	r.start(t, w)
	r.d.pollPass(r.d.ctx, r.d.current.Load())
	r.read(t, func(tx storage.Tx) error {
		a, e := tx.Event(manual)
		if e == nil && (!a.Routed || a.Disposition != "stale_retry") {
			t.Fatalf("overtaken retry: %+v, want it settled as stale", a)
		}
		return e
	})
	if err = r.scheduler().ProcessRetry(context.Background(), manual); err != nil {
		t.Fatalf("applying it again: %v", err)
	}
}
