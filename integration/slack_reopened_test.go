package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// slTalk is one Slack thread over the daemon's host loop, whose conversations a
// test runs and ends (issue #1847).
type slTalk struct {
	*mdHost
	t               *testing.T
	channel, thread string
}

func newSlackTalk(t *testing.T, extra, channel string) *slTalk {
	t.Helper()
	e := newSlackEnv(t, extra, sl.IngressOptions{})
	if channel != slChannel {
		e.fake.AddMember(channel, slAlice)
	}
	x := &mdExecutor{caps: domain.Capabilities{Resume: true, Toolbelt: extension.ToolbeltCLI}}
	e.binding = runtime.RouteBinding{Executor: x, Capabilities: x.Capabilities()}
	e.reopen()
	return &slTalk{mdHost: newMDHost(t, e, x), t: t, channel: channel}
}

// arrives pushes the message at ts, as Slack does, and lets the host act on it.
func (h *slTalk) arrives(body []byte) {
	h.t.Helper()
	h.e.sync()
	if code := h.e.deliver(body); code != http.StatusOK {
		h.t.Fatalf("delivery: %d", code)
	}
	h.pass()
}

// says writes text as user, first in a thread of its own and then in that
// thread, and returns its ts.
func (h *slTalk) says(user, text string) string {
	h.t.Helper()
	var ts string
	if h.thread == "" {
		ts = h.e.fake.Post(h.channel, user, text)
		h.thread = ts
	} else {
		ts = h.e.fake.Reply(h.channel, h.thread, user, text)
	}
	h.arrives(h.e.fake.MessageEvent(h.channel, ts))
	return ts
}

// scans reads the channel as reconcile does, and lets the host act on it.
func (h *slTalk) scans() {
	h.t.Helper()
	h.e.reconcile()
	h.pass()
}

// quiet checks that what happened since the count was taken started no turn.
func (h *slTalk) quiet(what string, turns, works int) {
	h.t.Helper()
	if got := h.x.count(); got != turns {
		h.t.Fatalf("%s started a turn with %v", what, h.x.last().Inputs)
	}
	if got := len(h.e.works()); got != works {
		h.t.Fatalf("%s: %d Work, want %d", what, got, works)
	}
}

// answers checks that the latest turn, the nth, took the message at ts alone,
// replies in it, and returns its Work.
func (h *slTalk) answers(n int, ts, text string) domain.Work {
	h.t.Helper()
	turn := h.x.last()
	if h.x.count() != n || !slices.Equal(turn.Inputs, []string{sl.TypeMessageHuman + ":" + ts}) {
		h.t.Fatalf("turn %d took %v, want turn %d with %s", h.x.count(), turn.Inputs, n, ts)
	}
	in, _ := json.Marshal(map[string]string{"text": text})
	out, err := h.belt.Call(context.Background(), h.x.token, extension.ToolCall{Operation: sl.OpReply, Input: domain.Payload{Schema: "json", Data: in}})
	if err != nil || !strings.Contains(string(out.Output.Data), sl.IntentPosted) {
		h.t.Fatalf("reply: %s %v", out.Output.Data, err)
	}
	thread := h.e.fake.Thread(h.channel, h.thread)
	if last := thread[len(thread)-1]; last.Text != text {
		h.t.Fatalf("the thread ends on %q, want the reply %q", last.Text, text)
	}
	var w domain.Work
	h.e.read(func(tx storage.Tx) error {
		x, err := tx.Execution(turn.Execution)
		if err == nil {
			w, err = tx.Work(x.WorkID)
		}
		return err
	})
	return w
}

// ends ends the running turn of w and leaves w in state: as the agent finishes
// a conversation, an operator cancels one, or its last attempt fails.
func (h *slTalk) ends(w domain.ID, state domain.WorkState) {
	h.t.Helper()
	finish := func(o domain.OutcomeKind) {
		if err := h.sched.Complete(context.Background(), h.leases[w], extension.Result{Outcome: domain.Outcome{Kind: o, Summary: "over"}}); err != nil {
			h.t.Fatal(err)
		}
	}
	switch state {
	case domain.WorkCompleted:
		finish(domain.OutcomeCompleted)
	case domain.WorkFailed:
		finish(domain.OutcomeHandoff)
		h.e.moveWork(w, domain.WorkFailed)
	case domain.WorkCancelled:
		h.park(w)
		control, err := runtime.NewControl(h.e.store, h.e.clock.Now, h.e.router, h.sched, runtime.CausalLimits{})
		if err != nil {
			h.t.Fatal(err)
		}
		if _, err := control.CancelWork(context.Background(), w, h.work(w).Revision, "not needed", "cancel/"+string(w)); err != nil {
			h.t.Fatal(err)
		}
	}
	if got := h.work(w).State; got != state {
		h.t.Fatalf("%s is %s, want %s", w, got, state)
	}
}

func (h *slTalk) work(id domain.ID) (w domain.Work) {
	h.t.Helper()
	h.e.read(func(tx storage.Tx) error { var err error; w, err = tx.Work(id); return err })
	return w
}

// follows checks that next is new Work that succeeds prev, on the thread's own
// route and with nothing of prev's.
func (h *slTalk) follows(next, prev domain.Work, ts string) {
	h.t.Helper()
	if next.ID == prev.ID || next.Kind != sl.WorkKind || next.Route != "threads" || len(next.Grants) != 0 || len(next.Context.Data) != 0 {
		h.t.Fatalf("the new conversation is %+v", next)
	}
	want := domain.CorrelationKey{Source: slNS, ExternalID: sl.JoinedKey(h.channel, h.thread, ts)}
	if len(next.CorrelationKeys) == 0 || next.CorrelationKeys[0] != want {
		h.t.Fatalf("the new conversation holds %v, want %v first", next.CorrelationKeys, want)
	}
	for _, a := range h.e.events("core.work.created") {
		var made struct{ WorkID, PredecessorID domain.ID }
		_ = json.Unmarshal(a.Event.Data.Data, &made)
		if made.WorkID == next.ID && made.PredecessorID == prev.ID {
			return
		}
	}
	h.t.Fatalf("%s is not linked to %s, which it succeeds", next.ID, prev.ID)
}

// A person mentions the app in the thread of a conversation that has ended,
// however it ended and whatever start says: a new conversation answers there,
// having read the thread, and hears later replies without a mention, and so
// does the one after it. A message without a mention starts nothing, and nor
// does the same mention again. In a direct message any new message will do.
func TestSlackAnEndedThreadIsAnsweredAgain(t *testing.T) {
	const direct = "D0ALICE"
	for _, c := range []struct {
		name, extra, channel, at string
	}{
		{"start all", "", slChannel, "<@UBOT> "},
		{"start mention", `,"start":"mention"`, slChannel, "<@UBOT> "},
		{"direct message", `,"start":"mention","direct_messages":{"users":["` + slAlice + `"]}`, direct, ""},
	} {
		for _, state := range []domain.WorkState{domain.WorkCompleted, domain.WorkFailed, domain.WorkCancelled} {
			t.Run(c.name+", "+string(state), func(t *testing.T) {
				h := newSlackTalk(t, c.extra, c.channel)
				asked := h.says(slAlice, c.at+"Where is my invoice?")
				first := h.answers(1, asked, "It is attached to your account.")
				h.ends(first.ID, state)
				turns, prev := 1, first
				for round, question := range []string{"And the refund?", "One more thing"} {
					mdAdvance(h.e, 24*time.Hour)
					if c.at != "" {
						h.says(slAlice, "Cheers")
						h.scans()
						h.quiet("a message with no mention", turns, round+1)
					}
					again := h.says(slAlice, c.at+question)
					// Slack delivers it a second time, and then a scan finds it.
					h.arrives(h.e.fake.MessageEvent(h.channel, again))
					h.scans()
					h.quiet("the same message again", turns+1, round+2)
					next := h.answers(turns+1, again, "Looking into: "+question)
					h.follows(next, prev, again)
					read, err := h.belt.Call(context.Background(), h.x.token, extension.ToolCall{Operation: sl.OpThread, Input: domain.Payload{Schema: "json", Data: json.RawMessage(`{}`)}})
					if err != nil || !strings.Contains(string(read.Output.Data), "Where is my invoice?") || !strings.Contains(string(read.Output.Data), "It is attached to your account.") {
						t.Fatalf("the new conversation doesn't read what came before: %s %v", read.Output.Data, err)
					}
					h.park(next.ID)
					h.scans()
					h.quiet("a scan", turns+1, round+2)
					more := h.says(slAlice, "It was for order 1042")
					if w := h.answers(turns+2, more, "Refunded."); w.ID != next.ID || !h.x.last().Resumed {
						t.Fatalf("the reply that followed went to %s, want %s resumed", w.ID, next.ID)
					}
					h.ends(next.ID, state)
					turns, prev = turns+2, next
				}
				if got := h.work(first.ID); got.State != state || len(h.e.works()) != 3 {
					t.Fatalf("the first conversation is %s among %d Work", got.State, len(h.e.works()))
				}
			})
		}
	}
}

// What starts no conversation in a thread that has ended: a mention by somebody
// the entry doesn't admit, one an edit adds to an old message, one a scan finds
// too late, and another agent's.
func TestSlackAnEndedThreadStaysEnded(t *testing.T) {
	h := newSlackTalk(t, "", slChannel)
	asked := h.says(slAlice, "Where is my invoice?")
	first := h.answers(1, asked, "It is attached to your account.")
	h.ends(first.ID, domain.WorkCompleted)
	cheers := h.says(slAlice, "Cheers")

	outside := h.e.fake.Reply(slChannel, h.thread, "UCAROL", "<@UBOT> and ours?")
	h.e.fake.From(slChannel, outside, "T0OTHER", slTeam)
	h.arrives(h.e.fake.MessageEvent(slChannel, outside))
	h.quiet("a mention by somebody of another workspace", 1, 1)

	h.e.fake.Edit(slChannel, cheers, "<@UBOT> cheers")
	h.arrives(h.e.fake.ChangedEvent(slChannel, cheers))
	h.quiet("an edit that adds a mention", 1, 1)

	data, _ := json.Marshal(sl.Agent{Work: "work/other", Intent: "i1"})
	other := h.e.fake.AppReply(slChannel, h.thread, "UBOT", "BAPP", "<@UBOT> over to you", &sl.Metadata{EventType: sl.MarkerEventType, EventPayload: data})
	h.arrives(h.e.fake.MessageEvent(slChannel, other))
	h.quiet("another agent's mention", 1, 1)

	h.e.fake.Reply(slChannel, h.thread, slBob, "<@UBOT> is anyone there?")
	mdAdvance(h.e, 25*time.Hour)
	h.scans()
	h.quiet("a mention found after start_window", 1, 1)

	// The control: the same thread, asked in time by somebody admitted.
	h.answers(2, h.says(slBob, "<@UBOT> is anyone there?"), "Yes.")
}

// A conversation holds the threads it posted beside its own, and all of them
// lead to the one that succeeds it. That one answers its own thread alone: a
// reply in the other, whose answer would land in the wrong thread, is kept as
// history and doesn't end its wait.
func TestSlackAReopenedThreadIsTheOnlyOneAnswered(t *testing.T) {
	h := newSlackTalk(t, `,"post":[{"binding":"agent","channels":["`+slChannel+`"]}]`, slChannel)
	asked := h.says(slAlice, "Tell the channel about the outage")
	first := h.answers(1, asked, "Done.")
	out, err := h.belt.Call(context.Background(), h.x.token, extension.ToolCall{Operation: sl.OpPost, Input: domain.Payload{Schema: "json", Data: json.RawMessage(`{"channel":"` + slChannel + `","text":"There is an outage"}`)}})
	var post struct {
		TS string `json:"ts"`
	}
	if err != nil || json.Unmarshal(out.Output.Data, &post) != nil || post.TS == "" {
		t.Fatalf("post: %s %v", out.Output.Data, err)
	}
	h.pass()
	h.ends(first.ID, domain.WorkCompleted)
	below := func(text string) string {
		t.Helper()
		ts := h.e.fake.Reply(slChannel, post.TS, slBob, text)
		h.arrives(h.e.fake.MessageEvent(slChannel, ts))
		return ts
	}
	below("<@UBOT> is it over?")
	h.quiet("a mention below the post", 1, 1)

	next := h.answers(2, h.says(slAlice, "<@UBOT> is it over?"), "Not yet.")
	h.park(next.ID)
	kept := below("Any news?")
	h.quiet("a reply below the post", 2, 2)
	if got := h.e.history(next.ID)[kept]; got != extension.DispositionAttach || h.work(next.ID).State != domain.WorkWaiting {
		t.Fatalf("the reply below the post is %q in the history of Work that is %s", got, h.work(next.ID).State)
	}
	h.answers(3, h.says(slAlice, "And now?"), "Yes.")
}
