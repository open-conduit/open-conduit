package management

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// The boxes and links of a flow, made of what flowFacts read.
//
// A Work is a stage for each time something from outside woke it and it went on
// to something new, so that one which opens an item, waits for it and carries on
// is two boxes with the item between, and not a loop. The first stage of Work on
// an item that another Work opened is the item's own box, which is how agents
// that only review a pull request come to be in the pull request's box.

// Box states beyond those named where they are given.
const (
	flowFinished  = "finished"
	flowRunning   = "running"
	flowWaiting   = "waiting"
	flowNeeds     = "needs_person"
	flowQueued    = "queued"
	flowHeld      = "held"
	flowIdle      = "idle"
	flowFailed    = "failed"
	flowCancelled = "cancelled"
	flowOpen      = "open"
	flowOpened    = "opened"
)

// flowStates are the states a box can take from the Work in it, the one that
// says most of the box first.
var flowStates = []string{flowNeeds, flowRunning, flowWaiting, flowHeld, flowQueued, flowIdle, flowFailed, flowCancelled, flowFinished}

// flowStage is a stage of one Work as it is made out.
type flowStage struct {
	work  *flowWork
	n     int
	start time.Time
	// acts is what it opened and asked for.
	opened   []runtime.OpenedItem
	children []domain.Work
	causes   []flowCause
	// next is the stage a Wait will start, when what it is for happens.
	next bool
	box  string
}

// flowCause is one thing from outside that woke a Work.
type flowCause struct {
	at time.Time
	// event is the Event that said it: a person's, or the one that met a Wait.
	event domain.Event
	// thing is what it came from, "" for a person or something not in the flow.
	thing string
	told  *flowTold
	child *domain.Work
}

// flowGraph is a flow as it is put together.
type flowGraph struct {
	f      *flowFacts
	boxes  map[string]*flowNode
	stages map[domain.ID][]*flowStage
	links  []wireFlowLink
	next   map[string][]string
}

// flowNode is a box with what decides it.
type flowNode struct {
	wireFlowBox
	start, end time.Time
	scope      domain.ID
	works      []*flowStage
	item       *runtime.OpenedItem
}

// boxID names a box without saying what it is of: a Work's ID can hold words of
// what it is about.
func boxID(thing string, stage int) string {
	sum := sha256.Sum256([]byte(thing + "\x00" + strconv.Itoa(stage)))
	return "box-" + hex.EncodeToString(sum[:8])
}

func (f *flowFacts) flow() *wireFlow {
	g := &flowGraph{f: f, boxes: map[string]*flowNode{}, stages: map[domain.ID][]*flowStage{}, next: map[string][]string{}}
	for record, i := range f.items {
		id := boxID(itemThing(record), 1)
		g.boxes[id] = &flowNode{wireFlowBox: wireFlowBox{ID: id, Stage: 1}, start: i.At, scope: i.ScopeID, item: &i}
	}
	for _, w := range f.sorted() {
		g.stages[w.ID] = f.stagesOf(w)
		for _, s := range g.stages[w.ID] {
			s.box = boxID(workThing(w.ID), s.n)
			if s.n == 1 && w.item != "" {
				s.box = boxID(itemThing(w.item), 1)
			}
			b := g.boxes[s.box]
			if b == nil {
				b = &flowNode{wireFlowBox: wireFlowBox{ID: s.box, Stage: s.n}, start: s.start, scope: w.ScopeID}
				g.boxes[s.box] = b
			}
			b.works = append(b.works, s)
			b.Here = b.Here || w.ID == f.start
		}
	}
	g.link()
	for _, b := range g.boxes {
		g.stands(b)
		g.words(b)
	}
	out := &wireFlow{WorkID: string(f.start), Boxes: []wireFlowBox{}, Links: []wireFlowLink{}, LeftOut: f.leftOut}
	nodes := make([]*flowNode, 0, len(g.boxes))
	for _, b := range g.boxes {
		nodes = append(nodes, b)
	}
	slices.SortFunc(nodes, func(a, b *flowNode) int { return cmp.Or(a.start.Compare(b.start), strings.Compare(a.ID, b.ID)) })
	// Two can begin at once, and a Wait can begin before what it is for does:
	// each is put after those that lead to it.
	at, before := map[string]int{}, map[string]int{}
	for _, l := range g.links {
		before[l.To]++
	}
	for len(nodes) > 0 {
		n := max(slices.IndexFunc(nodes, func(b *flowNode) bool { return before[b.ID] == 0 }), 0)
		b := nodes[n]
		nodes = slices.Delete(nodes, n, n+1)
		at[b.ID] = len(out.Boxes)
		out.Boxes = append(out.Boxes, b.wireFlowBox)
		for _, to := range g.next[b.ID] {
			before[to]--
		}
	}
	slices.SortFunc(g.links, func(a, b wireFlowLink) int {
		return cmp.Or(at[a.From]-at[b.From], at[a.To]-at[b.To], strings.Compare(a.Kind, b.Kind))
	})
	out.Links = append(out.Links, g.links...)
	return out
}

// sorted are the flow's Work in the order they were made.
func (f *flowFacts) sorted() []*flowWork {
	out := make([]*flowWork, 0, len(f.works))
	for _, w := range f.works {
		out = append(out, w)
	}
	slices.SortFunc(out, func(a, b *flowWork) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), strings.Compare(string(a.ID), string(b.ID)))
	})
	return out
}

// thing is what a dependency was on, as flowReader.awaited found it.
func (f *flowFacts) thing(a runtime.Awaited) string {
	return cmp.Or(f.owners[a.ItemKey], f.owners[a.SourceKey])
}

// ownThing is the thing w's first stage is part of.
func ownThing(w *flowWork) string {
	if w.item != "" {
		return itemThing(w.item)
	}
	return workThing(w.ID)
}

// has says whether the thing is in the flow, rather than left out of it.
func (f *flowFacts) has(thing string) bool {
	if id, ok := strings.CutPrefix(thing, "work:"); ok {
		return f.works[domain.ID(id)] != nil
	}
	_, ok := f.items[strings.TrimPrefix(thing, "item:")]
	return ok
}

// took is the run that read an Event which came at a time: the first to start
// from then on. One that came while a run was going may have been told to it, but
// nothing says so, and the picture mustn't guess.
func (w *flowWork) took(at time.Time) (int, bool) {
	n, _ := slices.BinarySearchFunc(w.segs, at, func(g flowSegment, at time.Time) int {
		if g.start.Before(at) {
			return -1
		}
		return 1
	})
	return n, n < len(w.segs)
}

// during is the run that something the Work did at a time was part of.
func (w *flowWork) during(at time.Time) int {
	n, _ := slices.BinarySearchFunc(w.segs, at, func(g flowSegment, at time.Time) int {
		if g.start.After(at) {
			return 1
		}
		return -1
	})
	return max(n-1, 0)
}

// stagesOf makes out w's stages. What woke it from outside is an Event of a
// thing it waited for, news of child Work, or a person's word; its own checks, or
// anything else its own keys brought, isn't. Such a wake starts a stage when the
// Work then opened something or asked for Work. One of another thing also does
// when it is where the Work now stands: it ended there, runs there, or was left
// there with nothing in the flow to wait for.
func (f *flowFacts) stagesOf(w *flowWork) []*flowStage {
	causes := map[int][]flowCause{}
	came := func(c flowCause) {
		if n, ok := w.took(c.at); ok && n > 0 {
			causes[n] = append(causes[n], c)
		}
	}
	for _, a := range w.events {
		e := a.Event
		c := flowCause{at: e.ReceivedAt, event: e}
		if t, ok := w.told[e.ID]; ok {
			c.told, c.event, c.thing = &t, t.met.Event, f.thing(t.Awaited)
			if c.thing != ownThing(w) {
				came(c)
			}
			continue
		}
		if domain.IsChildNews(e.Type) {
			var of struct {
				Work domain.ID `json:"work"`
			}
			_ = json.Unmarshal(e.Data.Data, &of)
			if i := slices.IndexFunc(w.children, func(c domain.Work) bool { return c.ID == of.Work }); i >= 0 {
				c.child, c.thing = &w.children[i], workThing(of.Work)
				if k := f.works[of.Work]; k != nil {
					c.thing = ownThing(k)
				}
				came(c)
			}
			continue
		}
		if f.said[e.ID].Speaker == extension.SpeakerPerson {
			came(c)
		}
	}
	opened, children := map[int][]runtime.OpenedItem{}, map[int][]domain.Work{}
	for _, i := range w.opened {
		n := w.during(i.At)
		opened[n] = append(opened[n], i)
	}
	for _, c := range w.children {
		n := w.during(c.CreatedAt)
		children[n] = append(children[n], c)
	}
	cur := &flowStage{work: w, n: 1, start: w.CreatedAt}
	out := []*flowStage{cur}
	next := func(start time.Time, causes []flowCause) *flowStage {
		s := &flowStage{work: w, n: len(out) + 1, start: start, causes: causes}
		out = append(out, s)
		return s
	}
	awaits := slices.ContainsFunc(w.awaiting, func(a runtime.Awaited) bool { return f.has(f.thing(a)) })
	var pending []flowCause
	for n := range max(len(w.segs), 1) {
		pending = append(pending, causes[n]...)
		made := len(opened[n])+len(children[n]) > 0
		here := n == len(w.segs)-1 && !awaits && slices.ContainsFunc(pending, func(c flowCause) bool { return c.thing != "" })
		if len(pending) > 0 && (made || here) {
			cur, pending = next(w.segs[n].start, pending), nil
		}
		cur.opened, cur.children = append(cur.opened, opened[n]...), append(cur.children, children[n]...)
	}
	if awaits {
		// Where it carries on once that happens: what it waits for leads there.
		s := next(w.wait.CreatedAt, pending)
		s.next = true
	}
	return out
}

// link draws the links: what each stage opened and asked for, what woke it, and
// from a stage to the next where nothing else leads there.
func (g *flowGraph) link() {
	for _, w := range g.f.sorted() {
		for _, s := range g.stages[w.ID] {
			for _, i := range s.opened {
				g.add(s.box, boxID(itemThing(i.Record), 1), "opened", "")
			}
			for _, c := range s.children {
				if child := g.stages[c.ID]; len(child) > 0 {
					g.add(s.box, child[0].box, "asked", "")
				}
			}
		}
	}
	for _, w := range g.f.sorted() {
		for _, s := range g.stages[w.ID] {
			for _, c := range s.causes {
				why := ""
				if c.told != nil {
					why = w.waits[c.told.WaitID].Description
				}
				for _, from := range g.sources(c) {
					g.add(from, s.box, "woke", why)
				}
			}
			if s.next {
				for _, a := range w.awaiting {
					g.add(g.at(g.f.thing(a), s.work.wait.CreatedAt), s.box, "woke", w.wait.Description)
				}
			}
		}
	}
	for _, w := range g.f.sorted() {
		from := g.stages[w.previous]
		for n, s := range g.stages[w.ID] {
			switch {
			case n > 0 && !g.leads(g.stages[w.ID][n-1].box, s.box):
				g.add(g.stages[w.ID][n-1].box, s.box, "carried_on", "")
			case n == 0 && len(from) > 0 && !g.leads(from[len(from)-1].box, s.box):
				g.add(from[len(from)-1].box, s.box, "carried_on", "")
			}
		}
	}
}

// at is the box a thing was at when it had news: of its Work's stages, the
// latest to have begun by then.
func (g *flowGraph) at(thing string, when time.Time) string {
	if thing == "" || !g.f.has(thing) {
		return ""
	}
	box, began := "", time.Time{}
	if strings.HasPrefix(thing, "item:") {
		box = boxID(thing, 1)
	}
	for _, w := range g.f.sorted() {
		if ownThing(w) != thing {
			continue
		}
		for _, s := range g.stages[w.ID] {
			if box == "" || !s.start.After(when) && s.start.After(began) && !s.next {
				box, began = s.box, s.start
			}
		}
	}
	return box
}

// sources are the boxes that led to what woke a Work. News that a thing is over
// comes after whatever its last stage opened that was over by then (the pull
// request whose merge closed the issue), so the link is from there, and the flow
// reads on from its end; any other news is from where the thing was.
func (g *flowGraph) sources(c flowCause) []string {
	box := g.at(c.thing, c.at)
	if i := g.f.said[c.event.ID].Item; box == "" || c.told == nil || i == nil || !i.Over {
		return []string{box}
	}
	seen := map[string]bool{}
	var ends func(string) []string
	ends = func(box string) (out []string) {
		seen[box] = true
		for _, s := range g.boxes[box].works {
			for _, i := range s.opened {
				next := g.boxes[boxID(itemThing(i.Record), 1)]
				if next == nil || seen[next.ID] {
					continue
				}
				if at := g.overAt(next); !at.IsZero() && !at.After(c.event.OccurredAt) {
					out = append(out, ends(next.ID)...)
				}
			}
		}
		if len(out) == 0 {
			out = []string{box}
		}
		return out
	}
	return ends(box)
}

// leads says whether links go from one box to another, however many there are
// between.
func (g *flowGraph) leads(from, to string) bool {
	seen := map[string]bool{}
	var follow func(string) bool
	follow = func(b string) bool {
		if b == to {
			return true
		}
		if seen[b] {
			return false
		}
		seen[b] = true
		return slices.ContainsFunc(g.next[b], follow)
	}
	return follow(from)
}

// add draws a link once. Every link goes forward in time, so none closes a loop;
// a clock that stepped back could make one that did, and it isn't drawn.
func (g *flowGraph) add(from, to, kind, why string) {
	a, b := g.boxes[from], g.boxes[to]
	if a == nil || b == nil || g.leads(to, from) || slices.Contains(g.next[from], to) {
		return
	}
	l := wireFlowLink{From: from, To: to, Kind: kind}
	if g.sees(a) && g.sees(b) {
		l.For = why
	}
	g.links, g.next[from] = append(g.links, l), append(g.next[from], to)
}

// stands says how the box stands, and since when.
func (g *flowGraph) stands(b *flowNode) {
	var states []string
	over, known := false, false
	if b.item != nil {
		over, known = g.news(b)
	}
	for _, s := range b.works {
		state, detail, end := flowFinished, "", time.Time{}
		if stages := g.stages[s.work.ID]; s == stages[len(stages)-1] {
			state, detail, end = s.work.stands(s.next)
		} else if next := stages[s.n]; next.next {
			end = next.start
		} else {
			end = s.work.endBefore(next.start)
		}
		if b.State == "" || slices.Index(flowStates, state) < slices.Index(flowStates, b.State) {
			if !g.f.sees(s.work.ScopeID) || slices.ContainsFunc(s.work.awaiting, func(a runtime.Awaited) bool { return a.ScopeID != "" && !g.f.sees(a.ScopeID) }) {
				detail = "" // it may name what the caller may not read
			}
			b.State, b.Detail = state, detail
		}
		states = append(states, state)
		if end.After(b.end) {
			b.end = end
		}
	}
	if b.item != nil {
		b.ForPerson = len(states) == 0 && g.leftToPerson(b)
		settled := !slices.ContainsFunc(states, func(s string) bool { return s != flowFinished && s != flowIdle })
		switch {
		case over && b.State != flowRunning:
			b.State, b.Detail = flowFinished, ""
			b.end = g.overAt(b)
		case settled && known:
			b.State, b.Detail, b.end = flowOpen, "", time.Time{}
			if b.ForPerson {
				b.State = flowNeeds
			}
		case len(states) == 0:
			b.State = flowOpened
		}
	}
	b.StartedAt = ts(b.start)
	if b.State == flowFinished || b.State == flowFailed || b.State == flowCancelled {
		b.EndedAt = ts(b.end)
	}
}

// itemNews is what the Events said of the box's item, in order.
func (g *flowGraph) itemNews(b *flowNode) (out []itemNews) {
	events := slices.Clone(g.f.news[b.item.Record])
	if w := g.f.works[b.item.WorkID]; w != nil {
		// What its own agent hears of it comes with that Work's Events.
		events = append(events, w.events...)
	}
	slices.SortFunc(events, func(a, b domain.AcceptedEvent) int { return cmp.Compare(a.Sequence, b.Sequence) })
	for _, a := range slices.CompactFunc(events, func(a, b domain.AcceptedEvent) bool { return a.Sequence == b.Sequence }) {
		if d := g.f.said[a.Event.ID]; d.Item != nil && slices.Contains(b.item.Keys, d.Item.Key) {
			out = append(out, itemNews{*d.Item, a.Event.OccurredAt})
		}
	}
	return out
}

type itemNews struct {
	extension.ItemNews
	at time.Time
}

// news says whether the item is over and whether anything is known of it, and
// gives the box the words for what happened to it, each once, where it last
// did.
func (g *flowGraph) news(b *flowNode) (over, known bool) {
	for _, n := range g.itemNews(b) {
		if over && !n.Over && n.Word == "" {
			b.Words = b.Words[:len(b.Words)-1] // it was opened again
		}
		if known = true; n.Over || n.Word == "" {
			over = n.Over
		}
		if n.Word != "" {
			b.Words = append(slices.DeleteFunc(b.Words, func(w string) bool { return w == n.Word }), n.Word)
		}
	}
	return over, known
}

func (g *flowGraph) overAt(b *flowNode) (at time.Time) {
	for _, n := range g.itemNews(b) {
		if n.Over {
			at = n.at
		}
	}
	return at
}

// leftToPerson says whether nobody but a person will see to the item, which
// something waits or waited for: no Work is on it, nor hears its news.
func (g *flowGraph) leftToPerson(b *flowNode) bool {
	for _, w := range g.f.works {
		waited := slices.Clone(w.awaiting)
		for _, t := range w.told {
			waited = append(waited, t.Awaited)
		}
		for _, a := range waited {
			if g.f.thing(a) == itemThing(b.item.Record) && slices.Contains(b.item.Keys, a.SourceKey) {
				return true
			}
		}
	}
	return false
}

// endBefore is when the Work stopped running before at.
func (w *flowWork) endBefore(at time.Time) (end time.Time) {
	for _, g := range w.segs {
		if g.start.Before(at) && g.end.After(end) {
			end = g.end
		}
	}
	return end
}

// stands is how the Work stands now, in order of what a person would want to
// know first, and when it ended if it did. carriesOn says that something else in
// the flow is to wake it, so that a person needn't, though its last turn left one
// something to look at.
func (w *flowWork) stands(carriesOn bool) (state, detail string, end time.Time) {
	switch w.State {
	case domain.WorkCompleted:
		return flowFinished, "", w.UpdatedAt
	case domain.WorkFailed:
		return flowFailed, "", w.UpdatedAt
	case domain.WorkCancelled:
		return flowCancelled, "", w.UpdatedAt
	}
	switch last := w.last; {
	case w.hold != nil:
		return flowHeld, w.hold.Reason, end
	case w.State == domain.WorkRunning || last != nil && last.State == domain.ExecutionRunning:
		return flowRunning, "", end
	case w.State == domain.WorkReady && last != nil && last.State == domain.ExecutionFailed && w.unread == 0 && (w.retry == nil || w.retry.Exhausted || w.retry.EligibleAt.IsZero()):
		return flowNeeds, "its last run failed", end
	case w.answer != "":
		return flowNeeds, w.answer, end
	case w.asks != "" && w.unread == 0 && !carriesOn:
		return flowNeeds, w.asks, end
	case w.State == domain.WorkWaiting:
		if w.wait != nil {
			detail = strings.Join(slices.DeleteFunc([]string{w.wait.Description, w.wait.Progress}, func(s string) bool { return s == "" }), ", ")
		}
		return flowWaiting, detail, end
	case last == nil || w.unread > 0 || w.retry != nil && !w.retry.EligibleAt.IsZero():
		return flowQueued, "", end
	}
	return flowIdle, "", end
}

// sees says whether the caller may read something of the box: the item, or a
// Work on it.
func (g *flowGraph) sees(b *flowNode) bool {
	return g.f.sees(b.scope) || slices.ContainsFunc(b.works, func(s *flowStage) bool { return g.f.sees(s.work.ScopeID) })
}

// words gives the box what the caller may read of it.
func (g *flowGraph) words(b *flowNode) {
	if !g.sees(b) {
		b.wireFlowBox = wireFlowBox{ID: b.ID, Hidden: true, Stage: b.Stage, State: b.State, Here: b.Here}
		return
	}
	// Work of a scope the caller may not read can be on an item they may, and
	// the other way about.
	b.works = slices.DeleteFunc(b.works, func(s *flowStage) bool { return !g.f.sees(s.work.ScopeID) })
	scope := b.scope
	if !g.f.sees(scope) {
		scope = b.works[0].work.ScopeID
	}
	b.ScopeID, b.ScopeName = string(scope), g.f.scopes[scope]
	b.Erased = g.erased(b)
	for _, s := range b.works {
		b.WorkIDs = append(b.WorkIDs, string(s.work.ID))
	}
	if b.Erased {
		b.Detail, b.Words = "", nil
		return
	}
	b.Ref, b.Title, b.Links = g.name(b)
	for _, s := range b.works {
		w := s.work
		if d := w.Display; s.n == 1 && b.item == nil && w.RequestedBy != "" && w.ParentID == "" && d != nil {
			b.AskedBy = d.Requester
		}
		for _, c := range s.causes {
			if r := g.reason(w, c); !slices.Contains(b.After, r) {
				b.After = append(b.After, r)
			}
		}
	}
}

// name is what the box is called: the item, or what its Work says it is.
func (g *flowGraph) name(b *flowNode) (ref, title string, links []wireLink) {
	var d domain.WorkDisplay
	if b.item != nil && b.item.Display != nil && g.f.sees(b.scope) {
		d = *b.item.Display
	}
	for _, s := range b.works {
		w := s.work
		switch {
		case !g.f.sees(w.ScopeID):
		case w.Display == nil && b.item == nil:
			k, _ := domain.SubjectKey(w.CorrelationKeys)
			d.Title = cmp.Or(k.ExternalID, w.Kind)
		case w.Display != nil && b.item == nil:
			d = *w.Display
			if len(d.Links) > 1 {
				d.Links = d.Links[:1] // the rest are what it made
			}
		case w.Display != nil:
			// The item may have been renamed since it was opened.
			d.Title, d.Ref = cmp.Or(w.Display.Title, d.Title), cmp.Or(d.Ref, w.Display.Ref)
		}
	}
	if len(d.Links) > 0 {
		links = toDisplay(&d).Links
	}
	return d.Ref, d.Title, links
}

// reason is one thing that woke w, in words that follow "after".
func (g *flowGraph) reason(w *flowWork, c flowCause) wireFlowReason {
	said := g.f.said[c.event.ID]
	switch {
	case c.child != nil:
		r := wireFlowReason{Kind: "child"}
		if g.f.sees(c.child.ScopeID) && c.child.Erased == nil {
			ended := map[string]string{domain.TypeChildEnded: "ended", domain.TypeChildReported: "reported", domain.TypeChildFailed: "failed"}
			name := c.child.Kind
			if d := c.child.Display; d != nil {
				name = cmp.Or(d.Ref, d.Title, name)
			}
			r.Text = name + " " + ended[c.event.Type]
		}
		return r
	case c.told == nil:
		who := cmp.Or(said.Author, "a person")
		return wireFlowReason{Kind: "person", Text: who + " " + said.Summary}
	}
	r := wireFlowReason{Kind: "item"}
	scope := cmp.Or(c.told.ScopeID, c.told.met.ScopeID)
	if scope != "" && !g.f.sees(scope) {
		return r
	}
	name := ""
	if box := g.boxes[g.at(c.thing, c.at)]; box != nil {
		if g.erased(box) {
			return r
		}
		name, _, _ = g.name(box)
	}
	if scope != "" && scope != w.ScopeID {
		name = strings.TrimSpace(cmp.Or(g.f.scopes[scope], string(scope)) + " " + name)
	}
	switch turn := (domain.TurnEnded{}); {
	case name == "":
		r.Text = said.Summary
	case said.Item != nil && said.Item.Word != "":
		r.Text = name + " was " + said.Item.Word
	case c.event.Type == domain.TypeTurnEnded && json.Unmarshal(c.event.Data.Data, &turn) == nil:
		r.Text = "the agent on " + name + " reported"
	default:
		r.Text = name + " had news"
	}
	return r
}

func (g *flowGraph) erased(b *flowNode) bool {
	return b.item != nil && b.item.Erased != nil || slices.ContainsFunc(b.works, func(s *flowStage) bool { return s.work.Erased != nil })
}
