package claudecode_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

// askedClaude answers every message in text and with a status, and keeps the
// arguments it was started with.
const askedClaude = `#!/bin/sh
f=${FAKE_DIR:?}
printf '%s\n' "$@" > "$f/argv"
while [ $# -gt 0 ]; do
  case "$1" in
    --session-id|--resume) session=$2; shift ;;
  esac
  shift
done
echo '{"type":"system","subtype":"init"}'
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$f/stdin"
  echo '{"type":"assistant","parent_tool_use_id":null,"message":{"content":[{"type":"text","text":"Hello."}]}}'
  printf '{"type":"result","subtype":"success","is_error":false,"result":"Hello.","session_id":"%s","num_turns":1,"total_cost_usd":0,"structured_output":{"state":"done","summary":"Answered.","result":"The answer."}}\n' "$session"
done
`

// A person who starts Work by hand is owed its turns' answer: claude is asked
// for it, on a later turn as on the first, and the outcome carries it. A
// route's Work isn't asked, and nor is one whose reply is its text, which a
// client shows the person as their conversation.
func TestAnswerForWorkStartedByHand(t *testing.T) {
	for _, tc := range []struct {
		name  string
		route string
		extra map[string]any
		ask   bool
		// result is the outcome's, from the status or the text.
		result string
	}{
		{"by hand", "", nil, true, "The answer."},
		{"by hand, unstructured", "", map[string]any{"structured": false}, false, "Hello."},
		{"by hand, in a conversation", "", map[string]any{"reply": "text"}, false, "The answer."},
		{"a conversation, unstructured", "", map[string]any{"reply": "text", "structured": false}, false, ""},
		{"a route's", "issues", nil, false, "The answer."},
		{"a route's, unstructured", "issues", map[string]any{"structured": false}, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if err := os.WriteFile(h.binary, []byte(askedClaude), 0o755); err != nil {
				t.Fatal(err)
			}
			e := h.executor()
			for _, execution := range []string{"exec-1", "exec-2"} {
				r, _ := h.request("work/asked", execution, 1, tc.extra)
				r.Work.Route = tc.route
				h.store.setWork(r.Work)
				res := h.run(e, r)
				argv, err := os.ReadFile(h.fake + "/argv")
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Contains(string(argv), "Your answer to the person who started this work by hand"); got != tc.ask {
					t.Errorf("%s: asked for the person's answer %v, want %v", execution, got, tc.ask)
				}
				var d domain.TurnDeclaration
				if err := json.Unmarshal(res.Outcome.Data.Data, &d); err != nil {
					t.Fatal(err)
				}
				var result string
				_ = json.Unmarshal(d.Result, &result)
				if result != tc.result {
					t.Errorf("%s: result %q, want %q", execution, result, tc.result)
				}
			}
		})
	}
}
