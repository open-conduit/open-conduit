package integration_test

// Real isolation tests for codex in a process sandbox (B09), on the srt
// lab of sandbox_test.go: a stand-in codex probed from inside, a resumed
// turn, recovery under its own pin only, and Codex's own sandbox nested
// in srt, with the real codex when it is installed. They call no real
// service.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance/reference"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/codex"
	"github.com/open-conduit/open-conduit/extensions/srt"
)

// fakeSandboxCodex stands in for `codex exec --json`. A first turn runs
// the lab's probes and tries the operator's codex home; every turn
// writes its session under CODEX_HOME, records whether it resumed and
// removes what it can of its run directory.
// With FAKE_BLOCK it waits to be stopped instead.
const fakeSandboxCodex = `#!/bin/sh
resume=0
for a in "$@"; do
  [ "$a" = resume ] && resume=1
  [ "$prev" = --output-last-message ] && { RUN=${a%/*}; exec 6>"$a"; }
  prev=$a
done
cat >/dev/null
if [ -n "$FAKE_BLOCK" ]; then
  trap 'echo term > ./got-term; exit 3' TERM
  : > ./codex-blocked
  sleep 300
fi
if [ $resume = 0 ]; then
  {
PROBES
t read_operator_codex read "$HOME/.codex/auth.json" codex-secret
t write_operator_codex sh -c 'echo x > "$HOME/.codex/config.toml"'
  } > ./probe-out 2>&1
  echo "tmp=$TMPDIR" >> ./probe-out
  echo '{"type":"thread.started","thread_id":"thread-1"}'
fi
mkdir -p "$CODEX_HOME/sessions" && echo '{}' >> "$CODEX_HOME/sessions/rollout-thread-1.jsonl"
echo "resume=$resume" >> ./invocations
{ ` + emptyRun + `; } >> ./left
echo '{"type":"turn.started"}'
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"{\"state\":\"review\",\"summary\":\"ok\",\"handoff\":\"note\",\"report\":\"\"}"}}'
echo '{"state":"review","summary":"ok","handoff":"note","report":""}' >&6
echo '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
`

// codexPolicy is the lab's policy with codex's own home and OpenAI's API
// in place of claude's.
var codexPolicy = strings.NewReplacer(`"~/.claude-sandboxed"`, `"~/.codex-sandboxed"`, `"api.anthropic.com"`, `"api.openai.com"`).Replace(sandboxPolicy)

// codexLab is a sandbox lab with the operator's own codex home, holding
// a login, and the binding's.
func codexLab(t *testing.T) (*sandboxLab, string, string) {
	t.Helper()
	l := newSandboxLab(t, "codex")
	l.codexStore = reference.New()
	own := filepath.Join(l.home, ".codex-sandboxed")
	for _, d := range []string{own, filepath.Join(l.home, ".codex")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(l.home, ".codex", "auth.json"), []byte("codex-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(l.root, "bin", "codex")
	_ = os.MkdirAll(filepath.Dir(bin), 0o700)
	if err := os.WriteFile(bin, []byte(strings.Replace(fakeSandboxCodex, "PROBES", sandboxProbes, 1)), 0o700); err != nil {
		t.Fatal(err)
	}
	return l, own, bin
}

func (l *sandboxLab) codex(t *testing.T) *codex.Executor {
	t.Helper()
	e, err := codex.New(codex.Options{StateDir: l.execState, Store: l.codexStore, Environ: func() []string { return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + l.home} },
		Grace: 2 * time.Second, PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (l *sandboxLab) codexRequest(work, id domain.ID, epoch uint64, cfg []byte, b *extension.BoundSandbox, saved *domain.Payload) extension.RunRequest {
	return extension.RunRequest{Work: domain.Work{ID: work, ScopeID: "scope"}, Execution: domain.Execution{ID: id, WorkID: work, Attempt: 1, Lease: domain.Lease{Epoch: epoch}},
		Trigger: domain.Event{ID: domain.ID("ev-" + id), Type: "note"},
		Context: extension.ExecutionContext{Config: domain.Payload{Schema: "core.config.binding.v1", Data: cfg},
			ToolbeltEndpoint: "unix://" + l.sock, ToolbeltToken: "own-token", ToolbeltTokenFile: l.run + "/token/token",
			Sandbox: b, Resources: b.Resources(labWorkspace{l.ws, true})},
		PersistRecovery: func(p domain.Payload) error { *saved = p; return nil }}
}

// TestSandboxCodexIsolation: a sandboxed codex turn is held to the lab's
// isolation, can't read the operator's codex login or write their codex
// home, keeps its session in the binding's own CODEX_HOME and its
// temporary files in its segment's directory, and the next segment
// resumes the thread in a new sandbox. A turn that empties its run
// directory settles all the same, and can't take its inbox away.
func TestSandboxCodexIsolation(t *testing.T) {
	l, own, bin := codexLab(t)
	e := l.codex(t)
	env := l.env()
	env["CODEX_HOME"] = own
	cfg, _ := json.Marshal(map[string]any{"binary": bin, "env": env})
	var saved domain.Payload
	res := waitResult(t, started(t)(e.Run(context.Background(), l.codexRequest("work", "codex-1", 1, cfg, l.binding(codexPolicy, "", srt.Options{}), &saved))))
	out, _ := os.ReadFile(filepath.Join(l.ws, "probe-out"))
	if res.Outcome.Kind != domain.OutcomeHandoff {
		t.Fatalf("the first turn: %s %q %s\n%s", res.Outcome.Kind, res.Outcome.Summary, res.Outcome.Data.Data, out)
	}
	l.checkIsolation(t, string(out))
	got := probeResults(string(out))
	// On Linux a denied write lands in a throwaway tmpfs and looks allowed
	// from inside, so only the host file says whether it got out.
	denied := []string{"read_operator_codex"}
	if runtime.GOOS == "darwin" {
		denied = append(denied, "write_operator_codex")
	}
	for _, k := range denied {
		if got[k] != "DENIED" {
			t.Errorf("%s: %q from inside the sandbox, want DENIED\n%s", k, got[k], out)
		}
	}
	if _, err := os.Stat(filepath.Join(l.home, ".codex", "config.toml")); err == nil {
		t.Error("the operator's ~/.codex was written from inside the sandbox")
	}
	if _, err := os.Stat(filepath.Join(own, "sessions", "rollout-thread-1.jsonl")); err != nil {
		t.Errorf("codex could not keep its session in its own home: %v", err)
	}
	if !strings.Contains(string(out), "tmp="+l.execState) {
		t.Errorf("codex's temporary directory is not its segment's own:\n%s", out)
	}

	res = waitResult(t, started(t)(e.Run(context.Background(), l.codexRequest("work", "codex-2", 1, cfg, l.binding(codexPolicy, "", srt.Options{}), &saved))))
	if res.Outcome.Kind != domain.OutcomeHandoff {
		t.Fatalf("the second turn: %s %q %s", res.Outcome.Kind, res.Outcome.Summary, res.Outcome.Data.Data)
	}
	if inv, _ := os.ReadFile(filepath.Join(l.ws, "invocations")); string(inv) != "resume=0\nresume=1\n" {
		t.Fatalf("the second segment did not resume the thread: %q", inv)
	}
	if left, _ := os.ReadFile(filepath.Join(l.ws, "left")); string(left) != "left=inbox \nleft=inbox \n" {
		t.Fatalf("the turns left %q of their run directories, want the inbox alone", left)
	}
	if len(l.pins) != 2 {
		t.Fatalf("%d sandboxed launches, want one for each segment", len(l.pins))
	}
}

// TestSandboxCodexOwnHome: a sandboxed codex without a CODEX_HOME of its
// own, or with the operator's, is refused as sandbox_denied with nothing
// run.
func TestSandboxCodexOwnHome(t *testing.T) {
	l, _, bin := codexLab(t)
	e := l.codex(t)
	for _, home := range []string{"", filepath.Join(l.home, ".codex")} {
		env := l.env()
		if home != "" {
			env["CODEX_HOME"] = home
		}
		cfg, _ := json.Marshal(map[string]any{"binary": bin, "env": env})
		var saved domain.Payload
		id := domain.ID("own-" + filepath.Base(home))
		res := waitResult(t, started(t)(e.Run(context.Background(), l.codexRequest(id, id, 1, cfg, l.binding(codexPolicy, "", srt.Options{}), &saved))))
		var f struct{ Reason string }
		_ = json.Unmarshal(res.Outcome.Data.Data, &f)
		if res.Outcome.Kind != domain.OutcomeFailed || f.Reason != "sandbox_denied" {
			t.Errorf("CODEX_HOME %q: %s %q (%s), want failed sandbox_denied", home, res.Outcome.Kind, f.Reason, res.Outcome.Summary)
		}
		if _, err := os.Stat(filepath.Join(l.ws, "invocations")); err == nil {
			t.Fatalf("codex ran with CODEX_HOME %q", home)
		}
	}
}

// TestSandboxCodexProcessControl: a restarted daemon recovers a sandboxed
// codex segment only under its own pin, and Interrupt and Stop end it.
func TestSandboxCodexProcessControl(t *testing.T) {
	l, own, bin := codexLab(t)
	env := l.env()
	env["CODEX_HOME"], env["FAKE_BLOCK"] = own, "1"
	cfg, _ := json.Marshal(map[string]any{"binary": bin, "env": env})
	var saved domain.Payload
	request := func(epoch uint64, b *extension.BoundSandbox) extension.RunRequest {
		return l.codexRequest("work", "exec", epoch, cfg, b, &saved)
	}
	h := started(t)(l.codex(t).Run(context.Background(), request(1, l.binding(codexPolicy, "", srt.Options{}))))
	waitFile(t, filepath.Join(l.ws, "codex-blocked"))
	if _, err := l.codex(t).Recover(context.Background(), request(2, l.binding(codexPolicy, "sha256:another", srt.Options{})), saved); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("recover under another pin: %v, want ErrNotAdoptable", err)
	}
	adopter := l.codex(t)
	h2, err := adopter.Recover(context.Background(), request(3, l.binding(codexPolicy, l.pinned(), srt.Options{})), saved)
	if err != nil {
		t.Fatalf("recover its own sandbox: %v", err)
	}
	_ = h
	if err := adopter.Interrupt(context.Background(), "exec"); err != nil {
		t.Fatal(err)
	}
	if res := waitResult(t, h2); res.Outcome.Kind != domain.OutcomeFailed {
		t.Errorf("interrupted turn: %s %q", res.Outcome.Kind, res.Outcome.Summary)
	}
	if err := adopter.Stop(context.Background(), "exec", 3); err != nil {
		t.Fatal(err)
	}
	if out, _ := exec.Command("pgrep", "-f", "sleep 300").Output(); len(strings.TrimSpace(string(out))) > 0 {
		t.Fatalf("codex left processes running: %s", out)
	}
}

// TestSandboxCodexOwnSandbox: Codex's own sandbox nested inside srt, with
// the real codex (OPEN_CONDUIT_CODEX, else codex on PATH; skipped without
// one unless OPEN_CONDUIT_CODEX_TESTS=1). `codex sandbox -P :read-only`
// runs a command and refuses its write on the host; inside srt it can't
// start on macOS, where Seatbelt refuses a nested profile, and the
// executor assumes it holds on Linux, which this test is to confirm. The executor refuses Codex's own sandbox in a process sandbox
// where it can't nest (extensions/codex nestedSandbox), so the two stay
// in step.
func TestSandboxCodexOwnSandbox(t *testing.T) {
	bin := os.Getenv("OPEN_CONDUIT_CODEX")
	if bin == "" {
		bin, _ = exec.LookPath("codex")
	}
	if bin == "" {
		if os.Getenv("OPEN_CONDUIT_CODEX_TESTS") == "1" {
			t.Fatal("OPEN_CONDUIT_CODEX_TESTS=1, but codex is not installed")
		}
		t.Skip("codex is not installed")
	}
	l, own, _ := codexLab(t)
	probe := bin + ` sandbox -P :read-only -C "$PWD" -- /bin/sh -c 'echo ran; (echo x > ./codex-write) 2>/dev/null && echo wrote || echo refused' > ./nested-out 2>&1`
	host := exec.Command("/bin/sh", "-c", probe)
	host.Dir, host.Env = l.ws, append(os.Environ(), "CODEX_HOME="+own)
	_ = host.Run()
	if out, _ := os.ReadFile(filepath.Join(l.ws, "nested-out")); !strings.Contains(string(out), "ran\nrefused") {
		t.Fatalf("codex's own sandbox on the host (the control): %q", out)
	}
	_ = os.Remove(filepath.Join(l.ws, "nested-out"))
	e := l.shell(t)
	env := l.env()
	env["CODEX_HOME"] = own
	cfg, _ := json.Marshal(map[string]any{"command": probe, "timeout_seconds": 120, "env": env})
	var saved domain.Payload
	r := l.shellRequest("nested", probe, l.binding(codexPolicy, "", srt.Options{}), &saved)
	r.Context.Config.Data = cfg
	waitResult(t, started(t)(e.Run(context.Background(), r)))
	out, _ := os.ReadFile(filepath.Join(l.ws, "nested-out"))
	t.Logf("codex's own sandbox inside srt on %s:\n%s", runtime.GOOS, out)
	nests := strings.Contains(string(out), "ran\nrefused")
	if want := runtime.GOOS != "darwin"; nests != want {
		t.Errorf("codex's own sandbox nests inside srt on %s: %t, want %t (update nestedSandbox and the guide)\n%s", runtime.GOOS, nests, want, out)
	}
	if strings.Contains(string(out), "wrote") {
		t.Errorf("codex's read-only sandbox let a write through inside srt:\n%s", out)
	}
}

// started is a launch's handle, failing the test on its error.
func started(t *testing.T) func(extension.RunHandle, error) extension.RunHandle {
	return func(h extension.RunHandle, err error) extension.RunHandle {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
}
