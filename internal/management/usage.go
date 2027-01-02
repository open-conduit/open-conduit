package management

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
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
	// workCount and runCount are how many there were to choose those from.
	workCount, runCount int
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
	// Person is the one person whose budget it is, if it names one.
	Person string `json:"person,omitempty"`
	// Binding is the one binding whose turns it counts, if it names one, and
	// IncludeChildren says that it counts the scopes below ScopeID too.
	Binding         string `json:"binding,omitempty"`
	IncludeChildren bool   `json:"include_children,omitempty"`
	// Counts are the budget's counts, the most used first, and CountsLeftOut
	// how many more there are.
	Counts        []usageBudgetCount `json:"counts"`
	CountsLeftOut int                `json:"counts_left_out,omitempty"`
	// Withheld says that the count takes in scopes the reader may not read, so
	// it isn't given.
	Withheld bool `json:"withheld,omitempty"`
}

// usageBudgetCount is a Work's count, a scope's, a person's or, with none of
// them, that of every scope.
type usageBudgetCount struct {
	ScopeID string `json:"scope_id,omitempty"`
	WorkID  string `json:"work_id,omitempty"`
	// Person is who asked for the Work that used it, as kind:id, and Name what
	// the source they asked through calls them.
	Person  string       `json:"person,omitempty"`
	Name    string       `json:"name,omitempty"`
	Display *wireDisplay `json:"display,omitempty"`
	Used    float64      `json:"used"`
	// Uncounted is how many turns reported tokens and no amount in the budget's
	// unit, such as a cost, so that used has nothing of them.
	Uncounted int `json:"uncounted,omitempty"`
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
	from, to, top, person := "", "", 0, ""
	query := c.r.URL.Query()
	for k, v := range query {
		if k != "from" && k != "to" && k != "top" && k != "person" || len(v) != 1 {
			return 0, nil, fail(400, "invalid_filter", "usage accepts only from, to, top and person, once each")
		}
		switch k {
		case "person":
			if person = v[0]; !extension.ValidPerson(person) || len(query) != 1 {
				return 0, nil, fail(400, "invalid_filter", "person is kind:id, such as github:octocat, and goes with no other parameter")
			}
		case "top":
			n, err := strconv.Atoi(v[0])
			if err != nil || n < 1 || n > usageMaxTop {
				return 0, nil, fail(400, "invalid_filter", "top is a number from 1 to "+strconv.Itoa(usageMaxTop))
			}
			top = n
		case "from":
			from = cmp.Or(v[0], "an empty day")
		case "to":
			to = cmp.Or(v[0], "an empty day")
		}
	}
	from, to, err := UsagePeriod(from, to, s.o.Now())
	if err != nil {
		return 0, nil, fail(400, "invalid_filter", err.Error())
	}
	out, err := UsageReader{Scheduler: s.o.Scheduler, Read: s.read, Sees: c.sees, All: c.reach == nil}.report(c.ctx, from, to, top, person)
	return 200, out, err
}

// UsagePeriod is the days from one to another a reader asks for, YYYY-MM-DD, each
// the default when empty: today, and the 30 days up to it. Its error says what is
// wrong with them, in words for whoever asked.
func UsagePeriod(from, to string, now time.Time) (string, string, error) {
	last := now.UTC().Truncate(24 * time.Hour)
	var err error
	if to != "" {
		if last, err = time.Parse(time.DateOnly, to); err != nil {
			return "", "", errors.New("to is a day, YYYY-MM-DD")
		}
	}
	first := last.AddDate(0, 0, 1-usageDefaultDays)
	if from != "" {
		if first, err = time.Parse(time.DateOnly, from); err != nil {
			return "", "", errors.New("from is a day, YYYY-MM-DD")
		}
	}
	if last.Before(first) || last.Sub(first) >= usageMaxDays*24*time.Hour {
		return "", "", errors.New("from is on or before to, and at most a year before it")
	}
	return first.Format(time.DateOnly), last.Format(time.DateOnly), nil
}

// UsageReader reads what turns used, for a person or an agent who may read some
// scopes.
type UsageReader struct {
	Scheduler *runtime.Scheduler
	Read      func(context.Context, func(storage.Tx) error) error
	// Sees says whether the reader may read a scope, and All that it may read
	// every one.
	Sees func(domain.ID) bool
	All  bool
}

// report is what was used from one day to another, or with person only the budgets
// that person has: a turn's record doesn't say who asked for it, so days would be
// everybody's.
func (u UsageReader) report(ctx context.Context, from, to string, top int, person string) (*usageReport, error) {
	out := &usageReport{From: from, To: to, Days: []usageDay{}, Budgets: []usageBudget{}}
	if u.Scheduler == nil {
		return out, nil
	}
	var days []runtime.UsageDay
	var err error
	if person == "" {
		if days, out.Behind, err = u.Scheduler.UsageDays(ctx, from, to, u.Sees); err != nil {
			return nil, err
		}
	}
	for _, d := range days {
		out.Days = append(out.Days, usageDay{Day: d.Day, ScopeID: string(d.ScopeID), Binding: d.Binding, Executor: d.Executor, Attribution: d.Attribution, Turns: d.Turns, Amounts: d.Amounts})
	}
	budgets, err := u.Scheduler.Budgets(ctx, u.Sees, person)
	if err != nil {
		return nil, err
	}
	for _, b := range budgets {
		w := usageBudget{Unit: b.Unit, Per: b.Per, Period: b.Period, ScopeID: string(b.ScopeID), Person: b.Person, Binding: b.Binding, IncludeChildren: b.IncludeChildren, Max: b.Max, WarnAt: b.WarnAt, Counts: []usageBudgetCount{}, CountsLeftOut: b.LeftOut}
		if !b.ResetsAt.IsZero() {
			w.ResetsAt = ts(b.ResetsAt)
		}
		// One count of several scopes' use would tell a reader of some what the
		// others use.
		if w.Withheld = b.SpansScopes() && !u.All || b.Unseen; w.Withheld {
			w.CountsLeftOut = 0
		} else {
			for _, n := range b.Counts {
				w.Counts = append(w.Counts, usageBudgetCount{ScopeID: string(n.ScopeID), WorkID: string(n.WorkID), Person: n.Person, Name: n.Name, Display: toDisplay(n.Display), Used: n.Used, Uncounted: n.Uncounted})
			}
		}
		out.Budgets = append(out.Budgets, w)
	}
	if top > 0 {
		err = u.top(ctx, out, top)
	}
	return out, err
}

// top adds the n dearest Work and runs to out, each with what it is called.
func (u UsageReader) top(ctx context.Context, out *usageReport, n int) error {
	work, runs, behind, err := u.Scheduler.UsageTop(ctx, out.From, out.To, usageCost, math.MaxInt, u.Sees)
	if err != nil {
		return err
	}
	out.Behind = out.Behind || behind
	out.workCount, out.runCount = len(work), len(runs)
	work, runs = work[:min(n, len(work))], runs[:min(n, len(runs))]
	return u.Read(ctx, func(tx storage.Tx) error {
		out.Work, out.Runs = nil, nil
		works := map[domain.ID]domain.Work{}
		for _, x := range work {
			w, err := u.named(tx, works, x.WorkID)
			if err != nil {
				return err
			}
			out.Work = append(out.Work, toUsageWork(w, x))
		}
		for _, x := range runs {
			w, err := u.named(tx, works, x.WorkID)
			if err != nil {
				return err
			}
			run, err := tx.Execution(x.ExecutionID)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				return err
			}
			title, ref := workTitle(w)
			out.Runs = append(out.Runs, usageRun{RunID: string(x.ExecutionID), WorkID: string(x.WorkID), ScopeID: string(x.ScopeID), Attempt: run.Attempt, State: string(run.State), Kind: w.Kind, Title: title, Ref: ref, Erased: toErased(w.Erased), Uses: toUses(x.Uses)})
		}
		return nil
	})
}

// named is the Work as it is now, or none when the reader may not read the scope
// it is in now.
func (u UsageReader) named(tx storage.Tx, works map[domain.ID]domain.Work, id domain.ID) (domain.Work, error) {
	w, err := workOf(tx, works, id)
	if errors.Is(err, storage.ErrNotFound) || err == nil && !u.Sees(w.ScopeID) {
		return domain.Work{}, nil
	}
	return w, err
}

func toUsageWork(w domain.Work, u runtime.UsageOf) usageWork {
	title, ref := workTitle(w)
	return usageWork{WorkID: string(u.WorkID), ScopeID: string(u.ScopeID), Kind: w.Kind, State: string(w.State), Title: title, Ref: ref, Erased: toErased(w.Erased), Runs: u.Runs, Uses: toUses(u.Uses)}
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
