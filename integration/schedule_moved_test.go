package integration_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	sc "github.com/open-conduit/open-conduit/extensions/schedule"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// TestScheduleEntryMovesScope moves a schedule entry to another scope under
// its own namespace (#1286). A timed job keeps its next slot, which then
// fires in the new scope. A job that ran before the move can't be triggered
// there, since its Work holds its key in the old scope: doctor says so, it
// has no timer, and it doesn't keep a delivery from the other jobs.
func TestScheduleEntryMovesScope(t *testing.T) {
	ctx := context.Background()
	clock := &ghClock{t: utc(2026, 10, 21, 8, 0)}
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	transact := func(fn func(storage.Tx) error) {
		t.Helper()
		if err := store.Transact(ctx, storage.Guard{Now: clock.Now()}, fn); err != nil {
			t.Fatal(err)
		}
	}
	timers, err := runtime.NewTimers(store, clock.Now, runtime.TimerOptions{Recurrences: map[string]runtime.RecurrenceFunc{sc.RecurrenceKind: sc.Recurrence}})
	if err != nil {
		t.Fatal(err)
	}
	transact(func(tx storage.Tx) error {
		for _, id := range []domain.ID{"old", "new"} {
			if err := tx.PutScope(domain.Scope{ID: id, Name: string(id)}, 0); err != nil {
				return err
			}
		}
		for _, job := range []string{"ran", "ran-push"} {
			if err := tx.PutWork(domain.Work{ID: domain.ID(sc.WorkID(scNS, job)), ScopeID: "old", Kind: sc.WorkKind, State: domain.WorkReady,
				CorrelationKeys: []domain.CorrelationKey{{Source: scNS, ExternalID: sc.JobKey(job)}}}, 0); err != nil {
				return err
			}
		}
		return nil
	})
	x := sc.New()
	if err := x.Start(ctx, inproc.Host{Store: store, Now: clock.Now, Timers: timers, EventScope: runtime.EventScopeInTx,
		AcceptDerivedInTx: func(tx storage.Tx, scope, parent domain.ID, e domain.Event) (domain.AcceptedEvent, bool, error) {
			return runtime.AcceptDerivedInTx(tx, clock.Now(), runtime.CausalLimits{}, scope, parent, e)
		}}); err != nil {
		t.Fatal(err)
	}
	configure := func(scope string) {
		x.Configure(ctx, protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: scope, Type: sc.Type, Name: "jobs",
			Config: json.RawMessage(`{"namespace":"` + scNS + `","scope":"` + scope + `","jobs":[{"name":"report","cron":"0 9 * * *"},{"name":"ran","cron":"0 9 * * *"},
				{"name":"push","on":{"events":["push"]}},{"name":"ran-push","on":{"events":["push"]}}]}`)}}})
	}
	pass := func() {
		t.Helper()
		for _, task := range x.Tasks() {
			if _, err := task.Plan(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	doctor := func() (string, string) {
		c := x.Checks()[0].Run(ctx, protocol.CheckConfig{})
		return c.Code, strings.Join(c.Items, "\n")
	}
	// fired is the jobs triggered since the last call, each with its scope.
	var after uint64
	fired := func() string {
		var out []string
		transact(func(tx storage.Tx) error {
			out = nil
			all, err := tx.Events(after, 0)
			for _, a := range all {
				after = a.Sequence
				if p, ok := sc.Payload(a.Event); ok {
					out = append(out, p.Job+" in "+string(a.ScopeID))
				}
			}
			return err
		})
		return strings.Join(out, ", ")
	}
	at := func(when time.Time) string {
		clock.mu.Lock()
		clock.t = when
		clock.mu.Unlock()
		if _, err := timers.Due(ctx, 10); err != nil {
			t.Fatal(err)
		}
		return fired()
	}

	configure("old")
	if code, items := doctor(); code != "ok" || strings.Count(items, "next 2026-10-21T09:00:00Z") != 2 {
		t.Fatalf("before the move: %s\n%s", code, items)
	}
	if got := at(utc(2026, 10, 21, 9, 0)); got != "ran in old, report in old" && got != "report in old, ran in old" {
		t.Fatalf("before the move: %s", got)
	}

	clock.mu.Lock()
	clock.t = utc(2026, 10, 21, 10, 0)
	clock.mu.Unlock()
	configure("new")
	code, items := doctor()
	if code != "job_work_in_other_scope" || !strings.Contains(items, "job report: next 2026-10-22T09:00:00Z") ||
		!strings.Contains(items, "job ran: never runs here, because its Work is in scope old") || !strings.Contains(items, "job ran-push: never runs here") {
		t.Fatalf("after the move: %s\n%s", code, items)
	}
	// The next slot, and the one its firing arms, are the new scope's.
	for day := 22; day <= 23; day++ {
		if got := at(utc(2026, 10, day, 9, 0)); got != "report in new" {
			t.Fatalf("October %d after the move: %q", day, got)
		}
	}

	transact(func(tx storage.Tx) error {
		_, _, err := runtime.AcceptInTx(tx, "new", domain.Event{ID: "push-1", Type: "github.delivery", Source: "github/w", DeliveryID: "push-1", OccurredAt: clock.Now(), ReceivedAt: clock.Now(),
			Data: domain.Payload{Schema: "github.delivery.v1", Data: json.RawMessage(`{"event":"push","delivery":"1","ref":"refs/heads/main"}`)}})
		return err
	})
	pass()
	if got := fired(); got != "push in new" {
		t.Fatalf("a delivery after the move triggered %q", got)
	}

	// An entry moved back finds its job's Work where it left it.
	configure("old")
	pass()
	if code, items := doctor(); code != "ok" || strings.Contains(items, "never runs here") || !strings.Contains(items, "job ran: next 2026-10-24T09:00:00Z") {
		t.Fatalf("after moving back: %s\n%s", code, items)
	}
}
