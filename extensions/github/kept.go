package github

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Kept conditions. An agent that waits again keeps the conditions of its
// issue's last wait or hold (keepHeld). No wait is registered during the turn
// between, so nothing tells the Work what happens then: the new wait carries on
// from where the last one began, less what the Work has been told since
// (#1644).

// waitsNamespace keeps, by Work, what its issue's latest wait or hold is on.
const waitsNamespace = "github.tools.waits"

// waitRecord is the dependencies of a wait plan's conditions, and the last
// Event accepted before the plan was made: those that count from now on count
// what comes after it.
type waitRecord struct {
	After        uint64                 `json:"after"`
	Dependencies []extension.Dependency `json:"dependencies"`
}

// latestSequence is the last Event accepted.
func (t *Tools) latestSequence(ctx context.Context) (seq uint64, err error) {
	err = storage.View(ctx, t.o.Store, t.o.Now(), func(tx storage.Tx) (err error) {
		seq, err = tx.LatestSequence()
		return err
	})
	return seq, err
}

// recordWait records what the new wait plan of an issue's Work is on, replacing
// its earlier plan's. Whether the Work has heard that a PR left the merge queue
// is orLeavesQueue's to say, each time the Work waits.
func (t *Tools) recordWait(ctx context.Context, b *bound, plan extension.WaitPlan, after uint64) error {
	if b.number == 0 {
		return nil // its next wait keeps nothing
	}
	rec := waitRecord{After: after}
	for _, d := range plan.Dependencies {
		if _, err := ParseCond(d.Label); err == nil && !slices.Contains(d.Types, TypePullDequeued) {
			rec.Dependencies = append(rec.Dependencies, d)
		}
	}
	if len(rec.Dependencies) == 0 {
		return t.forget(ctx, waitsNamespace, b.work.ID)
	}
	return t.keepRecord(ctx, waitsNamespace, b.work.ID, rec)
}

// lastWait is what the Work's last wait or hold was on.
func (t *Tools) lastWait(ctx context.Context, work domain.ID) (rec waitRecord, err error) {
	err = storage.View(ctx, t.o.Store, t.o.Now(), func(tx storage.Tx) error {
		rec = waitRecord{}
		data, err := tx.Get(waitsNamespace, string(work))
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return json.Unmarshal(data, &rec)
	})
	for i := range rec.Dependencies {
		if d := &rec.Dependencies[i]; d.Filter.Schema == "" {
			d.Filter = domain.Payload{} // JSON keeps an absent payload as null
		}
	}
	return rec, err
}

// on is the dependencies of the condition c.
func (r waitRecord) on(c Cond) (deps []extension.Dependency) {
	for _, d := range r.Dependencies {
		if d.Label == c.String() {
			deps = append(deps, d)
		}
	}
	return deps
}

// keepCond is the condition c of the issue's last wait or hold as a new wait
// keeps it, or nil to let it go: it has happened and the Work knows, or it can
// no longer be met here. last is what that wait was on. set is when it was set,
// for a condition last has nothing on: a person gave it to the issue since, or
// the wait is from before these were recorded.
//
// Until the Work has been told that c happened, c stays what it was: the head,
// the claim or the generation the last wait was on, as well as those there are
// now. Once it has been told, c is the next time from there on. Either way,
// what is already recorded of it ends the new wait as soon as it registers.
func (t *Tools) keepCond(ctx context.Context, b *bound, c Cond, last waitRecord, set func() (time.Time, error)) (*resolvedCond, error) {
	now, err := t.resolveCond(ctx, b, c, nil)
	var op *extension.OperationError
	ended := errors.As(err, &op) && op.Code == codeInvalidCondition
	if err != nil && !ended {
		if op != nil {
			err = nil
		}
		return nil, err
	}
	over := ended || now.met != ""
	if !over {
		// A PR that has left the merge queue may yet merge, so the condition
		// is kept, and tells the Work as soon as it waits.
		if _, err = t.orLeavesQueue(ctx, b, &now); err != nil {
			return nil, err
		}
	}
	if slices.Contains(b.work.CorrelationKeys, now.dep.SourceKey) {
		// The Work gets this as its own news, in the turn or after it.
		if over {
			return nil, nil
		}
		return &now, nil
	}

	was, after, recorded := last.on(c), last.After, true
	if len(was) == 0 {
		after, recorded = 0, false
		at, err := set()
		if err != nil {
			return nil, err
		}
		then, err := t.resolveCond(ctx, b, c, &at)
		if err != nil && !errors.As(err, &op) {
			return nil, err
		}
		if err == nil {
			// Of these, only those that go by when a thing happened say what
			// has counted since.
			was = slices.DeleteFunc(then.deps(), func(d extension.Dependency) bool { return d.FromNow })
		}
	}
	var fresh []extension.Dependency
	if !ended {
		fresh = now.deps()
	}
	told, next, err := t.happened(ctx, b, after, was, fresh)
	if err != nil {
		return nil, err
	}
	if next == nil && over && (told || !recorded) {
		return nil, nil // told, or it happened before anyone waited for it
	}

	deps := []extension.Dependency{}
	if !over {
		deps = fresh
	}
	if !told {
		// Nothing recorded has met what the last wait was on, though GitHub
		// may show that it has happened: it is met once that is recorded.
		for _, d := range was {
			if f, ok := filterOf(d); ok && f.Kind == "event" || slices.ContainsFunc(deps, func(have extension.Dependency) bool { return sameDependency(have, d) }) {
				continue
			}
			d.ID = c.String() + "/kept/" + strconv.Itoa(len(deps))
			deps = append(deps, d)
		}
	}
	if next != nil {
		deps = append(deps, extension.Dependency{ID: c.String() + "/happened", Label: c.String(), SourceScopeID: now.dep.SourceScopeID, SourceKey: *next.CorrelationKey, ItemKey: now.dep.ItemKey,
			Types: []string{next.Type}, AliasType: TypeDependencyMet, Filter: filterPayload(dependencyFilter{Kind: "event", Event: string(next.ID)})})
	}
	return &resolvedCond{cond: c, dep: deps[0], more: deps[1:]}, nil
}

func filterOf(d extension.Dependency) (f dependencyFilter, ok bool) {
	ok = d.Filter.Schema == SchemaFilter && json.Unmarshal(d.Filter.Data, &f) == nil
	return f, ok
}

// sameDependency reports whether a and b are met by the same Events.
func sameDependency(a, b extension.Dependency) bool {
	f, _ := filterOf(a)
	g, _ := filterOf(b)
	return a.SourceScopeID == b.SourceScopeID && a.SourceKey == b.SourceKey && a.FromNow == b.FromNow && slices.Equal(a.Types, b.Types) && reflect.DeepEqual(f, g)
}

// meets reports whether e is what d is on, wherever e is in the log.
func meets(d extension.Dependency, e domain.Event) bool {
	return slices.Contains(d.Types, e.Type) && (d.Filter.Schema == "" || DependencyFilter(d.Filter, e))
}

// happened reads what is recorded of a condition. told is whether the Work has
// been told of any of it since its last wait, which was on the dependencies was
// and began after the Event at after. next is what it has yet to be told of,
// nil for nothing: the latest thing that met was or, once the Work has been
// told, that has met fresh since what it was told of.
func (t *Tools) happened(ctx context.Context, b *bound, after uint64, was, fresh []extension.Dependency) (told bool, next *domain.Event, err error) {
	err = storage.View(ctx, t.o.Store, t.o.Now(), func(tx storage.Tx) error {
		told, next = false, nil
		heard, err := heardInTx(tx, b.work.ID, after)
		if err != nil {
			return err
		}
		known := func(e domain.Event) bool {
			return slices.ContainsFunc(heard, func(h domain.AcceptedEvent) bool { return sameOccurrence(h.Event, e) })
		}
		// each calls do with every Event after from that meets one of deps.
		each := func(deps []extension.Dependency, from func(extension.Dependency) uint64, do func(domain.AcceptedEvent)) error {
			for _, d := range deps {
				events, err := tx.CorrelationEvents(d.SourceKey, from(d), 0)
				if err != nil {
					return err
				}
				for _, a := range events {
					if meets(d, a.Event) {
						do(a)
					}
				}
			}
			return nil
		}
		var last, latest domain.AcceptedEvent
		unheard := func(a domain.AcceptedEvent) {
			// How a head's checks finished says more than the push or the
			// merge that came after it.
			result, had := a.Event.Data.Schema == SchemaChecks, latest.Event.Data.Schema == SchemaChecks
			if !known(a.Event) && a.Sequence > last.Sequence && (latest.Sequence == 0 || result && !had || result == had && a.Sequence > latest.Sequence) {
				latest = a
			}
		}
		began := func(d extension.Dependency) uint64 {
			if d.FromNow {
				return after
			}
			return 0
		}
		// last is what the Work was told, not a later version of it: one may be
		// recorded after the next thing to happen.
		if err = each(was, began, func(a domain.AcceptedEvent) {
			for _, h := range heard {
				if h.Sequence > last.Sequence && sameOccurrence(h.Event, a.Event) {
					last = h
				}
			}
		}); err != nil {
			return err
		}
		if told = last.Sequence > 0; told {
			err = each(sinceTold(fresh, last.Event), func(extension.Dependency) uint64 { return last.Sequence }, unheard)
		} else {
			err = each(was, began, unheard)
		}
		if err == nil && latest.Sequence > 0 {
			next = &latest.Event
		}
		return err
	})
	return told, next, err
}

// heardInTx is the Events whose news ended a wait of work's, or reached it as
// one ended, since the Event at after.
func heardInTx(tx storage.Tx, work domain.ID, after uint64) (heard []domain.AcceptedEvent, err error) {
	events, err := tx.WorkEvents(work, after, 0)
	if err != nil {
		return nil, err
	}
	for _, a := range events {
		id := metBy(a.Event)
		if id == "" {
			continue
		}
		source, err := tx.Event(id)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		heard = append(heard, source)
	}
	return heard, nil
}

// sameOccurrence reports whether a and b are the same news, though they are two
// Events. The host publishes the end of a turn on each key its Work owns, all at
// one time. And whatever changes on an issue or a PR is a new version of it
// (normalizer.observation): one relabelled or edited once it has closed is
// observed closed again, at the time it closed (#1894).
func sameOccurrence(a, b domain.Event) bool {
	if a.ID == b.ID {
		return true
	}
	if a.Type != b.Type || !a.OccurredAt.Equal(b.OccurredAt) {
		return false
	}
	switch a.Type {
	case domain.TypeTurnEnded:
		return a.ExecutionID == b.ExecutionID
	case TypeIssueClosed, TypePullMerged, TypePullClosed:
		return sameObserved(a, b)
	case TypePullOpen:
		// Every version of an open PR has the time it was opened. What a wait
		// hears of one is a push, which its head tells from another.
		var p, q PullPayload
		return sameObserved(a, b) && json.Unmarshal(a.Data.Data, &p) == nil && json.Unmarshal(b.Data.Data, &q) == nil && p.HeadSHA == q.HeadSHA
	}
	return false
}

// sameObserved reports whether a and b are versions of one observed item, which
// their deliveries name before the version (normalizer.observation).
func sameObserved(a, b domain.Event) bool {
	item := func(e domain.Event) string { return e.DeliveryID[:max(strings.LastIndex(e.DeliveryID, "@"), 0)] }
	return a.Source == b.Source && item(a) != "" && item(a) == item(b)
}

// sinceTold is deps for the next time after e, which the Work was told of. A
// wait for a push is on the head PR has now, which may be another push already:
// the next one is whatever follows the head the Work was told of.
func sinceTold(deps []extension.Dependency, e domain.Event) []extension.Dependency {
	out := slices.Clone(deps)
	for i, d := range out {
		f, ok := filterOf(d)
		if !ok || f.Kind != "pr_push" {
			continue
		}
		if p, ok := f.pull(e); ok && p.HeadSHA != "" {
			f.Head = p.HeadSHA
			out[i].Filter = filterPayload(f)
		}
	}
	return out
}
