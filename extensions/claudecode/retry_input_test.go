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
	"github.com/open-conduit/open-conduit/extensions/claudecode"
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

// TestRunAgainIsToldInWords (#1725): an agent whose Work people ran again reads
// why in their words, once, or nothing of it beside the task. The first run
// failed before claude was there to answer.
func TestRunAgainIsToldInWords(t *testing.T) {
	again := func(id, reason string) domain.Event {
		return domain.Event{ID: domain.ID(id), Type: extension.TypeManualRetry, Source: extension.ManualSource, Data: domain.Payload{Schema: "core.manual.retry.v1", Data: []byte(`{"reason":"` + reason + `","expected_revision":7}`)}}
	}
	h := newHarness(t)
	h.mode("review")
	e := h.executor()
	first, _ := h.request("work/r", "exec-r1", 1, map[string]any{"binary": filepath.Join(h.root, "no-claude")})
	if res := h.run(e, first); res.Outcome.Kind != domain.OutcomeFailed {
		t.Fatalf("the first run: %+v", res.Outcome)
	}
	asked := first.Inputs[0]
	turn := func(execution string, inputs ...domain.Event) string {
		t.Helper()
		r, _ := h.request("work/r", execution, 1, nil, inputs...)
		h.run(e, r)
		prompts := h.prompts()
		got := prompts[len(prompts)-1]
		if strings.Contains(got, "core.manual") || strings.Contains(got, "expected_revision") {
			t.Errorf("%s was handed the raw event:\n%s", execution, got)
		}
		return got
	}
	if got, want := turn("exec-r2", asked, again("a1", ""), again("a2", "")), claudecode.RenderEvents([]domain.Event{asked}); !strings.HasSuffix(got, "## Already waiting\n\n"+want) {
		t.Errorf("a run again with no reason:\n%s", got)
	}
	if got := turn("exec-r3", again("a3", "")); !strings.HasSuffix(got, "## Since your last turn\n\n"+extension.RanAgain) {
		t.Errorf("a run again with nothing else to say:\n%s", got)
	}
	if got := turn("exec-r4", again("a4", "the key works now"), again("a5", "the key works now")); strings.Count(got, "Someone ran this again") != 1 || strings.Count(got, "> the key works now") != 1 {
		t.Errorf("a run again with a reason:\n%s", got)
	}
}

// TestAutomaticRetryIsToldInWords (#1757): an agent whose Work the host tried
// again by itself reads no more of it than one sentence, and that only when it
// has no other input. What it is told of the turn before stays: that it was cut
// off, or that it reached its time limit.
func TestAutomaticRetryIsToldInWords(t *testing.T) {
	due := func(id string) domain.Event {
		return domain.Event{ID: domain.ID(id), Type: extension.TypeRetryDue, Source: extension.RetrySource, Data: domain.Payload{Schema: "core.retry.due.v1", Data: []byte(`{"WorkID":"work/r","FailedExecutionID":"exec-failed"}`)}}
	}
	h := newHarness(t)
	e := h.executor()
	first, _ := h.request("work/r", "exec-r1", 1, map[string]any{"binary": filepath.Join(h.root, "no-claude")})
	if res := h.run(e, first); res.Outcome.Kind != domain.OutcomeFailed {
		t.Fatalf("the first run: %+v", res.Outcome)
	}
	asked := first.Inputs[0]
	turn := func(execution, mode string, inputs ...domain.Event) string {
		t.Helper()
		h.mode(mode)
		r, _ := h.request("work/r", execution, 1, nil, inputs...)
		h.run(e, r)
		prompts := h.prompts()
		got := prompts[len(prompts)-1]
		if strings.Contains(got, "core.retry") || strings.Contains(got, "FailedExecutionID") || strings.Contains(got, "exec-failed") {
			t.Errorf("%s was handed the raw event:\n%s", execution, got)
		}
		return got
	}
	const cutOff = "## Your last turn was cut off"
	if got, want := turn("exec-r2", "error", asked, due("d1")), claudecode.RenderEvents([]domain.Event{asked}); !strings.HasSuffix(got, "## Already waiting\n\n"+want) {
		t.Errorf("a retry of a turn that never began:\n%s", got)
	}
	if got := turn("exec-r3", "review", due("d2")); !strings.Contains(got, cutOff) || !strings.HasSuffix(got, "## Already waiting\n\n"+extension.TriedAgain) {
		t.Errorf("a retry of a turn that was cut off:\n%s", got)
	}
	if got := turn("exec-r4", "review", due("d3")); strings.Contains(got, cutOff) || !strings.HasSuffix(got, "## Since your last turn\n\n"+extension.TriedAgain) {
		t.Errorf("a retry with nothing else to say:\n%s", got)
	}
	limit := domain.Event{ID: "limit", Type: domain.TypeExecutionTimeout, Data: domain.Payload{Data: []byte(`{"TimeoutSeconds":3600}`)}}
	if got, want := turn("exec-r5", "review", limit, due("d4")), claudecode.RenderEvents([]domain.Event{limit}); !strings.Contains(want, "time limit of 1 hour") || !strings.HasSuffix(got, "## Since your last turn\n\n"+want) {
		t.Errorf("a retry after a turn that reached its time limit:\n%s", got)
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
