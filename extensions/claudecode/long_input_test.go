package claudecode_test

import (
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/claudecode"
)

// TestHostEventsAreWordedAsForEveryAgent (#1781): a task and what child Work
// answers reach claude whole, in the words every other agent is given.
func TestHostEventsAreWordedAsForEveryAgent(t *testing.T) {
	long := strings.Repeat("Look at every flag. ", 200) + "LAST LINE"
	for typ, data := range map[string]string{
		"core.work.created":      `{"WorkID":"manual/1","Kind":"manual.task","Context":{"Schema":"operator.task.v1","Data":{"body":"` + long + `"}}}`,
		domain.TypeChildEnded:    `{"work":"child/1","kind":"agent.task","state":"completed","result":"` + long + `"}`,
		domain.TypeChildReported: `{"work":"child/1","kind":"agent.task","state":"ready","result":"` + long + `"}`,
	} {
		e := domain.Event{Type: typ, Source: extension.ManualSource, Data: domain.Payload{Schema: typ + ".v1", Data: []byte(data)}}
		if got := claudecode.RenderEvents([]domain.Event{e}); got != extension.RenderEvent(e) || !strings.HasSuffix(got, "\n\n"+long) {
			t.Errorf("%s rendered with %d bytes:\n%s", typ, len(got), got)
		}
	}
}
