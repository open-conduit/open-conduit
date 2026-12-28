package integration_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// moveWork walks Work through states, each a legal transition.
func (e *slEnv) moveWork(id domain.ID, states ...domain.WorkState) {
	e.t.Helper()
	e.read(func(tx storage.Tx) error {
		for _, st := range states {
			w, err := tx.Work(id)
			if err != nil {
				return err
			}
			w.State = st
			if err := tx.PutWork(w, w.Revision); err != nil {
				return err
			}
		}
		return nil
	})
}

// progress is the conversation's progress messages in the thread: the
// app's messages laid out as a plan.
func (e *slEnv) progress(root string) []sl.Message {
	var out []sl.Message
	for _, m := range e.fake.Thread(slChannel, root) {
		if len(m.Blocks) > 0 && m.Blocks[0]["type"] == "plan" {
			out = append(out, m)
		}
	}
	return out
}

type shownTask struct{ Title, Status string }

func planOf(t *testing.T, m sl.Message) (string, []shownTask, bool) {
	t.Helper()
	raw, _ := json.Marshal(m.Blocks)
	var blocks []struct {
		Type     string      `json:"type"`
		Title    string      `json:"title"`
		Tasks    []shownTask `json:"tasks"`
		Elements []struct {
			ActionID string `json:"action_id"`
		} `json:"elements"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		t.Fatal(err)
	}
	stop := false
	for _, b := range blocks {
		for _, el := range b.Elements {
			stop = stop || el.ActionID == "oc_stop"
		}
	}
	return blocks[0].Title, blocks[0].Tasks, stop
}

// With progress on for every run at once (after_seconds 0), a run a person's
// message starts gets one message in the thread that follows the run from durable state: an eyes reaction on the
// message, a task per child Work and per approval it waits on, updated in
// place only when something changes, and its last state with a done
// reaction once it hands back. The next message starts the next run. Stop
// cancels the Work for a person the entry lists, and nobody else.
func TestSlackProgressMessageFollowsTheRun(t *testing.T) {
	e := newSlackEnv(t, `,"progress":{"enabled":true,"after_seconds":0,"stop":["slack:UALICE"]}`, sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
	e.sync()
	e.reconcile()
	e.route()
	w, _ := e.workFor(root)

	// Start: the queued run is shown, and the message gets eyes.
	if res := e.converge(); res.Progress == 0 {
		t.Fatalf("no progress message: %+v", res)
	}
	shown := e.progress(root)
	if len(shown) != 1 {
		t.Fatalf("progress messages: %+v", shown)
	}
	if title, _, stop := planOf(t, shown[0]); title != "Starting" || !stop {
		t.Fatalf("first plan: %q stop %v", title, stop)
	}
	if got := e.fake.Reactions(slChannel, root); !slices.Equal(got, []string{"eyes"}) {
		t.Fatalf("reactions: %v", got)
	}

	// Steps: a child Work and an approval it waits on.
	e.moveWork(w.ID, domain.WorkRunning)
	child := domain.Work{ID: "child/1", Kind: "fixture.investigation", ScopeID: slScope, Context: domain.Payload{Schema: "fixture.v1", Data: []byte(`{}`)}, State: domain.WorkReady, ParentID: w.ID, Display: &domain.WorkDisplay{Title: "Read the checkout traces"}}
	e.read(func(tx storage.Tx) error { return tx.PutWork(child, 0) })
	e.moveWork(child.ID, domain.WorkRunning)
	e.converge()
	title, tasks, _ := planOf(t, e.progress(root)[0])
	if title != "Working" || len(tasks) != 1 || tasks[0] != (shownTask{"Read the checkout traces", "in_progress"}) {
		t.Fatalf("plan with a child: %q %+v", title, tasks)
	}
	updates := e.fake.Updates()
	e.converge()
	if e.fake.Updates() != updates {
		t.Fatal("an unchanged plan was sent again")
	}
	e.moveWork(child.ID, domain.WorkCompleted)
	approval := true
	e.actions = func(context.Context, domain.ID, domain.ID) ([]extension.ActionOffer, error) {
		if !approval {
			return nil, nil
		}
		return []extension.ActionOffer{{Provider: "decisions", Action: extension.Action{ID: "answer", Label: "Approve or refuse fixture.deploy", Choices: []string{"approve", "refuse"}, Awaited: true}}}, nil
	}
	e.park(w.ID, "wait/approval")
	e.converge()
	title, tasks, _ = planOf(t, e.progress(root)[0])
	if title != "Waiting" || len(tasks) != 2 || tasks[0].Status != "complete" || tasks[1] != (shownTask{"Approve or refuse fixture.deploy", "in_progress"}) {
		t.Fatalf("plan waiting for approval: %q %+v", title, tasks)
	}

	// End: the approval is answered and the run hands back.
	approval = false
	e.read(func(tx storage.Tx) error {
		wt, err := tx.Wait("wait/approval")
		if err != nil {
			return err
		}
		wt.State = domain.WaitCancelled
		if err := tx.PutWait(wt, wt.Revision); err != nil {
			return err
		}
		cur, err := tx.Work(w.ID)
		if err != nil {
			return err
		}
		return tx.PutWait(domain.Wait{ID: "wait/thread", WorkID: w.ID, ExecutionID: wt.ExecutionID, State: domain.WaitActive,
			Match: domain.EventMatch{Keys: cur.CorrelationKeys, Types: []string{sl.TypeMessageHuman}}, CreatedAt: e.clock.Now(), UpdatedAt: e.clock.Now()}, 0)
	})
	e.converge()
	title, tasks, stop := planOf(t, e.progress(root)[0])
	if title != "Done" || stop || tasks[1].Status != "complete" {
		t.Fatalf("plan once handed back: %q %+v stop %v", title, tasks, stop)
	}
	if got := e.fake.Reactions(slChannel, root); !slices.Equal(got, []string{"white_check_mark"}) {
		t.Fatalf("reactions once handed back: %v", got)
	}

	// The next message is the next run, with its own message. (The
	// runtime would wake the thread's Wait with it; here the Wait is
	// released first and the message queued for the ready Work.)
	e.read(func(tx storage.Tx) error {
		wt, err := tx.Wait("wait/thread")
		if err != nil {
			return err
		}
		wt.State = domain.WaitCancelled
		return tx.PutWait(wt, wt.Revision)
	})
	e.moveWork(w.ID, domain.WorkReady)
	e.fake.Reply(slChannel, root, slAlice, "Any news?")
	e.sync()
	e.reconcile()
	e.route()
	e.converge()
	shown = e.progress(root)
	if len(shown) != 2 {
		t.Fatalf("the second run has no message of its own: %d", len(shown))
	}
	if title, tasks, _ := planOf(t, shown[1]); title != "Starting" || len(tasks) != 1 {
		t.Fatalf("second run's plan: %q %+v", title, tasks)
	}

	// Stop: refused for someone the entry doesn't list, taken for Alice.
	var cancelled []string
	e.cancel = func(_ context.Context, work domain.ID, expected domain.Revision, reason, key string) (domain.ID, error) {
		cur, _ := e.workFor(root)
		if work != w.ID || expected != cur.Revision {
			return "", storage.ErrConflict
		}
		cancelled = append(cancelled, reason+" "+key)
		e.moveWork(work, domain.WorkCancelled)
		return "cancel/1", nil
	}
	value := `{"w":"` + string(w.ID) + `"}`
	ctx := context.Background()
	if err := e.projector.Interact(ctx, e.fake.Press(slChannel, root, shown[1].TS, "UMALLORY", "oc_stop", value)); err != nil {
		t.Fatal(err)
	}
	if len(cancelled) != 0 {
		t.Fatal("someone the entry doesn't list stopped the run")
	}
	if err := e.projector.Interact(ctx, e.fake.Press(slChannel, root, shown[1].TS, slAlice, "oc_stop", value)); err != nil {
		t.Fatal(err)
	}
	if len(cancelled) != 1 || !strings.HasPrefix(cancelled[0], "stopped from Slack by slack:UALICE slack-stop/UALICE/") {
		t.Fatalf("cancellations: %v", cancelled)
	}
	eph := e.fake.Ephemerals()
	if len(eph) != 2 || !strings.Contains(eph[0].Text, "not one of the people") || eph[1].Text != "Stopped." {
		t.Fatalf("ephemerals: %+v", eph)
	}
	e.converge()
	shown = e.progress(root)
	if title, _, stop := planOf(t, shown[1]); title != "Stopped" || stop {
		t.Fatalf("stopped run's plan: %q stop %v", title, stop)
	}
	if title, _, _ := planOf(t, shown[0]); title != "Done" {
		t.Fatalf("the run the next message ended: %q", title)
	}
	replies := e.fake.Thread(slChannel, root)
	reply := replies[len(replies)-1]
	for _, m := range replies {
		if m.Text == "Any news?" {
			reply = m
		}
	}
	if got := e.fake.Reactions(slChannel, reply.TS); !slices.Equal(got, []string{"octagonal_sign"}) {
		t.Fatalf("stopped run's reactions: %v", got)
	}
	updates = e.fake.Updates()
	e.clock.t = e.clock.t.Add(time.Minute)
	e.converge()
	if e.fake.Updates() != updates {
		t.Fatal("a finished run's message was changed again")
	}
}

// Off by default: a conversation without progress on gets no progress
// message and no reaction, and a Stop press is not taken.
func TestSlackProgressIsOffByDefault(t *testing.T) {
	e := newSlackEnv(t, "", sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
	e.sync()
	e.reconcile()
	e.route()
	w, _ := e.workFor(root)
	e.moveWork(w.ID, domain.WorkRunning)
	if res := e.converge(); res.Progress != 0 || len(e.progress(root)) != 0 || len(e.fake.Reactions(slChannel, root)) != 0 {
		t.Fatalf("progress shown while off: %+v", res)
	}
	called := false
	e.cancel = func(context.Context, domain.ID, domain.Revision, string, string) (domain.ID, error) {
		called = true
		return "", nil
	}
	if err := e.projector.Interact(context.Background(), e.fake.Press(slChannel, root, root, slAlice, "oc_stop", `{"w":"`+string(w.ID)+`"}`)); err != nil || called {
		t.Fatalf("a Stop press was taken while progress is off: %v %v", err, called)
	}
}

// In a dry run nothing is written to Slack, and a run that has ended is
// retired all the same, so later passes don't read it again.
func TestSlackProgressDryRunRetiresEndedRuns(t *testing.T) {
	e := newSlackEnv(t, `,"projection":{"dry_run":true},"progress":{"enabled":true}`, sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
	e.sync()
	e.reconcile()
	e.route()
	w, _ := e.workFor(root)
	e.moveWork(w.ID, domain.WorkRunning)
	e.converge()
	e.moveWork(w.ID, domain.WorkCompleted)
	e.converge()
	if len(e.progress(root)) != 0 || len(e.fake.Reactions(slChannel, root)) != 0 {
		t.Fatal("a dry run wrote to Slack")
	}
	e.read(func(tx storage.Tx) error {
		rows, err := tx.List("slack.projection."+slProjectionNS(), "progress/")
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			t.Fatalf("progress records: %d", len(rows))
		}
		var rec struct{ Done bool }
		if err := json.Unmarshal(rows[0].Value, &rec); err != nil || !rec.Done {
			t.Fatalf("the ended run was not retired: %s", rows[0].Value)
		}
		return nil
	})
}

// A progress message deleted in Slack is not posted again and fails no pass:
// the reaction still follows the run, which is retired once it ends. The
// person's own message deleted too, there is nothing to react to.
func TestSlackProgressSurvivesDeletedMessages(t *testing.T) {
	for _, personToo := range []bool{false, true} {
		e := newSlackEnv(t, `,"progress":{"enabled":true,"after_seconds":0}`, sl.IngressOptions{})
		root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
		e.sync()
		e.reconcile()
		e.route()
		w, _ := e.workFor(root)
		e.converge()
		shown := e.progress(root)
		if len(shown) != 1 {
			t.Fatalf("progress messages: %+v", shown)
		}
		e.fake.Delete(slChannel, shown[0].TS)
		if personToo {
			e.fake.Delete(slChannel, root)
		}
		pass := func() {
			t.Helper()
			if res := e.converge(); len(res.Codes) != 0 {
				t.Fatalf("person's message deleted %v: %v", personToo, res.Codes)
			}
		}
		e.moveWork(w.ID, domain.WorkRunning)
		pass()
		e.moveWork(w.ID, domain.WorkCompleted)
		pass()
		calls := func() int {
			return e.fake.Calls("chat.update") + e.fake.Calls("reactions.add") + e.fake.Calls("reactions.remove")
		}
		before := calls()
		if e.fake.Calls("chat.update") != 1 {
			t.Fatalf("a deleted message was updated %d times", e.fake.Calls("chat.update"))
		}
		pass()
		if calls() != before || len(e.progress(root)) != 0 {
			t.Fatal("an ended run with a deleted message was written again")
		}
		if got := e.fake.Reactions(slChannel, root); !personToo && !slices.Equal(got, []string{"white_check_mark"}) {
			t.Fatalf("reactions: %v", got)
		}
		e.read(func(tx storage.Tx) error {
			rows, err := tx.List("slack.projection."+slProjectionNS(), "progress/")
			if err != nil {
				return err
			}
			var rec struct{ Done bool }
			if len(rows) != 1 || json.Unmarshal(rows[0].Value, &rec) != nil || !rec.Done {
				t.Fatalf("the ended run was not retired: %+v", rows)
			}
			return nil
		})
	}
}

// slProjectionNS is the projector's state namespace suffix for slNS, as
// the extension derives it.
func slProjectionNS() string {
	h := sha256.Sum256([]byte(strconv.Itoa(len(slNS)) + ":" + slNS + "|"))
	return hex.EncodeToString(h[:])[:16]
}

// say posts a person's reply in the thread, once the Work is ready for it,
// and routes it, returning its ts.
func (e *slEnv) say(work domain.ID, root, user, text string) string {
	e.t.Helper()
	e.moveWork(work, domain.WorkReady)
	ts := e.fake.Reply(slChannel, root, user, text)
	e.sync()
	e.reconcile()
	e.route()
	return ts
}

// fromApp are the app's messages in the thread.
func (e *slEnv) fromApp(root string) []string {
	var out []string
	for _, m := range e.fake.Thread(slChannel, root) {
		if m.BotID != "" {
			out = append(out, m.Text)
		}
	}
	return out
}

// startedThread is a thread with progress on and nothing else set, whose Work a
// person's message started.
func startedThread(t *testing.T, extra string) (*slEnv, string, domain.ID) {
	t.Helper()
	e := newSlackEnv(t, `,"progress":{"enabled":true}`+extra, sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
	e.sync()
	e.reconcile()
	e.route()
	w, _ := e.workFor(root)
	return e, root, w.ID
}

func (e *slEnv) wantReaction(ts, want string) {
	e.t.Helper()
	if got := e.fake.Reactions(slChannel, ts); !slices.Equal(got, []string{want}) {
		e.t.Fatalf("reactions: %v, want %s", got, want)
	}
}

// endWait cancels an active Wait.
func (e *slEnv) endWait(id domain.ID) {
	e.t.Helper()
	e.read(func(tx storage.Tx) error {
		wt, err := tx.Wait(id)
		if err != nil {
			return err
		}
		wt.State = domain.WaitCancelled
		return tx.PutWait(wt, wt.Revision)
	})
}

// waitOn parks work on a Wait ("wait/described") for a child's end that says
// what it is for, as the toolbelt's wait does.
func (e *slEnv) waitOn(work domain.ID, description string) {
	e.t.Helper()
	e.park(work, "wait/on")
	e.endWait("wait/on")
	e.read(func(tx storage.Tx) error {
		w, err := tx.Work(work)
		if err != nil {
			return err
		}
		old, err := tx.Wait("wait/on")
		if err != nil {
			return err
		}
		return tx.PutWait(domain.Wait{ID: "wait/described", WorkID: work, ExecutionID: old.ExecutionID, State: domain.WaitActive, Description: description,
			Match: domain.EventMatch{Keys: w.CorrelationKeys, Types: []string{"core.work.child.ended"}}, CreatedAt: e.clock.Now(), UpdatedAt: e.clock.Now()}, 0)
	})
}

// A person's message is reacted to on the first pass that sees its run live.
// A question answered within a minute gets the reaction and the answer, and
// people who go on talking while the agent stays silent get reactions only:
// the app writes nothing else in the thread.
func TestSlackProgressPostsNothingForAShortRun(t *testing.T) {
	e, root, work := startedThread(t, "")
	e.converge()
	e.wantReaction(root, "eyes")
	attempt := e.startAttempt(work)
	e.moveWork(work, domain.WorkRunning)
	e.clock.t = e.clock.t.Add(59 * time.Second)
	e.converge()
	e.finishAttempt(attempt, domain.WorkWaiting, "A slow query.")
	e.converge()
	e.wantReaction(root, "white_check_mark")

	for _, user := range []string{slBob, slAlice} {
		ts := e.say(work, root, user, "I'll look at the index.")
		e.converge()
		e.wantReaction(ts, "eyes")
		attempt = e.startAttempt(work)
		e.moveWork(work, domain.WorkRunning)
		e.converge()
		e.finishAttempt(attempt, domain.WorkWaiting, "")
		e.converge()
		e.wantReaction(ts, "white_check_mark")
	}
	e.clock.t = e.clock.t.Add(time.Hour)
	e.converge()
	if got := e.fromApp(root); !slices.Equal(got, []string{"A slow query."}) {
		t.Fatalf("the app wrote %q", got)
	}
}

// A run that has something to show gets its message on the next pass, well
// within its first minute: it handed work on, or waits on an approval or on
// something a Wait describes. A Wait nobody described is not something to
// show, nor a line of the plan once the message is there.
func TestSlackProgressPostsOnceThereIsSomethingToShow(t *testing.T) {
	due := time.Date(2026, 12, 25, 3, 52, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		do    func(*slEnv, domain.ID)
		title string
		tasks []shownTask
	}{
		"child Work": {func(e *slEnv, work domain.ID) {
			e.moveWork(work, domain.WorkRunning)
			e.handOff("child/1", work, "specialist", "Read the traces", domain.WorkRunning)
		}, "Working", []shownTask{{"Read the traces", "in_progress"}}},
		"an approval": {func(e *slEnv, work domain.ID) {
			e.actions = func(context.Context, domain.ID, domain.ID) ([]extension.ActionOffer, error) {
				return []extension.ActionOffer{{Provider: "decisions", Action: extension.Action{ID: "answer", Label: "Approve or refuse fixture.deploy", Choices: []string{"approve", "refuse"}, Awaited: true}}}, nil
			}
			e.park(work, "wait/approval")
		}, "Waiting", []shownTask{{"Approve or refuse fixture.deploy", "in_progress"}}},
		"a described wait": {func(e *slEnv, work domain.ID) { e.waitOn(work, "the checks on PR #137") },
			"Waiting", []shownTask{{"Waiting for the checks on PR #137", "in_progress"}}},
		"a wait described from until": {func(e *slEnv, work domain.ID) { e.waitOn(work, "until the deploy ends") },
			"Waiting", []shownTask{{"Waiting until the deploy ends", "in_progress"}}},
		"a hand-off waited on without a description": {func(e *slEnv, work domain.ID) {
			e.handOff("child/1", work, "specialist", "Read the traces", domain.WorkRunning)
			e.waitOn(work, extension.DueDescription(due))
		}, "Waiting for hand-offs", []shownTask{{"Read the traces", "in_progress"}}},
		"a wait nobody described": {func(e *slEnv, work domain.ID) { e.waitOn(work, extension.DueDescription(due)) }, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			e, root, work := startedThread(t, "")
			e.converge()
			if got := e.progress(root); len(got) != 0 {
				t.Fatalf("a message with nothing to show: %+v", got)
			}
			e.clock.t = e.clock.t.Add(5 * time.Second)
			c.do(e, work)
			e.converge()
			e.wantReaction(root, "eyes")
			shown := e.progress(root)
			if c.title == "" {
				if len(shown) != 0 {
					t.Fatalf("shown: %+v", shown)
				}
				e.clock.t = e.clock.t.Add(time.Minute)
				e.converge()
				if title, tasks, _ := planOf(t, e.progress(root)[0]); title != "Waiting" || len(tasks) != 1 || strings.Contains(tasks[0].Title, "until") {
					t.Fatalf("after a minute: %q %+v", title, tasks)
				}
				return
			}
			if len(shown) != 1 {
				t.Fatalf("progress messages: %+v", shown)
			}
			if title, tasks, _ := planOf(t, shown[0]); title != c.title || !slices.Equal(tasks, c.tasks) {
				t.Fatalf("plan: %q %+v", title, tasks)
			}
		})
	}
}

// A run with nothing to show gets its message once it has been going for a
// minute, and one that goes on after handing back has a minute of its own.
func TestSlackProgressPostsForALongRun(t *testing.T) {
	e, root, work := startedThread(t, "")
	attempt := e.startAttempt(work)
	e.moveWork(work, domain.WorkRunning)
	e.converge()
	e.finishAttempt(attempt, domain.WorkWaiting, "")
	e.converge()
	e.wantReaction(root, "white_check_mark")

	e.clock.t = e.clock.t.Add(time.Hour)
	e.moveWork(work, domain.WorkRunning)
	e.converge()
	e.wantReaction(root, "eyes")
	e.clock.t = e.clock.t.Add(59 * time.Second)
	e.converge()
	if got := e.progress(root); len(got) != 0 {
		t.Fatalf("within a minute of going on: %+v", got)
	}
	e.clock.t = e.clock.t.Add(time.Second)
	e.converge()
	if title, tasks, _ := planOf(t, e.progress(root)[0]); title != "Working" || !slices.Equal(tasks, []shownTask{{"Working", "in_progress"}}) {
		t.Fatalf("after a minute: %q %+v", title, tasks)
	}
	e.moveWork(work, domain.WorkWaiting)
	e.converge()
	shown := e.progress(root)
	if title, _, _ := planOf(t, shown[0]); len(shown) != 1 || title != "Done" {
		t.Fatalf("handed back: %q of %d", title, len(shown))
	}
	e.wantReaction(root, "white_check_mark")
}

// A run that fails with no progress message gets the cross and the failure
// reply, and no message that says it failed: whether a pass saw it live
// first or not, and however long it stays failed.
func TestSlackProgressPostsNoFailedMessage(t *testing.T) {
	for _, seen := range []bool{true, false} {
		e, root, work := startedThread(t, slFailureReplies)
		if seen {
			e.converge()
			e.wantReaction(root, "eyes")
		}
		x := e.failRun(work, domain.FailedOutcome(domain.FailureSecret, "secret resolution failed"))
		e.retry = func(context.Context, domain.ID) (inproc.RetryStatus, bool, error) {
			return inproc.RetryStatus{Execution: x, Failures: 1, Blocked: true, Exhausted: true}, true, nil
		}
		for range 2 {
			e.converge()
			e.wantReaction(root, "x")
			if got := e.fromApp(root); !slices.Equal(got, []string{"Connect a model: https://example.com/connect"}) {
				t.Fatalf("seen live %v: the app wrote %q", seen, got)
			}
			e.clock.t = e.clock.t.Add(time.Hour)
		}
	}
}

// The minute before a run gets its message starts over with each retry of an
// attempt that failed. So a run that keeps failing, though it is live between
// attempts for longer than that, ends with the cross and the failure reply
// alone, while an attempt that goes on gets the message, which changes to
// Failed when that attempt does.
func TestSlackProgressPostsNothingForARunThatOnlyRetries(t *testing.T) {
	refused := domain.Outcome{Kind: domain.OutcomeFailed, Summary: "raw provider error", Data: domain.Payload{Schema: "fixture.v1", Data: []byte(`{"reason":"auth"}`)}}
	for name, long := range map[string]bool{"every attempt is short": false, "the last goes on for a minute": true} {
		t.Run(name, func(t *testing.T) {
			e, root, work := startedThread(t, slFailureReplies)
			var next inproc.RetryStatus
			e.retry = func(context.Context, domain.ID) (inproc.RetryStatus, bool, error) { return next, true, nil }
			// pass moves the clock on by d, with a pass each second.
			pass := func(d time.Duration) {
				for range int(d / time.Second) {
					e.clock.t = e.clock.t.Add(time.Second)
					e.converge()
				}
			}
			// attempt runs for d and fails, to be tried again after retry.
			attempt := func(d, retry time.Duration) {
				x := e.startAttempt(work)
				e.moveWork(work, domain.WorkRunning)
				pass(d)
				e.failAttempt(x, refused)
				next = inproc.RetryStatus{Execution: x, Failures: next.Failures + 1, Blocked: true, EligibleAt: e.clock.Now().Add(retry)}
				e.converge()
			}
			due := func(retry time.Duration) {
				pass(retry)
				next = inproc.RetryStatus{Execution: next.Execution, Failures: next.Failures}
				pass(time.Second)
			}
			e.converge()
			attempt(2*time.Second, 5*time.Second)
			due(5 * time.Second)
			attempt(2*time.Second, time.Minute)
			due(time.Minute)
			if got := e.fromApp(root); len(got) != 0 {
				t.Fatalf("while it is tried again: the app wrote %q", got)
			}
			e.wantReaction(root, "eyes")

			if long {
				attempt(time.Minute, 10*time.Minute)
				shown := e.progress(root)
				if len(shown) != 1 {
					t.Fatalf("progress messages: %+v", shown)
				}
				if title, _, _ := planOf(t, shown[0]); title != "Failed" {
					t.Fatalf("plan: %q", title)
				}
				e.wantReaction(root, "x")
				return
			}
			told := func(when string) {
				t.Helper()
				e.wantReaction(root, "x")
				if got := e.fromApp(root); !slices.Equal(got, []string{"Reconnect your model."}) {
					t.Fatalf("%s: the app wrote %q", when, got)
				}
			}
			attempt(4*time.Second, 10*time.Minute)
			told("once it isn't tried again soon")
			// The last retry comes within a minute, so the run is live again.
			due(10 * time.Minute)
			e.wantReaction(root, "eyes")
			attempt(4*time.Second, 0)
			next.EligibleAt, next.Exhausted = time.Time{}, true
			e.converge()
			told("once its retries are spent")
		})
	}
}

// The reaction depends on nothing the progress message meets: Slack refusing
// the post, or losing its answer, leaves it on time. A post whose answer was
// lost is looked for once the run is over, changed to its last state when it
// is there, and not made again when it isn't.
func TestSlackProgressReactsWhateverBecomesOfTheMessage(t *testing.T) {
	for name, c := range map[string]struct {
		mode   string
		gone   bool
		titles []string
	}{
		"refused":           {"refuse:invalid_blocks", false, nil},
		"lost, and posted":  {"lost", false, []string{"Done"}},
		"lost, not posted":  {"lost", true, nil},
		"posted (no fault)": {"", false, []string{"Done"}},
	} {
		t.Run(name, func(t *testing.T) {
			e, root, work := startedThread(t, "")
			e.moveWork(work, domain.WorkRunning)
			e.handOff("child/1", work, "specialist", "Read the traces", domain.WorkRunning)
			e.fake.FailNextPost(c.mode)
			e.converge()
			e.wantReaction(root, "eyes")
			if c.gone {
				e.fake.Delete(slChannel, e.progress(root)[0].TS)
			}
			e.moveWork("child/1", domain.WorkCompleted)
			e.moveWork(work, domain.WorkCompleted)
			e.converge()
			e.wantReaction(root, "white_check_mark")
			e.clock.t = e.clock.t.Add(time.Minute)
			e.converge()
			e.converge()
			var titles []string
			for _, m := range e.progress(root) {
				title, _, _ := planOf(t, m)
				titles = append(titles, title)
			}
			if !slices.Equal(titles, c.titles) {
				t.Fatalf("progress messages: %q, want %q", titles, c.titles)
			}
			if rec := e.progressRecord(); rec["done"] != true {
				t.Fatalf("the ended run was not retired: %v", rec)
			}
		})
	}
}

// progressRecord is the one run's stored progress record.
func (e *slEnv) progressRecord() map[string]any {
	e.t.Helper()
	var rec map[string]any
	e.read(func(tx storage.Tx) error {
		rows, err := tx.List("slack.projection."+slProjectionNS(), "progress/")
		if err == nil && len(rows) != 1 {
			e.t.Fatalf("progress records: %d", len(rows))
		}
		if err == nil {
			err = json.Unmarshal(rows[0].Value, &rec)
		}
		return err
	})
	return rec
}

// A run whose message an earlier version posted at its start is followed by
// the version that would have waited: the message is changed in place, with
// the undescribed Wait it already lists open until that ends, to its last
// state.
func TestSlackProgressFollowsAMessagePostedBeforeAnUpgrade(t *testing.T) {
	e := newSlackEnv(t, `,"progress":{"enabled":true,"after_seconds":0}`, sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
	e.sync()
	e.reconcile()
	e.route()
	w, _ := e.workFor(root)
	e.waitOn(w.ID, extension.DueDescription(time.Date(2026, 12, 25, 3, 52, 0, 0, time.UTC)))
	e.converge()
	// As an earlier version left it: no since, and the Wait as a step.
	h := sha256.Sum256([]byte("4:wait|14:wait/described|"))
	rec := e.progressRecord()
	delete(rec, "since")
	rec["steps"] = []any{map[string]any{"id": hex.EncodeToString(h[:])[:16], "title": "Waiting for until 25 Dec 2026 03:52 UTC", "open": true}}
	e.read(func(tx storage.Tx) error {
		ns := "slack.projection." + slProjectionNS()
		rows, err := tx.List(ns, "progress/")
		if err != nil {
			return err
		}
		raw, _ := json.Marshal(rec)
		return tx.Put(ns, rows[0].Key, raw)
	})
	e.extra = `,"progress":{"enabled":true}`
	e.reopen()

	plan := func(title, status, reaction string) {
		t.Helper()
		e.converge()
		shown := e.progress(root)
		if len(shown) != 1 {
			t.Fatalf("progress messages: %+v", shown)
		}
		if got, tasks, _ := planOf(t, shown[0]); got != title || !slices.Equal(tasks, []shownTask{{"Waiting until 25 Dec 2026 03:52 UTC", status}}) {
			t.Fatalf("plan: %q %+v, want %q %s", got, tasks, title, status)
		}
		e.wantReaction(root, reaction)
	}
	plan("Waiting", "in_progress", "eyes")
	e.endWait("wait/described")
	e.moveWork(w.ID, domain.WorkRunning)
	plan("Working", "complete", "eyes")
	e.moveWork(w.ID, domain.WorkCompleted)
	plan("Done", "complete", "white_check_mark")
}

// doctor runs the Slack extension itself, as the daemon composes it, over the
// env's store and fake: pass is one projection pass, and check the doctor
// line. Each call is a daemon that has just started, so check reads only what
// was kept.
func (e *slEnv) doctor() (pass func(), check func() inproc.CheckResult) {
	e.t.Helper()
	x := sl.New()
	e.t.Cleanup(x.Stop)
	accept := func(tx storage.Tx, scope, parent domain.ID, ev domain.Event) (domain.AcceptedEvent, bool, error) {
		// As the host does: a parent is an accepted Event of the scope.
		if a, err := tx.Event(parent); err != nil || a.ScopeID != scope {
			return domain.AcceptedEvent{}, false, extension.ErrUnauthorized
		}
		ev.ID = domain.ID(protocol.EmittedEventID(ev.Source, ev.DeliveryID))
		return runtime.AcceptDerivedInTx(tx, e.clock.Now(), runtime.CausalLimits{MaxDepth: 32, PerMinute: 128}, scope, parent, ev)
	}
	root := func(tx storage.Tx, scope domain.ID, ev domain.Event) (domain.AcceptedEvent, bool, error) {
		ev.ID = domain.ID(protocol.EmittedEventID(ev.Source, ev.DeliveryID))
		return runtime.AcceptInTx(tx, scope, ev)
	}
	if err := x.Start(context.Background(), inproc.Host{Store: e.store, Now: e.clock.Now, AcceptDerivedInTx: accept, AcceptInTx: root,
		Actions: e.actions, Requests: e.requests, Act: e.act, Retry: e.retry,
		Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
			return map[string]string{sl.SecretBotToken: "xoxb-test"}, nil
		}}); err != nil {
		e.t.Fatal(err)
	}
	x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: slScope, Type: sl.Type, Name: "helpdesk",
		Connection: &protocol.ConnectionEntry{ID: "slack", Type: sl.Type, Config: json.RawMessage(`{"api_url":"` + e.fake.URL + `"}`), Secrets: []string{sl.SecretBotToken}},
		Config:     json.RawMessage(slExtensionConfigFor(e.channels, e.extra)), Secrets: []string{"signing"}}}})
	pass = func() {
		e.t.Helper()
		for _, task := range x.Tasks() {
			if task.Name == "projection" {
				if _, err := task.Plan(context.Background()); err != nil {
					e.t.Fatal(err)
				}
			}
		}
	}
	return pass, func() inproc.CheckResult { return x.Checks()[0].Run(context.Background(), protocol.CheckConfig{}) }
}

// refusals are what Work's history says Slack refused, as a person reads it.
func (e *slEnv) refusals(work domain.ID) []string {
	e.t.Helper()
	var out []string
	e.read(func(tx storage.Tx) error {
		w, err := tx.Work(work)
		if err != nil {
			return err
		}
		all, err := tx.WorkEvents(work, 0, 0)
		for _, a := range all {
			if a.Event.Type != sl.TypeRefused {
				continue
			}
			d, ok := sl.DescribeEvent(w, a.Event, nil, nil)
			if !ok || d.Validate() != nil {
				e.t.Fatalf("described as %+v: %v", d, d.Validate())
			}
			out = append(out, d.Summary)
		}
		return err
	})
	return out
}

// Slack refusing a run's progress message, or a change to it, is said in
// doctor and in the Work's history, with Slack's error and its detail
// (#1401). Doctor still says so passes later, once the run is over and after
// a restart, and stops a day on. The refusal is no input for the agent, what
// was refused isn't sent again, and the reaction and the reply arrive as they
// would have.
func TestSlackSaysWhenAProgressMessageIsRefused(t *testing.T) {
	const said = "unsupported block type: plan"
	for name, c := range map[string]struct {
		update  bool
		doctor  string
		history []string
	}{
		"the post":  {false, "chat.postMessage answered invalid_blocks (" + said + ")", []string{"Slack refused the progress message: invalid_blocks (" + said + ")"}},
		"an update": {true, "chat.update answered invalid_blocks (" + said + ")", []string{"Slack refused a change to the progress message: invalid_blocks (" + said + ")"}},
	} {
		t.Run(name, func(t *testing.T) {
			e, root, work := startedThread(t, "")
			pass, check := e.doctor()
			attempt := e.startAttempt(work)
			e.moveWork(work, domain.WorkRunning)
			e.handOff("child/1", work, "specialist", "Read the traces", domain.WorkRunning)
			if c.update {
				pass()
				if got := check(); strings.Contains(strings.Join(got.Items, "\n"), "refused") {
					t.Fatalf("doctor before a refusal: %+v", got)
				}
				e.fake.FailNextUpdate("refuse:invalid_blocks:" + said)
				e.moveWork("child/1", domain.WorkCompleted)
			} else {
				e.fake.FailNextPost("refuse:invalid_blocks:" + said)
			}
			pass()
			reported := func(when string) {
				t.Helper()
				got := check()
				if items := strings.Join(got.Items, "\n"); got.Status != inproc.CheckWarn || got.Code != "progress_refused" || !strings.Contains(items, c.doctor) || !strings.Contains(items, "of 1 run in the last day") || !strings.Contains(items, string(work)) {
					t.Fatalf("doctor %s: %+v", when, got)
				}
			}
			reported("after the refusal")
			e.wantReaction(root, "eyes")
			e.route()
			if q := e.queued(work); len(q) != 1 {
				t.Fatalf("queued for the agent: %v, want the person's message alone", q)
			}

			posts, updates := e.fake.Calls("chat.postMessage"), e.fake.Calls("chat.update")
			pass()
			pass()
			if p, u := e.fake.Calls("chat.postMessage"), e.fake.Calls("chat.update"); p != posts || u != updates {
				t.Fatalf("what Slack refused was sent again: %d posts and %d updates, had %d and %d", p, u, posts, updates)
			}
			reported("passes later")
			if got := e.refusals(work); !slices.Equal(got, c.history) {
				t.Fatalf("history: %q, want %q", got, c.history)
			}

			e.finishAttempt(attempt, domain.WorkCompleted, "A slow query.")
			pass()
			pass()
			e.wantReaction(root, "white_check_mark")
			e.reply(root, "A slow query.")
			want := 0
			if c.update {
				want = 1
			}
			shown := e.progress(root)
			if len(shown) != want {
				t.Fatalf("progress messages: %+v, want %d", shown, want)
			}
			if c.update {
				if title, _, _ := planOf(t, shown[0]); title != "Done" {
					t.Fatalf("the next change wasn't shown: %q", title)
				}
			}
			if rec := e.progressRecord(); rec["done"] != true {
				t.Fatalf("the ended run was not retired: %v", rec)
			}
			pass, check = e.doctor()
			pass()
			reported("after the run and a restart")
			if got := e.refusals(work); !slices.Equal(got, c.history) {
				t.Fatalf("history after the run: %q, want %q", got, c.history)
			}
			e.clock.t = e.clock.t.Add(25 * time.Hour)
			if got := check(); strings.Contains(strings.Join(got.Items, "\n"), "refused") {
				t.Fatalf("doctor a day on: %+v", got)
			}
		})
	}
}

// Slack refusing the last change of a run that is over leaves nothing to
// send: the run is retired, not tried again on every pass. A plan refused
// over and over for one reason is said once in the history.
func TestSlackProgressStopsAtARefusedChange(t *testing.T) {
	e, _, work := startedThread(t, "")
	e.moveWork(work, domain.WorkRunning)
	e.handOff("child/1", work, "specialist", "Read the traces", domain.WorkRunning)
	e.converge()
	e.fake.FailNextUpdate("refuse:invalid_blocks")
	e.moveWork("child/1", domain.WorkCompleted)
	e.converge()
	e.fake.FailNextUpdate("refuse:invalid_blocks")
	e.moveWork(work, domain.WorkCompleted)
	e.converge()
	e.converge()
	if n := e.fake.Calls("chat.update"); n != 2 {
		t.Fatalf("updates sent: %d, want one for each change", n)
	}
	if rec := e.progressRecord(); rec["done"] != true {
		t.Fatalf("the ended run was not retired: %v", rec)
	}
	e.route()
	if got := e.refusals(work); !slices.Equal(got, []string{"Slack refused a change to the progress message: invalid_blocks"}) {
		t.Fatalf("history: %q", got)
	}
}

// endTurn ends attempt as the runtime does for an agent that ended its turn
// with outcome data turn ("" for none): parked on a Wait for the thread's next
// message, or handed off with nothing to wake it.
func (e *slEnv) endTurn(attempt domain.ID, turn string, waits bool) {
	e.t.Helper()
	o := domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "replied"}
	if turn != "" {
		o.Data = domain.Payload{Schema: domain.TurnSchema, Data: []byte(turn)}
	}
	if !waits {
		e.endAttempt(attempt, domain.ExecutionHandoff, domain.WorkReady, o)
		return
	}
	o.Kind = domain.OutcomeWaiting
	e.endAttempt(attempt, domain.ExecutionParked, domain.WorkWaiting, o)
	e.read(func(tx storage.Tx) error {
		x, err := tx.Execution(attempt)
		if err != nil {
			return err
		}
		w, err := tx.Work(x.WorkID)
		if err != nil {
			return err
		}
		return tx.PutWait(domain.Wait{ID: "wait/" + attempt, WorkID: w.ID, ExecutionID: attempt, State: domain.WaitActive,
			Match: domain.EventMatch{Keys: w.CorrelationKeys, Types: []string{sl.TypeMessageHuman}}, CreatedAt: e.clock.Now(), UpdatedAt: e.clock.Now()}, 0)
	})
}

// A run that has handed back reads Done, ticked off, unless its last turn
// declared that it asks something of a person: then it waits for their reply.
// Waiting for the thread's next message asks nothing by itself, and nor does
// a status, whose meaning is for whoever declared it. The reaction is a tick
// either way.
func TestSlackProgressSaysDoneUnlessTheAgentAsked(t *testing.T) {
	const done, waiting = "Done", "Waiting for your reply"
	for name, c := range map[string]struct {
		turn  string
		waits bool
		title string
	}{
		"replied, declared done":            {`{"status":"done"}`, false, done},
		"replied, declared done and waits":  {`{"status":"done"}`, true, done},
		"waits and declares nothing":        {"", true, done},
		"hands off and declares nothing":    {"", false, done},
		"a status that asks for nothing":    {`{"status":"help"}`, true, done},
		"asked and waits":                   {`{"status":"help","asks":"an answer"}`, true, waiting},
		"asked and handed off":              {`{"status":"help","asks":"an answer"}`, false, waiting},
		"asked under a status of its own":   {`{"status":"needs-qa","asks":"a sign-off"}`, true, waiting},
		"asked for something with no words": {`{"status":"help","asks":" \n"}`, true, done},
	} {
		t.Run(name, func(t *testing.T) {
			e, root, work := startedThread(t, "")
			attempt := e.takeTurn(work)
			e.converge()
			e.clock.t = e.clock.t.Add(time.Minute)
			e.converge()
			e.endTurn(attempt, c.turn, c.waits)
			for _, when := range []string{"once over", "after a restart"} {
				e.converge()
				shown := e.progress(root)
				if len(shown) != 1 {
					t.Fatalf("%s: progress messages: %+v", when, shown)
				}
				if title, tasks, stop := planOf(t, shown[0]); title != c.title || stop || !slices.Equal(tasks, []shownTask{{c.title, "complete"}}) {
					t.Fatalf("%s: %q %+v stop %v, want %q", when, title, tasks, stop, c.title)
				}
				e.wantReaction(root, "white_check_mark")
				e.reopen()
			}

			if c.waits {
				// The runtime wakes the Wait with the next message
				// (TestDaemonSlackSaysDoneUnlessTheAgentAsked).
				return
			}
			// The person's next message begins the next run, so the one that
			// asked waits for nothing.
			next := e.write(root, "The one in Paris.")
			e.converge()
			if title, _, _ := planOf(t, e.progress(root)[0]); title != done {
				t.Fatalf("once answered: %q", title)
			}
			e.wantReaction(next[0], "eyes")
		})
	}
}

// A conversation that hands its task to a coding agent waits for it, and
// reads Done once that agent has finished and the conversation has said so.
func TestSlackProgressSaysDoneAfterAHandOff(t *testing.T) {
	e, root, work := startedThread(t, "")
	first := e.takeTurn(work)
	e.handOff("child/pr", work, "specialist", "Open the PR", domain.WorkRunning)
	e.endTurn(first, `{"status":"done"}`, false)
	want := func(when, title, task string) {
		t.Helper()
		e.converge()
		shown := e.progress(root)
		if len(shown) != 1 {
			t.Fatalf("%s: progress messages: %+v", when, shown)
		}
		if got, tasks, _ := planOf(t, shown[0]); got != title || !slices.Equal(tasks, []shownTask{{"Open the PR", task}}) {
			t.Fatalf("%s: %q %+v, want %q", when, got, tasks, title)
		}
	}
	want("handed on", "Waiting for hand-offs", "in_progress")
	e.moveWork("child/pr", domain.WorkCompleted)
	e.moveWork(work, domain.WorkRunning)
	want("told of the result", "Working", "complete")
	e.moveWork(work, domain.WorkReady)
	want("said so", "Done", "complete")
	e.wantReaction(root, "white_check_mark")
}
