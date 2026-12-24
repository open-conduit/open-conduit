package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// refuse starts work and has provider refuse it for capacity.
func refuse(t *testing.T, s *runtime.Scheduler, work domain.ID, r extension.NoCapacityError) {
	t.Helper()
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	if err = runtime.HoldForCapacity(context.Background(), s, a.Lease, &r); err != nil {
		t.Fatal(err)
	}
}

// capacityNotices are the capacity Events in work's history, by type.
func capacityNotices(t *testing.T, f conformance.RuntimeFixture, work domain.ID) map[string][]runtime.CapacityNotice {
	t.Helper()
	var out map[string][]runtime.CapacityNotice
	routingRead(t, f, func(tx storage.Tx) error {
		out = map[string][]runtime.CapacityNotice{} // A rerun starts again.
		events, err := tx.WorkEvents(work, 0, 0)
		if err != nil {
			return err
		}
		for _, a := range events {
			if a.Event.Type != domain.EventCapacityHeld && a.Event.Type != domain.EventCapacityReleased {
				continue
			}
			var n runtime.CapacityNotice
			if err = json.Unmarshal(a.Event.Data.Data, &n); err != nil {
				return err
			}
			out[a.Event.Type] = append(out[a.Event.Type], n)
		}
		return nil
	})
	return out
}

// TestWakeCapacityWakesWhatTheProviderSaidItWould (#1294): the holds that end
// are the longest waiting's, as many as were freed, and only those a freed
// container of that provider may help. Its history says why, and its Timer
// goes with the hold.
func TestWakeCapacityWakesWhatTheProviderSaidItWould(t *testing.T) {
	ctx := context.Background()
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	s := newTestScheduler(t, f, schedulerDefaultOptions(f, executor))
	inUse := extension.NoCapacityError{Reason: "every runner is busy", InUse: true, Provider: "pool"}
	quota, other, executors := inUse, inUse, extension.NoCapacityError{Reason: "at its limit", Executor: true}
	quota.InUse, other.Provider = false, "another"
	// In the order they arrive; the IDs of what waits sort the other way.
	works := map[string]domain.ID{}
	for _, w := range []struct {
		name    string
		refusal extension.NoCapacityError
	}{{"quota", quota}, {"other", other}, {"executor", executors}, {"z", inUse}, {"y", inUse}, {"x", inUse}} {
		works[w.name] = seedSchedulerWork(t, f, w.name)
		refuse(t, s, works[w.name], w.refusal)
	}

	woken, err := s.WakeCapacity(ctx, "pool", 2)
	if err != nil || !slices.Equal(woken, []domain.ID{works["z"], works["y"]}) {
		t.Fatalf("woken %v %v, want z then y", woken, err)
	}
	for name, work := range works {
		var held bool
		var armed bool
		routingRead(t, f, func(tx storage.Tx) error {
			var e error
			if _, held, e = runtime.HoldInTx(tx, work); e != nil {
				return e
			}
			_, e = tx.Timer(domain.ID("capacity/" + string(work)))
			armed = e == nil
			if errors.Is(e, storage.ErrNotFound) {
				return nil
			}
			return e
		})
		if want := !slices.Contains(woken, work); held != want || armed != want {
			t.Errorf("%s: held %v with its Timer armed %v, want %v", name, held, armed, want)
		}
	}
	if got := capacityNotices(t, f, works["z"])[domain.EventCapacityReleased]; len(got) != 1 || got[0].Reason != "A container was freed. Trying for container capacity again." || got[0].Refusals != 1 || got[0].Execution == "" {
		t.Fatalf("the history says %+v", got)
	}
	if woken, err = s.WakeCapacity(ctx, "pool", 5); err != nil || !slices.Equal(woken, []domain.ID{works["x"]}) {
		t.Fatalf("woken %v %v, want the one left", woken, err)
	}
	// Woken Work can start.
	if _, err = s.Claim(ctx, works["z"]); err != nil {
		t.Fatal(err)
	}
}

// TestADrainWakesNothing: nothing starts while the daemon drains, so a hold
// stays for the daemon that starts Work next.
func TestADrainWakesNothing(t *testing.T) {
	ctx := context.Background()
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	s := newTestScheduler(t, f, schedulerDefaultOptions(f, executor))
	work := seedSchedulerWork(t, f, "drained")
	refuse(t, s, work, extension.NoCapacityError{InUse: true, Provider: "pool"})
	beginDrain(t, f, "/state")
	if woken, err := s.WakeCapacity(ctx, "pool", 1); err != nil || len(woken) != 0 {
		t.Fatalf("woken %v %v during a drain", woken, err)
	}
	if err := f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
		_, err := runtime.EndDrainInTx(tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if woken, err := s.WakeCapacity(ctx, "pool", 1); err != nil || !slices.Equal(woken, []domain.ID{work}) {
		t.Fatalf("control: woken %v %v once it is over", woken, err)
	}
}

// TestARefusedWakeCostsNothing: a try made before its time leaves the count
// of refusals as it was, and its next time no later. The control: one made at
// its time counts, and backs off.
func TestARefusedWakeCostsNothing(t *testing.T) {
	ctx := context.Background()
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	s := newTestScheduler(t, f, schedulerDefaultOptions(f, executor))
	timers, err := runtime.NewTimers(f.Store, f.Clock.Now, runtime.TimerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	work := seedSchedulerWork(t, f, "patient")
	inUse := extension.NoCapacityError{Reason: "every runner is busy", InUse: true, Provider: "pool"}
	last := func() runtime.CapacityNotice {
		t.Helper()
		held := capacityNotices(t, f, work)[domain.EventCapacityHeld]
		return held[len(held)-1]
	}
	refuse(t, s, work, inUse)
	due := f.Clock.Now().Add(30 * time.Second)
	hint := func(d time.Duration) *time.Time { at := f.Clock.Now().Add(d); return &at }
	for n, hinted := range []time.Duration{0, 0, time.Minute, 0} {
		f.Clock.Advance(5 * time.Second)
		if woken, err := s.WakeCapacity(ctx, "pool", 1); err != nil || len(woken) != 1 {
			t.Fatalf("woken %v %v", woken, err)
		}
		again := inUse
		if hinted != 0 {
			again.RetryAt = hint(hinted)
		}
		refuse(t, s, work, again)
		if got := last(); got.Refusals != 1 || !got.RetryAt.Equal(due) {
			t.Fatalf("wake %d: %d refusals, next at %v; want 1 at %v", n+1, got.Refusals, got.RetryAt, due)
		}
	}
	// A provider that now says sooner is taken at its word.
	f.Clock.Advance(time.Second)
	if _, err = s.WakeCapacity(ctx, "pool", 1); err != nil {
		t.Fatal(err)
	}
	sooner := inUse
	sooner.RetryAt = hint(6 * time.Second)
	refuse(t, s, work, sooner)
	if got := last(); got.Refusals != 1 || !got.RetryAt.Equal(*sooner.RetryAt) {
		t.Fatalf("%d refusals, next at %v; want 1 at %v", got.Refusals, got.RetryAt, sooner.RetryAt)
	}

	f.Clock.Advance(6 * time.Second)
	if _, err = s.Poll(ctx, timers, 10); err != nil {
		t.Fatal(err)
	}
	refuse(t, s, work, inUse)
	if got, want := last(), f.Clock.Now().Add(time.Minute); got.Refusals != 2 || !got.RetryAt.Equal(want) {
		t.Fatalf("control: %d refusals, next at %v; want 2 at %v", got.Refusals, got.RetryAt, want)
	}
}
