package antigravity_test

import (
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// TestLongInputsReachTheCLIWhole: what the CLI is sent has the whole of a
// task, whoever gave it, and the whole of what child Work answers, as text.
func TestLongInputsReachTheCLIWhole(t *testing.T) {
	long := strings.Repeat("Look at every \\\"flag\\\".\\n", 200) + "LAST LINE"
	told := strings.Repeat("Look at every \"flag\".\n", 200) + "LAST LINE"
	child := `"work":"child/1","kind":"agent.task","summary":"looked","result":"` + long + `"`
	event := func(typ, source, data string) domain.Event {
		return domain.Event{ID: "e1", Type: typ, Source: source, Data: domain.Payload{Schema: typ + ".v1", Data: []byte(data)}}
	}
	for _, c := range []struct {
		name, head string
		e          domain.Event
	}{
		{"a task given by hand", "### An operator started this manual.task Work. The task:",
			event("core.work.created", extension.ManualSource, `{"WorkID":"manual/1","ParentID":"","Kind":"manual.task","Context":{"Schema":"operator.task.v1","Data":{"body":"`+long+`"}}}`)},
		{"a task another agent gave", "### Another agent asked for this agent.task Work. The task:",
			event("core.work.created", "core.work", `{"WorkID":"child/1","ParentID":"work/1","Kind":"agent.task","Context":{"Schema":"task.v1","Data":{"task":"`+long+`"}}}`)},
		{"child Work that ended", "### The agent.task Work you asked for (child/1) ended: completed\nSummary: looked\n\nIts result:",
			event(domain.TypeChildEnded, domain.LineageSource, `{`+child+`,"state":"completed"}`)},
		{"child Work that reported", "### The agent.task Work you asked for (child/1) reported (review) and is still open: it can report again or end later\nSummary: looked\n\nIts result:",
			event(domain.TypeChildReported, domain.LineageSource, `{`+child+`,"state":"ready","status":"review"}`)},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			run(t, f.executor(), request("work-l", "exec-l", f.config(nil, nil), c.e))
			if got := strings.TrimSpace(f.read("stdin-1")); !strings.HasSuffix(got, "## Already waiting\n\n"+c.head+"\n\n"+told) {
				t.Errorf("the CLI was sent %d bytes:\n%s", len(got), got)
			}
		})
	}
}
