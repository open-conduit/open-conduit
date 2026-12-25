package chatcompletions_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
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
