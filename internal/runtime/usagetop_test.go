package runtime_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// runUsed puts the record of a turn of a run in the feed.
func runUsed(t *testing.T, f conformance.RuntimeFixture, id, work, run, model string, ended time.Time, amounts map[string]float64) {
	t.Helper()
	scope := usageScope(t, f)
	data, _ := json.Marshal(domain.UsageRecord{Work: work, Execution: run, Scope: string(scope), Binding: "agent", Executor: "fake", EndedAt: &ended, Amounts: amounts, Attribution: map[string]string{"model": model}})
	usageEvent(t, f, scope, id, data)
}

func usageTop(t *testing.T, s *runtime.Scheduler, from, to string, n int, sees func(domain.ID) bool) (string, bool) {
	t.Helper()
	work, runs, behind, err := s.UsageTop(context.Background(), from, to, []string{"usd", "tokens"}, n, sees)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for i, list := range [][]runtime.UsageOf{work, runs} {
		for _, u := range list {
			var uses []string
			for _, use := range u.Uses {
				if use.Day != "" {
					t.Errorf("a use over several days says it was on %s", use.Day)
				}
				uses = append(uses, fmt.Sprintf("%s x%d $%v", use.Attribution["model"], use.Turns, use.Amounts["usd"]))
			}
			name := string(u.WorkID)
			if i == 1 {
				name = string(u.ExecutionID) + " of " + name
			} else {
				name += fmt.Sprintf(" in %d", u.Runs)
			}
			out = append(out, name+": "+strings.Join(uses, " + "))
		}
	}
	return strings.Join(out, "\n"), behind
}

// TestUsageTop (#1835): the Work and the runs that used the most, added up over
// their turns, their days and what each turn ran on, and the same before the
// records are counted, between two pages and after. The install had counted its
// days before it counted runs, so the runs start from the oldest record.
func TestUsageTop(t *testing.T) {
	ctx := context.Background()
	f := waitFixture(t, "reopen", waitOptions(true))
	s := f.Driver.(*waitDriver).Scheduler
	first, next := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	usd := func(v float64) map[string]float64 { return map[string]float64{"usd": v, "tokens": 10} }
	runUsed(t, f, "u1", "long", "long-1", "opus", first, usd(1))
	runUsed(t, f, "u2", "long", "long-1", "opus", next, usd(2))
	runUsed(t, f, "u3", "long", "long-1", "haiku", next, usd(0.5))
	runUsed(t, f, "u4", "dear", "dear-1", "opus", next, usd(3))
	runUsed(t, f, "u5", "long", "long-2", "opus", next, usd(1))
	// Tokens with no cost come after every cost, and minutes are neither.
	runUsed(t, f, "u6", "few", "few-1", "gpt", next, map[string]float64{"tokens": 10})
	runUsed(t, f, "u7", "many", "many-1", "gpt", next, map[string]float64{"tokens": 9000})
	runUsed(t, f, "u8", "shell", "shell-1", "", next, map[string]float64{"minutes": 500})
	usageEvent(t, f, usageScope(t, f), "odd", []byte(`"nothing"`))
	usageRecorded(t, f, "no-run", "opus", next, 100)
	if err := f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
		latest, err := tx.LatestSequence()
		if err != nil {
			return err
		}
		return tx.Put("core.usage.cursor", "day", fmt.Appendf(nil, "%d", latest))
	}); err != nil {
		t.Fatal(err)
	}
	const want = `long in 2: opus x3 $4 + haiku x1 $0.5
dear in 1: opus x1 $3
many in 1: gpt x1 $0
few in 1: gpt x1 $0
long-1 of long: opus x2 $3 + haiku x1 $0.5
dear-1 of dear: opus x1 $3
long-2 of long: opus x1 $1
many-1 of many: gpt x1 $0
few-1 of few: gpt x1 $0`
	check := func(when string) {
		t.Helper()
		if got, behind := usageTop(t, s, "2026-11-01", "2026-12-31", 10, everyScope); got != want || behind {
			t.Fatalf("%s (behind %v):\n%s\nwant\n%s", when, behind, got, want)
		}
	}
	check("before a pass")
	if more, err := s.TallyUsage(ctx, 2); err != nil || !more {
		t.Fatalf("the first page: more %v, %v", more, err)
	}
	check("after a page")
	for range 3 {
		if _, err := s.TallyUsage(ctx, 100); err != nil {
			t.Fatal(err)
		}
	}
	check("after the pass, and again")

	if got, _ := usageTop(t, s, "2026-11-01", "2026-12-31", 1, everyScope); got != "long in 2: opus x3 $4 + haiku x1 $0.5\nlong-1 of long: opus x2 $3 + haiku x1 $0.5" {
		t.Errorf("the one of each:\n%s", got)
	}
	if got, _ := usageTop(t, s, "2026-11-30", "2026-11-30", 10, everyScope); got != "long in 1: opus x1 $1\nlong-1 of long: opus x1 $1" {
		t.Errorf("one day alone:\n%s", got)
	}
	if got, _ := usageTop(t, s, "2026-11-01", "2026-12-31", 10, func(domain.ID) bool { return false }); got != "" {
		t.Errorf("somebody who may read no scope sees\n%s", got)
	}
	for _, c := range []struct {
		from, to string
		units    []string
		n        int
	}{{"2026-12-02", "2026-12-01", []string{"usd"}, 1}, {"2026-12-01", "2026-12-01", nil, 1}, {"2026-12-01", "2026-12-01", []string{"usd"}, 0}} {
		if _, _, _, err := s.UsageTop(ctx, c.from, c.to, c.units, c.n, everyScope); err == nil {
			t.Errorf("%+v was answered", c)
		}
	}
}
