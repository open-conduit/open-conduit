package web

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/cli/spend"
)

// workData is what a Work's page is built from.
type workData struct {
	W        workView
	Waits    []client.Wait
	Flow     client.WorkFlow
	Config   client.Config
	ConfigOK bool
}

// launchView is one segment's launch, phase by phase.
type launchView struct {
	// Label names the segment's launch: "Launch", or how a later one came
	// about.
	Label  string
	Took   time.Duration
	Phases []launchPhaseRow
}

type launchPhaseRow struct {
	// Name is the phase's, or what a step of one says it is doing.
	Name string
	// Inside says the phase ran inside an earlier one (a workspace or a
	// container's creation inside the executor's launch).
	Inside  bool
	Took    time.Duration
	Running bool
	Outcome string
}

// repairNote says what failed in the runtime's words.
type repairNote struct {
	Label string
	Text  string
	// Failure is why the failed turn failed, when the executor said.
	Failure *failureNote
	Retry   *client.RetryStatus
	Inspect int
}

// facts are the sidebar's.
type facts struct {
	Route      string
	Handler    string
	Policy     string
	PolicyText string
	Generation string
	// Cost is what the turns cost, and Plan what those on a plan would have
	// cost at API prices.
	Cost, Plan spend.Money
	Reported   int
}

// add counts what a turn cost, if it said.
func (f *facts) add(u *client.Usage) {
	if u == nil || u.Cost == nil {
		return
	}
	sum := &f.Cost
	if onPlan(u) {
		sum = &f.Plan
	}
	sum.USD, sum.Reported = sum.USD+*u.Cost, true
	f.Reported++
}

// workPage is a Work's page: /work?id=…&turn=N, with ?tab=events for its
// Events.
func (s *Server) workPage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	p := &page{Title: "Work", Nav: "runs"}
	id := r.URL.Query().Get("id")
	work, err := s.src.Work(ctx, id)
	if err != nil {
		p.Status = statusOf(err)
		missing := &workMissing{ID: id, NotFound: p.Status == http.StatusNotFound}
		if !missing.NotFound {
			p.Err = errText(err)
		}
		s.showView(w, r, p, view{Missing: missing, Unread: !missing.NotFound})
		return
	}
	d, errs := s.workData(ctx, work)
	p.Title = d.W.Label()
	p.Err = strings.Join(errs, "\n")
	wd := s.cachedWorld(ctx, false)
	s.showView(w, r, p, view{Work: s.rows(ctx, r, wd.Scopes).detail(d, wd.Works)})
}

// workMissing is the page for an ID the daemon does not know.
type workMissing struct {
	ID       string `json:"id"`
	NotFound bool   `json:"not_found"`
}

func (s *Server) workData(ctx context.Context, work client.Work) (workData, []string) {
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		errs   []string
		runs   []client.Run
		waits  []client.Wait
		events []client.Event
		panels []client.Panel
		acts   []client.Action
		cfg    client.Config
		cfgOK  bool
		flow   client.WorkFlow
	)
	keep := func(err error) {
		if err != nil {
			mu.Lock()
			errs = append(errs, errText(err))
			mu.Unlock()
		}
	}
	target := client.ActionTarget{WorkID: work.ID}
	wg.Add(7)
	go func() {
		defer wg.Done()
		var err error
		if flow, err = s.src.WorkFlow(ctx, work.ID); !tooOld(err) {
			keep(err)
		}
	}()
	go func() {
		defer wg.Done()
		var err error
		runs, err = listAll(ctx, url.Values{"work_id": {work.ID}, "limit": {"200"}}, s.src.Runs)
		keep(err)
	}()
	go func() {
		defer wg.Done()
		var err error
		waits, err = listAll(ctx, url.Values{"work_id": {work.ID}, "limit": {"200"}}, s.src.Waits)
		keep(err)
	}()
	go func() {
		defer wg.Done()
		var err error
		events, err = listAll(ctx, url.Values{"work_id": {work.ID}, "limit": {"200"}}, s.src.EventsDescribed)
		if badFilter(err) {
			// A daemon that can't describe Events: they go by their types.
			events, err = listAll(ctx, url.Values{"work_id": {work.ID}, "limit": {"200"}}, s.src.EventsWithRoutes)
		}
		if tooOld(err) || badFilter(err) {
			// A daemon older than the list form: the first event's route
			// names the Work's route, and the others go unexplained.
			events, err = listAll(ctx, url.Values{"work_id": {work.ID}, "limit": {"200"}}, s.src.Events)
			if err == nil && len(events) > 0 {
				if rt, err := s.src.EventRoute(ctx, events[0].ID); err == nil {
					events[0].Route = &rt
				}
			}
		}
		keep(err)
	}()
	go func() {
		defer wg.Done()
		var err error
		if panels, err = s.src.Panels(ctx, target); !tooOld(err) {
			keep(err)
		}
	}()
	go func() {
		defer wg.Done()
		a, err := s.src.Actions(ctx, target)
		if err != nil && !tooOld(err) {
			mu.Lock()
			errs = append(errs, actionsErr(err))
			mu.Unlock()
		}
		acts = a
	}()
	go func() {
		defer wg.Done()
		c, err := s.src.Config(ctx)
		cfg, cfgOK = c, err == nil
	}()
	wg.Wait()

	var active *client.Wait
	for i := range waits {
		if waits[i].State == "active" {
			active = &waits[i]
		}
	}
	work.Actions, work.Panels = acts, panels
	sort.SliceStable(events, func(i, j int) bool { return seq(events[i].Sequence) < seq(events[j].Sequence) })
	v := newWork(work, runs, active, s.opts.Now())
	v.Events = events
	return workData{W: v, Waits: waits, Flow: flow, Config: cfg, ConfigOK: cfgOK}, errs
}

// badFilter reports a daemon refusing a query parameter it does not know.
func badFilter(err error) bool {
	var e *client.Error
	return errors.As(err, &e) && e.Status == http.StatusBadRequest && e.Code == "invalid_filter"
}

func seq(s string) uint64 {
	n, _ := strconv.ParseUint(s, 10, 64)
	return n
}

// repairOf is the note a repair shows: what failed in the runtime's words.
func repairOf(v workView) *repairNote {
	if v.Disp.Kind != "repair" {
		return nil
	}
	n := &repairNote{Label: v.Disp.Label, Text: v.Disp.Detail}
	for i := len(v.Turns) - 1; i >= 0; i-- {
		t := v.Turns[i]
		if t.State == "failed" || t.State == "cancelled" {
			n.Inspect = int(t.Attempt)
			n.Retry = t.Retry
			n.Failure = failureOf(&v.Turns[i])
			break
		}
	}
	return n
}

// factsOf fills the sidebar from the configuration: the route the Work's
// events took, with its handler and policy.
func factsOf(v workView, cfg client.Config, ok bool) facts {
	f := facts{Generation: cfg.Generation}
	if t := v.Last(); t != nil && t.ConfigGeneration != "" {
		f.Generation = t.ConfigGeneration
	}
	for _, e := range v.Events {
		if e.Route != nil && e.Route.Route != "" {
			f.Route = e.Route.Route
			f.Policy = e.Route.Policy
			break
		}
	}
	if ok {
		for _, sc := range cfg.Scopes {
			if sc.ID != v.ScopeID {
				continue
			}
			for _, r := range sc.Routes {
				if r.Name == f.Route {
					f.Handler, f.Policy = r.Handler, r.ActivePolicy
				}
			}
		}
	}
	f.PolicyText = policyWords(f.Policy)
	for _, t := range v.Turns {
		f.add(t.Usage)
	}
	return f
}

// effectWord is how routing affected the Work, in its own words.
func effectWord(e client.Event) string {
	d := e.Disposition
	if e.Route != nil && e.Route.Disposition != "" {
		d = e.Route.Disposition
	}
	if d == "" && e.Route != nil {
		d = e.Route.Policy
	}
	if d == "" {
		if e.Routed {
			return "routed"
		}
		return "not routed"
	}
	return strings.ReplaceAll(d, "_", " ")
}

// failureNote is why a turn failed, as its executor put it: the outcome's
// summary, and the `detail` (what happened) and `remedy` (what to do
// next) its data carries. The web view shows them as given and never
// interprets an executor's reason codes.
type failureNote struct {
	Summary string `json:"summary"`
	Detail  string `json:"detail,omitempty"`
	Remedy  string `json:"remedy,omitempty"`
}

// failureOf is the failed turn's failure note, or nil for a turn that
// didn't fail.
func failureOf(t *turnInfo) *failureNote {
	if t == nil || t.State != "failed" {
		return nil
	}
	n := &failureNote{Summary: t.outcomeText()}
	if o := t.Outcome; o != nil && o.Data != nil {
		var d struct {
			Detail any `json:"detail"`
			Remedy any `json:"remedy"`
		}
		if json.Unmarshal(o.Data.Data, &d) == nil {
			n.Detail, n.Remedy = stringOf(d.Detail), stringOf(d.Remedy)
		}
	}
	if n.Detail == n.Summary {
		n.Detail = ""
	}
	return n
}

// stringOf is a JSON value that is a string, trimmed, else "".
func stringOf(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

// outcomeReport is the `report` an outcome's data carries, if any.
func outcomeReport(o *client.Outcome) string {
	if o.Data == nil {
		return ""
	}
	var d struct {
		Report string `json:"report"`
	}
	if json.Unmarshal(o.Data.Data, &d) != nil {
		return ""
	}
	return strings.TrimSpace(d.Report)
}

// resultOf is a turn's result as Markdown, "" when it has none, and whether it
// is words: any other JSON value is a block of code, indented to read.
func resultOf(d domain.TurnDeclaration) (text string, worded bool) {
	if !d.HasResult() {
		return "", false
	}
	if json.Unmarshal(d.Result, &text) == nil {
		text = strings.TrimSpace(text)
		return text, text != ""
	}
	text, _ = jsonText(d.Result)
	return "```\n" + string(client.PlainJSON([]byte(text))) + "\n```", false
}

// launchesOf is each of the run's segments' launches. A launch's time runs
// from its first phase's start to its last phase's end (now, while one is
// still running); the phases nest, so they don't add up to it.
func launchesOf(r client.Run, now time.Time) []launchView {
	var out []launchView
	for i, g := range r.Segments {
		if len(g.Launch) == 0 {
			continue
		}
		label := "Launch"
		switch {
		case g.Relaunched:
			label = "Relaunch after a lost lease"
		case g.Recovered:
			label = "Recovery"
		case i > 0 || r.SegmentsDropped > 0:
			label = "Resume"
		}
		v := launchView{Label: label}
		var first, last time.Time
		type span struct{ start, end time.Time }
		var spans []span
		for _, ph := range g.Launch {
			row := launchPhaseRow{Name: ph.Name, Took: ph.Took(now), Running: ph.EndedAt == ""}
			if ph.Step != "" {
				row.Name, row.Inside = ph.Step, true
			}
			if ph.Outcome != "" && ph.Outcome != "ok" {
				row.Outcome = ph.Outcome
			}
			start := parseTime(ph.StartedAt)
			end := now
			if ph.EndedAt != "" {
				end = parseTime(ph.EndedAt)
			}
			for _, o := range spans {
				if !start.Before(o.start) && start.Before(o.end) && !end.After(o.end) {
					row.Inside = true
				}
			}
			spans = append(spans, span{start, end})
			v.Phases = append(v.Phases, row)
			if first.IsZero() || start.Before(first) {
				first = start
			}
			if end.After(last) {
				last = end
			}
		}
		if !first.IsZero() && last.After(first) {
			v.Took = last.Sub(first)
		}
		out = append(out, v)
	}
	return out
}

// starting says whether a run's agent has yet to start, or to start again
// after a wait, and what its launch is doing meanwhile, when a part of it
// said (client.LaunchPhase.Step). A run being recovered isn't: its agent may
// be working.
func starting(r client.Run) (bool, string) {
	launching := r.State == "running" && (r.LaunchState == "launching" || r.LaunchState == "resuming")
	if r.State != "pending" && !launching {
		return false, ""
	}
	if len(r.Segments) > 0 {
		for _, ph := range slices.Backward(r.Segments[len(r.Segments)-1].Launch) {
			if ph.Step != "" && ph.EndedAt == "" {
				return true, ph.Step
			}
		}
	}
	return true, ""
}

// workFuncs are the template functions the Work page and its transcript
// use.
var workFuncs = template.FuncMap{
	"prose":     prose,
	"code":      codeOf,
	"inputText": inputText,
	"stamp": func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.Local().Format("15:04:05")
	},
	"orchMark": func(tone string) string {
		switch tone {
		case "park":
			return "parked"
		case "wake":
			return "running"
		case "cancel":
			return "cancelled"
		case "inject":
			return "decision"
		}
		return "queued"
	},
}
