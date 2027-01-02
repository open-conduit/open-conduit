package web

import (
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/cli/runview"
	"github.com/open-conduit/open-conduit/internal/cli/spend"
)

// detailView is a Work's page: what it is, what it waits for, and its
// history, one entry for each stretch an agent ran.
type detailView struct {
	workRow
	State    string               `json:"state"`
	Revision string               `json:"revision"`
	WorkKind string               `json:"work_kind"`
	Created  int64                `json:"created"`
	Keys     []string             `json:"keys"`
	Links    []client.DisplayLink `json:"links"`
	// Summary is what the latest run came to.
	Summary string    `json:"summary,omitempty"`
	Wait    *waitView `json:"wait,omitempty"`
	// Idle says what starts the next run of Work whose turn ended without a
	// Wait.
	Idle string `json:"idle,omitempty"`
	// Ask is what the last turn left a person to do.
	Ask    *askView  `json:"ask,omitempty"`
	Hold   *holdView `json:"hold,omitempty"`
	Repair *fixView  `json:"repair,omitempty"`
	// Acting are the panels that offer an action; Panels the others.
	Acting []client.Panel `json:"acting"`
	Panels []client.Panel `json:"panels"`
	// Extra are the actions no panel shows.
	Extra []client.Action `json:"extra"`
	Runs  []stretch       `json:"runs"`
	// Request is what was asked, Came what came of it and Story everything
	// between, oldest first.
	Request askedView   `json:"request"`
	Came    cameView    `json:"came"`
	Story   []storyItem `json:"story"`
	// Message offers a box to write to the Work, when it can take one.
	Message *messageView `json:"message,omitempty"`
	Dropped int          `json:"dropped,omitempty"`
	Turns   []turnView   `json:"turns"`
	Events  []eventView  `json:"events"`
	Related []workRow    `json:"related"`
	Facts   factsView    `json:"facts"`
	// Flow is what the Work is part of, when that is more than itself.
	Flow *flowView `json:"flow,omitempty"`
}

// waitView is what waiting Work waits for. Said is empty when its last run
// recorded no Wait: it then resumes on any Event routed to it.
type waitView struct {
	Said string `json:"said,omitempty"`
	// Types are the Events that end the wait, in words.
	Types []string `json:"types,omitempty"`
	Due   int64    `json:"due,omitempty"`
}

// askView is what a turn that ended asking something of a person left them
// to do.
type askView struct {
	// For is what it asked for, in words that follow "needs".
	For string `json:"for"`
	// Text and Body are what the agent last wrote and At when, as in
	// storyItem; empty when no words of its own are known.
	Text string `json:"text,omitempty"`
	Body string `json:"body,omitempty"`
	At   int64  `json:"at,omitempty"`
	// Links are where it wrote that, or what it made.
	Links []client.DisplayLink `json:"links,omitempty"`
	// Dismiss finishes the Work instead.
	Dismiss *menuItem `json:"dismiss"`
}

type holdView struct {
	Reason string `json:"reason,omitempty"`
	At     int64  `json:"at"`
	// Retried says the Work is tried again by itself, so a release only tries it
	// sooner and it is held again if what it waits for still isn't there.
	Retried bool `json:"retried,omitempty"`
	// Resets is when a usage limit's provider said that it lifts, if it did, and
	// CarryOn moves the Work to a binding on another account. Next is when Work
	// held for an outage or for capacity is next tried, if that is known.
	Resets  int64      `json:"resets,omitempty"`
	Next    int64      `json:"next,omitempty"`
	Account string     `json:"account,omitempty"`
	CarryOn []menuItem `json:"carry_on,omitempty"`
	// Waits is what Work held for capacity waits for, as words that follow
	// "waiting for", in place of Reason, whose time is the daemon's. Detail is
	// what the provider said of why, and Ends when it said the cause ends.
	Waits  string `json:"waits,omitempty"`
	Detail string `json:"detail,omitempty"`
	Ends   int64  `json:"ends,omitempty"`
	// Starts says how the Work starts by itself, where Reason doesn't.
	Starts string `json:"starts,omitempty"`
}

// fixView is what stopped Work needs before it goes on.
type fixView struct {
	Label   string       `json:"label"`
	Text    string       `json:"text"`
	Failure *failureNote `json:"failure,omitempty"`
	// Policy says retry policy gave up, and why.
	Policy string `json:"policy,omitempty"`
	Hold   string `json:"hold"`
}

// stretch is one segment of a run: what woke the Work, how long an agent
// ran and what came of it.
type stretch struct {
	Turn int `json:"turn"`
	// Segment is the segment's number in its run, from 1.
	Segment int `json:"segment"`
	// Woke says what started it; Type is the Event's type.
	Woke string `json:"woke"`
	Type string `json:"type,omitempty"`
	A    int64  `json:"a"`
	B    int64  `json:"b"`
	Tone string `json:"tone"`
	// Summary is what it came to, in the agent's words; Then what the Work
	// waited for after it.
	Summary string       `json:"summary,omitempty"`
	Then    string       `json:"then,omitempty"`
	Failure *failureNote `json:"failure,omitempty"`
	// Report is the write-up the run left, as HTML.
	Report string `json:"report,omitempty"`
	// Result is what the run handed back to whoever asked for the Work
	// (domain.TurnDeclaration.Result), as HTML.
	Result string `json:"result,omitempty"`
	// Refused is that it came to nothing and is tried again: it never
	// started, for want of a runner (client.Run.NoCapacity), or it stopped
	// at its account's usage limit or for an outage (client.Run.CarriesOn).
	Refused bool `json:"refused,omitempty"`
	// Followed says what became of a run that failed or was refused.
	Followed string `json:"followed,omitempty"`
	// event is the Event that woke it, when one is known, and until what a
	// refused run waits for, in words that follow "when".
	event string
	until string
	// worded is that Result is the agent's words, not another JSON value,
	// and lead the summary to show above it, when that adds something.
	worded bool
	lead   string
}

// turnView is a run's record: what it ran on and what it used.
type turnView struct {
	N         int    `json:"n"`
	ID        string `json:"id"`
	State     string `json:"state"`
	Binding   string `json:"binding,omitempty"`
	Executor  string `json:"executor,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Cost      string `json:"cost,omitempty"`
	Tokens    string `json:"tokens,omitempty"`
	Deadline  int64  `json:"deadline,omitempty"`
	// Starting says the agent has yet to start, and Doing what is being
	// done before it can.
	Starting bool   `json:"starting,omitempty"`
	Doing    string `json:"doing,omitempty"`
	// Launches say where the time before the executor ran went.
	Launches []launchItem `json:"launches,omitempty"`
}

type launchItem struct {
	Label  string      `json:"label"`
	Took   int64       `json:"took"`
	Phases []phaseItem `json:"phases"`
}

type phaseItem struct {
	Name    string `json:"name"`
	Inside  bool   `json:"inside,omitempty"`
	Took    int64  `json:"took"`
	Running bool   `json:"running,omitempty"`
	Outcome string `json:"outcome,omitempty"`
}

// eventView is one Event with how routing handled it.
type eventView struct {
	ID         string             `json:"id"`
	Sequence   string             `json:"sequence"`
	Type       string             `json:"type"`
	Woke       string             `json:"woke"`
	Source     string             `json:"source"`
	Actor      string             `json:"actor,omitempty"`
	At         int64              `json:"at"`
	ReceivedAt int64              `json:"received_at"`
	Effect     string             `json:"effect"`
	Turn       int                `json:"turn,omitempty"`
	Route      *client.EventRoute `json:"route,omitempty"`
	// Skip and Reroute offer the routing controls.
	Skip    bool `json:"skip,omitempty"`
	Reroute bool `json:"reroute,omitempty"`
	// Erased is who had what the Event carried erased, and when.
	Erased string `json:"erased,omitempty"`
}

type factsView struct {
	ScopeName  string `json:"scope_name"`
	Route      string `json:"route,omitempty"`
	Handler    string `json:"handler,omitempty"`
	Policy     string `json:"policy,omitempty"`
	PolicyText string `json:"policy_text,omitempty"`
	Generation string `json:"generation,omitempty"`
	Binding    string `json:"binding,omitempty"`
	Executor   string `json:"executor,omitempty"`
	Cost       string `json:"cost,omitempty"`
	// Reported is how many of the runs said what they used.
	Reported int `json:"reported"`
}

func (m rowMaker) detail(d workData, open []workView) *detailView {
	w := d.W
	v := &detailView{workRow: m.row(w), State: w.State, Revision: w.Revision, WorkKind: w.Kind, Created: millis(w.Created), Keys: []string{}, Links: []client.DisplayLink{}, Summary: w.Summary, Acting: []client.Panel{}, Panels: []client.Panel{}, Extra: orEmpty(unshown(w.Actions, w.Panels)), Runs: []stretch{}, Turns: []turnView{}, Events: []eventView{}, Related: []workRow{}}
	for _, k := range w.CorrelationKeys {
		v.Keys = append(v.Keys, k.ExternalID)
	}
	if w.Display != nil {
		v.Links = append(v.Links, w.Display.Links...)
	}
	for _, p := range w.Panels {
		if panelActs(p) {
			v.Acting = append(v.Acting, p)
		} else {
			v.Panels = append(v.Panels, p)
		}
	}
	switch asks := w.Disp.Kind == "asked"; {
	case w.Disp.Group == "waiting", asks && w.Waits():
		v.Wait = m.wait(w.Wait)
	case w.Disp.Group == "idle", asks:
		v.Idle = m.next(w)
	}
	if h := w.Hold; h != nil {
		v.Hold = &holdView{Reason: h.Reason, At: millis(parseTime(h.At))}
		switch h.Kind {
		case client.HoldOutage:
			v.Hold.Retried, v.Hold.Next, v.Hold.Account = true, millis(parseTime(h.Until)), h.Account
		case client.HoldCapacity:
			v.Hold.Retried, v.Hold.Next, v.Hold.Ends = true, millis(parseTime(h.Until)), millis(parseTime(h.EndsAt))
			v.Hold.Reason = ""
			if d := strings.TrimRight(h.Detail, ". "); d != "" {
				v.Hold.Detail = sentence(d) + "."
			}
			v.Hold.Waits = strings.TrimSpace(h.Capacity + " capacity")
			v.Hold.Starts = "It starts by itself when there is room."
		case client.HoldSecret:
			v.Hold.Retried, v.Hold.Starts = true, "It starts by itself once it is stored."
		case client.HoldAdmission:
			v.Hold.Starts = "It starts by itself when a place opens."
		case client.HoldUsageLimit:
			v.Hold.Retried, v.Hold.Resets, v.Hold.Account = true, millis(parseTime(h.ResetsAt)), h.Account
			for _, b := range h.CarryOn {
				v.Hold.CarryOn = append(v.Hold.CarryOn, menuItem{Label: "Carry on with " + b, Href: carryOnHref(w, b, m.back)})
			}
		}
	}
	if r := repairOf(w); r != nil {
		policy := retryStopped(r.Retry)
		if policy == "" && w.Last().State == "failed" {
			policy = "No retry is due. " + m.next(w)
		}
		v.Repair = &fixView{Label: r.Label, Text: r.Text, Failure: r.Failure, Policy: policy, Hold: confirmHref("hold", w, m.back)}
	}
	types := map[string]string{}
	for _, e := range w.Events {
		types[e.ID] = e.Type
	}
	for _, t := range w.Turns {
		v.Dropped += t.SegmentsDropped
		v.Runs = append(v.Runs, m.stretches(t, types, d.Waits)...)
		v.Turns = append(v.Turns, turnOf(t, m.now))
	}
	followed(v.Runs)
	v.Story = m.story(w, v.Runs)
	v.Request, v.Came, v.Message = askedOf(w, v.Story), cameOf(v.Story, v.Runs), messageTo(w)
	if w.Disp.Kind == "asked" {
		v.Ask, v.Came = m.ask(w, v.Story, v.Runs)
	}
	v.Flow = flowOf(d.Flow)
	turns := eventTurns(w)
	for _, e := range w.Events {
		stuck, erased := !e.Routed, ""
		if e.Erased != nil {
			erased = e.Erased.String()
		}
		v.Events = append(v.Events, eventView{ID: e.ID, Sequence: e.Sequence, Type: e.Type, Woke: m.woke(e.Type), Source: e.Source, Actor: e.Actor, At: millis(parseTime(e.OccurredAt)), ReceivedAt: millis(parseTime(e.ReceivedAt)), Effect: effectWord(e), Turn: turns[e.ID], Route: e.Route, Skip: stuck, Reroute: stuck || e.Disposition == "failed" || e.Disposition == "skipped", Erased: erased})
	}
	for _, o := range related(w, open) {
		v.Related = append(v.Related, m.row(o))
	}
	f := factsOf(w, d.Config, d.ConfigOK)
	v.Facts = factsView{ScopeName: v.ScopeName, Route: f.Route, Handler: f.Handler, Policy: f.Policy, PolicyText: f.PolicyText, Generation: f.Generation, Binding: w.Binding, Executor: w.Executor, Reported: f.Reported}
	v.Facts.Cost = costWords(f.Cost, f.Plan)
	return v
}

// next says what starts the next run of Work with nothing queued: news from a source it has a
// correlation key of.
func (m rowMaker) next(w workView) string {
	var from []string
	for _, k := range w.CorrelationKeys {
		if k.Source == domain.LineageSource {
			continue
		}
		if l := m.sources.label(sourceFamily(k.Source)); !slices.Contains(from, l) {
			from = append(from, l)
		}
	}
	if len(from) == 0 {
		return "It runs again when something new comes in for it."
	}
	return "It runs again when something new comes in from " + strings.Join(from, " or ") + "."
}

func (m rowMaker) wait(w *client.Wait) *waitView {
	if w == nil {
		return &waitView{}
	}
	v := &waitView{Said: waitingFor(*w), Due: millis(parseTime(w.DueAt))}
	seen := map[string]bool{}
	for _, t := range awaitedTypes(*w) {
		if s := m.woke(t); !seen[s] {
			seen[s] = true
			v.Types = append(v.Types, s)
		}
	}
	return v
}

// retryStopped says why retry policy will not run failed Work again by
// itself.
func retryStopped(r *client.RetryStatus) string {
	if r == nil || !r.Exhausted && !r.Blocked {
		return ""
	}
	s := "Retries are blocked"
	if r.Exhausted {
		s = "Retries used up after " + plural(r.FailureCount, "failure")
	}
	if r.BlockedReason != "" {
		s += " (" + r.BlockedReason + ")"
	}
	return s + "."
}

// stretches are a run's, one for each segment it keeps. types are the types
// of the Work's Events by ID.
func (m rowMaker) stretches(t turnInfo, types map[string]string, waits []client.Wait) []stretch {
	tone := toneOf(t.Run)
	var out []stretch
	if len(t.Segments) == 0 {
		// It has not started: a pending run, or one refused before it began.
		out = append(out, stretch{Turn: int(t.Attempt), Segment: 1, A: millis(parseTime(t.CreatedAt)), B: millis(parseTime(t.FinishedAt)), Tone: tone})
	}
	for i, s := range t.Segments {
		out = append(out, stretch{Turn: int(t.Attempt), Segment: i + 1, A: millis(s.Start), B: millis(s.End), Tone: "run"})
	}
	for i := range out {
		x := &out[i]
		var g client.RunSegment
		if i < len(t.Run.Segments) {
			g = t.Run.Segments[i]
		}
		switch {
		case g.Relaunched:
			x.Woke = "Started again after its process was lost"
		case g.Recovered:
			x.Woke = "Carried on after the daemon lost touch with it"
		case i == 0 && t.SegmentsDropped == 0:
			first := t
			first.CurrentTrigger = nil
			x.Type = wakeType(first)
			x.Woke = m.woke(x.Type)
			if first.Trigger != nil {
				x.event = first.Trigger.ID
			}
		case types[g.WakeEventID] != "":
			x.Type, x.event = types[g.WakeEventID], g.WakeEventID
			x.Woke = m.woke(x.Type)
		default:
			x.Woke = "Woken by an event"
		}
		if g.Parked {
			x.Then = waitedAfter(t.ID, x.A, x.B, waits)
		}
	}
	last := &out[len(out)-1]
	last.Tone = tone
	switch {
	case t.Live():
	case t.NoCapacity():
		last.Refused, last.until = true, "a runner is free"
		last.Summary = "No runner was free, so it waited for one."
	case t.NoSecret():
		last.Refused, last.until = true, "the secret is stored"
		last.Summary = "A secret it needs wasn't stored, so it waited for it."
	case t.UsageLimited():
		last.Refused, last.until = true, "the usage limit lifts"
		last.Summary = "Stopped at the account's usage limit. It carries on once that lifts."
	case t.Unanswered():
		last.Refused, last.until = true, "the service answers"
		last.Summary = "Stopped: a service it needs didn't answer. It carries on once that does."
	case t.TurnTimeLimit():
		last.Summary = "Stopped at its time limit. The next run carries on."
	case t.Outcome != nil:
		last.Summary, last.Failure = t.Outcome.Summary, failureOf(&t)
		if t.Erased != nil {
			last.Summary = t.Erased.String()
		}
		if r := outcomeReport(t.Outcome); r != "" {
			last.Report = string(prose(r))
		}
		if r, worded := resultOf(t.declared()); r != "" {
			last.Result, last.worded = string(prose(r)), worded
			// A failure's summary is told as the failure, and one cut from
			// the result's own start would say it twice.
			if tone != "fail" && !strings.HasPrefix(r, strings.TrimSpace(t.Outcome.Summary)) {
				last.lead = t.Outcome.Summary
			}
		}
	case t.State != "parked":
		last.Summary = sentence(t.State)
	}
	return out
}

// waitedAfter is what the Work waited for after a stretch of run id between
// a and b: the last Wait the run set in it.
func waitedAfter(id string, a, b int64, waits []client.Wait) string {
	var said string
	var at int64
	for _, w := range waits {
		// A Wait is recorded as the stretch ends, a moment after it by
		// the runtime's clock.
		c := millis(parseTime(w.CreatedAt))
		if w.ExecutionID == id && w.Description != "" && c >= a && c >= at && (b == 0 || c <= b+int64(10*time.Second/time.Millisecond)) {
			w.Progress = ""
			said, at = waitingFor(w), c
		}
	}
	return said
}

func turnOf(t turnInfo, now time.Time) turnView {
	v := turnView{N: int(t.Attempt), ID: t.ID, State: t.State, Binding: t.ExecutorBinding, Executor: t.Executor}
	if ws := t.Workspace; ws != nil {
		v.Workspace = strings.TrimSpace(ws.Kind + " " + ws.Ref)
	}
	if u := t.Usage; u != nil {
		if u.Cost != nil {
			cost, plan := spend.Money{USD: *u.Cost, Reported: true}, spend.Money{}
			if onPlan(u) {
				cost, plan = plan, cost
			}
			v.Cost = costWords(cost, plan)
		}
		if u.OutputTokens != nil {
			v.Tokens = kTok(*u.OutputTokens) + " out"
			if u.CachedTokens != nil {
				v.Tokens += ", " + kTok(*u.CachedTokens) + " cached"
			}
		}
	}
	if t.Live() {
		v.Deadline = millis(parseTime(t.Deadline))
	}
	v.Starting, v.Doing = starting(t.Run)
	for _, l := range launchesOf(t.Run, now) {
		it := launchItem{Label: l.Label, Took: l.Took.Milliseconds()}
		for _, p := range l.Phases {
			it.Phases = append(it.Phases, phaseItem{Name: p.Name, Inside: p.Inside, Took: p.Took.Milliseconds(), Running: p.Running, Outcome: p.Outcome})
		}
		v.Launches = append(v.Launches, it)
	}
	return v
}

// eventTurns are the numbers of the turns the Work's Events started, by Event
// ID.
func eventTurns(v workView) map[string]int {
	out := map[string]int{}
	for _, t := range v.Turns {
		if t.Trigger != nil {
			out[t.Trigger.ID] = t.Number - runview.TurnCount(t.Run) + 1
		}
		for i, s := range t.Run.Segments {
			if s.WakeEventID != "" {
				out[s.WakeEventID] = t.Number - len(t.Run.Segments) + 1 + i
			}
		}
	}
	return out
}

// maxRelated bounds the Work listed beside a Work.
const maxRelated = 8

// related are the open Works that belong with w: its parent and children,
// and those whose sources link to the same place (an issue and the agents
// reviewing its pull request).
func related(w workView, open []workView) []workView {
	links := map[string]bool{}
	if w.Display != nil {
		for _, l := range w.Display.Links {
			links[l.URL] = true
		}
	}
	var out []workView
	for _, o := range open {
		if o.ID == w.ID || len(out) == maxRelated {
			continue
		}
		kin := o.ID == w.ParentID || o.ParentID == w.ID || w.ParentID != "" && o.ParentID == w.ParentID
		if o.Display != nil {
			for _, l := range o.Display.Links {
				kin = kin || links[l.URL]
			}
		}
		if kin {
			out = append(out, o)
		}
	}
	return out
}
