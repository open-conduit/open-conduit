package bootstrap

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

const workerFamily = "fixture.changed.v1"

// heldIngress is a provider whose page the test holds: Reconcile says it
// was entered, then waits for release before answering with its page.
type heldIngress struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	release chan struct{}
	page    extension.Snapshot
}

func (h *heldIngress) Spec() extension.IngressSpec {
	return extension.IngressSpec{Families: []extension.EventFamily{{Type: workerFamily, ReDerivable: true}}}
}
func (h *heldIngress) Push(context.Context, extension.Source, extension.Delivery) (extension.PushResult, error) {
	return extension.PushResult{}, nil
}
func (h *heldIngress) Reconcile(ctx context.Context, _ extension.Scan) (extension.Snapshot, error) {
	h.mu.Lock()
	h.calls++
	h.mu.Unlock()
	if h.entered != nil {
		h.entered <- struct{}{}
	}
	if h.release != nil {
		select {
		case <-h.release:
		case <-ctx.Done():
			return extension.Snapshot{}, ctx.Err()
		}
	}
	return h.page, nil
}
func (h *heldIngress) count() int { h.mu.Lock(); defer h.mu.Unlock(); return h.calls }

// TestSlowIngressSourceHoldsUpNothing (#701): a provider whose page hangs
// holds up neither the pass nor another source. The pass hands each due
// source to a worker and returns; the other source's page is accepted and
// nudges the pass to route it while the slow page is still out; and a pass
// meanwhile doesn't start a second scan of the source still being read.
// Run serially, as ReconcileDue does, the first pass would never return.
func TestSlowIngressSourceHoldsUpNothing(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	at := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return at }
	if err = store.Transact(ctx, storage.Guard{Now: at}, func(tx storage.Tx) error {
		return tx.PutScope(domain.Scope{ID: "eng", Name: "eng"}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	ingress, err := runtime.NewIngress(store, now, runtime.IngressOptions{})
	if err != nil {
		t.Fatal(err)
	}
	slow := &heldIngress{entered: make(chan struct{}, 1), release: make(chan struct{}), page: extension.Snapshot{ScanID: "slow", Complete: true}}
	fastSource := extension.Source{Namespace: "fixture/fast", ScopeID: "eng"}
	fast := &heldIngress{page: extension.Snapshot{ScanID: "fast", Complete: true, Observations: []extension.Observation{{ID: "item", Version: "v1", Event: domain.Event{
		ID: "fixture/fast:item:v1", Source: fastSource.Namespace, Type: workerFamily, DeliveryID: "item/v1", OccurredAt: at, ReceivedAt: at,
		CorrelationKey: &domain.CorrelationKey{Source: fastSource.Namespace, ExternalID: "item"}}}}}}
	// The slow source sorts first, so a serial pass reads it first.
	if err = ingress.Register(ctx, "a/slow", extension.Source{Namespace: "fixture/slow", ScopeID: "eng"}, slow, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err = ingress.Register(ctx, "b/fast", fastSource, fast, time.Minute); err != nil {
		t.Fatal(err)
	}
	d := &daemon{coord: store, now: now, log: slog.New(slog.DiscardHandler), ingress: ingress, ctx: ctx, nudge: make(chan struct{}, 1),
		reported: map[string]string{}, reportedAt: map[string]time.Time{}}

	d.reconcileIngress(ctx)
	<-slow.entered
	// The fast source's page is accepted and nudges the pass while the
	// slow page is still out.
	<-d.nudge
	var events []domain.AcceptedEvent
	if err = store.Transact(ctx, storage.Guard{Now: at}, func(tx storage.Tx) error {
		events, err = tx.Events(0, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Event.Source != fastSource.Namespace {
		t.Fatalf("accepted %+v while the slow page was out, want the fast source's one Event", events)
	}
	// Another pass leaves the slow source to the worker still reading it.
	d.reconcileIngress(ctx)
	close(slow.release)
	d.wg.Wait()
	if n := slow.count(); n != 1 {
		t.Fatalf("slow source read %d times, want once", n)
	}
	if n := fast.count(); n != 1 {
		t.Fatalf("fast source read %d times, want once", n)
	}
}

// TestHungInjectHoldsUpOnlyItsOwnWork (#701): an executor whose inject for
// one Work hangs holds up neither the pass nor another Work's controls.
// The pass hands each running Work's intents to a worker of its own and
// returns; the other Work's inject is made while the first is still out; and a pass meanwhile doesn't dispatch the first Work's intent again.
func TestHungInjectHoldsUpOnlyItsOwnWork(t *testing.T) {
	ctx := context.Background()
	o := runtimetest.Options(runtimetest.HandlerFunc(runtimetest.Decision), "inject")
	o.Capabilities = domain.Capabilities{Inject: true}
	f, executor := runtimetest.SchedulerFixture(t, runtimetest.Store(t, "direct"), o)
	driver := f.Driver.(*runtimetest.SchedulerDriver)
	s := driver.Scheduler
	executor.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &runtimetest.Handle{}, nil
	}
	for _, name := range []string{"hung", "fine"} {
		key := domain.CorrelationKey{Source: "fixture/account", ExternalID: name}
		runtimetest.RequireAccept(t, f, "first/"+name, &key)
		runtimetest.RequireRoute(t, f.Driver, domain.ID("first/"+name))
		if _, err := s.Start(ctx, domain.ID("work/"+name)); err != nil {
			t.Fatal(err)
		}
		runtimetest.RequireAccept(t, f, "more/"+name, &key)
		runtimetest.RequireRoute(t, f.Driver, domain.ID("more/"+name))
	}
	entered, release, fine := make(chan struct{}, 1), make(chan struct{}), make(chan struct{}, 1)
	var mu sync.Mutex
	hungCalls := 0
	executor.OnInject = func(ctx context.Context, _ domain.ID, e domain.Event) error {
		if !strings.HasSuffix(string(e.ID), "/hung") {
			fine <- struct{}{}
			return nil
		}
		mu.Lock()
		hungCalls++
		mu.Unlock()
		entered <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	intents, err := driver.Router.Intents(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	intentFor := map[domain.ID]string{}
	for _, intent := range intents {
		intentFor[intent.WorkID] = intent.ID
	}
	if len(intentFor) != 2 {
		t.Fatalf("intents %+v, want one for each Work", intents)
	}
	d := &daemon{coord: f.Store, now: f.Clock.Now, log: slog.New(slog.DiscardHandler), ctx: ctx, nudge: make(chan struct{}, 1),
		reported: map[string]string{}, reportedAt: map[string]time.Time{}}
	c := &components{scheduler: s, router: driver.Router}
	d.current.Store(c)

	d.dispatchControls(ctx, c)
	<-entered
	<-fine
	// Another pass leaves the hung Work to the worker still dispatching it.
	d.dispatchControls(ctx, c)
	close(release)
	d.wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if hungCalls != 1 {
		t.Fatalf("hung Work's intent dispatched %d times, want once", hungCalls)
	}
	for work, intent := range intentFor {
		if state, err := s.ControlStatus(ctx, intent); err != nil || state.Status != "accepted" {
			t.Fatalf("%s intent %+v (%v), want accepted", work, state, err)
		}
	}
}

// TestLoopCheckSummarisesPasses: the loop check reports the latest
// passes' spread and each phase's, in the order a pass runs them.
func TestLoopCheckSummarisesPasses(t *testing.T) {
	p, err := newPassTimes(nil)
	if err != nil {
		t.Fatal(err)
	}
	// Each phase takes as long as the fake clock says.
	var at time.Time
	p.nowFor = func() time.Time { return at }
	p.since = func(start time.Time) time.Duration { return at.Sub(start) }
	for i := 1; i <= 3; i++ {
		pass := p.begin()
		pass.phase("route", func() { at = at.Add(time.Duration(i) * time.Millisecond) })
		pass.phase("ingress", func() { at = at.Add(time.Microsecond) })
		pass.done(context.Background(), true)
	}
	// A pass the idle gate kept off storage runs no storage phase.
	p.begin().done(context.Background(), false)
	d := &daemon{passTimes: p}
	check := d.loopCheck(context.Background())
	if check.Status != runtime.CheckOK || check.Detail != "latest 4 of 4 passes: median 1ms, p95 3ms, longest 3ms; 3 of the 4 read storage" {
		t.Fatalf("check %+v", check)
	}
	want := []string{"route: median 2ms, p95 3ms, longest 3ms", "ingress: median 1µs, p95 1µs, longest 1µs"}
	if strings.Join(check.Items, "|") != strings.Join(want, "|") {
		t.Fatalf("items %q, want %q", check.Items, want)
	}
	if empty := (&daemon{}).loopCheck(context.Background()); empty.Detail != "no pass yet" {
		t.Fatalf("empty check %+v", empty)
	}
}

// TestTransactionsCheckSummarisesTimings: the transactions check reports
// the spread of the latest write transactions' wait and hold, and says so
// when the store reports none.
func TestTransactionsCheckSummarisesTimings(t *testing.T) {
	x, err := newTxTimes(nil)
	if err != nil {
		t.Fatal(err)
	}
	d := &daemon{txTimes: x}
	if got := d.transactionsCheck(context.Background()); got.Detail != "no transaction yet" {
		t.Fatalf("empty check %+v", got)
	}
	for i := 1; i <= 3; i++ {
		x.record(storage.TransactionTiming{Wait: time.Duration(i) * time.Millisecond, Hold: time.Duration(i) * time.Microsecond, Began: true, Committed: true})
	}
	got := d.transactionsCheck(context.Background())
	want := []string{"wait: median 2ms, p95 3ms, longest 3ms", "hold: median 2µs, p95 3µs, longest 3µs"}
	if got.Status != runtime.CheckOK || got.Detail != "latest 3 of 3 write transactions" || strings.Join(got.Items, "|") != strings.Join(want, "|") {
		t.Fatalf("check %+v", got)
	}
	// One that never got the writer counts towards the wait, not the hold.
	x.record(storage.TransactionTiming{Wait: 9 * time.Millisecond})
	got = d.transactionsCheck(context.Background())
	want = []string{"wait: median 2ms, p95 9ms, longest 9ms", "hold: median 2µs, p95 3µs, longest 3µs"}
	if got.Detail != "latest 4 of 4 write transactions, 1 since start never got the writer" || strings.Join(got.Items, "|") != strings.Join(want, "|") {
		t.Fatalf("check with a transaction that never began %+v", got)
	}
	only, _ := newTxTimes(nil)
	only.record(storage.TransactionTiming{Wait: time.Millisecond})
	if c := (&daemon{txTimes: only}).transactionsCheck(context.Background()); len(c.Items) != 1 {
		t.Fatalf("check with no hold yet %+v", c)
	}
	if none := (&daemon{}).transactionsCheck(context.Background()); none.Detail != "not timed by this store" {
		t.Fatalf("untimed check %+v", none)
	}
}

// TestTransactionsCheckNamesLongHolds: a transaction that held the writer
// for a second or longer is logged as it ends, and doctor warns and names it
// until an hour has passed. One just under is neither.
func TestTransactionsCheckNamesLongHolds(t *testing.T) {
	x, err := newTxTimes(nil)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	now := time.Unix(1000, 0)
	x.log, x.now = slog.New(slog.NewTextHandler(&out, nil)), func() time.Time { return now }
	d := &daemon{txTimes: x}
	held := func(name string, hold time.Duration) {
		x.record(storage.TransactionTiming{Name: name, Hold: hold, Commit: time.Millisecond, Statements: 3, Rows: 9, Began: true, Committed: true})
	}
	held("runtime.Quick", slowHold-time.Nanosecond)
	if c := d.transactionsCheck(context.Background()); c.Status != runtime.CheckOK || out.Len() != 0 {
		t.Fatalf("a hold under the bound: %+v, logged %q", c, out.String())
	}
	held("runtime.Slow", 2*time.Second)
	held("runtime.Slower", 5*time.Second)
	held("runtime.Slow", 3*time.Second)
	c := d.transactionsCheck(context.Background())
	if c.Status != runtime.CheckWarn || c.Code != "slow_transaction" || len(c.Items) != 4 ||
		c.Items[2] != "slow: runtime.Slower, 1 of them, longest 5s (1ms committing, 3 statements, 9 rows)" ||
		!strings.HasPrefix(c.Items[3], "slow: runtime.Slow, 2 of them, longest 3s") {
		t.Fatalf("check %+v", c)
	}
	if n := strings.Count(out.String(), "transaction=runtime.Slow"); n != 3 {
		t.Fatalf("logged %d of 3 long holds: %s", n, out.String())
	}
	now = now.Add(slowFor + time.Second)
	if c = d.transactionsCheck(context.Background()); c.Status != runtime.CheckOK {
		t.Fatalf("still warning after %s: %+v", slowFor, c)
	}
}
