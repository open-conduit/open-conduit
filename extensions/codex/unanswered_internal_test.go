package codex

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestUnansweredCalls: a segment's unanswered calls are those its turns
// started and never completed, in order, whichever turn made them. Codex
// numbers each turn's items afresh, so an answer in one turn is never taken
// for a call of the turn before.
func TestUnansweredCalls(t *testing.T) {
	const turn = `{"type":"turn.started"}`
	call := func(state, id, tool, arguments string) string {
		return `{"type":"item.` + state + `","item":{"id":"` + id + `","type":"mcp_tool_call","server":"open-conduit","tool":"` + tool + `","arguments":` + arguments + `}}`
	}
	comment := `{"operation":"github.issue.comment","input":{"body":"hi"}}`
	wait := `{"match":{"types":["x"]}}`
	for name, c := range map[string]struct {
		events []string
		want   []toolCall
	}{
		"all answered":       {[]string{turn, call("started", "item_1", "call", comment), call("completed", "item_1", "call", comment)}, nil},
		"one of two":         {[]string{turn, call("started", "item_1", "call", comment), call("started", "item_2", "wait", wait), call("completed", "item_1", "call", comment)}, []toolCall{{"wait", wait}}},
		"both, in order":     {[]string{turn, call("started", "item_1", "call", comment), call("started", "item_2", "wait", wait)}, []toolCall{{"github.issue.comment", `{"body":"hi"}`}, {"wait", wait}}},
		"the turn before":    {[]string{turn, call("started", "item_1", "wait", wait), turn, call("started", "item_1", "call", comment), call("completed", "item_1", "call", comment)}, []toolCall{{"wait", wait}}},
		"no operation given": {[]string{turn, call("started", "item_1", "call", `{}`), call("started", "item_2", "guide", `null`)}, []toolCall{{"call", "{}"}, {"guide", ""}}},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), eventsFile)
			if err := os.WriteFile(path, []byte(strings.Join(c.events, "\n")), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := parseEvents(path, "", Tokens{}).Unanswered; !slices.Equal(got, c.want) {
				t.Fatalf("unanswered %q, want %q", got, c.want)
			}
		})
	}
	if got := callNames([]toolCall{{Name: "a"}, {Name: "b"}, {Name: "a"}, {Name: "c"}}); got != "a, b and c" {
		t.Fatalf("named %q", got)
	}
}
