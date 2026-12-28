package antigravity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// parsedLines is what a segment whose events are lines, on a conversation
// whose total was total, says.
func parsedLines(t *testing.T, thread string, total Tokens, lines ...string) parsed {
	t.Helper()
	path := filepath.Join(t.TempDir(), eventsFile)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	return parseEvents(path, thread, total, 0)
}

const (
	initLine = `{"event":"init","conversation_id":"c","init":{}}`
	// callLine is one model call's own use: 60 read, 40 more from the cache and
	// 5 written.
	callLine = `{"event":"step_update","step_update":{"conversation_id":"c","step_index":2,"state":"DONE","step_type":"agent_response","text_delta":"hello","usage":{"input_tokens":60,"output_tokens":5,"cache_read_tokens":40}}}`
)

// TestUsageOfATurnThatNeverEnded: a turn that was stopped gives no total, so
// it is charged what its model calls said they used, on top of the
// conversation's total.
func TestUsageOfATurnThatNeverEnded(t *testing.T) {
	before := Tokens{Input: 1000, Output: 50, CacheRead: 400}
	p := parsedLines(t, "c", before, initLine, callLine)
	if want := (Tokens{Input: 100, Output: 5, CacheRead: 40}); p.Tokens == nil || *p.Tokens != want || p.Total != want.plus(before) || p.Context != 105 {
		t.Fatalf("spent %+v, total %+v, context %d", p.Tokens, p.Total, p.Context)
	}
	if p := parsedLines(t, "c", before, initLine); p.Tokens != nil || p.Total != before {
		t.Fatalf("a turn that used nothing: %+v, total %+v", p.Tokens, p.Total)
	}
}

// TestTextIsTheLastThingSaid: a step's text comes in pieces, and a subagent's,
// on a conversation of its own, isn't the turn's.
func TestTextIsTheLastThingSaid(t *testing.T) {
	says := func(conversation, index, text string) string {
		return `{"event":"step_update","step_update":{"conversation_id":"` + conversation + `","step_index":` + index + `,"state":"ACTIVE","step_type":"agent_response","text_delta":"` + text + `"}}`
	}
	p := parsedLines(t, "", Tokens{}, initLine, says("c", "1", "looking"), says("c", "3", "all "), says("c", "3", "done"), says("sub", "1", "found it"), says("c", "5", " "))
	if p.Text != "all done" || p.Thread != "c" {
		t.Fatalf("%q on %q", p.Text, p.Thread)
	}
}

// TestLongLinesAreRead: the CLI puts a command's whole output on one line, and
// what follows a long one still counts.
func TestLongLinesAreRead(t *testing.T) {
	long := `{"event":"step_update","step_update":{"conversation_id":"c","step_index":1,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","output":"` + strings.Repeat("x", 3<<20) + `"}}}`
	p := parsedLines(t, "", Tokens{}, initLine, long, `{"event":"result","result":{"conversation_id":"c","status":"SUCCESS","structured_output":{"state":"done","summary":"s","handoff":"","report":""}}}`)
	if s := statusOf(p.Last); s == nil || s.State != StateDone || p.ToolCalls != 1 {
		t.Fatalf("%s after %d calls", p.Last, p.ToolCalls)
	}
}

// TestInteractiveLaunch: `init` starts the CLI on the playbook as its first
// message, without the playbook's frontmatter.
func TestInteractiveLaunch(t *testing.T) {
	got := InteractiveLaunch(extension.InteractiveLaunchRequest{Playbook: "---\nname: setup\n---\nSet it up."}).Argv
	if len(got) != 3 || got[0] != "agy" || got[1] != "--prompt-interactive" || got[2] != "Set it up." {
		t.Fatalf("%q", got)
	}
	if got := InteractiveLaunch(extension.InteractiveLaunchRequest{Program: "/opt/agy"}).Argv; got[0] != "/opt/agy" {
		t.Fatalf("%q", got)
	}
}

// TestShrank: a model call that reads much less than the one before it left
// means the CLI has compacted the conversation, whether that was in this segment
// or since the last turn. A subagent's calls have a conversation of their own.
func TestShrank(t *testing.T) {
	call := func(conversation string, input string) string {
		return `{"event":"step_update","step_update":{"conversation_id":"` + conversation + `","step_index":2,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":` + input + `,"output_tokens":0,"cache_read_tokens":0}}}`
	}
	for name, tc := range map[string]struct {
		left  int64
		lines []string
		want  bool
	}{
		"it grew":                      {1000, []string{initLine, call("c", "1200"), call("c", "1500")}, false},
		"a little was left out":        {1000, []string{initLine, call("c", "900")}, false},
		"since the last turn":          {1000, []string{initLine, call("c", "300")}, true},
		"in the turn, then grew again": {1000, []string{initLine, call("c", "2000"), call("c", "300"), call("c", "2500")}, true},
		"a subagent's call":            {1000, []string{initLine, call("other", "10"), call("c", "1100")}, false},
		"nothing known of before":      {0, []string{initLine, call("c", "300")}, false},
		"no model call":                {1000, []string{initLine}, false},
	} {
		path := filepath.Join(t.TempDir(), eventsFile)
		if err := os.WriteFile(path, []byte(strings.Join(tc.lines, "\n")), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := parseEvents(path, "c", Tokens{}, tc.left).Shrank; got != tc.want {
			t.Errorf("%s: shrank %v, want %v", name, got, tc.want)
		}
	}
}
