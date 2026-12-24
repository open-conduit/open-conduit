package integration_test

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/open-conduit/open-conduit/storage"
)

const slJob = domain.ID("job/nightly")

// slJobHost is a scheduled job with one standing Work, which posts to
// slChannel, on the daemon's host loop: the issue #1283 setup.
type slJobHost struct {
	*mdHost
	t     *testing.T
	ticks int
}

func newSlackJob(t *testing.T, extra string) *slJobHost {
	t.Helper()
	e := newSlackEnvWith(t, `,"post":[{"binding":"nightly","channels":["`+slChannel+`"]}]`+extra, sl.IngressOptions{}, []string{slChannel},
		[]domain.Binding{{Name: "agent", Executor: "fixture"}, {Name: "nightly", Executor: "fixture"}},
		[]domain.Route{{Name: "jobs", Handler: "jobs", Binding: "nightly", ActivePolicy: "queue"}, {Name: "threads", Handler: "slack", Binding: "agent", ActivePolicy: "queue"}})
	x := &mdExecutor{caps: domain.Capabilities{Resume: true, Toolbelt: extension.ToolbeltCLI}}
	e.binding = runtime.RouteBinding{Executor: x, Capabilities: x.Capabilities()}
	e.reopen()
	return &slJobHost{mdHost: newMDHost(t, e, x), t: t}
}

// slot starts the turn of the job's next slot.
func (h *slJobHost) slot() {
	h.t.Helper()
	h.tick()
	h.turn()
}

// tick accepts the job's next slot, starting nothing.
func (h *slJobHost) tick() {
	h.t.Helper()
	h.ticks++
	id := "tick-" + strconv.Itoa(h.ticks)
	if _, _, err := h.e.ingress.Accept(context.Background(), slScope, domain.Event{ID: domain.ID(id), Type: "fixture.tick", Source: "fixture/jobs", DeliveryID: id,
		OccurredAt: h.e.clock.Now(), ReceivedAt: h.e.clock.Now(), CorrelationKey: &domain.CorrelationKey{Source: "fixture/jobs", ExternalID: "nightly"}}); err != nil {
		h.t.Fatal(err)
	}
}

// turn runs one host pass, which must start or resume one turn.
func (h *slJobHost) turn() {
	h.t.Helper()
	was := h.x.count()
	h.pass()
	if got := h.x.count(); got != was+1 {
		h.t.Fatalf("a pass ran %d turns, want 1", got-was)
	}
}

// asks writes text in a thread as a person and accepts it, starting nothing.
func (h *slJobHost) asks(thread, user, text string) {
	h.t.Helper()
	h.e.fake.Reply(slChannel, thread, user, text)
	h.e.sync()
	h.e.reconcile()
}

// call makes one toolbelt call as the running turn.
func (h *slJobHost) call(op string, in map[string]any) (map[string]any, error) {
	h.t.Helper()
	data, _ := json.Marshal(in)
	out, err := h.belt.Call(context.Background(), h.x.token, extension.ToolCall{Operation: op, Input: domain.Payload{Schema: "json", Data: data}})
	if err != nil {
		return nil, err
	}
	var m map[string]any
	err = json.Unmarshal(out.Output.Data, &m)
	return m, err
}

func (h *slJobHost) must(op string, in map[string]any) map[string]any {
	h.t.Helper()
	out, err := h.call(op, in)
	if err != nil {
		h.t.Fatalf("%s %v: %v", op, in, err)
	}
	return out
}

// post posts text to the channel and returns its ts.
func (h *slJobHost) post(text string) string {
	h.t.Helper()
	ts, _ := h.must(sl.OpPost, map[string]any{"channel": slChannel, "text": text})["ts"].(string)
	if ts == "" {
		h.t.Fatalf("%q was not posted", text)
	}
	h.e.sync()
	return ts
}

// end hands the turn back, declaring reply when it isn't "", and leaves the
// job's Work open for its next slot.
func (h *slJobHost) end(reply string) {
	h.t.Helper()
	o := domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "reported"}
	if reply != "" {
		data, _ := json.Marshal(sl.ReplyDeclaration{Text: reply})
		o.Data = domain.Payload{Schema: sl.ReplySchema, Data: data}
	}
	if err := h.sched.Complete(context.Background(), h.leases[slJob], extension.Result{Outcome: o}); err != nil {
		h.t.Fatal(err)
	}
	h.e.route()
}

// said checks what the app has written below the post at ts.
func (h *slJobHost) said(ts string, want ...string) {
	h.t.Helper()
	var got []string
	for _, m := range h.e.fake.Thread(slChannel, ts) {
		if m.TS != ts && m.User != slAlice && m.User != slBob {
			got = append(got, m.Text)
		}
	}
	if !slices.Equal(got, want) {
		h.t.Fatalf("the app said %q in %s, want %q", got, ts, want)
	}
}

// twoReports has the job post on two nights, each its own thread.
func (h *slJobHost) twoReports() (first, second string) {
	h.t.Helper()
	h.slot()
	first = h.post("Night 1")
	h.end("")
	h.slot()
	second = h.post("Night 2")
	h.end("")
	return first, second
}

// TestSlackToolsActInTheThreadATurnIsAbout: a job's standing Work holds a
// thread for each night's report. A turn a message started acts in that
// message's thread, older or newer; a turn its slot started acts in the
// latest it posted, from the moment it is posted; and a turn may name any
// other it holds, but none it doesn't.
func TestSlackToolsActInTheThreadATurnIsAbout(t *testing.T) {
	h := newSlackJob(t, `,"uploads":{"media_types":["text/plain"]}`)
	h.slot()
	first := h.post("Night 1")
	h.must(sl.OpReply, map[string]any{"text": "Details 1"})
	h.end("")

	// The second post's thread is not attached to the Work yet when the
	// turn replies in it.
	h.slot()
	out := h.must(sl.OpPost, map[string]any{"channel": slChannel, "text": "Night 2"})
	second, _ := out["ts"].(string)
	if out["reply"] != `call slack.reply {"thread_ts": "`+second+`", "text": …}` {
		t.Fatalf("the post doesn't say how to reply in it: %v", out)
	}
	h.must(sl.OpReply, map[string]any{"text": "Details 2"})
	h.must(sl.OpReply, map[string]any{"text": "Corrected in night 2", "thread_ts": first})
	var refused *extension.OperationError
	if _, err := h.call(sl.OpReply, map[string]any{"text": "Hello", "thread_ts": "1.000001"}); !errors.As(err, &refused) || refused.Code != "thread_not_held" {
		t.Fatalf("a reply in a thread the Work doesn't hold: %v", err)
	}
	h.e.sync()
	h.end("")
	h.said(first, "Details 1", "Corrected in night 2")
	h.said(second, "Details 2")

	h.asks(second, slAlice, "Which tests failed?")
	h.turn()
	h.must(sl.OpReply, map[string]any{"text": "testFlaky"})
	if c := h.must(sl.OpContext, map[string]any{}); c["thread_ts"] != second {
		t.Fatalf("context: %v, want thread %s", c, second)
	}
	h.end("")
	h.said(second, "Details 2", "testFlaky")

	// The older thread, after the newer one: neither order nor age decides.
	h.asks(first, slBob, "And the first night?")
	h.turn()
	h.must(sl.OpReply, map[string]any{"text": "testSlow"})
	if m := h.must(sl.OpThread, map[string]any{}); m["thread_ts"] != first || !strings.Contains(asJSON(m), "And the first night?") {
		t.Fatalf("thread: %v, want %s", m, first)
	}
	if m := h.must(sl.OpThread, map[string]any{"thread_ts": second}); m["thread_ts"] != second || !strings.Contains(asJSON(m), "Which tests failed?") {
		t.Fatalf("thread: %v, want %s", m, second)
	}
	h.must(sl.OpUpload, map[string]any{"name": "run.log", "content_base64": "bG9n"})
	h.end("")
	if len(h.e.fake.Uploads(slChannel, first)) != 1 || len(h.e.fake.Uploads(slChannel, second)) != 0 {
		t.Fatal("the upload is not in the thread that asked")
	}

	// The next slot answers nobody.
	h.slot()
	if c := h.must(sl.OpContext, map[string]any{}); c["thread_ts"] != second {
		t.Fatalf("a slot's context: %v, want the latest post %s", c, second)
	}
	h.end("")
}

func asJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// TestSlackMessagesNameTheirThread: when one turn has messages from two of
// its Work's threads, each says which it came from, in the call that
// answers it, and the same words may answer both.
func TestSlackMessagesNameTheirThread(t *testing.T) {
	h := newSlackJob(t, "")
	first, second := h.twoReports()
	h.asks(first, slAlice, "Is it fixed?")
	h.asks(second, slBob, "Is this one?")
	h.turn()
	if in := h.x.last().Inputs; len(in) != 2 {
		t.Fatalf("the turn's messages: %v", in)
	}
	for _, a := range h.e.events(sl.TypeMessageHuman) {
		text, _ := sl.RenderEvent(a.Event)
		_, thread, _ := sl.ParseThreadKey(a.Event.CorrelationKey.ExternalID)
		if !strings.Contains(text, `call slack.reply {"thread_ts": "`+thread+`", "text": …}`) {
			t.Fatalf("a message in %s reads %q", thread, text)
		}
		h.must(sl.OpReply, map[string]any{"text": "Yes.", "thread_ts": thread})
	}
	h.said(first, "Yes.")
	h.said(second, "Yes.")
}

// TestSlackResumedTurnActsWhereItWasAsked: an attempt begun by a message in
// one thread and woken by one in another acts in the other, and goes on
// doing so when its next wait times out. The same words may answer both.
// What it asks a person while it waits, and the reply its outcome declares,
// go there too.
func TestSlackResumedTurnActsWhereItWasAsked(t *testing.T) {
	h := newSlackJob(t, "")
	first, second := h.twoReports()
	h.asks(second, slAlice, "Which tests failed?")
	h.turn()
	begun := h.x.last().Execution
	h.must(sl.OpReply, map[string]any{"text": "Looking"})
	h.park(slJob)

	h.asks(first, slBob, "And the first night?")
	h.turn()
	if turn := h.x.last(); !turn.Resumed || turn.Execution != begun {
		t.Fatalf("the message did not resume the attempt: %+v", turn)
	}
	h.must(sl.OpReply, map[string]any{"text": "Looking"})
	h.park(slJob)
	h.e.actions = func(context.Context, domain.ID, domain.ID) ([]extension.ActionOffer, error) {
		return []extension.ActionOffer{{Provider: "decisions", Action: extension.Action{ID: "answer", Label: "Rerun night 1?", Choices: []string{"yes", "no"}}}}, nil
	}
	h.e.converge()
	if len(h.e.prompts(first)) != 1 || len(h.e.prompts(second)) != 0 {
		t.Fatalf("prompts: %d in the thread that asked, %d in the other", len(h.e.prompts(first)), len(h.e.prompts(second)))
	}
	h.e.actions = nil

	mdAdvance(h.e, 7*24*time.Hour+time.Minute)
	h.turn()
	if turn := h.x.last(); turn.Trigger != "core.wait.timeout" {
		t.Fatalf("the wait did not time out: %+v", turn)
	}
	if c := h.must(sl.OpContext, map[string]any{}); c["thread_ts"] != first {
		t.Fatalf("context after the timeout: %v, want %s", c, first)
	}
	h.end("Nothing more to add")
	h.e.converge()
	h.said(second, "Looking")
	if got := h.e.fake.Thread(slChannel, first); got[len(got)-1].Text != "Nothing more to add" {
		t.Fatalf("the declared reply is not in the thread that asked: %+v", got)
	}
}

// TestSlackReplyIsFinishedInItsThread: a reply whose answer from Slack was
// lost is found again in the thread it was sent to, though the job has
// posted a newer one since.
func TestSlackReplyIsFinishedInItsThread(t *testing.T) {
	h := newSlackJob(t, "")
	_, second := h.twoReports()
	h.slot()
	h.end("All quiet")
	h.e.fake.FailNextPost("lost")
	h.e.converge()
	h.slot()
	third := h.post("Night 4")
	h.end("")
	h.e.clock.Add(31 * time.Second)
	if res := h.e.converge(); res.Recovered != 1 || len(res.Codes) != 0 {
		t.Fatalf("the lost reply was not found: %+v", res)
	}
	h.said(second, "All quiet")
	h.said(third)
}

// TestSlackFailedRunIsToldWhereItWasAsked: each run that fails is told in
// the thread of the message it was for, and one for another thread's
// message, or for no message, never in its place.
func TestSlackFailedRunIsToldWhereItWasAsked(t *testing.T) {
	h := newSlackJob(t, slFailureReplies)
	first, second := h.twoReports()
	fail := func(retried bool) {
		t.Helper()
		x := h.e.failRun(slJob, domain.FailedOutcome(domain.FailureSecret, "secret resolution failed"))
		h.e.retry = func(context.Context, domain.ID) (inproc.RetryStatus, bool, error) {
			return inproc.RetryStatus{Execution: x, Failures: 1, Blocked: !retried, Exhausted: !retried}, true, nil
		}
		h.e.converge()
		h.e.read(func(tx storage.Tx) error { _, err := runtime.ConsumeInputsInTx(tx, slJob, x); return err })
	}
	told := "Connect a model: https://example.com/connect"
	// A run for the first thread is tried again, so nobody is told; then
	// the next slot's run fails for good, which nobody asked for.
	h.asks(first, slBob, "Is it fixed?")
	h.e.route()
	fail(true)
	h.tick()
	h.e.route()
	fail(false)
	h.said(first)
	h.said(second)

	h.asks(second, slAlice, "Which tests failed?")
	h.e.route()
	fail(false)
	h.said(first)
	h.said(second, told)
	h.asks(first, slAlice, "And the first night?")
	h.e.route()
	fail(false)
	h.said(first, told)
	h.said(second, told)
}
