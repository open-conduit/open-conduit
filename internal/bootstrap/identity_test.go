package bootstrap

import (
	"context"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

// contradictoryEventHoldsNothing: Work waits with a timeout, and the store has
// an Event that names it and a key no Work owns (#1354). The daemon's own
// passes settle the Event, then the Work's timeout or its next input wakes it.
func contradictoryEventHoldsNothing(t *testing.T, store storage.Store, wake domain.ID) {
	ctx := context.Background()
	d, f, _ := startFixture(t, store, nil)
	c := d.current.Load()
	work := arrive(t, f, "waits")
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "waits"}
	a, err := c.scheduler.Start(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	runtimetest.Read(t, f, func(tx storage.Tx) error {
		return tx.PutTimer(domain.Timer{ID: "timeout", FireAt: f.Clock.Now().Add(time.Minute), Event: domain.Event{ID: "timed-out", Type: "core.wait.timeout", Source: "core.timer", DeliveryID: "timed-out",
			WorkID: work, CausationID: "new/waits", OccurredAt: f.Clock.Now(), ReceivedAt: f.Clock.Now()}}, 0)
	})
	if err = c.scheduler.Wait(ctx, a.Lease, domain.Wait{ID: "wait", AfterSequence: 1, TimeoutTimerID: "timeout", Match: domain.EventMatch{Keys: []domain.CorrelationKey{key}}}, false); err != nil {
		t.Fatal(err)
	}
	e := runtimetest.Event(f, "contradictory", &domain.CorrelationKey{Source: "fixture/account", ExternalID: "unowned"})
	e.WorkID = work
	runtimetest.Read(t, f, func(tx storage.Tx) error { _, _, err := tx.AcceptEvent(e); return err })

	if wake == "timed-out" {
		f.Clock.Advance(time.Minute)
	} else {
		runtimetest.RequireAccept(t, f, string(wake), &key)
	}
	d.routePending(ctx, c)
	d.pollPass(ctx, c)

	runtimetest.Read(t, f, func(tx storage.Tx) error {
		wait, err := tx.Wait("wait")
		if err != nil {
			return err
		}
		if wait.State != domain.WaitWoken || wait.WakeEventID != wake {
			t.Errorf("the wait is %s, woken by %q, want %q", wait.State, wait.WakeEventID, wake)
		}
		settled, err := tx.Event(e.ID)
		if err == nil && settled.Disposition != runtime.DispositionFailed {
			t.Errorf("the contradictory event is %+v", settled)
		}
		return err
	})
	if code := reportedCode(d, "route", e.ID); code != "" {
		t.Errorf("a settled event is still reported as %q", code)
	}
	if _, err = c.scheduler.Start(ctx, work); err != nil {
		t.Errorf("the woken Work doesn't start: %v", err)
	}
}

func reportedCode(d *daemon, kind string, id domain.ID) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reported[kind+"\x00"+string(id)]
}

func TestContradictoryEventHoldsNoWake(t *testing.T) {
	for _, wake := range []domain.ID{"timed-out", "reply"} {
		t.Run(string(wake), func(t *testing.T) {
			contradictoryEventHoldsNothing(t, runtimetest.Store(t, "direct"), wake)
		})
	}
}

func TestPostgresContradictoryEventHoldsNoWake(t *testing.T) {
	for _, wake := range []domain.ID{"timed-out", "reply"} {
		t.Run(string(wake), func(t *testing.T) {
			store, err := postgres.Backend.Open(context.Background(), postgresLocation(t))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			contradictoryEventHoldsNothing(t, store, wake)
		})
	}
}
