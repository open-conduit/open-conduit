package runtime_test

import (
	"context"
	"errors"
	"fmt"
	goruntime "runtime"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// Issue #456: an attempt holds its lease from claim to release, so a slow
// launch keeps it; a launch whose lease is lost before anything is pinned
// is relaunched by recovery, not failed; and each launch phase is recorded.

// slowContainers is a container broker whose container takes slow() to
// create (a pull, a loaded host), then is pinned through the scheduler's
// pin, fenced by the lease. A refused pin removes the container, as the
// host's binding does.
type slowContainers struct {
	pin     func(extension.ContainerPin) error
	phase   runtime.PhaseFunc
	slow    func()
	mu      *sync.Mutex
	created *[]string
	removed *[]string
	id      string
}

func (b slowContainers) Launch(_ context.Context, _ extension.SandboxNeeds, _ extension.SandboxLaunch) (extension.SandboxPlan, error) {
	end := b.phase("container create")
	if b.slow != nil {
		b.slow()
	}
	b.mu.Lock()
	*b.created = append(*b.created, b.id)
	b.mu.Unlock()
	end(nil)
	c := extension.ContainerPin{Digest: "sha256:plan", Summary: "fake container", Image: "img@sha256:1", Daemon: "daemon-1", ID: b.id}
	if err := b.pin(c); err != nil {
		b.mu.Lock()
		*b.removed = append(*b.removed, b.id)
		b.mu.Unlock()
		return extension.SandboxPlan{}, err
	}
	return extension.SandboxPlan{Argv: []string{"run", b.id}, Digest: c.Digest, Signals: extension.SandboxTerm}, nil
}
func (slowContainers) Adopt(context.Context, bool) (extension.ContainerExit, error) {
	return extension.ContainerExit{}, nil
}

// launchRig is a scheduler whose bindings run in a slow fake container,
// and whose executor launches as Claude Code's does: recovery metadata
// first, then the container, then the process.
type launchRig struct {
	f        conformance.RuntimeFixture
	executor *schedulerExecutor
	o        runtime.SchedulerOptions
	mu       sync.Mutex
	created  []string
	removed  []string
	// slow runs while the container is created; contained says whether a
	// binding runs in one at all.
	slow      func()
	contained bool
	// lapse, when set, runs after the container is pinned and before the
	// executor acknowledges the launch.
	lapse func()
	// startFirst makes the executor start its process before recording
	// its metadata (the discovery option the executor contract allows),
	// with lapse run in between.
	startFirst bool
}

func newLaunchRig(t *testing.T) *launchRig {
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	r := &launchRig{f: f, executor: executor, contained: true}
	n := 0
	r.o = schedulerDefaultOptions(f, executor)
	r.o.Container = func(ctx context.Context, state runtime.AttemptState, resources extension.ResourceBroker, _ map[string]string, pin func(extension.ContainerPin) error) (runtime.ContainerBinding, error) {
		if !r.contained {
			return runtime.ContainerBinding{}, nil
		}
		r.mu.Lock()
		n++
		id := "c" + string(rune('0'+n))
		r.mu.Unlock()
		return runtime.ContainerBinding{Broker: slowContainers{pin: pin, phase: runtime.LaunchPhases(ctx), slow: r.slow, mu: &r.mu, created: &r.created, removed: &r.removed, id: id}, Resources: resources}, nil
	}
	executor.OnRun = func(ctx context.Context, req extension.RunRequest) (extension.RunHandle, error) {
		if r.startFirst {
			if r.lapse != nil {
				r.lapse()
			}
			if err := req.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
				return nil, err
			}
			return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}}, nil
		}
		if err := req.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		if req.Context.Container != nil {
			if _, err := req.Context.Container.Launch(ctx, extension.SandboxNeeds{}, extension.SandboxLaunch{Argv: []string{"x"}}); err != nil {
				return nil, err
			}
		}
		if r.lapse != nil {
			r.lapse()
		}
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}}, nil
	}
	executor.OnRecover = func(_ context.Context, req extension.RunRequest, state domain.Payload) (extension.RunHandle, error) {
		if err := req.PersistRecovery(state); err != nil {
			return nil, err
		}
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}}, nil
	}
	return r
}

func (r *launchRig) scheduler(t *testing.T, owner string) *runtime.Scheduler {
	o := r.o
	o.Owner = owner
	return newTestScheduler(t, r.f, o)
}

// heldLaunch launches a claimed attempt while a holder renews its lease
// on ticks the launch's slow step sends: the clock moves on by a third of
// the lease, then the holder renews, every step. Each send waits for the
// holder to take it, and the holder takes the next only once its renewal
// is done, so the clock never passes a lease the holder has not renewed.
func heldLaunch(t *testing.T, r *launchRig, s *runtime.Scheduler, a runtime.Attempt, steps int, held bool) (runtime.Attempt, error) {
	t.Helper()
	ticks := make(chan time.Time)
	r.slow = func() {
		for i := 0; i < steps; i++ {
			r.f.Clock.Advance(r.o.LeaseDuration / 3)
			if held {
				ticks <- r.f.Clock.Now()
			}
		}
		if held {
			ticks <- r.f.Clock.Now()
		}
	}
	defer func() { r.slow = nil }()
	ctx, _, stop := s.Hold(context.Background(), a.Lease, ticks, func(err error) { t.Errorf("renewal: %v", err) })
	defer stop()
	return s.Launch(ctx, a)
}

// TestProductionSchedulerHeldLaunchOutlastsItsLease: a launch whose
// container takes three lease durations to create keeps its lease, because
// its holder renews it from the claim, and the attempt runs and completes.
// The control: the same launch with nothing holding the lease loses it at
// the pin, the container is removed, and the attempt is left to recovery.
func TestProductionSchedulerHeldLaunchOutlastsItsLease(t *testing.T) {
	for _, held := range []bool{true, false} {
		r := newLaunchRig(t)
		work := seedSchedulerWork(t, r.f, "slow")
		s := r.scheduler(t, "host-a")
		a, err := s.Claim(context.Background(), work)
		if err != nil {
			t.Fatal(err)
		}
		if a.Launched() {
			t.Fatal("Claim launched the attempt")
		}
		launched, err := heldLaunch(t, r, s, a, 9, held)
		state, inspectErr := s.InspectAttempt(context.Background(), a.Lease.ExecutionID)
		if inspectErr != nil {
			t.Fatal(inspectErr)
		}
		if !held {
			if !errors.Is(err, storage.ErrLeaseLost) || state.ContainerPin() != nil || len(r.removed) != 1 {
				t.Fatalf("control: an unheld slow launch got %v, pin %+v, removed %v; want the lease lost at the pin and the container removed", err, state.ContainerPin(), r.removed)
			}
			continue
		}
		if err != nil {
			t.Fatalf("held slow launch: %v", err)
		}
		if state.LaunchState != "running" || state.ContainerPin() == nil || len(r.removed) != 0 {
			t.Fatalf("held slow launch: state %q pin %+v removed %v", state.LaunchState, state.ContainerPin(), r.removed)
		}
		if err = s.Observe(context.Background(), launched); err != nil {
			t.Fatalf("the slow launch's result: %v", err)
		}
	}
}

// TestProductionSchedulerRelaunchesALaunchThatPinnedNothing: a launch that
// loses its lease before its container is pinned is relaunched by
// recovery at the new epoch: Run again, not Recover, the attempt not
// failed, no retry used, the old epoch's container removed. The negative
// controls: a lease lost after the pin goes through adoption (Recover),
// and so does any unisolated launch its executor was called for, with
// metadata recorded or not, since its process may be running; one whose
// lease was lost before the executor was called relaunches.
func TestProductionSchedulerRelaunchesALaunchThatPinnedNothing(t *testing.T) {
	cases := []struct {
		name              string
		contained, pinned bool
		startFirst        bool
		// legacy strips the open segment's Invoke after the lost launch,
		// as a segment an earlier release began would have none.
		legacy             bool
		relaunch           bool
		runs, recoveries   int
		beforeExecutorCall bool
	}{
		{name: "container, nothing pinned", contained: true, relaunch: true, runs: 2},
		{name: "container pinned", contained: true, pinned: true, runs: 1, recoveries: 1},
		{name: "no container, metadata recorded", pinned: true, runs: 1, recoveries: 1},
		{name: "segment from an earlier release, metadata recorded", pinned: true, legacy: true, runs: 1, recoveries: 1},
		{name: "segment from an earlier release, nothing pinned", contained: true, legacy: true, runs: 1, recoveries: 1},
		{name: "no container, process started before its metadata", startFirst: true, runs: 1, recoveries: 1},
		{name: "no container, before the executor", beforeExecutorCall: true, relaunch: true, runs: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newLaunchRig(t)
			r.contained, r.startFirst = tc.contained, tc.startFirst
			work := seedSchedulerWork(t, r.f, "lapse")
			first := r.scheduler(t, "host-a")
			a, err := first.Claim(context.Background(), work)
			if err != nil {
				t.Fatal(err)
			}
			lapse := func() { r.f.Clock.Advance(2 * r.o.LeaseDuration) }
			switch {
			case tc.beforeExecutorCall:
				// The lease lapses before the launch reaches its executor:
				// the launch's first fenced write refuses it.
				lapse()
			case tc.pinned, tc.startFirst:
				r.lapse = lapse
			default:
				r.slow = lapse
			}
			_, err = first.Launch(context.Background(), a)
			r.slow, r.lapse = nil, nil
			if tc.legacy {
				if err := r.f.Store.Transact(context.Background(), storage.Guard{Now: r.f.Clock.Now()}, func(tx storage.Tx) error {
					return runtime.ForgetInvoke(tx, a.Lease.ExecutionID)
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err == nil {
				t.Fatal("a launch that lost its lease succeeded")
			}
			second := r.scheduler(t, "host-b")
			claimed, err := second.ClaimRecovery(context.Background(), a.Lease.ExecutionID)
			if err != nil {
				t.Fatal(err)
			}
			if claimed.Relaunch() != tc.relaunch || claimed.Lease.Epoch <= a.Lease.Epoch {
				t.Fatalf("recovery relaunch %v at epoch %d (from %d), want relaunch %v at a higher epoch", claimed.Relaunch(), claimed.Lease.Epoch, a.Lease.Epoch, tc.relaunch)
			}
			recovered, err := second.Launch(context.Background(), claimed)
			if err != nil {
				t.Fatalf("recovered launch: %v", err)
			}
			if err = second.Observe(context.Background(), recovered); err != nil {
				t.Fatal(err)
			}
			runs, recoveries, _, _ := r.executor.Counts()
			if runs != tc.runs || recoveries != tc.recoveries {
				t.Fatalf("runs %d recoveries %d, want %d and %d", runs, recoveries, tc.runs, tc.recoveries)
			}
			state, err := second.InspectAttempt(context.Background(), a.Lease.ExecutionID)
			if err != nil {
				t.Fatal(err)
			}
			if state.Result == nil || state.Result.Outcome.Kind != domain.OutcomeCompleted {
				t.Fatalf("result %+v, want the recovered attempt completed", state.Result)
			}
			last := state.Segments[len(state.Segments)-1]
			if last.Relaunched != tc.relaunch || !last.Recovered {
				t.Fatalf("last segment %+v, want recovered, relaunched %v", last, tc.relaunch)
			}
			retry, err := second.RetryStatus(context.Background(), work)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				t.Fatal(err)
			}
			if retry.FailureCount != 0 {
				t.Fatalf("failure count %d, want the lost launch not charged", retry.FailureCount)
			}
			if tc.relaunch && tc.contained && (len(r.created) != 2 || len(r.removed) != 1 || r.removed[0] != r.created[0] || last.Container == nil || last.Container.ID != r.created[1]) {
				t.Fatalf("created %v removed %v pinned %+v, want the old epoch's container removed and the new one pinned", r.created, r.removed, last.Container)
			}
		})
	}
}

// TestProductionSchedulerRecordsLaunchPhases: each launch phase is
// recorded with the open segment, with how long it took and its outcome,
// including those the container binding runs inside the executor's launch
// and the steps a phase's own runner reports.
func TestProductionSchedulerRecordsLaunchPhases(t *testing.T) {
	r := newLaunchRig(t)
	observer := &auditObserver{}
	store, err := runtime.Instrument(r.f.Store, runtime.TelemetryOptions{Observer: observer})
	if err != nil {
		t.Fatal(err)
	}
	r.f.Store = store
	work := seedSchedulerWork(t, r.f, "phases")
	r.slow = func() { r.f.Clock.Advance(40 * time.Second) }
	s := r.scheduler(t, "host-a")
	if _, err := s.Start(context.Background(), work); err != nil {
		t.Fatal(err)
	}
	broken := seedSchedulerWork(t, r.f, "phases-broken")
	r.o.Container = func(ctx context.Context, _ runtime.AttemptState, _ extension.ResourceBroker, _ map[string]string, _ func(extension.ContainerPin) error) (runtime.ContainerBinding, error) {
		end := runtime.LaunchSteps(ctx)("container", "looking for docker")
		r.f.Clock.Advance(3 * time.Second)
		err := errors.New("docker missing")
		end(err)
		return runtime.ContainerBinding{}, err
	}
	b, err := r.scheduler(t, "host-a").Start(context.Background(), broken)
	if !errors.Is(err, extension.ErrSandboxUnavailable) {
		t.Fatalf("broken container: %v", err)
	}
	for _, tc := range []struct {
		id   domain.ID
		want []string
	}{
		{work + "/attempt/1", []string{"container ok 0s", "executor ok 40s", "container create ok 40s", "container pin ok 0s"}},
		{b.Lease.ExecutionID, []string{"container failed 3s", "container: looking for docker failed 3s"}},
	} {
		state, err := s.InspectAttempt(context.Background(), tc.id)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, p := range state.Segments[len(state.Segments)-1].Launch {
			if p.EndedAt == nil {
				t.Fatalf("phase %s never ended", p.Name)
			}
			name := p.Name
			if p.Step != "" {
				name += ": " + p.Step
			}
			got = append(got, name+" "+p.Outcome+" "+p.Duration(time.Time{}).String())
		}
		if len(got) != len(tc.want) {
			t.Fatalf("%s phases %v, want %v", tc.id, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("%s phases %v, want %v", tc.id, got, tc.want)
			}
		}
	}
	// Each goes out as a record too, a step under its phase's name.
	var steps []string
	observer.mu.Lock()
	defer observer.mu.Unlock()
	for _, rec := range observer.records {
		if rec.Name == "execution.launch_phase" && rec.Attributes["launch.step"] != "" {
			steps = append(steps, rec.Attributes["launch.phase"]+": "+rec.Attributes["launch.step"]+" "+rec.To)
		}
	}
	if len(steps) != 1 || steps[0] != "container: looking for docker failed" {
		t.Fatalf("step records %q", steps)
	}
}

// TestProductionSchedulerHoldEndsOnLostLease: the holder's context ends,
// with ErrLeaseLost as its cause, once a renewal is refused, so a launch
// under it stops at once.
func TestProductionSchedulerHoldEndsOnLostLease(t *testing.T) {
	r := newLaunchRig(t)
	work := seedSchedulerWork(t, r.f, "hold")
	s := r.scheduler(t, "host-a")
	a, err := s.Claim(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	ticks := make(chan time.Time)
	ctx, lost, stop := s.Hold(context.Background(), a.Lease, ticks, nil)
	defer stop()
	// The holder takes a tick only between renewals, so the second tick
	// is taken only once the first renewal is done: the clock must not move
	// until then, or that renewal is rightly refused. A holder that has
	// stopped takes no tick, so each send also watches lost and a bound.
	tick := func(what string) {
		t.Helper()
		select {
		case ticks <- r.f.Clock.Now():
		case <-lost:
			t.Fatalf("%s: the lease was lost", what)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the holder never took the tick", what)
		}
	}
	revision := func() (n domain.Revision) {
		t.Helper()
		routingRead(t, r.f, func(tx storage.Tx) error {
			x, err := tx.Execution(a.Lease.ExecutionID)
			n = x.Revision
			return err
		})
		return n
	}
	claimed := revision()
	tick("first renewal")
	tick("control: a renewal within the lease")
	// The second is written before the clock moves: one still on its way
	// would be honoured for a whole lease from its write.
	for deadline := time.Now().Add(5 * time.Second); revision() < claimed+2; goruntime.Gosched() {
		if time.Now().After(deadline) {
			t.Fatal("the second renewal was never written")
		}
	}
	r.f.Clock.Advance(2 * r.o.LeaseDuration)
	select {
	case ticks <- r.f.Clock.Now():
	case <-lost:
	case <-time.After(5 * time.Second):
		t.Fatal("the holder never took the tick past the lease")
	}
	select {
	case <-lost:
	case <-time.After(5 * time.Second):
		t.Fatal("a renewal past the lease did not lose it")
	}
	// The cause is set by the time lost closes, so a caller that stops
	// the hold on seeing lost still reads the lease lost.
	if ctx.Err() == nil || !errors.Is(context.Cause(ctx), storage.ErrLeaseLost) {
		t.Fatalf("cause %v once lost closed, want the lease lost", context.Cause(ctx))
	}
}

// abortingRenewals fails the next renewals with err, committing nothing, as
// a backend under contention aborts a transaction. A renewal it fails
// fails on every run, so a rerun (storage.Retry) cannot save it and each
// failed renewal counts once.
type abortingRenewals struct {
	storage.Store
	mu    sync.Mutex
	fails int
	err   error
	// log is each renewal transaction's outcome: what its callback
	// returned and what Transact did, for a failure to show.
	log []string
}

func (s *abortingRenewals) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	var aborted bool
	var inner []error
	err := s.Store.Transact(ctx, g, func(tx storage.Tx) error {
		e := fn(abortingRenewalsTx{tx, s, &aborted})
		inner = append(inner, e)
		return e
	})
	if g.Lease != nil {
		s.mu.Lock()
		s.log = append(s.log, fmt.Sprintf("callback %v, transact %v", inner, err))
		s.mu.Unlock()
	}
	return err
}

type abortingRenewalsTx struct {
	storage.Tx
	s       *abortingRenewals
	aborted *bool
}

func (t abortingRenewalsTx) Renew(ref domain.LeaseRef, ttl time.Duration) error {
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	if !*t.aborted && t.s.fails > 0 {
		t.s.fails--
		*t.aborted = true
	}
	if *t.aborted {
		return t.s.err
	}
	return t.Tx.Renew(ref, ttl)
}

// TestProductionSchedulerHoldSurvivesTransientAborts (#694): a renewal
// the store aborts as transient is reported and renewed on the next tick,
// so contention never ends a healthy attempt as lease lost. The control: a
// renewal refused with ErrConflict, a clash over the lease, loses it.
func TestProductionSchedulerHoldSurvivesTransientAborts(t *testing.T) {
	for _, tc := range []struct {
		err  error
		lost bool
	}{{storage.ErrTransient, false}, {storage.ErrConflict, true}} {
		r := newLaunchRig(t)
		work := seedSchedulerWork(t, r.f, "transient")
		store := &abortingRenewals{Store: r.f.Store, err: tc.err}
		f := r.f
		f.Store = store
		s := newTestScheduler(t, f, func() runtime.SchedulerOptions { o := r.o; o.Owner = "host-a"; return o }())
		a, err := s.Claim(context.Background(), work)
		if err != nil {
			t.Fatal(err)
		}
		store.mu.Lock()
		store.fails = 2
		store.mu.Unlock()
		reported := make(chan error, 4)
		ticks := make(chan time.Time)
		ctx, lost, stop := s.Hold(context.Background(), a.Lease, ticks, func(err error) { reported <- err })
		send := func() bool {
			select {
			case ticks <- r.f.Clock.Now():
				return true
			case <-lost:
				return false
			case <-time.After(5 * time.Second):
				t.Fatalf("%v: the holder never took the tick", tc.err)
				return false
			}
		}
		// Two aborted renewals, then one that commits; the holder takes
		// a tick only once the renewal before it is done, so the fourth
		// is taken only by a holder still holding. One that lost the
		// lease takes no more.
		held := true
		for i := 0; i < 4 && held; i++ {
			held = send()
		}
		stop()
		if tc.lost {
			if held || !errors.Is(context.Cause(ctx), storage.ErrLeaseLost) {
				// Say what the renewals reported instead, so a failure on
				// a loaded runner shows why the conflict didn't reach them.
				var got []error
				for len(reported) > 0 {
					got = append(got, <-reported)
				}
				store.mu.Lock()
				left, log := store.fails, store.log
				store.mu.Unlock()
				t.Fatalf("control: a conflicting renewal kept the lease (cause %v; reported %v; %d injected failures left; renewals %q)", context.Cause(ctx), got, left, log)
			}
			continue
		}
		if !held {
			t.Fatalf("a transient abort lost the lease (cause %v)", context.Cause(ctx))
		}
		if n := len(reported); n != 2 {
			t.Fatalf("reported %d aborted renewals, want 2", n)
		}
		if err := <-reported; !errors.Is(err, storage.ErrTransient) {
			t.Fatalf("reported %v, want the transient abort", err)
		}
	}
}

func (slowContainers) Reattach(context.Context, string) (extension.SandboxPlan, error) {
	return extension.SandboxPlan{}, extension.ErrNotAdoptable
}
