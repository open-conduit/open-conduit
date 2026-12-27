package cli

import (
	"strings"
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
	if strings.Contains(got, "\nWORK") {
		t.Error("the Work that cost the most was printed without being asked for")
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
	// Turns with no cost have a column once there are any (#1949).
	got = budgetText(spend.Budgets([]client.UsageBudget{
		{Unit: "usd", Per: "all", Max: 50, Counts: []client.UsageBudgetCount{{Used: 12.5, Uncounted: 3}}},
		{Unit: "turns", Per: "all", Max: 10, Counts: []client.UsageBudgetCount{{Used: 4}}},
	}, same))
	want = `
BUDGET NOW  RESETS  FOR            USED  OF LIMIT  TURNS WITH NO COST
$50.00      never   every scope  $12.50       25%                   3
10 turns    never   every scope       4       40%                   –
`
	if !strings.HasPrefix(got, want) || !strings.Contains(got, "add a budget in tokens or turns") {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if got := budgetText(nil); got != "" {
		t.Errorf("no budgets print %q", got)
	}
}

// The dearest Work and runs are printed with the IDs that other commands take.
func TestSpendTopText(t *testing.T) {
	use := func(model, billing string, turns int, amounts map[string]float64) client.UsageUse {
		return client.UsageUse{Binding: "agent", Executor: "codex", Turns: turns, Attribution: map[string]string{"model": model, "billing": billing}, Amounts: amounts}
	}
	opus, haiku := use("opus", "plan", 3, map[string]float64{"usd": 12, "tokens": 1, "input_tokens": 2_000_000, "cached_tokens": 1_500_000, "output_tokens": 9000}), use("haiku", "plan", 1, map[string]float64{"usd": 0.25, "tokens": 1, "input_tokens": 1000})
	gpt := use("gpt", "plan", 1, map[string]float64{"tokens": 1, "input_tokens": 700})
	var days []client.UsageDay
	for _, u := range []client.UsageUse{opus, haiku, gpt} {
		days = append(days, client.UsageDay{Day: "2026-12-26", Turns: u.Turns, Attribution: u.Attribution, Amounts: u.Amounts})
	}
	got := spendTopText(spend.New(client.UsageReport{From: "2026-11-27", To: "2026-12-26", Days: days,
		Work: []client.UsageWork{{WorkID: "work/1", Kind: "github.issue", Title: "Say what was expensive\x1b[31m and why, in a title that goes on", Ref: "#1835", Runs: 2, Uses: []client.UsageUse{haiku, opus}}, {WorkID: "work/two", Kind: "manual.task", Runs: 1, Uses: []client.UsageUse{gpt}}},
		Runs: []client.UsageRun{{RunID: "run/1", WorkID: "work/1", Attempt: 2, Title: "#1835 Say why", Ref: "#1835", Uses: []client.UsageUse{opus}}}}, false))
	want := `2026-11-27 to 2026-12-26, in UTC days

WORK                                              MODEL        TURNS  INPUT  CACHED  OUTPUT  PLAN, AT API PRICES  ID
#1835 Say what was expensive and why, in a titl…  opus, haiku      4   2.0M    1.5M      9k               $12.25  work/1
manual.task                                       gpt              1    700       0       0                    –  work/two

RUN                   MODEL  TURNS  INPUT  CACHED  OUTPUT  PLAN, AT API PRICES  ID
#1835 Say why, run 2  opus       3   2.0M    1.5M      9k               $12.00  run/1

open-conduit runs get ID shows a run, and open-conduit runs log ID --transcript what its agent did.

Nobody is charged for a turn on a plan. Its figure is what the turn would have cost at API prices.
1 turn gave its tokens and no cost. Work and runs with no cost are listed after those with one, by their tokens.
`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	by := &client.Erased{By: "operator:alice", At: "2026-12-26T09:00:00Z"}
	erased := spend.New(client.UsageReport{Work: []client.UsageWork{{WorkID: "work/3", Title: "issue/12", Erased: by, Uses: []client.UsageUse{opus}}}, Runs: []client.UsageRun{{RunID: "run/3", WorkID: "work/3", Kind: "manual.task", Erased: by, Uses: []client.UsageUse{opus}}}}, false)
	if w, r := erased.Work[0].Name, erased.Runs[0].Name; w != "issue/12 Erased by alice on 2026-12-26" || r != "Erased by alice on 2026-12-26" {
		t.Errorf("erased Work is called %q, and its run %q", w, r)
	}
	if got := spendTopText(spend.New(client.UsageReport{From: "2026-12-01", To: "2026-12-26"}, true)); got != "2026-12-01 to 2026-12-26, in UTC days\n\nno turn reported tokens or a cost\n" {
		t.Errorf("nothing used prints %q", got)
	}
}
