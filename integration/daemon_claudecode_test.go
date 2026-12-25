package integration_test

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// daemonClaude is a fake Claude Code CLI for the composed daemon. It reads
// stream-json user messages (two when the first names the hold-for word,
// otherwise one), echoes
// each back as a replay, writes the session transcript where claude keeps it
// and ends with a structured status. Modes (the mode file): review; wait
// (block until released, so a daemon kill finds it alive); mcp (drive the
// toolbelt's MCP server named in --mcp-config: initialize, list tools, read
// context and wait for agent.wake, then end the turn "building"); task (run
// task.sh as a background task and park on it, having copied the log of the
// one that woke it, if one did, to log-<turn>); task-read (only copy the log).
const daemonClaude = `#!/bin/sh
session=""; resume=0; mcp=""
while [ $# -gt 0 ]; do
  case "$1" in
    --session-id) session=$2; shift ;;
    --resume) session=$2; resume=1; shift ;;
    --mcp-config) mcp=$2; shift ;;
  esac
  shift
done
f=${FAKE_DIR:?}
mode=$(cat "$f/mode" 2>/dev/null || echo review)
printf '%s session=%s resume=%s\n' "$OS_EXECUTION_ID" "$session" "$resume" >> "$f/invocations"
printf '%s %s\n' "${OC_DRILL_PROXY:-unset}" "${OC_DRILL_OTHER:-unset}" > "$f/pass-env"
t="$CLAUDE_CONFIG_DIR/projects/$(pwd -P | sed 's/[^A-Za-z0-9]/-/g')"
mkdir -p "$t"
echo '{"type":"system","subtype":"init"}'
n=0
while IFS= read -r line; do
  n=$((n+1))
  printf '%s\n' "$line" >> "$f/stdin"
  content=$(printf '%s' "$line" | sed -E 's/^\{"message":\{"content":"(.*)","role":"user"\},"type":"user"\}$/\1/')
  printf '{"type":"user","isReplay":true,"message":{"role":"user","content":"%s"}}\n' "$content"
  if [ "$n" -eq 1 ]; then
    : > "$f/started"
    want=1
    hold=$(cat "$f/hold-for" 2>/dev/null)
    if [ -n "$hold" ] && printf '%s' "$line" | grep -q "$hold"; then want=2; fi
  fi
  [ "$n" -ge "$want" ] && break
done
state=review
case "$mode" in
wait)
  echo $$ > "$f/pid"
  while [ ! -e "$f/release" ]; do sleep 0.05; done ;;
mcp)
  cmd=$(sed -n 's/.*"command": "\(.*\)",*$/\1/p' "$mcp")
  ep=$(sed -n 's/.*"OS_ENDPOINT": "\(.*\)",*$/\1/p' "$mcp")
  tf=$(sed -n 's/.*"OS_TOKEN_FILE": "\(.*\)",*$/\1/p' "$mcp")
  printf '%s\n' \
    '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"fake","version":"0"}}}' \
    '{"jsonrpc":"2.0","method":"notifications/initialized"}' \
    '{"jsonrpc":"2.0","id":2,"method":"tools/list"}' \
    '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read_context","arguments":{}}}' \
    '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"wait","arguments":{"match":{"types":["agent.wake"]},"timeout_seconds":3600,"request_id":"wait-1"}}}' \
    | env OS_ENDPOINT="$ep" OS_TOKEN_FILE="$tf" "$cmd" mcp > "$f/mcp-out"
  state=building ;;
task*)
  turn=$(wc -l < "$f/invocations" | tr -d ' ')
  log=$(printf '%s' "$content" | sed -n 's/.*Log: \([^\\"]*\).*/\1/p')
  if [ -n "$log" ]; then cat "$log" > "$f/log.tmp" && mv "$f/log.tmp" "$f/log-$turn"; fi
  if [ "$mode" = task ]; then
    cmd=$(sed -n 's/.*"command": "\(.*\)",*$/\1/p' "$mcp")
    export OS_ENDPOINT="$(sed -n 's/.*"OS_ENDPOINT": "\(.*\)",*$/\1/p' "$mcp")" OS_TOKEN_FILE="$(sed -n 's/.*"OS_TOKEN_FILE": "\(.*\)",*$/\1/p' "$mcp")"
    "$cmd" call claude-code.task.start --request-id "start-$turn" --data "{\"command\":\"sh $f/task.sh $turn\",\"name\":\"t$turn\"}" > "$f/start-$turn" 2>&1
    "$cmd" call claude-code.task.wait --request-id "wait-$turn" > "$f/wait-$turn" 2>&1
    state=building
  fi ;;
esac
echo '{"type":"user"}' >> "$t/$session.jsonl"
turns=$(wc -l < "$t/$session.jsonl" | tr -d ' ')
printf '{"type":"result","subtype":"success","is_error":false,"result":"ok","session_id":"%s","num_turns":1,"total_cost_usd":%s,"structured_output":{"state":"%s","summary":"turn %s","handoff":"note %s"},"modelUsage":{"claude-x":{"inputTokens":%s,"outputTokens":1,"cacheReadInputTokens":0,"cacheCreationInputTokens":0}}}\n' "$session" "$turns" "$state" "$turns" "$turns" $((turns*10))
`

func claudeDrillConfig(root, binary string) []byte {
	ops := []string{"read_context", "declare_outcome", "wait"}
	cfg := map[string]any{
		"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{1}}, "connections": []any{},
		"scopes": []any{map[string]any{
			"id": "drill", "name": "Drill",
			"authorization": map[string]any{"connections": []any{}, "operations": ops, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "agent", "executor": "claude-code", "requires": map[string]any{"toolbelt": "mcp", "inject": true, "resume": true}, "operations": ops, "secret_names": []any{}, "pass_env": []string{"OC_DRILL_PROXY"},
				"config": map[string]any{"binary": binary, "cold_turns": "resume",
					"env": map[string]string{"FAKE_DIR": root, "CLAUDE_CONFIG_DIR": filepath.Join(root, "claude-config")}}}},
			"routes":      []any{map[string]any{"name": "incoming", "handler": "manual", "binding": "agent", "active_policy": "inject", "config": map[string]any{}}},
			"secret_refs": map[string]any{},
		}},
	}
	b, _ := json.Marshal(cfg)
	return b
}

// TestDaemonClaudeCodePassEnv: a variable of the daemon's environment that
// the binding's pass_env names reaches claude, though the executor runs as
// a package whose own environment is sanitized: the host resolves it and
// passes it (ExecutionContext.HostEnv). One the binding doesn't name never
// reaches claude (negative control).
func TestDaemonClaudeCodePassEnv(t *testing.T) {
	t.Setenv("OC_DRILL_PROXY", "http://proxy.test:3128")
	t.Setenv("OC_DRILL_OTHER", "not-for-the-agent")
	d := newDrill(t)
	binary := filepath.Join(d.root, "claude")
	if err := os.WriteFile(binary, []byte(daemonClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.config, claudeDrillConfig(d.root, binary), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	if _, err := d.c.SubmitEvent(context.Background(), client.EventRequest{ScopeID: "drill", Type: "agent.start", DeliveryID: "start-1", CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit-start-1"); err != nil {
		t.Fatal(err)
	}
	var got string
	d.until("claude launched", 30*time.Second, func() bool {
		b, err := os.ReadFile(filepath.Join(d.root, "pass-env"))
		got = strings.TrimSpace(string(b))
		return err == nil && got != ""
	})
	if got != "http://proxy.test:3128 unset" {
		t.Fatalf("claude saw the proxy and the unnamed variable as %q, want the proxy only", got)
	}
}

// TestDaemonClaudeCodeExecution drives the composed daemon with the Claude
// Code executor against a fake claude: the agent reads context and parks on a
// wait through the real `os mcp` server, the wake resumes the same session as
// a new segment, an event arriving mid-turn is injected and consumed, and a
// turn running when the daemon is SIGKILLed is adopted after restart without
// relaunch. Session continuity stays private: no runtime API shows it.
func TestDaemonClaudeCodeExecution(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	d := newDrill(t)
	binary := filepath.Join(d.root, "claude")
	if err := os.WriteFile(binary, []byte(daemonClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.config, claudeDrillConfig(d.root, binary), 0o600); err != nil {
		t.Fatal(err)
	}
	set := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(d.root, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	submit := func(typ, delivery string) {
		t.Helper()
		if _, err := d.c.SubmitEvent(context.Background(), client.EventRequest{ScopeID: "drill", Type: typ, DeliveryID: delivery, CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit-"+delivery); err != nil {
			t.Fatal(err)
		}
	}
	invocations := func() []string {
		b, _ := os.ReadFile(filepath.Join(d.root, "invocations"))
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	data := func(x client.Execution) map[string]any {
		m := map[string]any{}
		if x.Outcome != nil && x.Outcome.Data != nil {
			_ = json.Unmarshal(x.Outcome.Data.Data, &m)
		}
		return m
	}
	set("mode", "mcp")
	d.start("")

	// The agent parks through MCP; its turn's status is kept with the wait.
	submit("agent.start", "start-1")
	w := d.waitState("waiting")
	out := readFile(t, filepath.Join(d.root, "mcp-out"))
	var replies []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("mcp output %q", out)
		}
		replies = append(replies, m)
	}
	if len(replies) != 4 {
		t.Fatalf("mcp replies %s", out)
	}
	if init := replies[0]["result"].(map[string]any); init["protocolVersion"] != "2025-06-18" {
		t.Fatalf("initialize %v", init)
	}
	if tools := replies[1]["result"].(map[string]any)["tools"].([]any); len(tools) != 8 {
		t.Fatalf("tools %v", tools)
	}
	for _, r := range replies[2:] {
		if res := r["result"].(map[string]any); res["isError"] != false {
			t.Fatalf("tool call failed: %v", r)
		}
	}
	execs := d.executions(w.ID)
	if len(execs) != 1 || execs[0].State != "parked" || execs[0].Outcome == nil || execs[0].Outcome.Kind != "waiting" || data(execs[0])["status"] != "building" {
		t.Fatalf("parked attempt %+v", execs)
	}
	// The rendered activity (06-01) is the first artifact, so the log view
	// shows what the agent said and did; the raw transcript follows.
	if id, _ := data(execs[0])["activity"].(string); id == "" || len(execs[0].Artifacts) == 0 || execs[0].Artifacts[0].ID != id {
		t.Fatalf("activity artifact: %v %+v", data(execs[0])["activity"], execs[0].Artifacts)
	}
	session := strings.TrimPrefix(strings.Fields(invocations()[0])[1], "session=")

	// The wake resumes the same attempt and session as a new segment.
	set("mode", "review")
	if _, err := d.c.Wake(context.Background(), w.ID, client.WakeRequest{ExpectedRevision: w.Revision, Type: "agent.wake", DeliveryID: "wake-1", CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "wake-1"); err != nil {
		t.Fatal(err)
	}
	d.until("resumed turn handed back", 30*time.Second, func() bool {
		x := d.executions(w.ID)
		return len(x) == 1 && x[0].State == "handoff"
	})
	inv := invocations()
	if len(inv) != 2 || !strings.Contains(inv[1], "session="+session+" resume=1") {
		t.Fatalf("the wake did not resume the session: %v", inv)
	}
	if got, _ := d.work(); got.State != "ready" {
		t.Fatalf("a handed-back Work is %s", got.State)
	}

	// An event during a running turn is injected into it and consumed. claude's
	// echo is the executor's consumption proof (Result.ConsumedInputs), so core
	// consumes the input with that turn and starts no further attempt for it
	os.Remove(filepath.Join(d.root, "started"))
	set("hold-for", "agent.more")
	submit("agent.more", "more-1")
	d.until("second turn started", 30*time.Second, func() bool { return len(invocations()) == 3 && exists(filepath.Join(d.root, "started")) })
	submit("agent.interject", "interject-1")
	d.until("injected turn handed back", 30*time.Second, func() bool {
		x := d.executions(w.ID)
		return len(x) == 2 && x[1].State == "handoff"
	})
	d.settle()
	if x := d.executions(w.ID); len(x) != 2 {
		t.Fatalf("a consumed interjection started another attempt: %d attempts", len(x))
	}
	injected, _ := data(d.executions(w.ID)[1])["injected"].(map[string]any)
	if injected == nil || injected["accepted"] != float64(1) || injected["consumed"] != float64(1) {
		t.Fatalf("injection %v", data(d.executions(w.ID)[1]))
	}
	if strings.Count(readFile(t, filepath.Join(d.root, "stdin")), "agent.interject") != 1 || !strings.Contains(readFile(t, filepath.Join(d.root, "stdin")), "Arrived during this turn") {
		t.Fatalf("the interjection did not reach claude exactly once, mid-turn:\n%s", readFile(t, filepath.Join(d.root, "stdin")))
	}

	// A turn running when the daemon dies is adopted, not relaunched.
	set("mode", "wait")
	os.Remove(filepath.Join(d.root, "started"))
	submit("agent.slow", "slow-1")
	pidFile := filepath.Join(d.root, "pid")
	d.until("slow turn running", 30*time.Second, func() bool { return fileHasLine(pidFile) })
	pid, _ := strconv.Atoi(strings.TrimSpace(readFile(t, pidFile)))
	slow := d.executions(w.ID)
	d.kill()
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("the turn did not survive the daemon")
	}
	d.start("")
	// The new daemon adopts the turn once the dead daemon's lease expires.
	d.adopted(slow[len(slow)-1].ID, 30*time.Second)
	set("release", "")
	d.until("adopted turn finished", 60*time.Second, func() bool {
		x := d.executions(w.ID)
		return len(x) == 3 && x[2].State == "handoff"
	})
	launches := 0
	for _, line := range invocations() {
		if strings.HasPrefix(line, d.executions(w.ID)[2].ID+" ") {
			launches++
		}
	}
	if launches != 1 {
		t.Fatalf("the adopted turn launched %d times: %v", launches, invocations())
	}

	// No runtime API carries the session: not the Work, its context or any
	// outcome.
	got, _ := d.work()
	blob, _ := json.Marshal(struct {
		W client.Work
		X []client.Execution
	}{got, d.executions(w.ID)})
	if strings.Contains(string(blob), session) || strings.Contains(out, session) {
		t.Fatal("the private session reached a runtime API")
	}
	// Per-turn telemetry is reported outside core.
	f, err := os.Open(filepath.Join(d.state, "extensions", "claude-code", "logs", "claude-code.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	turns := 0
	for s := bufio.NewScanner(f); s.Scan(); {
		var r struct{ Name string }
		if json.Unmarshal(s.Bytes(), &r) == nil && r.Name == "agent_turn" {
			turns++
		}
	}
	if turns != 4 {
		t.Fatalf("%d agent_turn records for four segments", turns)
	}
}

// TestDaemonClaudeCodeContinuityKill SIGKILLs the daemon at the executor's
// continuity write, the decision recorded before claude launches: inside the
// transaction (rolled back) and right after its commit (nothing launched).
// After restart the unlaunched attempt is not adoptable, its retry launches
// exactly once and still resumes the Work's session.
func TestDaemonClaudeCodeContinuityKill(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	for _, phase := range []string{"before", "after"} {
		t.Run(phase, func(t *testing.T) {
			d := newDrill(t)
			binary := filepath.Join(d.root, "claude")
			if err := os.WriteFile(binary, []byte(daemonClaude), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(d.config, claudeDrillConfig(d.root, binary), 0o600); err != nil {
				t.Fatal(err)
			}
			submit := func(typ, delivery string) {
				t.Helper()
				if _, err := d.c.SubmitEvent(context.Background(), client.EventRequest{ScopeID: "drill", Type: typ, DeliveryID: delivery, CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit-"+delivery); err != nil {
					t.Fatal(err)
				}
			}
			invocations := func() []string {
				b, _ := os.ReadFile(filepath.Join(d.root, "invocations"))
				return strings.Split(strings.TrimSpace(string(b)), "\n")
			}
			d.start("")
			submit("agent.start", "start-1")
			var w client.Work
			d.until("first turn handed back", 30*time.Second, func() bool {
				var ok bool
				if w, ok = d.work(); !ok {
					return false
				}
				x := d.executions(w.ID)
				return len(x) == 1 && x[0].State == "handoff"
			})
			session := strings.TrimPrefix(strings.Fields(invocations()[0])[1], "session=")
			d.kill()

			d.start("kv:" + phase + ":claude-code")
			submit("agent.more", "more-1")
			d.killed()
			if n := len(invocations()); n != 1 {
				t.Fatalf("claude launched before the continuity write committed: %v", invocations())
			}
			d.start("")
			d.until("retried turn handed back", 60*time.Second, func() bool {
				for _, x := range d.executions(w.ID) {
					if x.Attempt > 1 && x.State == "handoff" {
						return true
					}
				}
				return false
			})
			inv := invocations()
			if len(inv) != 2 || !strings.Contains(inv[1], "session="+session+" resume=1") {
				t.Fatalf("the retried turn did not resume the Work's session exactly once: %v", inv)
			}
		})
	}
}

// workspaceTurns starts a daemon whose Claude Code binding has the git package
// give each turn a workspace in mode. turn runs the Work's nth turn, and
// returns what the agent was told and the run's line on its workspace. other
// is another clone of the repository, to push to it from.
func workspaceTurns(t *testing.T, mode string) (turn func(n int) (prompt, summary string), other string) {
	t.Helper()
	d := newDrill(t)
	checkout := workspaceRepo(t, d.root)
	binary := filepath.Join(d.root, "claude")
	if err := os.WriteFile(binary, []byte(daemonClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(claudeDrillConfig(d.root, binary), &cfg); err != nil {
		t.Fatal(err)
	}
	binding := cfg["scopes"].([]any)[0].(map[string]any)["bindings"].([]any)[0].(map[string]any)
	binding["config"].(map[string]any)["workspace_mode"] = mode
	binding["resource"] = map[string]any{"provider": "git", "config": map[string]any{"checkout": checkout}}
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	heard := 0
	return func(n int) (prompt, summary string) {
		t.Helper()
		id := "turn-" + strconv.Itoa(n)
		if _, err := d.c.SubmitEvent(context.Background(), client.EventRequest{ScopeID: "drill", Type: "agent.turn", DeliveryID: id, CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit-"+id); err != nil {
			t.Fatal(err)
		}
		var last client.Execution
		d.until(id+" handed back", 30*time.Second, func() bool {
			w, ok := d.work()
			if !ok {
				return false
			}
			x := d.executions(w.ID)
			if len(x) != n || x[n-1].State != "handoff" {
				return false
			}
			last = x[n-1]
			return true
		})
		run, err := d.c.Run(context.Background(), last.ID)
		if err != nil || run.Workspace == nil {
			t.Fatalf("run %s: %+v %v", last.ID, run.Workspace, err)
		}
		said := readFile(t, filepath.Join(d.root, "stdin"))
		prompt, heard = said[heard:], len(said)
		return prompt, run.Workspace.Summary
	}, filepath.Join(d.root, "other")
}

// push commits body to the repository's base branch from another clone of it,
// and returns the commit.
func push(t *testing.T, other, body string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(other, "a.txt"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, other, "commit", "-qam", body)
	gitCmd(t, other, "push", "-q", "origin", "HEAD:main")
	return gitCmd(t, other, "rev-parse", "HEAD")
}

// TestDaemonTellsAgentItsWorkspaceMoved: the version a workspace holds goes
// from the git package through the host to the agent. A turn that starts at
// another version than the last one is told both, and its run's history says
// so; one that starts at the same version is told nothing.
func TestDaemonTellsAgentItsWorkspaceMoved(t *testing.T) {
	// Each turn gets a workspace of its own at the latest version, so what a
	// turn starts with never waits for the last one's to be released.
	turn, other := workspaceTurns(t, "fresh")
	const told = "Your workspace is at another version"
	first := gitCmd(t, other, "rev-parse", "HEAD")
	for n := 1; n <= 2; n++ {
		if prompt, summary := turn(n); strings.Contains(prompt, told) || strings.Contains(summary, "upstream version") {
			t.Fatalf("turn %d was told its workspace moved: %s\n%s", n, summary, prompt)
		}
	}
	next := push(t, other, "v3")
	prompt, summary := turn(3)
	if !strings.Contains(prompt, told) || !strings.Contains(prompt, "`"+next+"`") || !strings.Contains(prompt, "`"+first+"`") {
		t.Fatalf("turn 3 wasn't told it moved from %s to %s (%s):\n%s", first, next, summary, prompt)
	}
	if !strings.Contains(summary, "at upstream version "+next+", was "+first) {
		t.Fatalf("the run's history says %q", summary)
	}
	if prompt, _ := turn(4); strings.Contains(prompt, told) {
		t.Fatalf("turn 4 was told again:\n%s", prompt)
	}
}

// TestDaemonTellsAgentOfANewerVersion: a turn in a workspace the Work keeps is
// told once when the repository has moved on, though nothing fetched it, and
// its run's history says so on every turn that starts behind.
func TestDaemonTellsAgentOfANewerVersion(t *testing.T) {
	turn, other := workspaceTurns(t, "work")
	const told, noted = "There is a newer version upstream", "a newer upstream version is "
	first := gitCmd(t, other, "rev-parse", "HEAD")
	if prompt, summary := turn(1); strings.Contains(prompt, told) || strings.Contains(summary, noted) {
		t.Fatalf("turn 1 was told of a newer version: %s\n%s", summary, prompt)
	}
	n := 1
	for _, body := range []string{"v3", "v4"} {
		next := push(t, other, body)
		n++
		prompt, summary := turn(n)
		if !strings.Contains(prompt, told) || !strings.Contains(prompt, "`"+next+"`") || !strings.Contains(prompt, "`"+first+"`") || !strings.Contains(summary, noted+next) {
			t.Fatalf("turn %d wasn't told of %s, newer than its %s (%s):\n%s", n, next, first, summary, prompt)
		}
		n++
		if prompt, summary = turn(n); strings.Contains(prompt, told) || !strings.Contains(summary, noted+next) {
			t.Fatalf("turn %d was told again, or its history (%s) doesn't say it was behind:\n%s", n, summary, prompt)
		}
	}
}
