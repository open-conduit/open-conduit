package integration_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// Slack refusing a message that no tool call is waiting on leaves the person
// it was for with nothing, so doctor says what was refused with Slack's error
// and its detail, passes later and after a restart, and stops a day on. So
// does the history of the Work it was for (#1403). It is no input for the
// agent, and what was refused isn't sent again.
func TestSlackSaysWhenAMessageIsRefused(t *testing.T) {
	const said = "a reason of Slack's"
	refusal := "refuse:msg_too_long:" + said
	for name, c := range map[string]struct {
		extra string
		// ready brings a message to the point of being sent, and returns the
		// Work it is for.
		ready func(e *slEnv, root string, work domain.ID) domain.ID
		what  string
		// method and code are of the refusal; the default is a post's.
		method, code string
	}{
		"an outcome's reply": {what: "reply", ready: func(e *slEnv, _ string, work domain.ID) domain.ID {
			e.finishAttempt(e.startAttempt(work), domain.WorkReady, "A slow query.")
			e.fake.FailNextPost(refusal)
			return work
		}},
		"a finished Work's reply": {what: "reply", ready: func(e *slEnv, _ string, work domain.ID) domain.ID {
			attempt := e.startAttempt(work)
			e.moveWork(work, domain.WorkRunning)
			e.finishAttempt(attempt, domain.WorkCompleted, "A slow query.")
			e.fake.FailNextPost(refusal)
			return work
		}},
		// Its attempt started on an Event of another scope, as one a wait for
		// another project's PR wakes does.
		"the reply of a run another scope's Event started": {what: "reply", ready: func(e *slEnv, _ string, work domain.ID) domain.ID {
			attempt := work + "/attempt/1"
			e.read(func(tx storage.Tx) error {
				if err := tx.PutScope(domain.Scope{ID: "other", Name: "other"}, 0); err != nil {
					return err
				}
				a, _, err := runtime.AcceptInTx(tx, "other", domain.Event{ID: "other/1", Type: "fixture.merged", Source: "fixture", DeliveryID: "1", OccurredAt: e.clock.Now(), ReceivedAt: e.clock.Now(),
					Data: domain.Payload{Schema: "fixture.v1", Data: []byte(`{}`)}})
				if err != nil {
					return err
				}
				if err := tx.PutExecution(domain.Execution{ID: attempt, WorkID: work, ExecutorBinding: "agent", Attempt: 1, State: domain.ExecutionPending, TriggerID: a.Event.ID}, 0); err != nil {
					return err
				}
				_, err = tx.Claim(attempt, "test", time.Hour)
				return err
			})
			e.finishAttempt(attempt, domain.WorkReady, "Merged.")
			e.fake.FailNextPost(refusal)
			return work
		}},
		"a failed run's reply": {extra: slFailureReplies, what: "failure reply", ready: func(e *slEnv, _ string, work domain.ID) domain.ID {
			x := e.failRun(work, domain.FailedOutcome(domain.FailureSecret, "secret resolution failed"))
			e.retry = func(context.Context, domain.ID) (inproc.RetryStatus, bool, error) {
				return inproc.RetryStatus{Execution: x, Failures: 1, Blocked: true, Exhausted: true}, true, nil
			}
			e.fake.FailNextPost(refusal)
			return work
		}},
		"an approval's prompt": {what: "prompt", ready: func(e *slEnv, _ string, work domain.ID) domain.ID {
			e.offerRequest(work, &requestFixture{state: extension.RequestOpen, responders: []string{"slack:" + slAlice}})
			e.fake.FailNextPost(refusal)
			return work
		}},
		"a child's prompt": {extra: `,"child_requests":true`, what: "prompt", ready: func(e *slEnv, _ string, work domain.ID) domain.ID {
			e.handOff("child/1", work, "specialist", "Deploy it", domain.WorkRunning, domain.WorkWaiting)
			e.offerRequest("child/1", &requestFixture{state: extension.RequestOpen, responders: []string{"slack:" + slAlice}})
			e.fake.FailNextPost(refusal)
			return "child/1"
		}},
		"a request message": {extra: `,"request_messages":{"enabled":true}`, what: "request message", ready: func(e *slEnv, _ string, _ domain.ID) domain.ID {
			e.scheduled("job/nightly", "agent")
			e.offerRequest("job/nightly", &requestFixture{state: extension.RequestOpen, responders: []string{"slack:" + slAlice}})
			e.fake.FailNextPost(refusal)
			return "job/nightly"
		}},
		// The call was told the reply would appear, so nobody hears otherwise.
		"a slack.reply left for a pass": {what: "reply", ready: func(e *slEnv, _ string, work domain.ID) domain.ID {
			e.fake.RateLimit("chat.postMessage", 1, 1)
			if out, err := e.slReplier(work, e.startAttempt(work))("r1", "A slow query."); err != nil || out["state"] != "pending" {
				e.t.Fatalf("rate-limited reply: %v %v", out, err)
			}
			e.clock.Add(2 * time.Second)
			e.fake.FailNextPost(refusal)
			return work
		}},
		"a slack.upload left for a pass": {extra: `,"uploads":{"media_types":["image/png"]}`, what: "upload", method: "files.completeUploadExternal", code: "is_archived", ready: func(e *slEnv, _ string, work domain.ID) domain.ID {
			w := domain.Work{ID: work, ScopeID: slScope}
			e.fake.FailNextComplete("refuse:internal_error")
			if out, err := slUploadCall(e.t, e, w, e.startAttempt(work))(sl.OpUpload, "u1", slFile(slPNG)); err != nil || out["state"] != "pending" {
				e.t.Fatalf("unconfirmed upload: %v %v", out, err)
			}
			e.clock.Add(31 * time.Second)
			e.fake.FailNextComplete("refuse:is_archived")
			return work
		}},
	} {
		t.Run(name, func(t *testing.T) {
			answer := "msg_too_long (" + said + ")"
			if c.code != "" {
				answer = c.code
			}
			method := "chat.postMessage"
			if c.method != "" {
				method = c.method
			}
			e, root, work := startedThread(t, c.extra)
			work = c.ready(e, root, work)
			before := e.queued(work)
			pass, check := e.doctor()
			pass()
			sent := e.fake.Calls(method)
			reported := func(when string) {
				t.Helper()
				got := check()
				items := strings.Join(got.Items, "\n")
				if got.Status != inproc.CheckWarn || got.Code != "messages_refused" || !strings.Contains(items, "Slack refused 1 message in the last day, last the "+c.what+" at ") ||
					!strings.Contains(items, "for Work "+string(work)+": "+method+" answered "+answer) {
					t.Fatalf("doctor %s: %+v", when, got)
				}
			}
			reported("after the pass that met it")
			pass()
			pass()
			reported("passes later")
			if got := e.fake.Calls(method); got != sent || sent == 0 {
				t.Fatalf("sent %d times, then %d", sent, got)
			}
			pass, check = e.doctor()
			pass()
			reported("after a restart")

			e.route()
			if got, want := e.refusals(work), []string{"Slack refused the " + c.what + ": " + answer}; !slices.Equal(got, want) {
				t.Fatalf("history: %q, want %q", got, want)
			}
			if got := e.queued(work); !slices.Equal(got, before) {
				t.Fatalf("queued for the agent: %v, had %v", got, before)
			}
			var xs []domain.Execution
			e.read(func(tx storage.Tx) error { var err error; xs, err = tx.ListExecutions(work); return err })
			cause := domain.ID("") // no attempt, or one another scope's Event started
			if len(xs) > 0 && !strings.HasPrefix(string(xs[len(xs)-1].TriggerID), "other/") {
				cause = xs[len(xs)-1].TriggerID
			}
			if got := e.events(sl.TypeRefused); len(got) != 1 || got[0].Event.CausationID != cause {
				t.Fatalf("refusals derived from %+v, want one from %q", got, cause)
			}

			e.clock.t = e.clock.t.Add(25 * time.Hour)
			if got := check(); strings.Contains(strings.Join(got.Items, "\n"), "refused") {
				t.Fatalf("doctor a day on: %+v", got)
			}
		})
	}
}

// A refused tool call is its agent's to correct, so doctor and the history
// say nothing of it.
func TestSlackLeavesARefusedCallToItsAgent(t *testing.T) {
	e, root, work := startedThread(t, `,"uploads":{"media_types":["image/png"]}`)
	attempt := e.startAttempt(work)
	var op *extension.OperationError
	e.fake.FailNextPost("refuse:msg_too_long")
	if _, err := e.slReplier(work, attempt)("r1", "A slow query."); !errors.As(err, &op) || op.Code != "slack_refused" {
		t.Fatalf("refused reply: %v", err)
	}
	e.fake.FailNextComplete("refuse:is_archived")
	if _, err := slUploadCall(t, e, domain.Work{ID: work, ScopeID: slScope}, attempt)(sl.OpUpload, "u1", slFile(slPNG)); !errors.As(err, &op) || op.Code != "slack_refused" {
		t.Fatalf("refused upload: %v", err)
	}
	pass, check := e.doctor()
	pass()
	pass()
	if got := check(); got.Status != inproc.CheckOK || strings.Contains(strings.Join(got.Items, "\n"), "refused") {
		t.Fatalf("doctor: %+v", got)
	}
	e.route()
	if got := e.refusals(work); len(got) != 0 {
		t.Fatalf("history: %q", got)
	}
	if got := e.fake.AgentReplies(slChannel, root); len(got) != 0 {
		t.Fatalf("posted: %+v", got)
	}
}

// Doctor counts what Slack refused and gives the latest, and says apart that
// a reply was refused and that a progress message was.
func TestSlackCountsRefusedMessages(t *testing.T) {
	e, root, work := startedThread(t, "")
	pass, check := e.doctor()
	e.clock.Add(2 * time.Minute) // long enough for a progress message
	e.fake.FailNextPost("refuse:invalid_blocks")
	pass()
	for _, code := range []string{"is_archived", "msg_too_long"} {
		e.clock.Add(time.Minute)
		e.finishAttempt(e.startAttempt(work), domain.WorkReady, "Answer: "+code)
		e.fake.FailNextPost("refuse:" + code)
		pass()
		e.fake.Reply(slChannel, root, slAlice, "Are you there?")
		e.reconcile()
		e.route()
	}
	items := strings.Join(check().Items, "\n")
	for _, want := range []string{"Slack refused 2 messages in the last day, last the reply at ", "chat.postMessage answered msg_too_long", "Slack refused the progress message of 1 run in the last day", "chat.postMessage answered invalid_blocks"} {
		if !strings.Contains(items, want) {
			t.Errorf("doctor lacks %q: %s", want, items)
		}
	}
}

// A failed run's reply under a binding's own name waits for the scope that
// name needs, as an outcome's does, rather than being lost with nobody told.
func TestSlackFailureReplyWaitsForTheIdentityScope(t *testing.T) {
	e, root, work := startedThread(t, slFailureReplies+`,"identities":[{"binding":"agent","username":"Steve"}]`)
	e.fake.SetScopes(slices.DeleteFunc(slices.Clone(sl.BotScopes), func(s string) bool { return s == sl.CustomizeScope }))
	x := e.failRun(work, domain.FailedOutcome(domain.FailureSecret, "secret resolution failed"))
	e.retry = func(context.Context, domain.ID) (inproc.RetryStatus, bool, error) {
		return inproc.RetryStatus{Execution: x, Failures: 1, Blocked: true, Exhausted: true}, true, nil
	}
	for range 2 {
		if res := e.converge(); res.Failed != 0 || !slices.Contains(res.Codes, "reply:identity_scope_missing") {
			t.Fatalf("without the scope: %+v", res)
		}
	}
	e.fake.SetScopes(nil)
	e.clock.Add(11 * time.Minute)
	e.converge()
	if got := e.fake.AgentReplies(slChannel, root); len(got) != 1 || got[0].Username != "Steve" {
		t.Fatalf("once it is granted: %+v", got)
	}
}
