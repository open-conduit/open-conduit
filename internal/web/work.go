package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/cli/runview"
)

// workView is a Work as the pages show it: what it is, its turns oldest
// first, and what it is doing or waiting for now (its disposition), all
// derived from the management API's records. Nothing here knows a Work
// kind, source, extension or operation: what a Work is comes from the
// display its source gave, what it waits for from the Wait's description,
// and what a person can do from the actions extensions offer.
type workView struct {
	client.Work
	// Title and Ref are the source's display, else the label the CLI and
	// TUI show and no ref.
	Title, Ref string
	// Source is the family of the Work's first correlation key ("github"
	// for "github.issue"), for the source filter and its label. Without a
	// key (Keyed is false) it is the family of its kind, which says where
	// the Work came from only when it is an extension's (sourceNames.beside).
	Source string
	Keyed  bool
	Turns  []turnInfo
	Events []client.Event
	// Wait is the active Wait, if any.
	Wait    *client.Wait
	Actions []client.Action
	Panels  []client.Panel
	Disp    disposition
	// Binding and Executor are the latest turn's.
	Binding, Executor string
	// Summary is the latest outcome's summary.
	Summary string
	Created time.Time
	Updated time.Time
}

// turnInfo is one run (an execution attempt) with its times. It is one turn, or
// several when it waited and was resumed: one for each of its segments.
type turnInfo struct {
	client.Run
	// Number is its latest turn's among the Work's, which a page shows.
	// Attempt is what names the run itself, in a link say.
	Number   int
	Segments []span
}

// span is a stretch of active time; End is zero while it runs.
type span struct {
	Start, End time.Time
}

// disposition is what the Work is doing or waiting for from the operator's
// point of view. Group drives the state rail, Kind the mark; Since is when
// the condition began.
type disposition struct {
	Group  string
	Kind   string
	Label  string
	Detail string
	Since  time.Time
	// Waiting is the sub-rail key for waiting Work: what it waits on.
	Waiting string
}

// Groups in the order the pages list them.
var dispGroups = []string{"attention", "running", "queued", "waiting", "idle", "held", "closed"}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

func isOpen(state string) bool {
	return state == "ready" || state == "running" || state == "waiting"
}

func itoa(i int) string { return strconv.Itoa(i) }

// sourceFamily is the part of a source or type name before its first dot
// or slash: "github" for "github.issue" and for the source "github/main".
func sourceFamily(s string) string {
	if i := strings.IndexAny(s, "./"); i >= 0 {
		return s[:i]
	}
	return s
}

// newTurn builds a turn's spans from its segments, or from its start and
// finish when the run predates segments.
func newTurn(r client.Run) turnInfo {
	t := turnInfo{Run: r, Number: runview.TurnCount(r)}
	for _, s := range r.Segments {
		t.Segments = append(t.Segments, span{parseTime(s.StartedAt), parseTime(s.EndedAt)})
	}
	if len(t.Segments) == 0 && r.StartedAt != "" {
		end := parseTime(r.FinishedAt)
		if end.IsZero() && !runview.Running(r) {
			end = parseTime(r.UpdatedAt)
		}
		t.Segments = []span{{parseTime(r.StartedAt), end}}
	}
	return t
}

// Active is the turn's active time as of now.
func (t turnInfo) Active(now time.Time) time.Duration {
	if len(t.Run.Segments) > 0 || t.ActiveMS > 0 {
		return t.Run.Active(now)
	}
	var d time.Duration
	for _, s := range t.Segments {
		end := s.End
		if end.IsZero() {
			end = now
		}
		if end.After(s.Start) {
			d += end.Sub(s.Start)
		}
	}
	return d
}

// Live says whether the turn is pending or running.
func (t turnInfo) Live() bool { return runview.Running(t.Run) }

// newWork builds the view of w from its runs (any order), its active Wait
// and the actions and panels offered on it.
func newWork(w client.Work, runs []client.Run, wait *client.Wait, now time.Time) workView {
	v := workView{Work: w, Wait: wait, Actions: w.Actions, Panels: w.Panels, Created: parseTime(w.CreatedAt), Updated: parseTime(w.UpdatedAt)}
	v.Title, v.Ref = runview.WorkLabel(w), ""
	// Without a display or an annotation the label is the subject key
	// (any key but the lineage key); the row names its source beside the
	// title, so the title is the key's ID.
	subject, hasSubject := client.Key{}, false
	for _, k := range w.CorrelationKeys {
		if k.Source != domain.LineageSource {
			subject, hasSubject = k, true
			break
		}
	}
	if hasSubject && v.Title == subject.Source+" "+subject.ExternalID {
		v.Title = subject.ExternalID
	}
	if w.Erased != nil {
		// What it was called went, and what it was about is still its key.
		if v.Title != w.Erased.String() {
			v.Ref = v.Title
		}
		v.Title = w.Erased.String()
	}
	if d := w.Display; d != nil {
		if d.Title != "" {
			v.Title = d.Title
		}
		v.Ref = d.Ref
	}
	if hasSubject {
		v.Source, v.Keyed = sourceFamily(subject.Source), true
	} else {
		v.Source = sourceFamily(w.Kind)
	}
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].Attempt < runs[j].Attempt })
	numbers := runview.LatestTurns(runs)
	for i, r := range runs {
		t := newTurn(r)
		t.Number = numbers[i]
		v.Turns = append(v.Turns, t)
	}
	if last := v.Last(); last != nil {
		v.Binding, v.Executor = last.ExecutorBinding, last.Executor
		if last.Outcome != nil {
			v.Summary = last.Outcome.Summary
		}
	}
	v.Disp = dispositionOf(v, now)
	return v
}

// Last is the latest turn, or nil.
func (v *workView) Last() *turnInfo {
	if len(v.Turns) == 0 {
		return nil
	}
	return &v.Turns[len(v.Turns)-1]
}

// TurnCount is how many turns the Work has had.
func (v workView) TurnCount() int {
	if last := v.Last(); last != nil {
		return last.Number
	}
	return 0
}

// Open says whether the Work has not closed.
func (v workView) Open() bool { return isOpen(v.State) }

// Waits says whether the Work waits on a Wait: what it is labelled by and
// what a wake event needs, as the runtime decides both.
func (v workView) Waits() bool { return v.State == "waiting" }

// Label is the Work's ref and title as one line.
func (v workView) Label() string {
	if v.Ref == "" {
		return v.Title
	}
	return v.Ref + " " + v.Title
}

// dispositionOf derives what the Work is doing or waiting for, in order of
// precedence: closed, held, a person's decision (an awaited action),
// running, a repair, what the last turn asked of a person, waiting, idle,
// queued.
func dispositionOf(v workView, now time.Time) disposition {
	last := v.Last()
	updated := v.Updated
	summary := v.Summary
	switch v.State {
	case "completed":
		return disposition{Group: "closed", Kind: "completed", Label: "Completed", Detail: summary, Since: updated}
	case "failed":
		return disposition{Group: "closed", Kind: "failed", Label: "Failed", Detail: summary, Since: updated}
	case "cancelled":
		return disposition{Group: "closed", Kind: "cancelled", Label: "Cancelled", Detail: summary, Since: updated}
	}
	if h := v.Hold; h != nil {
		return disposition{Group: "held", Kind: "held", Label: "Held", Detail: h.Reason, Since: parseTime(h.At)}
	}
	if a, ok := v.Awaited(); ok && v.Waits() {
		d := disposition{Group: "attention", Kind: "decision", Label: a.Label, Detail: a.Label, Since: updated}
		if v.Wait != nil {
			d.Since = parseTime(v.Wait.CreatedAt)
		}
		for _, p := range v.Panels {
			if !panelAwaits(p) {
				continue
			}
			d.Label = p.Title
			for _, s := range p.Sections {
				if s.Text != "" {
					d.Detail = s.Text
					break
				}
			}
			break
		}
		return d
	}
	if last != nil && last.Live() {
		d := disposition{Group: "running", Kind: "running", Label: "Running", Detail: "Turn " + itoa(last.Number), Since: parseTime(last.StartedAt)}
		if last.State == "pending" || last.StartedAt == "" {
			d.Since = parseTime(last.CreatedAt)
		}
		if len(last.Segments) > 0 {
			d.Since = last.Segments[len(last.Segments)-1].Start
		}
		return d
	}
	if v.State == "ready" && last != nil {
		// A failure needs a person when retry policy stopped, and when no
		// retry was armed (standing Work's never is) and no input is queued
		// to start its next run. An armed retry also blocks the Work, until
		// it is due, but needs nobody.
		r := last.Retry
		stopped := r != nil && (r.Exhausted || r.Blocked)
		if last.State == "failed" && !last.CarriesOn() && !last.retryArmed() && (stopped || v.nothingQueued()) {
			detail := last.outcomeText()
			if stopped && r.Blocked && r.BlockedReason != "" {
				detail = r.BlockedReason
			}
			return disposition{Group: "attention", Kind: "repair", Label: "Failed", Detail: detail, Since: parseTime(last.FinishedAt)}
		}
		// An interrupted turn (by an operator, an input or its time limit)
		// was cancelled, but the Work carries on: no repair is needed. Nor is
		// one after a run that never started, for want of a runner or a secret,
		// which is tried again.
		if last.State == "cancelled" && last.InterruptEventID == "" && !last.NotStarted() {
			return disposition{Group: "attention", Kind: "repair", Label: "Run cancelled", Detail: "An operator cancelled turn " + itoa(last.Number) + ". Run it again, or cancel the Work.", Since: parseTime(last.FinishedAt)}
		}
	}
	if d, ok := v.leftWithPerson(); ok {
		return d
	}
	if v.Waits() {
		d := disposition{Group: "waiting", Kind: "waiting", Label: "Waiting", Detail: summary, Since: updated}
		if wt := v.Wait; wt != nil {
			d.Since = parseTime(wt.CreatedAt)
			if wt.Description != "" {
				d.Detail = wt.Description
			}
			if wt.Progress != "" {
				d.Detail = joinDot(wt.Description, wt.Progress)
			}
			d.Waiting = waitingOn(*wt)
		}
		return d
	}
	retrying := last != nil && last.retryArmed()
	// Ready Work with no queued input ended its turn without a Wait. It needs
	// nothing and has nothing to wake: its next event (a reply, say) starts
	// its next turn. It is not waiting for a slot either (#201).
	if v.State == "ready" && v.nothingQueued() && !retrying {
		detail := summary
		if detail == "" {
			detail = "Its next event starts a run"
		}
		return disposition{Group: "idle", Kind: "idle", Label: "Idle", Detail: detail, Since: updated}
	}
	d := disposition{Group: "queued", Kind: "queued", Label: "Queued", Detail: "Ready for the next turn", Since: updated}
	scopeOff := false
	if a, ok := capacityWait(v.Annotations); ok {
		if rest, ok := strings.CutPrefix(a, "its scope is "); ok {
			d.Detail, scopeOff = "Its scope is "+rest, true
		} else if turn, ok := strings.CutPrefix(a, "waiting for its turn"); ok {
			d.Detail = "Waiting for its turn" + turn
		} else if turn, ok := strings.CutPrefix(a, waitingBehind); ok {
			d.Detail = "Waiting for started Work to catch up" + turn
		} else {
			d.Detail = "Waiting for a slot: " + strings.TrimPrefix(a, "limit reached: ")
		}
	}
	if retrying {
		d.Since = parseTime(last.FinishedAt)
		if !scopeOff {
			// In a disabled scope the retry comes due and starts nothing.
			d.Detail = "Retrying after turn " + itoa(last.Number) + " failed"
			if n := v.Inputs; n != nil && *n == 1 {
				d.Detail += ", with 1 input waiting"
			} else if n != nil && *n > 1 {
				d.Detail += ", with " + itoa(*n) + " inputs waiting"
			}
		}
	}
	return d
}

// declared is what the turn said of how it ended (core.turn.v1), if it did.
func (t turnInfo) declared() domain.TurnDeclaration {
	if t.Outcome == nil || t.Outcome.Data == nil {
		return domain.TurnDeclaration{}
	}
	d, _ := domain.TurnOf(&domain.Outcome{Data: domain.Payload{Schema: t.Outcome.Data.Schema, Data: t.Outcome.Data.Data}})
	return d
}

// leftWithPerson is the disposition of Work whose last turn ended asking
// something of a person (domain.TurnDeclaration.Asks), with nothing come in
// since: neither a Wait nor the lack of one changes who has to act next. The
// turn's status is never read: what it means is for whoever declared it.
func (v workView) leftWithPerson() (disposition, bool) {
	last := v.Last()
	if last == nil || last.State == "failed" || last.State == "cancelled" {
		return disposition{}, false
	}
	switch {
	case v.Waits():
		if v.Inputs != nil && *v.Inputs > 0 {
			return disposition{}, false
		}
	case v.State != "ready" || last.State == "parked" || v.Inputs == nil || *v.Inputs > 0:
		// Ready Work with a parked turn has been woken.
		return disposition{}, false
	}
	asks := last.declared().Asked()
	if asks == "" {
		return disposition{}, false
	}
	d := disposition{Group: "attention", Kind: "asked", Label: "Needs " + asks, Detail: v.Summary, Since: v.Updated}
	if d.Detail == "" {
		d.Detail = d.Label
	}
	if v.Wait != nil {
		d.Since = parseTime(v.Wait.CreatedAt)
	} else if at := parseTime(last.FinishedAt); !at.IsZero() {
		d.Since = at
	}
	return d, true
}

// nothingQueued says whether the Work is known to have no queued input.
func (v workView) nothingQueued() bool { return v.Inputs != nil && *v.Inputs == 0 }

// retryArmed says whether the turn failed and the runtime is due to try it
// again by itself.
func (t turnInfo) retryArmed() bool {
	return t.State == "failed" && t.Retry != nil && !t.Retry.Exhausted && t.Retry.EligibleAt != ""
}

// waitingBehind begins the runtime's note on new Work that waits for its
// scope's started Work (finish_first).
const waitingBehind = "waiting for started Work to catch up"

// behindStarted says whether new Work waits for its scope's started Work,
// which a release lets it start past.
func behindStarted(w client.Work) bool {
	a, ok := capacityWait(w.Annotations)
	return ok && w.State == "ready" && strings.HasPrefix(a, waitingBehind)
}

// capacityWait is the runtime's note that a capacity limit, or started Work,
// held the Work's last start back, or that its scope is disabled, if it made
// one.
func capacityWait(as []client.Annotation) (string, bool) {
	for _, a := range as {
		if a.Source == "runtime" && a.Name == "waiting" {
			return a.Value, true
		}
	}
	return "", false
}

// awaitedTypes are the types of the Events a Wait waits for: none for one that
// waits for a time alone, which names only its own timeout.
func awaitedTypes(w client.Wait) []string {
	var types []string
	for _, t := range w.Match.Types {
		if t != domain.TypeWaitTimeout {
			types = append(types, t)
		}
	}
	return types
}

// waitingOn is what a Wait waits on for the sub-rail: the one family its
// event types share ("github"), "time" for a timer alone, else "events".
func waitingOn(w client.Wait) string {
	fam := ""
	for _, t := range awaitedTypes(w) {
		f := sourceFamily(t)
		if fam != "" && f != fam {
			return "events"
		}
		fam = f
	}
	switch {
	case fam != "":
		return fam
	case w.TimeoutTimerID != "" || w.DueAt != "":
		return "time"
	}
	return "events"
}

// Awaited is the first action the Work waits for a person to take, if an
// extension offers one. An action a person may take at any time (a standing
// "send a message") does not make the Work wait on them (#518).
func (v workView) Awaited() (client.Action, bool) {
	for _, a := range v.Actions {
		if a.Awaited {
			return a, true
		}
	}
	return client.Action{}, false
}

// panelAwaits says whether a panel offers an action the Work waits for.
func panelAwaits(p client.Panel) bool {
	for _, s := range p.Sections {
		for _, a := range s.Actions {
			if a.Awaited {
				return true
			}
		}
	}
	return false
}

// panelActs says whether a panel offers an action.
func panelActs(p client.Panel) bool {
	for _, s := range p.Sections {
		if len(s.Actions) > 0 {
			return true
		}
	}
	return false
}

// outcomeText is the turn's outcome summary, else its state.
func (t turnInfo) outcomeText() string {
	if t.Outcome != nil && t.Outcome.Summary != "" {
		return t.Outcome.Summary
	}
	return "Turn " + itoa(t.Number) + " " + t.State
}

// Active is the sum of the Work's turns' active time, never more than the
// Work's lifetime: a turn's segments are timed by its runtime, and clock skew
// between the two must not show a Work executing for longer than it existed.
func (v workView) Active(now time.Time) time.Duration {
	var d time.Duration
	for _, t := range v.Turns {
		d += t.Active(now)
	}
	return min(d, max(v.Elapsed(now), 0))
}

// End is when the Work's lifetime ends for its figures: when it closed, or
// now.
func (v workView) End(now time.Time) time.Time {
	if !v.Open() && !v.Disp.Since.IsZero() {
		return v.Disp.Since
	}
	return now
}

// Elapsed is the Work's lifetime: created to closed, or to now.
func (v workView) Elapsed(now time.Time) time.Duration {
	return v.End(now).Sub(v.Created)
}

// world is the open Work the Runs, Needs you and palette pages show, each
// with its turns, active Wait and offers, and the scopes.
type world struct {
	Works  []workView
	Scopes []client.Scope
	Errs   []string
	// Unread is that the open Work couldn't all be read, so what Works
	// lacks may still be there.
	Unread bool
}

// fetchCap bounds how many records of each list the view reads.
const fetchCap = 1000

// listAll reads up to fetchCap items of a paginated list.
func listAll[T any](ctx context.Context, q url.Values, fn func(context.Context, url.Values) (client.Page[T], error)) ([]T, error) {
	var out []T
	q = cloneQuery(q)
	for len(out) < fetchCap {
		p, err := fn(ctx, q)
		out = append(out, p.Items...)
		if err != nil || p.NextCursor == "" {
			return out, err
		}
		q.Set("cursor", p.NextCursor)
	}
	return out, nil
}

func cloneQuery(q url.Values) url.Values {
	out := url.Values{}
	for k, v := range q {
		out[k] = append([]string(nil), v...)
	}
	return out
}

// world reads the open Work (the live set) with its runs, active Waits,
// scopes, and the actions and panels on it, concurrently. Holds and queued
// input are on the single Work record only, so ready and waiting Work is
// read once more for them. Closed Work is not read here: a page reads the
// closed Work it shows by its own query (closedWork), so a read costs the
// live set, not every Work there has been.
func (s *Server) world(ctx context.Context) world {
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		openW  []client.Work
		waits  []client.Wait
		scopes []client.Scope
		errs   []string
		unread bool
	)
	keep := func(err error) {
		if err != nil {
			mu.Lock()
			errs = append(errs, errText(err))
			mu.Unlock()
		}
	}
	wg.Add(3)
	go func() {
		defer wg.Done()
		var err error
		openW, err = s.openWork(ctx)
		unread = err != nil
		keep(err)
	}()
	go func() {
		defer wg.Done()
		var err error
		waits, err = listAll(ctx, url.Values{"state": {"active"}, "limit": {"200"}}, s.src.Waits)
		keep(err)
	}()
	go func() {
		defer wg.Done()
		var err error
		scopes, err = listAll(ctx, url.Values{"limit": {"200"}}, s.src.Scopes)
		keep(err)
	}()
	wg.Wait()
	s.holds(ctx, openW)
	waitOf := map[string]*client.Wait{}
	for i := range waits {
		waitOf[waits[i].WorkID] = &waits[i]
	}
	now := s.opts.Now()
	out := world{Scopes: scopes, Errs: errs, Unread: unread}
	for _, w := range openW {
		out.Works = append(out.Works, newWork(w, w.Runs, waitOf[w.ID], now))
	}
	return out
}

// openStates are the states of Work that has not closed, and closedStates
// of Work that has.
const (
	openStates   = "ready,running,waiting"
	closedStates = "completed,failed,cancelled"
)

// openWork reads open Work with its runs and the actions and panels on it,
// a page of 50 a request.
func (s *Server) openWork(ctx context.Context) ([]client.Work, error) {
	ws, err := listAll(ctx, url.Values{"state": {openStates}, "limit": {"50"}}, func(ctx context.Context, q url.Values) (client.Page[client.Work], error) {
		return s.src.WorksWithRuns(ctx, q, true)
	})
	if !tooOldList(err) {
		return ws, err
	}
	return s.openWorkEach(ctx)
}

// tooOldList says whether a list refused a filter or with= a daemon older
// than it does not take.
func tooOldList(err error) bool {
	var e *client.Error
	return errors.As(err, &e) && e.Status == http.StatusBadRequest
}

// openWorkEach is openWork for a daemon older than the list's runs (#544):
// it reads the open Work, then each one's runs, eight at a time. One older
// than the list forms (#124) refuses with= and several states at once;
// then every Work is read in one list and the offers on waiting Work one
// Work at a time.
func (s *Server) openWorkEach(ctx context.Context) ([]client.Work, error) {
	openW, err := listAll(ctx, url.Values{"state": {openStates}, "limit": {"50"}}, s.src.WorksWithActions)
	if tooOldList(err) {
		var all []client.Work
		all, err = listAll(ctx, url.Values{"limit": {"200"}}, s.src.Works)
		openW = nil
		for _, w := range all {
			if isOpen(w.State) {
				openW = append(openW, w)
			}
		}
		s.workOffers(ctx, openW)
	}
	sem := make(chan struct{}, 8)
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first = err
	)
	for i := range openW {
		wg.Add(1)
		sem <- struct{}{}
		go func(w *client.Work) {
			defer wg.Done()
			defer func() { <-sem }()
			runs, err := listAll(ctx, url.Values{"work_id": {w.ID}, "limit": {"200"}}, s.src.Runs)
			if err == nil && len(runs) >= fetchCap {
				runs, err = s.liveRuns(ctx, w.ID, runs)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil && first == nil {
				first = err
			}
			w.Runs = runs
		}(&openW[i])
	}
	wg.Wait()
	return openW, first
}

// workOffers reads the actions and panels on each waiting Work, eight at a
// time, for a daemon that does not list them.
func (s *Server) workOffers(ctx context.Context, works []client.Work) {
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i := range works {
		if works[i].State != "waiting" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(w *client.Work) {
			defer wg.Done()
			defer func() { <-sem }()
			t := client.ActionTarget{WorkID: w.ID}
			w.Actions, _ = s.src.Actions(ctx, t)
			w.Panels, _ = s.src.Panels(ctx, t)
		}(&works[i])
	}
	wg.Wait()
}

// oneWork reads one Work with its runs, for a page that names Work the
// open set does not hold.
func (s *Server) oneWork(ctx context.Context, id string) (workView, error) {
	cw, err := s.src.Work(ctx, id)
	if err != nil {
		return workView{}, err
	}
	runs, err := listAll(ctx, url.Values{"work_id": {id}, "limit": {"200"}}, s.src.Runs)
	return newWork(cw, runs, nil, s.opts.Now()), err
}

// closedPage is how many closed Work one request reads.
const closedPage = 50

// closedWork reads up to n closed Work matching q (the list's filters and
// sort), each with its runs, and how many match in all. Its cost follows n,
// not how much Work has closed.
func (s *Server) closedWork(ctx context.Context, q url.Values, n int) (ws []workView, total int, err error) {
	q = cloneQuery(q)
	q.Set("state", closedStates)
	q.Set("limit", strconv.Itoa(min(n, closedPage)))
	now := s.opts.Now()
	for len(ws) < n {
		p, err := s.src.WorksWithRuns(ctx, q, false)
		if err != nil {
			return ws, total, err
		}
		if p.Total != nil {
			total = *p.Total
		}
		for _, w := range p.Items {
			ws = append(ws, newWork(w, w.Runs, nil, now))
		}
		if p.NextCursor == "" {
			break
		}
		q.Set("cursor", p.NextCursor)
	}
	return ws[:min(len(ws), n)], total, nil
}

// liveRuns adds Work id's pending, running and parked runs to runs, where
// they are not already in it: the row's status and its Cancel this turn
// control read them. A Work's runs are read oldest first and stop at
// fetchCap, so a Work with that many runs of its own would miss its newest,
// its live turn among them; its older turn history stays cut short.
func (s *Server) liveRuns(ctx context.Context, id string, runs []client.Run) ([]client.Run, error) {
	seen := map[string]bool{}
	for _, r := range runs {
		seen[r.ID] = true
	}
	for _, state := range []string{"pending", "running", "parked"} {
		live, err := listAll(ctx, url.Values{"work_id": {id}, "state": {state}, "limit": {"200"}}, s.src.Runs)
		if err != nil {
			return runs, err
		}
		for _, r := range live {
			if !seen[r.ID] {
				seen[r.ID] = true
				runs = append(runs, r)
			}
		}
	}
	return runs, nil
}

// holds fills in the hold, queued input count and the runtime's
// annotations (a capacity wait) of each ready or waiting Work, eight at a
// time: lists do not carry them. It reads them with annotations=runtime, so
// a world build never waits on an extension's annotations (#545); a daemon
// that refuses that is read in full. A held Work is ready, or waiting when
// the causal limits refused its wake and held it.
func (s *Server) holds(ctx context.Context, works []client.Work) {
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i := range works {
		if works[i].State != "ready" && works[i].State != "waiting" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(w *client.Work) {
			defer wg.Done()
			defer func() { <-sem }()
			full, err := s.src.WorkRuntime(ctx, w.ID)
			var ce *client.Error
			if errors.As(err, &ce) && ce.Status == 400 && ce.Code == "invalid_filter" {
				full, err = s.src.Work(ctx, w.ID)
			}
			if err == nil {
				w.Hold, w.Inputs, w.Annotations = full.Hold, full.Inputs, full.Annotations
			}
		}(&works[i])
	}
	wg.Wait()
}

// worldTTL is how long a read of every Work serves the nav count and the
// palette before it is read again.
const worldTTL = 3 * time.Second

// cachedWorld is the world read at most worldTTL ago; fresh reads it now.
// Acting for each person signed in, every read is that person's own.
func (s *Server) cachedWorld(ctx context.Context, fresh bool) world {
	if !s.shared() {
		return s.world(ctx)
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if fresh || s.wat.IsZero() || s.opts.Now().Sub(s.wat) > worldTTL || s.opts.Now().Before(s.wat) {
		s.wcache, s.wat = s.world(ctx), s.opts.Now()
	}
	return s.wcache
}

// needsYou counts the Work in the attention group.
func (s *Server) needsYou(ctx context.Context) int {
	n := 0
	for _, w := range s.cachedWorld(ctx, false).Works {
		if w.Disp.Group == "attention" {
			n++
		}
	}
	return n
}

// joinDot joins the non-empty parts with " · ".
func joinDot(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " · ")
}
