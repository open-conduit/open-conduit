package cli

import (
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/cli/spend"
)

func TestSpendText(t *testing.T) {
	day := func(on, model, billing string, usd float64) client.UsageDay {
		return client.UsageDay{Day: on, Turns: 12, Attribution: map[string]string{"model": model, "billing": billing}, Amounts: map[string]float64{"usd": usd, "tokens": 1, "input_tokens": 1_234_000, "cached_tokens": 1_000_000, "output_tokens": 5600}}
	}
	got := spendText(spend.New(client.UsageReport{From: "2026-11-27", To: "2026-12-26", Days: []client.UsageDay{day("2026-12-25", "opus", "plan", 1204.5), day("2026-12-26", "opus", "plan", 3), day("2026-12-26", "gpt\x1b[31m", "metered", 0.5)}}, false))
	want := `2026-11-27 to 2026-12-26, in UTC days

MODEL       TURNS  INPUT  CACHED  OUTPUT  PAY AS YOU GO  PLAN, AT API PRICES
opus           24   2.5M    2.0M     11k              –            $1,207.50
gpt            12   1.2M    1.0M      6k          $0.50                    –
All models     36   3.7M    3.0M     17k          $0.50            $1,207.50

DAY         MODEL       TURNS  INPUT  CACHED  OUTPUT  PAY AS YOU GO  PLAN, AT API PRICES
2026-12-26  All models     24   2.5M    2.0M     11k          $0.50                $3.00
            opus           12   1.2M    1.0M      6k              –                $3.00
            gpt            12   1.2M    1.0M      6k          $0.50                    –
2026-12-25  opus           12   1.2M    1.0M      6k              –            $1,204.50

Nobody is charged for a turn on a plan. Its figure is what the turn would have cost at API prices.
`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if got := spendText(spend.New(client.UsageReport{From: "2026-12-01", To: "2026-12-26"}, true)); got != "2026-12-01 to 2026-12-26, in UTC days\n\nno turn reported tokens or a cost\n" {
		t.Errorf("nothing used prints %q", got)
	}
}

func TestBudgetText(t *testing.T) {
	same := func(id string) string { return id }
	got := budgetText(spend.Budgets([]client.UsageBudget{
		{Unit: "usd", Per: "all", Period: "month", Max: 50, ResetsAt: "2027-01-01T00:00:00Z", Counts: []client.UsageBudgetCount{{Used: 12.5}}},
		{Unit: "attempts", Per: "work", Max: 20, Counts: []client.UsageBudgetCount{
			{WorkID: "work/1", Display: &client.Display{Ref: "#12", Title: "A title that goes on\x1b[31m for longer than a line has room for"}, Used: 20}, {WorkID: "work/2", Used: 3}}},
	}, same))
	want := `
BUDGET NOW            RESETS                FOR                                                 USED       OF LIMIT
$50.00 per month      2027-01-01 00:00 UTC  every scope                                       $12.50            25%
20 attempts per Work  never                 #12 A title that goes on for longer than a line…      20  100%, used up
                                            work/2                                                 3            15%

What a budget in dollars has used isn't a bill. It counts a turn on a plan at what the turn would have cost at API prices, though nobody is charged for it, and a turn that gave no cost adds nothing.
A budget counts from when it was first set, so it can show less than the turns of the same days cost.
`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if got := budgetText(nil); got != "" {
		t.Errorf("no budgets print %q", got)
	}
}
