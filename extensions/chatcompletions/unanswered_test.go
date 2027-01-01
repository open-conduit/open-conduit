package chatcompletions_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
)

// heldUnanswered starts what a model reads when its turn would end with nobody
// answered.
const heldUnanswered = "not run: someone wrote to you, and no call before this one has answered them"

// newChat is a harness whose toolbelt answers a chat.message with chat.reply.
func newChat(t *testing.T, script ...answer) *harness {
	h := newHarness(t, script...)
	h.belt.guide.Operations = append(h.belt.guide.Operations, client.OperationDoc{Name: "chat.reply", Summary: "Reply.", Answers: []string{"chat.message"}})
	h.belt.guide.Granted = append(h.belt.guide.Granted, "chat.reply")
	return h
}

func message(id string) domain.Event {
	return event(id, "chat.message", `{"text":"What is 6 times 7?"}`)
}

// held counts the calls the conversation in r says were held back because nobody
// had been answered.
func held(r request) (n int) {
	for _, m := range r.Messages {
		if said, _ := m["content"].(string); m["role"] == "tool" && strings.HasPrefix(said, heldUnanswered) {
			n++
		}
	}
	return n
}

func (b *fakeToolbelt) operations() (out []string) {
	for _, c := range b.recorded() {
		out = append(out, c.Operation)
	}
	return out
}

// TestEndingUnansweredIsHeldOnce (#1960): a turn on a person's message that would
// end with nothing sent to them, and no text to show for it, is held back once.
// One that did answer, or that is on something nobody waits on an answer to, ends
// at once.
func TestEndingUnansweredIsHeldOnce(t *testing.T) {
	look := [3]string{"l", "notes_lookup", `{"id":"a"}`}
	reply := [3]string{"r", "chat_reply", `{"text":"42"}`}
	declare := [3]string{"d", "declare_outcome", `{"kind":"completed","summary":"Not yet replied. Pending: reply 42."}`}
	wait := [3]string{"w", "wait", `{"match":{"types":["chat.message"]}}`}
	asked := message("asked")
	for name, c := range map[string]struct {
		on     domain.Event
		script []answer
		held   int
		calls  string
	}{
		"then answers":                  {asked, []answer{calls(look), calls(declare), calls(reply), calls(declare)}, 1, "notes.lookup chat.reply declare_outcome"},
		"then ends all the same":        {asked, []answer{calls(declare), calls(declare)}, 1, "declare_outcome"},
		"by waiting":                    {asked, []answer{calls(wait), calls(reply), calls(wait)}, 1, "chat.reply wait"},
		"before its answer":             {asked, []answer{calls(declare, reply), calls(declare)}, 1, "chat.reply declare_outcome"},
		"after text it was told of":     {asked, []answer{text("42"), calls(declare), calls(reply), calls(declare)}, 1, "chat.reply declare_outcome"},
		"with text, told of that alone": {asked, []answer{saying("42", calls(declare)), calls(declare)}, 0, "declare_outcome"},
		"answered":                      {asked, []answer{calls(reply), calls(declare)}, 0, "chat.reply declare_outcome"},
		"answered in the same reply":    {asked, []answer{calls(reply, wait)}, 0, "chat.reply wait"},
		"on something else":             {event("timeout", "core.wait.timeout", `{}`), []answer{calls(declare)}, 0, "declare_outcome"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newChat(t, c.script...)
			h.run(h.request(nil, c.on))
			got := h.ep.requests()
			if len(got) != len(c.script) {
				t.Fatalf("%d requests, want %d", len(got), len(c.script))
			}
			if n := held(got[len(got)-1]); n != c.held {
				t.Errorf("held back %d times, want %d: %v", n, c.held, got[len(got)-1].Messages)
			}
			if ops := strings.Join(h.belt.operations(), " "); ops != c.calls {
				t.Errorf("called %s, want %s", ops, c.calls)
			}
		})
	}
}

// TestUnansweredSaysHowToAnswer: the model is told which call answers, and only
// one it has: a binding without one is never held back.
func TestUnansweredSaysHowToAnswer(t *testing.T) {
	declare := calls([3]string{"d", "declare_outcome", `{"kind":"completed","summary":"ok"}`})
	h := newChat(t, declare, declare)
	h.run(h.request(nil, message("asked")))
	if told := lastTold(h.ep.requests()[1]); !strings.Contains(told, "send it now with chat_reply.") {
		t.Errorf("told %q", told)
	}
	h = newChat(t, declare)
	h.run(h.request(map[string]any{"operations": []string{"notes.*"}}, message("asked")))
	if n := len(h.ep.requests()); n != 1 {
		t.Errorf("%d requests without a call that answers, want 1", n)
	}
}

// TestRefusedReplyAnswersNobody: a reply the host refused reached nobody.
func TestRefusedReplyAnswersNobody(t *testing.T) {
	reply := calls([3]string{"r", "chat_reply", `{"text":"42"}`})
	declare := calls([3]string{"d", "declare_outcome", `{"kind":"completed","summary":"ok"}`})
	h := newChat(t, reply, declare, declare)
	h.belt.refuse = map[string]error{"chat.reply": &client.Error{Status: 400, Code: "empty_text", Message: "the text is empty"}}
	h.run(h.request(nil, message("asked")))
	if got := h.ep.requests(); len(got) != 3 || held(got[2]) != 1 {
		t.Fatalf("%d requests: %v", len(got), got[len(got)-1].Messages)
	}
}

// TestMessageAfterTheAnswerIsUnanswered: one that arrives once the turn has
// answered the first has had no answer itself.
func TestMessageAfterTheAnswerIsUnanswered(t *testing.T) {
	gate := make(chan struct{})
	reply := calls([3]string{"r", "chat_reply", `{"text":"42"}`})
	declare := calls([3]string{"d", "declare_outcome", `{"kind":"completed","summary":"ok"}`})
	h := newChat(t, reply, answer{body: calls([3]string{"l", "notes_lookup", `{"id":"a"}`}).body, gate: gate}, declare, reply, declare)
	r := h.request(nil, message("asked"))
	handle, err := h.e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	<-h.ep.seen
	<-h.ep.seen
	if err := h.e.Inject(context.Background(), r.Execution.ID, message("more")); err != nil {
		t.Fatal(err)
	}
	close(gate)
	if _, err := handle.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.ep.requests(); len(got) != 5 || held(got[4]) != 1 {
		t.Fatalf("%d requests: %v", len(got), got[len(got)-1].Messages)
	}
}

// TestUnansweredOutlivesAnAttempt: a retry carries the turn on knowing whether
// the attempt before it answered, and the next turn starts afresh.
func TestUnansweredOutlivesAnAttempt(t *testing.T) {
	down := answer{status: 503, body: `{"error":{"message":"down"}}`}
	look := calls([3]string{"l", "notes_lookup", `{"id":"a"}`})
	reply := calls([3]string{"r", "chat_reply", `{"text":"42"}`})
	declare := calls([3]string{"d", "declare_outcome", `{"kind":"handoff","summary":"ok"}`})
	for name, c := range map[string]struct {
		script []answer
		held   int
	}{
		"not answered": {[]answer{look, down, declare, declare}, 1},
		"answered":     {[]answer{reply, down, declare}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			h := newChat(t, append(slices.Clone(c.script), declare)...)
			asked := message("asked")
			h.run(h.request(nil, asked))
			h.e = h.host("")
			h.run(h.request(nil, asked))
			got := h.ep.requests()
			if len(got) != len(c.script) || held(got[len(got)-1]) != c.held {
				t.Fatalf("%d requests, want %d: %v", len(got), len(c.script), got[len(got)-1].Messages)
			}
			h.run(h.request(nil, event("timeout", "core.wait.timeout", `{}`)))
			if n := len(h.ep.requests()); n != len(c.script)+1 {
				t.Errorf("the next turn made %d requests, want 1", n-len(c.script))
			}
			for k, v := range h.store.kv {
				var head map[string]json.RawMessage
				if strings.Contains(k, "work/") && json.Unmarshal(v, &head) == nil && head["unanswered"] != nil {
					t.Errorf("the ended turn left %s", v)
				}
			}
		})
	}
}
