package spend

import (
	"fmt"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
)

func TestBudgetsInWords(t *testing.T) {
	budgets := Budgets([]client.UsageBudget{
		{Unit: "usd", Per: "all", Period: "month", Max: 1250, ResetsAt: "2027-01-01T00:00:00Z", Counts: []client.UsageBudgetCount{{Used: 1249.99}}},
		{Unit: "usd", Per: "scope", Period: "day", Max: 40, ResetsAt: "2026-12-28T00:00:00Z", Counts: []client.UsageBudgetCount{{ScopeID: "a", Used: 41}, {ScopeID: "b", Used: 0.5}}},
		{Unit: "tokens", Per: "work", ScopeID: "a", Max: 2_000_000, CountsLeftOut: 3, Counts: []client.UsageBudgetCount{
			{ScopeID: "a", WorkID: "work/1", Display: &client.Display{Ref: "#12", Title: "Fix it"}, Used: 1_234_567.891}, {ScopeID: "a", WorkID: "work/2", Used: 10}}},
		{Unit: "attempts", Per: "work", Max: 20},
		{Unit: "usd", Per: "scope", Max: 5},
		{Unit: "usd", Per: "all", Period: "week", Max: 100, ResetsAt: "2026-12-28T00:00:00Z", Withheld: true},
		{Unit: "usd", Per: "person", Period: "month", Max: 50, CountsLeftOut: 1, Counts: []client.UsageBudgetCount{
			{Person: "slack:U1", Name: "Alice", Used: 50}, {Person: "github:Bob", Name: "bob", Used: 5}, {Person: "email:ana@example.com", Used: 1}}},
		{Unit: "usd", Per: "person", Person: "github:bob", ScopeID: "a", Max: 5, Counts: []client.UsageBudgetCount{{Person: "github:bob"}}},
		{Unit: "tokens", Per: "person", Max: 9},
		{Unit: "tokens", Per: "person", Max: 9, Withheld: true},
		{Unit: "usd", Per: "scope", ScopeID: "a", IncludeChildren: true, Max: 5, Counts: []client.UsageBudgetCount{{ScopeID: "a", Used: 1}}},
		{Unit: "usd", Per: "scope", ScopeID: "a", IncludeChildren: true, Max: 5, Withheld: true},
		{Unit: "turns", Per: "all", Binding: "reviewer", Period: "day", Max: 9, Counts: []client.UsageBudgetCount{{Used: 3}}},
	}, strings.ToUpper)
	var got []string
	for _, b := range budgets {
		for _, r := range b.Rows {
			got = append(got, fmt.Sprintf("%s; %s; %s%s; %s; %s", b.Limit, b.Resets, r.For, map[bool]string{true: " (" + r.WorkID + ")"}[r.WorkID != ""], r.Used, r.Share))
		}
	}
	want := `$1,250.00 per month; 2027-01-01 00:00 UTC; every scope; $1,249.99; 99%
$40.00 per scope per day; 2026-12-28 00:00 UTC; A; $41.00; 102%, used up
$40.00 per scope per day; 2026-12-28 00:00 UTC; B; $0.50; 1%
2,000,000 tokens per Work in A; never; #12 Fix it (work/1); 1,234,567.89; 61%
2,000,000 tokens per Work in A; never; work/2 (work/2); 10; 0%
2,000,000 tokens per Work in A; never; and 3 more; –; –
20 attempts per Work; never; each open Work; 0; 0%
$5.00 per scope; never; each scope; $0.00; 0%
$100.00 per week; 2026-12-28 00:00 UTC; every scope; not shown; –
$50.00 per person per month; never; Alice (slack:U1); $50.00; 100%, used up
$50.00 per person per month; never; github:Bob; $5.00; 10%
$50.00 per person per month; never; email:ana@example.com; $1.00; 2%
$50.00 per person per month; never; and 1 more; –; –
$5.00 for github:bob in A; never; github:bob; $0.00; 0%
9 tokens per person; never; each person; 0; 0%
9 tokens per person; never; each person; not shown; –
$5.00 in A and the scopes below it; never; A; $1.00; 20%
$5.00 in A and the scopes below it; never; A; not shown; –
9 turns on reviewer per day; never; every scope; 3; 33%`
	if s := strings.Join(got, "\n"); s != want {
		t.Errorf("got\n%s\nwant\n%s", s, want)
	}
}

// A plan's estimate counts towards a budget in dollars, and only a reader of one
// has to be told so.
func TestBudgetNotesSayWhatIsNoBill(t *testing.T) {
	notes := func(b ...client.UsageBudget) string {
		return strings.Join(BudgetNotes(Budgets(b, strings.ToUpper)), "\n")
	}
	if got := notes(client.UsageBudget{Unit: "usd", Per: "all", Max: 5}); !strings.Contains(got, "isn't a bill") || !strings.Contains(got, "a turn on a plan at what the turn would have cost at API prices") || strings.Contains(got, "can't read") {
		t.Errorf("a budget in dollars: %s", got)
	}
	if got := notes(client.UsageBudget{Unit: "tokens", Per: "all", Max: 5, Withheld: true}); strings.Contains(got, "bill") || !strings.Contains(got, "scopes you can't read") {
		t.Errorf("a budget in tokens, withheld: %s", got)
	}
	if got := notes(); got != "" {
		t.Errorf("no budget: %s", got)
	}
}

// A budget in dollars says how many turns it has counted nothing for, and one in
// anything else has nothing to say of them.
func TestBudgetsSayWhatHadNoCost(t *testing.T) {
	budgets := Budgets([]client.UsageBudget{
		{Unit: "usd", Per: "scope", Max: 5, Counts: []client.UsageBudgetCount{{ScopeID: "a", Used: 1, Uncounted: 3}, {ScopeID: "b", Used: 1}}},
		{Unit: "minutes", Per: "all", Max: 5, Counts: []client.UsageBudgetCount{{Used: 1, Uncounted: 7}}},
	}, strings.ToUpper)
	if a, b, m := budgets[0].Rows[0].Unpriced, budgets[0].Rows[1].Unpriced, budgets[1].Rows[0].Unpriced; a != "3" || b != "0" || m != "–" {
		t.Errorf("turns with no cost: %s, %s, %s", a, b, m)
	}
	if notes := strings.Join(BudgetNotes(budgets), "\n"); !strings.Contains(notes, "Turns with no cost are ones a budget in dollars has counted nothing for") {
		t.Errorf("notes:\n%s", notes)
	}
	if notes := strings.Join(BudgetNotes(budgets[1:]), "\n"); strings.Contains(notes, "no cost") {
		t.Errorf("a budget in minutes: %s", notes)
	}
}
