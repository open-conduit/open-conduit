package integration_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/storage"
)

// The retention pass deletes the idempotency records that have expired, in
// pieces of the limit, and leaves the rest to answer replays.
func TestManagementIdempotencySweep(t *testing.T) {
	h := newManagementHarness(t)
	ctx := context.Background()
	c := h.operatorClient()
	submit := func(key string) {
		t.Helper()
		if _, err := c.SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.requested", DeliveryID: key}, key); err != nil {
			t.Fatal(err)
		}
	}
	records := func() (n int) {
		t.Helper()
		if err := storage.View(ctx, h.store, h.clock.Now(), func(tx storage.Tx) error {
			rows, err := tx.List("core.management.idempotency", "")
			n = len(rows)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	sweep := func(want int) {
		t.Helper()
		pauses := 0
		n, err := h.server.SweepIdempotency(ctx, 2, func(context.Context) error { pauses++; return nil })
		if err != nil || n != want {
			t.Fatalf("swept %d, want %d: %v", n, want, err)
		}
		if pauses < 15 {
			t.Fatalf("rested %d times", pauses)
		}
	}
	for i := range 40 {
		submit(fmt.Sprintf("old-%d", i))
	}
	h.clock.Advance(24 * time.Hour)
	submit("new")
	if n := records(); n != 41 {
		t.Fatalf("%d records", n)
	}
	h.clock.Advance(29*24*time.Hour - time.Second)
	sweep(0)
	h.clock.Advance(time.Second)
	submit("old-0") // reused once expired, so its record is live again
	sweep(39)
	if n := records(); n != 2 {
		t.Fatalf("%d records left, want the two live ones", n)
	}
	submit("new")
	if n := records(); n != 2 {
		t.Fatalf("a replay made another record: %d", n)
	}
	stopped := fmt.Errorf("stopped")
	if _, err := h.server.SweepIdempotency(ctx, 2, func(context.Context) error { return stopped }); err != stopped {
		t.Fatalf("a refused pause didn't end the sweep: %v", err)
	}
}
