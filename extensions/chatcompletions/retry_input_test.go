package chatcompletions_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/chatcompletions"
)

// TestRetryIsShownAFailedTurnsInputOnce (#1409): core gives a retry the
// failed attempt's input again, since the executor doesn't name it, and the
// conversation, which records what it was shown, isn't shown it twice.
func TestRetryIsShownAFailedTurnsInputOnce(t *testing.T) {
	h := newHarness(t, answer{status: 503, body: `{"error":{"message":"overloaded"}}`}, calls(completes))
	first := h.request(nil, event("asked", "drill.start", `{"text":"use the staging bucket"}`))
	retry := h.request(nil)
	conformance.RunRetryInput(t, conformance.RetryInputFixture{First: first, Retry: retry,
		Executor: func() extension.Executor { return h.host("") },
		Shown: func(domain.Event) (int, error) {
			all := h.ep.requests()
			n := strings.Count(fmt.Sprint(all[len(all)-1].Messages), "use the staging bucket")
			if n > 1 {
				t.Errorf("the conversation was shown the message %d times: %v", n, all[len(all)-1].Messages)
			}
			return n, nil
		}})
}

// again is a person running the Work again.
func again(id, reason string) domain.Event {
	e := event(id, extension.TypeManualRetry, fmt.Sprintf(`{"reason":%q,"expected_revision":7}`, reason))
	e.Source = extension.ManualSource
	return e
}

// TestRunAgainAfterARefusedKey (#1725): the endpoint refused the key twice
// before the model answered, and a person ran the Work again each time. Core
// gives each attempt what the ones before it never proved they took in. The
// model reads the task as if the first attempt had gone through, and the
// person's reason, if they gave one, once.
func TestRunAgainAfterARefusedKey(t *testing.T) {
	refused := answer{status: 401, body: `{"error":{"message":"No auth credentials found"}}`}
	asked := event("asked", "drill.start", `{"text":"use the staging bucket"}`)
	for _, c := range []struct {
		name          string
		first, second string
		// told is what the conversation has after the task, but for the
		// heading of what arrives in a turn.
		told []string
	}{
		{name: "no reason"},
		{name: "a reason, given twice", first: "the key works now", second: "the key works now", told: []string{"> the key works now"}},
		{name: "a reason the second time", second: "the key works now", told: []string{"> the key works now"}},
		{name: "a new reason each time", first: "try now", second: "the key works now", told: []string{"> try now", "> the key works now"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, refused, refused, calls(completes))
			first, second := again("a1", c.first), again("a2", c.second)
			h.run(h.request(nil, asked))
			h.run(h.request(nil, asked, first))
			if res := h.run(h.request(nil, asked, first, second)); res.Outcome.Kind != domain.OutcomeCompleted {
				t.Fatalf("the last run: %+v", res.Outcome)
			}
			all := h.ep.requests()
			var users []string
			for _, m := range all[len(all)-1].Messages {
				if m["role"] == "user" {
					users = append(users, fmt.Sprint(m["content"]))
				}
			}
			if len(users) != 1+len(c.told) || !strings.Contains(users[0], "use the staging bucket") {
				t.Fatalf("the model was sent %d messages: %q", len(users), users)
			}
			for i, want := range c.told {
				if got := users[1+i]; strings.Count(got, "Someone ran this again") != 1 || !strings.HasSuffix(got, want) {
					t.Errorf("message %d is %q, want it to end %q", 1+i, got, want)
				}
			}
			if s := strings.Join(users, "\n"); strings.Contains(s, "core.manual") || strings.Contains(s, "expected_revision") {
				t.Errorf("the model was handed the raw event: %q", users)
			}
		})
	}
}

// TestRunAgainIsToldInWords (#1725): what a run again adds to a turn that
// starts afresh, to the Work's next turn, and to one that failed with the model
// the last to speak, which has to be given something to answer.
func TestRunAgainIsToldInWords(t *testing.T) {
	last := func(h *harness) string {
		all := h.ep.requests()
		m := all[len(all)-1].Messages
		return fmt.Sprint(m[len(m)-1]["content"])
	}
	asked := event("asked", "drill.start", `{"text":"use the staging bucket"}`)

	h := newHarness(t, calls(completes))
	h.run(h.request(nil, asked, again("a1", ""), again("a2", "")))
	if got, want := last(h), "## Already waiting\n\n"+chatcompletions.RenderEvents([]domain.Event{asked}); !strings.HasSuffix(got, want) {
		t.Errorf("a first turn was sent %q, want it to end %q", got, want)
	}
	h.run(h.request(nil, again("a3", "")))
	if got := last(h); !strings.HasSuffix(got, "## Since your last turn\n\n"+extension.RanAgain) {
		t.Errorf("a next turn was sent %q", got)
	}

	h = newHarness(t, text("I think it's fine"), text("still fine"), calls(completes))
	if res := h.run(h.request(nil, asked)); res.Outcome.Kind != domain.OutcomeFailed {
		t.Fatalf("a turn that never ended itself: %+v", res.Outcome)
	}
	h.run(h.request(nil, asked, again("a1", "")))
	if got := last(h); got != extension.RanAgain {
		t.Errorf("a turn the model spoke last in was sent %q", got)
	}
}

// due is the host trying the Work again by itself.
func due(id string) domain.Event {
	e := event(id, extension.TypeRetryDue, `{"WorkID":"work-c","FailedExecutionID":"exec-failed"}`)
	e.Source = extension.RetrySource
	return e
}

// TestAutomaticRetryIsToldInWords (#1757): a turn that carries on after its
// requests failed is sent on as it was, however often the host tried it again.
// One that has nothing else to say gets one plain sentence, and what a turn is
// told of a time limit stays.
func TestAutomaticRetryIsToldInWords(t *testing.T) {
	users := func(h *harness) (all []string) {
		t.Helper()
		sent := h.ep.requests()
		for _, m := range sent[len(sent)-1].Messages {
			if m["role"] == "user" {
				all = append(all, fmt.Sprint(m["content"]))
			}
		}
		if s := strings.Join(all, "\n"); strings.Contains(s, "core.retry") || strings.Contains(s, "FailedExecutionID") || strings.Contains(s, "exec-failed") {
			t.Errorf("the model was handed the raw event: %q", all)
		}
		return all
	}
	last := func(h *harness) string {
		t.Helper()
		all := users(h)
		return all[len(all)-1]
	}
	asked := event("asked", "drill.start", `{"text":"use the staging bucket"}`)

	overloaded := answer{status: 503, body: `{"error":{"message":"overloaded"}}`}
	h := newHarness(t, overloaded, overloaded, calls(completes), calls(completes), calls(completes))
	h.run(h.request(nil, asked))
	h.run(h.request(nil, asked, due("d1")))
	if res := h.run(h.request(nil, asked, due("d2"))); res.Outcome.Kind != domain.OutcomeCompleted {
		t.Fatalf("the last run: %+v", res.Outcome)
	}
	if got, want := users(h), "## Already waiting\n\n"+chatcompletions.RenderEvents([]domain.Event{asked}); len(got) != 1 || !strings.HasSuffix(got[0], want) {
		t.Errorf("a turn tried again twice was sent %q, want only the task", got)
	}
	h.run(h.request(nil, due("d3")))
	if got := last(h); !strings.HasSuffix(got, "## Since your last turn\n\n"+extension.TriedAgain) {
		t.Errorf("a next turn was sent %q", got)
	}
	limit := event("limit", domain.TypeExecutionTimeout, `{"TimeoutSeconds":3600}`)
	h.run(h.request(nil, limit, due("d4")))
	if got, want := last(h), chatcompletions.RenderEvents([]domain.Event{limit}); !strings.Contains(want, "time limit of 1 hour") || !strings.HasSuffix(got, "## Since your last turn\n\n"+want) {
		t.Errorf("a turn after a time limit was sent %q", got)
	}

	h = newHarness(t, text("I think it's fine"), text("still fine"), calls(completes))
	if res := h.run(h.request(nil, asked)); res.Outcome.Kind != domain.OutcomeFailed {
		t.Fatalf("a turn that never ended itself: %+v", res.Outcome)
	}
	h.run(h.request(nil, asked, due("d1")))
	if got := last(h); got != extension.TriedAgain {
		t.Errorf("a turn the model spoke last in was sent %q", got)
	}
}
