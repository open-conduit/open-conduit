package codex

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// recorded are six turns of the real CLI (0.164.0) against a stand-in for the
// model's API: a structured one with commands, patches, a web search and
// toolbelt calls, the next on its thread, one with a plan, one with a subagent,
// one the API refused and one stopped as a command ran.
func recorded(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/events-0.164.0.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func activityOf(events []byte) string {
	return modelprovider.RenderActivity(string(conversationOf(bytes.NewReader(events))))
}

func TestActivityOfRealTurns(t *testing.T) {
	want := `session started
assistant: I'll look at the folder first.

Then **answer**.
  tool command_execution {"command":"/bin/zsh -lc 'sleep 1; echo hello; ls'"}
  result hello a.txt b.txt
  tool command_execution {"command":"/bin/zsh -lc 'echo bad >&2; exit 3'"}
  error exit code 3 bad
  tool file_change {"changes":["add /work/a.txt","add /work/b.txt"]}
  result 
  tool file_change {"changes":["update /work/a.txt"]}
  result 
  tool web_search {"query":"open conduit","type":"search"}
  result 
  tool mcp__open-conduit__call {"operation":"github.issue.comment","input":{"body":"Working on this."}}
  result {"state":"posted","number":12}
  tool mcp__open-conduit__call {"operation":"bad"}
  error the operation was refused
assistant: It is empty.
  tool status {"state":"done","summary":"looked"}
  result 
turn ended (success)
assistant: Posted.
turn ended (success)
session started
  tool todo_list {"items":["[ ] look","[ ] answer"]}
  result 
  tool command_execution {"command":"/bin/zsh -lc 'echo hi'"}
  result hi
  tool todo_list {"items":["[x] look","[ ] answer"]}
  result 
assistant: Done.
turn ended (success)
session started
  tool spawn_agent {"prompt":"SUBTASK read the folder"}
  result pending_init
  tool wait {}
  result completed: Nothing in it.
  tool send_input {"prompt":"SUBTASK read it again"}
  result completed: Nothing in it.
  tool close_agent {}
  result running
assistant: Done.
turn ended (success)
session started
turn ended (error): {"error": {"message": "The model refused this request.", "type": "invalid_request_error"}}
session started
assistant: Starting.
  tool command_execution {"command":"/bin/zsh -lc 'echo one; sleep 60'"}
`
	if got := activityOf(recorded(t)); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// TestActivityOnlyGrows: `runs log --follow` prints what comes after what it has
// printed, so whatever codex has written so far, half a line included, is
// rendered as the start of what the whole will be.
func TestActivityOnlyGrows(t *testing.T) {
	events := recorded(t)
	whole, before := activityOf(events), ""
	for n := range events {
		if n%7 != 0 && events[n] != '\n' {
			continue
		}
		now := activityOf(events[:n])
		if !strings.HasPrefix(now, before) || !strings.HasPrefix(whole, now) {
			t.Fatalf("after %d bytes:\n%s\nwhich follows\n%s", n, now, before)
		}
		before = now
	}
	ended := bytes.Index(events, []byte(`{"type":"item.completed","item":{"id":"item_2"`))
	if now := activityOf(events[:ended]); !strings.HasSuffix(now, "  tool command_execution {\"command\":\"/bin/zsh -lc 'sleep 1; echo hello; ls'\"}\n") {
		t.Fatalf("a command that is still running isn't the last thing shown:\n%s", now)
	}
}

// TestConversationOfItemsNotRecorded: what the recorded turns don't have. The
// agent's reasoning is in the conversation, not the log.
func TestConversationOfItemsNotRecorded(t *testing.T) {
	item := func(kind, rest string) string {
		return `{"type":"item.` + kind + `","item":{` + rest + `}}`
	}
	events := []string{
		`{"type":"turn.started"}`,
		item("completed", `"id":"item_0","type":"error","message":"Model metadata not found"`),
		item("completed", `"id":"item_1","type":"reasoning","text":"**Thinking**"`),
		item("completed", `"id":"item_2","type":"command_execution","command":"rm x","aggregated_output":"","exit_code":null,"status":"declined"`),
		item("completed", `"id":"item_3","type":"mcp_tool_call","server":"files","tool":"call","arguments":{"operation":"x","path":"y"},"result":{"content":[{"type":"image"},{"type":"text","text":"a cat"}]},"error":null,"status":"completed"`),
		item("completed", `"id":"item_4","type":"mcp_tool_call","server":"files","tool":"read","arguments":null,"result":null,"error":{"message":"timed out"},"status":"failed"`),
		item("completed", `"id":"item_5","type":"command_execution","command":"make","aggregated_output":"ok","exit_code":"none","status":"completed"`),
		`{"type":"turn.failed","error":{"message":"key sk-1234567890abcdefghijklmnop refused"}}`,
	}
	said := conversationOf(strings.NewReader(strings.Join(events, "\n")))
	want := `  tool command_execution {"command":"rm x"}
  error declined
  tool mcp__files__call {"operation":"x","path":"y"}
  result [image] a cat
  tool mcp__files__read {}
  error timed out
  tool command_execution {"command":"make"}
  result ok
turn ended (error): key [redacted] refused
`
	if got := modelprovider.RenderActivity(string(said)); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if !bytes.HasPrefix(said, []byte(`{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"**Thinking**"}]}}`+"\n")) {
		t.Fatalf("the reasoning isn't first in\n%s", said)
	}
}
