package management

import (
	"time"

	"github.com/open-conduit/open-conduit/internal/runtime"
)

// usageReport is GET /usage: what the turns that ended from one UTC day to
// another used, a row for each day, scope, binding, executor and attribution.
type usageReport struct {
	From string `json:"from"`
	To   string `json:"to"`
	// Behind says that older records are still being counted, as after an
	// upgrade, so the figures may grow.
	Behind bool       `json:"behind,omitempty"`
	Days   []usageDay `json:"days"`
	// Budgets are the limits on use as they stand now, whatever From and To
	// are.
	Budgets []usageBudget `json:"budgets"`
}

// usageBudget is one of settings.budgets, or of the daemon's policy, and how
// much of it is used.
type usageBudget struct {
	Unit   string `json:"unit"`
	Per    string `json:"per"`
	Period string `json:"period,omitempty"`
	// ScopeID is the one scope whose Work it limits, if it names one.
	ScopeID string  `json:"scope_id,omitempty"`
	Max     float64 `json:"max"`
	WarnAt  float64 `json:"warn_at,omitempty"`
	// ResetsAt is absent for a count that never resets.
	ResetsAt string `json:"resets_at,omitempty"`
	// Counts are the budget's counts, the most used first, and CountsLeftOut
	// how many more there are.
	Counts        []usageBudgetCount `json:"counts"`
	CountsLeftOut int                `json:"counts_left_out,omitempty"`
	// Withheld says that the count takes in scopes the reader may not read, so
	// it isn't given.
	Withheld bool `json:"withheld,omitempty"`
}

// usageBudgetCount is a Work's count, a scope's or, with neither, that of every
// scope.
type usageBudgetCount struct {
	ScopeID string       `json:"scope_id,omitempty"`
	WorkID  string       `json:"work_id,omitempty"`
	Display *wireDisplay `json:"display,omitempty"`
	Used    float64      `json:"used"`
}

type usageDay struct {
	Day      string `json:"day"`
	ScopeID  string `json:"scope_id"`
	Binding  string `json:"binding,omitempty"`
	Executor string `json:"executor,omitempty"`
	// Attribution is the executor's own description of what did the work, such
	// as its model and how it is billed.
	Attribution map[string]string `json:"attribution,omitempty"`
	// Turns is how many turns reported usage.
	Turns int `json:"turns"`
	// Amounts are by unit, as the usage records have them.
	Amounts map[string]float64 `json:"amounts"`
}

const (
	usageDefaultDays = 30
	// usageMaxDays is a year with the day it began on.
	usageMaxDays = 367
)

func (s *Server) usage(c *call) (int, *usageReport, error) {
	today := s.o.Now().UTC().Truncate(24 * time.Hour)
	from, to := time.Time{}, today
	for k, v := range c.r.URL.Query() {
		if k != "from" && k != "to" || len(v) != 1 {
			return 0, nil, fail(400, "invalid_filter", "usage accepts only from and to, once each")
		}
		day, err := time.Parse(time.DateOnly, v[0])
		if err != nil {
			return 0, nil, fail(400, "invalid_filter", k+" is a day, YYYY-MM-DD")
		}
		if k == "from" {
			from = day
		} else {
			to = day
		}
	}
	if from.IsZero() {
		from = to.AddDate(0, 0, 1-usageDefaultDays)
	}
	if to.Before(from) || to.Sub(from) >= usageMaxDays*24*time.Hour {
		return 0, nil, fail(400, "invalid_filter", "from is on or before to, and at most a year before it")
	}
	out := &usageReport{From: from.Format(time.DateOnly), To: to.Format(time.DateOnly), Days: []usageDay{}, Budgets: []usageBudget{}}
	if s.o.Scheduler == nil {
		return 200, out, nil
	}
	var days []runtime.UsageDay
	var err error
	if days, out.Behind, err = s.o.Scheduler.UsageDays(c.ctx, out.From, out.To, c.sees); err != nil {
		return 0, nil, err
	}
	for _, d := range days {
		out.Days = append(out.Days, usageDay{Day: d.Day, ScopeID: string(d.ScopeID), Binding: d.Binding, Executor: d.Executor, Attribution: d.Attribution, Turns: d.Turns, Amounts: d.Amounts})
	}
	budgets, err := s.o.Scheduler.Budgets(c.ctx, c.sees)
	if err != nil {
		return 0, nil, err
	}
	for _, b := range budgets {
		w := usageBudget{Unit: b.Unit, Per: b.Per, Period: b.Period, ScopeID: string(b.ScopeID), Max: b.Max, WarnAt: b.WarnAt, Counts: []usageBudgetCount{}, CountsLeftOut: b.LeftOut}
		if !b.ResetsAt.IsZero() {
			w.ResetsAt = ts(b.ResetsAt)
		}
		// One count of every scope's use would tell a reader of some what the
		// others use.
		if w.Withheld = b.Per == runtime.BudgetPerAll && c.reach != nil; !w.Withheld {
			for _, n := range b.Counts {
				w.Counts = append(w.Counts, usageBudgetCount{ScopeID: string(n.ScopeID), WorkID: string(n.WorkID), Display: toDisplay(n.Display), Used: n.Used})
			}
		}
		out.Budgets = append(out.Budgets, w)
	}
	return 200, out, nil
}
