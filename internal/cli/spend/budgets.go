package spend

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// Budget is a limit on use in words, with a row for each count it keeps.
type Budget struct {
	// Limit is "$40.00 per scope per day", and Resets when its counts next
	// start again: "2026-12-28 00:00 UTC", or "never".
	Limit, Resets string
	Rows          []BudgetRow
	usd, withheld bool
	// unpriced says that one of its counts has turns with no cost.
	unpriced bool
}

// BudgetRow is one count: whose it is, how much is used and what part of the
// limit that is. WorkID is set for a Work's, and Person, as kind:id, for a
// person's.
type BudgetRow struct {
	For, WorkID, Person string
	Used, Share         string
	// Unpriced is how many turns a limit in dollars has counted nothing for,
	// because they gave no cost: a dash for any other limit.
	Unpriced string
}

// Budgets puts a daemon's budgets into words, naming each scope with scope.
func Budgets(in []client.UsageBudget, scope func(id string) string) []Budget {
	out := make([]Budget, 0, len(in))
	for _, b := range in {
		w := Budget{Limit: limitOf(b, scope), Resets: "never", usd: b.Unit == "usd", withheld: b.Withheld}
		if at, err := time.Parse(time.RFC3339Nano, b.ResetsAt); err == nil {
			w.Resets = at.UTC().Format("2006-01-02 15:04 UTC")
		}
		row := func(name string, c client.UsageBudgetCount) {
			r := BudgetRow{For: name, WorkID: c.WorkID, Person: c.Person, Used: amount(b.Unit, c.Used), Share: share(c.Used, b.Max), Unpriced: "–"}
			if b.Unit == "usd" {
				r.Unpriced = strconv.Itoa(c.Uncounted)
				w.unpriced = w.unpriced || c.Uncounted > 0
			}
			w.Rows = append(w.Rows, r)
		}
		for _, c := range b.Counts {
			switch {
			case c.WorkID != "":
				row(workName(c), c)
			case c.ScopeID != "":
				row(scope(c.ScopeID), c)
			case c.Person != "":
				row(personName(c), c)
			default:
				row("every scope", c)
			}
		}
		whose := map[string]string{"work": "each open Work", "scope": "each scope", "person": "each person"}
		if b.Per == "scope" && b.IncludeChildren {
			whose[b.Per] = scope(b.ScopeID)
		}
		switch {
		case b.Withheld:
			w.Rows = []BudgetRow{{For: cmp.Or(b.Person, whose[b.Per], "every scope"), Used: "not shown", Share: "–", Unpriced: "–"}}
		case len(b.Counts) == 0:
			row(whose[b.Per], client.UsageBudgetCount{})
		case b.CountsLeftOut > 0:
			w.Rows = append(w.Rows, BudgetRow{For: fmt.Sprintf("and %d more", b.CountsLeftOut), Used: "–", Share: "–", Unpriced: "–"})
		}
		out = append(out, w)
	}
	return out
}

func limitOf(b client.UsageBudget, scope func(id string) string) string {
	s := amount(b.Unit, b.Max)
	if b.Unit != "usd" {
		s += " " + b.Unit
	}
	in := ""
	if b.ScopeID != "" {
		if in = " in " + scope(b.ScopeID); b.IncludeChildren {
			in += " and the scopes below it"
		}
	}
	switch b.Per {
	case "work":
		s += " per Work" + in
	case "scope":
		if b.IncludeChildren {
			s += in
		} else {
			s += " per scope"
		}
	case "person":
		if s += " per person"; b.Person != "" {
			s = strings.TrimSuffix(s, "per person") + "for " + b.Person
		}
		s += in
	}
	if b.Binding != "" {
		s += " on " + b.Binding
	}
	if b.Period != "" {
		s += " per " + b.Period
	}
	return s
}

func workName(c client.UsageBudgetCount) string {
	if c.Display != nil {
		if s := strings.TrimSpace(c.Display.Ref + " " + c.Display.Title); s != "" {
			return s
		}
	}
	return c.WorkID
}

// personName is a person as their source calls them, with the name the config
// knows them by, or that alone when it says as much.
func personName(c client.UsageBudgetCount) string {
	_, id, _ := strings.Cut(c.Person, ":")
	if c.Name == "" || strings.EqualFold(c.Name, id) {
		return c.Person
	}
	return c.Name + " (" + c.Person + ")"
}

// amount is so much of a unit: dollars as the costs are, and any other to two
// places, in full, as a limit is set.
func amount(unit string, v float64) string {
	if unit == "usd" {
		return Money{USD: v, Reported: true}.String()
	}
	whole, part, _ := strings.Cut(strconv.FormatFloat(math.Round(v*100)/100, 'f', -1, 64), ".")
	whole = thousands(whole)
	if part != "" {
		whole += "." + part
	}
	return whole
}

// share is the part of a limit that is used. It is rounded down, so that 100%
// is a limit that has been reached.
func share(used, limit float64) string {
	if limit <= 0 {
		return "–"
	}
	s := strconv.FormatFloat(math.Floor(100*used/limit), 'f', -1, 64) + "%"
	if used >= limit {
		s += ", used up"
	}
	return s
}

// Unpriced reports whether a limit in dollars has counted nothing for some turn.
func Unpriced(budgets []Budget) bool {
	return slices.ContainsFunc(budgets, func(b Budget) bool { return b.unpriced })
}

// UnpricedLabel heads the turns with no cost beside a budget.
const UnpricedLabel = "Turns with no cost"

// BudgetNotes are what a reader needs to know to take the budgets' figures for
// what they are.
func BudgetNotes(budgets []Budget) []string {
	if len(budgets) == 0 {
		return nil
	}
	var out []string
	if slices.ContainsFunc(budgets, func(b Budget) bool { return b.usd }) {
		out = append(out, "What a budget in dollars has used isn't a bill. It counts a turn on a plan at what the turn would have cost at API prices, though nobody is charged for it, and a turn that gave no cost adds nothing.")
	}
	if Unpriced(budgets) {
		out = append(out, UnpricedLabel+" are ones a budget in dollars has counted nothing for, so they never use it up. To limit them, add a budget in tokens or turns.")
	}
	out = append(out, "A budget counts from when it was first set, so it can show less than the turns of the same days cost.")
	if slices.ContainsFunc(budgets, func(b Budget) bool { return b.withheld }) {
		out = append(out, "A budget across every scope, or on each person, counts scopes you can't read, so what it has used isn't shown.")
	}
	return out
}
