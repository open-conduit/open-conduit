package slack

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// Progress messages (issue #673). With progress enabled, each message a
// person writes in a conversation carries a reaction that says how the run
// that took it in is going, and a run with something to show gets one message
// in its thread that shows it: a Slack plan block with a task per child Work
// it handed to and per approval it waits on, and a Stop button for the people
// the entry lists. A run is what a person's message starts or wakes: it
// begins with that message, takes in those that were waiting with it or reach
// it on the way (issue #1400), and lasts until a later one begins the next.
//
// The reaction suits every message, so it comes first and depends on nothing
// else. The message notifies the thread, so it waits until it says more than
// the reaction does (issue #1380): the run handed work on or waits on
// something, or it has gone on for Settings.ProgressAfter, which starts over
// when an attempt that failed is tried again. A run that ends before then gets
// none, so one that only fails and is retried has its failure reply alone.
//
// Nothing here runs with the run. Each projection pass derives every live
// run's plan from durable state (the Work, its children, its Waits and the
// actions offered on it), so a run parked for hours, or a daemon restarted
// in between, shows the same plan. The message is posted once, as a marked
// intent (Deliver), and then changed in place with chat.update only when
// what it shows changes, at most once a pass. The core and the agent are
// not involved: what a child or a gate means stays its owner's, and the
// plan shows only their state.

// stopAction is the action_id of a progress message's Stop button.
const stopAction = "oc_stop"

// CancelFunc cancels Work of the extension's own kinds (inproc.Host.CancelWork).
type CancelFunc func(ctx context.Context, work domain.ID, expected domain.Revision, reason, key string) (domain.ID, error)

// Reactions the person's message gets: while the run is live, and once it
// has handed back, failed or been stopped.
const (
	reactLive    = "eyes"
	reactDone    = "white_check_mark"
	reactFailed  = "x"
	reactStopped = "octagonal_sign"
)

// Plan task states, as Slack names them.
const (
	taskActive   = "in_progress"
	taskComplete = "complete"
	taskError    = "error"
)

// maxTasks is Slack's limit on a plan's tasks.
const maxTasks = 50

// progressRecord is one person's message and what was last shown for it, so
// a pass changes Slack only when that changes. The record of the message a
// run began with is the run's, and carries its progress message; those of the
// others it took in name it (With) and have only their reaction.
type progressRecord struct {
	Work domain.ID `json:"work"`
	// Run is the person's message Event; Seq its sequence, from which a
	// pass looks for the next one.
	Run domain.ID `json:"run"`
	Seq uint64    `json:"seq"`
	// Queued: no run has taken the message in yet, since the one before it
	// is still going. With is the Run of the run that took it in, "" when
	// this message began one itself.
	Queued bool      `json:"queued,omitempty"`
	With   domain.ID `json:"with,omitempty"`
	// At is when the run began, and Until when the next one did: the child
	// Work made between them is the run's.
	At      time.Time `json:"at"`
	Until   time.Time `json:"until,omitzero"`
	Channel string    `json:"channel"`
	Thread  string    `json:"thread"`
	// Message is the person's message's ts, which carries the reaction.
	Message string `json:"message"`
	Binding string `json:"binding,omitempty"`
	// Digest is of the blocks last shown; Reaction the reaction last set.
	Digest   string `json:"digest,omitempty"`
	Reaction string `json:"reaction,omitempty"`
	// Steps are what the run has waited on (an approval, a question, a
	// Wait that says what it is for), in the order first seen; one no
	// longer there is done.
	Steps []progressStep `json:"steps,omitempty"`
	// Ended: a later message began the next run, so this one shows its
	// last state. Done: it shows its last state and the reaction matches,
	// so no pass reads it again.
	Ended bool `json:"ended,omitempty"`
	Done  bool `json:"done,omitempty"`
	// Shown: the run has been live in a pass, so its reaction follows it.
	// Whether it has a progress message is that message's intent to say.
	Shown bool `json:"shown,omitempty"`
	// Since is when the run last went live: when it began, or the pass that
	// saw it go on after it had handed back or failed. While it waits for the
	// retry of an attempt that failed, it is when that retry is due, so each
	// attempt has ProgressAfter to itself. Zero while it is neither live nor
	// stalled (runPlan).
	Since time.Time `json:"since,omitzero"`
	// Failed: the run last showed as failed, which stays its last state
	// once a later message begins the next one.
	Failed bool `json:"failed,omitempty"`
	// Heard are the children whose failure for good the run's agent has been
	// told of and taken in (domain.TypeChildFailed). What it did about that is
	// how the run goes on, so those hand-offs no longer say how it stands. It
	// stays as it was once a later message begins the next run.
	Heard []domain.ID `json:"heard,omitempty"`
	// Gone: the progress message was deleted in Slack, so it is not updated
	// again. MessageGone: the person's message was, so it gets no reaction.
	Gone        bool `json:"gone,omitempty"`
	MessageGone bool `json:"message_gone,omitempty"`
	// Refused is the last time Slack refused a change to the progress
	// message. Its post's refusal is on the post's own record (an earlier
	// version kept it here).
	Refused *slackRefusal `json:"refused,omitempty"`
	Erased  bool          `json:"erased,omitempty"` // as intentRecord's
}

type progressStep struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Open  bool   `json:"open"`
}

func (r progressRecord) hasStep(id string) bool {
	return slices.ContainsFunc(r.Steps, func(s progressStep) bool { return s.ID == id })
}

func progressKey(work, run domain.ID) string {
	return "progress/" + digest(string(work), string(run))[:40]
}

// progressIntent is the intent ID of a run's progress message.
func progressIntent(work, run domain.ID) string {
	return "progress/" + string(work) + "/" + string(run)
}

// progressText is the progress message's text when posted: its
// notification, which a later update replaces with the plan's title.
const progressText = "Working on it"

// runView is what a pass reads for one record.
type runView struct {
	rec progressRecord
	// stored is rec as it was read; the zero record when it is new.
	stored progressRecord
	work   domain.Work
	// run is the live run that took this message in, or that it is queued
	// behind; nil for a message that began a run, or whose run is over.
	run      *runView
	children []domain.Work
	// askers are each child's subtree (child_requests), and requests what
	// they hold now, read by syncReaction.
	askers   map[domain.ID][]asker
	requests map[domain.ID][]childRequest
	// answered are the children that have reported back and aren't working,
	// though their Work is still open. failures are the open children whose
	// latest attempt failed: syncReaction adds each to down when that stands
	// (Projector.childDown), and to answered too when it had reported or the
	// run's agent has heard of the failure (rec.Heard).
	answered, down map[domain.ID]bool
	failures       []childFailure
	// failure is the Work's latest attempt when it failed; failed, set by
	// syncReaction, that it isn't tried again soon (Projector.stands).
	failure *failedRun
	failed  bool
	// held, set by syncReaction, is the hold the Work waits out, for a usage
	// limit, for capacity or for an outage (Projector.held).
	held *inproc.HoldStatus
	// idle: the Work is ready, but with nothing to start on: its latest
	// attempt handed back and has read everything.
	idle bool
	// asked: the Work's latest turn declared that it asks something of a
	// person (domain.TurnDeclaration.Asks). Its status is never read, nor its
	// reply's words, nor that it waits for the thread's next message, which an
	// agent with nothing to ask does too.
	asked bool
	// unseen: progress was on when the message was written, so it is shown
	// how its run went even when that was over before any pass saw it live.
	unseen bool
	// show is what the run shows now, set by syncReaction; nil when it
	// shows nothing.
	show *runPlan
}

// childFailure is a child's latest attempt, which failed, and whether the
// child had reported back.
type childFailure struct {
	*failedRun
	reported bool
}

// personMessage is a message a person wrote in a conversation's thread.
type personMessage struct {
	event domain.ID
	seq   uint64
	at    time.Time
	ts    string
}

// conversation is what a pass reads of one conversation's messages.
type conversation struct {
	work            domain.Work
	channel, thread string
	// recs are the records not yet done, and wrote the messages with none,
	// each oldest first.
	recs  []progressRecord
	wrote []personMessage
	// unread is the input no attempt has read, oldest first, nil when it
	// wasn't asked for (unsettled) or the host can't say.
	unread []domain.ID
	// reported has each child that had reported back and wasn't running when
	// the messages were read, with what it has yet to read, as unread is.
	reported map[domain.ID][]domain.ID
	// failures has, by child, the latest news c was given that it failed for
	// good.
	failures map[domain.ID]domain.AcceptedEvent
}

// undecided reports whether c has a message whose run isn't known yet.
func (c conversation) undecided() bool {
	return len(c.wrote) > 0 || slices.ContainsFunc(c.recs, func(r progressRecord) bool { return r.Queued })
}

// unsettled reports whether what c shows depends on what is unread: the run
// of a message, whether ready Work is about to start, or whether its agent has
// heard that a hand-off failed.
func (c conversation) unsettled() bool {
	return c.undecided() || c.work.State == domain.WorkReady || len(c.failures) > 0
}

// heard are those of kids whose failure c's agent has taken in: it was routed
// to c, and isn't waiting for a turn to read it.
func (c conversation) heard(kids []domain.Work) (out []domain.ID) {
	for _, k := range kids {
		if a, ok := c.failures[k.ID]; ok && a.Routed && !slices.Contains(c.unread, a.Event.ID) {
			out = append(out, k.ID)
		}
	}
	return out
}

// progressRuns reads every message a pass follows: those of each
// conversation that is not finished, or finished lately (changed), whose
// record is not yet done, with the run each is in, and records them. Finished
// Work is found again by its records alone once the change cursor passes it,
// so the cursor waits for this (converge): on an error it stays, and it stays
// before the Work in left, whose messages couldn't be recorded.
func (p *Projector) progressRuns(ctx context.Context, changed []domain.Work) (runs []*runView, left []domain.ID, err error) {
	if !p.Settings().Progress {
		return nil, nil, p.progressOff(ctx)
	}
	since, convs, err := p.conversations(ctx, changed)
	if err != nil {
		return nil, nil, err
	}
	// What is unread is asked for after the messages are read and before
	// the Work's state is, so a message the runtime takes in meanwhile is
	// seen with the turn that took it.
	var asked []conversation
	for _, c := range convs {
		if err = p.readUnread(ctx, &c); ctx.Err() != nil {
			return nil, nil, ctx.Err()
		} else if err != nil {
			p.hostRefused("pending", err)
			left = append(left, c.work.ID) // until the host answers
			continue
		}
		asked = append(asked, c)
	}
	err = p.transact(ctx, func(tx storage.Tx) error {
		runs = nil
		f := newFamily(tx)
		for _, c := range asked {
			w, turns := c.work, map[domain.ID]turnStart{}
			if c.unsettled() {
				if w, err = tx.Work(w.ID); err != nil {
					return err
				}
			}
			f.works[w.ID] = w
			xs, err := tx.ListExecutions(w.ID)
			if err != nil {
				return err
			}
			sort.Slice(xs, func(i, j int) bool { return xs[i].Attempt < xs[j].Attempt })
			if c.undecided() {
				waits, err := tx.ListWaits(w.ID)
				if err != nil {
					return err
				}
				turns = turnStarts(xs, waits)
			}
			kids, err := f.children(w.ID)
			if err != nil {
				return err
			}
			kids = slices.Clone(kids)
			sort.Slice(kids, func(i, j int) bool { return kids[i].CreatedAt.Before(kids[j].CreatedAt) })
			var last domain.Execution
			if len(xs) > 0 {
				last = xs[len(xs)-1]
			}
			turn, _ := domain.TurnOf(last.Outcome)
			c.work = w
			for _, v := range c.runs(turns, latestFailed(w, xs), last.ExecutorBinding, p.o.Now().UTC(), since) {
				// All or none: a pass reads only what was written after the
				// newest record, so none may be saved without those before.
				if !reflect.DeepEqual(v.rec, v.stored) {
					if err := p.put(tx, progressKey(v.rec.Work, v.rec.Run), v.rec); err != nil {
						return err
					}
					v.stored = v.rec
				}
				if v.idle, v.asked = handedBack(w, last, c.unread), turn.Asked() != ""; v.run == nil {
					v.children = runChildren(kids, v.rec)
					if !v.rec.Ended {
						v.rec.Heard = c.heard(v.children)
					}
					if err := v.hear(tx, c.reported); err != nil {
						return err
					}
					if v.askers, err = p.askersOf(tx, v.children, f); err != nil {
						return err
					}
				}
				runs = append(runs, v)
			}
		}
		return nil
	})
	return runs, left, err
}

// conversations reads the conversations a pass follows with their messages,
// and the sequence progress has been on since.
func (p *Projector) conversations(ctx context.Context, changed []domain.Work) (since uint64, out []conversation, err error) {
	err = p.transact(ctx, func(tx storage.Tx) error {
		out = nil
		var err error
		if since, err = p.progressSince(tx); err != nil {
			return err
		}
		rows, err := tx.List(p.ns, "progress/")
		if err != nil {
			return err
		}
		pending, read := map[domain.ID][]progressRecord{}, map[domain.ID]uint64{}
		for _, row := range rows {
			var rec progressRecord
			if json.Unmarshal(row.Value, &rec) != nil {
				continue
			}
			read[rec.Work] = max(read[rec.Work], rec.Seq)
			if !rec.Done {
				pending[rec.Work] = append(pending[rec.Work], rec)
			}
		}
		works, err := tx.QueryWorks(storage.WorkQuery{ScopeID: domain.ID(p.Settings().Scope), Kind: WorkKind, States: storage.LiveWorkStates})
		if err != nil {
			return err
		}
		seen := map[domain.ID]bool{}
		for _, w := range works {
			seen[w.ID] = true
		}
		// And those finished: lately, or with a record not yet done.
		for _, w := range changed {
			if w.State.Terminal() && !seen[w.ID] {
				seen[w.ID] = true
				works = append(works, w)
			}
		}
		for id := range pending {
			if seen[id] {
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
		sort.Slice(works, func(i, j int) bool { return works[i].ID < works[j].ID })
		for _, w := range works {
			if string(w.ScopeID) != p.Settings().Scope || w.Kind != WorkKind {
				continue
			}
			c := conversation{work: w, recs: pending[w.ID]}
			var ok bool
			if c.channel, c.thread, ok = p.Thread(w); !ok || !p.Settings().Reaches(c.channel) {
				continue
			}
			sort.Slice(c.recs, func(i, j int) bool { return c.recs[i].Seq < c.recs[j].Seq })
			after := read[w.ID]
			if w.State.Terminal() && len(c.recs) == 0 {
				after = max(after, since) // over before progress was on
			}
			if c.wrote, err = p.messagesSince(tx, w, c.channel, c.thread, after); err != nil {
				return err
			}
			if len(c.recs)+len(c.wrote) == 0 {
				continue
			}
			if c.failures, err = c.failureNews(tx); err != nil {
				return err
			}
			if c.reported, err = c.reports(tx); err != nil {
				return err
			}
			out = append(out, c)
		}
		return nil
	})
	return since, out, err
}

// reports are the children that have reported back to c since its oldest
// message here (domain.TypeChildReported) and aren't running. A report still
// to be routed hasn't reached c, so c still waits for that child.
func (c conversation) reports(tx storage.Tx) (map[domain.ID][]domain.ID, error) {
	latest, err := c.childNews(tx, domain.TypeChildReported)
	if err != nil {
		return nil, err
	}
	out := map[domain.ID][]domain.ID{}
	for id, a := range latest {
		if !a.Routed {
			continue
		}
		k, err := tx.Work(id)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if k.State == domain.WorkReady || k.State == domain.WorkWaiting {
			out[id] = nil
		}
	}
	return out, nil
}

// failureNews is the news c was given, since its oldest message here, that a
// child failed for good and that nothing will try it again by itself.
func (c conversation) failureNews(tx storage.Tx) (map[domain.ID]domain.AcceptedEvent, error) {
	return c.childNews(tx, domain.TypeChildFailed)
}

// childNews is each child's latest Event of a type of domain.IsChildNews given
// to c since its oldest message here, routed or not.
func (c conversation) childNews(tx storage.Tx, typ string) (map[domain.ID]domain.AcceptedEvent, error) {
	if !slices.Contains(c.work.CorrelationKeys, domain.LineageKey(c.work.ID)) {
		return nil, nil // it has handed nothing on
	}
	q := storage.EventQuery{WorkID: c.work.ID, Type: typ}
	if len(c.recs) > 0 {
		q.After = c.recs[0].Seq
	} else {
		q.After = c.wrote[0].seq
	}
	events, err := tx.QueryEvents(q)
	if err != nil {
		return nil, err
	}
	latest := map[domain.ID]domain.AcceptedEvent{}
	for _, a := range events {
		var child struct {
			Work domain.ID `json:"work"`
		}
		if a.Event.Source == domain.LineageSource && json.Unmarshal(a.Event.Data.Data, &child) == nil {
			latest[child.Work] = a
		}
	}
	return latest, nil
}

// progressOnKey keys the sequence progress was turned on at.
const progressOnKey = "progress-on"

type progressOn struct {
	Seq uint64 `json:"seq"`
}

// progressSince is the latest sequence when progress was turned on: the
// first pass with it on records it. A run over by then is left alone.
func (p *Projector) progressSince(tx storage.Tx) (uint64, error) {
	var on progressOn
	if ok, err := p.get(tx, progressOnKey, &on); err != nil || ok {
		return on.Seq, err
	}
	seq, err := tx.LatestSequence()
	if err != nil {
		return 0, err
	}
	return seq, p.put(tx, progressOnKey, progressOn{Seq: seq})
}

// progressOff forgets when progress was turned on, once a projector, so
// turning it on again leaves alone what was written while it was off.
func (p *Projector) progressOff(ctx context.Context) error {
	if p.offNoted {
		return nil
	}
	err := p.transact(ctx, func(tx storage.Tx) error {
		if ok, err := p.get(tx, progressOnKey, &progressOn{}); err != nil || !ok {
			return err
		}
		return tx.Delete(p.ns, progressOnKey)
	})
	p.offNoted = err == nil
	return err
}

// unread is work's queued input that no attempt has read, oldest first, nil
// when the host can't say: every message is then taken as read by the run
// going on. An Event not routed yet is left out, since it may be no input at
// all (a press of a feedback button, a refusal).
func (p *Projector) unread(ctx context.Context, work domain.ID) ([]domain.ID, error) {
	if p.o.Pending == nil {
		return nil, nil
	}
	pending, err := p.o.Pending(ctx, work)
	if errors.Is(err, storage.ErrNotFound) || protocol.ErrorCode(err) == protocol.CodeUnsupported {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := []domain.ID{}
	for _, in := range pending {
		if !in.Unrouted {
			out = append(out, in.EventID)
		}
	}
	return out, nil
}

// readUnread asks what c has yet to read, when what it shows depends on it, and
// what each child that has reported back has.
func (p *Projector) readUnread(ctx context.Context, c *conversation) (err error) {
	if c.unsettled() {
		if c.unread, err = p.unread(ctx, c.work.ID); err != nil {
			return err
		}
	}
	for id := range c.reported {
		if c.reported[id], err = p.unread(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// handedBack reports whether w is ready but with nothing to start on: its
// latest attempt handed back and nothing is unread (nil is not known).
func handedBack(w domain.Work, last domain.Execution, unread []domain.ID) bool {
	return w.State == domain.WorkReady && unread != nil && len(unread) == 0 &&
		(last.State == domain.ExecutionHandoff || last.State == domain.ExecutionCompleted)
}

// hear notes which of v's open children have reported back and aren't working
// now, since each waits for something or has handed back, and which failed. Of
// a run that has ended, only a child that failed with nothing reported, or whose
// failure its agent heard of, still matters: that is how its hand-off ended.
func (v *runView) hear(tx storage.Tx, reported map[domain.ID][]domain.ID) error {
	v.answered, v.down = map[domain.ID]bool{}, map[domain.ID]bool{}
	for _, k := range v.children {
		unread, ok := reported[k.ID]
		if k.State.Terminal() || ok && v.rec.Ended && !slices.Contains(v.rec.Heard, k.ID) {
			continue
		}
		last, err := latestAttempt(tx, k.ID)
		if err != nil {
			return err
		}
		if ok && (k.State == domain.WorkWaiting || handedBack(k, last, unread)) {
			v.answered[k.ID] = true
		} else if f := latestFailed(k, []domain.Execution{last}); f != nil {
			v.failures = append(v.failures, childFailure{f, ok})
		}
	}
	return nil
}

// childDown reports whether a child's failure stands, so nothing more comes
// of it until somebody steps in. One the runtime holds, and carries on with by
// itself, is only waiting.
func (p *Projector) childDown(ctx context.Context, f childFailure) (bool, error) {
	stands, err := p.stands(ctx, f.failedRun)
	if err != nil || !stands {
		return false, err
	}
	hold, err := p.held(ctx, f.work)
	return err == nil && (hold == nil || overBudget(*hold)), err
}

// turnStart is when an Event began a turn, and whether the attempt before
// that turn failed.
type turnStart struct {
	at     time.Time
	failed bool
}

// turnStarts are the Events that each began a turn: started an attempt of
// xs (oldest first), or woke one of waits.
func turnStarts(xs []domain.Execution, waits []domain.Wait) map[domain.ID]turnStart {
	out := map[domain.ID]turnStart{}
	for i, x := range xs {
		if _, ok := out[x.TriggerID]; !ok {
			out[x.TriggerID] = turnStart{at: x.CreatedAt, failed: i > 0 && xs[i-1].State == domain.ExecutionFailed}
		}
	}
	for _, wt := range waits {
		if wt.State == domain.WaitWoken {
			out[wt.WakeEventID] = turnStart{at: wt.UpdatedAt}
		}
	}
	return out
}

// runs puts each of c's messages in the run that took it in, oldest first,
// so a run comes before the others in it. The runtime gives a turn every
// message waiting when it starts, and names the one that started it: that
// one begins a run and the rest are in it, as is one an executor takes in
// mid-turn. A message is queued while the run before it goes on without it.
// A run already over at sequence since, when progress was turned on, is left
// out unless it is the latest.
func (c conversation) runs(turns map[domain.ID]turnStart, failure *failedRun, binding string, now time.Time, since uint64) []*runView {
	var all []*runView
	for _, r := range c.recs {
		all = append(all, &runView{rec: r, stored: r})
	}
	for _, m := range c.wrote {
		all = append(all, &runView{rec: progressRecord{Work: c.work.ID, Run: m.event, Seq: m.seq, Queued: true, At: m.at, Channel: c.channel, Thread: c.thread, Message: m.ts}})
	}
	var run *runView // the latest run
	end := func(at time.Time, failed bool) {
		for _, v := range all {
			if run != nil && (v == run || v.rec.With == run.rec.Run) && !v.rec.Ended {
				v.rec.Ended, v.rec.Until, v.rec.Failed, v.run = true, at, run.rec.Failed || failed, nil
			}
		}
	}
	for _, v := range all {
		v.work, v.failure, v.unseen = c.work, failure, v.rec.Seq > since
		rec := &v.rec
		if rec.Ended {
			continue
		}
		if !rec.Queued {
			if rec.With == "" {
				end(rec.At, false)
				run = v
			} else if run != nil && run.rec.Run == rec.With {
				v.run = run
			}
			continue
		}
		turn, began := turns[rec.Run]
		// The run before it is over: it had handed back or failed when last
		// shown, or its turn ended and this message is what starts the next.
		// With older input waiting, that starts the next turn and the run
		// goes on: a turn that met a usage limit, or failed before it read
		// what it was given, has that put back, though its attempt reads as
		// failed.
		over := run == nil || run.rec.Since.IsZero()
		next := !over && c.work.State == domain.WorkReady && len(c.unread) > 0 && c.unread[0] == rec.Run
		switch {
		case began || over || next:
			at := rec.At
			if run != nil && began && turn.at.After(at) {
				at = turn.at
			} else if run != nil && !began && v.stored.Queued {
				at = now
			}
			end(at, !over && (began && turn.failed || !began && failure != nil))
			rec.Queued, rec.At, rec.Since, rec.Binding = false, at, at, binding
			run = v
		case slices.Contains(c.unread, rec.Run) && !slices.Contains(c.unread, run.rec.Run):
			v.run = run
		default:
			rec.Queued, rec.With, v.run = false, run.rec.Run, run
		}
	}
	return slices.DeleteFunc(all, func(v *runView) bool {
		if c.work.State.Terminal() {
			v.run = nil // each shows how the Work ended
		}
		if v.rec.Ended && v.rec.Until.IsZero() && run != nil {
			v.rec.Until = run.rec.At // ended by an earlier version
		}
		return v.rec.Ended && v.stored.Run == "" && !v.unseen
	})
}

// askersOf are each of kids' subtrees, when the entry shows child requests.
func (p *Projector) askersOf(tx storage.Tx, kids []domain.Work, f *family) (map[domain.ID][]asker, error) {
	if !p.Settings().ChildRequests || p.o.Requests == nil {
		return nil, nil
	}
	out := map[domain.ID][]asker{}
	for _, k := range kids {
		as, err := p.subtree(tx, k, f)
		if err != nil {
			return nil, err
		}
		out[k.ID] = as
	}
	return out, nil
}

// runChildren are the child Work the run made: made once it began and before
// the next one did.
func runChildren(kids []domain.Work, rec progressRecord) []domain.Work {
	var out []domain.Work
	for _, k := range kids {
		if k.CreatedAt.Before(rec.At) || rec.Ended && !k.CreatedAt.Before(rec.Until) {
			continue
		}
		out = append(out, k)
	}
	return out
}

// messagesSince are the messages people wrote after sequence after that were
// routed to w as input in its own thread, oldest first. An edit or a deletion
// is none, and nor is a message only kept in w's history (predates): no run
// takes it in, so none has anything to show on it.
func (p *Projector) messagesSince(tx storage.Tx, w domain.Work, channel, thread string, after uint64) ([]personMessage, error) {
	var out []personMessage
	for {
		page, err := tx.WorkEvents(w.ID, after, 500)
		if err != nil {
			return nil, err
		}
		for _, a := range page {
			after = a.Sequence
			e := a.Event
			if e.Type != TypeMessageHuman || e.Source != p.Settings().Namespace || !a.Routed || a.RoutedWorkID != w.ID || a.Disposition == extension.DispositionAttach || a.Disposition == extension.DispositionUnmatched || e.Data.Schema != SchemaMessage {
				continue
			}
			var pl MessagePayload
			if json.Unmarshal(e.Data.Data, &pl) != nil || pl.Edited != "" || pl.Deleted || pl.Channel != channel || !tsPattern.MatchString(pl.TS) {
				continue
			}
			if pl.Thread != thread && pl.TS != thread {
				continue
			}
			out = append(out, personMessage{event: e.ID, seq: a.Sequence, at: e.ReceivedAt, ts: pl.TS})
		}
		if len(page) < 500 {
			return out, nil
		}
	}
}

// The states a progress message's title tells apart, by the name an entry's
// progress.titles gives each. Those that failure_replies.reasons has a code for
// too take that code.
const (
	progressStarting      = "starting"
	progressWorking       = "working"
	progressWaiting       = "waiting"
	progressHandOffs      = "waiting_for_hand_offs"
	progressHandOffFailed = "hand_off_failed"
	progressLimit         = reasonUsageLimit
	progressOutage        = extension.ReasonOutage
	progressSecret        = domain.FailureSecret
	progressBudget        = extension.ReasonPersonBudget
	progressCapacity      = "waiting_for_runner"
	progressReply         = "waiting_for_reply"
	progressDone          = "done"
	progressFailed        = "failed"
	progressStopped       = "stopped"
)

// progressTitles is each state's title where the entry gives no words of its
// own. An outage's goes on to say what isn't answering.
var progressTitles = map[string]string{
	progressStarting:      "Starting",
	progressWorking:       "Working",
	progressWaiting:       "Waiting",
	progressHandOffs:      "Waiting for hand-offs",
	progressHandOffFailed: "Hand-off failed",
	progressLimit:         "Waiting for a usage limit to lift",
	progressOutage:        "Waiting: ",
	progressSecret:        "Waiting for a secret to be stored",
	progressBudget:        "On hold: a limit is used up",
	progressCapacity:      "Waiting for a runner",
	progressReply:         "Waiting for your reply",
	progressDone:          "Done",
	progressFailed:        "Failed",
	progressStopped:       "Stopped",
}

// maxProgressTitle bounds the title of a plan or a task, in characters. Slack
// documents no limit.
const maxProgressTitle = 150

// runPlan is what a run's progress message shows now.
type runPlan struct {
	state    string // one of progressTitles
	title    string
	reaction string
	// live: the run is working or waiting on something other than the
	// person, so it shows Stop and the live reaction.
	live bool
	// stalled: all the run waits for is a hand-off that failed. It isn't
	// live, but nor is it over: a retry of the child takes it up again, and
	// its own agent may be on a Wait that a person's message doesn't end. So
	// it keeps Stop, and a message written meanwhile is queued behind it.
	stalled bool
	// detail: the tasks say what the run handed on or waited on, not only
	// how it is going.
	detail bool
	tasks  []map[string]any
}

// plan derives what v's message shows from the run's state, the steps it
// has waited on (rec.Steps, updated by the caller) and its live waits. titles
// are the entry's own words, by state.
func (v runView) plan(waits []domain.Wait, titles map[string]string) runPlan {
	w := v.work
	awaited, failed := v.handOffs(waits)
	lost := map[string]bool{} // the steps for Waits that nothing will end
	if len(awaited) == 0 && len(failed) > 0 {
		waits = slices.DeleteFunc(slices.Clone(waits), func(wt domain.Wait) bool {
			only := onlyOnChildren(wt)
			if only {
				lost[stepID("wait", string(wt.ID))] = true
			}
			return only
		})
	}
	var tasks []map[string]any
	for _, k := range v.children {
		status := taskComplete
		switch {
		case k.State == domain.WorkFailed, k.State == domain.WorkCancelled, failed[k.ID], v.down[k.ID] && slices.Contains(v.rec.Heard, k.ID):
			status = taskError
		case awaited[k.ID]:
			status = taskActive
		}
		title := ""
		if k.Display != nil {
			title = strings.TrimSpace(k.Display.Title)
		}
		if title == "" {
			title = "Hand-off: " + k.Kind
		}
		tasks = append(tasks, planTask("c"+digest(string(k.ID))[:16], title, status))
		// Below the child, the requests it and its own children hold.
		for _, r := range v.requests[k.ID] {
			tasks = append(tasks, r.task())
		}
	}
	openSteps := 0
	for _, s := range v.rec.Steps {
		status := taskComplete
		if s.Open && lost[s.ID] {
			status = taskError
		} else if s.Open {
			status, openSteps = taskActive, openSteps+1
		}
		tasks = append(tasks, planTask("s"+s.ID, s.Title, status))
	}
	pl := runPlan{live: true, reaction: reactLive, detail: len(tasks) > 0}
	switch {
	case v.rec.Ended && v.rec.Failed:
		pl.state, pl.live, pl.reaction = progressFailed, false, reactFailed
	case v.rec.Ended && len(failed) > 0:
		pl.state, pl.live, pl.reaction = progressHandOffFailed, false, reactFailed
	case v.rec.Ended:
		pl.state, pl.live, pl.reaction = progressDone, false, reactDone
	case w.State == domain.WorkCompleted:
		pl.state, pl.live, pl.reaction = progressDone, false, reactDone
	case w.State == domain.WorkFailed:
		pl.state, pl.live, pl.reaction = progressFailed, false, reactFailed
	case w.State == domain.WorkCancelled:
		pl.state, pl.live, pl.reaction = progressStopped, false, reactStopped
	case w.State == domain.WorkRunning:
		pl.state = progressWorking
	case v.held != nil && v.held.Kind == inproc.HoldCapacity:
		pl.state = progressCapacity
	case v.held != nil && v.held.Kind == inproc.HoldOutage:
		pl.state = progressOutage
	case v.held != nil && v.held.Kind == inproc.HoldSecret:
		pl.state = progressSecret
	case v.held != nil && overBudget(*v.held):
		pl.state = progressBudget
	case v.held != nil:
		pl.state = progressLimit
	case v.failed:
		// Not over: a retry or the person's next message starts it again.
		pl.state, pl.live, pl.reaction = progressFailed, false, reactFailed
	case openSteps > 0 && w.State != domain.WorkRunning:
		pl.state = progressWaiting
	case len(awaited) > 0:
		pl.state = progressHandOffs
	case w.State == domain.WorkReady && !v.idle:
		pl.state = progressStarting
	case awaitsOther(waits):
		pl.state = progressWaiting
	case len(failed) > 0:
		pl.state, pl.live, pl.stalled, pl.reaction = progressHandOffFailed, false, true, reactFailed
	case v.asked:
		// The run has handed back, and its agent needs an answer to go on.
		pl.state, pl.live, pl.reaction = progressReply, false, reactDone
	default:
		// Handed back with nothing asked: the person's next message starts
		// the next run, but nothing waits on them to write one.
		pl.state, pl.live, pl.reaction = progressDone, false, reactDone
	}
	pl.title = titles[pl.state]
	if pl.title == "" {
		pl.title = progressTitles[pl.state]
		if pl.state == progressOutage {
			pl.title = clipRunes(pl.title+v.held.Detail, maxProgressTitle)
		}
	}
	if !pl.live && !v.failed {
		// Whatever was in flight when the run ended is not anymore.
		for _, t := range tasks {
			if t["status"] == taskActive {
				t["status"] = taskComplete
				if w.State == domain.WorkFailed || w.State == domain.WorkCancelled {
					t["status"] = taskError
				}
			}
		}
	}
	if len(tasks) == 0 {
		status := taskActive
		switch {
		case pl.reaction == reactDone:
			status = taskComplete
		case !pl.live:
			status = taskError
		}
		tasks = append(tasks, planTask("run", pl.title, status))
	}
	if len(tasks) > maxTasks {
		tasks = tasks[len(tasks)-maxTasks:]
	}
	pl.tasks = tasks
	return pl
}

// handOffs are the open children v's run waits for: each that hasn't reported
// back, is working again or holds an open request. One that has only its
// follow-up left (a pull request to see merged) is not, unless no other is
// and the run's Wait is for its children's news alone: then its agent wants
// more than the report. Those whose run failed and isn't tried again soon
// (down) are in failed, not awaited: the run gets nothing from them. One whose
// failure the run's agent has heard of is in neither, on the same terms as one
// that has reported.
func (v runView) handOffs(waits []domain.Wait) (awaited, failed map[domain.ID]bool) {
	awaited, failed = map[domain.ID]bool{}, map[domain.ID]bool{}
	wait := func(k domain.Work) {
		if v.down[k.ID] {
			failed[k.ID] = true
		} else {
			awaited[k.ID] = true
		}
	}
	for _, k := range v.children {
		switch {
		case k.State.Terminal():
		case slices.ContainsFunc(v.requests[k.ID], func(r childRequest) bool { return r.State == extension.RequestOpen }):
			awaited[k.ID] = true
		case !v.answered[k.ID]:
			wait(k)
		}
	}
	if len(awaited)+len(failed) == 0 && !v.rec.Ended && slices.ContainsFunc(waits, waitsOnChildren) {
		for _, k := range v.children {
			if !k.State.Terminal() {
				wait(k)
			}
		}
	}
	return awaited, failed
}

// waitsOnChildren reports whether wt is an active Wait for news of child Work
// that a person writing in the thread doesn't end.
func waitsOnChildren(wt domain.Wait) bool {
	return wt.State == domain.WaitActive && !waitsOnPerson(wt) && slices.ContainsFunc(wt.Match.Types, domain.IsChildNews)
}

// onlyOnChildren reports whether wt is an active Wait that only news of child
// Work ends.
func onlyOnChildren(wt domain.Wait) bool {
	return waitsOnChildren(wt) && !slices.ContainsFunc(wt.Match.Types, func(t string) bool { return !domain.IsChildNews(t) })
}

// awaitsOther reports whether an active Wait is for something other than
// a person writing in the thread (a timer, another system's state).
func awaitsOther(waits []domain.Wait) bool {
	for _, wt := range waits {
		if wt.State == domain.WaitActive && !waitsOnPerson(wt) {
			return true
		}
	}
	return false
}

func waitsOnPerson(wt domain.Wait) bool {
	for _, t := range wt.Match.Types {
		if t == TypeMessageHuman {
			return true
		}
	}
	return false
}

func planTask(id, title, status string) map[string]any {
	if utf8.RuneCountInString(title) > maxProgressTitle {
		title = string([]rune(title)[:maxProgressTitle-3]) + "..."
	}
	return map[string]any{"task_id": id, "title": title, "status": status}
}

// progressBlocks lays the plan out: the plan block and, while the run is live
// or stalled, the entry names who may stop it and a press can reach it, a Stop
// button. Each layout gets
// its own block IDs, as Slack asks of an updated plan. The digest is of
// what is shown, so an unchanged plan is never sent again.
func (p *Projector) progressBlocks(work domain.ID, pl runPlan) ([]map[string]any, string) {
	// Stop is shown only where a press can be received (Settings.Presses).
	stop := (pl.live || pl.stalled) && len(p.Settings().StopUsers) > 0 && p.Settings().Presses()
	raw, _ := json.Marshal([]any{pl.title, pl.tasks, stop})
	d := digest(string(raw))[:16]
	blocks := []map[string]any{{"type": "plan", "block_id": "oc_plan_" + d, "title": pl.title, "tasks": pl.tasks}}
	if stop {
		v, _ := json.Marshal(buttonValue{Work: work})
		blocks = append(blocks, map[string]any{"type": "actions", "block_id": "oc_stop_" + d, "elements": []map[string]any{{
			"type": "button", "action_id": stopAction, "style": "danger", "value": string(v),
			"text": map[string]any{"type": "plain_text", "text": "Stop"},
			"confirm": map[string]any{
				"title":   map[string]any{"type": "plain_text", "text": "Stop this run?"},
				"text":    map[string]any{"type": "plain_text", "text": "The agent stops, and this conversation ends."},
				"confirm": map[string]any{"type": "plain_text", "text": "Stop"},
				"deny":    map[string]any{"type": "plain_text", "text": "Keep going"},
			},
		}}})
	}
	return blocks, d
}

// stepID names an awaited action or a Wait as a step of the plan.
func stepID(parts ...string) string { return digest(parts...)[:16] }

// steps updates rec's steps from what the run waits on now: the awaited
// actions offered on its Work (an approval, a question) and its active
// Waits that say what they are for. A step no longer there is done. A Wait
// described only by when it ends says nothing of what it is for, so it is no
// step; one an earlier version recorded is followed to its end.
func (p *Projector) steps(ctx context.Context, v *runView, waits []domain.Wait) {
	open := map[string]string{}
	var order []string
	add := func(id, title string) {
		if _, ok := open[id]; !ok && strings.TrimSpace(title) != "" {
			open[id] = title
			order = append(order, id)
		}
	}
	w := v.work
	if !v.rec.Ended && !w.State.Terminal() {
		if p.o.Actions != nil && (w.State == domain.WorkWaiting || w.State == domain.WorkReady) {
			offers, err := p.o.Actions(ctx, domain.ID(p.Settings().Scope), w.ID)
			if err != nil {
				p.hostRefused("actions", err)
			}
			for _, o := range offers {
				if o.Awaited {
					add(stepID("action", o.Provider, o.ID, o.Label, o.Detail), o.Label)
				}
			}
		}
		for _, wt := range waits {
			id := stepID("wait", string(wt.ID))
			if wt.State != domain.WaitActive || waitsOnPerson(wt) || wt.Description == "" || extension.OnlyDue(wt.Description) && !v.rec.hasStep(id) {
				continue
			}
			title := "Waiting " + wt.Description
			if !strings.HasPrefix(wt.Description, "until ") && !strings.HasPrefix(wt.Description, "for ") {
				title = "Waiting for " + wt.Description
			}
			if wt.Progress != "" {
				title += " (" + wt.Progress + ")"
			}
			add(id, title)
		}
	}
	seen := map[string]bool{}
	for i := range v.rec.Steps {
		s := &v.rec.Steps[i]
		seen[s.ID] = true
		title, ok := open[s.ID]
		s.Open = ok
		if ok {
			s.Title = title
		}
	}
	for _, id := range order {
		if !seen[id] {
			v.rec.Steps = append(v.rec.Steps, progressStep{ID: id, Title: open[id], Open: true})
		}
	}
}

// syncProgress syncs the reaction on each message and the progress message of
// each run with the run, at most limit Slack writes, and reports how many it
// changed. Every reaction comes before any message, so a message Slack
// refuses, holds back or loses makes no reaction late. Rate limits and
// credential failures stop the pass; another failure is reported as a code
// and retried next pass.
func (p *Projector) syncProgress(ctx context.Context, runs []*runView, limit int) (int, []string, error) {
	wrote := 0
	var codes []string
	for _, sync := range []func(context.Context, *runView) (int, error){p.syncReaction, p.syncMessage} {
		for _, v := range runs {
			if wrote >= limit {
				return wrote, codes, nil
			}
			n, err := sync(ctx, v)
			wrote += n
			var rate *RateLimitError
			switch {
			case errors.As(err, &rate), errors.Is(err, ErrCredential):
				return wrote, append(codes, "progress:"+ErrorCode(err)), err
			case err != nil:
				codes = append(codes, "progress:"+ErrorCode(err))
			}
		}
	}
	return wrote, codes, nil
}

// syncTaken brings the reaction on a message up to date with the live run
// that took it in, which is synced before it. One queued behind that run has
// been seen, and is waiting for its own.
func (p *Projector) syncTaken(ctx context.Context, v *runView) (int, error) {
	if v.rec.Queued {
		v.show = &runPlan{live: true, reaction: reactLive}
	} else if v.show = v.run.show; v.show != nil {
		v.rec.Failed = v.run.rec.Failed
	}
	v.rec.Shown = v.rec.Shown || v.show != nil
	if !reflect.DeepEqual(v.rec, v.stored) {
		if err := p.saveRun(ctx, v.rec); err != nil {
			return 0, err
		}
	}
	if v.show == nil {
		return 0, nil // nor does its run
	}
	return p.syncShown(ctx, v)
}

// syncReaction works out what one run shows now (v.show) and brings the
// reaction on the person's message up to date with it.
func (p *Projector) syncReaction(ctx context.Context, v *runView) (int, error) {
	if v.run != nil {
		return p.syncTaken(ctx, v)
	}
	var waits []domain.Wait
	if err := p.transact(ctx, func(tx storage.Tx) error {
		var err error
		waits, err = tx.ListWaits(v.work.ID)
		return err
	}); err != nil {
		return 0, err
	}
	for _, f := range v.failures {
		down, err := p.childDown(ctx, f)
		if err != nil {
			p.hostRefused("retry", err)
			return 0, nil // shown as it was until the host answers
		}
		if down {
			v.down[f.work.ID] = true
			v.answered[f.work.ID] = f.reported || slices.Contains(v.rec.Heard, f.work.ID)
		}
	}
	p.steps(ctx, v, waits)
	if len(v.askers) > 0 {
		v.requests = map[domain.ID][]childRequest{}
		for id, as := range v.askers {
			v.requests[id] = p.requestsOf(ctx, as)
		}
	}
	rec := &v.rec
	var retry time.Time // when the attempt that failed is tried again
	if !rec.Ended {
		var failed bool
		var err error
		failed, retry, err = p.follows(ctx, v.failure)
		if err != nil {
			// Shown as it was until the host answers.
			p.hostRefused("retry", err)
			failed = rec.Failed
		}
		v.failed = failed && !v.work.State.Terminal()
		rec.Failed = failed
		if v.held, err = p.held(ctx, v.work); err != nil {
			p.hostRefused("hold", err)
		}
	}
	pl := v.plan(waits, p.Settings().ProgressTitles)
	switch {
	case !pl.live && !pl.stalled:
		rec.Since = time.Time{}
	case !retry.IsZero() && v.held == nil:
		rec.Since = retry.UTC()
	case rec.Since.IsZero():
		rec.Since = p.o.Now().UTC()
	}
	// A run that failed before any pass saw it live still gets its cross.
	fresh := v.failed && p.o.Now().Sub(v.failure.at()) <= failureWindow
	if !rec.Shown && !pl.live && !fresh && !v.unseen {
		// A run that was over before progress was turned on shows nothing;
		// it is recorded, so its events are not read again, and shown if it
		// goes on (a timer wakes it).
		rec.Done = rec.Ended || v.work.State.Terminal()
		return 0, p.saveRun(ctx, *rec)
	}
	rec.Shown, v.show = true, &pl
	if err := p.saveRun(ctx, *rec); err != nil {
		return 0, err
	}
	return p.syncShown(ctx, v)
}

// syncShown sets the reaction v shows on its message.
func (p *Projector) syncShown(ctx context.Context, v *runView) (int, error) {
	if p.reacted(v) {
		return 0, nil
	}
	rec, changed := &v.rec, 0
	err := p.react(ctx, *rec, v.show.reaction)
	switch {
	case messageGone(err):
		// The person deleted their message: nothing carries a reaction.
		rec.MessageGone = true
	case err != nil:
		return 0, err
	default:
		rec.Reaction, changed = v.show.reaction, 1
	}
	return changed, p.saveRun(ctx, *rec)
}

// reacted reports whether the person's message carries the reaction v shows,
// or can't carry one. A dry run sets none.
func (p *Projector) reacted(v *runView) bool {
	return p.Settings().Projection.DryRun || v.rec.Reaction == v.show.reaction || v.rec.Message == "" || v.rec.MessageGone
}

// syncMessage brings one run's progress message up to date with what it
// shows (v.show), and retires a run that has ended once both its message and
// its reaction show how.
func (p *Projector) syncMessage(ctx context.Context, v *runView) (int, error) {
	if v.show == nil || v.run != nil {
		return 0, nil
	}
	changed, settled := 0, true
	if !p.Settings().Projection.DryRun {
		var err error
		if changed, settled, err = p.message(ctx, v); err != nil {
			return changed, err
		}
	}
	if v.show.live || !v.rec.Ended && !v.work.State.Terminal() || !settled || !p.reacted(v) {
		return changed, nil
	}
	v.rec.Done = true
	return changed, p.saveRun(ctx, v.rec)
}

// message posts v's progress message once it is due, and from then on
// changes it in place when what it shows changes. A run that is over gets no
// first message: the reaction says how it ended. A stalled one does, since the
// reaction doesn't say that it was the hand-off that failed. settled is false
// while a post may still turn out to have been made.
func (p *Projector) message(ctx context.Context, v *runView) (changed int, settled bool, err error) {
	rec, pl := &v.rec, *v.show
	id := progressIntent(rec.Work, rec.Run)
	st, err := p.Lookup(ctx, id)
	if err != nil {
		return 0, false, err
	}
	if st.State == IntentFailed {
		return 0, true, nil // Slack refused the post: nothing to update
	}
	blocks, d := p.progressBlocks(v.work.ID, pl)
	if st.State != IntentPosted {
		// Since may be ahead, at a retry's time: 0 posts for every run at once.
		after := p.Settings().ProgressAfter
		due := pl.stalled || pl.live && (pl.detail || after == 0 || p.o.Now().Sub(rec.Since) >= after)
		if !due && st.State != IntentAttempted {
			return 0, true, nil
		}
		state, err := p.Deliver(ctx, Intent{ID: id, Work: rec.Work, Channel: rec.Channel, Thread: rec.Thread, Text: progressText, Blocks: blocks, Cause: rec.Run, Binding: rec.Binding, Find: !due})
		switch {
		case err != nil:
			return 0, false, err
		case state == IntentPosted:
			rec.Digest, changed = d, 1
		case state == IntentRecovered:
			// Found by its marker: what it shows is not known, so it is
			// updated below.
		case state != IntentFailed:
			return 0, !due && state == IntentPending, nil
		}
		if st, err = p.Lookup(ctx, id); err != nil {
			return changed, false, err
		}
	}
	if st.State == IntentPosted && rec.Digest != d && !rec.Gone && (rec.Refused == nil || rec.Refused.Digest != d) {
		err := p.o.Client.UpdateMessage(ctx, Update{Channel: rec.Channel, TS: st.TS, Text: escape(pl.title), Blocks: raws(blocks)})
		refused, isRefused := refusedBy(err)
		switch {
		case messageGone(err):
			// Deleted in Slack: it is not posted again. The reaction still
			// says how the run went.
			rec.Gone = true
			return changed, true, p.saveRun(ctx, *rec)
		case isRefused:
			// Asking again changes nothing: the message stays as it is
			// until the plan next changes.
			r := p.refusalOf(RefusedProgress, refused)
			r.Digest = d
			return changed, true, p.refuse(ctx, rec, r)
		case err != nil:
			return changed, false, err
		}
		rec.Digest, changed = d, changed+1
	}
	if changed == 0 {
		return 0, true, nil
	}
	return changed, true, p.saveRun(ctx, *rec)
}

// refuse records r, a refused change to the progress message, on the run and,
// unless Slack last refused one for the same reason, tells it on the run's
// Work.
func (p *Projector) refuse(ctx context.Context, rec *progressRecord, r slackRefusal) error {
	was := rec.Refused
	rec.Refused = &r
	if was != nil && was.Method == r.Method && was.Code == r.Code {
		return p.saveRun(ctx, *rec)
	}
	return p.recordRefusal(ctx, r, rec.Work, func(tx storage.Tx) error {
		if err := p.put(tx, progressKey(rec.Work, rec.Run), *rec); err != nil {
			return err
		}
		return p.tellRefused(tx, r, progressIntent(rec.Work, rec.Run), rec.Work, "", rec.Run, rec.Channel, rec.Thread)
	})
}

// react replaces the reaction last set on the person's message with name.
func (p *Projector) react(ctx context.Context, rec progressRecord, name string) error {
	if rec.Reaction != "" {
		if err := p.o.Client.RemoveReaction(ctx, rec.Channel, rec.Message, rec.Reaction); err != nil {
			return err
		}
	}
	return p.o.Client.AddReaction(ctx, rec.Channel, rec.Message, name)
}

func (p *Projector) saveRun(ctx context.Context, rec progressRecord) error {
	return p.transact(ctx, func(tx storage.Tx) error {
		key := progressKey(rec.Work, rec.Run)
		var was progressRecord
		if _, err := p.get(tx, key, &was); err != nil {
			return err
		}
		if was.Erased {
			rec.erase() // while the pass that read it went on
		}
		return p.put(tx, key, rec)
	})
}

// stop takes a press of a progress message's Stop button: Slack vouches
// for who pressed it, the entry's progress stop list says whether they may,
// and the host cancels the Work as the cancellation of a Work of this
// extension's own kind. The press is idempotent per press (its action_ts),
// and the person is told the outcome in a message only they see.
func (p *Projector) stop(ctx context.Context, in interaction, value, at string) error {
	var v buttonValue
	if json.Unmarshal([]byte(value), &v) != nil || v.Work == "" || !tsPattern.MatchString(at) {
		return nil
	}
	user := in.User.ID
	msg := ""
	var err error
	switch {
	case p.o.Cancel == nil || !p.Settings().Progress:
		return nil
	case !p.Settings().MayStop(user):
		msg = "You are not one of the people who may stop this run."
	default:
		msg, err = p.cancel(ctx, v.Work, in.Container.ChannelID, user, at)
	}
	thread := in.Container.ThreadTS
	if thread == "" {
		thread = in.Container.MessageTS
	}
	if p.Settings().Projection.DryRun || msg == "" {
		return err
	}
	if e := p.o.Client.PostEphemeral(ctx, Ephemeral{Channel: in.Container.ChannelID, User: user, ThreadTS: thread, Text: msg}); e != nil && err == nil {
		err = e
	}
	return err
}

// cancel cancels work for user, when it is a live conversation of this
// entry whose thread is in channel. A revision that moved under it (the
// run went on) is read again, a few times.
func (p *Projector) cancel(ctx context.Context, work domain.ID, channel, user, at string) (string, error) {
	reason := "stopped from Slack by slack:" + user
	key := "slack-stop/" + user + "/" + at
	for range 3 {
		var w domain.Work
		err := p.transact(ctx, func(tx storage.Tx) error { var e error; w, e = tx.Work(work); return e })
		if errors.Is(err, storage.ErrNotFound) {
			return "That run is no longer here.", nil
		}
		if err != nil {
			return "", err
		}
		c, _, ok := p.Thread(w)
		if !ok || c != channel || string(w.ScopeID) != p.Settings().Scope || w.Kind != WorkKind {
			return "", nil
		}
		if w.State.Terminal() {
			return "That run has already ended.", nil
		}
		_, err = p.o.Cancel(ctx, work, w.Revision, reason, key)
		switch {
		case err == nil:
			return "Stopped.", nil
		case errors.Is(err, storage.ErrConflict):
			continue
		}
		return "Open Conduit couldn't stop that run just now. Please press Stop again.", err
	}
	return "Open Conduit couldn't stop that run just now. Please press Stop again.", storage.ErrConflict
}
