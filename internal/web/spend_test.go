package web

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
)

func usedDay(day, model, billing string, turns int, usd float64) client.UsageDay {
	return client.UsageDay{Day: day, ScopeID: "a", Binding: "agent", Executor: "claude-code", Turns: turns,
		Attribution: map[string]string{"model": model, "billing": billing, "price": "agent"}, Amounts: map[string]float64{"usd": usd, "tokens": 1200, "input_tokens": 1000, "output_tokens": 200}}
}

var (
	spendRow = regexp.MustCompile(`(?s)<tr role="row".*?</tr>`)
	anyTag   = regexp.MustCompile(`<[^>]*>`)
)

// spendRows is each row of the page's tables as words.
func spendRows(body string) []string {
	var out []string
	for _, row := range spendRow.FindAllString(body, -1) {
		out = append(out, strings.Join(strings.Fields(anyTag.ReplaceAllString(row, " ")), " "))
	}
	return out
}

// TestSpendPage (#1801): what was used by model, then by day or month, with a
// plan's figure in a column of its own.
func TestSpendPage(t *testing.T) {
	f := newFake()
	f.usage = []client.UsageDay{usedDay("2026-09-30", "opus", "metered", 1, 1), usedDay("2026-10-27", "opus", "metered", 2, 2.5), usedDay("2026-10-27", "<b>sonnet</b>", "plan", 3, 7)}
	s, err := New(f, Options{Addr: addr})
	if err != nil {
		t.Fatal(err)
	}
	rows := strings.Join(spendRows(get(t, s, "/spend")), "\n")
	want := `Model Turns Input tokens From cache Output tokens Pay as you go Plan, at API prices
&lt;b&gt;sonnet&lt;/b&gt; 3 1k 0 200 – $7.00
opus 3 2k 0 400 $3.50 –
All models 6 3k 0 600 $3.50 $7.00
Day Model Turns Input tokens From cache Output tokens Pay as you go Plan, at API prices
2026-10-27 All models 5 2k 0 400 $2.50 $7.00
&lt;b&gt;sonnet&lt;/b&gt; 3 1k 0 200 – $7.00
opus 2 1k 0 200 $2.50 –
2026-09-30 opus 1 1k 0 200 $1.00 –`
	if rows != want {
		t.Errorf("by day:\n%s\nwant\n%s", rows, want)
	}
	if body := get(t, s, "/spend"); strings.Contains(body, "cost the most") {
		t.Error("the page lists the dearest Work when it was told of none")
	}
	months := strings.Join(spendRows(get(t, s, "/spend?per=month")), "\n")
	for _, want := range []string{"Month Model", "2026-10 All models 5", "2026-09 opus 1"} {
		if !strings.Contains(months, want) {
			t.Errorf("by month lacks %q:\n%s", want, months)
		}
	}
	f.usage = nil
	if body := get(t, s, "/spend"); !strings.Contains(body, "No turn reported tokens or a cost") || strings.Contains(body, "<table") {
		t.Error("a page with nothing used doesn't say so")
	}
	f.usageErr = &client.Error{Status: http.StatusNotFound, Code: "not_found", Message: "no such route"}
	if body := get(t, s, "/spend"); !strings.Contains(body, "no such route") || strings.Contains(body, "No turn reported") {
		t.Error("a page that can't be read says nothing was used, or not why")
	}
}

// TestSpendPageBudgets (#1834): each budget with what is used of it and when it
// resets, whatever was used, and what a plan's turns count for.
func TestSpendPageBudgets(t *testing.T) {
	f := newFake()
	s, err := New(f, Options{Addr: addr})
	if err != nil {
		t.Fatal(err)
	}
	if body := get(t, s, "/spend"); strings.Contains(body, "Budget") {
		t.Error("a daemon with no budgets shows some")
	}
	f.budgets = []client.UsageBudget{
		{Unit: "usd", Per: "all", Period: "month", Max: 50, ResetsAt: "2026-11-01T00:00:00Z", Counts: []client.UsageBudgetCount{{Used: 12.5}}},
		{Unit: "usd", Per: "work", Max: 5, Counts: []client.UsageBudgetCount{{ScopeID: "scope_a", WorkID: "wrk_1", Display: &client.Display{Title: "<i>Fix</i>"}, Used: 6}, {ScopeID: "scope_a", WorkID: "wrk_2", Used: 1}}},
		{Unit: "turns", Per: "scope", Period: "day", Max: 10, ResetsAt: "2026-10-29T00:00:00Z", Counts: []client.UsageBudgetCount{{ScopeID: "scope_a", Used: 4}}},
	}
	for _, path := range []string{"/spend", "/spend?per=month"} {
		body := get(t, s, path)
		want := `Budget For Used Of limit Resets
$50.00 per month every scope $12.50 25% 2026-11-01 00:00 UTC
$5.00 per Work &lt;i&gt;Fix&lt;/i&gt; $6.00 120%, used up never
wrk_2 $1.00 20% never
10 turns per scope per day Open Conduit 4 40% 2026-10-29 00:00 UTC`
		if rows := strings.Join(spendRows(body), "\n"); rows != want {
			t.Errorf("%s:\n%s\nwant\n%s", path, rows, want)
		}
		for _, want := range []string{`href="/work?id=wrk_1"`, "used isn&#39;t a bill", "No turn reported tokens or a cost"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %q", path, want)
			}
		}
	}
}

// TestSpendPageTurnsWithNoCost (#1949): a budget in dollars says how many turns it
// has counted nothing for, once there are any.
func TestSpendPageTurnsWithNoCost(t *testing.T) {
	f := newFake()
	s, err := New(f, Options{Addr: addr})
	if err != nil {
		t.Fatal(err)
	}
	f.budgets = []client.UsageBudget{{Unit: "usd", Per: "all", Max: 50, Counts: []client.UsageBudgetCount{{Used: 12.5, Uncounted: 3}}}, {Unit: "turns", Per: "all", Max: 10, Counts: []client.UsageBudgetCount{{Used: 4}}}}
	body := get(t, s, "/spend")
	want := `Budget For Used Of limit Turns with no cost Resets
$50.00 every scope $12.50 25% 3 never
10 turns every scope 4 40% – never`
	if rows := strings.Join(spendRows(body), "\n"); rows != want {
		t.Errorf("got\n%s\nwant\n%s", rows, want)
	}
	if !strings.Contains(body, "counted nothing for, so they never use it up") {
		t.Error("the page doesn't say what the turns with no cost are")
	}
}

// TestSpendPageOfOnePerson (#1933): a budget on each person links each to a page of
// what they alone have used, which shows nothing that is everybody's.
func TestSpendPageOfOnePerson(t *testing.T) {
	f := newFake()
	s, err := New(f, Options{Addr: addr})
	if err != nil {
		t.Fatal(err)
	}
	f.usage = []client.UsageDay{usedDay("2026-10-28", "claude-x", "metered", 1, 2)}
	f.budgets = []client.UsageBudget{{Unit: "usd", Per: "person", Period: "month", Max: 50, Counts: []client.UsageBudgetCount{{Person: "email:a&b@example.com", Name: "<b>Ana</b>", Used: 12.5}}}}
	if body := get(t, s, "/spend"); !strings.Contains(body, `<a href="/spend?person=email%3aa%26b%40example.com">&lt;b&gt;Ana&lt;/b&gt; (email:a&amp;b@example.com)</a>`) || !strings.Contains(body, "claude-x") {
		t.Errorf("everybody's page doesn't link to one person's:\n%s", body)
	}
	body := get(t, s, "/spend?person=email:a%26b@example.com")
	if rows := strings.Join(spendRows(body), "\n"); rows != "Budget For Used Of limit Resets\n$50.00 per person per month &lt;b&gt;Ana&lt;/b&gt; (email:a&amp;b@example.com) $12.50 25% never" {
		t.Errorf("one person's page:\n%s", rows)
	}
	if !strings.Contains(body, "Spend by email:a&amp;b@example.com") || strings.Contains(body, "claude-x") || strings.Contains(body, "Last 30 days") {
		t.Error("one person's page doesn't say whose it is, or shows what everybody used")
	}
	f.budgets = nil
	if body := get(t, s, "/spend?person=github:eve"); !strings.Contains(body, "No budget is on this person") {
		t.Error("with no budget on each person, their page doesn't say so")
	}
}

// TestSpendPageLinksTheDearest (#1835): the Work and the runs that cost the most,
// each linking to the page a person reads its transcript on.
func TestSpendPageLinksTheDearest(t *testing.T) {
	f := newFake()
	uses := func(billing string, turns int, usd float64) []client.UsageUse {
		return []client.UsageUse{{Binding: "agent", Executor: "claude-code", Turns: turns, Attribution: map[string]string{"model": "opus", "billing": billing}, Amounts: map[string]float64{"usd": usd, "tokens": 1200, "input_tokens": 1000, "output_tokens": 200}}}
	}
	f.usage = []client.UsageDay{usedDay("2026-10-27", "opus", "metered", 2, 2.5), usedDay("2026-10-27", "opus", "plan", 3, 7)}
	f.usageWork = []client.UsageWork{{WorkID: "work/a b", ScopeID: "a", Kind: "github.issue", Title: "Fix <the> build", Ref: "#12", Runs: 2, Uses: append(uses("plan", 3, 7), uses("metered", 1, 1.5)...)}, {WorkID: "gone", ScopeID: "a", Runs: 1, Uses: uses("metered", 1, 1)}}
	f.usageRuns = []client.UsageRun{{RunID: "run-2", WorkID: "work/a b", ScopeID: "a", Attempt: 2, Kind: "github.issue", Title: "Fix <the> build", Ref: "#12", Uses: uses("plan", 3, 7)}}
	s, err := New(f, Options{Addr: addr})
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/spend", "/spend?per=month"} {
		body := get(t, s, target)
		rows := strings.Join(spendRows(body), "\n")
		if want := `Work Model Turns Input tokens From cache Output tokens Pay as you go Plan, at API prices
#12 Fix &lt;the&gt; build opus 4 2k 0 400 $1.50 $7.00
gone opus 1 1k 0 200 $1.00 –
Run Model Turns Input tokens From cache Output tokens Pay as you go Plan, at API prices
#12 Fix &lt;the&gt; build, run 2 opus 3 1k 0 200 – $7.00
`; !strings.Contains(rows, want) {
			t.Errorf("%s:\n%s\nlacks\n%s", target, rows, want)
		}
		for _, want := range []string{`<a href="/work?id=work%2Fa&#43;b">#12 Fix`, `<a href="/work?id=work%2Fa&#43;b&amp;turn=2">#12 Fix`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %s", target, want)
			}
		}
	}
}

// A Work's cost says which part of it nobody was charged.
func TestCostOnAPlanIsNotCalledACharge(t *testing.T) {
	turn := func(billing string, usd float64) *client.Usage {
		return &client.Usage{Cost: &usd, Currency: "USD", Attribution: map[string]string{"billing": billing}}
	}
	for want, usage := range map[string][]*client.Usage{
		"$3.00":                          {turn("metered", 1), turn("", 2)},
		"$2.00 at API prices, on a plan": {turn("plan", 2)},
		"$1.00 and $2.00 at API prices, on a plan": {turn("metered", 1), turn("plan", 2)},
	} {
		f := facts{}
		for _, u := range usage {
			f.add(u)
		}
		if got := costWords(f.Cost, f.Plan); got != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
}
