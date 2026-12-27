// Package spend adds up what a daemon's turns used (GET /v1/usage) for a person
// to read: by model, and by day or month. The command line and the web view say
// the same thing from it.
//
// A cost means one of two things, and the two are never added together. A turn
// on a key is charged for, by use. A turn on a plan isn't: its cost is what it
// would have been at API prices. An executor says which a turn was
// (extension.AttributionBilling), or nothing when it can't tell.
package spend

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
)

// What each kind of cost is called.
const (
	MeteredLabel = "Pay as you go"
	PlanLabel    = "Plan, at API prices"
	UnknownLabel = "Not known which"
	// AllModels names a total across models.
	AllModels = "All models"
)

// Money is a sum in dollars. Reported is false when no turn in it gave a cost,
// which isn't a cost of nothing.
type Money struct {
	USD      float64
	Reported bool
}

func (m *Money) add(o Money) { m.USD, m.Reported = m.USD+o.USD, m.Reported || o.Reported }

// String is "$1,204.50", "<$0.01", or a dash when nothing was reported.
func (m Money) String() string {
	switch {
	case !m.Reported:
		return "–"
	case m.USD > 0 && m.USD < 0.005:
		return "<$0.01"
	}
	whole, cents, _ := strings.Cut(strconv.FormatFloat(m.USD, 'f', 2, 64), ".")
	return "$" + thousands(whole) + "." + cents
}

// thousands puts the commas in a whole number.
func thousands(s string) string {
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// Count is a number of tokens: "812", "14k", "1.2M".
type Count float64

func (n Count) String() string {
	switch {
	case n >= 999_950_000:
		return fmt.Sprintf("%.1fB", n/1e9)
	case n >= 999_500:
		return fmt.Sprintf("%.1fM", n/1e6)
	case n >= 1000:
		return fmt.Sprintf("%.0fk", n/1e3)
	}
	return fmt.Sprintf("%.0f", n)
}

// Total is what some turns used. Input has the Cached tokens in it.
type Total struct {
	Turns                  int
	Input, Cached, Output  Count
	Metered, Plan, Unknown Money
	// Unpriced is how many of the turns on a key gave no cost.
	Unpriced int
}

func (t *Total) add(o Total) {
	t.Turns += o.Turns
	t.Input += o.Input
	t.Cached += o.Cached
	t.Output += o.Output
	t.Metered.add(o.Metered)
	t.Plan.add(o.Plan)
	t.Unknown.add(o.Unknown)
	t.Unpriced += o.Unpriced
}

// Row is a model's total, or that of all of them.
type Row struct {
	Model string
	Total
}

// Period is a day's or a month's use: its total, then each model's when there
// are several.
type Period struct {
	Name string
	Rows []Row
}

// Report is what was used from one day to another.
type Report struct {
	From, To string
	Months   bool
	Behind   bool
	Total    Total
	// Models are the ones that cost the most first, and Periods the latest.
	Models  []Row
	Periods []Period
}

// Window is the UTC days a report of the last so many days or months covers, today
// or this month included.
func Window(now time.Time, days, months int) (from, to string) {
	now = now.UTC()
	first := now.AddDate(0, 0, 1-days)
	if months > 0 {
		first = time.Date(now.Year(), now.Month()-time.Month(months-1), 1, 0, 0, 0, 0, time.UTC)
	}
	return first.Format(time.DateOnly), now.Format(time.DateOnly)
}

// New adds up a daemon's answer by day, or by month.
func New(u client.UsageReport, months bool) Report {
	r := Report{From: u.From, To: u.To, Months: months, Behind: u.Behind}
	all := map[string]Total{}
	periods := map[string]map[string]Total{}
	for _, d := range u.Days {
		t, ok := totalOf(d)
		if !ok {
			continue
		}
		name, period := modelOf(d), d.Day
		if months {
			period = d.Day[:min(len(d.Day), len("2006-01"))]
		}
		if periods[period] == nil {
			periods[period] = map[string]Total{}
		}
		for _, into := range []map[string]Total{all, periods[period]} {
			sum := into[name]
			sum.add(t)
			into[name] = sum
		}
		r.Total.add(t)
	}
	r.Models = rows(all)
	for name, models := range periods {
		p := Period{Name: name, Rows: rows(models)}
		if len(p.Rows) > 1 {
			sum := Row{Model: AllModels}
			for _, m := range p.Rows {
				sum.add(m.Total)
			}
			p.Rows = append([]Row{sum}, p.Rows...)
		}
		r.Periods = append(r.Periods, p)
	}
	slices.SortFunc(r.Periods, func(a, b Period) int { return strings.Compare(b.Name, a.Name) })
	return r
}

func rows(models map[string]Total) []Row {
	out := make([]Row, 0, len(models))
	for name, t := range models {
		out = append(out, Row{Model: name, Total: t})
	}
	cost := func(r Row) float64 { return r.Metered.USD + r.Plan.USD + r.Unknown.USD }
	slices.SortFunc(out, func(a, b Row) int {
		return cmp.Or(cmp.Compare(cost(b), cost(a)), cmp.Compare(b.Input+b.Output, a.Input+a.Output), strings.Compare(a.Model, b.Model))
	})
	return out
}

// totalOf is a day's row as a total. Use that is neither tokens nor dollars, such
// as a shell command's minutes, isn't a model's.
func totalOf(d client.UsageDay) (Total, bool) {
	t := Total{Turns: d.Turns, Input: Count(d.Amounts["input_tokens"]), Cached: Count(d.Amounts["cached_tokens"]), Output: Count(d.Amounts["output_tokens"])}
	usd, priced := d.Amounts["usd"]
	if _, tokens := d.Amounts["tokens"]; !tokens && !priced {
		return Total{}, false
	}
	cost := Money{USD: usd, Reported: priced}
	switch d.Attribution[extension.AttributionBilling] {
	case extension.BillingMetered:
		if t.Metered = cost; !priced {
			t.Unpriced = d.Turns
		}
	case extension.BillingPlan:
		t.Plan = cost
	default:
		t.Unknown = cost
	}
	return t, true
}

// modelOf names the model, or the models of a turn that used several.
func modelOf(d client.UsageDay) string {
	if m := d.Attribution[extension.AttributionModel]; m != "" {
		return strings.ReplaceAll(m, ",", " + ")
	}
	if d.Executor != "" {
		return d.Executor + ", model not given"
	}
	return "model not given"
}

// Notes are what a reader needs to know to take the figures for what they are.
func (r Report) Notes() []string {
	var out []string
	if r.Behind {
		out = append(out, "Older turns are still being counted, so these figures will grow. Look again in a few minutes.")
	}
	if r.Total.Plan.Reported {
		out = append(out, "Nobody is charged for a turn on a plan. Its figure is what the turn would have cost at API prices.")
	}
	if r.Total.Unknown.Reported {
		out = append(out, UnknownLabel+": the turn ran before Open Conduit recorded how it was paid for, or its sign-in doesn't say.")
	}
	if n := r.Total.Unpriced; n > 0 {
		turns := "turns"
		if n == 1 {
			turns = "turn"
		}
		out = append(out, fmt.Sprintf("%d %s on a key gave no price, so you pay more than the figure under %s.", n, turns, MeteredLabel))
	}
	if slices.ContainsFunc(r.Models, func(m Row) bool { return strings.Contains(m.Model, " + ") }) {
		out = append(out, "A turn that used several models gives one cost for them all, so it is listed under their names together.")
	}
	return out
}
