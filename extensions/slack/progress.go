package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/storage"
)

// Progress messages (issue #673). With progress enabled, the person's
// message each run of a conversation began with carries a reaction that says
// how the run is going, and a run with something to show gets one message in
// its thread that shows it: a Slack plan block with a task per child Work it
// handed to and per approval it waits on, and a Stop button for the people
// the entry lists. A run is what one person's message starts or wakes: it
// begins with that message and lasts until the next one.
//
// The reaction suits every message, so it comes first and depends on nothing
// else. The message notifies the thread, so it waits until it says more than
// the reaction does (issue #1380): the run handed work on or waits on
// something, or it has gone on for Settings.ProgressAfter. A run that ends
// before then gets none.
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

// progressRecord is one run's progress message: what it is for, and what
// was last shown, so a pass changes Slack only when the plan changes.
type progressRecord struct {
	Work domain.ID `json:"work"`
	// Run is the person's message Event the run began with; Seq its
	// sequence, from which a pass looks for the next one.
	Run     domain.ID `json:"run"`
	Seq     uint64    `json:"seq"`
	At      time.Time `json:"at"`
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
	// Since is when the run last went live: when its message arrived, or
	// the pass that saw it go on after it had handed back or failed. Zero
	// while it isn't live.
	Since time.Time `json:"since,omitzero"`
	// Failed: the run last showed as failed, which stays its last state
	// once a later message begins the next one.
	Failed bool `json:"failed,omitempty"`
	// Gone: the progress message was deleted in Slack, so it is not updated
	// again. MessageGone: the person's message was, so it gets no reaction.
	Gone        bool `json:"gone,omitempty"`
	MessageGone bool `json:"message_gone,omitempty"`
	// Refused is the last time Slack refused the progress message, or a
	// change to it.
	Refused *progressRefusal `json:"refused,omitempty"`
}

// progressRefusal is Slack refusing a run's progress message (issue #1401).
// The pass that met it is over in seconds, so it is kept here for doctor
// (refusals) and as a TypeRefused Event for the Work's history (refuse).
type progressRefusal struct {
	// Method is the call refused, and Code and Detail what Slack said.
	Method string    `json:"method"`
	Code   string    `json:"code"`
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
	// Digest is of the blocks refused, which are not sent again.
	Digest string `json:"digest,omitempty"`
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

// runView is what a pass reads for one run.
type runView struct {
	rec      progressRecord
	work     domain.Work
	children []domain.Work
	// askers are each child's subtree (child_requests), and requests what
	// they hold now, read by syncReaction.
	askers   map[domain.ID][]asker
	requests map[domain.ID][]childRequest
	// latest is the person's message Event the Work's latest run began with
	// (nil when none).
	latest *domain.AcceptedEvent
	// failure is the Work's latest attempt when it failed; failed, set by
	// syncReaction, that it isn't tried again soon (Projector.stands).
	failure *failedRun
	failed  bool
	// limited, set by syncReaction, is that the Work waits for a usage limit
	// to lift (Projector.limited).
	limited bool
	// show is what the run shows now, set by syncReaction; nil when it
	// shows nothing.
	show *runPlan
}

// progressRuns reads every run a pass follows: the latest run of
// each conversation that is not finished, and every run with a record not
// yet done.
func (p *Projector) progressRuns(ctx context.Context) ([]runView, error) {
	var out []runView
	err := p.transact(ctx, func(tx storage.Tx) error {
		out = nil
		pending := map[domain.ID][]progressRecord{}
		rows, err := tx.List(p.ns, "progress/")
		if err != nil {
			return err
		}
		for _, row := range rows {
			var rec progressRecord
			if json.Unmarshal(row.Value, &rec) == nil && !rec.Done {
				pending[rec.Work] = append(pending[rec.Work], rec)
			}
		}
		// The live conversations, and those finished with a record not
		// yet done.
		works, err := tx.QueryWorks(storage.WorkQuery{ScopeID: domain.ID(p.o.Settings.Scope), Kind: WorkKind, States: storage.LiveWorkStates})
		if err != nil {
			return err
		}
		f := newFamily(tx)
		for _, w := range works {
			f.works[w.ID] = w
		}
		for id := range pending {
			if _, live := f.works[id]; live {
				continue
			}
			w, ok, err := f.work(id)
			if err != nil {
				return err
			}
			if ok {
				works = append(works, w)
			}
		}
		sort.Slice(works, func(i, j int) bool { return works[i].ID < works[j].ID })
		for _, w := range works {
			if string(w.ScopeID) != p.o.Settings.Scope || w.Kind != WorkKind {
				continue
			}
			recs := pending[w.ID]
			if w.State.Terminal() && len(recs) == 0 {
				continue
			}
			channel, thread, ok := p.Thread(w)
			if !ok {
				continue
			}
			var after uint64
			for _, r := range recs {
				after = max(after, r.Seq)
			}
			latest, err := p.latestRun(tx, w, channel, thread, after)
			if err != nil {
				return err
			}
			if latest == nil && len(recs) > 0 {
				// No newer message: the newest record is the latest run.
				sort.Slice(recs, func(i, j int) bool { return recs[i].Seq < recs[j].Seq })
				r := recs[len(recs)-1]
				if a, err := tx.Event(r.Run); err == nil {
					latest = &a
				}
			}
			kids, err := f.children(w.ID)
			if err != nil {
				return err
			}
			kids = slices.Clone(kids)
			sort.Slice(kids, func(i, j int) bool { return kids[i].CreatedAt.Before(kids[j].CreatedAt) })
			binding := ""
			xs, err := tx.ListExecutions(w.ID)
			if err != nil {
				return err
			}
			var top uint32
			for _, x := range xs {
				if x.Attempt >= top {
					top, binding = x.Attempt, x.ExecutorBinding
				}
			}
			failure := latestFailed(w, xs)
			for _, r := range recs {
				v := runView{rec: r, work: w, latest: latest, failure: failure}
				if latest == nil || r.Run != latest.Event.ID {
					v.rec.Ended = true
				}
				v.children = runChildren(kids, r, v.rec.Ended, latest)
				if v.askers, err = p.askersOf(tx, v.children, f); err != nil {
					return err
				}
				out = append(out, v)
			}
			if latest == nil || w.State.Terminal() {
				continue
			}
			if slices.ContainsFunc(recs, func(r progressRecord) bool { return r.Run == latest.Event.ID }) {
				continue
			}
			var pl MessagePayload
			_ = json.Unmarshal(latest.Event.Data.Data, &pl)
			rec := progressRecord{Work: w.ID, Run: latest.Event.ID, Seq: latest.Sequence, At: latest.Event.ReceivedAt, Since: latest.Event.ReceivedAt, Channel: channel, Thread: thread, Message: pl.TS, Binding: binding}
			v := runView{rec: rec, work: w, latest: latest, failure: failure, children: runChildren(kids, rec, false, latest)}
			if v.askers, err = p.askersOf(tx, v.children, f); err != nil {
				return err
			}
			out = append(out, v)
		}
		return nil
	})
	return out, err
}

// askersOf are each of kids' subtrees, when the entry shows child requests.
func (p *Projector) askersOf(tx storage.Tx, kids []domain.Work, f *family) (map[domain.ID][]asker, error) {
	if !p.o.Settings.ChildRequests || p.o.Requests == nil {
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

// runChildren are the child Work the run made: made once its message was
// accepted and, for a run a later message ended, before that one was.
func runChildren(kids []domain.Work, rec progressRecord, ended bool, latest *domain.AcceptedEvent) []domain.Work {
	var out []domain.Work
	for _, k := range kids {
		if k.CreatedAt.Before(rec.At) {
			continue
		}
		if ended && latest != nil && latest.Event.ID != rec.Run && !k.CreatedAt.Before(latest.Event.ReceivedAt) {
			continue
		}
		out = append(out, k)
	}
	return out
}

// latestRun is the latest person's message after sequence after that was
// routed to w as input in its own thread: the message its latest run began
// with. An edit or a deletion begins no run.
func (p *Projector) latestRun(tx storage.Tx, w domain.Work, channel, thread string, after uint64) (*domain.AcceptedEvent, error) {
	var found *domain.AcceptedEvent
	for {
		page, err := tx.WorkEvents(w.ID, after, 500)
		if err != nil {
			return nil, err
		}
		for i := range page {
			a := page[i]
			after = a.Sequence
			e := a.Event
			if e.Type != TypeMessageHuman || e.Source != p.o.Settings.Namespace || !a.Routed || a.RoutedWorkID != w.ID || e.Data.Schema != SchemaMessage {
				continue
			}
			var pl MessagePayload
			if json.Unmarshal(e.Data.Data, &pl) != nil || pl.Edited != "" || pl.Deleted || pl.Channel != channel || !tsPattern.MatchString(pl.TS) {
				continue
			}
			if pl.Thread != thread && pl.TS != thread {
				continue
			}
			found = &a
		}
		if len(page) < 500 {
			return found, nil
		}
	}
}

// runPlan is what a run's progress message shows now.
type runPlan struct {
	title    string
	reaction string
	// live: the run is working or waiting on something other than the
	// person, so it shows Stop and the live reaction.
	live bool
	// detail: the tasks say what the run handed on or waited on, not only
	// how it is going.
	detail bool
	tasks  []map[string]any
}

// plan derives what v's message shows from the run's state, the steps it
// has waited on (rec.Steps, updated by the caller) and its live waits.
func (v runView) plan(waits []domain.Wait) runPlan {
	w := v.work
	liveKids := 0
	var tasks []map[string]any
	for _, k := range v.children {
		status := taskActive
		switch k.State {
		case domain.WorkCompleted:
			status = taskComplete
		case domain.WorkFailed, domain.WorkCancelled:
			status = taskError
		default:
			liveKids++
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
		if s.Open {
			status, openSteps = taskActive, openSteps+1
		}
		tasks = append(tasks, planTask("s"+s.ID, s.Title, status))
	}
	pl := runPlan{live: true, reaction: reactLive, detail: len(tasks) > 0}
	switch {
	case v.rec.Ended && v.rec.Failed:
		pl.title, pl.live, pl.reaction = "Failed", false, reactFailed
	case v.rec.Ended:
		pl.title, pl.live, pl.reaction = "Done", false, reactDone
	case w.State == domain.WorkCompleted:
		pl.title, pl.live, pl.reaction = "Done", false, reactDone
	case w.State == domain.WorkFailed:
		pl.title, pl.live, pl.reaction = "Failed", false, reactFailed
	case w.State == domain.WorkCancelled:
		pl.title, pl.live, pl.reaction = "Stopped", false, reactStopped
	case w.State == domain.WorkRunning:
		pl.title = "Working"
	case v.limited:
		pl.title = "Waiting for a usage limit to lift"
	case v.failed:
		// Not over: a retry or the person's next message starts it again.
		pl.title, pl.live, pl.reaction = "Failed", false, reactFailed
	case openSteps > 0 && w.State != domain.WorkRunning:
		pl.title = "Waiting"
	case liveKids > 0:
		pl.title = "Waiting for hand-offs"
	case w.State == domain.WorkReady:
		pl.title = "Starting"
	case awaitsOther(waits):
		pl.title = "Waiting"
	default:
		// Waiting for the person only: the run has handed back.
		pl.title, pl.live, pl.reaction = "Waiting for your reply", false, reactDone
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
	if len(title) > 150 {
		title = strings.ToValidUTF8(title[:147], "") + "..."
	}
	return map[string]any{"task_id": id, "title": title, "status": status}
}

// progressBlocks lays the plan out: the plan block and, while the run is
// live, the entry names who may stop it and a press can reach it, a Stop
// button. Each layout gets
// its own block IDs, as Slack asks of an updated plan. The digest is of
// what is shown, so an unchanged plan is never sent again.
func (p *Projector) progressBlocks(work domain.ID, pl runPlan) ([]map[string]any, string) {
	// Stop is shown only where a press can be received (Settings.Presses).
	stop := pl.live && len(p.o.Settings.StopUsers) > 0 && p.o.Settings.Presses()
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
			offers, err := p.o.Actions(ctx, domain.ID(p.o.Settings.Scope), w.ID)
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

// Progress syncs every live run's reaction and progress message with its
// run, at most limit Slack writes, and reports how many it changed. Every
// run's reaction comes before any message, so a message Slack refuses, holds
// back or loses makes no reaction late. Rate limits and credential failures
// stop the pass; another failure is reported as a code and retried next pass.
func (p *Projector) Progress(ctx context.Context, limit int) (int, []string, error) {
	if !p.o.Settings.Progress {
		return 0, nil, nil
	}
	runs, err := p.progressRuns(ctx)
	if err != nil {
		return 0, nil, err
	}
	changed := 0
	var codes []string
	for _, sync := range []func(context.Context, *runView) (int, error){p.syncReaction, p.syncMessage} {
		for i := range runs {
			if changed >= limit {
				return changed, codes, nil
			}
			n, err := sync(ctx, &runs[i])
			changed += n
			var rate *RateLimitError
			switch {
			case errors.As(err, &rate), errors.Is(err, ErrCredential):
				return changed, append(codes, "progress:"+ErrorCode(err)), err
			case err != nil:
				codes = append(codes, "progress:"+ErrorCode(err))
			}
		}
	}
	return changed, codes, nil
}

// syncReaction works out what one run shows now (v.show) and brings the
// reaction on the person's message up to date with it.
func (p *Projector) syncReaction(ctx context.Context, v *runView) (int, error) {
	var waits []domain.Wait
	if err := p.transact(ctx, func(tx storage.Tx) error {
		var err error
		waits, err = tx.ListWaits(v.work.ID)
		return err
	}); err != nil {
		return 0, err
	}
	p.steps(ctx, v, waits)
	if len(v.askers) > 0 {
		v.requests = map[domain.ID][]childRequest{}
		for id, as := range v.askers {
			v.requests[id] = p.requestsOf(ctx, as)
		}
	}
	rec := &v.rec
	if !rec.Ended {
		failed, err := p.stands(ctx, v.failure)
		if err != nil {
			// Shown as it was until the host answers.
			p.hostRefused("retry", err)
			failed = rec.Failed
		}
		v.failed = failed && !v.work.State.Terminal()
		rec.Failed = failed
		hold, err := p.limited(ctx, v.work)
		if err != nil {
			p.hostRefused("hold", err)
		}
		v.limited = hold != nil
	}
	pl := v.plan(waits)
	switch {
	case !pl.live:
		rec.Since = time.Time{}
	case rec.Since.IsZero():
		rec.Since = p.o.Now().UTC()
	}
	// A run that failed before any pass saw it live still gets its cross.
	fresh := v.failed && p.o.Now().Sub(v.failure.at()) <= failureWindow
	if !rec.Shown && !pl.live && !fresh {
		// A run that handed back before any pass saw it live shows nothing;
		// it is recorded, so its events are not read again, and shown if it
		// goes on (a timer wakes it).
		rec.Done = rec.Ended || v.work.State.Terminal()
		return 0, p.saveRun(ctx, *rec)
	}
	rec.Shown, v.show = true, &pl
	if err := p.saveRun(ctx, *rec); err != nil {
		return 0, err
	}
	if p.reacted(v) {
		return 0, nil
	}
	changed := 0
	err := p.react(ctx, *rec, pl.reaction)
	switch {
	case messageGone(err):
		// The person deleted their message: nothing carries a reaction.
		rec.MessageGone = true
	case err != nil:
		return 0, err
	default:
		rec.Reaction, changed = pl.reaction, 1
	}
	return changed, p.saveRun(ctx, *rec)
}

// reacted reports whether the person's message carries the reaction v shows,
// or can't carry one. A dry run sets none.
func (p *Projector) reacted(v *runView) bool {
	return p.o.Settings.Projection.DryRun || v.rec.Reaction == v.show.reaction || v.rec.Message == "" || v.rec.MessageGone
}

// syncMessage brings one run's progress message up to date with what it
// shows (v.show), and retires a run that has ended once both its message and
// its reaction show how.
func (p *Projector) syncMessage(ctx context.Context, v *runView) (int, error) {
	if v.show == nil {
		return 0, nil
	}
	changed, settled := 0, true
	if !p.o.Settings.Projection.DryRun {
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
// first message: the reaction says how it ended. settled is false while a
// post may still turn out to have been made.
func (p *Projector) message(ctx context.Context, v *runView) (changed int, settled bool, err error) {
	rec, pl := &v.rec, *v.show
	id := progressIntent(rec.Work, rec.Run)
	st, err := p.Lookup(ctx, id)
	if err != nil {
		return 0, false, err
	}
	if st.State == IntentFailed {
		// Slack refused the post: nothing to update.
		return 0, true, p.refusedPost(ctx, rec, st)
	}
	blocks, d := p.progressBlocks(v.work.ID, pl)
	if st.State != IntentPosted {
		due := pl.live && (pl.detail || p.o.Now().Sub(rec.Since) >= p.o.Settings.ProgressAfter)
		if !due && st.State != IntentAttempted {
			return 0, true, nil
		}
		state, err := p.Deliver(ctx, Intent{ID: id, Work: rec.Work, Channel: rec.Channel, Thread: rec.Thread, Text: progressText, Blocks: blocks, Binding: rec.Binding, Find: !due})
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
		if st.State == IntentFailed {
			return 0, true, p.refusedPost(ctx, rec, st)
		}
	}
	if st.State == IntentPosted && rec.Digest != d && !rec.Gone && (rec.Refused == nil || rec.Refused.Digest != d) {
		err := p.o.Client.UpdateMessage(ctx, Update{Channel: rec.Channel, TS: st.TS, Text: pl.title, Blocks: raws(blocks)})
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
			return changed, true, p.refuse(ctx, rec, progressRefusal{Method: methodUpdate, Code: refused.Code, Detail: refused.Detail, At: p.o.Now().UTC(), Digest: d})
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

// refusedPost records that Slack refused to post rec's progress message, from
// the post's own record st. It is recorded once, by the pass that posted it
// or, if that one was cut short, by the next.
func (p *Projector) refusedPost(ctx context.Context, rec *progressRecord, st IntentState) error {
	if rec.Refused != nil {
		return nil
	}
	return p.refuse(ctx, rec, progressRefusal{Method: methodPost, Code: st.Code, Detail: st.Detail, At: st.AttemptedAt})
}

// refuse records r on the run and, unless Slack last refused the run's
// message for the same reason, accepts it on the run's Work as TypeRefused,
// derived from the message the run began with. Both commit together. A chain
// over its causal bounds is recorded by the host and leaves the run's record.
func (p *Projector) refuse(ctx context.Context, rec *progressRecord, r progressRefusal) error {
	was := rec.Refused
	rec.Refused = &r
	told := was != nil && was.Method == r.Method && was.Code == r.Code
	if !told && p.o.Log != nil {
		p.o.Log.Warn("slack refused a progress message", "namespace", p.o.Settings.Namespace, "work", rec.Work, "method", r.Method, "code", r.Code, "detail", r.Detail)
	}
	data, err := json.Marshal(Refused{Namespace: p.o.Settings.Namespace, Team: p.o.Settings.Team, Channel: rec.Channel, Thread: rec.Thread,
		Message: RefusedProgress, Method: r.Method, Code: r.Code, Detail: r.Detail})
	if err != nil {
		return err
	}
	e := domain.Event{Type: TypeRefused, Source: p.o.Settings.Namespace,
		DeliveryID: "refused/" + digest(p.o.Settings.Namespace, progressIntent(rec.Work, rec.Run), r.Method, r.Code, r.At.Format(time.RFC3339Nano))[:32],
		WorkID:     rec.Work, OccurredAt: r.At, ReceivedAt: p.o.Now().UTC(), Data: domain.Payload{Schema: SchemaRefused, Data: data}}
	err = p.transact(ctx, func(tx storage.Tx) error {
		if err := p.put(tx, progressKey(rec.Work, rec.Run), *rec); err != nil || told || p.o.Accept == nil {
			return err
		}
		err := p.o.Accept(tx, domain.ID(p.o.Settings.Scope), rec.Run, e)
		if errors.Is(err, inproc.ErrCausalLimit) {
			return nil
		}
		return err
	})
	if errors.Is(err, inproc.ErrCausalLimit) {
		return nil // the host's answer at commit: the record is kept
	}
	return err
}

// refusalWindow is how long doctor reports a refused progress message.
const refusalWindow = 24 * time.Hour

// progressRefusals are the runs whose progress message, or a change to it,
// Slack refused within refusalWindow.
type progressRefusals struct {
	runs int
	// last is the latest refusal, and work the Work it was for.
	last progressRefusal
	work domain.ID
}

// note says what was refused in a doctor item.
func (r progressRefusals) note() string {
	runs := "1 run"
	if r.runs != 1 {
		runs = strconv.Itoa(r.runs) + " runs"
	}
	return fmt.Sprintf("Slack refused the progress message of %s in the last day, last at %s for Work %s: %s answered %s",
		runs, r.last.At.UTC().Format(time.RFC3339), r.work, r.last.Method, saidOf(r.last.Code, r.last.Detail))
}

// refusals reads what doctor reports from the runs' records, so it stands
// after the pass that met a refusal, the run's end and a restart.
func (p *Projector) refusals(ctx context.Context) (progressRefusals, error) {
	var out progressRefusals
	err := storage.View(ctx, p.o.Store, p.o.Now(), func(tx storage.Tx) error {
		out = progressRefusals{}
		rows, err := tx.List(p.ns, "progress/")
		if err != nil {
			return err
		}
		for _, row := range rows {
			var rec progressRecord
			if json.Unmarshal(row.Value, &rec) != nil || rec.Refused == nil || p.o.Now().Sub(rec.Refused.At) > refusalWindow {
				continue
			}
			out.runs++
			if out.runs == 1 || rec.Refused.At.After(out.last.At) {
				out.last, out.work = *rec.Refused, rec.Work
			}
		}
		return nil
	})
	return out, err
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
	return p.transact(ctx, func(tx storage.Tx) error { return p.put(tx, progressKey(rec.Work, rec.Run), rec) })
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
	case p.o.Cancel == nil || !p.o.Settings.Progress:
		return nil
	case !p.o.Settings.MayStop(user):
		msg = "You are not one of the people who may stop this run."
	default:
		msg, err = p.cancel(ctx, v.Work, in.Container.ChannelID, user, at)
	}
	thread := in.Container.ThreadTS
	if thread == "" {
		thread = in.Container.MessageTS
	}
	if p.o.Settings.Projection.DryRun || msg == "" {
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
		if !ok || c != channel || string(w.ScopeID) != p.o.Settings.Scope || w.Kind != WorkKind {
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
