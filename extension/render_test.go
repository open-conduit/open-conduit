package extension_test

import (
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// A turn cut off at its time limit is told how long it had, in words.
func TestRenderTurnLimit(t *testing.T) {
	for seconds, want := range map[string]string{"0": "for its time limit and", "3600": "of 1 hour and", "7200": "of 2 hours and", "5400": "of 90 minutes and", "45": "of 45s and"} {
		out := extension.RenderEvent(domain.Event{Type: domain.TypeExecutionTimeout, Data: domain.Payload{Data: []byte(`{"TimeoutSeconds":` + seconds + `}`)}})
		if !strings.HasPrefix(out, "### Your last turn ended at its time limit\n") || !strings.Contains(out, want) {
			t.Errorf("a limit of %s seconds lacks %q:\n%s", seconds, want, out)
		}
	}
}

// A child's end shows the asking agent how it went and its result: a string's
// own words, anything else as its JSON, or that there was none.
func TestRenderChildEnded(t *testing.T) {
	const head = "### The agent.task Work you asked for (child/1) ended: "
	for data, want := range map[string]string{
		`"state":"completed","summary":"looked","result":"Two \"bees\".\nNo wasps."`: head + "completed\nSummary: looked\n\nIts result:\n\nTwo \"bees\".\nNo wasps.",
		`"state":"completed","result":{"bees":2}`:                                    head + "completed\n\nIts result:\n\n{\"bees\":2}",
		`"state":"failed"`: head + "failed\n\nIt returned no result.",
	} {
		e := domain.Event{Type: domain.TypeChildEnded, Data: domain.Payload{Schema: domain.SchemaChildEnded, Data: []byte(`{"work":"child/1","kind":"agent.task",` + data + `}`)}}
		if got := extension.RenderEvent(e); got != want {
			t.Errorf("%s rendered\n%s\nwant\n%s", data, got, want)
		}
	}
}

// A child's report shows the asking agent its result, and that the child is
// still open, so it knows more may come.
func TestRenderChildReported(t *testing.T) {
	e := domain.Event{Type: domain.TypeChildReported, Data: domain.Payload{Schema: domain.SchemaChildReported,
		Data: []byte(`{"work":"child/1","kind":"agent.task.engineer","state":"ready","status":"review","summary":"PR opened","result":"https://example.test/pr/1"}`)}}
	out := extension.RenderEvent(e)
	for _, want := range []string{"agent.task.engineer Work you asked for (child/1) reported (review)", "still open", "Summary: PR opened", "https://example.test/pr/1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the report lacks %q:\n%s", want, out)
		}
	}
}

// Work's first turn reads what it was asked: an operator's context for Work
// started through the management API, the asking agent's for a child. The
// task is the context's task, else its body or text, under its title when it
// has one, else the context.
func TestRenderAsked(t *testing.T) {
	created := func(source, data string) domain.Event {
		return domain.Event{Type: "core.work.created", Source: source, Data: domain.Payload{Schema: "core.work.created.v1", Data: []byte(data)}}
	}
	for _, c := range []struct {
		name string
		e    domain.Event
		want []string
	}{
		{"operator task", created("core.manual", `{"WorkID":"manual/1","ParentID":"","Kind":"agent.brief","Context":{"Schema":"brief.v1","Data":{"task":"Summarise the week","due":"friday"}}}`),
			[]string{"### An operator started this agent.brief Work. The task:\n\nSummarise the week"}},
		{"operator body", created("core.manual", `{"WorkID":"manual/1","ParentID":"","Kind":"agent.brief","Context":{"Schema":"brief.v1","Data":{"body":"Read the report"}}}`),
			[]string{"The task:\n\nRead the report"}},
		{"operator data", created("core.manual", `{"WorkID":"manual/1","ParentID":"","Kind":"agent.brief","Context":{"Schema":"brief.v1","Data":{"city":"Leeds"}}}`),
			[]string{`The task:` + "\n\n" + `{"city":"Leeds"}`}},
		{"operator no context", created("core.manual", `{"WorkID":"manual/1","ParentID":"","Kind":"agent.brief"}`),
			[]string{"### An operator started this agent.brief Work\n\nIt gave no task."}},
		{"operator task with a title", created("core.manual", `{"WorkID":"manual/3","Kind":"manual.task","Context":{"Schema":"operator.task.v1","Data":{"title":"Check the build","body":"Run make check on main."}}}`),
			[]string{"### An operator started this manual.task Work. The task:\n\nTitle: Check the build\n\nRun make check on main."}},
		{"operator title alone", created("core.manual", `{"WorkID":"manual/4","Kind":"manual.task","Context":{"Schema":"operator.task.v1","Data":{"title":"Check the build"}}}`),
			[]string{"### An operator started this manual.task Work. The task:\n\nCheck the build"}},
		{"operator child", created("core.manual", `{"WorkID":"manual/2","ParentID":"work/1","Kind":"agent.brief","Context":{"Schema":"brief.v1","Data":{"task":"Check it"}}}`),
			[]string{"### An operator started this agent.brief Work. The task:\n\nCheck it"}},
		{"agent child", created("execution/1", `{"WorkID":"child/1","ParentID":"work/1","Kind":"agent.task.engineer","Context":{"Schema":"task.v1","Data":{"task":"Fix the bug"}}}`),
			[]string{"### Another agent asked for this agent.task.engineer Work. The task:\n\nFix the bug"}},
	} {
		out := extension.RenderEvent(c.e)
		for _, want := range c.want {
			if !strings.Contains(out, want) {
				t.Errorf("%s: the turn lacks %q:\n%s", c.name, want, out)
			}
		}
	}
}

// Negative control: Work nobody asked for, a successor or manual Work
// created before its creation carried a kind, is not dressed up as a task.
func TestRenderAskedLeavesUnaskedWork(t *testing.T) {
	for _, data := range []string{`{"WorkID":"w/g2","ParentID":"","PredecessorID":"w"}`, `{"WorkID":"manual/1","ParentID":""}`} {
		for _, source := range []string{"core.work", "core.manual"} {
			out := extension.RenderEvent(domain.Event{Type: "core.work.created", Source: source, Data: domain.Payload{Schema: "core.work.created.v1", Data: []byte(data)}})
			if strings.Contains(out, "started this") || strings.Contains(out, "asked for this") {
				t.Fatalf("Work nobody asked for read as asked (%s):\n%s", source, out)
			}
		}
	}
}

// An Event whose payload has no body or text, such as an operator's
// chat.message sent to a Work, shows the rest of its data under its heading
// rather than the heading alone (#574). The controls: the common fields the
// heading shows are not repeated, those it can't show are kept, a body still
// stands in for the payload, and a long payload
// says it was clipped.
func TestRenderUnknownPayload(t *testing.T) {
	at := time.Date(2026, 11, 13, 16, 26, 34, 0, time.UTC)
	ev := func(data string) domain.Event {
		return domain.Event{Type: "chat.message", Source: "core.manual", OccurredAt: at, Data: domain.Payload{Schema: "chat.v1", Data: []byte(data)}}
	}
	got := extension.RenderEvent(ev(`{"message": "ship it & tell <me>", "author": "sam", "id": 12345678901234567890}`))
	want := "### chat.message by sam (2026-11-13T16:26:34Z)\n\n{\"id\":12345678901234567890,\"message\":\"ship it & tell <me>\"}"
	if got != want {
		t.Fatalf("rendered\n%s\nwant\n%s", got, want)
	}
	if got := extension.RenderEvent(ev(`{"body": "hello", "extra": 1}`)); strings.Contains(got, "extra") || !strings.HasSuffix(got, "\n\nhello") {
		t.Fatalf("a body rendered as %q", got)
	}
	if got := extension.RenderEvent(ev(`{"author": "sam"}`)); strings.Contains(got, "{") {
		t.Fatalf("only common fields rendered as %q", got)
	}
	// A common field the heading can't word is kept, not dropped.
	for data, want := range map[string]string{
		`{"body": {"md": "hi"}}`:                       `{"body":{"md":"hi"}}`,
		`{"author": {"login": "sam"}, "message": "x"}`: `{"author":{"login":"sam"},"message":"x"}`,
		`{"line": 12, "message": "x"}`:                 `{"line":12,"message":"x"}`,
		`{"number": 0, "note": "x"}`:                   `{"note":"x","number":0}`,
	} {
		if got := extension.RenderEvent(ev(data)); !strings.HasSuffix(got, "\n\n"+want) {
			t.Errorf("%s rendered as %q", data, got)
		}
	}
	if got := extension.RenderEvent(ev(`"plain"`)); !strings.HasSuffix(got, "\n\n\"plain\"") {
		t.Fatalf("a non-object payload rendered as %q", got)
	}
	long := extension.RenderEvent(ev(`{"message": "` + strings.Repeat("x", 3000) + `"}`))
	if !strings.Contains(long, "(clipped: the payload has 3014 bytes)") || len(long) > 2200 {
		t.Fatalf("a long payload rendered with %d bytes: %q", len(long), long[len(long)-80:])
	}
	if got := extension.RenderEvent(domain.Event{Type: "core.retry.due"}); got != "### core.retry.due" {
		t.Fatalf("an empty payload rendered as %q", got)
	}
}
