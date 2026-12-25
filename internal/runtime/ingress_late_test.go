package runtime_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// slowStore's write transactions, and slowIngress's pushes, take as long as
// they are told to, on the test's clock.
type slowStore struct {
	storage.Store
	clock *ingressClock
	takes time.Duration
}

func (s *slowStore) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	err := s.Store.Transact(ctx, g, fn)
	s.clock.Set(s.clock.Now().Add(s.takes))
	return err
}

// View reads at once: only the writer is slow.
func (s *slowStore) View(ctx context.Context, fn func(storage.Tx) error) error {
	return storage.View(ctx, s.Store, s.clock.Now(), fn)
}

type slowIngress struct {
	*fixtureIngress
	clock *ingressClock
	takes time.Duration
}

func (f *slowIngress) Push(ctx context.Context, src extension.Source, d extension.Delivery) (extension.PushResult, error) {
	f.clock.Set(f.clock.Now().Add(f.takes))
	return f.fixtureIngress.Push(ctx, src, d)
}

type lateFixture struct {
	clock  *ingressClock
	store  *slowStore
	in     *slowIngress
	r      *runtime.Ingress
	source extension.Source
	late   []runtime.IngressLate
}

// newLateFixture is a source scanned every 15 minutes, just scanned to its
// end, with Work waiting on its item "pr/1/checks".
func newLateFixture(t *testing.T) *lateFixture {
	t.Helper()
	clock := &ingressClock{at: ingressTime}
	db, _ := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	f := &lateFixture{clock: clock, store: &slowStore{Store: db, clock: clock}, in: &slowIngress{fixtureIngress: newFixtureIngress(), clock: clock}, source: extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}}
	var err error
	if f.r, err = runtime.NewIngress(f.store, clock.Now, runtime.IngressOptions{Late: func(l runtime.IngressLate) { f.late = append(f.late, l) }}); err != nil {
		t.Fatal(err)
	}
	if err = f.r.Register(context.Background(), "source_a", f.source, f.in, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err = db.Transact(context.Background(), storage.Guard{Now: ingressTime}, func(tx storage.Tx) error {
		return tx.PutWork(domain.Work{ID: "builder", ScopeID: f.source.ScopeID, Kind: "fixture.work", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{{Source: f.source.Namespace, ExternalID: "pr/1/checks"}}}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	f.scanned("first")
	reconcilePage(t, f.r, "source_a")
	return f
}

// scanned makes the next scan one page holding observations.
func (f *lateFixture) scanned(id string, observations ...extension.Observation) {
	f.in.pages[""] = extension.Snapshot{ScanID: id, Complete: true, Observations: observations}
}

func (f *lateFixture) checks(version string) extension.Observation {
	o := fixtureObservation(f.source, "pr/1/checks", version)
	o.Event.OccurredAt = f.clock.Now()
	return o
}

func (f *lateFixture) push(id string) error {
	_, err := f.r.Push(context.Background(), "source_a", extension.Delivery{ID: id, ReceivedAt: f.clock.Now()})
	return err
}

// dueIn is how long it is to the next scan, once the store has taken any owed.
func (f *lateFixture) dueIn(t *testing.T) time.Duration {
	t.Helper()
	if _, err := f.r.SettleMissed(context.Background()); err != nil {
		t.Fatal(err)
	}
	return ingressStatus(t, f.r, "source_a").NextDue.Sub(f.clock.Now())
}

var errOverloaded = protocol.Errorf(protocol.CodeOverloaded, "too many requests in flight")

// TestIngressScansSoonAfterADeliveryItCouldNotTake: a sender may never send a
// delivery again, whatever it is answered. A check result refused while the
// extension was busy once waited for the source's next scan, up to
// reconcile_seconds later (#1361).
func TestIngressScansSoonAfterADeliveryItCouldNotTake(t *testing.T) {
	f := newLateFixture(t)
	f.clock.Set(f.clock.Now().Add(5 * time.Minute))
	// The control: a delivery the source can't read now or later moves nothing.
	f.in.failure = extension.ErrInvalid
	if err := f.push("malformed"); err == nil || f.dueIn(t) != 10*time.Minute {
		t.Fatalf("a malformed delivery: %v, next scan in %s", err, f.dueIn(t))
	}
	f.in.failure = errOverloaded
	if err := f.push("refused"); err == nil || f.dueIn(t) != 0 {
		t.Fatalf("a refused delivery: %v, next scan in %s, want it due", err, f.dueIn(t))
	}
	f.in.failure = nil
	f.scanned("second", f.checks("failed"))
	f.clock.Set(f.clock.Now().Add(30 * time.Second))
	results, err := f.r.ReconcileDue(context.Background(), 10)
	if err != nil || len(results) != 1 || len(results[0].Accepted) != 1 {
		t.Fatalf("the scan brought %+v, %v", results, err)
	}
	if len(f.late) != 1 {
		t.Fatalf("told of %+v, want the one Event the scan found", f.late)
	}
	if l := f.late[0]; !l.Scan || l.WorkID != "builder" || l.EventID != results[0].Accepted[0].Event.ID || l.After != 30*time.Second {
		t.Fatalf("told %+v", l)
	}
	if f.dueIn(t) != 15*time.Minute {
		t.Fatalf("next scan in %s, want the whole interval", f.dueIn(t))
	}
	// Deliveries that go on failing don't scan the source without end.
	f.in.failure = errOverloaded
	for _, id := range []string{"again", "and again"} {
		if err := f.push(id); err == nil || f.dueIn(t) != time.Minute {
			t.Fatalf("%s: %v, next scan in %s, want a minute after the last", id, err, f.dueIn(t))
		}
	}
}

// TestIngressScansAgainAfterADeliveryFailedDuringAScan: the scan under way
// may have read the item before the news.
func TestIngressScansAgainAfterADeliveryFailedDuringAScan(t *testing.T) {
	f := newLateFixture(t)
	f.clock.Set(f.clock.Now().Add(15 * time.Minute))
	f.in.pages[""] = extension.Snapshot{ScanID: "long", NextCursor: "2"}
	f.in.pages["2"] = extension.Snapshot{ScanID: "long", Complete: true}
	reconcilePage(t, f.r, "source_a")
	f.in.failure = errOverloaded
	if err := f.push("refused"); err == nil {
		t.Fatal("not refused")
	}
	f.in.failure = nil
	if result := reconcilePage(t, f.r, "source_a"); !result.Complete || f.dueIn(t) != time.Minute {
		t.Fatalf("complete %v, next scan in %s, want a minute", result.Complete, f.dueIn(t))
	}
	f.clock.Set(f.clock.Now().Add(time.Minute))
	f.scanned("after")
	if reconcilePage(t, f.r, "source_a"); f.dueIn(t) != 15*time.Minute {
		t.Fatalf("next scan in %s, want the whole interval", f.dueIn(t))
	}
}

// TestIngressKeepsAFailingScansBackoff: a source already failing is asked
// again when it was going to be.
func TestIngressKeepsAFailingScansBackoff(t *testing.T) {
	f := newLateFixture(t)
	f.in.failure = errOverloaded
	if _, err := f.r.Reconcile(context.Background(), "source_a"); err == nil {
		t.Fatal("the scan didn't fail")
	}
	backoff := f.dueIn(t)
	if err := f.push("refused"); err == nil || backoff <= 0 || f.dueIn(t) != backoff {
		t.Fatalf("next scan in %s, want its backoff, %s", f.dueIn(t), backoff)
	}
}

// TestIngressSaysWhyAnEventWasLate: each part of a slow delivery is told
// apart, and a quick one is not mentioned.
func TestIngressSaysWhyAnEventWasLate(t *testing.T) {
	f := newLateFixture(t)
	f.in.takes, f.store.takes = time.Second, 2*time.Second
	f.in.pushed = extension.PushResult{Observations: []extension.Observation{f.checks("v1")}}
	if err := f.push("quick"); err != nil || len(f.late) != 0 {
		t.Fatalf("a delivery accepted in 3 s: %v, told of %+v", err, f.late)
	}
	f.in.pushed = extension.PushResult{Observations: []extension.Observation{f.checks("v2")}}
	received := f.clock.Now()
	f.clock.Set(received.Add(4 * time.Second))
	slow := extension.Delivery{ID: "slow", ReceivedAt: received}
	if _, err := f.r.Push(context.Background(), "source_a", slow); err != nil {
		t.Fatal(err)
	}
	if len(f.late) != 1 {
		t.Fatalf("told of %+v, want one Event", f.late)
	}
	l := f.late[0]
	if l.WorkID != "builder" || l.EventType != changedFamily || l.DeliveryID != "pr/1/checks/v2" || l.Name != "source_a" || l.Scan {
		t.Errorf("told of %+v", l)
	}
	if l.After != 7*time.Second || l.Held != 4*time.Second || l.Read != time.Second || l.Stored != 2*time.Second {
		t.Errorf("told it took %s: held %s, read %s, stored %s", l.After, l.Held, l.Read, l.Stored)
	}
	// Sent again, it adds no Event, so there is none to tell of.
	if _, err := f.r.Push(context.Background(), "source_a", slow); err != nil || len(f.late) != 1 {
		t.Fatalf("sent again: %v, told of %+v", err, f.late[1:])
	}
}

// TestIngressSaysHowLongAScansNewsWentUnheard: an Event of an old item says
// when the item began, so one a scan finds is late from no earlier than the
// start of the last complete scan, which would have found it. The host is told
// whether the item is new to it or only changed (#1418).
func TestIngressSaysHowLongAScansNewsWentUnheard(t *testing.T) {
	f := newLateFixture(t)
	scan := func(id string, o extension.Observation) runtime.IngressLate {
		t.Helper()
		f.late = nil
		f.scanned(id, o)
		if r := reconcilePage(t, f.r, "source_a"); !r.Complete {
			t.Fatalf("%s: %+v", id, r)
		}
		if len(f.late) != 1 || !f.late[0].Scan {
			t.Fatalf("%s: told of %+v, want the one Event", id, f.late)
		}
		return f.late[0]
	}
	old := func(version string) extension.Observation {
		o := f.checks(version)
		o.Event.OccurredAt = ingressTime.Add(-72 * time.Hour)
		return o
	}

	f.clock.Set(f.clock.Now().Add(15 * time.Minute))
	if l := scan("an old item, new to the host", old("v1")); l.Known || l.After != 15*time.Minute {
		t.Errorf("an item from before the last scan: %+v", l)
	}
	f.clock.Set(f.clock.Now().Add(10 * time.Minute))
	if l := scan("a change to it", old("v2")); !l.Known || l.After != 10*time.Minute {
		t.Errorf("a change to an old item: %+v", l)
	}
	f.clock.Set(f.clock.Now().Add(10 * time.Minute))
	since := f.checks("v3")
	f.clock.Set(f.clock.Now().Add(4 * time.Minute))
	if l := scan("a dated change", since); !l.Known || l.After != 4*time.Minute {
		t.Errorf("a change that says when it happened: %+v", l)
	}

	// A scan that takes an hour may have read the item as it began.
	f.in.pages[""] = extension.Snapshot{ScanID: "long", NextCursor: "2", Observations: []extension.Observation{since}}
	f.in.pages["2"] = extension.Snapshot{ScanID: "long", Complete: true}
	reconcilePage(t, f.r, "source_a")
	f.clock.Set(f.clock.Now().Add(time.Hour))
	if r := reconcilePage(t, f.r, "source_a"); !r.Complete {
		t.Fatalf("the long scan: %+v", r)
	}
	f.clock.Set(f.clock.Now().Add(15 * time.Minute))
	if l := scan("after a long scan", old("v4")); !l.Known || l.After != 75*time.Minute {
		t.Errorf("a change during a long scan: %+v", l)
	}
}
