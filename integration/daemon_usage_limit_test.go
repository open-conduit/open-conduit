package integration_test

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// limitClaude is a fake Claude Code whose accounts can be at their limit: a
// turn signed in with a credential listed in the limited file meets the usage
// limit, resetting at the time in the reset file; one in the away file finds its
// provider overloaded; one in the broken file fails as any turn might; any other
// ends, but that of the Work in the linger file waits for the let-go file once
// the model has answered. Every one first says what is in the
// credential's figures file, when there is one. Each launch is recorded with what it
// signed in with, its session and whether it resumed it.
const limitClaude = `#!/bin/sh
session=""; resume=0
while [ $# -gt 0 ]; do
  case "$1" in
    --session-id) session=$2; shift ;;
    --resume) session=$2; resume=1; shift ;;
  esac
  shift
done
f=${FAKE_DIR:?}
who="$CLAUDE_CODE_OAUTH_TOKEN$ANTHROPIC_API_KEY"
t="$CLAUDE_CONFIG_DIR/projects/$(pwd -P | sed 's/[^A-Za-z0-9]/-/g')"
mkdir -p "$t"
IFS= read -r line
printf '%s %s %s %s\n' "$OS_WORK_ID" "$who" "$session" "$resume" >> "$f/launches"
echo '{"type":"system","subtype":"init"}'
echo '{"type":"user"}' >> "$t/$session.jsonl"
cat "$f/figures-$who" 2>/dev/null
if grep -qx "$who" "$f/limited" 2>/dev/null; then
  echo '{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":'"$(cat "$f/reset")"',"rateLimitType":"five_hour"}}'
  echo '{"type":"result","subtype":"success","is_error":true,"api_error":"usage_limit_reached","num_turns":1,"total_cost_usd":0,"session_id":"'"$session"'","result":"You have hit your limit"}'
  exit 1
fi
if grep -qx "$who" "$f/away" 2>/dev/null; then
  echo '{"type":"assistant","parent_tool_use_id":null,"message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"API Error: 529 Overloaded"}]},"error":"server_error"}'
  echo '{"type":"result","subtype":"success","is_error":true,"api_error_status":529,"num_turns":1,"total_cost_usd":0,"session_id":"'"$session"'","result":"API Error: 529 Overloaded"}'
  exit 1
fi
if grep -qx "$who" "$f/broken" 2>/dev/null; then echo boom >&2; exit 1; fi
if grep -qx "$OS_WORK_ID" "$f/linger" 2>/dev/null; then
  echo '{"type":"assistant","parent_tool_use_id":null,"message":{"model":"claude-x","role":"assistant","content":[{"type":"text","text":"Looking."}]}}'
  while [ ! -e "$f/let-go" ]; do [ -d "$f" ] || exit 1; sleep 0.05; done
fi
printf '{"type":"result","subtype":"success","is_error":false,"result":"ok","session_id":"%s","num_turns":1,"total_cost_usd":0,"structured_output":{"state":"finished","summary":"done","handoff":""},"modelUsage":{}}\n' "$session"
`

// limitDrill is a daemon with two Claude agents, plan and api, each on a
// credential of its own that the test replaces and puts at its limit, and two
// bindings that never run.
type limitDrill struct {
	*drill
	reset time.Time
}

func newLimitDrill(t *testing.T) *limitDrill {
	t.Helper()
	d := &limitDrill{drill: newDrill(t), reset: time.Now().Add(3 * time.Hour).Truncate(time.Second)}
	binary := filepath.Join(d.root, "claude")
	if err := os.WriteFile(binary, []byte(limitClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	ops := []string{"read_context", "declare_outcome"}
	binding := func(name, secret, variable string) map[string]any {
		return map[string]any{"name": name, "executor": "claude-code", "requires": map[string]any{"toolbelt": "mcp"}, "operations": ops, "secret_names": []string{secret},
			"config": map[string]any{"binary": binary, "playbook": "-", "secret_env": map[string]string{secret: variable},
				"env": map[string]string{"FAKE_DIR": d.root, "CLAUDE_CONFIG_DIR": filepath.Join(d.root, "claude-config")}}}
	}
	cfg, _ := json.Marshal(map[string]any{
		"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{1, 1}, "secret_store": map[string]any{"scheme": "file"}}, "connections": []any{},
		"scopes": []any{map[string]any{
			"id": "drill", "name": "Drill",
			"authorization": map[string]any{"connections": []any{}, "operations": ops, "read_scopes": []any{}},
			"bindings": []any{binding("plan", "claude-plan", "CLAUDE_CODE_OAUTH_TOKEN"), binding("api", "claude-key", "ANTHROPIC_API_KEY"),
				map[string]any{"name": "chat", "executor": "chat-completions", "requires": map[string]any{"toolbelt": "sdk"}, "operations": ops, "secret_names": []string{},
					"config": map[string]any{"base_url": "http://127.0.0.1:1/v1", "model": "m"}},
				map[string]any{"name": "job", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": ops, "secret_names": []string{}, "config": map[string]any{"command": "true"}}},
			"routes":      []any{},
			"secret_refs": map[string]any{"claude-plan": "stored:claude-plan", "claude-key": "stored:claude-key"},
		}},
	})
	if err := os.WriteFile(d.config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	d.set("reset", strconv.FormatInt(d.reset.Unix(), 10))
	d.start("")
	d.secret("claude-plan", "plan-one")
	d.secret("claude-key", "key-one")
	return d
}

func (d *limitDrill) set(name, value string) {
	d.t.Helper()
	if err := os.WriteFile(filepath.Join(d.root, name), []byte(value+"\n"), 0o600); err != nil {
		d.t.Fatal(err)
	}
}

func (d *limitDrill) secret(name, value string) {
	d.t.Helper()
	if _, err := d.c.SetSecret(context.Background(), name, value, "file"); err != nil {
		d.t.Fatal(err)
	}
}

// begin creates Work on a binding, with input for its first turn.
func (d *limitDrill) begin(name, binding string) string {
	d.t.Helper()
	w, err := d.c.CreateWork(context.Background(), client.WorkRequest{ScopeID: "drill", Kind: "drill.work", Binding: binding}, "begin-"+name)
	if err != nil {
		d.t.Fatal(err)
	}
	return w.Work.ID
}

func (d *limitDrill) get(id string) client.Work {
	d.t.Helper()
	w, err := d.c.Work(context.Background(), id)
	if err != nil {
		d.t.Fatal(err)
	}
	return w
}

// held waits for id to be held at its usage limit, by a hold other than not.
func (d *limitDrill) held(id, not string) client.Hold {
	d.t.Helper()
	var h client.Hold
	d.until(id+" held at its limit", 30*time.Second, func() bool {
		w := d.get(id)
		if w.Hold == nil || w.Hold.Kind != client.HoldUsageLimit || w.Hold.EventID == not {
			return false
		}
		h = *w.Hold
		return true
	})
	return h
}

func (d *limitDrill) completed(id string) {
	d.t.Helper()
	d.until(id+" completed", 30*time.Second, func() bool { return d.get(id).State == "completed" })
}

// launch is one run of the fake: what it signed in with, its session and
// whether it resumed it.
type launch struct {
	who, session string
	resumed      bool
}

func (d *limitDrill) launches(id string) []launch {
	b, _ := os.ReadFile(filepath.Join(d.root, "launches"))
	var out []launch
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) == 4 && f[0] == id {
			out = append(out, launch{f[1], f[2], f[3] == "1"})
		}
	}
	return out
}

func (d *limitDrill) release(id string) {
	d.t.Helper()
	if _, err := d.c.ReleaseWork(context.Background(), id, d.get(id).Revision, "try now", "release-"+d.get(id).Revision+id); err != nil {
		d.t.Fatal(err)
	}
}

// TestUsageLimitHoldsTheAccount (#1404): a limit on one agent's credential
// holds its Work and no other agent's. The hold says when it ends and what it
// is on, takes no retry however often it is met, and ends when the credential
// is replaced, going on in the same session.
func TestUsageLimitHoldsTheAccount(t *testing.T) {
	d := newLimitDrill(t)
	d.set("limited", "plan-one")
	first := d.begin("first", "plan")
	h := d.held(first, "")
	if h.Account != "claude-plan" || h.ResetsAt != d.reset.UTC().Format(time.RFC3339Nano) || h.Until != d.reset.Add(2*time.Minute).UTC().Format(time.RFC3339Nano) {
		t.Fatalf("hold %+v", h)
	}
	if !strings.HasPrefix(h.Reason, "Claude Code is at its usage limit until ") || !strings.HasSuffix(h.Reason, ". It carries on by itself then.") {
		t.Fatalf("reason %q", h.Reason)
	}
	// Every agent on another account, whatever runs it; a shell job has none.
	if !slices.Equal(h.CarryOn, []string{"api", "chat"}) {
		t.Fatalf("carry on with %v, want api and chat", h.CarryOn)
	}

	// Other Work on the account is held before it starts; the other agent's
	// runs, which it didn't while a limit was the whole executor's.
	second, other := d.begin("second", "plan"), d.begin("other", "api")
	d.completed(other)
	d.held(second, "")
	if n := len(d.launches(second)); n != 0 {
		t.Fatalf("%d launches of Work whose account was already at its limit", n)
	}

	// The reset is when the daemon next has something to do.
	d.until("the daemon quiescent until the reset", 30*time.Second, func() bool {
		q, err := d.c.Quiescence(context.Background())
		return err == nil && q.Quiescent && q.Until != nil && q.Until.Equal(d.reset.Add(2*time.Minute))
	})

	// An operator's release tries it at once, and it is held again. Two
	// retries are configured; five limits spend neither.
	for n := 2; n <= 5; n++ {
		d.release(first)
		h = d.held(first, h.EventID)
		if got := len(d.launches(first)); got != n {
			t.Fatalf("%d launches after %d releases", got, n-1)
		}
	}
	// Each of those is a turn in its history, and none a failure to retry.
	runs, err := d.c.Runs(context.Background(), url.Values{"work_id": {first}})
	if err != nil || len(runs.Items) != 5 {
		t.Fatalf("%d runs, %v", len(runs.Items), err)
	}
	for _, r := range runs.Items {
		if r.State != "failed" || !r.UsageLimited() || r.Retry != nil {
			t.Fatalf("a limited run reads %s %q, retry %+v", r.State, r.LaunchState, r.Retry)
		}
	}

	// An operator may hold it themselves meanwhile, and nothing below ends
	// their hold.
	parked := d.begin("parked", "plan")
	d.held(parked, "")
	if _, err = d.c.HoldWork(context.Background(), parked, d.get(parked).Revision, "mine", "hold-parked"); err != nil {
		t.Fatal(err)
	}

	d.secret("claude-plan", "plan-two")
	d.completed(first)
	d.completed(second)
	got := d.launches(first)
	last := got[len(got)-1]
	if last.who != "plan-two" || !last.resumed || last.session != got[0].session {
		t.Fatalf("the turn after the limit was %+v, want session %s resumed on the new credential", last, got[0].session)
	}
	if w := d.get(parked); w.Hold == nil || w.Hold.Kind != "" || w.Hold.Reason != "mine" || w.State != "ready" {
		t.Fatalf("an operator's hold ended with the limit: %+v", w)
	}

	// Nothing kept or shown holds a credential.
	d.kill()
	for _, value := range []string{"plan-one", "plan-two", "key-one"} {
		for _, name := range []string{"conduit.db", "conduit.db-wal"} {
			if b, _ := os.ReadFile(filepath.Join(d.state, name)); strings.Contains(string(b), value) {
				t.Errorf("%s holds the credential %s", name, value)
			}
		}
	}
}

// TestUsageLimitCarriesOnWithAnotherAgent: moving held Work to a binding on
// another account starts it there, with what it was sent.
func TestUsageLimitCarriesOnWithAnotherAgent(t *testing.T) {
	d := newLimitDrill(t)
	d.set("limited", "plan-one")
	id := d.begin("moved", "plan")
	h := d.held(id, "")
	if _, err := d.c.RebindWork(context.Background(), id, d.get(id).Revision, h.CarryOn[0], "carry on", "move-1"); err != nil {
		t.Fatal(err)
	}
	d.completed(id)
	if got := d.launches(id); len(got) != 2 || got[1].who != "key-one" {
		t.Fatalf("launches %+v, want one on each credential", got)
	}

	// An ordinary failure still spends its retries and gives up, on an account
	// that isn't at a limit while another is.
	d.set("broken", "key-one")
	broken := d.begin("broken", "api")
	d.until("the retries spent", 30*time.Second, func() bool {
		runs, err := d.c.Runs(context.Background(), url.Values{"work_id": {broken}})
		return err == nil && len(runs.Items) == 3 && slices.ContainsFunc(runs.Items, func(r client.Run) bool { return r.Retry != nil && r.Retry.Exhausted })
	})
	if w := d.get(broken); w.Hold != nil {
		t.Fatalf("an ordinary failure was held: %+v", w.Hold)
	}
}

// TestUsageLimitOutlivesTheDaemon: a daemon that was stopped as the limit
// reset carries the Work on when it starts again; one that starts before then
// holds it still.
func TestUsageLimitOutlivesTheDaemon(t *testing.T) {
	d := newLimitDrill(t)
	d.set("limited", "plan-one")
	id := d.begin("slept", "plan")
	h := d.held(id, "")
	d.kill()
	d.start("")
	other := d.begin("control", "api")
	d.completed(other)
	if again := d.get(id).Hold; again == nil || again.EventID != h.EventID || len(d.launches(id)) != 1 {
		t.Fatalf("a restart before the reset left the hold %+v with %d launches", again, len(d.launches(id)))
	}
	d.kill()
	d.set("limited", "nobody")
	passLimits(t, d.state)
	d.start("")
	d.completed(id)
	if got := d.launches(id); len(got) != 2 || !got[1].resumed || got[1].session != got[0].session {
		t.Fatalf("after the reset: %+v, want the same session resumed", got)
	}
}

// limitCodex is a fake Codex at its usage limit until the free file is there, and
// whose provider is overloaded while the codex-away file is.
// Its session file has each turn's message, which Codex saves before it asks
// the provider, and the plan's windows from the windows file, if any.
const limitCodex = `#!/bin/sh
case "$1" in --version) echo "codex-cli 0.177.1"; exit 0 ;; esac
resume=0
for a in "$@"; do [ "$a" = resume ] && resume=1; done
message=$(sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' | awk '{printf "%s\\n", $0}')
echo "$resume" >> "$FAKE_DIR/launches"
[ $resume = 0 ] && echo '{"type":"thread.started","thread_id":"thread-1"}'
echo '{"type":"turn.started"}'
day="$CODEX_HOME/sessions/2026/12/25"
mkdir -p "$day"
printf '{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"%s"}]}}\n' "$message" >> "$day/rollout-2026-12-25T00-00-00-thread-1.jsonl"
if [ -e "$FAKE_DIR/codex-away" ]; then
  echo '{"type":"turn.failed","error":{"message":"unexpected status 529 <unknown status code>: Overloaded, url: http://127.0.0.1/v1/responses"}}'
  exit 1
fi
if [ -e "$FAKE_DIR/free" ]; then
  printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"{\"state\":\"finished\",\"summary\":\"done\",\"handoff\":\"\",\"report\":\"\"}"}}'
  echo '{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1}}'
  exit 0
fi
printf '{"type":"event_msg","payload":{"type":"token_count","info":null,"rate_limits":%s}}\n' "$(cat "$FAKE_DIR/windows" 2>/dev/null || echo null)" >> "$day/rollout-2026-12-25T00-00-00-thread-1.jsonl"
echo '{"type":"turn.failed","error":{"message":"You have hit your usage limit. Try again later."}}'
exit 1
`

// TestCodexUsageLimit: Codex's reset is read from its session file; without
// one the Work is tried every half hour. Either way it goes on in its thread.
func TestCodexUsageLimit(t *testing.T) {
	d := &limitDrill{drill: newDrill(t), reset: time.Now().Add(50 * time.Hour).Truncate(time.Second)}
	binary := filepath.Join(d.root, "codex")
	if err := os.WriteFile(binary, []byte(limitCodex), 0o755); err != nil {
		t.Fatal(err)
	}
	ops := []string{"read_context", "declare_outcome"}
	cfg, _ := json.Marshal(map[string]any{
		"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{1}}, "connections": []any{},
		"scopes": []any{map[string]any{
			"id": "drill", "name": "Drill",
			"authorization": map[string]any{"connections": []any{}, "operations": ops, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "agent", "executor": "codex", "requires": map[string]any{"toolbelt": "mcp"}, "operations": ops, "secret_names": []any{},
				"config": map[string]any{"binary": binary, "playbook": "-", "env": map[string]string{"FAKE_DIR": d.root, "CODEX_HOME": filepath.Join(d.root, "codex-home")}}}},
			"routes": []any{}, "secret_refs": map[string]any{},
		}},
	})
	if err := os.WriteFile(d.config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	before := time.Now()
	id := d.begin("codex", "agent")
	h := d.held(id, "")
	until, _ := time.Parse(time.RFC3339Nano, h.Until)
	if h.Account != "Codex login" || h.ResetsAt != "" || h.Reason != "Codex is at its usage limit. It's tried again every 30 minutes." || until.Before(before.Add(30*time.Minute)) || until.After(time.Now().Add(30*time.Minute)) {
		t.Fatalf("with no reset: %+v", h)
	}
	d.set("windows", `{"primary":{"used_percent":31.0,"window_minutes":300,"resets_at":1},"secondary":{"used_percent":100.0,"window_minutes":10080,"resets_at":`+strconv.FormatInt(d.reset.Unix(), 10)+`}}`)
	d.release(id)
	h = d.held(id, h.EventID)
	if h.ResetsAt != d.reset.UTC().Format(time.RFC3339Nano) || h.Until != d.reset.Add(2*time.Minute).UTC().Format(time.RFC3339Nano) || !strings.HasPrefix(h.Reason, "Codex is at its usage limit until ") {
		t.Fatalf("with a reset: %+v", h)
	}
	d.set("free", "")
	d.release(id)
	d.completed(id)
	if got := strings.Fields(readFile(t, filepath.Join(d.root, "launches"))); !slices.Equal(got, []string{"0", "1", "1"}) {
		t.Fatalf("launches resumed %v, want the thread started once and resumed after", got)
	}
}

// passLimits moves a stopped daemon's usage limits into the past, as if it had
// slept through their reset.
func passLimits(t *testing.T, state string) {
	t.Helper()
	store, err := sqlite.Open(context.Background(), filepath.Join(state, "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	past, moved := time.Now().Add(-time.Hour).UTC(), 0
	if err = store.Transact(context.Background(), storage.Guard{Now: time.Now()}, func(tx storage.Tx) error {
		moved = 0
		rows, err := tx.List("core.limit.accounts", "")
		if err != nil {
			return err
		}
		for _, row := range rows {
			var l map[string]any
			if err = json.Unmarshal(row.Value, &l); err != nil {
				return err
			}
			l["until"], l["resets_at"] = past, past.Add(-2*time.Minute)
			b, _ := json.Marshal(l)
			if err = tx.Put("core.limit.accounts", row.Key, b); err != nil {
				return err
			}
		}
		timers, err := tx.ListTimers()
		if err != nil {
			return err
		}
		for _, timer := range timers {
			if timer.Event.Type != "core.limit.due" {
				continue
			}
			if err = tx.DeleteTimer(timer.ID, timer.Revision); err != nil {
				return err
			}
			timer.FireAt, timer.Event.OccurredAt, timer.Event.ReceivedAt, timer.Revision = past, past, past, domain.Revision(0)
			if err = tx.PutTimer(timer, 0); err != nil {
				return err
			}
			moved++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if moved == 0 {
		t.Fatal("no usage-limit timer was armed")
	}
}
