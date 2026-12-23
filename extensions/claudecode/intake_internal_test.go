package claudecode

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestIntakeIsDatedByItsPlaceInTheOutput (#1146): claude stamps an echoed
// message with when it was queued, so a message queued while a tool ran and
// taken in after it carries a time from before that tool's result. The proof
// is dated by where the echo comes instead: with the model's next message or,
// until there is one, the latest time already written.
func TestIntakeIsDatedByItsPlaceInTheOutput(t *testing.T) {
	const (
		call   = `{"type":"assistant","timestamp":"2026-12-23T00:00:10.000Z","message":{"content":[{"type":"tool_use","name":"mcp__open-conduit__wait"}]}}`
		result = `{"type":"user","timestamp":"2026-12-23T00:00:12.500Z","message":{"content":[{"type":"tool_result"}]}}`
		echo   = `{"type":"user","isReplay":true,"timestamp":"2026-12-23T00:00:05.000Z","message":{"content":"news"}}`
		sub    = `{"type":"assistant","parent_tool_use_id":"toolu_1","timestamp":"2026-12-23T00:00:13.000Z","message":{"content":[]}}`
		next   = `{"type":"assistant","timestamp":"2026-12-23T00:00:15.000Z","message":{"content":[]}}`
		later  = `{"type":"assistant","timestamp":"2026-12-23T00:00:20.000Z","message":{"content":[]}}`
	)
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for name, tc := range map[string]struct {
		lines []string
		want  time.Time
	}{
		"after the wait returned":       {[]string{call, result, echo, sub, next, later}, at("2026-12-23T00:00:15Z")},
		"before the wait was called":    {[]string{echo, call, result, next}, at("2026-12-23T00:00:10Z")},
		"the turn ends on the echo":     {[]string{call, result, echo}, at("2026-12-23T00:00:12.5Z")},
		"an unreadable time is no time": {[]string{call, result, echo, `{"type":"assistant","timestamp":7,"message":{"content":[]}}`}, at("2026-12-23T00:00:12.5Z")},
	} {
		t.Run(name, func(t *testing.T) {
			rn := &run{dir: t.TempDir(), waiting: []pendingInput{{id: "ev", text: "news"}}}
			out, err := os.Create(filepath.Join(rn.dir, "out.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			// Read a line at a time, as the follower may.
			for _, line := range tc.lines {
				if _, err := out.WriteString(line + "\n"); err != nil {
					t.Fatal(err)
				}
				rn.readNew()
			}
			var in injected
			if err := readJSON(filepath.Join(rn.dir, "injected.json"), &in); err != nil {
				t.Fatal(err)
			}
			if len(in.Consumed) != 1 || !in.At["ev"].Equal(tc.want) {
				t.Fatalf("consumed %v at %v, want %v", in.Consumed, in.At, tc.want)
			}
		})
	}
}

// Output that carries no times is dated when it is read, never left undated.
func TestIntakeWithoutTimesIsDatedAsRead(t *testing.T) {
	rn := &run{dir: t.TempDir(), waiting: []pendingInput{{id: "ev", text: "news"}}}
	if err := os.WriteFile(filepath.Join(rn.dir, "out.jsonl"), []byte(`{"type":"user","isReplay":true,"message":{"content":"news"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	rn.readNew()
	var in injected
	if err := readJSON(filepath.Join(rn.dir, "injected.json"), &in); err != nil {
		t.Fatal(err)
	}
	if at := in.At["ev"]; at.Before(before) || at.After(time.Now()) {
		t.Fatalf("dated %v, want when it was read", at)
	}
}
