package integration_test

// What a sandboxed run's output is, on the srt lab of sandbox_test.go (#1468):
// a pipe the run may look at, whose other end is the host's record of the run.
// The programs are real Node ones, which srt needs anyway: Node calls fstat on
// descriptors 0 to 2 as it starts and aborts if that is refused, as Seatbelt
// does for a file the sandbox denies. A shell script never makes that call.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance/reference"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/claudecode"
	"github.com/open-conduit/open-conduit/extensions/srt"
)

// nodeOutputs has a Node program write what its stdout and stderr are to the
// workspace. Reaching it at all means Node could start.
const nodeOutputs = `const fs = require("fs");
const kind = fd => { const s = fs.fstatSync(fd); return s.isFIFO() ? "pipe" : s.isFile() ? "file" : "other"; };
fs.writeFileSync("fds", [1, 2].map(kind).join(" "));
`

// nodeProgram writes a program that Node runs, as npm installs one: a script
// that names node on its first line.
func (l *sandboxLab) nodeProgram(name, script string) string {
	l.t.Helper()
	path := filepath.Join(l.root, "bin", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/usr/bin/env node\n"+script), 0o700); err != nil {
		l.t.Fatal(err)
	}
	return path
}

func readString(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

// checkOutputs asserts how a run of nodeOutputs ended and what its outputs were.
func (l *sandboxLab) checkOutputs(t *testing.T, res extension.Result, want domain.OutcomeKind) {
	t.Helper()
	if res.Outcome.Kind != want {
		logs, _ := filepath.Glob(filepath.Join(l.execState, "runs", "*", "*", "*.log"))
		for _, f := range logs {
			t.Logf("%s:\n%.2000s", filepath.Base(f), readString(f))
		}
		t.Fatalf("outcome %s %q %s, want %s", res.Outcome.Kind, res.Outcome.Summary, res.Outcome.Data.Data, want)
	}
	if fds := readString(filepath.Join(l.ws, "fds")); fds != "pipe pipe" {
		t.Errorf("the run's stdout and stderr are %q, want pipes: a file is the host's own record", fds)
	}
}

func TestSandboxNodeUnderShell(t *testing.T) {
	l := newSandboxLab(t, "shell")
	program := l.nodeProgram("job", nodeOutputs+`console.log(40 + 2); console.error("said on stderr");`)
	var saved domain.Payload
	res := waitResult(t, started(t)(l.shell(t).Run(context.Background(), l.shellRequest("exec", program, l.binding(sandboxPolicy, "", srt.Options{}), &saved))))
	l.checkOutputs(t, res, domain.OutcomeCompleted)
	if out := readString(l.execOutput(t)); out != "42\nsaid on stderr\n" {
		t.Errorf("the run's log is %q", out)
	}
}

func TestSandboxNodeUnderClaudeCode(t *testing.T) {
	l := newSandboxLab(t, "claude-code")
	bin := l.nodeProgram("claude", nodeOutputs+`require("readline").createInterface({input: process.stdin}).once("line", () => {
  console.log(JSON.stringify({type: "system", subtype: "init"}));
  console.log(JSON.stringify({type: "result", subtype: "success", is_error: false, result: "done", session_id: "s", num_turns: 1, total_cost_usd: 0, structured_output: {state: "review", summary: "ran"}}));
  process.exit(0);
});
`)
	e, err := claudecode.New(claudecode.Options{StateDir: l.execState, Store: reference.New(), Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + l.home} },
		Grace: 2 * time.Second, PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := json.Marshal(map[string]any{"binary": bin, "playbook": "-", "env": l.claudeEnv()})
	b := l.binding(sandboxPolicy, "", srt.Options{})
	res := waitResult(t, started(t)(e.Run(context.Background(), extension.RunRequest{
		Work: domain.Work{ID: "work", ScopeID: "scope"}, Execution: domain.Execution{ID: "exec", Attempt: 1, Lease: domain.Lease{Epoch: 1}},
		Trigger: domain.Event{ID: "ev", Type: "note"},
		Context: extension.ExecutionContext{Config: domain.Payload{Schema: "core.config.binding.v1", Data: cfg},
			ToolbeltEndpoint: "unix://" + l.sock, ToolbeltToken: "own-token", ToolbeltTokenFile: l.run + "/token/token",
			Sandbox: b, Resources: b.Resources(labWorkspace{l.ws, true})},
		PersistRecovery: func(domain.Payload) error { return nil }})))
	l.checkOutputs(t, res, domain.OutcomeHandoff)
}

// TestSandboxNodeUnderCodex: Codex from npm is a Node launcher, so this is how
// it starts. Its stdout is the segment driver's to read, and its stderr the
// run's own.
func TestSandboxNodeUnderCodex(t *testing.T) {
	l, own, _ := codexLab(t)
	bin := l.nodeProgram("codex-npm", nodeOutputs+`fs.readFileSync(0);
const status = JSON.stringify({state: "review", summary: "ok", handoff: "note", report: ""});
fs.writeFileSync(process.argv[process.argv.indexOf("--output-last-message") + 1], status);
for (const event of [
  {type: "thread.started", thread_id: "thread-1"},
  {type: "turn.started"},
  {type: "item.completed", item: {type: "agent_message", text: status}},
  {type: "turn.completed", usage: {input_tokens: 1, output_tokens: 1}},
]) console.log(JSON.stringify(event));
`)
	env := l.env()
	env["CODEX_HOME"] = own
	cfg, _ := json.Marshal(map[string]any{"binary": bin, "env": env})
	var saved domain.Payload
	res := waitResult(t, started(t)(l.codex(t).Run(context.Background(), l.codexRequest("work", "exec", 1, cfg, l.binding(codexPolicy, "", srt.Options{}), &saved))))
	l.checkOutputs(t, res, domain.OutcomeHandoff)
}

// TestSandboxOutputHeldOpen: a process that has left the run's process group and
// still holds its output, as a daemon a job started may on macOS, doesn't keep
// the run from ending once the grace period is over. On Linux it ends with the
// sandbox.
func TestSandboxOutputHeldOpen(t *testing.T) {
	l := newSandboxLab(t, "shell")
	var saved domain.Payload
	h := started(t)(l.shell(t).Run(context.Background(), l.shellRequest("exec", `perl -MPOSIX -e 'fork and exit; setsid; open F, ">left"; print F $$; close F; sleep 60'
while [ ! -s ./left ]; do [ -d "$PWD" ] || exit 1; sleep 0.02; done; echo done`, l.binding(sandboxPolicy, "", srt.Options{}), &saved)))
	t.Cleanup(func() {
		if pid, err := strconv.Atoi(readString(filepath.Join(l.ws, "left"))); err == nil && runtime.GOOS == "darwin" {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	res := waitResult(t, h)
	if out := readString(l.execOutput(t)); res.Outcome.Kind != domain.OutcomeCompleted || out != "done\n" {
		t.Errorf("outcome %s %q with the log %q, want it completed", res.Outcome.Kind, res.Outcome.Summary, out)
	}
}

// TestSandboxOutputOutlivesTheDaemon: a sandboxed run's output is recorded
// while no daemon runs, and the restarted one publishes all of it.
func TestSandboxOutputOutlivesTheDaemon(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	bin := srtBinary(t)
	t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"))
	d := newDrill(t)
	d.sandboxedShell(`node -e 'console.log("before")'
while [ ! -e "$DRILL_DIR/down" ]; do sleep 0.05; done; node -e 'console.log("while down"); console.error("on stderr")'
while [ ! -e "$DRILL_DIR/back" ]; do sleep 0.05; done; echo after
os outcome completed --summary sandboxed --schema core.turn.v1 --data '{"status":"done"}' --request-id done >/dev/null`)
	d.start("")
	if _, err := d.submit("drill.sandboxed"); err != nil {
		t.Fatal(err)
	}
	log := func() string {
		files, _ := filepath.Glob(filepath.Join(d.state, "executors", "shell", "runs", "*", "*", "output.log"))
		if len(files) == 0 {
			return ""
		}
		return readString(files[0])
	}
	touch := func(name string) {
		if err := os.WriteFile(filepath.Join(d.root, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d.until("the run's first line", 60*time.Second, func() bool { return log() == "before\n" })
	w, ok := d.work()
	if !ok {
		t.Fatal("no work")
	}
	run := d.executions(w.ID)[0]
	d.kill()
	touch("down")
	d.until("what the run says with no daemon", 30*time.Second, func() bool { return log() == "before\nwhile down\non stderr\n" })
	d.start("")
	d.adopted(run.ID, 60*time.Second)
	touch("back")
	d.waitState("completed")
	xs := d.executions(w.ID)
	if len(xs) != 1 {
		t.Fatalf("%d attempts, want the one adopted", len(xs))
	}
	var published strings.Builder
	for _, a := range xs[0].Artifacts {
		if err := d.c.ArtifactContent(context.Background(), a.ID, "", &published); err != nil {
			t.Fatal(err)
		}
	}
	if got := published.String(); got != "before\nwhile down\non stderr\nafter\n" {
		t.Errorf("the published log is %q", got)
	}
	d.settle()
}

// sandboxedShell writes a config whose one binding runs command as a shell job
// in srt, with DRILL_DIR the drill's root.
func (d *drill) sandboxedShell(command string) {
	d.t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"version": 1, "settings": map[string]any{}, "connections": []any{},
		"scopes": []any{map[string]any{
			"id": "drill", "name": "Drill",
			"authorization": map[string]any{"connections": []any{}, "operations": []string{"read_context", "declare_outcome"}, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "run", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": []string{"read_context", "declare_outcome"}, "secret_names": []any{},
				"config":  map[string]any{"command": command, "env": map[string]string{"DRILL_DIR": d.root}},
				"sandbox": map[string]any{"provider": "srt", "config": map[string]any{"sockets": []string{"{toolbelt}"}, "unix_sockets": "all"}}}},
			"routes":      []any{map[string]any{"name": "incoming", "handler": "manual", "binding": "run", "active_policy": "queue", "config": map[string]any{}}},
			"secret_refs": map[string]any{},
		}},
	})
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		d.t.Fatal(err)
	}
}
