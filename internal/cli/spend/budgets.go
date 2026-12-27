package spend

import (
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
}

// BudgetRow is one count: whose it is, how much is used and what part of the
// limit that is. WorkID is set for a Work's.
type BudgetRow struct {
	For, WorkID string
	Used, Share string
}

// Budgets puts a daemon's budgets into words, naming each scope with scope.
func Budgets(in []client.UsageBudget, scope func(id string) string) []Budget {
	out := make([]Budget, 0, len(in))
	for _, b := range in {
		w := Budget{Limit: limitOf(b, scope), Resets: "never", usd: b.Unit == "usd", withheld: b.Withheld}
		if at, err := time.Parse(time.RFC3339Nano, b.ResetsAt); err == nil {
			w.Resets = at.UTC().Format("2006-01-02 15:04 UTC")
		}
		row := func(name, work string, used float64) {
			w.Rows = append(w.Rows, BudgetRow{For: name, WorkID: work, Used: amount(b.Unit, used), Share: share(used, b.Max)})
		}
		for _, c := range b.Counts {
			switch {
			case c.WorkID != "":
				row(workName(c), c.WorkID, c.Used)
			case c.ScopeID != "":
				row(scope(c.ScopeID), "", c.Used)
			default:
				row("every scope", "", c.Used)
			}
		}
		switch {
		case b.Withheld:
			w.Rows = []BudgetRow{{For: "every scope", Used: "not shown", Share: "–"}}
		case len(b.Counts) == 0 && b.Per == "work":
			row("each open Work", "", 0)
		case len(b.Counts) == 0:
			row("each scope", "", 0)
		case b.CountsLeftOut > 0:
			w.Rows = append(w.Rows, BudgetRow{For: fmt.Sprintf("and %d more", b.CountsLeftOut), Used: "–", Share: "–"})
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
	switch b.Per {
	case "work":
		s += " per Work"
		if b.ScopeID != "" {
			s += " in " + scope(b.ScopeID)
		}
	case "scope":
		s += " per scope"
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
	out = append(out, "A budget counts from when it was first set, so it can show less than the turns of the same days cost.")
	if slices.ContainsFunc(budgets, func(b Budget) bool { return b.withheld }) {
		out = append(out, "A budget across every scope counts scopes you can't read, so what it has used isn't shown.")
	}
	return out
}
