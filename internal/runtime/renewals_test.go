package runtime_test

import (
	"context"
	"errors"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

// gatedStore counts transactions and holds the first until open is closed.
type gatedStore struct {
	storage.Store
	open  chan struct{}
	began chan struct{}
	n     atomic.Int32
}

func (g *gatedStore) Transact(ctx context.Context, guard storage.Guard, fn func(storage.Tx) error) error {
	if g.n.Add(1) == 1 {
		close(g.began)
		<-g.open
	}
	return g.Store.Transact(ctx, guard, fn)
}

// TestRenewalsQueuedBehindOneShareATransaction: renewals that arrive while
// one is being written are written together in the next transaction, and a
// lease lost among them fails only its own renewal (#1033).
func TestRenewalsQueuedBehindOneShareATransaction(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	mem := runtimetest.Store(t, "connection")
	refs := map[domain.ID]domain.LeaseRef{}
	if err := mem.Transact(context.Background(), storage.Guard{Now: now}, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "scope", Name: "scope"}, 0); err != nil {
			return err
		}
		for _, id := range []domain.ID{"first", "second", "lost"} {
			if err := tx.PutWork(domain.Work{ID: "work-" + id, Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady}, 0); err != nil {
				return err
			}
			if _, _, err := tx.AcceptEvent(domain.Event{ID: "trigger-" + id, Type: "test.changed.v1", Source: "test", DeliveryID: string(id), OccurredAt: now, ReceivedAt: now}); err != nil {
				return err
			}
			if err := tx.PutExecution(domain.Execution{ID: id, WorkID: "work-" + id, ExecutorBinding: "shell", Attempt: 1, State: domain.ExecutionPending, TriggerID: "trigger-" + id}, 0); err != nil {
				return err
			}
			ref, err := tx.Claim(id, "owner", time.Minute)
			if err != nil {
				return err
			}
			refs[id] = ref
		}
		return tx.Release(refs["lost"])
	}); err != nil {
		t.Fatal(err)
	}
	store := &gatedStore{Store: mem, open: make(chan struct{}), began: make(chan struct{})}
	s := runtime.RenewingScheduler(store, func() time.Time { return now }, 2*time.Minute)
	results := map[domain.ID]error{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	renew := func(id domain.ID) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := s.Renew(context.Background(), refs[id])
			mu.Lock()
			results[id] = err
			mu.Unlock()
		}()
	}
	renew("first")
	<-store.began
	renew("second")
	renew("lost")
	for queued := 0; queued < 2; {
		queued = s.QueuedRenewals()
		goruntime.Gosched()
	}
	close(store.open)
	wg.Wait()
	if results["first"] != nil || results["second"] != nil || !errors.Is(results["lost"], storage.ErrLeaseLost) {
		t.Fatalf("renewals = %v, want the lost lease's alone refused", results)
	}
	if n := store.n.Load(); n != 2 {
		t.Fatalf("three renewals took %d transactions, want 2: the first, then the two queued behind it together", n)
	}
	if err := mem.Transact(context.Background(), storage.Guard{Now: now}, func(tx storage.Tx) error {
		x, err := tx.Execution("second")
		if err == nil && !x.Lease.ExpiresAt.Equal(now.Add(2*time.Minute)) {
			err = errors.New("the second lease was not renewed: expires " + x.Lease.ExpiresAt.String())
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
