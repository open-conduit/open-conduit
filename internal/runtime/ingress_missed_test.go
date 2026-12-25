package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// busyStore's next write transactions fail with err, as those of a database
// something else holds do.
type busyStore struct {
	storage.Store
	busy int
	err  error
}

func (s *busyStore) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	if s.busy > 0 {
		s.busy--
		return s.err
	}
	return s.Store.Transact(ctx, g, fn)
}

func (s *busyStore) View(ctx context.Context, fn func(storage.Tx) error) error {
	return s.Store.(storage.Viewer).View(ctx, fn)
}

// busy puts a busyStore behind f's ingress.
func (f *lateFixture) busy(err error) *busyStore {
	s := &busyStore{Store: f.store.Store, err: err}
	f.store.Store = s
	return s
}

// TestIngressOwesAScanUntilTheStoreTakesIt: what lost a delivery may be the
// store being busy, so the scan that makes up for it can't be given up when
// the store is still busy (#1428).
func TestIngressOwesAScanUntilTheStoreTakesIt(t *testing.T) {
	ctx := context.Background()
	f := newLateFixture(t)
	store := f.busy(context.DeadlineExceeded)
	f.clock.Set(f.clock.Now().Add(5 * time.Minute))
	due := func() time.Duration { return ingressStatus(t, f.r, "source_a").NextDue.Sub(f.clock.Now()) }

	if got := f.r.Missed("source_a"); !slices.Equal(got, []string{"source_a"}) {
		t.Fatalf("scans %v", got)
	}
	store.busy = 2
	for range 2 {
		if _, err := f.r.SettleMissed(ctx); err == nil || f.r.ScansOwed() != 1 || due() != 10*time.Minute {
			t.Fatalf("while the store is busy: %v, %d owed, next scan in %s", err, f.r.ScansOwed(), due())
		}
	}
	if got, err := f.r.SettleMissed(ctx); err != nil || !slices.Equal(got, []string{"source_a"}) || f.r.ScansOwed() != 0 || due() != 0 {
		t.Fatalf("once it isn't: %v, %v, %d owed, next scan in %s, want it due", got, err, f.r.ScansOwed(), due())
	}
	if got, err := f.r.SettleMissed(ctx); err != nil || got != nil {
		t.Fatalf("with none owed: %v, %v", got, err)
	}
}

// TestIngressSpreadsTheScansItOwes: a start owes every source with a webhook
// one, and all at once they would be a burst of requests to one provider.
func TestIngressSpreadsTheScansItOwes(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		sources int
		gap     time.Duration
	}{{3, 5 * time.Second}, {60, 2 * time.Second}} {
		f := newLateFixture(t)
		f.r.Unregister("source_a")
		var names []string
		for n := range tc.sources {
			name := fmt.Sprintf("source_%02d", n)
			in := newFixtureIngress()
			in.pages[""] = extension.Snapshot{ScanID: "first", Complete: true}
			if err := f.r.Register(ctx, name, extension.Source{Namespace: "fixture/" + name, ScopeID: "scope_a"}, in, 15*time.Minute); err != nil {
				t.Fatal(err)
			}
			reconcilePage(t, f.r, name)
			names = append(names, name)
		}
		f.clock.Set(f.clock.Now().Add(5 * time.Minute))
		f.r.Missed(names...)
		if got, err := f.r.SettleMissed(ctx); err != nil || !slices.Equal(got, names) {
			t.Fatalf("settled %v, %v", got, err)
		}
		for n, name := range names {
			if due := ingressStatus(t, f.r, name).NextDue.Sub(f.clock.Now()); due != time.Duration(n)*tc.gap {
				t.Fatalf("scan %d of %d in %s, want %s", n, tc.sources, due, time.Duration(n)*tc.gap)
			}
		}
	}
}

// TestIngressOwesAScanOnlyWhereOneCanRead: no scan makes up for what a
// push-only source missed, and a source whose entry is being replaced is owed
// its scan once it is registered again.
func TestIngressOwesAScanOnlyWhereOneCanRead(t *testing.T) {
	ctx := context.Background()
	f := newLateFixture(t)
	push := newFixtureIngress()
	push.spec.Families = push.spec.Families[1:]
	if err := f.r.Register(ctx, "push_only", extension.Source{Namespace: "fixture/push", ScopeID: "scope_a"}, push, time.Minute); err != nil {
		t.Fatal(err)
	}
	f.clock.Set(f.clock.Now().Add(5 * time.Minute))
	f.r.Unregister("source_a")
	if got := f.r.Missed("push_only", "source_a"); len(got) != 0 || f.r.ScansOwed() != 0 {
		t.Fatalf("scans %v, %d owed, want none now", got, f.r.ScansOwed())
	}
	if _, err := f.r.SettleMissed(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.r.Register(ctx, "source_a", f.source, f.in, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	if f.r.ScansOwed() != 1 || f.dueIn(t) != 0 {
		t.Fatalf("registered again: next scan in %s, want it due", f.dueIn(t))
	}
}

// TestIngressKeepsADeliveryWhileTheStoreIsBusy: a transaction that couldn't
// have its turn is asked for again for as long as the delivery's caller waits,
// and no longer.
func TestIngressKeepsADeliveryWhileTheStoreIsBusy(t *testing.T) {
	f := newLateFixture(t)
	store := f.busy(storage.ErrTransient)
	f.in.pushed = extension.PushResult{Observations: []extension.Observation{f.checks("v1")}}
	store.busy = 4
	if err := f.push("kept"); err != nil || store.busy != 0 || f.r.ScansOwed() != 0 {
		t.Fatalf("a delivery while the store was busy: %v, %d refusals left", err, store.busy)
	}
	store.busy = 1 << 30
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := f.r.Push(ctx, "source_a", extension.Delivery{ID: "given up"}); err == nil || f.r.ScansOwed() != 1 {
		t.Fatalf("a caller that gave up: %v, %d scans owed", err, f.r.ScansOwed())
	}
}

// timedIngress applies a push's limit itself.
type timedIngress struct {
	*fixtureIngress
	limit time.Duration
}

func (f *timedIngress) PushWithin(_ context.Context, limit time.Duration, _ extension.Source, _ extension.Delivery) (extension.PushResult, error) {
	f.limit = limit
	return extension.PushResult{}, runtime.ErrPushTimeout
}

func TestIngressLeavesAPushsLimitToAProviderThatTimesIt(t *testing.T) {
	f := newLateFixture(t)
	timed := &timedIngress{fixtureIngress: newFixtureIngress()}
	if err := f.r.Register(context.Background(), "timed", extension.Source{Namespace: "fixture/timed", ScopeID: "scope_a"}, timed, time.Minute); err != nil {
		t.Fatal(err)
	}
	_, err := f.r.Push(context.Background(), "timed", extension.Delivery{ID: "slow"})
	if !errors.Is(err, runtime.ErrIngressProvider) || !strings.Contains(err.Error(), "no answer within 30s") || timed.limit != 30*time.Second {
		t.Fatalf("%v, given %s", err, timed.limit)
	}
}
