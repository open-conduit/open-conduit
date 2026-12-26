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
		Attribution: map[string]string{"model": model, "billing": billing}, Amounts: map[string]float64{"usd": usd, "tokens": 1200, "input_tokens": 1000, "output_tokens": 200}}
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
