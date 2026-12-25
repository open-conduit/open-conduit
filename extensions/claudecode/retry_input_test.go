package claudecode_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// TestRetryIsShownWhatAFailedTurnWasGiven (#1409): however a turn fails, the
// prompts that reach the retry's session have its input: once from core when
// claude never read it, once from the session when it did, and once from the
// Work's record when that session is gone.
func TestRetryIsShownWhatAFailedTurnWasGiven(t *testing.T) {
	const asked = "please fix"
	for _, c := range []struct {
		name string
		// mode is how the fake ends the first turn, and config its binding.
		mode   string
		config func(h *harness) map[string]any
		took   bool
		// lose, when set, takes the session away before the retry.
		lose func(h *harness) error
	}{
		{name: "the workspace isn't there", config: func(h *harness) map[string]any { return map[string]any{"dir": filepath.Join(h.root, "gone")} }},
		{name: "claude isn't installed", config: func(h *harness) map[string]any { return map[string]any{"binary": filepath.Join(h.root, "no-claude")} }},
		{name: "claude dies before it reads", config: func(h *harness) map[string]any {
			dies := filepath.Join(h.root, "dies")
			if err := os.WriteFile(dies, []byte("#!/bin/sh\necho '{\"type\":\"system\",\"subtype\":\"init\"}'\nexit 1\n"), 0o755); err != nil {
				h.t.Fatal(err)
			}
			return map[string]any{"binary": dies}
		}},
		{name: "claude dies once it has made its session", config: func(h *harness) map[string]any {
			dies := filepath.Join(h.root, "dies")
			if err := os.WriteFile(dies, []byte(`#!/bin/sh
while [ "$1" != --session-id ]; do shift; done
t="$CLAUDE_CONFIG_DIR/projects/$(pwd -P | sed 's/[^A-Za-z0-9]/-/g')"
mkdir -p "$t"
echo '{"type":"session-owner","sessionId":"'"$2"'"}' > "$t/$2.jsonl"
echo '{"type":"system","subtype":"init"}'
exit 1
`), 0o755); err != nil {
				h.t.Fatal(err)
			}
			return map[string]any{"binary": dies}
		}},
		{name: "claude read it and failed", mode: "error", took: true},
		{name: "claude read it and its session is gone", mode: "error", took: true, lose: func(h *harness) error {
			return os.RemoveAll(filepath.Join(h.config, "projects"))
		}},
		// The agent can write there, so the host follows no link it finds.
		{name: "claude read it and its session is now a link", mode: "error", took: true, lose: func(h *harness) error {
			files, err := filepath.Glob(filepath.Join(h.config, "projects", "*", "*.jsonl"))
			if err != nil || len(files) != 1 {
				return fmt.Errorf("transcripts: %q %w", files, err)
			}
			elsewhere := filepath.Join(h.root, "elsewhere")
			return errors.Join(os.Rename(files[0], elsewhere), os.Symlink(elsewhere, files[0]))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			var config map[string]any
			if c.config != nil {
				config = c.config(h)
			}
			h.mode(c.mode)
			first, _ := h.request("work/r", "exec-r1", 1, config)
			retry, _ := h.request("work/r", "exec-r2", 1, nil)
			retry.Execution.Attempt = 2
			runs := 0
			conformance.RunRetryInput(t, conformance.RetryInputFixture{First: first, Retry: retry,
				Executor: func() extension.Executor {
					if runs++; runs == 2 {
						h.mode("review")
						if c.lose != nil {
							if err := c.lose(h); err != nil {
								t.Fatal(err)
							}
						}
					}
					return h.executor()
				},
				Shown: func(domain.Event) (int, error) {
					prompts := h.prompts()
					if c.lose != nil {
						prompts = prompts[1:]
					}
					n := strings.Count(strings.Join(prompts, "\n"), asked)
					if n > 1 {
						t.Errorf("the retry's session was shown the message %d times: %q", n, prompts)
					}
					return n, nil
				}})
			resumed := strings.Contains(slices.Clone(h.invocations())[len(h.invocations())-1], "resume=1")
			if resumed != (c.took && c.lose == nil) {
				t.Errorf("the retry resumed: %t", resumed)
			}
			// Only a session that has the message unanswered is sent back to it.
			prompts := h.prompts()
			if told := strings.Contains(prompts[len(prompts)-1], "## Your last turn was cut off"); told != resumed {
				t.Errorf("the retry was told that its last turn was cut off: %t, and resumed: %t", told, resumed)
			}
		})
	}
}

// TestTranscriptsAreReadOutsideTheStore: a store transaction holds up every
// other Work's writes, and the agent decides how long its files take to read.
// With the transcripts out of reach during each transaction, the next turn
// still finds its session.
func TestTranscriptsAreReadOutsideTheStore(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	first, _ := h.request("work/r", "exec-r1", 1, nil)
	h.run(e, first)

	projects, hidden := filepath.Join(h.config, "projects"), filepath.Join(h.config, "hidden")
	hid := 0
	h.store.during = func() func() {
		if err := os.Rename(projects, hidden); err != nil {
			t.Error(err)
		}
		hid++
		return func() {
			if err := os.Rename(hidden, projects); err != nil {
				t.Error(err)
			}
			// Once the turn is recorded claude starts, and needs them.
			if strings.Contains(string(h.store.kv["claude-code\x00work/work/r"]), `"pending"`) {
				h.store.during = nil
			}
		}
	}
	next, _ := h.request("work/r", "exec-r2", 1, nil)
	h.run(e, next)
	if hid == 0 || h.store.during != nil {
		t.Fatalf("the transcripts were hidden %d times, and not until the turn was recorded", hid)
	}
	if last := h.invocations(); len(last) != 2 || !strings.Contains(last[1], "resume=1") {
		t.Errorf("the second turn didn't resume its session: %q", last)
	}
}
