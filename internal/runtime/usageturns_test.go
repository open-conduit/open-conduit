package runtime_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

func usageTurns(t *testing.T, s *runtime.Scheduler, work, only domain.ID, from, to string, maxRuns, maxTurns int, sees func(domain.ID) bool) string {
	t.Helper()
	runs, leftOut, _, err := s.UsageTurns(context.Background(), work, only, from, to, maxRuns, maxTurns, sees)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	if leftOut > 0 {
		out = append(out, fmt.Sprintf("%d earlier runs", leftOut))
	}
	for _, r := range runs {
		total := 0.0
		for _, u := range r.Uses {
			total += u.Amounts["usd"]
		}
		line := fmt.Sprintf("run %d %s $%v by %s:", r.Execution.Attempt, r.Execution.State, total, r.Trigger)
		if r.LeftOut > 0 {
			line += fmt.Sprintf(" %d earlier,", r.LeftOut)
		}
		for _, turn := range r.Turns {
			line += fmt.Sprintf(" [%d %s %s $%v]", turn.Turn, turn.WokenBy, turn.Attribution["model"], turn.Amounts["usd"])
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// TestUsageTurns (#1934): what one Work's runs used, turn by turn, each with the
// type of what woke it: bounded to the latest, one run alone when asked, and
// nothing of a scope the reader may not see or of other days.
func TestUsageTurns(t *testing.T) {
	ctx := context.Background()
	f := waitFixture(t, "reopen", waitOptions(true))
	d := f.Driver.(*waitDriver)
	s := d.Scheduler
	work := seedSchedulerWork(t, f, "turns")
	other := seedSchedulerWork(t, f, "turns-other")
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "turns"}
	used := func(kind domain.OutcomeKind, cost float64) extension.Result {
		tokens := uint64(100)
		return extension.Result{Outcome: domain.Outcome{Kind: kind, Summary: "what the agent said"}, Usage: extension.Usage{InputTokens: &tokens, Cost: &cost, Currency: "USD", Attribution: map[string]string{"model": "opus"}}}
	}
	attempt, err := s.Start(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	run := attempt.Lease.ExecutionID
	for i, cost := range []float64{0.25, 0.5} {
		id := domain.ID(fmt.Sprintf("turns-wait-%d", i))
		wait := domain.Wait{ID: id, Match: domain.EventMatch{Keys: []domain.CorrelationKey{key}, Types: []string{"fixture.changed"}}}
		routingRead(t, f, func(tx storage.Tx) error {
			var e error
			wait.AfterSequence, e = tx.LatestSequence()
			return e
		})
		if err = s.WaitWithResult(ctx, attempt.Lease, wait, true, used(domain.OutcomeWaiting, cost)); err != nil {
			t.Fatal(err)
		}
		wake := fmt.Sprintf("turns-wake-%d", i)
		requireAccept(t, f, wake, &key)
		requireRoute(t, d, domain.ID(wake))
		if err = d.Wake(id); err != nil {
			t.Fatal(err)
		}
		if attempt, err = s.Start(ctx, work); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.Complete(ctx, attempt.Lease, used(domain.OutcomeCompleted, 1)); err != nil {
		t.Fatal(err)
	}
	if attempt, err = s.Start(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err = s.Complete(ctx, attempt.Lease, used(domain.OutcomeCompleted, 8)); err != nil {
		t.Fatal(err)
	}
	// A run whose own record has gone keeps its figures.
	runUsed(t, f, "gone", string(work), "gone-run", "haiku", f.Clock.Now(), map[string]float64{"usd": 2})

	today := f.Clock.Now().UTC().Format(time.DateOnly)
	started := "fixture.changed"
	routingRead(t, f, func(tx storage.Tx) error {
		x, err := tx.Execution(run)
		if err != nil || x.TriggerID == "" {
			started = ""
			return err
		}
		a, err := tx.Event(x.TriggerID)
		started = a.Event.Type
		return err
	})
	whole := fmt.Sprintf("run 1 completed $1.75 by %[1]s: [1 %[1]s opus $0.25] [2 fixture.changed opus $0.5] [3 fixture.changed opus $1]", started)
	const gone = "run 0  $2 by :"
	for _, c := range []struct {
		what        string
		only        domain.ID
		from, to    string
		runs, turns int
		sees        func(domain.ID) bool
		want        string
	}{
		{"all of it", "", today, today, 10, 10, everyScope, gone + "\n" + whole},
		{"one run", run, today, today, 10, 10, everyScope, whole},
		{"the latest run", "", today, today, 1, 10, everyScope, "1 earlier runs\n" + whole},
		{"the latest two turns", run, today, today, 10, 2, everyScope, strings.Replace(whole, fmt.Sprintf(" [1 %s opus $0.25]", started), " 1 earlier,", 1)},
		{"other days", "", "2020-01-01", "2020-01-02", 10, 10, everyScope, ""},
		{"a run of other Work", attempt.Lease.ExecutionID, today, today, 10, 10, everyScope, ""},
		{"a scope that isn't seen", "", today, today, 10, 10, func(domain.ID) bool { return false }, ""},
	} {
		if got := usageTurns(t, s, work, c.only, c.from, c.to, c.runs, c.turns, c.sees); got != c.want {
			t.Errorf("%s:\n%s\nwant\n%s", c.what, got, c.want)
		}
	}
	if _, _, _, err := s.UsageTurns(ctx, "", "", today, today, 1, 1, everyScope); err == nil {
		t.Error("no Work was answered")
	}
}
