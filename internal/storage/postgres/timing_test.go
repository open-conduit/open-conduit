package postgres_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

// lockWaiters counts app's sessions waiting on a lock on the server.
func lockWaiters(t *testing.T, app string) int {
	t.Helper()
	return count(t, `SELECT count(*) FROM pg_stat_activity WHERE application_name=$1 AND wait_event_type='Lock'`, app)
}

// timings collects a store's reports.
type timings struct {
	mu  sync.Mutex
	got []storage.TransactionTiming
}

func (r *timings) add(x storage.TransactionTiming) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, x)
}

func (r *timings) all() []storage.TransactionTiming {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]storage.TransactionTiming(nil), r.got...)
}

// TestTimeTransactionsReportsWaitAndHold: each write transaction reports
// once, committed or not. One that queued for the writer lock another held
// reports a wait covering the time it was seen queued, and the
// writer it queued behind a hold covering the same time. After a nil
// observer nothing is reported.
func TestTimeTransactionsReportsWaitAndHold(t *testing.T) {
	testDSN(t)
	ctx := context.Background()
	s, err := postgres.Open(ctx, freshLocation(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var r timings
	s.TimeTransactions(r.add)
	guard := storage.Guard{Now: time.Unix(1, 0)}
	entered, release := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		first <- s.Transact(ctx, guard, func(storage.Tx) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	second := make(chan error, 1)
	go func() {
		second <- s.Transact(ctx, guard, func(storage.Tx) error { return errors.New("roll back") })
	}()
	// The second writer queues in this process, ahead of the server's lock.
	if !within(5*time.Second, func() bool { return postgres.QueuedWriters(s) == 1 }) {
		t.Fatal("the second writer never queued for the writer lock")
	}
	queued := time.Now()
	time.Sleep(50 * time.Millisecond)
	seen := time.Since(queued)
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err == nil {
		t.Fatal("the second transaction should have rolled back")
	}
	got := r.all()
	if len(got) != 2 {
		t.Fatalf("got %d reports, want 2: %+v", len(got), got)
	}
	var committed, rolled *storage.TransactionTiming
	for i := range got {
		if !got[i].Began {
			t.Fatalf("a transaction that got the writer reported it never began: %+v", got[i])
		}
		if got[i].Committed {
			committed = &got[i]
		} else {
			rolled = &got[i]
		}
	}
	if committed == nil || rolled == nil {
		t.Fatalf("want one committed and one rolled back: %+v", got)
	}
	if committed.Hold < seen {
		t.Errorf("the holder reports a hold of %s, under the %s it was seen holding", committed.Hold, seen)
	}
	if rolled.Wait < seen {
		t.Errorf("the queued writer reports a wait of %s, under the %s it was seen queued", rolled.Wait, seen)
	}
	s.TimeTransactions(nil)
	if err := s.Transact(ctx, guard, func(storage.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if n := len(r.all()); n != 2 {
		t.Fatalf("%d reports after the observer was removed, want 2", n)
	}
}

// TestTimeTransactionsReportsOnesThatNeverBegan: a writer whose context
// ends while it queues for the writer lock, here behind another host's
// store on the same state, still reports its wait, as never begun.
func TestTimeTransactionsReportsOnesThatNeverBegan(t *testing.T) {
	testDSN(t)
	ctx := context.Background()
	location, app := named(t, freshLocation(t))
	s, err := postgres.Open(ctx, location)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	other, err := postgres.Open(ctx, location)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var r timings
	s.TimeTransactions(r.add)
	guard := storage.Guard{Now: time.Unix(1, 0)}
	entered, release := make(chan struct{}), make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- other.Transact(ctx, guard, func(storage.Tx) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	queued, cancel := context.WithCancel(ctx)
	defer cancel()
	gaveUp := make(chan error, 1)
	go func() { gaveUp <- s.Transact(queued, guard, func(storage.Tx) error { return nil }) }()
	// Both stores name their sessions alike: the queued one is the only
	// session waiting on a lock.
	if !within(5*time.Second, func() bool { return lockWaiters(t, app) == 1 }) {
		t.Fatal("the writer never queued for the writer lock")
	}
	cancel()
	if err := <-gaveUp; err == nil {
		t.Fatal("the cancelled writer committed")
	}
	close(release)
	if err := <-holder; err != nil {
		t.Fatal(err)
	}
	got := r.all()
	if len(got) != 1 {
		t.Fatalf("got %d reports, want 1: %+v", len(got), got)
	}
	if x := got[0]; x.Began || x.Committed || x.Hold != 0 || x.Wait <= 0 {
		t.Fatalf("a transaction that never began reported %+v", x)
	}
}
