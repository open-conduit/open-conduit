package management

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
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
	// Work and Runs are the ones that cost the most in that time, the dearest
	// first, when top asks for them. One with no cost comes after every one
	// with, by its tokens, and one with neither is left out.
	Work []usageWork `json:"work,omitempty"`
	Runs []usageRun  `json:"runs,omitempty"`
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

// usageWork is what one Work used in the time asked about, over all its runs.
type usageWork struct {
	WorkID  string `json:"work_id"`
	ScopeID string `json:"scope_id"`
	Kind    string `json:"kind,omitempty"`
	State   string `json:"state,omitempty"`
	// Title and Ref are what the Work is called, as its source said, else by its
	// key or its task's title.
	Title  string      `json:"title,omitempty"`
	Ref    string      `json:"ref,omitempty"`
	Erased *wireErased `json:"erased,omitempty"`
	// Runs is how many of its runs used something in that time.
	Runs int        `json:"runs"`
	Uses []usageUse `json:"uses"`
}

// usageRun is what one run used in the time asked about, over all its turns.
type usageRun struct {
	RunID   string `json:"run_id"`
	WorkID  string `json:"work_id"`
	ScopeID string `json:"scope_id"`
	Attempt uint32 `json:"attempt,omitempty"`
	State   string `json:"state,omitempty"`
	// Kind, Title, Ref and Erased are its Work's.
	Kind   string      `json:"kind,omitempty"`
	Title  string      `json:"title,omitempty"`
	Ref    string      `json:"ref,omitempty"`
	Erased *wireErased `json:"erased,omitempty"`
	Uses   []usageUse  `json:"uses"`
}

// usageUse is what some turns of one binding used, for one attribution.
type usageUse struct {
	Binding     string             `json:"binding,omitempty"`
	Executor    string             `json:"executor,omitempty"`
	Attribution map[string]string  `json:"attribution,omitempty"`
	Turns       int                `json:"turns"`
	Amounts     map[string]float64 `json:"amounts"`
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
	// usageMaxTop is the most Work, and the most runs, one read lists.
	usageMaxTop = 100
)

// usageCost is what the dearest Work and runs are ordered by.
var usageCost = []string{"usd", "tokens"}

func (s *Server) usage(c *call) (int, *usageReport, error) {
	today := s.o.Now().UTC().Truncate(24 * time.Hour)
	from, to, top := time.Time{}, today, 0
	for k, v := range c.r.URL.Query() {
		if k != "from" && k != "to" && k != "top" || len(v) != 1 {
			return 0, nil, fail(400, "invalid_filter", "usage accepts only from, to and top, once each")
		}
		if k == "top" {
			n, err := strconv.Atoi(v[0])
			if err != nil || n < 1 || n > usageMaxTop {
				return 0, nil, fail(400, "invalid_filter", "top is a number from 1 to "+strconv.Itoa(usageMaxTop))
			}
			top = n
			continue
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
	if top > 0 {
		if err = s.usageTop(c, out, top); err != nil {
			return 0, nil, err
		}
	}
	return 200, out, nil
}

// usageTop adds the n dearest Work and runs to out, each with what it is called.
func (s *Server) usageTop(c *call, out *usageReport, n int) error {
	work, runs, behind, err := s.o.Scheduler.UsageTop(c.ctx, out.From, out.To, usageCost, n, c.sees)
	if err != nil {
		return err
	}
	out.Behind = out.Behind || behind
	return s.read(c.ctx, func(tx storage.Tx) error {
		works := map[domain.ID]domain.Work{}
		// named is the Work as it is now, or none when the caller may not read
		// the scope it is in now.
		named := func(id domain.ID) (domain.Work, error) {
			w, err := workOf(tx, works, id)
			if errors.Is(err, storage.ErrNotFound) || err == nil && !c.sees(w.ScopeID) {
				return domain.Work{}, nil
			}
			return w, err
		}
		for _, u := range work {
			w, err := named(u.WorkID)
			if err != nil {
				return err
			}
			title, ref := workTitle(w)
			out.Work = append(out.Work, usageWork{WorkID: string(u.WorkID), ScopeID: string(u.ScopeID), Kind: w.Kind, State: string(w.State), Title: title, Ref: ref, Erased: toErased(w.Erased), Runs: u.Runs, Uses: toUses(u.Uses)})
		}
		for _, u := range runs {
			w, err := named(u.WorkID)
			if err != nil {
				return err
			}
			x, err := tx.Execution(u.ExecutionID)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				return err
			}
			title, ref := workTitle(w)
			out.Runs = append(out.Runs, usageRun{RunID: string(u.ExecutionID), WorkID: string(u.WorkID), ScopeID: string(u.ScopeID), Attempt: x.Attempt, State: string(x.State), Kind: w.Kind, Title: title, Ref: ref, Erased: toErased(w.Erased), Uses: toUses(u.Uses)})
		}
		return nil
	})
}

func toUses(uses []runtime.UsageDay) []usageUse {
	out := make([]usageUse, 0, len(uses))
	for _, u := range uses {
		out = append(out, usageUse{Binding: u.Binding, Executor: u.Executor, Attribution: u.Attribution, Turns: u.Turns, Amounts: u.Amounts})
	}
	return out
}

// workTitle is what a view calls Work, from its record alone: the title and ref
// its source gave, else its key's ID, else the title its task gives.
func workTitle(w domain.Work) (title, ref string) {
	if d := w.Display; d != nil {
		title, ref = d.Title, d.Ref
	}
	for _, k := range w.CorrelationKeys {
		if title == "" && k.Source != domain.LineageSource {
			title = k.ExternalID
		}
	}
	if title == "" {
		var task struct {
			Title string `json:"title"`
		}
		if json.Unmarshal(w.Context.Data, &task) == nil {
			title = strings.TrimSpace(task.Title)
		}
	}
	return title, ref
}
