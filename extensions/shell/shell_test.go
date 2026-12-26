package shell_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/shell"
	"github.com/open-conduit/open-conduit/storage"
)

// memoryArtifacts is a minimal public-contract artifact store for unit tests.
type memoryArtifacts struct {
	mu   sync.Mutex
	n    int
	data map[string][]byte
}
type memoryWriter struct {
	s     *memoryArtifacts
	media string
	buf   bytes.Buffer
}

func (w *memoryWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *memoryWriter) Close() error                { return nil }
func (w *memoryWriter) Commit(context.Context) (storage.ArtifactRef, error) {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	w.s.n++
	id := fmt.Sprintf("artifact-%d", w.s.n)
	w.s.data[id] = append([]byte(nil), w.buf.Bytes()...)
	return storage.ArtifactRef{ID: id, Size: int64(w.buf.Len()), MediaType: w.media}, nil
}
func (s *memoryArtifacts) Create(_ context.Context, media string) (storage.ArtifactWriter, error) {
	return &memoryWriter{s: s, media: media}, nil
}
func (s *memoryArtifacts) Open(_ context.Context, ref storage.ArtifactRef) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.data[ref.ID]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}
func (s *memoryArtifacts) Delete(context.Context, storage.ArtifactRef) error { return nil }
func (s *memoryArtifacts) content(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.data[id])
}

func stateDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "shell-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// A run still waiting ends as this goes, and its wrapper may write
		// that into a folder being removed.
		for i := 0; i < 100 && os.RemoveAll(dir) != nil; i++ {
			time.Sleep(10 * time.Millisecond)
		}
	})
	return dir
}

// waitsFor is a command that waits for path to exist. A run is detached, so a
// test that ends without making path leaves it waiting: it ends once the
// folder path goes in is gone.
func waitsFor(path string) string {
	return "while [ ! -e '" + path + "' ]; do [ -d '" + filepath.Dir(path) + "' ] || exit 1; sleep 0.02; done"
}

// waitsForInput is waitsFor for an Event injected into the run, left in $f.
const waitsForInput = `while :; do for f in "$OS_INBOX"/*.json; do [ -e "$f" ] && break 2; done; [ -d "$OS_INBOX" ] || exit 1; sleep 0.02; done`

func newExecutor(t *testing.T, dir string, art storage.Artifacts, environ ...string) *shell.Executor {
	t.Helper()
	e, err := shell.New(shell.Options{StateDir: dir, Artifacts: art, Environ: func() []string { return environ }, Grace: 300 * time.Millisecond, PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func request(id string, epoch uint64, config string) (extension.RunRequest, *domain.Payload) {
	saved := &domain.Payload{}
	r := extension.RunRequest{
		Work:      domain.Work{ID: "work/1", ScopeID: "ops"},
		Execution: domain.Execution{ID: domain.ID(id), WorkID: "work/1", Attempt: 1, Lease: domain.Lease{Owner: "test", Epoch: epoch}},
		Trigger:   domain.Event{ID: "trigger", Type: "fixture.requested", Data: domain.Payload{Schema: "fixture.v1", Data: json.RawMessage(`{"n":1}`)}},
		Context:   extension.ExecutionContext{Config: domain.Payload{Schema: "open-conduit.binding.config.v1", Data: json.RawMessage(config)}},
	}
	r.Inputs = []domain.Event{r.Trigger}
	r.PersistRecovery = func(p domain.Payload) error { *saved = p; return nil }
	return r, saved
}

func run(t *testing.T, e *shell.Executor, r extension.RunRequest) extension.Result {
	t.Helper()
	h, err := e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := h.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

type fields struct {
	Reason   string            `json:"reason"`
	ExitCode *int              `json:"exit_code"`
	Log      string            `json:"log"`
	Outputs  map[string]string `json:"outputs"`
}

func data(t *testing.T, res extension.Result) fields {
	t.Helper()
	var f fields
	if res.Outcome.Data.Schema != shell.ResultSchema || json.Unmarshal(res.Outcome.Data.Data, &f) != nil {
		t.Fatalf("unstructured result: %+v", res.Outcome)
	}
	return f
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func waitFile(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil && len(b) > 0 && bytes.HasSuffix(b, []byte("\n")) {
			return strings.TrimSpace(string(b))
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("file %s never written", filepath.Base(path))
	return ""
}

func waitDead(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for alive(pid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if alive(pid) {
		t.Fatalf("process %d survived cleanup", pid)
	}
}

func TestSharedExecutorConformance(t *testing.T) {
	dir := stateDir(t)
	art := &memoryArtifacts{data: map[string][]byte{}}
	r, _ := request("exec-conformance", 1, `{"command":"printf hello"}`)
	conformance.RunExecutor(t, func() extension.Executor { return newExecutor(t, dir, art) }, r)
}

// TestSharedStateSweeperConformance: a run directory of an execution the
// host doesn't know is released, as Forget releases it, and a known one is
// kept.
func TestSharedStateSweeperConformance(t *testing.T) {
	dir := stateDir(t)
	art := &memoryArtifacts{data: map[string][]byte{}}
	known, _ := request("exec-sweep-known", 1, `{"command":"printf known"}`)
	unknown, _ := request("exec-sweep-unknown", 1, `{"command":"printf unknown"}`)
	conformance.RunStateSweeper(t, func() conformance.StateSweepFixture {
		return conformance.StateSweepFixture{Executor: newExecutor(t, dir, art), Known: known, Unknown: unknown}
	})
}

// TestSharedInjectConformance: injected Events land in the segment's inbox
// (OS_INBOX); the process reads and acknowledges them (here with the file
// protocol `os inbox` implements) and the result proves exactly those.
func TestSharedInjectConformance(t *testing.T) {
	dir := stateDir(t)
	gate := filepath.Join(stateDir(t), "go")
	script := waitsFor(gate) + `; for f in "$OS_INBOX"/*.json; do [ -e "$f" ] || continue; d=${f##*-}; d=${d%.json}; : > "$OS_INBOX/consumed/$d"; done`
	cfg, _ := json.Marshal(map[string]string{"command": script})
	r, _ := request("exec-inject-conformance", 1, string(cfg))
	conformance.RunInjectExecutor(t, func() conformance.InjectFixture {
		return conformance.InjectFixture{Executor: newExecutor(t, dir, nil), Request: r,
			Finish: func() error { return os.WriteFile(gate, nil, 0o600) }}
	})
}

// An acknowledgement for something core never delivered is not proof.
func TestInboxIgnoresForgedAcknowledgements(t *testing.T) {
	e := newExecutor(t, stateDir(t), nil)
	r, _ := request("exec-forged", 1, `{"command":": > \"$OS_INBOX/consumed/forged\"; printf x > \"$OS_INBOX/000009-forged.json\""}`)
	res := run(t, e, r)
	if len(res.ConsumedInputs) != 0 {
		t.Fatalf("forged proof %v", res.ConsumedInputs)
	}
	if !e.Capabilities().Inject {
		t.Fatal("shell does not advertise inject")
	}
}

func TestCompletedResultLogAndOutputs(t *testing.T) {
	art := &memoryArtifacts{data: map[string][]byte{}}
	e := newExecutor(t, stateDir(t), art)
	r, saved := request("exec-ok", 1, `{"command":"echo out; echo err >&2; printf '{\"ok\":true}' > \"$OS_OUTPUT_DIR/report.json\"; cat \"$OS_INPUT_FILE\" > \"$OS_OUTPUT_DIR/input.json\"; pwd > \"$OS_OUTPUT_DIR/pwd.txt\""}`)
	res := run(t, e, r)
	if saved.Schema != shell.RecoverySchema {
		t.Fatalf("recovery metadata not persisted: %+v", saved)
	}
	f := data(t, res)
	if res.Outcome.Kind != domain.OutcomeCompleted || f.Reason != "exit" || f.ExitCode == nil || *f.ExitCode != 0 {
		t.Fatalf("result: %+v %+v", res.Outcome, f)
	}
	if got := art.content(f.Log); got != "out\nerr\n" {
		t.Fatalf("combined log %q", got)
	}
	if len(res.Artifacts) != 4 || art.content(f.Outputs["report.json"]) != `{"ok":true}` {
		t.Fatalf("outputs: %+v %+v", res.Artifacts, f.Outputs)
	}
	var input struct {
		Schema  string
		Trigger struct{ ID, Type string }
		Inputs  []struct{ ID string }
	}
	if err := json.Unmarshal([]byte(art.content(f.Outputs["input.json"])), &input); err != nil || input.Schema != shell.InputSchema || input.Trigger.Type != "fixture.requested" || len(input.Inputs) != 1 {
		t.Fatalf("input file: %v %+v", err, input)
	}
	if pwd := strings.TrimSpace(art.content(f.Outputs["pwd.txt"])); !strings.HasSuffix(pwd, "/work") {
		t.Fatalf("no-workspace scratch dir: %s", pwd)
	}
}

func TestEnvironmentLayers(t *testing.T) {
	art := &memoryArtifacts{data: map[string][]byte{}}
	e := newExecutor(t, stateDir(t), art, "PATH=/usr/bin:/bin", "HOME=/home/x", "LC_ALL=C", "AWS_SECRET_ACCESS_KEY=leak", "OPEN_CONDUIT_TOKEN_FILE=/x", "OPEN_CONDUIT_SOCKET=y", "OS_TOKEN=forged", "OS_ENDPOINT=unix:///forged")
	r, _ := request("exec-env", 1, `{"command":"env > \"$OS_OUTPUT_DIR/env.txt\"","env":{"MODE":"fixture","HOME":"/override"},"secret_env":{"api":"API_KEY"}}`)
	r.Context.Secrets = map[string]string{"api": "s1", "support-key": "s2"}
	r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken = "unix:///tmp/oc/management.sock", "token-1"
	// The binding's pass_env reaches the command, under the config's env
	// and never as an OS_* variable.
	r.Context.HostEnv = map[string]string{"HTTPS_PROXY": "http://proxy:3128", "MODE": "host", "OS_WORK_ID": "forged"}
	res := run(t, e, r)
	env := map[string]string{}
	for _, line := range strings.Split(art.content(data(t, res).Outputs["env.txt"]), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			env[k] = v
		}
	}
	for k, want := range map[string]string{"HOME": "/override", "LC_ALL": "C", "MODE": "fixture", "HTTPS_PROXY": "http://proxy:3128", "API_KEY": "s1", "SUPPORT_KEY": "s2", "OS_ENDPOINT": "unix:///tmp/oc/management.sock", "OS_TOKEN": "token-1", "OS_WORK_ID": "work/1", "OS_EXECUTION_ID": "exec-env", "OS_SCOPE_ID": "ops", "OS_TRIGGER_TYPE": "fixture.requested", "OS_ATTEMPT": "1"} {
		if env[k] != want {
			t.Fatalf("%s = %q, want %q", k, env[k], want)
		}
	}
	for _, k := range []string{"AWS_SECRET_ACCESS_KEY", "OPEN_CONDUIT_TOKEN_FILE", "OPEN_CONDUIT_SOCKET"} {
		if _, ok := env[k]; ok {
			t.Fatalf("baseline leaked %s", k)
		}
	}
	if env["OS_TOKEN_FILE"] == "" || !strings.HasPrefix(env["PATH"], "/usr/bin") {
		t.Fatalf("toolbelt/path: %q %q", env["OS_TOKEN_FILE"], env["PATH"])
	}
	// Without toolbelt credentials none of the transport variables appear.
	r2, _ := request("exec-env-none", 1, `{"command":"env > \"$OS_OUTPUT_DIR/env.txt\""}`)
	if out := art.content(data(t, run(t, e, r2)).Outputs["env.txt"]); strings.Contains(out, "OS_TOKEN") || strings.Contains(out, "OS_ENDPOINT") {
		t.Fatal("transport variables without a toolbelt token")
	}
}

// With a host-kept token file the process reads its credential from there,
// and the segment writes no token file of its own.
func TestHostTokenFile(t *testing.T) {
	art := &memoryArtifacts{data: map[string][]byte{}}
	dir := stateDir(t)
	e := newExecutor(t, dir, art)
	tokens := filepath.Join(dir, "host-run", "token")
	if err := os.MkdirAll(tokens, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(tokens, "token")
	if err := os.WriteFile(file, []byte("token-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, _ := request("exec-host-token", 1, `{"command":"printf '%s|' \"$OS_TOKEN_FILE\" > \"$OS_OUTPUT_DIR/t.txt\"; cat \"$OS_TOKEN_FILE\" >> \"$OS_OUTPUT_DIR/t.txt\"; ls \"$(dirname \"$OS_INPUT_FILE\")\" >> \"$OS_OUTPUT_DIR/t.txt\""}`)
	r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken, r.Context.ToolbeltTokenFile = "unix:///tmp/oc/runs/x/toolbelt.sock", "token-1", file
	out := art.content(data(t, run(t, e, r)).Outputs["t.txt"])
	got, listing, _ := strings.Cut(out, "\n")
	if got != file+"|token-1" || strings.Contains("\n"+listing+"\n", "\ntoken\n") {
		t.Fatalf("host token file: %q", out)
	}
}

func TestConfigValidation(t *testing.T) {
	e := newExecutor(t, stateDir(t), nil)
	for _, bad := range []string{`{}`, `{"command":"a","argv":["b"]}`, `{"command":"a","extra":1}`, `{"argv":[""]}`, `{"command":"a","dir":"rel"}`, `{"command":"a","env":{"OS_TOKEN":"x"}}`, `{"command":"a","env":{"1BAD":"x"}}`, `{"command":"a","secret_env":{"api":"OS_X"}}`, `{"command":"a","timeout_seconds":-1}`, `{"command":"a"} {}`} {
		if err := e.ValidateConfig(json.RawMessage(bad), []string{"api"}); !errors.Is(err, shell.ErrConfig) {
			t.Fatalf("accepted %s: %v", bad, err)
		}
	}
	if err := e.ValidateConfig(json.RawMessage(`{"command":"a","secret_env":{"other":"X"}}`), []string{"api"}); err == nil {
		t.Fatal("secret_env for an unselected secret accepted")
	}
	if err := e.ValidateConfig(json.RawMessage(`{"command":"a"}`), []string{"os_token"}); err == nil {
		t.Fatal("secret defaulting to a reserved variable accepted")
	}
	if err := e.ValidateConfig(json.RawMessage(`{"argv":["/bin/echo","x"],"dir":"/tmp","env":{"A":"1"},"timeout_seconds":5}`), nil); err != nil {
		t.Fatal(err)
	}
	// A config that bypassed validation fails structurally without a process.
	r, saved := request("exec-badconfig", 1, `{"command":""}`)
	res := run(t, e, r)
	if res.Outcome.Kind != domain.OutcomeFailed || data(t, res).Reason != "invalid_config" || saved.Schema == "" {
		t.Fatalf("invalid config result: %+v", res.Outcome)
	}
	r, _ = request("exec-nostart", 1, `{"argv":["/nonexistent/program"]}`)
	if res = run(t, e, r); res.Outcome.Kind != domain.OutcomeFailed {
		t.Fatalf("missing program: %+v", res.Outcome)
	}
}

func TestExitFailureAndTreeCleanup(t *testing.T) {
	dir := stateDir(t)
	e := newExecutor(t, dir, nil)
	child := filepath.Join(dir, "child.pid")
	r, _ := request("exec-exit", 1, `{"command":"sleep 30 & echo $! > `+child+`; exit 3"}`)
	res := run(t, e, r)
	f := data(t, res)
	if res.Outcome.Kind != domain.OutcomeFailed || f.Reason != "exit" || f.ExitCode == nil || *f.ExitCode != 3 || res.Outcome.Summary != "exit status 3" {
		t.Fatalf("exit failure: %+v %+v", res.Outcome, f)
	}
	pid, _ := strconv.Atoi(waitFile(t, child))
	waitDead(t, pid)
}

func TestTimeoutKillsTree(t *testing.T) {
	dir := stateDir(t)
	e := newExecutor(t, dir, nil)
	child := filepath.Join(dir, "child.pid")
	// The background child ignores TERM, forcing SIGKILL escalation.
	r, _ := request("exec-timeout", 1, `{"command":"(trap '' TERM; sleep 30) & echo $! > `+child+`; sleep 30","timeout_seconds":1}`)
	start := time.Now()
	res := run(t, e, r)
	f := data(t, res)
	if res.Outcome.Kind != domain.OutcomeFailed || f.Reason != "timeout" || res.Outcome.Summary != "shell command timed out" {
		t.Fatalf("timeout: %+v %+v", res.Outcome, f)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("timeout not enforced promptly")
	}
	pid, _ := strconv.Atoi(waitFile(t, child))
	waitDead(t, pid)
}

func TestInterruptStructuredResult(t *testing.T) {
	dir := stateDir(t)
	e := newExecutor(t, dir, nil)
	child := filepath.Join(dir, "child.pid")
	r, _ := request("exec-int", 1, `{"command":"sleep 30 & echo $! > `+child+`; wait"}`)
	h, err := e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(waitFile(t, child))
	if err = e.Interrupt(context.Background(), "exec-int"); err != nil {
		t.Fatal(err)
	}
	if err = e.Interrupt(context.Background(), "unknown"); !errors.Is(err, shell.ErrUnknownExecution) {
		t.Fatalf("interrupt of unowned execution: %v", err)
	}
	res, err := h.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Kind != domain.OutcomeFailed || data(t, res).Reason != "interrupted" {
		t.Fatalf("interrupt: %+v", res.Outcome)
	}
	waitDead(t, pid)
	if err = e.Stop(context.Background(), "exec-int", 1); err != nil {
		t.Fatalf("stop after finish: %v", err)
	}
}

// TestAdoptionAcrossInstances launches with one executor instance and adopts
// with another sharing only the state directory, as after a daemon restart.
func TestAdoptionAcrossInstances(t *testing.T) {
	dir := stateDir(t)
	art := &memoryArtifacts{data: map[string][]byte{}}
	first := newExecutor(t, dir, art)
	release, launches := filepath.Join(dir, "release"), filepath.Join(dir, "launches")
	r, saved := request("exec-adopt", 1, `{"command":"echo launch >> `+launches+`; `+waitsFor(release)+`; cat \"$OS_TOKEN_FILE\" > \"$OS_OUTPUT_DIR/token.txt\""}`)
	r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken = "unix:///tmp/x.sock", "old-token"
	if _, err := first.Run(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	waitFile(t, launches)
	second := newExecutor(t, dir, art)
	stale := r
	stale.Execution.Lease.Epoch = 0
	if _, err := second.Recover(context.Background(), stale, *saved); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("lower epoch adopted: %v", err)
	}
	r.Execution.Lease.Epoch = 2
	r.Context.ToolbeltToken = "new-token"
	r.PersistRecovery = func(p domain.Payload) error {
		if !reflect.DeepEqual(p, *saved) {
			return errors.New("recovery must not relaunch")
		}
		return nil
	}
	h, err := second.Recover(context.Background(), r, *saved)
	if err != nil {
		t.Fatal(err)
	}
	// The superseded instance can no longer terminate the adopted process.
	if err = first.Interrupt(context.Background(), "exec-adopt"); !errors.Is(err, shell.ErrSuperseded) {
		t.Fatalf("superseded interrupt: %v", err)
	}
	if err = first.Stop(context.Background(), "exec-adopt", 1); !errors.Is(err, shell.ErrSuperseded) {
		t.Fatalf("superseded stop: %v", err)
	}
	if err = os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := h.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	f := data(t, res)
	if res.Outcome.Kind != domain.OutcomeCompleted || strings.TrimSpace(art.content(f.Outputs["token.txt"])) != "new-token" {
		t.Fatalf("adopted result: %+v token=%q", res.Outcome, art.content(f.Outputs["token.txt"]))
	}
	if b, _ := os.ReadFile(launches); string(b) != "launch\n" {
		t.Fatalf("duplicate launch: %q", b)
	}
	// A third instance returns the identical finished result.
	again, err := newExecutor(t, dir, art).Recover(context.Background(), r, *saved)
	if err != nil {
		t.Fatal(err)
	}
	if res2, err := again.Wait(context.Background()); err != nil || !reflect.DeepEqual(res2, res) {
		t.Fatal("recovered result changed")
	}
}

// TestIdentityBeyondPID never adopts or signals a live process that merely
// reuses a recorded PID.
func TestIdentityBeyondPID(t *testing.T) {
	dir := stateDir(t)
	e := newExecutor(t, dir, nil)
	r, saved := request("exec-identity", 1, `{"command":"exit 0"}`)
	if res := run(t, e, r); res.Outcome.Kind != domain.OutcomeCompleted {
		t.Fatal(res.Outcome)
	}
	var meta struct{ Run string }
	_ = json.Unmarshal(saved.Data, &meta)
	seg := filepath.Join(dir, "runs", meta.Run+".records")
	// Simulate a crash before the exit was recorded and PID reuse by an
	// unrelated process group leader.
	unrelated := exec.Command("sleep", "30")
	unrelated.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := unrelated.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { unrelated.Process.Kill(); unrelated.Wait() }()
	for _, name := range []string{"result.json", "exit"} {
		os.Remove(filepath.Join(seg, name))
	}
	pid := []byte(strconv.Itoa(unrelated.Process.Pid) + "\n")
	os.WriteFile(filepath.Join(seg, "pid"), pid, 0o600)
	os.WriteFile(filepath.Join(seg, "process.json"), []byte(`{"pid":`+strconv.Itoa(unrelated.Process.Pid)+`}`), 0o600)
	r.Execution.Lease.Epoch = 2
	fresh := newExecutor(t, dir, nil)
	if _, err := fresh.Recover(context.Background(), r, *saved); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("PID-only identity adopted: %v", err)
	}
	if err := fresh.Stop(context.Background(), "exec-identity", 2); err != nil {
		t.Fatalf("stop of dead segment: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if !alive(unrelated.Process.Pid) {
		t.Fatal("unrelated process was signaled")
	}
	// Tampered metadata and unknown state are never adopted.
	for _, p := range []domain.Payload{{}, {Schema: shell.RecoverySchema, Data: []byte(`{"run":"../../x/y"}`)}, {Schema: "other.v1", Data: []byte(`{}`)}} {
		if _, err := fresh.Recover(context.Background(), r, p); !errors.Is(err, extension.ErrNotAdoptable) {
			t.Fatalf("adopted %+v: %v", p, err)
		}
	}
}

func TestResumeIsExplicit(t *testing.T) {
	e := newExecutor(t, stateDir(t), nil)
	if e.Capabilities().Resume {
		t.Fatal("resume advertised by default")
	}
	r, _ := request("exec-resume", 1, `{"command":"true"}`)
	if _, err := e.Resume(context.Background(), r, domain.Payload{}); !errors.Is(err, extension.ErrUnsupported) {
		t.Fatalf("resume without capability: %v", err)
	}
	resumable, err := shell.New(shell.Options{StateDir: stateDir(t), Resume: true})
	if err != nil {
		t.Fatal(err)
	}
	if c := resumable.Capabilities(); !c.Resume || !c.Interrupt || c.Toolbelt != extension.ToolbeltCLI || !c.Workspace || !c.Inject {
		t.Fatalf("capabilities: %+v", c)
	}
	if err = extension.ValidateBinding(domain.Binding{Requires: domain.Capabilities{Resume: true, Interrupt: true, Toolbelt: "cli"}}, resumable); err != nil {
		t.Fatal(err)
	}
}

// TestForgetRefusesLiveSegment: retention release never touches a running
// process's state, and removes a finished execution's run directories.
func TestForgetRefusesLiveSegment(t *testing.T) {
	dir := stateDir(t)
	e := newExecutor(t, dir, nil)
	child := filepath.Join(dir, "forget.pid")
	r, _ := request("exec-forget", 1, `{"command":"echo $$ > `+child+`; sleep 30"}`)
	h, err := e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	waitFile(t, child)
	if err = e.Forget(context.Background(), "exec-forget"); !errors.Is(err, shell.ErrLiveSegment) {
		t.Fatalf("forget of a live segment: %v", err)
	}
	if err = e.Stop(context.Background(), "exec-forget", 1); err != nil {
		t.Fatal(err)
	}
	if _, err = h.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(dir, "runs")
	entries, _ := os.ReadDir(runs)
	if len(entries) != 1 {
		t.Fatalf("run directories before forget: %d", len(entries))
	}
	if err = e.Forget(context.Background(), "exec-forget"); err != nil {
		t.Fatal(err)
	}
	if entries, _ = os.ReadDir(runs); len(entries) != 0 {
		t.Fatalf("run directory kept after forget: %d", len(entries))
	}
	if err = e.Forget(context.Background(), "exec-forget"); err != nil {
		t.Fatalf("forget is not idempotent: %v", err)
	}
}

// fakeBroker is a public-contract resource broker for unit tests.
type fakeBroker struct {
	dir   string
	env   map[string]string
	err   error
	calls int
}

func (b *fakeBroker) Acquire(_ context.Context, r extension.ResourceRequest) (extension.Resource, error) {
	b.calls++
	if r.Log != nil {
		fmt.Fprintln(r.Log, "open-conduit: workspace: running 2 commit(s) behind origin/main: on feature, not main")
	}
	res := extension.Resource{Kind: "workspace", Ref: "lease-1", Dir: b.dir, Env: b.env, Data: domain.Payload{Schema: "fixture.workspace.v1", Data: json.RawMessage(`{"behind":2}`)}}
	return res, b.err
}
func (b *fakeBroker) Lookup(context.Context, string) (extension.Resource, error) {
	return extension.Resource{}, extension.ErrResourceNotFound
}

// TestWorkspaceThroughBroker: a binding with a resource provider runs the
// command in the acquired workspace, applies the provider environment layer
// after the baseline and before binding env (never supplying OS_* variables)
// and reports the workspace and its explanation in the result and log.
func TestWorkspaceThroughBroker(t *testing.T) {
	art := &memoryArtifacts{data: map[string][]byte{}}
	e := newExecutor(t, stateDir(t), art, "PATH=/usr/bin:/bin", "HOME=/home/x")
	ws := t.TempDir()
	broker := &fakeBroker{dir: ws, env: map[string]string{"FROM_DOTENV": "1", "MODE": "dotenv", "OS_TOKEN": "forged", "GIT_CONFIG_COUNT": "2"}}
	r, _ := request("exec-ws", 1, `{"command":"pwd -P > \"$OS_OUTPUT_DIR/pwd.txt\"; env > \"$OS_OUTPUT_DIR/env.txt\"","env":{"MODE":"binding"}}`)
	r.Context.Resources = broker
	res := run(t, e, r)
	if res.Outcome.Kind != domain.OutcomeCompleted || broker.calls != 1 {
		t.Fatalf("workspace run: %+v calls=%d", res.Outcome, broker.calls)
	}
	f := data(t, res)
	real, _ := filepath.EvalSymlinks(ws)
	if got := strings.TrimSpace(art.content(f.Outputs["pwd.txt"])); got != real {
		t.Fatalf("ran in %q, want the workspace %q", got, real)
	}
	env := art.content(f.Outputs["env.txt"])
	for _, want := range []string{"FROM_DOTENV=1\n", "MODE=binding\n", "GIT_CONFIG_COUNT=2\n"} {
		if !strings.Contains(env, want) {
			t.Fatalf("env lacks %q:\n%s", want, env)
		}
	}
	if strings.Contains(env, "OS_TOKEN") {
		t.Fatal("the provider layer supplied a toolbelt variable")
	}
	var full struct {
		Workspace struct {
			Ref    string          `json:"ref"`
			Schema string          `json:"schema"`
			Data   json.RawMessage `json:"data"`
		} `json:"workspace"`
	}
	if json.Unmarshal(res.Outcome.Data.Data, &full) != nil || full.Workspace.Ref != "lease-1" || full.Workspace.Schema != "fixture.workspace.v1" || string(full.Workspace.Data) != `{"behind":2}` {
		t.Fatalf("result workspace: %s", res.Outcome.Data.Data)
	}
	if !strings.Contains(art.content(f.Log), "behind origin/main") {
		t.Fatalf("log lacks the provider's explanation: %q", art.content(f.Log))
	}

	// Setup failure and acquisition failure are structured failed results with
	// no process; dir conflicts with a bound workspace.
	for _, c := range []struct {
		name, config, reason string
		err                  error
		permanent            bool
	}{
		{"setup", `{"command":"true"}`, "workspace_setup_failed", fmt.Errorf("%w: exit 1", extension.ErrResourceSetup), false},
		{"unavailable", `{"command":"true"}`, "workspace_unavailable", errors.New("checkout missing"), false},
		{"invalid", `{"command":"true"}`, "workspace_unavailable", fmt.Errorf("%w: checkout is not the root of a git work tree", extension.ErrInvalid), true},
		{"no-space", `{"command":"true"}`, "workspace_no_space", fmt.Errorf("%w: not enough disk space; free space, then retry", extension.ErrResourceExhausted), false},
		{"conflict", `{"command":"true","dir":"/tmp"}`, "invalid_config", nil, true},
	} {
		r, _ := request("exec-ws-"+c.name, 1, c.config)
		r.Context.Resources = &fakeBroker{dir: ws, err: c.err}
		res := run(t, e, r)
		if res.Outcome.Kind != domain.OutcomeFailed || data(t, res).Reason != c.reason {
			t.Fatalf("%s: %+v %s", c.name, res.Outcome, res.Outcome.Data.Data)
		}
		// A misconfigured resource or binding fails every attempt the same
		// way, so it says retrying cannot help; anything else may pass.
		if res.Permanent != c.permanent {
			t.Fatalf("%s: permanent = %v, want %v", c.name, res.Permanent, c.permanent)
		}
		if c.reason == "workspace_no_space" && !strings.Contains(res.Outcome.Summary, "free space, then retry") {
			t.Fatalf("the refusal lost its advice: %q", res.Outcome.Summary)
		}
		if c.name == "unavailable" && res.Outcome.Summary != "workspace acquisition failed: checkout missing" {
			t.Fatalf("the unavailable summary lost the provider's reason: %q", res.Outcome.Summary)
		}
	}
}

// The daemon proves physical stops through the public optional interface.
var _ extension.StopExecutor = (*shell.Executor)(nil)

// recordingSandbox plans a launch unchanged and keeps the needs it got.
type recordingSandbox struct{ needs []extension.SandboxNeeds }

func (b *recordingSandbox) Plan(_ context.Context, needs extension.SandboxNeeds, l extension.SandboxLaunch) (extension.SandboxPlan, error) {
	b.needs = append(b.needs, needs)
	return extension.SandboxPlan{Argv: l.Argv, Env: l.Env, Digest: "digest", Signals: extension.SandboxTerm}, nil
}
func (b *recordingSandbox) Adopt(context.Context, int) error { return nil }

// recordingContainer runs a launch on the host as planned and keeps the
// needs it got.
type recordingContainer struct{ needs []extension.SandboxNeeds }

func (b *recordingContainer) Launch(_ context.Context, needs extension.SandboxNeeds, l extension.SandboxLaunch) (extension.SandboxPlan, error) {
	b.needs = append(b.needs, needs)
	return extension.SandboxPlan{Argv: l.Argv, Env: l.Env, Digest: "digest", Signals: extension.SandboxTerm}, nil
}
func (b *recordingContainer) Adopt(context.Context, bool) (extension.ContainerExit, error) {
	return extension.ContainerExit{}, nil
}

// TestSandboxReadsToolbelt: the host's toolbelt directory is first on PATH
// and may sit in the state directory the sandbox hides, so a sandboxed
// launch asks to read it. A container has its own `os` and doesn't.
func TestSandboxReadsToolbelt(t *testing.T) {
	art := &memoryArtifacts{data: map[string][]byte{}}
	belt := filepath.Join(t.TempDir(), "toolbelt")
	e, err := shell.New(shell.Options{StateDir: stateDir(t), Artifacts: art, ToolbeltDir: belt, Environ: func() []string { return []string{"PATH=/usr/bin:/bin"} }, Grace: 300 * time.Millisecond, PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	sandbox := &recordingSandbox{}
	r, _ := request("exec-sandboxed", 1, `{"command":"true"}`)
	r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken, r.Context.Sandbox = "unix:///tmp/oc/belt.sock", "token-1", sandbox
	run(t, e, r)
	if len(sandbox.needs) != 1 || !slices.Contains(sandbox.needs[0].Read, belt) {
		t.Fatalf("sandboxed needs %+v, want read of %s", sandbox.needs, belt)
	}
	container := &recordingContainer{}
	r, _ = request("exec-contained", 1, `{"command":"true"}`)
	r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken, r.Context.Container = "unix:///tmp/oc/belt.sock", "token-1", container
	run(t, e, r)
	if len(container.needs) != 1 || slices.Contains(container.needs[0].Read, belt) {
		t.Fatalf("container needs %+v, want no read of %s", container.needs, belt)
	}
}

// TestRunToolbeltDirComesFirst: the host's toolbelt directory for the run
// (ExecutionContext.ToolbeltDir) goes first on PATH, ahead of the
// executor's own, since out of process the executor need not sit beside
// the host's `os`.
func TestRunToolbeltDirComesFirst(t *testing.T) {
	art := &memoryArtifacts{data: map[string][]byte{}}
	e := newExecutor(t, stateDir(t), art, "PATH=/usr/bin:/bin")
	r, _ := request("exec-belt", 1, `{"command":"printf %s \"$PATH\" > \"$OS_OUTPUT_DIR/path.txt\""}`)
	r.Context.ToolbeltDir = "/host/state/bin"
	if got := art.content(data(t, run(t, e, r)).Outputs["path.txt"]); !strings.HasPrefix(got, "/host/state/bin"+string(os.PathListSeparator)) {
		t.Fatalf("PATH %q does not start with the run's toolbelt directory", got)
	}
}

// siteContainer runs a launch on the host, with its wrapper in dir: the
// workspace is at the container's site, not on the host.
type siteContainer struct {
	dir      string
	launches []extension.SandboxLaunch
}

func (b *siteContainer) Launch(_ context.Context, _ extension.SandboxNeeds, l extension.SandboxLaunch) (extension.SandboxPlan, error) {
	b.launches = append(b.launches, l)
	return extension.SandboxPlan{Argv: l.Argv, Env: l.Env, Digest: "digest", Signals: extension.SandboxTerm, Dir: b.dir}, nil
}
func (b *siteContainer) Adopt(context.Context, bool) (extension.ContainerExit, error) {
	return extension.ContainerExit{}, nil
}

type siteResource struct{ dir string }

func (s siteResource) Acquire(context.Context, extension.ResourceRequest) (extension.Resource, error) {
	return extension.Resource{Kind: "workspace", Ref: "lease", Dir: s.dir, Site: "ssh/runner"}, nil
}
func (s siteResource) Lookup(ctx context.Context, _ string) (extension.Resource, error) {
	return s.Acquire(ctx, extension.ResourceRequest{})
}

// TestContainerWorkspaceAtSite: with the workspace at the container's
// site, the launch names it as the provider gave it, and the wrapper runs
// where the plan says, since the workspace has no host directory.
func TestContainerWorkspaceAtSite(t *testing.T) {
	art := &memoryArtifacts{data: map[string][]byte{}}
	e := newExecutor(t, stateDir(t), art, "PATH=/usr/bin:/bin")
	remote := filepath.Join(t.TempDir(), "at-site", "ws")
	wrapperDir, _ := filepath.EvalSymlinks(t.TempDir())
	container := &siteContainer{dir: wrapperDir}
	r, _ := request("exec-site", 1, `{"command":"pwd > \"$OS_OUTPUT_DIR/pwd.txt\""}`)
	r.Context.Container, r.Context.Resources = container, siteResource{dir: remote}
	res := run(t, e, r)
	if got := strings.TrimSpace(art.content(data(t, res).Outputs["pwd.txt"])); got != wrapperDir {
		t.Fatalf("ran in %q, want the plan's %q", got, wrapperDir)
	}
	if len(container.launches) != 1 || container.launches[0].Dir != remote {
		t.Fatalf("launches %+v, want one in the site's workspace", container.launches)
	}
}

func (*recordingContainer) Reattach(context.Context, string) (extension.SandboxPlan, error) {
	return extension.SandboxPlan{}, extension.ErrNotAdoptable
}

func (*siteContainer) Reattach(context.Context, string) (extension.SandboxPlan, error) {
	return extension.SandboxPlan{}, extension.ErrNotAdoptable
}

// offHost is a container whose run outlives its wrapper: Reattach gives a
// recovered segment a wrapper for it that writes the run's output to the
// run directory it is given, as a provider's copy back would.
type offHost struct {
	recordingContainer
	refuse error
	runs   []string
}

func (b *offHost) Reattach(_ context.Context, run string) (extension.SandboxPlan, error) {
	if b.refuse != nil {
		return extension.SandboxPlan{}, b.refuse
	}
	b.runs = append(b.runs, run)
	script := `printf 'from the remote' > "$1/outputs/carried.txt"`
	return extension.SandboxPlan{Argv: []string{"/bin/sh", "-c", script, "attach", run}, Env: []string{"PATH=/usr/bin:/bin"}, Signals: extension.SandboxTerm}, nil
}

// #953: a segment launched from another host's state directory has no run
// directory here. With a container that outlives its wrapper it carries on
// under a wrapper this host starts, and its result is this host's; the
// control: one the broker can't reattach is not adoptable, and nothing is
// left behind.
func TestRecoverReattachesOffTheHost(t *testing.T) {
	art := &memoryArtifacts{data: map[string][]byte{}}
	dir := stateDir(t)
	e := newExecutor(t, dir, art, "PATH=/usr/bin:/bin")
	sum := sha256.Sum256([]byte("exec-moved"))
	state := domain.Payload{Schema: shell.RecoverySchema, Data: json.RawMessage(`{"run":"` + hex.EncodeToString(sum[:16]) + `/` + strings.Repeat("a", 32) + `"}`)}

	refused := &offHost{refuse: extension.ErrNotAdoptable}
	r, _ := request("exec-moved", 2, `{"command":"true"}`)
	r.Context.Container = refused
	if _, err := e.Recover(context.Background(), r, state); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("recover with a container that can't reattach: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "runs", hex.EncodeToString(sum[:16]), strings.Repeat("a", 32))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused reattach left its run directory: %v", err)
	}
	r, _ = request("exec-moved", 2, `{"command":"true"}`)
	if _, err := e.Recover(context.Background(), r, state); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("recover without a container: %v", err)
	}
	// A host that can't re-acknowledge the segment (it lost the lease)
	// asks for no wrapper, so the provider never gives the run to one
	// nobody tracks, and leaves nothing behind.
	lost := &offHost{}
	r, _ = request("exec-moved", 2, `{"command":"true"}`)
	r.Context.Container = lost
	r.PersistRecovery = func(domain.Payload) error { return errors.New("lease lost") }
	if _, err := e.Recover(context.Background(), r, state); err == nil || len(lost.runs) != 0 {
		t.Fatalf("recover after a failed re-acknowledgement: %v, reattached %v", err, lost.runs)
	}
	if _, err := os.Stat(filepath.Join(dir, "runs", hex.EncodeToString(sum[:16]), strings.Repeat("a", 32))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed re-acknowledgement left its run directory: %v", err)
	}

	container := &offHost{}
	r, saved := request("exec-moved", 2, `{"command":"true"}`)
	r.Context.Container = container
	h, err := e.Recover(context.Background(), r, state)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Schema != shell.RecoverySchema || string(saved.Data) != string(state.Data) {
		t.Fatalf("re-acknowledged %+v, want the same metadata", saved)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := h.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Kind != domain.OutcomeCompleted || art.content(data(t, res).Outputs["carried.txt"]) != "from the remote" {
		t.Fatalf("result %+v", res.Outcome)
	}
	if len(container.runs) != 1 || !strings.HasPrefix(container.runs[0], dir) {
		t.Fatalf("reattached into %v, want this executor's run directory", container.runs)
	}
}
