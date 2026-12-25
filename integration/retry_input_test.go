package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/claudecode"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// TestFailedCommandsRetryHasItsDelivery (#1409): a command that fails once
// finds the same delivery on its second try, where it found it on its first,
// though the daemon restarted between the two. Until then the operator is
// told that the delivery waits.
func TestFailedCommandsRetryHasItsDelivery(t *testing.T) {
	ctx := context.Background()
	// A script that knows only its own Event, as one on a webhook does.
	script := `cp "$OS_INPUT_FILE" "$HOME/input-$OS_ATTEMPT"
case "$OS_TRIGGER_TYPE" in
operator.order) [ "$OS_ATTEMPT" -gt 1 ] || { echo "smtp is down" >&2; exit 1; }; echo sent > "$HOME/sent" ;;
esac`
	state, bin := shellState(t, shellConfig(t, map[string]any{"command": script}))
	clock := conformance.NewClock()
	h := newShellHost(t, state, bin, clock, "daemon-1", false)
	e, err := h.operator().SubmitEvent(ctx, client.EventRequest{ScopeID: "ops", Type: "operator.order", DeliveryID: "order", CorrelationKey: &client.Key{Source: "ops", ExternalID: "order"},
		Data: &client.Payload{Schema: "fixture.order.v1", Data: json.RawMessage(`{"order":"A-17"}`)}}, "submit-order")
	if err != nil {
		t.Fatal(err)
	}
	h.runOnce(e.RoutedWorkID)
	if w, err := h.operator().Work(ctx, e.RoutedWorkID); err != nil || w.State != "ready" || w.Inputs == nil || *w.Inputs != 1 {
		t.Fatalf("the Work waiting for its retry: %+v (%v), want its delivery counted", w, err)
	}
	h.close()
	clock.Advance(6 * time.Minute)
	h = newShellHost(t, state, bin, clock, "daemon-2", false)
	if _, err = h.scheduler.Poll(ctx, h.timers, 20); err != nil {
		t.Fatal(err)
	}
	h.runOnce(e.RoutedWorkID)
	type event struct {
		ID, Type string
		Data     struct{ Data json.RawMessage }
	}
	read := func(name string) (in struct {
		Trigger event
		Inputs  []event
	}) {
		t.Helper()
		if err := json.Unmarshal([]byte(readFile(t, filepath.Join(state, name))), &in); err != nil {
			t.Fatal(err)
		}
		return in
	}
	first, second := read("input-1"), read("input-2")
	if string(first.Trigger.Data.Data) != `{"order":"A-17"}` || second.Trigger.ID != first.Trigger.ID || string(second.Trigger.Data.Data) != string(first.Trigger.Data.Data) {
		t.Fatalf("the retry was given %+v, want %+v", second.Trigger, first.Trigger)
	}
	if len(second.Inputs) != 2 || second.Inputs[0].ID != first.Trigger.ID || second.Inputs[1].Type != "core.retry.due" {
		t.Fatalf("the retry's inputs: %+v, want the delivery and then the retry", second.Inputs)
	}
	if readFile(t, filepath.Join(state, "sent")) != "sent\n" {
		t.Fatal("the retry ignored the delivery")
	}
}

// readingClaude is a fake Claude Code CLI that keeps its prompt as
// prompt.<attempt>, echoes it and files its session, and then fails while the
// file broken exists.
const readingClaude = `#!/bin/sh
session=""
while [ $# -gt 0 ]; do
  case "$1" in --session-id|--resume) session=$2; shift ;; esac
  shift
done
IFS= read -r line
printf '%s\n' "$line" > "$FAKE/prompt.$OS_ATTEMPT"
printf '{"type":"user","isReplay":true,"message":{"role":"user","content":"prompt"}}\n'
t="$CLAUDE_CONFIG_DIR/projects/$(pwd -P | sed 's/[^A-Za-z0-9]/-/g')"
mkdir -p "$t"; echo '{"type":"user"}' >> "$t/$session.jsonl"
[ -e "$FAKE/broken" ] && { echo "connection reset" >&2; exit 1; }
printf '{"type":"result","subtype":"success","is_error":false,"result":"ok","session_id":"%s","num_turns":1,"total_cost_usd":0,"structured_output":{"state":"review","summary":"done"}}\n' "$session"
`

// TestClaudeRetryHasTheMessageAFailedStartNeverRead (#1409) runs the
// scheduler over the claude-code executor. A message whose launch fails on a
// secret, and then on a workspace that isn't there, reaches the first prompt
// claude reads. Once claude has it, a turn that fails isn't told it again:
// the session it resumes was.
func TestClaudeRetryHasTheMessageAFailedStartNeverRead(t *testing.T) {
	ctx := context.Background()
	f, _ := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	dir := t.TempDir()
	binary := filepath.Join(dir, "claude")
	if err := os.WriteFile(binary, []byte(readingClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(dir, "workspace")
	config, _ := json.Marshal(map[string]any{"binary": binary, "playbook": "-", "dir": workspace, "env": map[string]string{"FAKE": dir, "CLAUDE_CONFIG_DIR": filepath.Join(dir, "config")}})
	routingRead(t, f, func(tx storage.Tx) error {
		scope, err := tx.Scope("routing-scope")
		if err != nil {
			return err
		}
		scope.Bindings = []domain.Binding{{Name: "fixture", Executor: "fixture", Config: domain.Payload{Schema: "open-conduit.binding.config.v1", Data: config}}}
		return tx.PutScope(scope, scope.Revision)
	})
	locked := true
	// scheduler is a daemon's, over the same state as the last one's.
	scheduler := func() *runtime.Scheduler {
		executor, err := claudecode.New(claudecode.Options{StateDir: filepath.Join(dir, "state"), Store: f.Store, Now: f.Clock.Now, PollInterval: 20 * time.Millisecond, Grace: 300 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		return newTestScheduler(t, f, runtime.SchedulerOptions{Owner: "daemon", LeaseDuration: time.Hour, Generation: "generation-1", Executors: map[string]extension.Executor{"fixture": executor},
			Retry: runtime.RetryPolicy{Delays: []time.Duration{time.Minute, time.Minute, time.Minute, time.Minute}},
			Secrets: func(context.Context, runtime.AttemptState) (map[string]string, error) {
				if locked {
					return nil, errors.New("the secret store is locked")
				}
				return nil, nil
			}})
	}
	timers, err := runtime.NewTimers(f.Store, f.Clock.Now, runtime.TimerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "thread"}
	message := routingEvent(f, "message", &key)
	message.Data = domain.Payload{Schema: "fixture.message.v1", Data: json.RawMessage(`{"text":"please use the staging bucket instead"}`)}
	if err := f.Driver.Accept(message); err != nil {
		t.Fatal(err)
	}
	requireRoute(t, f.Driver, "message")
	const work = domain.ID("work/thread")
	// run is one attempt, by a daemon of its own, and its outcome's reason.
	run := func(attempt string) string {
		t.Helper()
		s := scheduler()
		if _, err := s.Poll(ctx, timers, 20); err != nil {
			t.Fatal(err)
		}
		a, err := s.Start(ctx, work)
		if err == nil {
			err = s.Observe(ctx, a)
		} else if errors.Is(err, runtime.ErrSecretUnavailable) {
			err = nil
		}
		if err != nil {
			t.Fatalf("attempt %s: %v", attempt, err)
		}
		state, err := s.InspectAttempt(ctx, domain.ID(string(work)+"/attempt/"+attempt))
		if err != nil {
			t.Fatal(err)
		}
		var d struct{ Reason string }
		_ = json.Unmarshal(state.Result.Outcome.Data.Data, &d)
		f.Clock.Advance(2 * time.Minute)
		return d.Reason
	}
	told := func(attempt string) int {
		t.Helper()
		return strings.Count(readFile(t, filepath.Join(dir, "prompt."+attempt)), "please use the staging bucket instead")
	}

	if got := run("1"); got != domain.FailureSecret {
		t.Fatalf("the first attempt failed with %q", got)
	}
	locked = false
	if got := run("2"); got != "workspace_unavailable" {
		t.Fatalf("the second attempt failed with %q", got)
	}
	for _, d := range []string{workspace, filepath.Join(dir, "config")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "broken"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := run("3"); got != "error" || told("3") != 1 {
		t.Fatalf("the third attempt ended with %q, told the message %d times, want an error and once", got, told("3"))
	}
	if err := os.Remove(filepath.Join(dir, "broken")); err != nil {
		t.Fatal(err)
	}
	if got := run("4"); got != "status" || told("4") != 0 {
		t.Fatalf("the fourth attempt ended with %q, told the message %d times, want a status and not again", got, told("4"))
	}
}
