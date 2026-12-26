package claudecode

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// HoldFollowers keeps every turn launched from now on from following its
// output until release is closed. The returned func restores the default.
func HoldFollowers(release <-chan struct{}) func() {
	testHookFollow = func() { <-release }
	return func() { testHookFollow = nil }
}

// StubChecks replaces the usage endpoint and `--version` the check calls.
func (x *Extension) StubChecks(usage func(ctx context.Context, configDir string) ([]UsageWindow, error), version func(ctx context.Context, bin string) (string, error)) {
	x.usage, x.versionOf = usage, version
}

// OnTaskObserved runs fn between the task sweep's liveness check and its
// read of a task's exit record. The returned func restores the default.
func OnTaskObserved(fn func(task string)) func() {
	testHookObserved.Store(fn)
	return func() { testHookObserved.Store(func(string) {}) }
}

// Process is a process the leak guard found: its ID, its group and its
// argument vector.
type Process = procInfo

// Processes lists the host's processes as the executor's sweep sees them.
func Processes() ([]Process, error) { return scanProcesses() }

// StubAuth points the credential check at a fake Anthropic API, its
// client, a fake Claude login and the host's binding secrets.
func (x *Extension) StubAuth(apiURL string, client *http.Client, login func(ctx context.Context, configDir string) (string, error), secrets func(ctx context.Context, scope domain.ID, binding string, names []string) (map[string]string, error)) {
	x.apiURL, x.authHTTP, x.loginToken, x.h.BindingSecrets = apiURL, client, login, secrets
}

// SetProbeBudget bounds each binding's credential probe.
func (x *Extension) SetProbeBudget(d time.Duration) { x.probeBudget = d }

// LaunchOlder starts argv for an execution of work as an older version did,
// with the segment's records in its run directory, held under epoch 1. stdin
// is the file claude reads. It gives the run directory and what recovery is
// handed.
func (e *Executor) LaunchOlder(work domain.Work, id domain.ID, stdin string, env []string, argv ...string) (string, domain.Payload, error) {
	fail := func(err error) (string, domain.Payload, error) { return "", domain.Payload{}, err }
	nonce, err := newNonce()
	if err != nil {
		return fail(err)
	}
	base := filepath.Join(e.o.StateDir, "runs", hashKey(string(id)))
	dir := filepath.Join(base, nonce)
	if err := recordExecution(base, id); err != nil {
		return fail(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return fail(err)
	}
	if err := writeLease(dir, 1); err != nil {
		return fail(err)
	}
	turn := turnRecord{ExecutionID: string(id), WorkID: string(work.ID), ScopeID: string(work.ScopeID), Nonce: nonce, StartedAt: e.o.Now(), Kind: kindStart, Structured: true, StatusSchema: "status.v1"}
	if err := writeJSON(filepath.Join(dir, "turn.json"), turn); err != nil {
		return fail(err)
	}
	in, err := os.Open(stdin)
	if err != nil {
		return fail(err)
	}
	defer in.Close()
	out, err := os.Create(filepath.Join(dir, "out.jsonl"))
	if err != nil {
		return fail(err)
	}
	defer out.Close()
	errLog, err := os.Create(filepath.Join(dir, "err.log"))
	if err != nil {
		return fail(err)
	}
	defer errLog.Close()
	cmd := exec.Command("/bin/sh", append([]string{"-c", wrapper, marker + nonce, dir}, argv...)...)
	cmd.Dir, cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, env, in, out, errLog
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return fail(err)
	}
	go func() { _ = cmd.Wait() }()
	if err := writeJSON(filepath.Join(dir, "process.json"), processRecord{PID: cmd.Process.Pid}); err != nil {
		return fail(err)
	}
	data, err := json.Marshal(recovery{Run: hashKey(string(id)) + "/" + nonce})
	return dir, domain.Payload{Schema: RecoverySchema, Data: data}, err
}
