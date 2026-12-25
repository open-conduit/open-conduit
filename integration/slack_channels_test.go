package integration_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
)

// Work keeps its thread when the thread's channel is taken off the entry's
// list, and nothing more goes there (#1351): not what it said, a file whose
// share was in doubt, a question, or a change to its progress message or
// reaction. Once the channel is back, what still stands is shown, the open
// question and how the run ended, and what went unsaid stays so.
func TestSlackPostsNothingInAChannelTakenAway(t *testing.T) {
	const kept = "C0KEPT"
	e := newSlackEnvWith(t, `,"progress":{"enabled":true,"after_seconds":0},"uploads":{"media_types":["image/png"]}`, sl.IngressOptions{}, []string{slChannel, kept},
		[]domain.Binding{{Name: "agent", Executor: "fixture"}}, []domain.Route{{Name: "threads", Handler: "slack", Binding: "agent", ActivePolicy: "queue"}})
	ran, asks, stays := e.fake.Post(slChannel, slAlice, "The login page looks broken"), e.fake.Post(slChannel, slAlice, "Please deploy 1.2"), e.fake.Post(kept, slAlice, "Any news?")
	e.sync()
	e.reconcile()
	e.route()
	var held domain.ID
	e.actions = func(_ context.Context, _, work domain.ID) ([]extension.ActionOffer, error) {
		if work != held {
			return nil, nil
		}
		return []extension.ActionOffer{{Provider: "decisions", Action: extension.Action{ID: "answer", Label: "Approve the deploy", Choices: []string{"approve", "refuse"}}}}, nil
	}
	e.converge() // the progress messages and reactions
	w, _ := e.workFor(ran)
	attempt := e.startAttempt(w.ID)
	call := slUploadCall(t, e, w, attempt)
	e.fake.FailNextComplete("refuse:" + slackFaults[0])
	if out, err := call(sl.OpUpload, "shot", slFile(slPNG)); err != nil || out["state"] != "pending" {
		t.Fatalf("an upload in doubt: %v %v", out, err)
	}
	said := func(root string) (texts []string) {
		for _, m := range e.fake.Thread(slChannel, root)[1:] {
			texts = append(texts, m.Text)
		}
		return texts
	}
	was, wasAsked, reactions := said(ran), said(asks), e.fake.Reactions(slChannel, ran)
	if len(was) != 1 || len(reactions) != 1 {
		t.Fatalf("before: %q, reactions %v", was, reactions)
	}

	e.channels = []string{kept}
	e.reopen()
	call = slUploadCall(t, e, w, attempt)
	var op *extension.OperationError
	for name, input := range map[string]string{sl.OpReply: `{"text":"Found it."}`, sl.OpUpload: slFile(slPNG + "a"), sl.OpThread: `{}`} {
		if _, err := call(name, name, input); !errors.As(err, &op) || op.Code != sl.CodeUnwatched {
			t.Errorf("%s: %v", name, err)
		}
	}
	e.finishAttempt(attempt, domain.WorkReady, "Fixed the login page.")
	other, _ := e.workFor(asks)
	held = other.ID
	e.park(held, "wait/deploy")
	var third domain.Work
	for _, w := range e.works() {
		if w.CorrelationKeys[0].ExternalID == sl.ThreadKey(kept, stays) {
			third = w
		}
	}
	e.finishAttempt(e.startAttempt(third.ID), domain.WorkReady, "None yet.")
	updates, reads := e.fake.Updates(), e.fake.Calls("conversations.replies")
	e.clock.Add(31 * time.Second)
	// The reply and the upload end there; the channel that stays is served.
	if res := e.converge(); res.Posted != 1 || res.Failed != 2 || len(res.Codes) != 0 || len(e.fake.AgentReplies(kept, stays)) != 2 {
		t.Fatalf("the pass after: %+v", res)
	}
	if res := e.converge(); res.Posted+res.Failed != 0 {
		t.Fatalf("they were tried again: %+v", res)
	}
	if got := said(ran); !slices.Equal(got, was) || !slices.Equal(e.fake.Reactions(slChannel, ran), reactions) || len(e.fake.Uploads(slChannel, ran)) != 0 {
		t.Fatalf("the thread changed: %q, reactions %v", got, e.fake.Reactions(slChannel, ran))
	}
	if n := e.fake.Calls("conversations.replies") - reads; n != 0 {
		t.Fatalf("the thread was read %d times for the upload in doubt", n)
	}
	if got := said(asks); !slices.Equal(got, wasAsked) {
		t.Fatalf("prompted: %q", got)
	}
	if n := e.fake.Updates() - updates; n != 1 {
		t.Fatalf("%d messages were changed, want the kept channel's alone", n)
	}

	e.channels = []string{slChannel, kept}
	e.reopen()
	e.converge()
	if got := said(asks); len(got) != len(wasAsked)+1 {
		t.Fatalf("the open question was not asked once the channel came back: %q", got)
	}
	if got := said(ran); len(got) != 1 || slices.Equal(e.fake.Reactions(slChannel, ran), reactions) || len(e.fake.Uploads(slChannel, ran)) != 0 {
		t.Fatalf("the ended run's thread: %q, reactions %v", got, e.fake.Reactions(slChannel, ran))
	}
}

// A prompt already in a channel that is taken away isn't changed when its
// request settles. It says how the request ended once the channel is back.
func TestSlackClosesAPromptOnceItsChannelIsBack(t *testing.T) {
	const other = "C0KEPT"
	e := newSlackEnvWith(t, "", sl.IngressOptions{}, []string{slChannel, other},
		[]domain.Binding{{Name: "agent", Executor: "fixture"}}, []domain.Route{{Name: "threads", Handler: "slack", Binding: "agent", ActivePolicy: "queue"}})
	root := e.fake.Post(slChannel, slAlice, "Please deploy 1.2")
	e.sync()
	e.reconcile()
	e.route()
	w, _ := e.workFor(root)
	state := extension.RequestOpen
	e.requests = func(context.Context, domain.ID, domain.ID) ([]extension.RequestOffer, error) {
		return []extension.RequestOffer{{Provider: "decisions", Request: extension.Request{ID: "ask/1", Label: "Approve or refuse", Action: "answer", Responders: []string{"slack"}, State: state}}}, nil
	}
	e.actions = func(context.Context, domain.ID, domain.ID) ([]extension.ActionOffer, error) {
		if state != extension.RequestOpen {
			return nil, nil
		}
		return []extension.ActionOffer{{Provider: "decisions", Action: extension.Action{ID: "answer", Label: "Approve or refuse", Choices: []string{"approve", "refuse"}}}}, nil
	}
	e.park(w.ID, "wait/1")
	if res := e.converge(); res.Posted != 1 {
		t.Fatalf("prompt: %+v", res)
	}
	state = extension.RequestRefused
	for _, step := range []struct {
		channels []string
		updates  int
	}{{[]string{other}, 0}, {[]string{slChannel, other}, 1}} {
		e.channels = step.channels
		e.reopen()
		e.converge()
		if n := e.fake.Updates(); n != step.updates {
			t.Fatalf("watching %v: the prompt was changed %d times, want %d", step.channels, n, step.updates)
		}
	}
}

// On an entry without buttons, a reply accepted just before its channel is
// taken away answers nothing, as a press there would not, and its author is
// told nothing there.
func TestSlackTakesNoAnswerFromAChannelTakenAway(t *testing.T) {
	const other = "C0KEPT"
	for _, away := range []bool{false, true} {
		e := newSlackEnvWith(t, `,"receiver":"none"`, sl.IngressOptions{}, []string{slChannel, other},
			[]domain.Binding{{Name: "agent", Executor: "fixture"}}, []domain.Route{{Name: "threads", Handler: "slack", Binding: "agent", ActivePolicy: "queue"}})
		root := e.fake.Post(slChannel, slAlice, "Please deploy 1.2")
		e.sync()
		e.reconcile()
		e.route()
		w, _ := e.workFor(root)
		e.actions = func(context.Context, domain.ID, domain.ID) ([]extension.ActionOffer, error) {
			return []extension.ActionOffer{{Provider: "decisions", Action: extension.Action{ID: "answer", Label: "Approve or refuse", Choices: []string{"approve", "refuse"}}}}, nil
		}
		answers := 0
		e.act = func(context.Context, extension.ActRequest) (extension.ActResult, error) {
			answers++
			return extension.ActResult{Added: true, Message: "Approved."}, nil
		}
		e.park(w.ID, "wait/1")
		if res := e.converge(); res.Posted != 1 {
			t.Fatalf("prompt: %+v", res)
		}
		e.fake.Reply(slChannel, root, slAlice, "approve")
		e.sync()
		e.reconcile()
		want := 1
		if away {
			e.channels, want = []string{other}, 0
			e.reopen()
		}
		e.converge()
		if told := len(e.fake.Ephemerals()); answers != want || told != want {
			t.Fatalf("channel taken away %v: %d answers, %d messages to the person, want %d", away, answers, told, want)
		}
	}
}
