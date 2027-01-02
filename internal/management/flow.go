package management

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// GET /work/{id}/flow is what a piece of Work set off, and what set it off: the
// Work and items one led to another through, as boxes and the links between
// them. Nobody draws it. It is worked out, each time it is read, from what the
// daemon recorded as it went: what each Work opened (extension.Opened) and
// asked other Work for, what its Waits were for, and what woke it.
//
// This file reads those records; flowgraph.go makes the boxes of them.

// Flow bounds. A Work that lives for months can lead to hundreds of others, so
// a flow has so many things in it at most, the nearest to the Work asked about
// (wireFlow.LeftOut), and each is told by its latest records.
const (
	maxFlowThings  = 60
	maxFlowEvents  = 500
	maxFlowNews    = 100
	maxFlowAttempt = 200
)

// wireFlow is GET /work/{id}/flow. Boxes are in the order they
// began, each after those that lead to it.
type wireFlow struct {
	WorkID string         `json:"work_id"`
	Boxes  []wireFlowBox  `json:"boxes"`
	Links  []wireFlowLink `json:"links"`
	// LeftOut is how many things the flow leads to that are not in it, at
	// least: it holds only so many, the nearest to the Work.
	LeftOut int `json:"left_out,omitempty"`
}

// wireFlowBox is one box: a stage of a Work, or an item one opened (an issue, a
// pull request, a thread) with the Work that is on it.
type wireFlowBox struct {
	// ID names the box in this flow and says nothing of what it is.
	ID string `json:"id"`
	// Here marks the Work the flow was asked for.
	Here bool `json:"here,omitempty"`
	// Hidden is a box the caller may not read, and Erased one whose words were
	// erased. Neither has any but its state.
	Hidden bool `json:"hidden,omitempty"`
	Erased bool `json:"erased,omitempty"`
	// Stage is which stretch of its Work the box is, from 1. A Work has
	// another each time something from outside woke it and it went on to
	// something new.
	Stage     int        `json:"stage"`
	ScopeID   string     `json:"scope_id,omitempty"`
	ScopeName string     `json:"scope_name,omitempty"`
	Ref       string     `json:"ref,omitempty"`
	Title     string     `json:"title,omitempty"`
	Links     []wireLink `json:"links,omitempty"`
	// WorkIDs are the Work in the box: none for an item no Work is on, several
	// for one that more than one is, such as a pull request and its reviewers.
	WorkIDs []string `json:"work_ids,omitempty"`
	// AskedBy is the person who asked for the Work.
	AskedBy string `json:"asked_by,omitempty"`
	// ForPerson marks an item that no Work is on, nor was, and that a Work waits
	// or waited for, so that it was a person's to see to.
	ForPerson bool `json:"for_person,omitempty"`
	// After is what woke the Work into this stage.
	After []wireFlowReason `json:"after,omitempty"`
	// State is how it stands: finished, running, waiting, needs_person, queued,
	// held, idle, failed or cancelled; open for an item that no Work is on and
	// that isn't over; opened for one nothing says how it stands.
	State string `json:"state"`
	// Detail says more of the state: what it waits for or needs.
	Detail string `json:"detail,omitempty"`
	// Words are what happened to the item, oldest first: "approved", "merged".
	Words []string `json:"words,omitempty"`
	// StartedAt is when it began, and EndedAt when it was over, absent while it
	// goes on.
	StartedAt string `json:"started_at,omitempty"`
	EndedAt   string `json:"ended_at,omitempty"`
}

// wireFlowReason is one thing that woke a Work into a stage.
type wireFlowReason struct {
	// Kind is person (somebody wrote or acted), item (something it waited for
	// happened) or child (Work it asked for told it something).
	Kind string `json:"kind"`
	// Text is what happened, absent when it is of something the caller may not
	// read.
	Text string `json:"text,omitempty"`
}

// wireFlowLink leads from one box to another.
type wireFlowLink struct {
	From string `json:"from"`
	To   string `json:"to"`
	// Kind is opened (it made the item), asked (it asked for the child Work),
	// woke (its news woke the Work into the stage, or is to), or carried_on
	// (the same Work's next stage, or the Work that took it up again).
	Kind string `json:"kind"`
	// For is what the Wait was for, on a woke link.
	For string `json:"for,omitempty"`
}

// flowWork is what the records say of one Work in a flow.
type flowWork struct {
	domain.Work
	// item is the record of the item the Work is on, when another Work opened
	// that, "" else.
	item   string
	events []domain.AcceptedEvent
	// told are its Events that came of another key's, by Event ID.
	told map[domain.ID]flowTold
	segs []flowSegment
	// opened and children are what it made.
	opened   []runtime.OpenedItem
	children []domain.Work
	// wait is its active Wait, and awaiting what that is for on other keys.
	wait     *domain.Wait
	awaiting []runtime.Awaited
	waits    map[domain.ID]domain.Wait
	previous domain.ID

	// How it stands now.
	last   *domain.Execution
	hold   *runtime.Hold
	retry  *runtime.RetryState
	unread int
	// asks is what its last turn left a person to do, and answer the action it
	// waits for a person to take.
	asks, answer string
}

type flowTold struct {
	runtime.Awaited
	met domain.AcceptedEvent
}

// flowSegment is one stretch the Work ran for.
type flowSegment struct {
	start, end time.Time
	live       bool
}

// flowFacts is everything a flow is made of.
type flowFacts struct {
	start   domain.ID
	works   map[domain.ID]*flowWork
	items   map[string]runtime.OpenedItem
	news    map[string][]domain.AcceptedEvent
	scopes  scopeNames
	owners  map[domain.CorrelationKey]string // the thing each key is of
	leftOut int
	// said is what each Event says, by its ID, for the Work it was asked
	// about.
	said map[domain.ID]extension.EventDescription
	sees func(domain.ID) bool
}

// thing names what a box or several are of: an item, or a Work that is on none.
func workThing(id domain.ID) string  { return "work:" + string(id) }
func itemThing(record string) string { return "item:" + record }

func (s *Server) workFlow(c *call) (int, *wireFlow, error) {
	if c.r.URL.RawQuery != "" {
		return 0, nil, fail(400, "invalid_filter", "this endpoint takes no query parameters")
	}
	f, err := s.flowFacts(c.ctx, domain.ID(c.params[0]), c.sees)
	if err != nil {
		return 0, nil, err
	}
	s.flowWords(c.ctx, f)
	return 200, f.flow(), nil
}

// flowFacts reads what the flow of start is made of: start, and whatever is
// linked to something in it already, the nearest first. Every link is followed
// both ways, so a flow within its bound is the same from any Work in it.
func (s *Server) flowFacts(ctx context.Context, start domain.ID, sees func(domain.ID) bool) (*flowFacts, error) {
	var f *flowFacts
	err := s.read(ctx, func(tx storage.Tx) error {
		f = &flowFacts{start: start, works: map[domain.ID]*flowWork{}, items: map[string]runtime.OpenedItem{}, news: map[string][]domain.AcceptedEvent{}, scopes: scopeNames{}, owners: map[domain.CorrelationKey]string{}, said: map[domain.ID]extension.EventDescription{}, sees: sees}
		first, err := tx.Work(start)
		if err != nil {
			return err
		}
		r := flowReader{s: s, ctx: ctx, tx: tx, f: f, left: map[string]bool{}}
		thing, err := r.thingOf(first)
		if err != nil {
			return err
		}
		queue, queued := []string{thing}, map[string]bool{thing: true}
		for ; len(queue) > 0; queue = queue[1:] {
			next, err := r.add(queue[0])
			if err != nil {
				return err
			}
			for _, t := range next {
				if queued[t] {
					continue
				}
				if len(queued) == maxFlowThings {
					r.left[t] = true
					continue
				}
				queued[t] = true
				queue = append(queue, t)
			}
		}
		f.leftOut = len(r.left)
		for _, w := range f.works {
			if _, err := f.scopes.of(tx, w.ScopeID); err != nil {
				return err
			}
		}
		for _, i := range f.items {
			if _, err := f.scopes.of(tx, i.ScopeID); err != nil {
				return err
			}
		}
		return nil
	})
	return f, err
}

// flowReader reads a flow's things, one at a time.
type flowReader struct {
	s   *Server
	ctx context.Context
	tx  storage.Tx
	f   *flowFacts
	// left are the things that had no room.
	left map[string]bool
}

// thingOf is the thing w's first stage is part of: the item it is on, when
// another Work opened that, else the Work itself.
func (r *flowReader) thingOf(w domain.Work) (string, error) {
	record, err := r.itemOf(w)
	if err != nil || record == "" {
		return workThing(w.ID), err
	}
	return itemThing(record), nil
}

// itemOf is the record of the item w is on. An item that w opened itself, or
// that was opened once w was at work, isn't what w is on, though w may own its
// key.
func (r *flowReader) itemOf(w domain.Work) (string, error) {
	for _, k := range w.CorrelationKeys {
		i, ok, err := runtime.OpenedByKeyInTx(r.tx, k)
		if err != nil {
			return "", err
		}
		if ok && i.WorkID != w.ID && !i.At.After(w.CreatedAt.Add(time.Minute)) {
			return i.Record, nil
		}
	}
	return "", nil
}

// thingAt is what the key is of, "" when nothing here is.
func (r *flowReader) thingAt(k domain.CorrelationKey) (thing string, err error) {
	if t, ok := r.f.owners[k]; ok {
		return t, nil
	}
	defer func() {
		if err == nil {
			r.f.owners[k] = thing
		}
	}()
	if i, ok, err := runtime.OpenedByKeyInTx(r.tx, k); err != nil || ok {
		return itemThing(i.Record), err
	}
	w, err := r.tx.WorkByCorrelation(k)
	if errors.Is(err, storage.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return r.thingOf(w)
}

// awaited is the thing a Wait was for: what it said it was about, else whatever
// the key it listened to is of.
func (r *flowReader) awaited(a runtime.Awaited) (string, error) {
	t, err := r.thingAt(a.ItemKey)
	if err != nil || t != "" {
		return t, err
	}
	return r.thingAt(a.SourceKey)
}

// add reads a thing into the flow and answers what it is linked to, what it came
// from first.
func (r *flowReader) add(thing string) ([]string, error) {
	if id, ok := strings.CutPrefix(thing, "work:"); ok {
		w, err := r.tx.Work(domain.ID(id))
		if err != nil {
			return nil, err
		}
		return r.addWork(w)
	}
	i, err := runtime.OpenedItemInTx(r.tx, strings.TrimPrefix(thing, "item:"))
	if err != nil {
		return nil, err
	}
	opener, err := r.tx.Work(i.WorkID)
	if err != nil {
		return nil, err
	}
	if i.ScopeID == "" {
		i.ScopeID = opener.ScopeID
	}
	r.f.items[i.Record] = i
	from, err := r.thingOf(opener)
	if err != nil {
		return nil, err
	}
	out := []string{from}
	for _, k := range i.Keys {
		page, err := r.s.o.History.QueryEvents(r.ctx, r.tx, storage.EventQuery{Key: k.ExternalID, Newest: true, Limit: maxFlowNews})
		if err != nil {
			return nil, err
		}
		for _, a := range page {
			if a.Event.CorrelationKey != nil && *a.Event.CorrelationKey == k {
				r.f.news[i.Record] = append(r.f.news[i.Record], a)
			}
		}
		w, err := r.tx.WorkByCorrelation(k)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return nil, err
		}
		if err == nil && r.f.works[w.ID] == nil {
			if on, err := r.itemOf(w); err != nil {
				return nil, err
			} else if on == i.Record {
				next, err := r.addWork(w)
				if err != nil {
					return nil, err
				}
				out = append(out, next...)
			}
		}
		waiters, err := r.waiters(k)
		if err != nil {
			return nil, err
		}
		out = append(out, waiters...)
	}
	return out, nil
}

// addWork reads w into the flow.
func (r *flowReader) addWork(work domain.Work) ([]string, error) {
	w, err := r.read(work)
	if err != nil {
		return nil, err
	}
	r.f.works[w.ID] = w
	var out []string
	link := func(id domain.ID) error {
		if id == "" {
			return nil
		}
		o, err := r.tx.Work(id)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		t, err := r.thingOf(o)
		out = append(out, t)
		return err
	}
	next, previous, err := runtime.SuccessionInTx(r.tx, w.ID)
	if err != nil {
		return nil, err
	}
	w.previous = previous
	for _, id := range []domain.ID{w.ParentID, previous, next} {
		if err := link(id); err != nil {
			return nil, err
		}
	}
	for _, t := range w.told {
		from, err := r.awaited(t.Awaited)
		if err != nil {
			return nil, err
		}
		if from != "" {
			out = append(out, from)
		}
	}
	for _, a := range w.awaiting {
		from, err := r.awaited(a)
		if err != nil {
			return nil, err
		}
		if from != "" {
			out = append(out, from)
		}
	}
	// The latest first, so that what is left out is the oldest.
	for _, i := range slices.Backward(w.opened) {
		out = append(out, itemThing(i.Record))
	}
	for _, c := range slices.Backward(w.children) {
		t, err := r.thingOf(c)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	for _, k := range w.CorrelationKeys {
		waiters, err := r.waiters(k)
		if err != nil {
			return nil, err
		}
		out = append(out, waiters...)
	}
	return out, nil
}

// waiters are the things whose Work waited for something on k and either was
// told of it or waits for it still. One that was woken by something else first
// has no link to it.
func (r *flowReader) waiters(k domain.CorrelationKey) ([]string, error) {
	ids, err := runtime.WaitersInTx(r.tx, k)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, id := range ids {
		w := r.f.works[id]
		if w == nil {
			work, err := r.tx.Work(id)
			if err != nil {
				return nil, err
			}
			if w, err = r.read(work); err != nil {
				return nil, err
			}
		}
		of := func(a runtime.Awaited) bool { return a.SourceKey == k || a.ItemKey == k }
		linked := slices.ContainsFunc(w.awaiting, of)
		for _, t := range w.told {
			linked = linked || of(t.Awaited)
		}
		if !linked {
			continue
		}
		t, err := r.thingOf(w.Work)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// read is what the records say of w.
func (r *flowReader) read(work domain.Work) (*flowWork, error) {
	w := &flowWork{Work: work, told: map[domain.ID]flowTold{}, waits: map[domain.ID]domain.Wait{}}
	var err error
	if w.item, err = r.itemOf(work); err != nil {
		return nil, err
	}
	if w.events, err = r.s.o.History.QueryEvents(r.ctx, r.tx, storage.EventQuery{WorkID: w.ID, Newest: true, Limit: maxFlowEvents}); err != nil {
		return nil, err
	}
	slices.Reverse(w.events)
	waits, err := r.tx.ListWaits(w.ID)
	if err != nil {
		return nil, err
	}
	for _, t := range waits {
		w.waits[t.ID] = t
		if t.State == domain.WaitActive && !w.State.Terminal() {
			w.wait = &t
			if w.awaiting, err = runtime.AwaitingInTx(r.tx, t); err != nil {
				return nil, err
			}
		}
	}
	// What comes on the Work's own keys is its own news, whichever way it came.
	own := func(a runtime.Awaited) bool {
		return slices.Contains(w.CorrelationKeys, a.SourceKey) && (a.ItemKey == a.SourceKey || slices.Contains(w.CorrelationKeys, a.ItemKey))
	}
	w.awaiting = slices.DeleteFunc(w.awaiting, own)
	for _, a := range w.events {
		if !runtime.IsAlias(a.Event) || a.Event.WorkID != w.ID {
			continue
		}
		of, met, ok, err := runtime.AliasInTx(r.tx, a.Event, waits)
		if err != nil {
			return nil, err
		}
		if ok && !own(of) {
			if met, err = r.s.o.History.Event(r.ctx, r.tx, met.Event.ID); err != nil {
				return nil, err
			}
			w.told[a.Event.ID] = flowTold{Awaited: of, met: met}
		}
	}
	if w.opened, err = runtime.OpenedByWorkInTx(r.tx, w.ID); err != nil {
		return nil, err
	}
	if w.children, err = r.tx.QueryWorks(storage.WorkQuery{ParentID: w.ID, Order: storage.WorkCreated}); err != nil {
		return nil, err
	}
	xs, err := r.tx.QueryExecutions(storage.ExecutionQuery{WorkID: w.ID, Order: storage.ExecutionAttemptDesc, Limit: maxFlowAttempt})
	if err != nil {
		return nil, err
	}
	for n, x := range xs {
		if n == 0 {
			w.last = &x
			if d, ok := domain.TurnOf(x.Outcome); ok {
				w.asks = d.Asked()
			}
		}
		st, err := runtime.AttemptStateInTx(r.tx, x.ID)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, g := range st.Segments {
			seg := flowSegment{start: g.StartedAt}
			switch {
			case g.EndedAt != nil:
				seg.end = *g.EndedAt
			case x.FinishedAt != nil:
				seg.end = *x.FinishedAt
			default:
				seg.live = x.State == domain.ExecutionRunning
			}
			w.segs = append(w.segs, seg)
		}
	}
	slices.SortStableFunc(w.segs, func(a, b flowSegment) int { return a.start.Compare(b.start) })
	if w.State.Terminal() {
		return w, nil
	}
	if h, ok, err := runtime.HoldInTx(r.tx, w.ID); err != nil {
		return nil, err
	} else if ok {
		w.hold = &h
	}
	if t, ok, err := runtime.RetryStateInTx(r.tx, w.ID); err != nil {
		return nil, err
	} else if ok {
		w.retry = &t
	}
	unread, err := runtime.UnreadInputsInTx(r.tx, w.ID)
	w.unread = len(unread)
	return w, err
}

// flowWords asks the extensions what the Events that a flow turns on say, and
// which waiting Work a person is to answer. Nothing is asked of what the caller
// may not read. A provider that fails leaves its words out, as on any view.
func (s *Server) flowWords(ctx context.Context, f *flowFacts) {
	var describers map[string]extension.EventDescriber
	if s.o.Describers != nil {
		describers = s.o.Describers()
	}
	v, cancel := s.viewer(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	slots := make(chan struct{}, viewWorkers)
	do := func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			fn()
		}()
	}
	asked := map[domain.ID]bool{}
	describe := func(w domain.Work, events []domain.AcceptedEvent) {
		by := map[string][]domain.Event{}
		for _, a := range events {
			if asked[a.Event.ID] || a.Erased != nil || a.Retired || a.ScopeID != "" && !f.sees(a.ScopeID) {
				continue
			}
			asked[a.Event.ID] = true
			if d, ok := hostDescription(a.Event, w); ok {
				if d.Validate() == nil {
					mu.Lock()
					f.said[a.Event.ID] = d
					mu.Unlock()
				}
				continue
			}
			if owner, _, _ := strings.Cut(a.Event.Type, "."); describers[owner] != nil {
				by[owner] = append(by[owner], a.Event)
			}
		}
		for owner, events := range by {
			do(func() {
				t := extension.ActionTarget{Scope: domain.Scope{ID: w.ScopeID}, Work: &w}
				got, _ := providerCall(v, t, owner, "descriptions", func(ctx context.Context) (map[domain.ID]extension.EventDescription, error) {
					return describers[owner].DescribeEvents(ctx, w, events)
				})
				mu.Lock()
				defer mu.Unlock()
				for id, d := range got {
					if d.Validate() == nil {
						f.said[id] = d
					}
				}
			})
		}
	}
	for _, w := range f.works {
		if !f.sees(w.ScopeID) || w.Erased != nil {
			continue
		}
		// Only of Work that made something does it matter who had spoken.
		if len(w.opened)+len(w.children) > 0 {
			describe(w.Work, w.events)
		}
		for _, t := range w.told {
			describe(w.Work, []domain.AcceptedEvent{t.met})
		}
		if w.State == domain.WorkWaiting && w.hold == nil {
			do(func() {
				for _, a := range v.view(extension.ActionTarget{Scope: domain.Scope{ID: w.ScopeID}, Work: &w.Work}, true, false).actions {
					if a.Awaited && w.answer == "" {
						w.answer = a.Label
					}
				}
			})
		}
	}
	for record, i := range f.items {
		if w := f.works[i.WorkID]; w != nil && f.sees(i.ScopeID) && i.Erased == nil {
			describe(w.Work, f.news[record])
		}
	}
	wg.Wait()
	nameAuthors(ctx, s, f.said)
}
