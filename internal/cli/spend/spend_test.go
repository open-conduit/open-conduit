package spend

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

func day(on, model, billing string, turns int, amounts map[string]float64) client.UsageDay {
	a := map[string]string{}
	if model != "" {
		a["model"] = model
	}
	if billing != "" {
		a["billing"] = billing
	}
	return client.UsageDay{Day: on, ScopeID: "s", Binding: "b", Executor: "codex", Attribution: a, Turns: turns, Amounts: amounts}
}

func used(usd, tokens float64) map[string]float64 {
	out := map[string]float64{"tokens": tokens, "input_tokens": tokens}
	if usd >= 0 {
		out["usd"] = usd
	}
	return out
}

func said(rows []Row) string {
	var out []string
	for _, r := range rows {
		out = append(out, fmt.Sprintf("%s: %d turns %s in, %s/%s/%s", r.Model, r.Turns, r.Input, r.Metered, r.Plan, r.Unknown))
	}
	return strings.Join(out, "\n")
}

// What a plan's turns would have cost is never added to what is charged, a turn
// with no price isn't one that was free, and use that is no model's is left out.
func TestReportKeepsKindsOfCostApart(t *testing.T) {
	r := New(client.UsageReport{From: "2026-11-01", To: "2026-12-26", Behind: true, Days: []client.UsageDay{
		day("2026-11-30", "opus", "plan", 1, used(2, 1000)),
		day("2026-12-25", "opus", "metered", 2, used(1.5, 2000)),
		day("2026-12-26", "opus", "plan", 3, used(4, 3000)),
		day("2026-12-26", "gpt", "metered", 4, used(-1, 4000)),
		day("2026-12-26", "haiku,opus", "", 1, used(0.25, 500)),
		day("2026-12-26", "", "", 1, used(-1, 10)),
		day("2026-12-26", "", "", 9, map[string]float64{"minutes": 3}),
	}}, false)
	if got, want := said(r.Models), "opus: 6 turns 6k in, $1.50/$6.00/–\nhaiku + opus: 1 turns 500 in, –/–/$0.25\ngpt: 4 turns 4k in, –/–/–\ncodex, model not given: 1 turns 10 in, –/–/–"; got != want {
		t.Errorf("models:\n%s\nwant\n%s", got, want)
	}
	if got, want := said([]Row{{AllModels, r.Total}}), "All models: 12 turns 11k in, $1.50/$6.00/$0.25"; got != want {
		t.Errorf("total %s, want %s", got, want)
	}
	var periods []string
	for _, p := range r.Periods {
		periods = append(periods, fmt.Sprintf("%s %d", p.Name, len(p.Rows)))
	}
	if got := strings.Join(periods, ", "); got != "2026-12-26 5, 2026-12-25 1, 2026-11-30 1" || r.Periods[0].Rows[0].Model != AllModels {
		t.Errorf("days %s", got)
	}
	notes := strings.Join(r.Notes(), "\n")
	for _, want := range []string{"still being counted", "Nobody is charged", "Not known which", "4 turns on a key gave no price", "several models"} {
		if !strings.Contains(notes, want) {
			t.Errorf("the notes lack %q:\n%s", want, notes)
		}
	}
	months := New(client.UsageReport{Days: []client.UsageDay{day("2026-11-30", "opus", "metered", 1, used(2, 1)), day("2026-12-01", "opus", "metered", 1, used(3, 1)), day("2026-12-26", "opus", "metered", 1, used(4, 1))}}, true)
	if len(months.Periods) != 2 || months.Periods[0].Name != "2026-12" || months.Periods[0].Rows[0].Metered.USD != 7 || len(months.Notes()) != 0 {
		t.Errorf("months: %+v notes %v", months.Periods, months.Notes())
	}
}

func TestWindow(t *testing.T) {
	now := time.Date(2026, 12, 31, 1, 0, 0, 0, time.FixedZone("ahead", 3*3600)) // still the 30th in UTC
	for _, c := range []struct {
		days, months int
		want         string
	}{{30, 0, "2026-12-01 2026-12-30"}, {1, 0, "2026-12-30 2026-12-30"}, {0, 1, "2026-12-01 2026-12-30"}, {0, 12, "2026-01-01 2026-12-30"}} {
		if from, to := Window(now, c.days, c.months); from+" "+to != c.want {
			t.Errorf("%d days, %d months: %s %s, want %s", c.days, c.months, from, to, c.want)
		}
	}
}

func TestFigures(t *testing.T) {
	for want, m := range map[string]Money{"–": {}, "$0.00": {Reported: true}, "<$0.01": {0.001, true}, "$999.99": {999.99, true}, "$1,234,567.80": {1234567.8, true}} {
		if m.String() != want {
			t.Errorf("%+v is %s, want %s", m, m, want)
		}
	}
	for want, n := range map[string]Count{"0": 0, "999": 999, "14k": 14200, "1.0M": 999_600, "3.4B": 3.4e9} {
		if n.String() != want {
			t.Errorf("%v is %s, want %s", float64(n), n, want)
		}
	}
}
