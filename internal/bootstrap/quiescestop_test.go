package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

// stoppingDaemon is quietDaemon with its store behind the stop fence, as
// Serve composes it, and a host loop whose end is counted.
func stoppingDaemon(f conformance.RuntimeFixture, stops *int) *daemon {
	d := quietDaemon(f)
	d.owner = "open-conduit/test"
	d.fence = &stopFence{}
	d.coord = d.fence.wrap(f.Store)
	d.requestStop = func() { *stops++ }
	return d
}

// quietUntilTimeout leaves f quiescent until a Wait's timeout an hour out,
// and returns when that is.
func quietUntilTimeout(t *testing.T, f conformance.RuntimeFixture, d *daemon) time.Time {
	t.Helper()
	ctx := context.Background()
	parkWork(t, f, time.Hour)
	d.dutyRan(ctx, dutyRetention, f.Clock.Now().Add(2*time.Hour))
	q, err := d.quiescence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !q.Quiescent || q.Until == nil {
		t.Fatalf("fixture not quiescent: %+v", q)
	}
	return *q.Until
}

// acceptThrough accepts an Event through d's store, as a package task's
// reconcile does through the host.
func acceptThrough(d *daemon, f conformance.RuntimeFixture, id string) error {
	return d.coord.Transact(context.Background(), storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
		_, _, err := tx.AcceptEvent(runtimetest.Event(f, id, &quietKey))
		return err
	})
}

// staleStop says what is wrong with the recorded stop, judged by the state
// a daemon started on the same store finds: a recorded stop must name the
// time that state is next due, and that state must be quiescent.
func staleStop(t *testing.T, f conformance.RuntimeFixture) string {
	t.Helper()
	fresh, err := quietDaemon(f).quiescence(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r := fresh.LastStop
	switch {
	case r == nil:
		return ""
	case !fresh.Quiescent:
		return "the daemon stopped with work in flight it hadn't seen"
	case (r.Until == nil) != (fresh.Until == nil) || r.Until != nil && !r.Until.Equal(*fresh.Until):
		return "the recorded time isn't when the state is next due"
	}
	return ""
}

// readThenStop is the stop without the fence: it reads quiescence, lets the
// window pass, and records what it read. It is the negative control.
func readThenStop(t *testing.T, d *daemon, window func()) {
	t.Helper()
	ctx := context.Background()
	q, err := d.quiescence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	window()
	raw, _ := json.Marshal(management.QuiescenceStopRecord{StoppedAt: d.now(), Until: q.Until, Next: q.Next, Obligations: q.Obligations})
	if err = d.coord.Transact(ctx, storage.Guard{Now: d.now()}, func(tx storage.Tx) error {
		return tx.Put(stopNamespace, stopKey, raw)
	}); err != nil {
		t.Fatal(err)
	}
}

// A package task accepts an Event between the stop request and the exit.
// The stop either sees it, and stays up, or has already been recorded, and
// the Event is refused for the next start: never a stop with a stale time.
// Reading quiescence and then stopping records a stale time.
func TestStopWhileQuiescentNeverRecordsAStaleTime(t *testing.T) {
	ctx := context.Background()
	t.Run("before the fence", func(t *testing.T) {
		f := quietFixture(t)
		var stops int
		d := stoppingDaemon(f, &stops)
		quietUntilTimeout(t, f, d)
		d.beforeFence = func() {
			if err := acceptThrough(d, f, "delivery/late"); err != nil {
				t.Fatalf("accept before the fence: %v", err)
			}
		}
		out, err := d.stopIfQuiescent(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if out.Stopped || stops != 0 || !slices.ContainsFunc(out.Quiescence.Reasons, func(r runtime.QuiescenceReason) bool { return r.Code == runtime.QuiescentUnroutedEvent }) {
			t.Fatalf("stop with an Event just accepted: stopped %v, loop ended %d times, reasons %+v", out.Stopped, stops, out.Quiescence.Reasons)
		}
		if why := staleStop(t, f); why != "" {
			t.Fatal(why)
		}
		// Refused, it opens again: the daemon takes writes and deliveries.
		if err = acceptThrough(d, f, "delivery/after"); err != nil || d.health.stopped.Load() {
			t.Fatalf("after a refused stop: accept %v, still stopping %v", err, d.health.stopped.Load())
		}
	})
	t.Run("after the stop", func(t *testing.T) {
		f := quietFixture(t)
		var stops int
		d := stoppingDaemon(f, &stops)
		until := quietUntilTimeout(t, f, d)
		out, err := d.stopIfQuiescent(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !out.Stopped || stops != 1 || out.Record == nil || out.Record.Until == nil || !out.Record.Until.Equal(until) {
			t.Fatalf("quiescent daemon: %+v, loop ended %d times; want stopped until %v", out, stops, until)
		}
		if err = acceptThrough(d, f, "delivery/late"); !errors.Is(err, storage.ErrInstanceFenced) {
			t.Fatalf("accept after the stop: %v, want it refused", err)
		}
		if why := staleStop(t, f); why != "" {
			t.Fatal(why)
		}
		if _, err = d.stopIfQuiescent(ctx, nil); !errors.Is(err, storage.ErrConflict) {
			t.Fatalf("second stop: %v, want a conflict", err)
		}
	})
	t.Run("negative control: read then stop", func(t *testing.T) {
		f := quietFixture(t)
		d := quietDaemon(f)
		quietUntilTimeout(t, f, d)
		readThenStop(t, d, func() {
			if err := acceptThrough(d, f, "delivery/late"); err != nil {
				t.Fatal(err)
			}
		})
		if staleStop(t, f) == "" {
			t.Fatal("a stop read before the Event passed the check")
		}
	})
}

// Work another process is doing for the daemon keeps it up: a task run or a
// delivery under way commits what it finds after the answer.
func TestStopWaitsOutTaskRunsAndDeliveries(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		code string
		busy func(*daemon)
	}{
		{"package_task_running", func(d *daemon) { d.external.running = map[string]bool{"github/reconcile": true} }},
		{"ingress_reading", func(d *daemon) { d.workers.ingress = map[string]bool{"linear": true} }},
		{"delivery_in_progress", func(d *daemon) { d.hooks.inflight.Add(1) }},
		{"missed_scan_owed", func(d *daemon) { scannedSource(t, d); d.ingress.Missed("desk/main") }},
	} {
		t.Run(c.code, func(t *testing.T) {
			f := quietFixture(t)
			var stops int
			d := stoppingDaemon(f, &stops)
			quietUntilTimeout(t, f, d)
			c.busy(d)
			out, err := d.stopIfQuiescent(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if out.Stopped || stops != 0 || !slices.ContainsFunc(out.Quiescence.Reasons, func(r runtime.QuiescenceReason) bool { return r.Code == c.code }) {
				t.Fatalf("stopped %v with %s under way: %+v", out.Stopped, c.code, out.Quiescence.Reasons)
			}
		})
	}
}

// A delivery that arrives once the daemon is stopping is refused with 503,
// so the forwarder retries it after the next start.
func TestDeliveriesWhileStoppingAreRefused(t *testing.T) {
	d := &daemon{}
	d.health.stopped.Store(true)
	rec := httptest.NewRecorder()
	d.webhookHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/github", nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("delivery while stopping: %d, want 503 with Retry-After", rec.Code)
	}
	if d.hooks.inflight.Load() != 0 {
		t.Fatalf("refused delivery still counted: %d", d.hooks.inflight.Load())
	}
}

// A quiescent daemon stops; started again, its quiescence answer names the
// time it recorded, and when that comes its timer fires once.
func TestStoppedDaemonRestartsAtTheRecordedTime(t *testing.T) {
	ctx := context.Background()
	f := quietFixture(t)
	var stops int
	d := stoppingDaemon(f, &stops)
	quietUntilTimeout(t, f, d)
	out, err := d.stopIfQuiescent(ctx, nil)
	if err != nil || !out.Stopped || out.Record.Until == nil {
		t.Fatalf("stop: %+v, %v", out, err)
	}
	recorded := *out.Record.Until

	restarted := stoppingDaemon(f, &stops)
	q, err := restarted.quiescence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !q.Quiescent || q.Until == nil || !q.Until.Equal(recorded) || q.LastStop == nil || !q.LastStop.Until.Equal(recorded) || q.LastStop.Instance != d.owner {
		t.Fatalf("restarted answer %+v, want quiescent until the recorded %v", q, recorded)
	}

	f.Clock.Advance(recorded.Sub(f.Clock.Now()))
	timers, err := runtime.NewTimers(restarted.coord, f.Clock.Now, runtime.TimerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s := f.Driver.(*runtimetest.WaitDriver).Scheduler
	for range 2 {
		if _, err = s.PollClaims(ctx, timers, passLimit); err != nil {
			t.Fatal(err)
		}
	}
	var fired int
	runtimetest.Read(t, f, func(tx storage.Tx) error {
		fired = 0 // the callback may run again
		all, e := tx.Events(0, 0)
		for _, a := range all {
			if a.Event.ID == "timeout/quiet" {
				fired++
			}
		}
		return e
	})
	if fired != 1 {
		t.Fatalf("the timeout fired %d times after the restart, want once", fired)
	}
}

// A start that dies before its first pass still leaves the last stop's
// record out of date: the start is on record before anything else writes.
// The stopping daemon's own start doesn't count against its record.
func TestAStartOutdatesTheLastStop(t *testing.T) {
	ctx := context.Background()
	f := quietFixture(t)
	var stops int
	d := stoppingDaemon(f, &stops)
	if err := d.markStart(ctx); err != nil {
		t.Fatal(err)
	}
	quietUntilTimeout(t, f, d)
	if out, err := d.stopIfQuiescent(ctx, nil); err != nil || !out.Stopped {
		t.Fatalf("stop: %+v, %v", out, err)
	}
	since := func() *time.Time {
		var at *time.Time
		runtimetest.Read(t, f, func(tx storage.Tx) error {
			stop, err := lastStopInTx(tx)
			if err != nil {
				return err
			}
			at, err = startedSince(tx, stop)
			return err
		})
		return at
	}
	if at := since(); at != nil {
		t.Fatalf("the stopping daemon's own start outdated its record: %v", at)
	}
	next := stoppingDaemon(f, &stops)
	next.owner = "open-conduit/next"
	if err := next.markStart(ctx); err != nil {
		t.Fatal(err)
	}
	// It writes nothing more: no pass, no startup cost.
	if at := since(); at == nil {
		t.Fatal("a start that wrote nothing after opening left the last stop current")
	}
}

// The count of refused credentials the audit ledger left out is written once
// their minute is over, and by a stop before its fence closes, which would
// refuse it.
func TestRefusalsLeftOutAreRecorded(t *testing.T) {
	ctx := context.Background()
	f := quietFixture(t)
	var stops int
	d := stoppingDaemon(f, &stops)
	quietUntilTimeout(t, f, d)
	now := f.Clock.Now()
	d.refusals = management.NewRefusalAudit(func() time.Time { return now })
	flood := func(more int) {
		for i := range management.RefusalAuditLimit + more {
			d.refusals.Admit(fmt.Sprint("client-", i))
		}
	}
	counts := func() []string {
		t.Helper()
		var out []string
		runtimetest.Read(t, f, func(tx storage.Tx) error {
			out = nil // the read may run again
			records, err := tx.AuditRecords(0, 1000)
			for _, r := range records {
				if r.Action == management.AuditActionRefusals {
					out = append(out, r.Detail["count"])
				}
			}
			return err
		})
		return out
	}
	flood(7)
	d.recordRefusals(ctx, false)
	if got := counts(); len(got) != 0 {
		t.Fatalf("counted within the minute: %v", got)
	}
	now = now.Add(management.AuthFailureWindow)
	d.recordRefusals(ctx, false)
	d.recordRefusals(ctx, false)
	if got := counts(); !slices.Equal(got, []string{"7"}) {
		t.Fatalf("after the minute: %v, want one count of 7", got)
	}
	flood(3)
	if out, err := d.stopIfQuiescent(ctx, nil); err != nil || !out.Stopped {
		t.Fatalf("stop: %+v %v", out, err)
	}
	if got := counts(); !slices.Equal(got, []string{"7", "3"}) {
		t.Fatalf("after the stop: %v, want a count of 3 more", got)
	}

	// A write that fails keeps the count for the next pass.
	now = now.Add(management.AuthFailureWindow)
	flood(5)
	if err := d.refusals.Record(ctx, d.coord, true); err == nil {
		t.Fatal("the closed fence took a write")
	}
	if err := d.refusals.Record(ctx, f.Store, true); err != nil {
		t.Fatal(err)
	}
	if got := counts(); !slices.Equal(got, []string{"7", "3", "5"}) {
		t.Fatalf("after a failed write: %v, want its count of 5 kept", got)
	}
}
