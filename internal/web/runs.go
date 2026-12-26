package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// The Work list: one row per Work, tabs by state, search and filters, and
// bulk hold and release. Every filter, sort and group is query state, so a
// view survives reload and back.

// railGroups are the state rail's cells after Open, in the order the
// ledger groups them.
var railGroups = []struct{ G, Label string }{
	{"attention", "Needs you"},
	{"running", "Running"},
	{"queued", "Queued"},
	{"waiting", "Waiting"},
	{"idle", "Idle"},
	{"held", "Held"},
	{"closed", "Finished"},
}

// windows are the Changed facet's choices.
var windows = []struct {
	V, Label string
	D        time.Duration
}{
	{"1h", "last hour", time.Hour},
	{"24h", "last 24 hours", 24 * time.Hour},
	{"7d", "last 7 days", 7 * 24 * time.Hour},
}

// sorts are the ledger's orders; the first is the default.
var sorts = []struct{ V, Label string }{
	{"attention", "What needs me first"},
	{"updated", "Recently changed"},
	{"waiting", "Longest in this state"},
	{"active", "Most execution time"},
	{"created", "Newest work"},
}

// facetKeys are the query keys the facets set, which Clear all removes.
var facetKeys = []string{"scope", "source", "executor", "updated", "q"}

// runsQuery is the Work list's URL state.
type runsQuery struct {
	G, W, Q, Scope, Source, Executor, Updated, Sort, By string
}

func parseRunsQuery(q url.Values) runsQuery {
	r := runsQuery{G: q.Get("g"), W: q.Get("w"), Q: strings.TrimSpace(q.Get("q")), Scope: q.Get("scope"), Source: q.Get("source"), Executor: q.Get("executor"), Updated: q.Get("updated"), Sort: q.Get("sort"), By: q.Get("by")}
	if r.G == "" {
		r.G = "open"
	}
	if r.Sort == "" {
		r.Sort = "attention"
	}
	if r.By == "" {
		r.By = "state"
	}
	return r
}

type railCell struct {
	Label, Href string
	N           int
	On          bool
	// Unread is that the Work N counts couldn't be read.
	Unread bool
}

type option struct {
	V     string `json:"v"`
	Label string `json:"label"`
	On    bool   `json:"on,omitempty"`
}

type token struct {
	Label string `json:"label"`
	Href  string `json:"href"`
}

// facetView is one toolbar select: Any is the no-filter choice's label,
// absent for group and sort; Value is the filter set.
type facetView struct {
	Label string   `json:"label"`
	Name  string   `json:"name"`
	Any   string   `json:"any,omitempty"`
	Value string   `json:"value,omitempty"`
	Opts  []option `json:"opts"`
}

type ledgerSection struct {
	Key, Label string
	Works      []workView
	// N is how many Work the section holds, which for closed Work may be
	// more than the rows read.
	N int
}

// closedSet is the closed Work the Work list reads by its query: how many
// closed Work there are and what they can be filtered on (Facets), how
// many the facets leave (Matching), and the rows read when the state filter
// shows them, at most Want.
type closedSet struct {
	Facets   client.WorkFacets
	Matching int
	Rows     []workView
	Want     int
	// Unread is that what the facets leave couldn't be read, so Matching
	// and Rows say nothing of it; Uncounted is that Facets couldn't be.
	Unread, Uncounted bool
}

// closedSorts are the list orders closest to each ledger sort for closed
// Work, whose disposition began when they closed (their last change).
// "Most execution time" has no list order; the rows read are the latest
// closed and sorted as read.
var closedSorts = map[string]string{"attention": "-updated", "updated": "-updated", "waiting": "updated", "active": "-updated", "created": "-created"}

// closedQuery is the list query for the closed Work the facets leave.
func (rq runsQuery) closedQuery(now time.Time) url.Values {
	q := url.Values{}
	for k, v := range map[string]string{"scope_id": rq.Scope, "source": rq.Source, "executor": rq.Executor, "q": rq.Q, "sort": closedSorts[rq.Sort]} {
		if v != "" {
			q.Set(k, v)
		}
	}
	if q.Get("sort") == "" {
		q.Set("sort", "-updated")
	}
	for _, win := range windows {
		if rq.Updated == win.V {
			q.Set("updated_after", now.Add(-win.D).UTC().Format(time.RFC3339Nano))
		}
	}
	return q
}

// faceted says whether a facet narrows the Work.
func (rq runsQuery) faceted() bool {
	return rq.Scope != "" || rq.Source != "" || rq.Executor != "" || rq.Updated != "" || rq.Q != ""
}

// showsClosed says whether the state filter lists closed Work.
func (rq runsQuery) showsClosed() bool { return rq.G == "closed" || rq.G == "all" }

// closedStep is how many more closed rows "Show more" reads.
const closedStep = 50

// wantClosed is how many closed rows the page asks for: closedStep, and
// closedStep more for each "Show more" (the more query key).
func wantClosed(q url.Values) int {
	n, _ := strconv.Atoi(q.Get("more"))
	return closedStep * (1 + min(max(n, 0), 40))
}

type runsData struct {
	Query runsQuery
	// Total is every Work read; Scopes how many scopes they span.
	Total, Scopes int
	// Attention and Running count the faceted Work in those groups.
	Attention, Running                                               int
	Rail                                                             []railCell
	SubAny                                                           railCell
	Sub                                                              []railCell
	ScopeOpts, SourceOpts, ExecOpts, WindowOpts, GroupOpts, SortOpts []option
	// Facets filter and Orders group and sort, as the toolbar shows them.
	Facets, Orders []facetView
	Tokens         []token
	ClearHref      string
	Sections       []ledgerSection
	Rows           int
	// Faceted is how many Work the facets leave, before the state filter.
	Faceted int
	// Unread is the Work that couldn't be read, which no count here
	// includes: "open", "finished" or "all".
	Unread string
	// Empty says which empty state shows: "unread" (what would be here
	// couldn't be read), "nowork", "nomatch" (the facets leave nothing
	// here) or, with no facet set, "calm" (nothing needs you) or
	// "nostate"; GroupLabel names the state filtered to.
	Empty, GroupLabel string
	AllHref           string
	Fresh             bool
	// Start offers Start Work: the person may operate a scope with a
	// binding.
	Start bool
	// MoreHref reads closedStep more closed rows, when more match than
	// are shown; Shown is how many closed rows are.
	MoreHref string
	Shown    int
	// Closed is how many closed Work the facets leave.
	Closed int
}

// href is the page's URL with keys set, and removed where the value is "".
func href(q url.Values, kv ...string) string {
	out := cloneQuery(q)
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] == "" {
			out.Del(kv[i])
		} else {
			out.Set(kv[i], kv[i+1])
		}
	}
	if len(out) == 0 {
		return "/"
	}
	return "/?" + out.Encode()
}

// matches says whether w, whose scope is called scope, passes the facets
// (not the state filter).
func (rq runsQuery) matches(w workView, scope string, now time.Time) bool {
	if rq.Scope != "" && w.ScopeID != rq.Scope {
		return false
	}
	if rq.Source != "" && w.Source != rq.Source {
		return false
	}
	if rq.Executor != "" && w.Executor != rq.Executor {
		return false
	}
	for _, win := range windows {
		if rq.Updated == win.V && now.Sub(w.Updated) > win.D {
			return false
		}
	}
	if rq.Q != "" {
		hay := []string{w.Ref, w.Title, w.ScopeID, scope, w.Summary, w.Disp.Label, w.Disp.Detail, w.Kind, w.ID}
		if d := w.Display; d != nil {
			hay = append(hay, d.Requester)
			for _, l := range d.Links {
				hay = append(hay, l.Label)
			}
		}
		text := strings.ToLower(strings.Join(hay, " "))
		for _, p := range strings.Fields(strings.ToLower(rq.Q)) {
			if !strings.Contains(text, p) {
				return false
			}
		}
	}
	return true
}

// inState says whether w passes the state filter and the waiting sub-rail.
func (rq runsQuery) inState(w workView) bool {
	switch rq.G {
	case "all":
		return true
	case "open":
		return w.Disp.Group != "closed"
	}
	if w.Disp.Group != rq.G {
		return false
	}
	return rq.G != "waiting" || rq.W == "" || w.Disp.Waiting == rq.W
}

func groupOrder(g string) int {
	for i, x := range dispGroups {
		if x == g {
			return i
		}
	}
	return len(dispGroups)
}

// sortWorks orders ws by the named sort, stably.
func sortWorks(ws []workView, by string, now time.Time) {
	less := map[string]func(a, b workView) bool{
		"attention": func(a, b workView) bool {
			if ga, gb := groupOrder(a.Disp.Group), groupOrder(b.Disp.Group); ga != gb {
				return ga < gb
			}
			// What has been blocked longest comes first; other Work by
			// what happened latest.
			if a.Disp.Group == "attention" {
				return a.Disp.Since.Before(b.Disp.Since)
			}
			return a.Disp.Since.After(b.Disp.Since)
		},
		"updated": func(a, b workView) bool { return a.Updated.After(b.Updated) },
		"waiting": func(a, b workView) bool { return a.Disp.Since.Before(b.Disp.Since) },
		"active":  func(a, b workView) bool { return a.Active(now) > b.Active(now) },
		"created": func(a, b workView) bool { return a.Created.After(b.Created) },
	}
	f, ok := less[by]
	if !ok {
		f = less["attention"]
	}
	sort.SliceStable(ws, func(i, j int) bool { return f(ws[i], ws[j]) })
}

// waitingLabel names a sub-rail key: the family's display name, "a time"
// for a timer alone.
func waitingLabel(k string, label func(string) string) string {
	switch k {
	case "time":
		return "a time"
	case "events":
		return "other events"
	}
	return label(k)
}

// holdable says whether a hold would be accepted now, as the runtime
// decides: open Work, not running, not held, with no pending or running
// attempt.
func holdable(w workView) bool {
	if !w.Open() || w.State == "running" || w.Hold != nil {
		return false
	}
	for _, t := range w.Turns {
		if t.Live() {
			return false
		}
	}
	return true
}

// runsView builds the page from the open Work and scopes and the closed
// Work read for it, labelling sources with label.
func runsView(wd world, cl closedSet, q url.Values, now time.Time, label func(string) string) runsData {
	rq := parseRunsQuery(q)
	d := runsData{Query: rq, Total: len(wd.Works) + cl.Facets.Total}
	named := scopeNamer(wd.Scopes)
	listed := map[string]bool{}
	for _, s := range wd.Scopes {
		listed[s.ID] = true
		d.ScopeOpts = append(d.ScopeOpts, option{V: s.ID, Label: named(s.ID), On: s.ID == rq.Scope})
	}
	spans, sources, execs := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var faceted []workView
	for _, w := range wd.Works {
		spans[w.ScopeID] = true
		if w.Source != "" && !sources[w.Source] {
			sources[w.Source] = true
			d.SourceOpts = append(d.SourceOpts, option{V: w.Source, Label: label(w.Source), On: w.Source == rq.Source})
		}
		if w.Executor != "" && !execs[w.Executor] {
			execs[w.Executor] = true
			d.ExecOpts = append(d.ExecOpts, option{V: w.Executor, Label: w.Executor, On: w.Executor == rq.Executor})
		}
		if !listed[w.ScopeID] && w.ScopeID != "" {
			listed[w.ScopeID] = true
			d.ScopeOpts = append(d.ScopeOpts, option{V: w.ScopeID, Label: w.ScopeID, On: w.ScopeID == rq.Scope})
		}
		if rq.matches(w, named(w.ScopeID), now) {
			faceted = append(faceted, w)
		}
	}
	for _, id := range cl.Facets.ScopeIDs {
		spans[id] = true
		if !listed[id] && id != "" {
			listed[id] = true
			d.ScopeOpts = append(d.ScopeOpts, option{V: id, Label: id, On: id == rq.Scope})
		}
	}
	for _, src := range cl.Facets.Sources {
		if !sources[src] {
			sources[src] = true
			d.SourceOpts = append(d.SourceOpts, option{V: src, Label: label(src), On: src == rq.Source})
		}
	}
	for _, ex := range cl.Facets.Executors {
		if !execs[ex] {
			execs[ex] = true
			d.ExecOpts = append(d.ExecOpts, option{V: ex, Label: ex, On: ex == rq.Executor})
		}
	}
	d.Scopes, d.Faceted = len(spans), len(faceted)+cl.Matching
	for _, win := range windows {
		d.WindowOpts = append(d.WindowOpts, option{V: win.V, Label: win.Label, On: win.V == rq.Updated})
	}
	for _, g := range []option{{V: "state", Label: "state"}, {V: "scope", Label: "scope"}, {V: "none", Label: "none"}} {
		g.On = g.V == rq.By
		d.GroupOpts = append(d.GroupOpts, g)
	}
	for _, s := range sorts {
		d.SortOpts = append(d.SortOpts, option{V: s.V, Label: s.Label, On: s.V == rq.Sort})
	}

	d.Facets = []facetView{
		{Label: "Scope", Name: "scope", Any: "all", Value: rq.Scope, Opts: d.ScopeOpts},
		{Label: "Source", Name: "source", Any: "all", Value: rq.Source, Opts: d.SourceOpts},
		{Label: "Executor", Name: "executor", Any: "all", Value: rq.Executor, Opts: d.ExecOpts},
		{Label: "Changed", Name: "updated", Any: "any time", Value: rq.Updated, Opts: d.WindowOpts},
	}
	d.Orders = []facetView{{Label: "Group", Name: "by", Opts: d.GroupOpts}, {Label: "Sort", Name: "sort", Opts: d.SortOpts}}

	counts, waiting := map[string]int{}, map[string]int{}
	open := 0
	counts["closed"], d.Closed = cl.Matching, cl.Matching
	for _, w := range faceted {
		counts[w.Disp.Group]++
		if w.Disp.Group != "closed" {
			open++
		}
		if w.Disp.Group == "waiting" && w.Disp.Waiting != "" {
			waiting[w.Disp.Waiting]++
		}
	}
	d.Attention, d.Running = counts["attention"], counts["running"]
	switch {
	case wd.Unread && cl.Unread:
		d.Unread = "all"
	case wd.Unread:
		d.Unread = "open"
	case cl.Unread:
		d.Unread = "finished"
	}
	d.Rail = append(d.Rail, railCell{Label: "Open", N: open, On: rq.G == "open", Href: href(q, "g", "", "w", ""), Unread: wd.Unread})
	for _, g := range railGroups {
		unread := wd.Unread
		if g.G == "closed" {
			unread = cl.Unread
		}
		d.Rail = append(d.Rail, railCell{Label: g.Label, N: counts[g.G], On: rq.G == g.G, Href: href(q, "g", g.G, "w", ""), Unread: unread})
		if g.G == rq.G {
			d.GroupLabel = strings.ToLower(g.Label)
		}
	}
	if rq.G == "open" {
		d.GroupLabel = "open"
	}
	if rq.G == "waiting" {
		if rq.W != "" {
			d.GroupLabel += " for " + waitingLabel(rq.W, label)
		}
		d.SubAny = railCell{Label: "Anything", N: counts["waiting"], On: rq.W == "", Href: href(q, "w", "")}
		for k, n := range waiting {
			d.Sub = append(d.Sub, railCell{Label: waitingLabel(k, label), N: n, On: rq.W == k, Href: href(q, "w", k)})
		}
		sort.Slice(d.Sub, func(i, j int) bool {
			if d.Sub[i].N != d.Sub[j].N {
				return d.Sub[i].N > d.Sub[j].N
			}
			return d.Sub[i].Label < d.Sub[j].Label
		})
	}

	labels := map[string]string{"scope": "Scope: " + named(rq.Scope), "source": "Source: " + label(rq.Source), "executor": "Executor: " + rq.Executor, "updated": "Changed in the last " + rq.Updated, "q": "“" + rq.Q + "”"}
	set := map[string]string{"scope": rq.Scope, "source": rq.Source, "executor": rq.Executor, "updated": rq.Updated, "q": rq.Q}
	var clear []string
	for _, k := range facetKeys {
		clear = append(clear, k, "")
		if set[k] != "" {
			d.Tokens = append(d.Tokens, token{Label: labels[k], Href: href(q, k, "")})
		}
	}
	d.ClearHref = href(q, clear...)
	d.AllHref = href(q, "g", "all", "w", "")

	var rows []workView
	for _, w := range faceted {
		if rq.inState(w) && w.Disp.Group != "closed" {
			rows = append(rows, w)
		}
	}
	d.Rows = len(rows)
	if rq.showsClosed() {
		rows = append(rows, cl.Rows...)
		d.Rows += cl.Matching
		d.Shown = len(cl.Rows)
		if cl.Matching > len(cl.Rows) && len(cl.Rows) >= cl.Want {
			d.MoreHref = href(q, "more", strconv.Itoa(cl.Want/closedStep))
		}
	}
	sortWorks(rows, rq.Sort, now)
	switch rq.By {
	case "none":
		if len(rows) > 0 {
			d.Sections = []ledgerSection{{Key: "all", Works: rows, N: d.Rows}}
		}
	case "scope":
		var order []string
		by := map[string][]workView{}
		for _, w := range rows {
			if _, ok := by[w.ScopeID]; !ok {
				order = append(order, w.ScopeID)
			}
			by[w.ScopeID] = append(by[w.ScopeID], w)
		}
		for _, id := range order {
			d.Sections = append(d.Sections, ledgerSection{Key: id, Label: named(id), Works: by[id], N: len(by[id])})
		}
	default:
		for _, g := range railGroups {
			var in []workView
			for _, w := range rows {
				if w.Disp.Group == g.G {
					in = append(in, w)
				}
			}
			if len(in) > 0 {
				n := len(in)
				if g.G == "closed" {
					n = cl.Matching
				}
				d.Sections = append(d.Sections, ledgerSection{Key: g.G, Label: g.Label, Works: in, N: n})
			}
		}
	}
	if d.Rows == 0 {
		switch {
		case wd.Unread && rq.G != "closed", cl.Unread && rq.showsClosed():
			d.Empty = "unread"
		case d.Total == 0 && !wd.Unread && !cl.Uncounted:
			d.Empty = "nowork"
		case len(d.Tokens) > 0:
			d.Empty = "nomatch"
		case rq.G == "attention":
			d.Empty = "calm"
		default:
			d.Empty = "nostate"
		}
	}
	return d
}

// runsPage is the Work list.
func (s *Server) runsPage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	p := &page{Title: "Work", Nav: "runs"}
	wd := s.cachedWorld(ctx, true)
	q := pageQuery(r)
	cl, errs := s.closedFor(ctx, parseRunsQuery(q), wantClosed(q))
	p.Err = strings.Join(slices.Concat(wd.Errs, errs), "\n")
	d := runsView(wd, cl, q, s.opts.Now(), s.sources(ctx).label)
	if d.Total == 0 && len(wd.Errs) == 0 {
		if h, err := s.src.Health(ctx); err == nil {
			g, _ := strconv.Atoi(h.ConfigGeneration)
			d.Fresh = g == 0
		}
	}
	if d.Fresh {
		s.render(w, r, "fresh", p, nil)
		return
	}
	d.Start = s.mayStart(ctx)
	list := s.rows(ctx, r, wd.Scopes).list(d)
	if s.opts.BarScript != "" {
		list.Tabs = needsTab(list.Tabs, s.needsYou(ctx), false)
	}
	s.showView(w, r, p, view{List: list, Unread: len(wd.Errs) > 0 && len(wd.Works) == 0})
}

// closedFor reads the closed Work the Work list shows for rq: what every
// closed Work can be filtered on, how many the facets leave, and when the
// state filter lists closed Work, up to want of them with their runs. The
// facets are cached (closedFacets), and without facets they give the count,
// so the default view reads no closed Work at all.
func (s *Server) closedFor(ctx context.Context, rq runsQuery, want int) (closedSet, []string) {
	cl := closedSet{Want: want}
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		errs      []string
		facetsErr error
	)
	keep := func(err error) {
		if err != nil {
			mu.Lock()
			errs = append(errs, closedErr(err))
			mu.Unlock()
		}
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		cl.Facets, facetsErr = s.closedFacets(ctx)
		keep(facetsErr)
	}()
	q := rq.closedQuery(s.opts.Now())
	switch {
	case rq.showsClosed():
		var err error
		cl.Rows, cl.Matching, err = s.closedWork(ctx, q, want)
		cl.Unread = err != nil && len(cl.Rows) == 0
		keep(err)
	case rq.faceted():
		q.Set("state", closedStates)
		q.Set("limit", "1")
		p, err := s.src.Works(ctx, q)
		if err == nil && p.Total != nil {
			cl.Matching = *p.Total
		} else {
			cl.Unread = true
		}
		keep(err)
	default:
		// Without facets every closed Work matches: the facets count them.
		wg.Wait()
		cl.Matching, cl.Unread = cl.Facets.Total, facetsErr != nil
	}
	wg.Wait()
	cl.Uncounted = facetsErr != nil
	if cl.Uncounted && !cl.Unread && !rq.faceted() {
		// Without facets the list has counted every closed Work itself.
		cl.Facets.Total, cl.Uncounted = cl.Matching, false
	}
	return cl, errs
}

// facetsTTL is how long the closed Work's facets serve the Work list
// before they are read again. They change only as Work closes in a new
// scope, source or executor, so a page needn't read them on every load.
const facetsTTL = 30 * time.Second

// closedFacets is what closed Work can be filtered on, read at most
// facetsTTL ago.
func (s *Server) closedFacets(ctx context.Context) (client.WorkFacets, error) {
	if !s.shared() {
		return s.src.WorkFacets(ctx, url.Values{"state": {closedStates}})
	}
	s.fmu.Lock()
	defer s.fmu.Unlock()
	now := s.opts.Now()
	if !s.fat.IsZero() && now.Sub(s.fat) <= facetsTTL && !now.Before(s.fat) {
		return s.fcache, nil
	}
	f, err := s.src.WorkFacets(ctx, url.Values{"state": {closedStates}})
	if err != nil {
		return f, err
	}
	s.fcache, s.fat = f, now
	return f, nil
}

// closedErr is a failed read of closed Work, naming a daemon too old to
// answer it.
func closedErr(err error) string {
	if tooOldList(err) {
		return "this daemon does not list closed work by query; restart it on this version to see closed work here"
	}
	return errText(err)
}

// bulkControl holds or releases each selected Work that can take it, each
// with its own current revision and a fresh key, and says how many it
// skipped and why.
func (s *Server) bulkControl(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := call(r)
	defer cancel()
	name := r.PathValue("control")
	if name != "hold" && name != "release" {
		http.NotFound(w, r)
		return
	}
	why := strings.TrimSpace(r.PostFormValue("reason"))
	if why == "" {
		why = reason
	}
	ids := r.PostForm["work"]
	done, skipped, failed := s.bulk(ctx, name, ids, why)
	flashWith(w, bulkNote(name, len(ids), done, skipped, failed))
	http.Redirect(w, r, back(r), http.StatusSeeOther)
}

// bulk applies the control to each Work in ids that can take it, counting
// those it skipped by why and the errors of those that failed.
func (s *Server) bulk(ctx context.Context, name string, ids []string, why string) (done int, skipped map[string]int, failed []string) {
	skipped = map[string]int{}
	for _, id := range ids {
		cw, err := s.src.Work(ctx, id)
		if err != nil {
			failed = append(failed, errText(err))
			continue
		}
		var runs []client.Run
		if name == "hold" && isOpen(cw.State) && cw.State != "running" && cw.Hold == nil {
			page, err := s.src.Runs(ctx, url.Values{"work_id": {id}, "limit": {"200"}})
			if err != nil {
				failed = append(failed, errText(err))
				continue
			}
			runs = page.Items
		}
		v := newWork(cw, runs, nil, s.opts.Now())
		var fn func(context.Context, string, string, string, string) (client.ControlResult, error)
		switch {
		case name == "release" && cw.Hold == nil && !behindStarted(cw):
			skipped["not held"]++
			continue
		case name == "release":
			fn = s.src.ReleaseWork
		case !v.Open():
			skipped["finished"]++
			continue
		case cw.Hold != nil:
			skipped["already held"]++
			continue
		case !holdable(v):
			skipped["running"]++
			continue
		default:
			fn = s.src.HoldWork
		}
		if _, err := fn(ctx, cw.ID, cw.Revision, why, s.opts.NewKey()); err != nil {
			failed = append(failed, errText(err))
			continue
		}
		done++
	}
	return done, skipped, failed
}

// bulkNote says what a bulk control did: "Held 3 of 5; 2 were running".
func bulkNote(name string, total, done int, skipped map[string]int, failed []string) flashNote {
	verb := map[string]string{"hold": "Held", "release": "Released"}[name]
	text := fmt.Sprintf("%s %d of %d", verb, done, total)
	var why []string
	for _, k := range []string{"running", "finished", "already held", "not held"} {
		if n := skipped[k]; n > 0 {
			was := "were"
			if n == 1 {
				was = "was"
			}
			if k == "finished" {
				was = "had"
			}
			why = append(why, fmt.Sprintf("%d %s %s", n, was, k))
		}
	}
	if len(failed) > 0 {
		why = append(why, fmt.Sprintf("%d failed: %s", len(failed), failed[0]))
	}
	if len(why) > 0 {
		text += "; " + strings.Join(why, ", ")
	}
	return flashNote{Text: text, Call: fmt.Sprintf("%d × POST /v1/work/…/%s", done, name), Err: len(failed) > 0}
}

// ago renders a timestamp relative to now: "just now", "4m ago", "3h ago",
// then the date.
func ago(ts string, now time.Time) string {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ""
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return strconv.Itoa(int(d/time.Minute)) + "m ago"
	case d < 24*time.Hour:
		return strconv.Itoa(int(d/time.Hour)) + "h ago"
	case d < 7*24*time.Hour:
		return strconv.Itoa(int(d/(24*time.Hour))) + "d ago"
	}
	return t.Local().Format("2 Jan")
}

// plural counts a noun: "1 run", "3 runs".
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}
