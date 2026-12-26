package chatcompletions_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// TestLongInputsReachTheModelWhole (#1781): what the model is sent has the whole
// of a task and of what child Work answers, as text.
func TestLongInputsReachTheModelWhole(t *testing.T) {
	long := strings.Repeat("Look at every flag. ", 200) + "LAST LINE"
	asked := event("asked", "core.work.created", `{"WorkID":"manual/1","ParentID":"","Kind":"manual.task","Context":{"Schema":"operator.task.v1","Data":{"body":"`+long+`"}}}`)
	asked.Source = extension.ManualSource
	ended := event("ended", domain.TypeChildEnded, `{"work":"child/1","kind":"agent.task","state":"completed","result":"`+long+`"}`)
	for want, e := range map[string]domain.Event{
		"### An operator started this manual.task Work. The task:\n\n" + long:                        asked,
		"### The agent.task Work you asked for (child/1) ended: completed\n\nIts result:\n\n" + long: ended,
	} {
		h := newHarness(t, calls(completes))
		h.run(h.request(nil, e))
		sent := h.ep.requests()[0].Messages
		if got := fmt.Sprint(sent[len(sent)-1]["content"]); !strings.HasSuffix(got, "## Already waiting\n\n"+want) {
			t.Errorf("the model was sent %d bytes:\n%s", len(got), got)
		}
	}
}
