package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// ProjectorOptions configure a Projector.
type ProjectorOptions struct {
	Store    storage.Store
	Service  Service
	Settings Settings
	Now      func() time.Time
	// SearchDelay is how long after an ambiguous post the marker search
	// waits, so the service's listing reflects a comment that was created
	// (default 30s).
	SearchDelay time.Duration
	// Retry and Hold say whether a Work whose run failed has stopped for
	// good (settleFailures). Nil says nothing of a failed run.
	Retry RetryFunc
	Hold  HoldFunc
	// AfterPost runs after a comment was created and before local
	// completion is recorded (tests crash at exactly that boundary).
	AfterPost func(intent string)
}

// Projector converges tracker projections from durable Work state. Labels
// and workflow statuses are level-triggered (re-read and re-applied). Comments
// are not re-derivable: each has a stable intent ID, a durable intent record
// and a discoverable mark, so a post whose local completion was lost is found
// again instead of repeated.
type Projector struct {
	o      ProjectorOptions
	ns     string
	outbox *Outbox
	// unheld is the revision of each Work at which the host last said nothing
	// of it is to be told (mayBeOver). One pass runs at a time.
	unheld map[domain.ID]domain.Revision
}

// ProjectionResult reports one pass.
type ProjectionResult struct {
	Labeled, Transitioned, Posted, Recovered int
	Codes                                    []string
	// NoStatus says which issue a no_status code is about, and the move the
	// entry asks for: the first of them.
	NoStatus string
}

// NewProjector validates options.
func NewProjector(o ProjectorOptions) (*Projector, error) {
	if o.Store == nil || o.Service == nil || o.Settings.Namespace == "" || o.Settings.Type == "" {
		return nil, storage.ErrInvalid
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.SearchDelay <= 0 {
		o.SearchDelay = 30 * time.Second
	}
	p := &Projector{o: o, ns: projectionNamespace(o.Settings)}
	p.outbox = &Outbox{Store: o.Store, Namespace: p.ns, Now: o.Now, SearchDelay: o.SearchDelay, DryRun: o.Settings.Projection.DryRun, AfterPost: o.AfterPost, Overtaken: p.overtaken}
	return p, nil
}

// Settings returns the bound settings.
func (p *Projector) Settings() Settings { return p.o.Settings }

type projectionState struct {
	Work       domain.ID `json:"work"`
	Applied    string    `json:"applied"`
	VerifiedAt time.Time `json:"verified_at"`
	// Closed is the issue's state when the projection was last applied, and
	// LeftOpen that completed Work left the issue open: it is where the
	// entry's transitions put it, so no move of the projector's will close it.
	// Either settles the projection of completed Work.
	Closed   bool `json:"closed,omitempty"`
	LeftOpen bool `json:"left_open,omitempty"`
	// Moved is the projector's last move of the issue, while the issue is
	// still where that put it, whichever Work it was for. It tells a close the
	// projector made from anyone else's (closedFor). It is recorded before the
	// move, so that one whose answer is lost is still known.
	Moved *move `json:"moved,omitempty"`
	// There is a name the entry's transitions use that isn't the issue's
	// status but leads to it, while the issue is still in that status.
	There *there `json:"there,omitempty"`
	// Reopened is each time the projector reopened the issue, whichever Work
	// it was for, and Reopening a move that may have, until it is settled.
	Reopened  []time.Time `json:"reopened,omitempty"`
	Reopening *reopening  `json:"reopening,omitempty"`
}

// move is a workflow status an issue was moved to for a Work. Target is what
// the entry's transitions called it, which in Jira may be a transition's name.
// State is the Work's state that the issue is there for, the last one it had
// before it ended, and "" in a record of an earlier version.
type move struct {
	Work   domain.ID `json:"work"`
	Status string    `json:"status"`
	Target string    `json:"target,omitempty"`
	State  string    `json:"state,omitempty"`
}

// there says that Target, a transition's name, leads to Status.
type there struct {
	Target string `json:"target"`
	Status string `json:"status"`
}

// settled reports whether completed Work's issue is as it will stay.
func (st projectionState) settled() bool { return st.Closed || st.LeftOpen }

func sameStatus(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// Intent is one non-re-derivable comment. ID must be stable across retries
// and restarts (for example "outcome/<execution id>").
type Intent struct {
	ID    string
	Work  domain.ID
	Issue string
	Body  string
	// Durable keeps the body in the intent record so Converge finishes a
	// delivery whose caller is gone (tool calls).
	Durable bool
	// Stopped is the failed attempt an intent says its Work stopped at
	// (OutboxItem.Stopped).
	Stopped domain.ID
	// Waiting marks an intent that says what its Work waits for
	// (OutboxItem.Waiting).
	Waiting bool
}

// checked reports whether in is dropped, unposted, once it is no longer true
// (Outbox.Overtaken). One is kept with its body, so a pass that no
// longer derives it finds that out.
func (in Intent) checked() bool { return in.Stopped != "" || in.Waiting }

func (p *Projector) get(tx storage.Tx, key string, v any) (bool, error) {
	data, err := tx.Get(p.ns, key)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(data, v)
}

func (p *Projector) put(tx storage.Tx, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return tx.Put(p.ns, key, data)
}

func (p *Projector) transact(ctx context.Context, fn func(storage.Tx) error) error {
	return p.o.Store.Transact(ctx, storage.Guard{Now: p.o.Now()}, fn)
}

// MarkerID is the stable mark of an intent (what a recovered post is found by).
func MarkerID(intent string) string { return "i" + digest(intent)[:32] }

// Deliver publishes an intent at most once as observed through its mark. It
// returns the durable record state ("posted", "recovered", or
// "attempted"/"pending" while delivery is in progress or waits for its mark
// search), or an error with "" or "refused" when the tracker turned the
// comment down (Outbox.Deliver).
func (p *Projector) Deliver(ctx context.Context, in Intent) (string, error) {
	if !ValidKey(in.Issue) {
		return "", storage.ErrInvalid
	}
	return p.outbox.Deliver(ctx, OutboxItem{ID: in.ID, Work: in.Work, Target: in.Issue, Body: in.Body, Durable: in.Durable || in.checked(), Derived: !in.Durable || in.checked(), Stopped: in.Stopped, Waiting: in.Waiting},
		func(ctx context.Context, mark string) (Posted, error) {
			return p.o.Service.PostComment(ctx, in.Issue, in.Body, Mark{Work: string(in.Work), Intent: mark})
		},
		func(ctx context.Context, mark string) (Posted, bool, error) {
			comments, err := p.o.Service.Comments(ctx, in.Issue)
			if err != nil {
				return Posted{}, false, err
			}
			for _, c := range comments {
				if c.Agent != nil && c.Agent.Intent == mark {
					return Posted{ID: c.ID, URL: c.URL}, true, nil
				}
			}
			return Posted{}, false, nil
		})
}

// IntentComment returns the comment an intent published, once its durable
// record is posted (ok is false while delivery is pending or attempted).
func (p *Projector) IntentComment(ctx context.Context, id string) (commentID, url string, ok bool, err error) {
	posted, ok, err := p.outbox.Posted(ctx, id)
	return posted.ID, posted.URL, ok, err
}

// PostedBy is the Work that posted comment id carrying a's mark, "" when
// none did (Outbox.PostedBy).
func (p *Projector) PostedBy(ctx context.Context, a *Agent, id string) (domain.ID, error) {
	if a == nil {
		return "", nil
	}
	return p.outbox.PostedBy(ctx, a.Intent, id)
}

type projected struct {
	work    domain.Work
	issue   string
	latest  *domain.Execution
	last    string
	intents []Intent
	// moved is Work the runtime ended because this entry came from its
	// scope (storage.EndedByMove). It may be in another scope than the
	// entry, which alone can still say so on the issue.
	moved bool
	// failure is the latest attempt when it failed. settleFailures finds
	// out what follows it: stopped when nothing does, or leave when that
	// can't be said now and the issue stays as it is.
	failure        *failure
	stopped, leave bool
	// mayWait: a secret, or its person's own budget, may be what keeps the Work
	// from starting, which settleWaits asks the host.
	mayWait bool
	// handedOn is Work that the issue's own handed on, of which the issue shows
	// nothing else.
	handedOn bool
}

// MovedNotice is posted once on an issue whose Work ended because its entry
// moved to another scope.
const MovedNotice = "The agent working on this issue has stopped: this tracker moved to another project in Open Conduit, and an agent's work can't move with it. " +
	"A comment here won't reach an agent. To have one pick the issue up in the new project, close and reopen it."

// FinishedNotice is posted once on an issue its completed Work left open.
const FinishedNotice = "The agent's work on this issue has finished, so nothing is listening here any more: " +
	"a comment won't reach an agent. To have an agent pick the issue up again, claim it by hand in Open Conduit, or close and reopen it."

// finished is the item's intents with the notice that its completed Work left
// the issue open. Work that completed before a version that says so
// (pass.finishing) gets none, or an upgrade would write on every such issue.
func (item projected) finished(read pass) []Intent {
	if !read.notices || item.work.UpdatedAt.Before(read.finishing) {
		return item.intents
	}
	return append(item.intents, Intent{ID: "finished/" + string(item.work.ID), Work: item.work.ID, Issue: item.issue, Body: FinishedNotice})
}

// project is what the item's Work projects (desired). An issue whose Work the
// entry's move ended has no agent, so it keeps no label, and its workflow
// status is left alone.
func (p *Projector) project(item projected, settled bool) (labels []string, state string) {
	if item.moved {
		return nil, ""
	}
	return p.desired(item, settled)
}

// declaration is an execution's declared turn (domain.TurnSchema): the
// projected status ("building", "review", "help", "done", "finished") and,
// optionally, one comment to publish.
func (p *Projector) declaration(x *domain.Execution) (domain.TurnDeclaration, bool) {
	if x == nil {
		return domain.TurnDeclaration{}, false
	}
	return domain.TurnOf(x.Outcome)
}

// Desired returns the managed labels and the workflow state a Work's durable
// state projects. Labels: the claimed label while the Work owns the issue
// and at most one status label, absent while an attempt runs (the status
// comes off while a turn runs). State: the declared status of the latest
// finished attempt (done for completed Work without one, and help for Work
// that failed or stopped for good),
// "claimed" before any, kept while a turn runs; cancelled Work leaves the
// workflow status alone. latest is nil while the newest attempt is live;
// last is the newest declared status whether or not an attempt is live.
// It assumes the issue is open and not yet settled.
func (p *Projector) Desired(w domain.Work, latest *domain.Execution, last string) (labels []string, state string) {
	return p.desired(projected{work: w, latest: latest, last: last}, false)
}

// desired drops the claimed label from a completed Work's issue once that is
// settled, closed or left open: nothing hears the issue any more, so the label
// would promise an agent who isn't there. The Work still owns the issue's
// generation, so admission never claims it again; a reopening starts a new
// one, which is admitted with or without the label. Until then the label keeps
// another Open Conduit from claiming an issue that is about to close.
func (p *Projector) desired(item projected, settled bool) (labels []string, state string) {
	l, w, last := p.o.Settings.Labels, item.work, item.last
	if !settled || w.State != domain.WorkCompleted {
		labels = append(labels, l.Claimed)
	}
	switch w.State {
	case domain.WorkCancelled:
		return labels, ""
	case domain.WorkRunning:
		if last == "" {
			last = "claimed"
		}
		return labels, last
	}
	status := ""
	if d, ok := p.declaration(item.latest); ok {
		status = d.Status
	}
	if status == "" {
		switch {
		case w.State == domain.WorkCompleted:
			status = "done"
		case w.State == domain.WorkFailed, item.stopped:
			status = "help"
		}
	}
	if label := l.Status(status); label != "" {
		labels = append(labels, label)
	}
	state = status
	if state == "" {
		state = last
	}
	if state == "" {
		state = "claimed"
	}
	return labels, state
}

// worksCursor keys the projection's change cursor, the since of its next
// read of Work (storage.LiveOrChanged), and watchPrefix the completed Work
// whose issue wasn't settled when last projected, which every pass reads
// until it is, whatever the cursor. finishedKey keys the time from which Work
// that leaves its issue open gets a notice.
const (
	worksCursor = "works/cursor"
	watchPrefix = "watch/"
	finishedKey = "finished/since"
)

type changeCursor struct {
	Since time.Time `json:"since"`
}

// pass is what one projection pass read: the issues to project, the Work
// it read for them, and the cursor it read them from. commented and comments
// are commentsSince's; finishing is the first pass that could leave a
// FinishedNotice, with notices whether this one can.
type pass struct {
	items     []projected
	works     []domain.Work
	since     time.Time
	commented time.Time
	comments  bool
	finishing time.Time
	notices   bool
}

// snapshot reads the Work of the projector's scope that is live, changed
// since its cursor or watched, not every Work ever made: finished Work is
// projected once it settles, and the cursor passes it then
// (saveWorksCursor). Work the entry left behind when it moved here is read
// with it.
func (p *Projector) snapshot(ctx context.Context) (pass, error) {
	var out pass
	err := p.transact(ctx, func(tx storage.Tx) error {
		out = pass{}
		var cur changeCursor
		if _, err := p.get(tx, worksCursor, &cur); err != nil {
			return err
		}
		commented, comments, err := p.commentsSince(tx)
		if err != nil {
			return err
		}
		out.commented, out.comments = commented, comments
		if out.notices = !p.o.Settings.Projection.DryRun; out.notices {
			if out.finishing, err = p.firstPass(tx, finishedKey); err != nil {
				return err
			}
		}
		works, err := storage.LiveOrChanged(tx, storage.WorkQuery{ScopeID: domain.ID(p.o.Settings.Scope)}, cur.Since)
		if err != nil {
			return err
		}
		out.since = cur.Since
		read := map[domain.ID]bool{}
		for _, w := range works {
			read[w.ID] = true
		}
		watched, err := tx.List(p.ns, watchPrefix)
		if err != nil {
			return err
		}
		for _, row := range watched {
			id := domain.ID(strings.TrimPrefix(row.Key, watchPrefix))
			if read[id] {
				continue
			}
			w, err := tx.Work(id)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			works = append(works, w)
		}
		ended, err := storage.EndedByMove(tx, p.o.Settings.Namespace, cur.Since)
		if err != nil {
			return err
		}
		moved := map[domain.ID]bool{}
		for _, w := range ended {
			moved[w.ID] = true
			if string(w.ScopeID) != p.o.Settings.Scope {
				works = append(works, w)
			}
		}
		out.works = works
		byIssue := map[string]projected{}
		for _, w := range works {
			if string(w.ScopeID) != p.o.Settings.Scope && !moved[w.ID] {
				continue
			}
			issue := ""
			for _, k := range w.CorrelationKeys {
				if k.Source != p.o.Settings.Namespace {
					continue
				}
				if key, _, ok := ParseIssueKey(k.ExternalID); ok {
					issue = key
					break
				}
			}
			if issue == "" {
				if item, ok, err := p.handedOn(tx, w); err != nil {
					return err
				} else if ok {
					out.items = append(out.items, item)
				}
				continue
			}
			xs, err := tx.ListExecutions(w.ID)
			if err != nil {
				return err
			}
			sort.Slice(xs, func(i, j int) bool { return xs[i].Attempt < xs[j].Attempt })
			item := projected{work: w, issue: issue, moved: moved[w.ID]}
			for i := range xs {
				x := xs[i]
				if x.Outcome != nil {
					item.latest = &x
				}
				if d, ok := p.declaration(&x); ok {
					if d.Status != "" {
						item.last = d.Status
					}
					if strings.TrimSpace(d.Comment) != "" {
						item.intents = append(item.intents, Intent{ID: "outcome/" + string(x.ID), Work: w.ID, Issue: issue, Body: d.Comment})
					}
				}
			}
			if n := len(xs); n > 0 && (xs[n-1].State == domain.ExecutionPending || xs[n-1].State == domain.ExecutionRunning) {
				// The newest attempt is live: project no stale status label.
				item.latest = nil
			}
			if item.moved {
				item.intents = append(item.intents, Intent{ID: "moved/" + string(w.ID), Work: w.ID, Issue: issue, Body: MovedNotice})
			} else if item.failure, err = p.failureInTx(tx, w, xs, commented, comments); err != nil {
				return err
			} else {
				item.mayWait = mayWait(w, xs) || p.mayBeOver(w)
			}
			prev, ok := byIssue[issue]
			switch {
			case !ok:
				byIssue[issue] = item
			case supersedes(w, prev.work):
				item.intents = append(prev.intents, item.intents...)
				byIssue[issue] = item
			default:
				prev.intents = append(prev.intents, item.intents...)
				byIssue[issue] = prev
			}
		}
		keys := make([]string, 0, len(byIssue))
		for k := range byIssue {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			out.items = append(out.items, byIssue[k])
		}
		return nil
	})
	return out, err
}

// supersedes says whether w, rather than prev, is the Work an issue
// projects: live Work over finished, else the later created.
func supersedes(w, prev domain.Work) bool {
	return prev.State.Terminal() && !w.State.Terminal() ||
		prev.State.Terminal() == w.State.Terminal() && w.CreatedAt.After(prev.CreatedAt)
}

// saveWorksCursor moves the change cursor past the finished Work the pass
// settled (storage.NextChangeCursor).
func (p *Projector) saveWorksCursor(ctx context.Context, read pass, unsettled map[domain.ID]bool) error {
	next := storage.NextChangeCursor(read.since, time.Time{}, read.works, func(w domain.Work) bool { return unsettled[w.ID] })
	if next.Equal(read.since) {
		return nil
	}
	return p.transact(ctx, func(tx storage.Tx) error { return p.put(tx, worksCursor, changeCursor{Since: next}) })
}

// watch keeps w on the watch list while it is completed and its issue isn't
// settled, and takes it off otherwise, writing only when that changes.
func (p *Projector) watch(tx storage.Tx, w domain.Work, settled bool) error {
	key := watchPrefix + string(w.ID)
	_, err := tx.Get(p.ns, key)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	switch want, has := w.State == domain.WorkCompleted && !settled, err == nil; {
	case want && !has:
		return tx.Put(p.ns, key, []byte("{}"))
	case !want && has:
		return tx.Delete(p.ns, key)
	}
	return nil
}

func projectionDigest(labels []string, state string) string {
	sorted := append([]string(nil), labels...)
	sort.Strings(sorted)
	return digest(append(sorted, "state="+state)...)
}

// converge applies one issue's managed labels and workflow status against
// what the tracker shows. st is the record the last pass left under key, and
// next is the one to replace it, all but when it was verified. A deleted issue
// counts as closed: there is nothing left to project. moved is whether a
// transition was made.
func (p *Projector) converge(ctx context.Context, key string, item projected, st projectionState) (next projectionState, moved bool, err error) {
	next = projectionState{Work: item.work.ID, Moved: st.Moved, There: st.There, Reopened: st.Reopened, Reopening: st.Reopening}
	issue, err := p.o.Service.Issue(ctx, item.issue)
	if errors.Is(err, ErrNotFound) {
		next.Applied, next.Closed = projectionDigest(p.project(item, true)), true
		return next, false, nil
	}
	if err != nil {
		return next, false, err
	}
	next.Closed = !issue.Open
	if next.Reopening != nil {
		h, err := p.o.Service.History(ctx, item.issue)
		if err != nil {
			return next, false, err
		}
		next.settle(issue, h.Reopens, p.o.Now().UTC())
	}
	if next.Moved != nil && !sameStatus(next.Moved.Status, issue.Status) {
		next.Moved = nil
	}
	if next.There != nil && !sameStatus(next.There.Status, issue.Status) {
		next.There = nil
	}
	own := next.Moved != nil && next.Moved.Work == item.work.ID
	_, state := p.project(item, next.Closed)
	target := p.o.Settings.Transitions[state]
	arrived := target == "" || sameStatus(issue.Status, target) || own && next.Moved.Target == target ||
		next.There != nil && next.There.Target == target
	if own && arrived && !item.work.State.Terminal() {
		kept := *next.Moved
		kept.State = state
		next.Moved = &kept
	}
	next.LeftOpen = item.work.State == domain.WorkCompleted && !next.Closed && arrived
	desired, _ := p.project(item, next.settled())
	next.Applied = projectionDigest(desired, state)
	l := p.o.Settings.Labels
	managed := append([]string{l.Claimed}, l.Statuses()...)
	var add, remove []string
	for _, m := range managed {
		want, present := has(desired, m), has(issue.Labels, m)
		switch {
		case want && !present:
			add = append(add, m)
		case !want && present:
			remove = append(remove, m)
		}
	}
	if p.o.Settings.Projection.DryRun {
		return next, false, nil
	}
	if len(add) > 0 || len(remove) > 0 {
		if err := p.o.Service.EditLabels(ctx, item.issue, add, remove); err != nil {
			return next, false, err
		}
	}
	if arrived {
		return next, false, nil
	}
	if next.Closed && (!own || item.work.State.Terminal() || item.stopped) {
		// An issue someone else closed stays as they left it, whatever its
		// agent says while it takes that in: moving it would reopen it, which
		// also starts new Work on it. One the projector closed itself is moved
		// on only while its Work is still going.
		return next, false, nil
	}
	var after time.Time
	if next.Closed {
		h, err := p.o.Service.History(ctx, item.issue)
		if err != nil {
			return next, false, err
		}
		for _, r := range h.Reopens {
			if r.At.After(after) {
				after = r.At.UTC()
			}
		}
	}
	before := st
	err = p.o.Service.Transition(ctx, item.issue, target, func(status string) error {
		if sameStatus(status, issue.Status) {
			return ErrThere
		}
		moved = true
		if next.Closed {
			next.Reopening = &reopening{After: after, Status: status, From: next.Moved, Made: p.o.Now().UTC()}
		}
		next.Moved = &move{Work: item.work.ID, Status: status, Target: target, State: state}
		st.Moved, st.Reopened, st.Reopening = next.Moved, next.Reopened, next.Reopening
		return p.transact(ctx, func(tx storage.Tx) error { return p.put(tx, key, st) })
	})
	if errors.Is(err, ErrThere) {
		// The labels above, and whether the issue is settled, were worked out
		// for one still to be moved.
		st.There = &there{Target: target, Status: issue.Status}
		return p.converge(ctx, key, item, st)
	}
	if err != nil {
		// A move the service turned down is tried again, but until someone
		// changes the workflow or the entry the issue stays open.
		next.LeftOpen = item.work.State == domain.WorkCompleted && !next.Closed && Refused(err)
		if moved && !next.Closed && (Refused(err) || Unsent(err)) {
			// It wasn't made, so whoever closes the issue before one is did so
			// themselves. Of one that would have reopened the issue, settle
			// finds that out.
			if e := p.transact(ctx, func(tx storage.Tx) error { return p.put(tx, key, before) }); e != nil {
				return next, false, e
			}
		}
		return next, false, err
	}
	if next.Reopening != nil {
		made := *next.Reopening
		made.From = nil
		next.Reopening = &made
	}
	return next, moved, nil
}

// Converge runs one bounded projection pass: labels and workflow statuses,
// then comment intents. Rate limits and credential failures stop the pass;
// other per-item failures are reported as safe codes and retried next pass.
func (p *Projector) Converge(ctx context.Context, limit int) (ProjectionResult, error) {
	var res ProjectionResult
	if p.o.Settings.Projection.Disabled {
		return res, nil
	}
	if limit <= 0 {
		limit = 50
	}
	read, err := p.snapshot(ctx)
	if err != nil {
		return res, err
	}
	items := read.items
	// unsettled is the Work whose labels or outcome comments this pass
	// left to a later one; the change cursor stays before it.
	unsettled := map[domain.ID]bool{}
	fail := func(stage string, err error) error {
		code := ErrorCode(err)
		res.Codes = append(res.Codes, stage+":"+code)
		if code == "rate_limited" || code == "credential" {
			return err
		}
		return nil
	}
	p.settleFailures(ctx, items, &res, unsettled)
	p.settleWaits(ctx, items, read, &res, unsettled)
	budget := limit
	for i, item := range items {
		if item.handedOn {
			continue
		}
		if budget <= 0 {
			unsettled[item.work.ID] = true
			continue
		}
		key := projectionKey(item.issue)
		var st projectionState
		superseded := false
		if err := p.transact(ctx, func(tx storage.Tx) error {
			st, superseded = projectionState{}, false
			if _, e := p.get(tx, key, &st); e != nil {
				return e
			}
			if item.work.State.Terminal() && st.Work != "" && st.Work != item.work.ID {
				// The pass reads finished Work only once it changes, so
				// the Work the issue last projected may be one it didn't
				// read; when that one still wins, the projection stands.
				last, e := tx.Work(st.Work)
				if errors.Is(e, storage.ErrNotFound) {
					e = nil
				} else if e == nil {
					superseded = supersedes(last, item.work)
				}
				if e != nil || superseded {
					return e
				}
			}
			if !item.work.State.Terminal() || st.Work != item.work.ID || p.o.Settings.Projection.DryRun {
				return nil
			}
			return p.watch(tx, item.work, st.settled())
		}); err != nil {
			return res, err
		}
		if superseded || item.leave && st.Work == item.work.ID {
			continue
		}
		if st.Work == item.work.ID && st.LeftOpen {
			// Said when the issue was settled, unless that pass couldn't.
			items[i].intents = item.finished(read)
		}
		want := projectionDigest(p.project(item, st.Work == item.work.ID && st.settled()))
		// Terminal Work is settled, except a completed Work whose issue the
		// projector may yet move: it drops the claimed label once that is
		// done, so it stays on the watch list until then.
		watch := !item.work.State.Terminal() || item.work.State == domain.WorkCompleted && !st.settled()
		verifyDue := watch && p.o.Now().Sub(st.VerifiedAt) >= p.o.Settings.VerifyInterval
		if st.Applied == want && st.Work == item.work.ID && !verifyDue && st.Reopening == nil {
			continue
		}
		budget--
		next, moved, err := p.converge(ctx, key, item, st)
		if next.LeftOpen {
			items[i].intents = item.finished(read)
		}
		if err != nil {
			unsettled[item.work.ID] = true
			if res.NoStatus == "" && errors.Is(err, ErrNoStatus) {
				_, state := p.project(item, next.Closed)
				res.NoStatus = fmt.Sprintf("%s can't be moved to %q, which transitions gives for %s: its workflow has no status of that name, or no way there from the status it is in",
					item.issue, p.o.Settings.Transitions[state], state)
			}
			if stop := fail("labels", err); stop != nil {
				return res, stop
			}
			continue
		}
		if p.o.Settings.Projection.DryRun {
			continue
		}
		res.Labeled++
		if moved {
			res.Transitioned++
		}
		if next.Reopening != nil {
			unsettled[item.work.ID] = true
		}
		next.VerifiedAt = p.o.Now().UTC()
		if moved && item.work.State == domain.WorkCompleted {
			// The transition may have closed the issue: read it again on the
			// next pass rather than at verify_seconds.
			next.VerifiedAt = time.Time{}
		}
		if err := p.transact(ctx, func(tx storage.Tx) error {
			if err := p.put(tx, key, next); err != nil {
				return err
			}
			return p.watch(tx, item.work, next.settled())
		}); err != nil {
			return res, err
		}
	}
	intents := 0
	deliver := func(in Intent) error {
		intents++
		state, err := p.Deliver(ctx, in)
		switch {
		case err != nil:
			if state != StateRefused { // the record says whether it is tried again
				unsettled[in.Work] = true
			}
			return fail("comment", err)
		case state == StateRecovered:
			res.Recovered++
		case state == StatePosted:
			res.Posted++
		case state == StateOvertaken:
		default:
			unsettled[in.Work] = true // attempted: its search is not due yet
		}
		return nil
	}
	for _, item := range items {
		for _, in := range item.intents {
			if intents >= limit {
				unsettled[in.Work] = true
				continue
			}
			state, err := p.outbox.State(ctx, in.ID)
			if err != nil {
				return res, err
			}
			if state == StatePosted || state == StateRefused {
				continue // a refused one that is due is finished below
			}
			if stop := deliver(in); stop != nil {
				return res, stop
			}
		}
	}
	if !p.o.Settings.Projection.DryRun {
		if err := p.saveWorksCursor(ctx, read, unsettled); err != nil {
			return res, err
		}
	}
	// Intents whose delivery is unfinished and whose record keeps the body:
	// agent tool calls, and outcome comments refused for lack of access.
	pending, err := p.outbox.Unfinished(ctx)
	if err != nil {
		return res, err
	}
	for _, it := range pending {
		if intents >= limit {
			break
		}
		if stop := deliver(Intent{ID: it.ID, Work: it.Work, Issue: it.Target, Body: it.Body, Durable: it.Durable, Stopped: it.Stopped, Waiting: it.Waiting}); stop != nil {
			return res, stop
		}
	}
	return res, nil
}
