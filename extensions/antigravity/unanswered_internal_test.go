package antigravity

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestUnansweredCalls: a segment's unanswered calls are those its turns
// started and never completed, in order, whichever turn made them. An answer in
// one turn is never taken for a call of the turn before.
func TestUnansweredCalls(t *testing.T) {
	const turn = `{"event":"init","conversation_id":"c","init":{}}`
	step := func(state, index, tool, parameters string) string {
		return `{"event":"step_update","step_update":{"conversation_id":"c","step_index":` + index + `,"state":"` + state + `","step_type":"tool","tool_name":"` + tool + `","tool_info":{"name":"` + tool + `","parameters":` + parameters + `}}}`
	}
	call := func(state, index, tool, arguments string) string {
		return step(state, index, "mcp_open-conduit_"+tool, arguments)
	}
	comment := `{"operation":"github.issue.comment","input":{"body":"hi"}}`
	wait := `{"match":{"types":["x"]}}`
	for name, c := range map[string]struct {
		events []string
		want   []toolCall
	}{
		"all answered":    {[]string{turn, call("ACTIVE", "1", "call", comment), call("DONE", "1", "call", comment)}, nil},
		"one of two":      {[]string{turn, call("ACTIVE", "1", "call", comment), call("ACTIVE", "2", "wait", wait), call("DONE", "1", "call", comment)}, []toolCall{{"wait", wait}}},
		"both, in order":  {[]string{turn, call("ACTIVE", "1", "call", comment), call("ACTIVE", "2", "wait", wait)}, []toolCall{{"github.issue.comment", `{"body":"hi"}`}, {"wait", wait}}},
		"the turn before": {[]string{turn, call("ACTIVE", "1", "wait", wait), turn, call("ACTIVE", "1", "call", comment), call("DONE", "1", "call", comment)}, []toolCall{{"wait", wait}}},
		"failed":          {[]string{turn, call("ACTIVE", "1", "call", comment), call("ERROR", "1", "call", comment)}, nil},
		"a tool not given outright": {[]string{turn, step("ACTIVE", "1", "call_mcp_tool", `{"ServerName":"open-conduit","ToolName":"wait","Arguments":`+wait+`}`),
			step("ACTIVE", "2", "call_mcp_tool", `{"ServerName":"docs","ToolName":"search","Arguments":{}}`), step("ACTIVE", "3", "run_command", `{}`)}, []toolCall{{"wait", wait}}},
		"no operation given": {[]string{turn, call("ACTIVE", "1", "call", `{}`), call("ACTIVE", "2", "guide", `null`)}, []toolCall{{"call", "{}"}, {"guide", ""}}},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), eventsFile)
			if err := os.WriteFile(path, []byte(strings.Join(c.events, "\n")), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := parseEvents(path, "", Tokens{}, 0).Unanswered; !slices.Equal(got, c.want) {
				t.Fatalf("unanswered %q, want %q", got, c.want)
			}
		})
	}
	if got := callNames([]toolCall{{Name: "a"}, {Name: "b"}, {Name: "a"}, {Name: "c"}}); got != "a, b and c" {
		t.Fatalf("named %q", got)
	}
}
