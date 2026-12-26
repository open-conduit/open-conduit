package antigravity_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// What the CLI (1.6.4) says of a github.wait it makes, and of the answer (#1482).
const (
	waitStarted = `{"event":"step_update","step_update":{"conversation_id":"conversation-1","step_index":4,"state":"ACTIVE","step_type":"tool","tool_name":"mcp_open-conduit_call","tool_info":{"name":"mcp_open-conduit_call","parameters":{"operation":"github.wait","input":{"conditions":["issue:1:closed"],"reason":"issue 1 & <2>"}}}}}`
	waitDone    = `{"event":"step_update","step_update":{"conversation_id":"conversation-1","step_index":4,"state":"DONE","step_type":"tool","tool_name":"mcp_open-conduit_call","tool_info":{"name":"mcp_open-conduit_call","parameters":{"operation":"github.wait","input":{"conditions":["issue:1:closed"],"reason":"issue 1 & <2>"}},"output":"{}"}}}`

	toldHeading = "## Your last turn ended before these calls were answered\n\n"
	toldWait    = `github.wait {"conditions":["issue:1:closed"],"reason":"issue 1 & <2>"}`
)

// says has the fake's first turn say events before its last message.
func (f *fixture) says(events ...string) {
	f.t.Helper()
	script := "if [ \"$n\" = 1 ]; then cat <<'EOF'\n" + strings.Join(events, "\n") + "\nEOF\nfi\n"
	if err := os.WriteFile(filepath.Join(f.fake, "tidy"), []byte(script), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// TestTurnThatEndsBeforeItsCallIsAnswered (#1482): a turn that ends well with a
// toolbelt call it was given no answer to isn't taken at its word: it fails, to
// be tried again at once, and the next one resumes the conversation and is told
// which call was dropped. The one after,
// whose predecessor left nothing open, isn't. The control: with the answer in,
// the same turn hands the Work back as it says.
func TestTurnThatEndsBeforeItsCallIsAnswered(t *testing.T) {
	t.Parallel()
	opened := domain.Event{ID: "ev-1", Type: "github.issue.open", Data: domain.Payload{Data: []byte(`{"title":"Header wobbles"}`)}}
	for name, structured := range map[string]bool{"structured": true, "unstructured": false} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.says(waitStarted)
			e, cfg := f.executor(), f.config(map[string]any{"structured": structured}, nil)
			before := time.Now()
			res := run(t, e, request("work-w", "exec-1", cfg, opened))
			if res.Outcome.Kind != domain.OutcomeFailed || data(t, res).Reason != "unanswered_call" || !strings.Contains(res.Outcome.Summary, "github.wait") {
				t.Fatalf("the turn that dropped its call: %+v", res.Outcome)
			}
			if res.Permanent || res.RetryHint == nil || res.RetryHint.ResetAt == nil || res.RetryHint.ResetAt.Before(before.Add(-time.Second)) || res.RetryHint.ResetAt.After(time.Now()) {
				t.Fatalf("tried again on %+v (permanent %v), want at once", res.RetryHint, res.Permanent)
			}

			res = run(t, e, request("work-w", "exec-2", cfg, opened))
			if res.Outcome.Kind == domain.OutcomeFailed {
				t.Fatalf("the turn that was told: %+v", res.Outcome)
			}
			if call := f.read("call-2"); resumes(call) != "conversation-1" {
				t.Fatalf("the conversation wasn't resumed:\n%s", call)
			}
			in := f.read("stdin-2")
			if told, rest := strings.Index(in, toldHeading), strings.Index(in, "## Since your last turn"); told < 0 || rest < told || !strings.Contains(in, "\n"+toldWait+"\n") || !strings.Contains(in, "Header wobbles") {
				t.Fatalf("the next turn was given:\n%s", in)
			}

			run(t, e, request("work-w", "exec-3", cfg, opened))
			if in := f.read("stdin-3"); strings.Contains(in, toldHeading) {
				t.Fatalf("a turn after an answered one was told of a call:\n%s", in)
			}
		})
	}

	t.Run("answered", func(t *testing.T) {
		f := newFixture(t)
		f.says(waitStarted, waitDone)
		if res := run(t, f.executor(), request("work-w", "exec-1", f.config(nil, nil), opened)); res.Outcome.Kind != domain.OutcomeHandoff || res.RetryHint != nil {
			t.Fatalf("an answered call: %+v", res.Outcome)
		}
	})
	t.Run("another server's", func(t *testing.T) {
		f := newFixture(t)
		f.says(strings.ReplaceAll(waitStarted, "mcp_open-conduit_call", "mcp_docs_call"))
		if res := run(t, f.executor(), request("work-w", "exec-1", f.config(nil, nil), opened)); res.Outcome.Kind != domain.OutcomeHandoff {
			t.Fatalf("a call to a server that isn't the toolbelt: %+v", res.Outcome)
		}
	})
}

// TestToldOfADroppedCallOnceItMatters: a retry the CLI never starts leaves the
// call still to be told of, in a new conversation as in the old. A Work that
// parked did so on the wait it was given no answer to, so the turn that wakes
// it isn't told the wait was never set.
func TestToldOfADroppedCallOnceItMatters(t *testing.T) {
	t.Parallel()
	t.Run("a retry that never started", func(t *testing.T) {
		f := newFixture(t)
		f.says(waitStarted)
		e := f.executor()
		run(t, e, request("work-w", "exec-1", f.config(nil, nil)))
		run(t, e, request("work-w", "exec-2", f.config(nil, map[string]string{"FAKE_RESUMED_DIES": "early"})))
		run(t, e, request("work-w", "exec-3", f.config(nil, nil)))
		if in := f.read("stdin-3"); !strings.Contains(in, toldWait) {
			t.Fatalf("the first turn to start was given:\n%s", in)
		}
	})
	t.Run("a new conversation", func(t *testing.T) {
		f := newFixture(t)
		f.says(waitStarted)
		if err := os.WriteFile(filepath.Join(f.fake, "context"), []byte("1000"), 0o600); err != nil {
			t.Fatal(err)
		}
		home := filepath.Join(f.fake, "home")
		cfg := f.config(nil, map[string]string{"HOME": home})
		e := f.executor()
		run(t, e, request("work-w", "exec-1", cfg))
		if err := os.RemoveAll(home); err != nil {
			t.Fatal(err)
		}
		run(t, e, request("work-w", "exec-2", cfg))
		if in := f.read("stdin-2"); !strings.Contains(in, "## Handoff from your last session") || !strings.Contains(in, toldWait) {
			t.Fatalf("the new conversation was given:\n%s", in)
		}
	})
	t.Run("parked on it", func(t *testing.T) {
		f := newFixture(t)
		f.says(waitStarted)
		e, cfg := f.executor(), f.config(nil, nil)
		run(t, e, request("work-w", "exec-1", cfg))
		h, err := e.Resume(context.Background(), request("work-w", "exec-1", cfg, domain.Event{ID: "ev-closed", Type: "github.issue.closed"}), domain.Payload{})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var res extension.Result
		if res, err = h.Wait(ctx); err != nil || res.Outcome.Kind != domain.OutcomeHandoff {
			t.Fatalf("the wake: %+v %v", res.Outcome, err)
		}
		if in := f.read("stdin-2"); strings.Contains(in, toldHeading) || !strings.Contains(in, "github.issue.closed") {
			t.Fatalf("the wake was given:\n%s", in)
		}
	})
}
