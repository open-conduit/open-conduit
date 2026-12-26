package bootstrap

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

// startFixture is a daemon that starts Work on f with one slot.
func startFixture(t *testing.T, store storage.Store, change func(*runtime.SchedulerOptions), route ...runtimetest.HandlerFunc) (*daemon, conformance.RuntimeFixture, *runtimetest.Executor) {
	t.Helper()
	handler := runtimetest.HandlerFunc(runtimetest.Decision)
	if len(route) > 0 {
		handler = route[0]
	}
	f, executor := runtimetest.SchedulerFixture(t, store, runtimetest.Options(handler, "queue"))
	driver := f.Driver.(*runtimetest.SchedulerDriver)
	o := driver.Options
	o.GlobalLimit = 1
	if change != nil {
		change(&o)
	}
	s, err := runtime.NewScheduler(f.Store, f.Clock.Now, driver.Router, o)
	if err != nil {
		t.Fatal(err)
	}
	timers, err := runtime.NewTimers(f.Store, f.Clock.Now, runtime.TimerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &daemon{o: Options{LeaseDuration: time.Minute, PollInterval: time.Millisecond, RetentionInterval: time.Hour, BackupInterval: -1}, coord: f.Store, now: f.Clock.Now,
		log: slog.New(slog.DiscardHandler), ctx: ctx, nudge: make(chan struct{}, 1), inflight: map[attemptKey]domain.LeaseRef{},
		ingress: driver.Ingress, reported: map[string]string{}, reportedAt: map[string]time.Time{}}
	t.Cleanup(func() { cancel(); d.wg.Wait() })
	d.current.Store(&components{scheduler: s, router: driver.Router, timers: timers})
	return d, f, executor
}

// arrive accepts and routes new Work, returning its ID.
func arrive(t *testing.T, f conformance.RuntimeFixture, name string) domain.ID {
	t.Helper()
	runtimetest.RequireAccept(t, f, "new/"+name, &domain.CorrelationKey{Source: "fixture/account", ExternalID: name})
	runtimetest.RequireRoute(t, f.Driver, domain.ID("new/"+name))
	return domain.ID("work/" + name)
}

// everythingStartsOldestFirst: with one slot, and two new Work arriving for
// each one that starts, Work still starts in the order it arrived. Each new
// Work's ID sorts before every earlier one's, so starts by ID would pass the
// oldest over for ever.
func everythingStartsOldestFirst(t *testing.T, store storage.Store) {
	var mu sync.Mutex
	var started []domain.ID
	d, f, executor := startFixture(t, store, nil)
	executor.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		mu.Lock()
		started = append(started, r.Work.ID)
		mu.Unlock()
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &runtimetest.Handle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}}, nil
	}
	const rounds = 8
	var arrived []domain.ID
	next := func() {
		arrived = append(arrived, arrive(t, f, fmt.Sprintf("%03d", 999-len(arrived))))
	}
	next()
	for range rounds {
		next()
		next()
		d.startReady(d.ctx)
		d.wg.Wait()
	}
	if !slices.Equal(started, arrived[:rounds]) {
		t.Fatalf("started %v, want the oldest first: %v", started, arrived[:rounds])
	}
	// Control: the order isn't the IDs' own.
	if slices.IsSorted(started) {
		t.Fatal("control: starts by ID would pass this test")
	}
	// The rest are on record as held back by the limit.
	if waiting := d.heldBack(); len(waiting) != len(arrived)-rounds {
		t.Fatalf("%d Work held back, want %d", len(waiting), len(arrived)-rounds)
	}
}

func TestEverythingStartsOldestFirst(t *testing.T) {
	everythingStartsOldestFirst(t, runtimetest.Store(t, "direct"))
}

func TestPostgresEverythingStartsOldestFirst(t *testing.T) {
	store, err := postgres.Backend.Open(context.Background(), postgresLocation(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	everythingStartsOldestFirst(t, store)
}

// heldArchive is an event archive whose writes wait for release.
type heldArchive struct {
	storage.EventArchive
	entered, release chan struct{}
}

func (a heldArchive) PutEvents(ctx context.Context, events []domain.AcceptedEvent) error {
	a.entered <- struct{}{}
	select {
	case <-a.release:
		return a.EventArchive.PutEvents(ctx, events)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestSlowArchivingLeavesTheLoopFree: while an archive pass is stuck in the
// archive, the host loop goes on, and fills the one slot as soon as the run
// holding it ends. With retention inside the pass the second run would wait
// for the archive.
func TestSlowArchivingLeavesTheLoopFree(t *testing.T) {
	ctx := context.Background()
	inner, err := sqliteArchive(t)
	if err != nil {
		t.Fatal(err)
	}
	archive := heldArchive{inner, make(chan struct{}, 1), make(chan struct{})}
	d, f, executor := startFixture(t, runtimetest.Store(t, "direct"), func(o *runtime.SchedulerOptions) { o.EventArchive = archive })
	runs, finish := make(chan domain.ID, 2), make(chan struct{})
	executor.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		runs <- r.Work.ID
		return &runtimetest.Handle{WaitFn: func(ctx context.Context) (extension.Result, error) {
			select {
			case <-finish:
				return extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}, nil
			case <-ctx.Done():
				return extension.Result{}, ctx.Err()
			}
		}}, nil
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"settings":{"archive_finished_days":1},"connections":[],"scopes":[{"id":"org","name":"org"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Only its settings are read, so it has a store of its own: applied to the
	// fixture's it would retire the fixture's scope.
	if d.configs, err = management.OpenConfig(ctx, runtimetest.Store(t, "direct"), d.now, config.Registry{}, path, nil); err != nil {
		t.Fatal(err)
	}
	d.events = inner
	if d.endpoints, err = management.NewEndpoints(nil, t.TempDir(), t.TempDir(), func(domain.ID) http.Handler { return http.NotFoundHandler() }); err != nil {
		t.Fatal(err)
	}
	d.git = management.NewGitTransport(nil, nil)
	// Finished history old enough to archive.
	old := arrive(t, f, "old")
	if err = d.current.Load().scheduler.Cancel(ctx, old); err != nil {
		t.Fatal(err)
	}
	f.Clock.Advance(48 * time.Hour)
	first, second := arrive(t, f, "b"), arrive(t, f, "a")

	loopCtx, stop := context.WithCancel(d.ctx)
	done := make(chan error, 1)
	go func() { done <- d.loop(loopCtx) }()
	defer func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	// The deadline only bounds a failing test.
	receive := func(what string, c <-chan domain.ID, want domain.ID) {
		t.Helper()
		select {
		case got := <-c:
			if got != want {
				t.Fatalf("%s: %s, want %s", what, got, want)
			}
		case <-time.After(time.Minute):
			t.Fatalf("no %s", what)
		}
	}
	receive("first run", runs, first)
	select {
	case <-archive.entered:
	case <-time.After(time.Minute):
		t.Fatal("control: archiving never reached the archive")
	}
	finish <- struct{}{}
	receive("second run while archiving is stuck", runs, second)
	if !d.retaining.Load() {
		t.Fatal("control: the archive pass had ended")
	}
	close(archive.release)
	finish <- struct{}{}
}

// TestWaitingIsSaidFromOneReading: what a Work held back by a limit is said to
// wait for follows the count beside it. Once the slot is free it no longer
// says the limit is reached, though the refusal is still on record.
func TestWaitingIsSaidFromOneReading(t *testing.T) {
	ctx := context.Background()
	d, f, _ := startFixture(t, runtimetest.Store(t, "direct"), nil)
	running, waiting := arrive(t, f, "b"), arrive(t, f, "a")
	s := d.current.Load().scheduler
	a, err := s.Start(ctx, running)
	if err != nil {
		t.Fatal(err)
	}
	d.startReady(ctx)
	said := func() string {
		t.Helper()
		var w domain.Work
		runtimetest.Read(t, f, func(tx storage.Tx) (e error) { w, e = tx.Work(waiting); return e })
		notes := d.capacityAnnotation(ctx, w)
		if len(notes) != 1 {
			t.Fatalf("annotations %+v", notes)
		}
		if check := d.capacityCheck(ctx); len(check.Items) != 1 || check.Items[0] != string(waiting)+": "+notes[0].Value {
			t.Fatalf("doctor says %q, the Work %q", check.Items, notes[0].Value)
		}
		return notes[0].Value
	}
	if got := said(); got != "limit reached: agent turns (settings.concurrency) 1/1 running" {
		t.Fatalf("while full: %q", got)
	}
	if err = s.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}); err != nil {
		t.Fatal(err)
	}
	if got := said(); got != "waiting for its turn: agent turns (settings.concurrency) 0/1 running" {
		t.Fatalf("with the slot free: %q", got)
	}
}

// TestStartDelaySaysWhetherWorkOnlyWaitsItsTurn: what an extension is told of
// ready Work that hasn't started tells Work a limit holds back, which starts by
// itself, from Work something has to change for (#1707).
func TestStartDelaySaysWhetherWorkOnlyWaitsItsTurn(t *testing.T) {
	ctx := context.Background()
	d, f, _ := startFixture(t, runtimetest.Store(t, "direct"), nil)
	running, waiting := arrive(t, f, "b"), arrive(t, f, "a")
	want := func(when string, id domain.ID, code string, queued bool) {
		t.Helper()
		var w domain.Work
		runtimetest.Read(t, f, func(tx storage.Tx) (e error) { w, e = tx.Work(id); return e })
		got, _, err := d.startDelay(ctx, w)
		if err != nil || got != code || queuedCode(got) != queued {
			t.Fatalf("%s: code %q, queued %v, %v; want %q, %v", when, got, queuedCode(got), err, code, queued)
		}
	}
	want("before the first pass", waiting, "", false)
	a, err := d.current.Load().scheduler.Start(ctx, running)
	if err != nil {
		t.Fatal(err)
	}
	d.startReady(ctx)
	want("Work that runs", running, "", false)
	want("with every slot taken", waiting, "capacity_concurrency", true)
	d.report("start", waiting, "secret_unavailable")
	want("with a secret missing", waiting, "secret_unavailable", false)
	enableScope(t, f, false)
	want("in a disabled scope", waiting, "scope_inactive", false)
	enableScope(t, f, true)
	if err = d.current.Load().scheduler.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}); err != nil {
		t.Fatal(err)
	}
	d.startReady(ctx)
	d.wg.Wait()
	want("once it has run", waiting, "", false)
}

// TestLoopCheckWarnsOfASlowPass: a pass long enough to hold back starts makes
// doctor warn and name the phase, while it runs and after it.
func TestLoopCheckWarnsOfASlowPass(t *testing.T) {
	ctx := context.Background()
	p, err := newPassTimes(nil)
	if err != nil {
		t.Fatal(err)
	}
	var at time.Time
	p.nowFor = func() time.Time { return at }
	p.since = func(start time.Time) time.Duration { return at.Sub(start) }
	d := &daemon{passTimes: p}
	quick := p.begin()
	quick.phase("route", func() { at = at.Add(slowPass - time.Millisecond) })
	quick.done(ctx, true)
	if c := d.loopCheck(ctx); c.Status != runtime.CheckOK {
		t.Fatalf("control: a pass under the limit: %+v", c)
	}
	slow := p.begin()
	slow.phase("route", func() { at = at.Add(time.Second) })
	slow.phase("subscriptions", func() {
		at = at.Add(5 * time.Minute)
		if c := d.loopCheck(ctx); c.Status != runtime.CheckWarn || c.Code != "slow_pass" || !strings.Contains(c.Detail, "5m1s so far and is in subscriptions") {
			t.Fatalf("during the slow pass: %+v", c)
		}
	})
	slow.done(ctx, true)
	if c := d.loopCheck(ctx); c.Status != runtime.CheckWarn || !strings.Contains(c.Detail, "1 took 5s or longer") || !strings.Contains(c.Detail, "the longest spent 5m0s in subscriptions") {
		t.Fatalf("after the slow pass: %+v", c)
	}
}

// TestPacerRestsAsLongAsEachPieceTook: slower pieces are followed by longer
// rests, within bounds.
func TestPacerRestsAsLongAsEachPieceTook(t *testing.T) {
	at := time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC)
	var rests []time.Duration
	p := pacer{now: func() time.Time { return at }, rest: func(_ context.Context, d time.Duration) error {
		rests = append(rests, d)
		at = at.Add(d)
		return nil
	}}
	if err := p.pause(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.begin()
	for _, took := range []time.Duration{0, 3 * time.Second, time.Hour} {
		at = at.Add(took)
		if err := p.pause(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if want := []time.Duration{restMin, restMin, 3 * time.Second, restMax}; !slices.Equal(rests, want) {
		t.Fatalf("rests %v, want %v", rests, want)
	}
}
