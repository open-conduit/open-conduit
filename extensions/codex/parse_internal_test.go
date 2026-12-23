package codex

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestParseEventsReadsPastALongLine (#1180): a line of any length is read,
// so what codex reported after it (its message, its usage) isn't lost.
func TestParseEventsReadsPastALongLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), eventsFile)
	events := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t-1"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"` + strings.Repeat("x", 17<<20) + `"}}`,
		`{"type":"item.completed","item":{"type":"agent_message","text":"done"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":7,"cached_input_tokens":2,"output_tokens":3}}`,
	}, "\n") // the last line has no newline, as one cut off has none
	if err := os.WriteFile(path, []byte(events), 0o600); err != nil {
		t.Fatal(err)
	}
	p := parseEvents(path, "", Tokens{})
	if p.Thread != "t-1" || p.Turns != 1 || p.ToolCalls != 1 || p.Text != "done" || p.Tokens == nil || *p.Tokens != (Tokens{Input: 7, Output: 3, CacheRead: 2}) {
		t.Fatalf("parsed %+v, tokens %+v", p, p.Tokens)
	}
}
