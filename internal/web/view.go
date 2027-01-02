package web

import (
	"bytes"
	"context"
	"encoding/json"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// The Work list, Needs you and a Work's page are drawn in the browser by
// the React app in app/ (built into static/view.js). The server decides
// everything they say: it sends each page its data as JSON, inside the page
// on a load and alone with ?format=json when the page refreshes itself. The
// types here are that data; app/src/types.ts mirrors them.

// view is what the app draws: one of List, Needs, Work or Missing.
type view struct {
	CSRF string `json:"csrf"`
	// Back is where a change made on the page returns to.
	Back string `json:"back"`
	// Now is the server's time, which every duration on the page is
	// counted to, so a browser with a wrong clock shows right ones.
	Now      int64  `json:"now"`
	Title    string `json:"title"`
	NeedsYou int    `json:"needs_you"`
	// NoShell leaves out the commands a page would suggest (Options.NoShell).
	NoShell bool   `json:"no_shell,omitempty"`
	Error   string `json:"error,omitempty"`
	// Status is the status bar now, for a page that refreshes itself; on a
	// load the server draws it.
	Status *statusBar `json:"status,omitempty"`
	// Unread is that the daemon gave nothing to draw, only Error: a page
	// that has data keeps it.
	Unread  bool         `json:"unread,omitempty"`
	List    *listView    `json:"list,omitempty"`
	Needs   *needsView   `json:"needs,omitempty"`
	Work    *detailView  `json:"work,omitempty"`
	Missing *workMissing `json:"missing,omitempty"`
}

// showView answers r with v: the JSON alone for ?format=json, else the page
// with it inside. A page whose status isn't 200 sets p.Status.
func (s *Server) showView(w http.ResponseWriter, r *http.Request, p *page, v view) {
	v.NoShell = s.opts.NoShell
	v.CSRF, v.Back, v.Now, v.Title, v.Error = s.formToken(r), pageURL(r), millis(s.opts.Now()), p.Title, p.Err
	if r.URL.Query().Get("format") != "json" {
		// The app shows the error itself, beside what could be read.
		p.Err = ""
		s.render(w, r, "view", p, v)
		return
	}
	v.NeedsYou = s.needsYou(r.Context())
	if _, bar, err := s.status(r.Context()); err == nil {
		v.Status = bar
	}
	var b bytes.Buffer
	if err := json.NewEncoder(&b).Encode(v); err != nil {
		http.Error(w, "render failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if p.Status != 0 {
		w.WriteHeader(p.Status)
	}
	_, _ = w.Write(b.Bytes())
}

// pageQuery is the page's own query: r's without the format the app asks
// for, so its data links to pages.
func pageQuery(r *http.Request) url.Values {
	q := r.URL.Query()
	q.Del("format")
	return q
}

// pageURL is the page r is for, whichever way it is read.
func pageURL(r *http.Request) string {
	if q := pageQuery(r); len(q) > 0 {
		return r.URL.Path + "?" + q.Encode()
	}
	return r.URL.Path
}

// viewJSON is v for the page's data block. Go's encoder escapes <, > and &,
// so nothing in it can end the block.
func viewJSON(v view) (template.JS, error) {
	b, err := json.Marshal(v)
	return template.JS(b), err //nolint:gosec // JSON with <, > and & escaped, in a block the browser never runs
}

// millis is t in Unix milliseconds, 0 for no time.
func millis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// lifeView is a Work's time so far: when it opened and closed (End is 0
// while it is open), how long agents ran in it and each stretch they did.
type lifeView struct {
	Start int64      `json:"start"`
	End   int64      `json:"end"`
	Ran   int64      `json:"ran"`
	Spans []lifeSpan `json:"spans"`
}

// lifeSpan is one stretch of active time; B is 0 while it runs. Tone is run,
// fail or muted.
type lifeSpan struct {
	// Turn and Segment name the stretch in the Work's history.
	Turn    int    `json:"turn"`
	Segment int    `json:"segment"`
	A       int64  `json:"a"`
	B       int64  `json:"b"`
	Tone    string `json:"tone"`
}

func lifeOf(v workView, now time.Time) lifeView {
	l := lifeView{Start: millis(v.Created), Ran: v.Active(now).Milliseconds(), Spans: []lifeSpan{}}
	if !v.Open() {
		l.End = millis(v.End(now))
	}
	for _, t := range v.Turns {
		for i, s := range t.Segments {
			l.Spans = append(l.Spans, lifeSpan{Turn: int(t.Attempt), Segment: i + 1, A: millis(s.Start), B: millis(s.End), Tone: toneOf(t.Run)})
		}
	}
	return l
}

// toneOf is how a run ended, for its colour. One a usage limit or an outage
// stopped is no failure.
func toneOf(r client.Run) string {
	switch {
	case r.State == "cancelled", r.CarriesOn():
		return "muted"
	case r.State == "failed":
		return "fail"
	}
	return "run"
}

// menuItem is one thing a person can do to a Work: an operator control or
// an action an extension offers. Its Href is the confirmation.
type menuItem struct {
	Label string `json:"label"`
	Href  string `json:"href,omitempty"`
	// Note is why the control is off, or which extension offers the action.
	Note        string `json:"note,omitempty"`
	Destructive bool   `json:"destructive,omitempty"`
	// Extension says an extension offers it.
	Extension bool `json:"extension,omitempty"`
}

// menuOf is what a person can do to w, in the menu's order.
func menuOf(w workView, pinned, back string) []menuItem {
	out := []menuItem{}
	for _, a := range w.Actions {
		out = append(out, menuItem{Label: a.Label, Href: extHref(a, w, back), Note: "from " + providerName(a.Provider), Extension: true})
	}
	cs := controls(w, pinned)
	for _, destructive := range []bool{false, true} {
		for _, c := range cs {
			if c.Destructive != destructive {
				continue
			}
			it := menuItem{Label: c.Label, Note: c.Why, Destructive: destructive}
			if c.Enabled {
				it.Href, it.Note = confirmHref(c.ID, w, back), ""
			}
			out = append(out, it)
		}
	}
	return out
}

// workRow is a Work as every list shows it.
type workRow struct {
	// Asked changes whenever an agent has run again, so what a person was
	// typing for one question is never sent as the answer to the next.
	Asked string `json:"asked,omitempty"`
	ID    string `json:"id"`
	Title string `json:"title"`
	// Ref is the source's short name for the Work, else the source, when
	// there is one the scope's name doesn't say already.
	Ref string `json:"ref"`
	// Scope is the scope's ID, for links, and ScopeName what to call it.
	Scope     string `json:"scope"`
	ScopeName string `json:"scope_name"`
	Requester string `json:"requester,omitempty"`
	Group     string `json:"group"`
	Kind      string `json:"kind"`
	Label     string `json:"label"`
	// Line says in a sentence what the Work is doing or waiting for, or
	// what it came to.
	Line string `json:"line"`
	// Since is when the Work came to be as it is.
	Since int64      `json:"since"`
	Life  lifeView   `json:"life"`
	Menu  []menuItem `json:"menu"`
	// Primary is the one thing to do next, when there is one.
	Primary  *menuItem `json:"primary,omitempty"`
	Holdable bool      `json:"holdable,omitempty"`
	Held     bool      `json:"held,omitempty"`
}

// rowMaker builds rows for one request: the sources' and scopes' names and
// the scopes' bindings are read as the person it is for.
type rowMaker struct {
	sources  sourceNames
	scope    func(id string) string
	bindings func(scope string) []client.Binding
	back     string
	now      time.Time
}

func (s *Server) rows(ctx context.Context, r *http.Request, scopes []client.Scope) rowMaker {
	known := map[string][]client.Binding{}
	return rowMaker{sources: s.sources(ctx), scope: scopeNamer(scopes), back: pageURL(r), now: s.opts.Now(), bindings: func(scope string) []client.Binding {
		b, ok := known[scope]
		if !ok {
			b = s.scopeBindings(ctx, scope)
			known[scope] = b
		}
		return b
	}}
}

func (m rowMaker) row(w workView) workRow {
	r := workRow{ID: w.ID, Title: w.Title, Ref: w.Ref, Scope: w.ScopeID, ScopeName: m.scope(w.ScopeID), Group: w.Disp.Group, Kind: w.Disp.Kind, Label: w.Disp.Label, Line: m.line(w), Since: millis(w.Disp.Since), Life: lifeOf(w, m.now), Holdable: holdable(w), Held: w.Hold != nil}
	if n := len(w.Turns); n > 0 {
		r.Asked = strconv.Itoa(int(w.Turns[n-1].Attempt)) + "." + strconv.Itoa(len(w.Turns[n-1].Segments))
	}
	if r.Ref == "" {
		r.Ref = m.sources.beside(r.ScopeName, w)
	}
	if w.Display != nil {
		r.Requester = w.Display.Requester
	}
	pinned := ""
	if w.State == "ready" {
		// Only ready Work can be stuck on a binding the scope lost.
		pinned = pinnedBinding(w, m.bindings(w.ScopeID))
	}
	r.Menu = menuOf(w, pinned, m.back)
	switch c := primaryControl(w, pinned); {
	case w.Disp.Kind == "decision":
		r.Primary = &menuItem{Label: "Answer", Href: workHref(w.ID, 0)}
	case w.Disp.Kind == "asked":
		r.Primary = &menuItem{Label: "Open", Href: workHref(w.ID, 0)}
	case c != nil && c.Enabled:
		r.Primary = &menuItem{Label: c.Label, Href: confirmHref(c.ID, w, m.back)}
	}
	return r
}

func (m rowMaker) line(w workView) string {
	switch w.Disp.Group {
	case "running":
		if t := liveTurn(w); t != nil {
			return m.woke(wakeType(*t))
		}
	case "waiting":
		if w.Wait != nil && w.Wait.Description != "" {
			return waitingFor(*w.Wait)
		}
	}
	return w.Disp.Detail
}

// waitingFor is a Wait's own words as a sentence: "Waiting for checks on PR
// #137 (3 of 7 finished)", "Waiting until Mon 09:00".
func waitingFor(w client.Wait) string {
	d := w.Description
	if d == "" {
		return "Waiting"
	}
	if !strings.HasPrefix(d, "until ") && !strings.HasPrefix(d, "for ") {
		d = "for " + d
	}
	if w.Progress != "" {
		d += " (" + w.Progress + ")"
	}
	return "Waiting " + d
}

// wakeType is the type of the Event behind a turn's latest stretch.
func wakeType(t turnInfo) string {
	switch {
	case t.CurrentTrigger != nil && t.CurrentTrigger.Type != "":
		return t.CurrentTrigger.Type
	case t.Trigger != nil && t.Trigger.Type != "":
		return t.Trigger.Type
	case t.Attempt > 1:
		return "core.retry.due"
	}
	return ""
}

// coreWakes are what the core's own Events are called. An extension's are
// read from their type (woke), so the view knows no extension's.
var coreWakes = map[string]string{
	"core.work.created":        "Started",
	"core.retry.due":           "Retry",
	"core.manual.retry":        "Run again by an operator",
	"core.manual.wake":         "Woken by an operator",
	"core.wait.timeout":        "Wait timed out",
	"core.execution.timeout":   "Time limit reached",
	"core.work.source_moved":   "Ended: its source moved to another scope",
	"core.work.source_unheard": "Told that something it followed moved to another scope",
	"core.limit.held":          "Held at a usage limit",
	"core.limit.released":      "Usage limit over",
	"core.outage.held":         "Held for an outage",
	"core.outage.released":     "Outage hold over",
	"core.secret.held":         "Held for a secret",
	"core.secret.released":     "Secret stored",
}

// woke says what an Event of a type is, from the type's own words:
// "github.checks.failed" is "Checks failed". A type with one word after its
// family keeps the family's name: "slack.message" is "Slack message".
func (m rowMaker) woke(typ string) string {
	if typ == "" {
		return "Started"
	}
	if s, ok := coreWakes[typ]; ok {
		return s
	}
	words := func(s string) string {
		return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == '.' || r == '_' || r == '-' }), " ")
	}
	family, rest, ok := strings.Cut(typ, ".")
	if !ok || rest == "" {
		return sentence(words(typ))
	}
	if strings.ContainsAny(rest, "._-") {
		return sentence(words(rest))
	}
	return sentence(m.sources.label(family) + " " + rest)
}

// sentence is s with its first letter a capital.
func sentence(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// listView is the Work list.
type listView struct {
	Tabs []tabView `json:"tabs"`
	// Waiting are what waiting Work waits on, when the list shows only it.
	Waiting []tabView   `json:"waiting,omitempty"`
	Query   string      `json:"query"`
	Filters []facetView `json:"filters"`
	Tokens  []token     `json:"tokens,omitempty"`
	Clear   string      `json:"clear"`
	All     string      `json:"all"`
	Groups  []groupView `json:"groups"`
	// OpenFor and Ran are how long the Work listed has been open and how
	// long agents ran in it, in milliseconds.
	OpenFor int64 `json:"open_for"`
	Ran     int64 `json:"ran"`
	// More reads more closed Work, when Shown of Closed are listed.
	More   string `json:"more,omitempty"`
	Shown  int    `json:"shown"`
	Closed int    `json:"closed"`
	// Empty says why nothing is listed: unread, nowork, calm, nostate or
	// nomatch.
	Empty string `json:"empty,omitempty"`
	// Unread is the Work that couldn't be read, which Faceted and Closed
	// leave out: open, finished or all.
	Unread  string `json:"unread,omitempty"`
	Faceted int    `json:"faceted"`
	State   string `json:"state"`
	// Start offers Start Work.
	Start bool `json:"start"`
}

type tabView struct {
	Label string `json:"label"`
	Href  string `json:"href"`
	N     int    `json:"n"`
	On    bool   `json:"on,omitempty"`
	// Unread is that N isn't known: the Work it counts couldn't be read.
	Unread bool `json:"unread,omitempty"`
}

type groupView struct {
	Key   string    `json:"key"`
	Label string    `json:"label"`
	N     int       `json:"n"`
	Rows  []workRow `json:"rows"`
}

func (c railCell) tab() tabView {
	return tabView{Label: c.Label, Href: c.Href, N: c.N, On: c.On, Unread: c.Unread}
}

// tabs are the Work list's, which need none of its rows.
func (d runsData) tabs() []tabView {
	var out []tabView
	for _, c := range d.Rail {
		out = append(out, c.tab())
	}
	return out
}

func (m rowMaker) list(d runsData) *listView {
	filters := slices.Concat(d.Facets, d.Orders)
	for i := range filters {
		filters[i].Opts = orEmpty(filters[i].Opts)
	}
	v := &listView{Query: d.Query.Q, Filters: filters, Tokens: d.Tokens, Clear: d.ClearHref, All: d.AllHref, More: d.MoreHref, Shown: d.Shown, Closed: d.Closed, Empty: d.Empty, Unread: d.Unread, Faceted: d.Faceted, State: d.GroupLabel, Start: d.Start, Groups: []groupView{}}
	v.Tabs = d.tabs()
	if d.Query.G == "waiting" && len(d.Sub) > 1 {
		v.Waiting = append(v.Waiting, d.SubAny.tab())
		for _, c := range d.Sub {
			v.Waiting = append(v.Waiting, c.tab())
		}
	}
	for _, sec := range d.Sections {
		g := groupView{Key: sec.Key, Label: sec.Label, N: sec.N}
		for _, w := range sec.Works {
			r := m.row(w)
			v.OpenFor += w.Elapsed(m.now).Milliseconds()
			v.Ran += r.Life.Ran
			g.Rows = append(g.Rows, r)
		}
		v.Groups = append(v.Groups, g)
	}
	return v
}

// needsView is Needs you.
type needsView struct {
	Decisions []decisionView `json:"decisions"`
	Asks      []askItem      `json:"asks"`
	Repairs   []repairItem   `json:"repairs"`
	Held      []heldItem     `json:"held"`
	Watch     []workRow      `json:"watch"`
	Receipts  []receiptItem  `json:"receipts"`
	// Unread is that the open Work couldn't all be read, so more may be
	// blocked on a person than is listed.
	Unread bool `json:"unread,omitempty"`
	// Tabs are the Work list's, when Needs you is one of them (needsTab).
	Tabs []tabView `json:"tabs,omitempty"`
	// Start offers Start Work, as the list does, when it is one of its tabs.
	Start bool `json:"start,omitempty"`
}

type decisionView struct {
	workRow
	Panels []client.Panel `json:"panels"`
	// Extra are the actions no panel shows.
	Extra []client.Action `json:"extra"`
}

// askItem is Work whose last turn asked something of a person.
type askItem struct {
	workRow
	// Dismiss finishes the Work instead.
	Dismiss *menuItem `json:"dismiss,omitempty"`
}

// dismissal finishes Work that asked something of a person without it: the
// way to clear it from Needs you.
func (m rowMaker) dismissal(w workView) *menuItem {
	return &menuItem{Label: "Finish without " + w.Last().declared().Asked(), Href: confirmHref("cancel-work", w, m.back)}
}

type repairItem struct {
	workRow
	// Failure is why it failed, when its executor said.
	Failure *failureNote `json:"failure,omitempty"`
	// History links to the failed run.
	History string `json:"history"`
}

type heldItem struct {
	workRow
	Reason string `json:"reason"`
	// Release is the confirmation to release it.
	Release string `json:"release"`
}

type receiptItem struct {
	At      int64  `json:"at"`
	Summary string `json:"summary"`
	Call    string `json:"call"`
	Event   string `json:"event,omitempty"`
	Work    string `json:"work,omitempty"`
	Href    string `json:"href,omitempty"`
}

func (m rowMaker) needs(d attentionData) *needsView {
	v := &needsView{Decisions: []decisionView{}, Asks: []askItem{}, Repairs: []repairItem{}, Held: []heldItem{}, Watch: []workRow{}, Receipts: []receiptItem{}}
	for _, w := range d.Decisions {
		v.Decisions = append(v.Decisions, decisionView{workRow: m.row(w), Panels: actingPanels(w.Panels), Extra: orEmpty(unshown(w.Actions, w.Panels))})
	}
	for _, w := range d.Asks {
		v.Asks = append(v.Asks, askItem{workRow: m.row(w), Dismiss: m.dismissal(w)})
	}
	for _, w := range d.Repairs {
		t := lastFailed(w)
		it := repairItem{workRow: m.row(w), Failure: failureOf(t), History: workHref(w.ID, 0)}
		if t != nil {
			it.History = workHref(w.ID, int(t.Attempt))
		}
		v.Repairs = append(v.Repairs, it)
	}
	for _, w := range d.Held {
		v.Held = append(v.Held, heldItem{workRow: m.row(w), Reason: w.Hold.Reason, Release: confirmHref("release", w, m.back)})
	}
	for _, w := range d.Watch {
		v.Watch = append(v.Watch, m.row(w))
	}
	for _, r := range d.Receipts {
		v.Receipts = append(v.Receipts, receiptItem{At: millis(r.At), Summary: r.Summary, Call: r.Call, Event: r.Event, Work: r.Work, Href: r.Href})
	}
	return v
}

// actingPanels are the panels that offer an action.
func actingPanels(ps []client.Panel) []client.Panel {
	out := []client.Panel{}
	for _, p := range ps {
		if panelActs(p) {
			out = append(out, p)
		}
	}
	return out
}

// orEmpty is xs, or an empty list for none, which JSON writes as [].
func orEmpty[T any](xs []T) []T {
	if xs == nil {
		return []T{}
	}
	return xs
}
