package runtime_test

import (
	"context"
	"errors"
	goruntime "runtime"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

// TestRenewalsAskedInTimeOutliveAStalledWriter: when the store's writer is
// held for longer than a lease, every renewal its holder asked for while it
// still had the lease is honoured, for a whole lease from when it is
// written, not only the one that got to the store first (#1130). The
// controls, in the same batch: one asked for after its lease had run out,
// and one whose lease another holder claimed during the stall, are refused.
func TestRenewalsAskedInTimeOutliveAStalledWriter(t *testing.T) {
	const lease = time.Minute
	start := time.Date(2026, 12, 21, 21, 0, 0, 0, time.UTC)
	mem := runtimetest.Store(t, "connection")
	refs := map[domain.ID]domain.LeaseRef{}
	if err := mem.Transact(context.Background(), storage.Guard{Now: start}, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "scope", Name: "scope"}, 0); err != nil {
			return err
		}
		for _, id := range []domain.ID{"first", "second", "third", "late", "taken"} {
			if err := tx.PutWork(domain.Work{ID: "work-" + id, Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady}, 0); err != nil {
				return err
			}
			if _, _, err := tx.AcceptEvent(domain.Event{ID: "trigger-" + id, Type: "test.changed.v1", Source: "test", DeliveryID: string(id), OccurredAt: start, ReceivedAt: start}); err != nil {
				return err
			}
			if err := tx.PutExecution(domain.Execution{ID: id, WorkID: "work-" + id, ExecutorBinding: "shell", Attempt: 1, State: domain.ExecutionPending, TriggerID: "trigger-" + id}, 0); err != nil {
				return err
			}
			ref, err := tx.Claim(id, "owner", lease)
			if err != nil {
				return err
			}
			refs[id] = ref
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	now := start
	at := func(after time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = start.Add(after)
	}
	store := &gatedStore{Store: mem, open: make(chan struct{}), began: make(chan struct{})}
	s := runtime.RenewingScheduler(store, func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}, lease)
	results := map[domain.ID]error{}
	var rmu sync.Mutex
	var wg sync.WaitGroup
	queued := 0
	renew := func(id domain.ID, first bool) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := s.Renew(context.Background(), refs[id])
			rmu.Lock()
			results[id] = err
			rmu.Unlock()
		}()
		if first {
			<-store.began
			return
		}
		// Asked at the clock's time now, before it moves on.
		for queued++; s.QueuedRenewals() < queued; {
			goruntime.Gosched()
		}
	}
	at(20 * time.Second)
	renew("first", true)
	at(25 * time.Second)
	renew("second", false)
	renew("taken", false)
	at(59 * time.Second)
	renew("third", false)
	at(90 * time.Second)
	renew("late", false)
	if err := mem.Transact(context.Background(), storage.Guard{Now: start.Add(2 * time.Minute)}, func(tx storage.Tx) error {
		_, err := tx.Claim("taken", "successor", time.Hour)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	at(5 * time.Minute)
	close(store.open)
	wg.Wait()
	for _, id := range []domain.ID{"first", "second", "third"} {
		if results[id] != nil {
			t.Errorf("%s asked while it held its lease and got %v", id, results[id])
		}
	}
	for _, id := range []domain.ID{"late", "taken"} {
		if !errors.Is(results[id], storage.ErrLeaseLost) {
			t.Errorf("%s was renewed (%v), want its lease lost", id, results[id])
		}
	}
	if err := mem.Transact(context.Background(), storage.Guard{Now: start.Add(5 * time.Minute)}, func(tx storage.Tx) error {
		for _, id := range []domain.ID{"first", "second", "third"} {
			x, err := tx.Execution(id)
			if err != nil {
				return err
			}
			if want := start.Add(5*time.Minute + lease); !x.Lease.ExpiresAt.Equal(want) {
				t.Errorf("%s expires %s, want a whole lease from the write: %s", id, x.Lease.ExpiresAt, want)
			}
		}
		x, err := tx.Execution("taken")
		if err == nil && x.Lease.Owner != "successor" {
			t.Errorf("the successor's lease went to %s", x.Lease.Owner)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
