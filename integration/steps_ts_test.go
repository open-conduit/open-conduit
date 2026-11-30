package integration_test

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// stepsBinary is the packaged TypeScript example executor steps
// (protocol/examples/steps), which `make ts-packages` lays out and
// OPEN_CONDUIT_TS_STEPS names (`make ts-executor-check`). It needs Node, so
// the tests skip without it.
func stepsBinary(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("OPEN_CONDUIT_TS_STEPS")
	if dir == "" {
		t.Skip("run with make ts-executor-check")
	}
	return filepath.Join(dir, "steps-extension")
}

// stepsExecutor starts the package in mode under a real host, with an
// executor state directory of its own, and returns its executor as the
// host reaches it (each call one executor.* to the process), the
// directory and the process's remote.
func stepsExecutor(t *testing.T, mode ...string) (extension.Executor, string, func()) {
	t.Helper()
	bin := stepsBinary(t)
	raw, err := exec.Command(bin, append([]string{"package-manifest"}, mode...)...).Output()
	if err != nil {
		t.Fatalf("%s package-manifest: %v", bin, err)
	}
	m, err := protocol.ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	e := newExtEnv(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	o := e.options(m.Name)
	o.Configure = nil
	o.ExecutorDirs = map[string]string{"steps": dir}
	r := e.load(e.install(m, bin), e.deps(), o)
	x, ok := r.Executor("steps")
	if !ok {
		t.Fatal("steps declares no steps executor")
	}
	return x, dir, func() { crash(t, r) }
}

func stepsRequest(id domain.ID, config any) extension.RunRequest {
	raw, _ := json.Marshal(config)
	return extension.RunRequest{
		Work:      domain.Work{ID: "work", ScopeID: extensionScope, Kind: "task"},
		Execution: domain.Execution{ID: id, WorkID: "work", Attempt: 1, Lease: domain.Lease{Epoch: 1}},
		Trigger:   domain.Event{ID: "trigger", Type: "fixture.trigger"},
		Context:   extension.ExecutionContext{Config: domain.Payload{Data: raw}},
	}
}

func stepsSegment(dir string, id domain.ID, segment string) string {
	return filepath.Join(dir, "runs", url.PathEscape(string(id)), segment)
}

var stepsEcho = map[string]any{"steps": []any{map[string]any{"run": []string{"sh", "-c", "echo hello"}}}}

// The TypeScript executor, served by the SDK in its own process, keeps the
// attempt lifecycle, the inject acknowledgement and the state sweep the
// host's scheduler relies on.
func TestTSStepsSharedSuites(t *testing.T) {
	t.Run("executor", func(t *testing.T) {
		x, _, _ := stepsExecutor(t)
		conformance.RunExecutor(t, func() extension.Executor { return x }, stepsRequest("execution", stepsEcho))
	})
	t.Run("inject", func(t *testing.T) {
		x, dir, _ := stepsExecutor(t)
		req := stepsRequest("inject-execution", map[string]any{"steps": []any{}, "hold": true})
		seg := stepsSegment(dir, req.Execution.ID, "1")
		conformance.RunInjectExecutor(t, func() conformance.InjectFixture {
			return conformance.InjectFixture{Executor: x, Request: req,
				Ready:  func() error { return waitForFile(filepath.Join(seg, "ready")) },
				Finish: func() error { return os.WriteFile(filepath.Join(seg, "finish"), nil, 0o600) },
			}
		})
	})
	t.Run("state_sweep", func(t *testing.T) {
		x, _, _ := stepsExecutor(t)
		conformance.RunStateSweeper(t, func() conformance.StateSweepFixture {
			return conformance.StateSweepFixture{Executor: x, Known: stepsRequest("known", stepsEcho), Unknown: stepsRequest("unknown", stepsEcho)}
		})
	})
}

// An attempt outlives the extension process that started it: its job runs
// on detached, and the host re-adopts it from its continuity state through
// executor.recover on the restarted process.
func TestTSStepsAttemptSurvivesRestart(t *testing.T) {
	x, dir, crashNow := stepsExecutor(t)
	req := stepsRequest("held", map[string]any{"steps": []any{map[string]any{"run": []string{"true"}}}, "hold": true})
	var state domain.Payload
	req.PersistRecovery = func(p domain.Payload) error { state = p; return nil }
	h, err := x.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	seg := stepsSegment(dir, req.Execution.ID, "1")
	if err := waitForFile(filepath.Join(seg, "ready")); err != nil {
		t.Fatal(err)
	}
	crashNow()
	if err := os.WriteFile(filepath.Join(seg, "finish"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := h.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Kind != domain.OutcomeCompleted || res.Usage.Units["commands"] != 1 {
		t.Fatalf("result after the restart: %+v", res)
	}
	if string(state.Data) != `{"execution":"held","segment":1}` {
		t.Fatalf("continuity state: %s", state.Data)
	}
}

// The negative control: a sweep that releases nothing fails the state
// sweep check.
func TestTSStepsHoardingSweepFails(t *testing.T) {
	x, _, _ := stepsExecutor(t, "hoarding")
	err := conformance.CheckStateSweeper(conformance.StateSweepFixture{Executor: x, Known: stepsRequest("known", stepsEcho), Unknown: stepsRequest("unknown", stepsEcho)})
	if err == nil || !strings.Contains(err.Error(), "did not report unknown removed") {
		t.Fatalf("the hoarding executor passed the state sweep check: %v", err)
	}
}
