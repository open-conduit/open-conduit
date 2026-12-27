package integration_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"

	sl "github.com/open-conduit/open-conduit/extensions/slack"
)

const (
	slHandOffs = "Waiting for hand-offs"
	slAsking   = `{"status":"help","asks":"an answer"}`
	slAnswered = `{"status":"done"}`
)

// handedOn is a conversation whose first turn handed a task to each of
// children, which are at work, and handed back without calling wait.
func handedOn(t *testing.T, extra string, children ...domain.ID) (*slEnv, string, domain.ID) {
	t.Helper()
	e, root, work := startedThread(t, extra)
	first := e.takeTurn(work)
	e.claimLineage(work)
	for _, c := range children {
		e.handOn(c, work)
	}
	e.endTurn(first, slAnswered, false)
	return e, root, work
}

// claimLineage gives work the key its children's news arrives on, as
// create_work does.
func (e *slEnv) claimLineage(work domain.ID) {
	e.t.Helper()
	e.read(func(tx storage.Tx) error {
		w, err := tx.Work(work)
		if err != nil {
			return err
		}
		w.CorrelationKeys = append(w.CorrelationKeys, domain.LineageKey(work))
		return tx.PutWork(w, w.Revision)
	})
}

// handOn gives work a child that is at work on its first turn.
func (e *slEnv) handOn(child, work domain.ID) {
	e.t.Helper()
	e.handOff(child, work, "agent", string(child), domain.WorkRunning)
	e.read(func(tx storage.Tx) error {
		_, err := tx.Claim(child+"/attempt/1", "test", time.Hour)
		return err
	})
}

// childEnds ends child's running turn and leaves its Work open in state. With
// a result, its parent is told, as the runtime tells it.
func (e *slEnv) childEnds(child domain.ID, state domain.WorkState, result string) {
	e.t.Helper()
	var parent, attempt domain.ID
	e.read(func(tx storage.Tx) error {
		w, err := tx.Work(child)
		if err != nil {
			return err
		}
		xs, err := tx.ListExecutions(child)
		for _, x := range xs {
			if x.State == domain.ExecutionRunning {
				attempt = x.ID
			}
		}
		parent = w.ParentID
		return err
	})
	turn := domain.TurnDeclaration{Status: "review"}
	if result != "" {
		turn.Result, _ = json.Marshal(result)
	}
	data, _ := json.Marshal(turn)
	ended, kind := domain.ExecutionHandoff, domain.OutcomeHandoff
	if state == domain.WorkWaiting {
		ended, kind = domain.ExecutionParked, domain.OutcomeWaiting
	}
	e.endAttempt(attempt, ended, state, domain.Outcome{Kind: kind, Summary: "handed back", Data: domain.Payload{Schema: domain.TurnSchema, Data: data}})
	if result == "" {
		return
	}
	data, _ = json.Marshal(domain.ChildReported{Work: string(child), Kind: "fixture.task", State: state, Status: turn.Status, Result: turn.Result})
	key := domain.LineageKey(parent)
	e.accept(domain.Event{ID: "child-reported/" + attempt, Type: domain.TypeChildReported, Source: domain.LineageSource, DeliveryID: "child-reported/" + string(attempt),
		CorrelationKey: &key, WorkID: parent, Data: domain.Payload{Schema: domain.SchemaChildReported, Data: data}})
}

func (e *slEnv) accept(ev domain.Event) {
	e.t.Helper()
	ev.OccurredAt, ev.ReceivedAt = e.clock.Now(), e.clock.Now()
	e.read(func(tx storage.Tx) error {
		_, _, err := runtime.AcceptInTx(tx, slScope, ev)
		return err
	})
}

// tell gives child something to start on, such as a check that failed.
func (e *slEnv) tell(child domain.ID, id string) {
	e.t.Helper()
	e.accept(domain.Event{ID: domain.ID(id), Type: "fixture.check.failed", Source: runtime.ManualSource, DeliveryID: id, WorkID: child, Data: domain.Payload{Schema: "fixture.v1", Data: []byte(`{}`)}})
	e.route()
}

// childWorks starts child's next turn: its parked attempt goes on, or a new one
// begins.
func (e *slEnv) childWorks(child domain.ID) {
	e.t.Helper()
	parked := false
	e.read(func(tx storage.Tx) error {
		xs, err := tx.ListExecutions(child)
		if err != nil {
			return err
		}
		x := xs[len(xs)-1]
		if parked = x.State == domain.ExecutionParked; !parked {
			return nil
		}
		if _, err := tx.Claim(x.ID, "test", time.Hour); err != nil {
			return err
		}
		_, err = runtime.ConsumeInputsInTx(tx, child, x.ID)
		return err
	})
	if !parked {
		e.takeTurn(child)
		return
	}
	e.moveWork(child, domain.WorkRunning)
}

// waitFor ends attempt's turn in a Wait for types.
func (e *slEnv) waitFor(work, attempt domain.ID, turn string, types ...string) {
	e.t.Helper()
	e.waitAbout(work, attempt, turn, "", types...)
}

// waitAbout is waitFor with what the Wait says it is for.
func (e *slEnv) waitAbout(work, attempt domain.ID, turn, about string, types ...string) {
	e.t.Helper()
	e.endTurn(attempt, turn, true)
	e.endWait("wait/" + attempt)
	e.read(func(tx storage.Tx) error {
		w, err := tx.Work(work)
		if err != nil {
			return err
		}
		return tx.PutWait(domain.Wait{ID: "wait/for/" + attempt, WorkID: work, ExecutionID: attempt, State: domain.WaitActive, Description: about,
			Match: domain.EventMatch{Keys: w.CorrelationKeys, Types: types}, CreatedAt: e.clock.Now(), UpdatedAt: e.clock.Now()}, 0)
	})
}

// wantPlan converges, then checks the thread's only progress message and the
// reaction on root.
func (e *slEnv) wantPlan(when, root, title, reaction string, tasks ...shownTask) {
	e.t.Helper()
	e.converge()
	shown := e.progress(root)
	if len(shown) != 1 {
		e.t.Fatalf("%s: progress messages: %+v", when, shown)
	}
	if got, gotTasks, _ := planOf(e.t, shown[0]); got != title || !slices.Equal(gotTasks, tasks) {
		e.t.Fatalf("%s: %q %+v, want %q %+v", when, got, gotTasks, title, tasks)
	}
	if got := e.fake.Reactions(slChannel, root); !slices.Equal(got, []string{reaction}) {
		e.t.Fatalf("%s: reactions %v, want %s", when, got, reaction)
	}
}

// A conversation whose agent has answered, or asked the person something, says
// so once the agent it handed the task to has reported back, though that
// agent's Work stays open for its follow-up. While the other agent works on
// that, the thread waits for the hand-off again, and then says what it said.
func TestSlackProgressIsOverOnceEveryHandOffHasReported(t *testing.T) {
	for name, c := range map[string]struct {
		child domain.WorkState
		turn  string
		waits bool
		title string
	}{
		"asked and waits":                       {domain.WorkReady, slAsking, true, "Waiting for your reply"},
		"asked and handed off":                  {domain.WorkReady, slAsking, false, "Waiting for your reply"},
		"answered and waits":                    {domain.WorkReady, slAnswered, true, "Done"},
		"answered and handed off":               {domain.WorkReady, slAnswered, false, "Done"},
		"answered, the other agent on its wait": {domain.WorkWaiting, slAnswered, true, "Done"},
	} {
		t.Run(name, func(t *testing.T) {
			e, root, work := handedOn(t, "", "child/pr")
			working, ticked := shownTask{"child/pr", "in_progress"}, shownTask{"child/pr", "complete"}
			e.wantPlan("handed on", root, slHandOffs, "eyes", working)
			e.childEnds("child/pr", c.child, "PR 7 is up")
			e.wantPlan("reported, not heard yet", root, slHandOffs, "eyes", working)
			e.route()
			e.wantPlan("about to hear it", root, "Starting", "eyes", ticked)
			attempt := e.takeTurn(work)
			e.wantPlan("hearing it", root, "Working", "eyes", ticked)
			e.endTurn(attempt, c.turn, c.waits)
			e.wantPlan("handed back", root, c.title, "white_check_mark", ticked)
			e.reopen()
			e.wantPlan("after a restart", root, c.title, "white_check_mark", ticked)

			e.moveWork("child/pr", domain.WorkReady)
			e.tell("child/pr", "check/1")
			e.wantPlan("a check failed", root, slHandOffs, "eyes", working)
			e.childWorks("child/pr")
			e.wantPlan("fixing it", root, slHandOffs, "eyes", working)
			e.childEnds("child/pr", c.child, "")
			e.wantPlan("fixed", root, c.title, "white_check_mark", ticked)
			e.moveWork("child/pr", domain.WorkRunning, domain.WorkCompleted)
			e.wantPlan("merged", root, c.title, "white_check_mark", ticked)
		})
	}
}

// The thread goes on waiting for hand-offs while an agent has yet to report,
// is held up on a request, or is what the conversation's own Wait is for.
func TestSlackProgressWaitsForHandOffsStillOpen(t *testing.T) {
	news := []string{domain.TypeChildEnded, domain.TypeChildReported}
	const done, tick = "Done", "white_check_mark"
	for name, c := range map[string]struct {
		extra    string
		do       func(e *slEnv, work domain.ID)
		title    string
		reaction string
		tasks    []shownTask
	}{
		"it handed back without a result": {"", func(e *slEnv, _ domain.ID) {
			e.childEnds("a", domain.WorkReady, "")
		}, slHandOffs, "eyes", []shownTask{{"a", "in_progress"}, {"b", "complete"}}},
		"one of two has reported": {"", func(*slEnv, domain.ID) {},
			slHandOffs, "eyes", []shownTask{{"a", "in_progress"}, {"b", "complete"}}},
		"waits for more from those that reported": {"", func(e *slEnv, work domain.ID) {
			e.childEnds("a", domain.WorkReady, "a's answer")
			e.route()
			e.waitFor(work, e.takeTurn(work), slAnswered, news...)
		}, slHandOffs, "eyes", []shownTask{{"a", "in_progress"}, {"b", "in_progress"}}},
		"waits for more from them or a message": {"", func(e *slEnv, work domain.ID) {
			e.childEnds("a", domain.WorkReady, "a's answer")
			e.route()
			e.waitFor(work, e.takeTurn(work), slAnswered, append([]string{sl.TypeMessageHuman}, news...)...)
		}, done, tick, []shownTask{{"a", "complete"}, {"b", "complete"}}},
		"reported, then asked for an approval": {`,"child_requests":true`, func(e *slEnv, work domain.ID) {
			e.childEnds("a", domain.WorkWaiting, "a's answer")
			e.route()
			e.endTurn(e.takeTurn(work), slAnswered, false)
			e.requests = func(_ context.Context, _, on domain.ID) ([]extension.RequestOffer, error) {
				if on != "a" {
					return nil, nil
				}
				return []extension.RequestOffer{{Provider: "decisions", Request: extension.Request{ID: "r1", Label: "Deploy", State: extension.RequestOpen}}}, nil
			}
		}, slHandOffs, "eyes", []shownTask{{"a", "in_progress"}, {"agent asks: Deploy", "in_progress"}, {"b", "complete"}}},
		"reported, then failed for good": {"", func(e *slEnv, work domain.ID) {
			e.failAfterReport(work, inproc.RetryStatus{Blocked: true, Exhausted: true})
		}, done, tick, []shownTask{{"a", "complete"}, {"b", "complete"}}},
		"reported, then failed and is tried again": {"", func(e *slEnv, work domain.ID) {
			e.failAfterReport(work, inproc.RetryStatus{Blocked: true, EligibleAt: e.clock.Now().Add(10 * time.Second)})
		}, slHandOffs, "eyes", []shownTask{{"a", "in_progress"}, {"b", "complete"}}},
	} {
		t.Run(name, func(t *testing.T) {
			e, root, work := handedOn(t, c.extra, "a", "b")
			e.wantPlan("handed on", root, slHandOffs, "eyes", shownTask{"a", "in_progress"}, shownTask{"b", "in_progress"})
			e.childEnds("b", domain.WorkReady, "b's answer")
			e.route()
			e.endTurn(e.takeTurn(work), slAnswered, false)
			c.do(e, work)
			e.wantPlan(name, root, c.title, c.reaction, c.tasks...)
		})
	}
}

// failAfterReport has child a report, then fail the turn its next input began,
// with retry what the host does about it.
func (e *slEnv) failAfterReport(work domain.ID, retry inproc.RetryStatus) {
	e.t.Helper()
	e.childEnds("a", domain.WorkReady, "a's answer")
	e.route()
	e.endTurn(e.takeTurn(work), slAnswered, false)
	e.tell("a", "check/1")
	retry.Execution = e.failRun("a", domain.FailedOutcome(domain.FailureSecret, "secret resolution failed"))
	e.retry = func(_ context.Context, on domain.ID) (inproc.RetryStatus, bool, error) {
		return retry, on == "a", nil
	}
}

// childFails fails child's running turn, with retry what the host does about it.
func (e *slEnv) childFails(child domain.ID, retry inproc.RetryStatus) {
	e.t.Helper()
	retry.Execution = e.failAttempt(child+"/attempt/1", domain.FailedOutcome(domain.FailureSecret, "secret resolution failed"))
	e.childRetry(child, retry)
}

// childRetry has the host say retry of child's latest attempt, and of any
// other Work's what it said before.
func (e *slEnv) childRetry(child domain.ID, retry inproc.RetryStatus) {
	before := e.retry
	e.retry = func(ctx context.Context, on domain.ID) (inproc.RetryStatus, bool, error) {
		if on == child || before == nil {
			return retry, on == child, nil
		}
		return before(ctx, on)
	}
}

const slHandOffFailed = "Hand-off failed"

var slSpent = inproc.RetryStatus{Blocked: true, Exhausted: true}

// A hand-off whose run failed for good before it reported anything is said to
// have failed, however the conversation's own agent ended its turn. Once
// somebody retries it, the thread waits for it again.
func TestSlackProgressSaysAHandOffFailed(t *testing.T) {
	news := []string{domain.TypeChildEnded, domain.TypeChildReported}
	child, person := shownTask{"child", "in_progress"}, append([]string{sl.TypeMessageHuman}, news...)
	for name, c := range map[string]struct {
		turn  string
		types []string // of the Wait it ends its turn in, if any
		about string   // what that Wait says it is for
	}{
		"handed off":                              {slAnswered, nil, ""},
		"asked and handed off":                    {slAsking, nil, ""},
		"waits for the thread":                    {slAnswered, []string{sl.TypeMessageHuman}, ""},
		"waits for the child":                     {slAnswered, news, ""},
		"waits for the child, and says so":        {slAnswered, news, "the specialist's answer"},
		"waits for the child or the next message": {slAnswered, person, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e, root, work := startedThread(t, "")
			first := e.takeTurn(work)
			e.handOn("child", work)
			if c.types == nil {
				e.endTurn(first, c.turn, false)
			} else {
				e.waitAbout(work, first, c.turn, c.about, c.types...)
			}
			title, waiting, lost := slHandOffs, []shownTask{child}, []shownTask{{"child", "error"}}
			if c.about != "" {
				title = "Waiting"
				waiting = append(waiting, shownTask{"Waiting for " + c.about, "in_progress"})
				lost = append(lost, shownTask{"Waiting for " + c.about, "error"})
			}
			e.wantPlan("handed on", root, title, "eyes", waiting...)

			e.childFails("child", inproc.RetryStatus{Blocked: true, EligibleAt: e.clock.Now().Add(30 * time.Second)})
			e.wantPlan("tried again soon", root, title, "eyes", waiting...)
			spent := slSpent
			spent.Execution = "child/attempt/1"
			e.childRetry("child", spent)
			e.wantPlan("retries spent", root, slHandOffFailed, "x", lost...)
			e.reopen()
			e.wantPlan("after a restart", root, slHandOffFailed, "x", lost...)

			e.tell("child", "retry/1")
			e.childRetry("child", inproc.RetryStatus{Execution: "child/attempt/1"})
			e.wantPlan("retried", root, title, "eyes", waiting...)
			e.childWorks("child")
			e.wantPlan("working again", root, title, "eyes", waiting...)
		})
	}
}

// A failed hand-off is marked in the plan without calling the run failed while
// something else goes on: the runtime carries on with the child by itself, a
// person can still answer it, another agent is at work, or the conversation's
// own agent is.
func TestSlackProgressGoesOnBesideAFailedHandOff(t *testing.T) {
	for name, c := range map[string]struct {
		extra string
		do    func(e *slEnv, work domain.ID)
		title string
		tasks []shownTask
	}{
		"held at a usage limit": {"", func(e *slEnv, _ domain.ID) {
			e.childEnds("b", domain.WorkReady, "b's answer")
			e.route()
			e.holdWork("a", &inproc.HoldStatus{Kind: inproc.HoldUsageLimit, At: e.clock.Now(), Until: e.clock.Now().Add(time.Hour)}, new(int))
		}, slHandOffs, []shownTask{{"a", "in_progress"}, {"b", "complete"}}},
		"an open request": {`,"child_requests":true`, func(e *slEnv, _ domain.ID) {
			e.childFails("b", slSpent)
			e.requests = func(_ context.Context, _, on domain.ID) ([]extension.RequestOffer, error) {
				if on != "a" {
					return nil, nil
				}
				return []extension.RequestOffer{{Provider: "decisions", Request: extension.Request{ID: "r1", Label: "Deploy", State: extension.RequestOpen}}}, nil
			}
		}, slHandOffs, []shownTask{{"a", "in_progress"}, {"agent asks: Deploy", "in_progress"}, {"b", "error"}}},
		"another agent at work": {"", func(*slEnv, domain.ID) {},
			slHandOffs, []shownTask{{"a", "error"}, {"b", "in_progress"}}},
		"its own agent at work": {"", func(e *slEnv, work domain.ID) {
			e.childEnds("b", domain.WorkReady, "b's answer")
			e.route()
			e.takeTurn(work)
		}, "Working", []shownTask{{"a", "error"}, {"b", "complete"}}},
	} {
		t.Run(name, func(t *testing.T) {
			e, root, work := handedOn(t, c.extra, "a", "b")
			e.wantPlan("handed on", root, slHandOffs, "eyes", shownTask{"a", "in_progress"}, shownTask{"b", "in_progress"})
			e.childFails("a", slSpent)
			c.do(e, work)
			e.wantPlan(name, root, c.title, "eyes", c.tasks...)
		})
	}
}

// A conversation that waits only for more from an agent that had reported, and
// has failed for good since, isn't shown waiting for it.
func TestSlackProgressSaysAHandOffFailedThatMoreWasWantedFrom(t *testing.T) {
	e, root, work := handedOn(t, "", "a")
	e.childEnds("a", domain.WorkReady, "a's answer")
	e.route()
	e.waitFor(work, e.takeTurn(work), slAnswered, domain.TypeChildEnded, domain.TypeChildReported)
	e.wantPlan("wants more", root, slHandOffs, "eyes", shownTask{"a", "in_progress"})
	e.tell("a", "check/1")
	spent := slSpent
	spent.Execution = e.failRun("a", domain.FailedOutcome(domain.FailureSecret, "secret resolution failed"))
	e.childRetry("a", spent)
	e.wantPlan("failed since", root, slHandOffFailed, "x", shownTask{"a", "error"})
}

// A hand-off that failed before any pass saw the run is shown too: the cross
// alone would read as the conversation's own agent failing. The people who may
// stop the run still can, since it isn't over.
func TestSlackProgressPostsForAHandOffThatFailedAtOnce(t *testing.T) {
	e := newSlackEnv(t, `,"progress":{"enabled":true,"stop":["slack:`+slAlice+`"]}`, sl.IngressOptions{})
	e.converge() // progress is on before the message is written
	root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
	e.sync()
	e.reconcile()
	e.route()
	w, _ := e.workFor(root)
	first := e.takeTurn(w.ID)
	e.handOn("a", w.ID)
	e.endTurn(first, slAnswered, false)
	e.childFails("a", slSpent)
	e.wantPlan("failed at once", root, slHandOffFailed, "x", shownTask{"a", "error"})
	if _, _, stop := planOf(t, e.progress(root)[0]); !stop {
		t.Fatal("no Stop button on a run that isn't over")
	}
}

// childFailsForGood fails child's running turn with its retries spent, and tells
// its parent, as the runtime does.
func (e *slEnv) childFailsForGood(child, parent domain.ID) {
	e.t.Helper()
	e.childFails(child, slSpent)
	data, _ := json.Marshal(domain.ChildFailed{Work: string(child), Kind: "fixture.task", State: domain.WorkReady, Summary: "secret resolution failed"})
	key, delivery := domain.LineageKey(parent), "child-failed/"+string(child)
	e.accept(domain.Event{ID: domain.ID(delivery), Type: domain.TypeChildFailed, Source: domain.LineageSource, DeliveryID: delivery,
		CorrelationKey: &key, WorkID: parent, Data: domain.Payload{Schema: domain.SchemaChildFailed, Data: data}})
}

// The conversation's agent is told that a hand-off failed. Once it has taken
// that in, the thread shows how its own turn ended, with the hand-off marked as
// failed, unless all it does is wait for the child again. A retry has the thread
// wait for the hand-off, and the person's next message leaves it as it was.
func TestSlackProgressFollowsTheAgentThatHeardItsHandOffFailed(t *testing.T) {
	failed, working := shownTask{"a", "error"}, shownTask{"a", "in_progress"}
	for name, c := range map[string]struct {
		turn            string
		waits           []string
		title, reaction string
	}{
		"did the task another way": {slAnswered, nil, "Done", "white_check_mark"},
		"asked what to do":         {slAsking, nil, "Waiting for your reply", "white_check_mark"},
		"waits for the child":      {slAnswered, []string{domain.TypeChildEnded}, slHandOffFailed, "x"},
	} {
		t.Run(name, func(t *testing.T) {
			e, root, work := handedOn(t, "", "a")
			e.wantPlan("handed on", root, slHandOffs, "eyes", working)
			e.childFailsForGood("a", work)
			e.route()
			e.wantPlan("about to hear it", root, "Starting", "eyes", failed)
			attempt := e.takeTurn(work)
			e.wantPlan("hearing it", root, "Working", "eyes", failed)
			if c.waits == nil {
				e.endTurn(attempt, c.turn, false)
			} else {
				e.waitFor(work, attempt, c.turn, c.waits...)
			}
			e.wantPlan("heard", root, c.title, c.reaction, failed)
			e.reopen()
			e.wantPlan("after a restart", root, c.title, c.reaction, failed)
			if c.waits == nil {
				next := e.write(root, "Thanks. And the other one?")
				e.wantPlan("written to", root, "Done", "white_check_mark", failed)
				e.wantReaction(next[0], "eyes")
				return
			}
			e.tell("a", "retry/1")
			e.childRetry("a", inproc.RetryStatus{Execution: "a/attempt/1"})
			e.wantPlan("retried", root, slHandOffs, "eyes", working)
		})
	}
}

// An agent that waits for the thread alone hasn't read the news of the failure,
// though it is queued for its next turn, so nobody has said it: the thread does.
func TestSlackProgressSaysAHandOffFailedThatItsAgentHasNotRead(t *testing.T) {
	e, root, work := startedThread(t, "")
	first := e.takeTurn(work)
	e.claimLineage(work)
	e.handOn("a", work)
	e.endTurn(first, slAnswered, true)
	e.wantPlan("handed on", root, slHandOffs, "eyes", shownTask{"a", "in_progress"})
	e.childFailsForGood("a", work)
	// The Wait stays as it is while the news is queued.
	e.moveWork(work, domain.WorkReady)
	e.route()
	e.moveWork(work, domain.WorkRunning, domain.WorkWaiting)
	e.wantPlan("not read", root, slHandOffFailed, "x", shownTask{"a", "error"})
}

// The person's next message after a failed hand-off begins a run of its own,
// and the one before it stays shown as it ended. While the conversation's agent
// is on a Wait the message doesn't end, it is queued instead
// (TestDaemonSlackSaysTheHandOffFailedUntilItIsRetried).
func TestSlackProgressTakesAMessageAfterAFailedHandOff(t *testing.T) {
	failed, working := shownTask{"a", "error"}, shownTask{"a", "in_progress"}
	e, root, work := handedOn(t, "", "a")
	e.wantPlan("handed on", root, slHandOffs, "eyes", working)
	e.childFails("a", slSpent)
	e.wantPlan("failed", root, slHandOffFailed, "x", failed)
	next := e.write(root, "Do it yourself, then.")
	e.wantPlan("written to", root, slHandOffFailed, "x", failed)
	e.wantReaction(next[0], "eyes")
	e.endTurn(e.takeTurn(work), slAnswered, false)
	e.wantPlan("answered", root, slHandOffFailed, "x", failed)
	e.wantReaction(next[0], "white_check_mark")
}
