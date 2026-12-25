package bootstrap

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// eventProps keeps each captured event with its properties.
type eventProps struct {
	mu     sync.Mutex
	events []map[string]any
}

func (c *eventProps) Capture(_ context.Context, _, name string, _ time.Time, props map[string]any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]any{"name": name}
	for k, v := range props {
		out[k] = v
	}
	c.events = append(c.events, out)
	return nil
}

// Ten requests in a row that are too large make one report for their mount,
// which counts them, a minute after the first; doctor counts them at once. A
// stop reports what is left.
func TestOversizedWebhooksAreReportedTogether(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	d := tunnelDaemon()
	d.now = func() time.Time { return now }
	var log syncBuffer
	d.log = slog.New(slog.NewTextHandler(&log, nil))
	events := &eventProps{}
	d.telemetry.primary = events
	ctx := context.Background()
	for i := range 10 {
		length := int64(-1)
		if i == 3 {
			length = 2 << 20
		}
		d.webhookOversized("schedule", "/schedule/eng/jobs", 1<<20, length)
		now = now.Add(time.Second)
		d.reportOversized(ctx, d.takeOversized(false))
	}
	if log.String() != "" || len(events.events) != 0 {
		t.Fatalf("reported within the minute: %q, %v", log.String(), events.events)
	}
	if detail := d.webhookCheckDetail(); !strings.Contains(detail, "10 refused as too large, last to /schedule/eng/jobs") {
		t.Fatalf("doctor: %s", detail)
	}
	now = now.Add(oversizedReportEvery)
	d.reportOversized(ctx, d.takeOversized(false))
	d.reportOversized(ctx, d.takeOversized(false))
	if out := log.String(); strings.Count(out, "webhook requests refused") != 1 || !strings.Contains(out, "refused=10") || !strings.Contains(out, "path=/schedule/eng/jobs") {
		t.Fatalf("log %q", out)
	}
	want := map[string]any{"name": "webhooks.body_too_large", "extension": "schedule", "path": "/schedule/eng/jobs", "limit": int64(1 << 20), "refused": 10, "length": int64(2 << 20)}
	if len(events.events) != 1 || len(events.events[0]) != len(want) {
		t.Fatalf("events %v", events.events)
	}
	for k, v := range want {
		if events.events[0][k] != v {
			t.Errorf("event %s is %v, want %v", k, events.events[0][k], v)
		}
	}
	// Each mount has its own report, and one whose request declared no
	// length says none.
	d.webhookOversized("github", "/github/app", 10<<20, -1)
	d.webhookOversized("schedule", "/schedule/eng/jobs", 1<<20, -1)
	d.reportOversized(ctx, d.takeOversized(true))
	if len(events.events) != 3 || events.events[1]["path"] != "/github/app" || events.events[2]["path"] != "/schedule/eng/jobs" || events.events[2]["refused"] != 1 {
		t.Fatalf("at the stop: %v", events.events)
	}
	if _, ok := events.events[1]["length"]; ok {
		t.Fatalf("a length nobody declared: %v", events.events[1])
	}
}
