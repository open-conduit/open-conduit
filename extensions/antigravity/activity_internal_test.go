package antigravity

import (
	"bytes"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// recorded are three runs of the real CLI (1.6.4) against a stand-in for the
// model's API: a structured one with a command, a file that isn't there and a
// subagent, one with two toolbelt calls, and one stopped as it wrote a message.
func recorded(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/events-1.6.4.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func activityOf(events []byte) string {
	return modelprovider.RenderActivity(string(conversationOf(bytes.NewReader(events))))
}

func TestActivityOfARealRun(t *testing.T) {
	want := `session started
assistant: I'll look at the folder first.

Then **answer**.
  tool run_command {"CommandLine":"sleep 1; echo hello; ls /work"}
  result Command exited with code 0. Command output: hello
  tool read_file {"Path":"/work/missing.txt"}
  error file does not exist
  tool run_command {"CommandLine":"echo bad >&2; exit 3"}
  result Command exited with code 3. Command output: bad
  tool invoke_subagent {"type_name":"self","role":"Folder Reader","initial_prompt":"SUBTASK read the folder"}
  result 
assistant: Waiting for it.
assistant: It is empty.
  tool finish {"state":"done","summary":"looked"}
  result 
turn ended (success)
session started
  tool mcp__open-conduit__call {"operation":"github.issue.comment","input":{"body":"Working on this."}}
  result {"state":"posted","number":12}
  tool mcp__open-conduit__call {"operation":"bad"}
  error the operation was refused
assistant: Posted.
turn ended (success)
session started
assistant: One, two, three, four. Five, six, seven, eight.
turn ended (error): interrupted
`
	if got := activityOf(recorded(t)); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// TestActivityOnlyGrows: `runs log --follow` prints what comes after what it has
// printed, so whatever the CLI has written so far, half a line included, is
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
	started := bytes.Index(events, []byte(`"state":"DONE","step_type":"tool"`))
	if now := activityOf(events[:started]); !strings.HasSuffix(now, "  tool run_command {\"CommandLine\":\"sleep 1; echo hello; ls /work\"}\n") {
		t.Fatalf("a call that is still running isn't the last thing shown:\n%s", now)
	}
}

// TestActivityOfStepsNotSeenYet: a follow-up turn goes on in the same session, a
// subagent's steps belong to the call that started it, and an event in a form
// that isn't expected is shown as it is.
func TestActivityOfStepsNotSeenYet(t *testing.T) {
	step := func(conversation, rest string) string {
		return `{"event":"step_update","step_update":{"conversation_id":"` + conversation + `",` + rest + `}}`
	}
	events := []string{
		`{"event":"init","conversation_id":"c","init":{"model":"gemini-4-neon"}}`,
		step("c", `"step_index":1,"state":"DONE","step_type":"subagent","tool_name":"invoke_subagent","subagent_info":{"subagents":[{"role":"a","conversation_id":"sub"},{"role":"b"}]}`),
		step("sub", `"step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"found it"`),
		step("c", `"step_index":2,"state":"DONE","step_type":"tool","tool_name":"count","tool_info":{"parameters":[1],"output":{"n":2}}`),
		step("c", `"step_index":3,"state":"ERROR","step_type":"tool","tool_name":"count"`),
		step("c", `"step_index":4,"state":"ERROR","step_type":"tool","tool_name":"count","tool_info":{"error":"no"}`),
		`{"event":"result","result":{"status":"SUCCESS"}}`,
		`{"event":"` + takenEvent + `","inputs":["d"]}`,
		`{"event":"init","conversation_id":"c","init":{}}`,
		step("c", `"step_index":2,"state":"DONE","step_type":"tool","tool_name":"count"`),
		`{"event":"result","result":{"status":"ERROR","error":"key AIzaSyA1234567890abcdefghijklmnopqrstuvw refused"}}`,
	}
	said := conversationOf(strings.NewReader(strings.Join(events, "\n")))
	got := strings.Split(strings.TrimSpace(modelprovider.RenderActivity(string(said))), "\n")
	want := []string{
		"session started (gemini-4-neon)",
		`  tool invoke_subagent {"subagents":[{"type_name":"","role":"a","initial_prompt":"","conversation_id":"sub"},{"type_name":"","role":"b","initial_prompt":""}]}`,
		"  result ",
		"assistant: found it",
		"  tool count [1]", `  result {"n":2}`,
		"  tool count {}", "  error ",
		"  tool count {}", `  error no`,
		"turn ended (success)",
		"  tool count {}", "  result ",
	}
	if len(got) != len(want)+1 || !slices.Equal(got[:len(want)], want) {
		t.Fatalf("got\n%s", strings.Join(got, "\n"))
	}
	if end := got[len(want)]; !strings.HasPrefix(end, "turn ended (error): ") || strings.Contains(end, "AIzaSy") {
		t.Errorf("the end shows %q", end)
	}
	if !bytes.Contains(said, []byte(`{"type":"assistant","parent_tool_use_id":"1/c/1","message":{"content":[{"type":"text","text":"found it"}]}}`)) {
		t.Errorf("a subagent's message isn't its call's:\n%s", said)
	}
}
