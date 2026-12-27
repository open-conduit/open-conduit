package management

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// What the usage.report and usage.work operations answer an agent (#1934): the
// figures of GET /usage for the scopes it may read, and one Work's turn by turn.
// They are figures and references. What an agent or a person wrote is in neither,
// but for the title and ref a Work is known by.

const (
	// maxUsageAnswer bounds an answer, in bytes of the indented JSON an agent is
	// shown: clients cut a longer one, or move it to a file.
	maxUsageAnswer = 36000
	// MaxUsageAnswerTop is the most Work, and the most runs, a report lists.
	MaxUsageAnswerTop = 15
	maxUsageBindings  = 15
	// maxUsageRuns and maxUsageTurns are the most of a Work's that are read, of
	// which fit keeps those that fit an answer.
	maxUsageRuns  = 40
	maxUsageTurns = 80
)

// UsageAnswer is what usage.report answers.
type UsageAnswer struct {
	From string `json:"from"`
	To   string `json:"to"`
	// Scopes are the ones it covers: every scope the agent may read, or the one
	// it asked for.
	Scopes []string `json:"scopes"`
	Behind bool     `json:"behind,omitempty"`
	Note   string   `json:"note,omitempty"`
	// Models adds the days up for each attribution (a model, and how it is paid
	// for), and Bindings for each binding too, the dearest first.
	Models          []usageTotal `json:"models"`
	Bindings        []usageTotal `json:"bindings"`
	BindingsLeftOut int          `json:"bindings_left_out,omitempty"`
	// WorkCount and RunCount are how much Work, and how many runs, used something,
	// and Work and Runs the ones that cost the most, as in GET /usage.
	WorkCount int           `json:"work_count"`
	RunCount  int           `json:"run_count"`
	Work      []usageWork   `json:"work"`
	Runs      []usageRun    `json:"runs"`
	Budgets   []usageBudget `json:"budgets,omitempty"`
	// Days are the latest rows of GET /usage's that fit, when asked for.
	Days        []usageDay `json:"days,omitempty"`
	DaysLeftOut int        `json:"days_left_out,omitempty"`
}

type usageTotal struct {
	ScopeID string `json:"scope_id,omitempty"`
	usageUse
}

// Answer is what the scopes used from one day to another (UsagePeriod), with the
// top dearest Work and runs and, if byDay, each day's use.
func (u UsageReader) Answer(ctx context.Context, scopes []string, from, to string, top int, byDay bool) (*UsageAnswer, error) {
	r, err := u.report(ctx, from, to, top, "")
	if err != nil {
		return nil, err
	}
	// Who has used how much of their own is for the people who run the daemon: an
	// agent may put what it reads anywhere, and a person's name can be their email
	// address.
	r.Budgets = slices.DeleteFunc(r.Budgets, func(b usageBudget) bool { return b.Per == runtime.BudgetPerPerson })
	// Use with neither a cost nor tokens, such as a shell command's minutes, is
	// left out, as it is of the dearest Work.
	r.Days = slices.DeleteFunc(r.Days, func(d usageDay) bool {
		return !slices.ContainsFunc(usageCost, func(unit string) bool { _, ok := d.Amounts[unit]; return ok })
	})
	out := &UsageAnswer{From: r.From, To: r.To, Scopes: scopes, Behind: r.Behind, Models: []usageTotal{}, Bindings: []usageTotal{}, WorkCount: r.workCount, RunCount: r.runCount, Work: r.Work, Runs: r.Runs, Budgets: r.Budgets}
	if out.Work == nil {
		out.Work = []usageWork{}
	}
	if out.Runs == nil {
		out.Runs = []usageRun{}
	}
	if len(r.Days) == 0 {
		out.Note = fmt.Sprintf("no use is recorded from %s to %s in the scopes this covers", from, to)
	}
	models, bindings := map[string]*usageTotal{}, map[string]*usageTotal{}
	for _, d := range r.Days {
		attribution, err := json.Marshal(d.Attribution)
		if err != nil {
			return nil, err
		}
		use := usageUse{Executor: d.Executor, Attribution: d.Attribution}
		addUsage(models, d.Executor+"\x00"+string(attribution), usageTotal{usageUse: use}, d)
		use.Binding = d.Binding
		addUsage(bindings, strings.Join([]string{d.ScopeID, d.Binding, d.Executor, string(attribution)}, "\x00"), usageTotal{ScopeID: d.ScopeID, usageUse: use}, d)
	}
	out.Models, out.Bindings = dearestFirst(models), dearestFirst(bindings)
	if n := len(out.Bindings) - maxUsageBindings; n > 0 {
		out.Bindings, out.BindingsLeftOut = out.Bindings[:maxUsageBindings], n
	}
	if byDay {
		room := maxUsageAnswer - shownSize(out)
		first := len(r.Days)
		for first > 0 {
			if room -= shownSize(r.Days[first-1]) + 200; room < 0 {
				break
			}
			first--
		}
		out.Days, out.DaysLeftOut = r.Days[first:], first
	}
	return out, nil
}

func addUsage(into map[string]*usageTotal, key string, first usageTotal, d usageDay) {
	t := into[key]
	if t == nil {
		t = &first
		t.Amounts = map[string]float64{}
		into[key] = t
	}
	t.Turns += d.Turns
	for unit, v := range d.Amounts {
		t.Amounts[unit] += v
	}
}

func dearestFirst(totals map[string]*usageTotal) []usageTotal {
	out := []usageTotal{}
	keys := make([]string, 0, len(totals))
	for key := range totals {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int {
		for _, unit := range usageCost {
			if c := cmp.Compare(totals[b].Amounts[unit], totals[a].Amounts[unit]); c != 0 {
				return c
			}
		}
		return strings.Compare(a, b)
	})
	for _, key := range keys {
		out = append(out, *totals[key])
	}
	return out
}

// shownSize is how long v is as an agent is shown it.
func shownSize(v any) int {
	b, _ := json.MarshalIndent(v, "", "  ")
	return len(b)
}

// UsageWorkAnswer is what usage.work answers: a Work, and what each of its runs
// used, turn by turn.
type UsageWorkAnswer struct {
	From    string      `json:"from"`
	To      string      `json:"to"`
	Behind  bool        `json:"behind,omitempty"`
	Note    string      `json:"note,omitempty"`
	WorkID  string      `json:"work_id"`
	ScopeID string      `json:"scope_id"`
	Kind    string      `json:"kind,omitempty"`
	State   string      `json:"state,omitempty"`
	Title   string      `json:"title,omitempty"`
	Ref     string      `json:"ref,omitempty"`
	Erased  *wireErased `json:"erased,omitempty"`
	// Runs are in the order they were made, the latest that fit.
	Runs        []usageWorkRun `json:"runs"`
	RunsLeftOut int            `json:"runs_left_out,omitempty"`
}

type usageWorkRun struct {
	RunID   string `json:"run_id"`
	Attempt uint32 `json:"attempt,omitempty"`
	State   string `json:"state,omitempty"`
	// Reason is the code a failed run gives for why, and LaunchState says of one
	// that stopped for want of something, such as usage_limit, that it carried on
	// in another. Neither is ever anybody's words.
	Reason      string `json:"reason,omitempty"`
	LaunchState string `json:"launch_state,omitempty"`
	// Trigger is the type of the Event that started it.
	Trigger    string      `json:"trigger,omitempty"`
	StartedAt  string      `json:"started_at,omitempty"`
	FinishedAt string      `json:"finished_at,omitempty"`
	Uses       []usageUse  `json:"uses"`
	Turns      []usageTurn `json:"turns"`
	// TurnsLeftOut is how many earlier turns aren't listed.
	TurnsLeftOut int `json:"turns_left_out,omitempty"`
}

type usageTurn struct {
	Turn      int    `json:"turn"`
	StartedAt string `json:"started_at,omitempty"`
	EndedAt   string `json:"ended_at,omitempty"`
	// WokenBy is the type of the Event that started or woke the turn.
	WokenBy     string             `json:"woken_by,omitempty"`
	Attribution map[string]string  `json:"attribution,omitempty"`
	Amounts     map[string]float64 `json:"amounts"`
}

// ErrNoUsageWork is an ID that names no Work the reader may read. It doesn't say
// which: that would tell it of Work elsewhere.
var ErrNoUsageWork = errors.New("no Work with that ID in a scope the reader may read")

// AnswerWork is what one Work's turns used from one day to another, in all its
// runs or in run alone.
func (u UsageReader) AnswerWork(ctx context.Context, work, run domain.ID, from, to string) (*UsageWorkAnswer, error) {
	var w domain.Work
	if err := u.Read(ctx, func(tx storage.Tx) (err error) {
		w, err = u.named(tx, map[domain.ID]domain.Work{}, work)
		return err
	}); err != nil {
		return nil, err
	}
	if w.ID == "" {
		return nil, ErrNoUsageWork
	}
	runs, leftOut, behind, err := u.Scheduler.UsageTurns(ctx, work, run, from, to, maxUsageRuns, maxUsageTurns, u.Sees)
	if err != nil {
		return nil, err
	}
	title, ref := workTitle(w)
	out := &UsageWorkAnswer{From: from, To: to, Behind: behind, WorkID: string(w.ID), ScopeID: string(w.ScopeID), Kind: w.Kind, State: string(w.State), Title: title, Ref: ref, Erased: toErased(w.Erased),
		Runs: []usageWorkRun{}, RunsLeftOut: leftOut}
	if len(runs) == 0 {
		out.Note = fmt.Sprintf("it used nothing that is recorded from %s to %s", from, to)
	}
	for _, r := range runs {
		out.Runs = append(out.Runs, toUsageWorkRun(r))
	}
	out.fit()
	return out, nil
}

// fit leaves out the earliest runs, and then the last one's earliest turns, until
// the answer is no longer than one may be.
func (a *UsageWorkAnswer) fit() {
	for len(a.Runs) > 1 && shownSize(a) > maxUsageAnswer {
		a.Runs, a.RunsLeftOut = a.Runs[1:], a.RunsLeftOut+1
	}
	for len(a.Runs) == 1 && len(a.Runs[0].Turns) > 1 && shownSize(a) > maxUsageAnswer {
		r := &a.Runs[0]
		r.Turns, r.TurnsLeftOut = r.Turns[1:], r.TurnsLeftOut+1
	}
}

func toUsageWorkRun(r runtime.UsageRunTurns) usageWorkRun {
	x := r.Execution
	out := usageWorkRun{RunID: string(x.ID), Attempt: x.Attempt, State: string(x.State), Reason: domain.FailureReason(x.Outcome), LaunchState: r.LaunchState, Trigger: r.Trigger,
		StartedAt: tsPtr(x.StartedAt), FinishedAt: tsPtr(x.FinishedAt), Uses: toUses(r.Uses), Turns: []usageTurn{}, TurnsLeftOut: r.LeftOut}
	at := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format(time.RFC3339)
	}
	for _, t := range r.Turns {
		out.Turns = append(out.Turns, usageTurn{Turn: t.Turn, StartedAt: at(t.StartedAt), EndedAt: at(t.EndedAt), WokenBy: t.WokenBy, Attribution: t.Attribution, Amounts: t.Amounts})
	}
	return out
}
