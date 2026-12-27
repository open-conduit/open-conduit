package runtime_test

import (
	"context"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// TestBudgetSaysWhatItCouldNotCount (#1949): a turn that gives its tokens and no
// cost adds nothing to a budget in dollars, which says how many there were. One
// that cost nothing is counted, at nothing, and so is one that gave no tokens. A
// unit every such turn has, or that core counts, has none.
func TestBudgetSaysWhatItCouldNotCount(t *testing.T) {
	f, e := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "uncounted")
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "uncounted"}
	in, out := uint64(100), uint64(10)
	tokens := func(cost ...float64) extension.Usage {
		u := extension.Usage{InputTokens: &in, OutputTokens: &out}
		if len(cost) > 0 {
			u.Cost, u.Currency = &cost[0], "USD"
		}
		return u
	}
	turns := []extension.Usage{tokens(), tokens(0.5), tokens(0), tokens(), {Units: map[string]float64{"minutes": 2}}}
	next := 0
	e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		next++
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}, Usage: turns[next-1]}}, nil
	}
	o := schedulerDefaultOptions(f, e)
	o.Budgets = []runtime.Budget{
		{Unit: "usd", Per: runtime.BudgetPerWork, Max: 9},
		{Unit: "usd", Per: runtime.BudgetPerAll, Max: 9},
		{Unit: "tokens", Per: runtime.BudgetPerAll, Max: 1e6},
		{Unit: "turns", Per: runtime.BudgetPerAll, Max: 1e6},
	}
	s := newTestScheduler(t, f, o)
	ctx := context.Background()
	counts := func() (out []runtime.BudgetCount) {
		t.Helper()
		if err := s.SettleBudgets(ctx); err != nil {
			t.Fatal(err)
		}
		used, err := s.Budgets(ctx, func(domain.ID) bool { return true }, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range used {
			if len(b.Counts) != 1 {
				t.Fatalf("%s has %d counts", b.Describe(), len(b.Counts))
			}
			out = append(out, b.Counts[0])
		}
		return out
	}
	for i := range turns {
		a, err := s.Start(ctx, work)
		if err != nil {
			t.Fatal(err)
		}
		// The Work stays open for the next turn, and for its own count.
		id := "uncounted-next-" + string(rune('a'+i))
		requireAccept(t, f, id, &key)
		requireRoute(t, f.Driver, domain.ID(id))
		if err = s.Observe(ctx, a); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			// A Work with nothing but such a turn still shows.
			if c := counts()[0]; c.Used != 0 || c.Uncounted != 1 {
				t.Fatalf("after a turn with no cost: %+v", c)
			}
		}
	}
	for i, want := range []struct {
		used      float64
		uncounted int
	}{{0.5, 2}, {0.5, 2}, {440, 0}, {5, 0}} {
		if c := counts()[i]; c.Used != want.used || c.Uncounted != want.uncounted {
			t.Errorf("budget %d has used %g with %d turns uncounted, want %g with %d", i, c.Used, c.Uncounted, want.used, want.uncounted)
		}
	}
	// The records say the same: a cost of nothing is one.
	priced := 0
	routingRead(t, f, func(tx storage.Tx) error {
		priced = 0 // A rerun starts again.
		records, _ := usageFeed(t, func(fn func(storage.Tx) error) { _ = fn(tx) }, 0)
		for _, r := range records {
			if _, ok := r.Amounts["usd"]; ok {
				priced++
			}
		}
		return nil
	})
	if priced != 2 {
		t.Errorf("%d records have a cost, want 2", priced)
	}
}
