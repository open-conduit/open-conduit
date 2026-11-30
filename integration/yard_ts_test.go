package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/certify"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// yardBinary is the packaged TypeScript example yard
// (protocol/examples/yard), which `make ts-packages` lays out and
// OPEN_CONDUIT_TS_YARD names (`make ts-providers-check`). It needs Node, so
// the tests skip without it.
func yardBinary(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("OPEN_CONDUIT_TS_YARD")
	if dir == "" {
		t.Skip("run with make ts-providers-check")
	}
	return filepath.Join(dir, "yard-extension")
}

// yardRemote starts the package in mode under a real host, with the yard
// type's own state directory, and returns it as the host reaches it and
// that directory.
func yardRemote(t *testing.T, mode ...string) (*extproc.Remote, string) {
	t.Helper()
	bin := yardBinary(t)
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
	o.ResourceDirs = map[string]string{"yard": dir}
	return e.load(e.install(m, bin), e.deps(), o), dir
}

func yardPayload(t *testing.T, schema string, v any) domain.Payload {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return domain.Payload{Schema: schema, Data: raw}
}

// statusOf answers every owner as done, or running for the ones named.
func statusOf(running ...domain.ID) extension.ResourceStatusFunc {
	return func(_ context.Context, o extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
		if slices.Contains(running, o.ExecutionID) {
			return extension.ResourceOwnerStatus{Known: true}, nil
		}
		return extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, ExecutionSucceeded: true, WorkDone: true, WorkSucceeded: true}, nil
	}
}

// The TypeScript resource provider, served by the SDK in its own process,
// keeps the lease contract the host relies on: an acquisition again is
// the same lease, lookup is its owner's alone, a failed setup comes back
// as extension.ErrResourceSetup with the workspace, and reconcile, sweep
// and unsaved read the host's owner status through provider.owner_status.
func TestTSYardWorkspaces(t *testing.T) {
	r, dir := yardRemote(t)
	p, ok := r.Provider("yard")
	if !ok {
		t.Fatal("yard declares no yard resource type")
	}
	ctx := context.Background()
	owner := extension.ResourceOwner{ScopeID: extensionScope, WorkID: "w1", ExecutionID: "e1"}
	config := yardPayload(t, "core.config.resource.v1", map[string]any{"mode": "work"})
	broker := extension.BindResources(p, owner, config)
	first, err := broker.Acquire(ctx, extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(first.Dir, filepath.Join(dir, "ws")+string(filepath.Separator)) || first.Sandbox == nil || !slices.Equal(first.Sandbox.Write, []string{first.Dir}) {
		t.Fatalf("a workspace under the type's directory, writable in a sandbox: %+v", first)
	}
	if fi, err := os.Stat(first.Dir); err != nil || !fi.IsDir() {
		t.Fatalf("the workspace directory: %v", err)
	}
	again, err := extension.BindResources(p, extension.ResourceOwner{ScopeID: extensionScope, WorkID: "w1", ExecutionID: "e2"}, config).Acquire(ctx, extension.ResourceRequest{})
	if err != nil || again.Ref != first.Ref {
		t.Fatalf("the Work's next attempt: %+v, %v; want lease %s", again, err, first.Ref)
	}
	if got, err := broker.Lookup(ctx, first.Ref); err != nil || got.Dir != first.Dir {
		t.Fatalf("lookup by its owner: %+v, %v", got, err)
	}
	other := extension.BindResources(p, extension.ResourceOwner{ScopeID: extensionScope, WorkID: "w2", ExecutionID: "e3"}, config)
	if _, err := other.Lookup(ctx, first.Ref); !errors.Is(err, extension.ErrResourceNotFound) {
		t.Fatalf("lookup by another Work: %v, want ErrResourceNotFound", err)
	}

	var log strings.Builder
	failing := yardPayload(t, "core.config.resource.v1", map[string]any{"setup": []string{"/bin/sh", "-c", "echo $GREETING; exit 3"}})
	res, err := extension.BindResourcesEnv(p, extension.ResourceOwner{ScopeID: extensionScope, WorkID: "w3", ExecutionID: "e4"}, failing, map[string]string{"GREETING": "hello"}).Acquire(ctx, extension.ResourceRequest{Log: &log})
	if !errors.Is(err, extension.ErrResourceSetup) || res.Dir == "" || log.String() != "hello\n" {
		t.Fatalf("a failed setup: %+v, %v, log %q; want ErrResourceSetup with the workspace and its output", res, err, log.String())
	}

	if err := os.WriteFile(filepath.Join(first.Dir, "draft"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	unsaved, err := p.(extension.ResourceUnsavedReporter).Unsaved(ctx)
	if err != nil || len(unsaved) != 1 || unsaved[0].Ref != first.Ref || unsaved[0].Kept != "uncommitted" {
		t.Fatalf("unsaved: %+v, %v", unsaved, err)
	}
	// Running owners keep their leases; once done, they go.
	if rep, err := p.Reconcile(ctx, statusOf("e1", "e2", "e4")); err != nil || rep.Released != 0 {
		t.Fatalf("reconcile while they run: %+v, %v", rep, err)
	}
	if _, err := broker.Lookup(ctx, first.Ref); err != nil {
		t.Fatalf("reconcile released a running owner's lease: %v", err)
	}
	rep, err := p.Reconcile(ctx, statusOf())
	if err != nil || rep.Released != 2 {
		t.Fatalf("reconcile once done: %+v, %v; want both leases released", rep, err)
	}
	if _, err := os.Stat(first.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a released workspace is removed: %v", err)
	}
	// A directory no lease holds is swept.
	orphan := filepath.Join(dir, "ws", "orphan")
	if err := os.MkdirAll(orphan, 0o700); err != nil {
		t.Fatal(err)
	}
	swept, err := p.(extension.ResourceSweeper).Sweep(ctx, statusOf())
	if err != nil || len(swept.Removed) != 1 || swept.Removed[0].Ref != "orphan" || swept.Removed[0].Spare != "orphaned" {
		t.Fatalf("sweep: %+v, %v", swept, err)
	}
}

// The fence plans a launch inside its policy to a command that runs it
// with only the environment the policy names, denies a need outside it,
// and adopts only a plan it made whose wrapper still runs.
func TestTSYardFence(t *testing.T) {
	r, _ := yardRemote(t)
	p, ok := r.Sandbox("yard-fence")
	if !ok {
		t.Fatal("yard declares no yard-fence sandbox type")
	}
	ctx := context.Background()
	owner := extension.ResourceOwner{ScopeID: extensionScope, WorkID: "w1", ExecutionID: "e1"}
	ws := t.TempDir()
	policy := extension.SandboxPolicy{Config: yardPayload(t, "core.config.sandbox.v1", map[string]any{"env": []string{"KEPT"}}), Paths: extension.SandboxPaths{Workspace: ws}}
	plan, err := p.Plan(ctx, owner, policy, extension.SandboxNeeds{Write: []string{filepath.Join(ws, "out")}}, extension.SandboxLaunch{Argv: []string{"/usr/bin/env"}, Dir: ws})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(plan.Argv[0], plan.Argv[1:]...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "KEPT=yes", "DROPPED=secret"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run the plan: %v", err)
	}
	if env := strings.Fields(string(out)); !slices.Contains(env, "KEPT=yes") || strings.Contains(string(out), "DROPPED") {
		t.Fatalf("the fenced launch's environment: %q", out)
	}
	if _, err := p.Plan(ctx, owner, policy, extension.SandboxNeeds{Write: []string{"/etc"}}, extension.SandboxLaunch{Argv: []string{"true"}, Dir: ws}); !errors.Is(err, extension.ErrSandboxDenied) {
		t.Fatalf("a need outside the policy: %v, want ErrSandboxDenied", err)
	}
	if err := p.Adopt(ctx, plan, os.Getpid(), 0); err != nil {
		t.Fatalf("adopt the plan it made: %v", err)
	}
	unknown := extension.SandboxPlan{Argv: []string{"true"}, Digest: "unknown", Data: domain.Payload{Schema: "certify.unknown.v1", Data: json.RawMessage(`{}`)}}
	if err := p.Adopt(ctx, unknown, os.Getpid(), 0); err == nil {
		t.Fatal("the fence adopted a plan it never made")
	}
}

// The gate relays the listener the host gives it at the URL it publishes,
// until the host lets the run go; a config it can't run with is
// extension.ErrTunnelConfig.
func TestTSYardGate(t *testing.T) {
	r, _ := yardRemote(t)
	p, ok := r.Tunnel("yard-gate")
	if !ok {
		t.Fatal("yard declares no yard-gate tunnel type")
	}
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.WriteString(w, "listener "+req.URL.Path)
	}))
	defer listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	run, stop := context.WithCancel(ctx)
	urls := make(chan string, 4)
	done := make(chan error, 1)
	go func() {
		done <- p.Run(run, extension.TunnelRun{Addr: strings.TrimPrefix(listener.URL, "http://"), Config: yardPayload(t, extension.TunnelConfigSchema, map[string]any{})}, func(u string) { urls <- u })
	}()
	var url string
	select {
	case url = <-urls:
	case err := <-done:
		t.Fatalf("the run ended before publishing: %v", err)
	case <-ctx.Done():
		t.Fatal("no URL published")
	}
	resp, err := http.Get(url + "/hooks/a")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "listener /hooks/a" {
		t.Fatalf("through the gate: %q", body)
	}
	stop()
	if err := <-done; err != nil {
		t.Fatalf("a run the host let go: %v, want nil", err)
	}
	err = p.Run(ctx, extension.TunnelRun{Addr: "127.0.0.1:1", Config: yardPayload(t, extension.TunnelConfigSchema, map[string]any{"bind": 5})}, func(string) {})
	if !errors.Is(err, extension.ErrTunnelConfig) {
		t.Fatalf("a config the gate can't read: %v, want ErrTunnelConfig", err)
	}
}

// Certified, the yard passes the criteria that reach its three types;
// the negative control, its loose mode, fails each of them.
func TestTSYardCertification(t *testing.T) {
	bin := yardBinary(t)
	criteria := []string{"resources.workspace", "sandboxes.policy", "tunnels.policy"}
	dir, _ := assemble(t, t.TempDir(), bin)
	rep := runCertify(t, dir)
	if !rep.Certified {
		t.Fatalf("not certified:\n%s", rep.Text())
	}
	for _, id := range criteria {
		if r := rep.Result(id); r.Status != certify.Pass {
			t.Errorf("%s: %s %s", id, r.Status, r.Detail)
		}
	}
	dir, _ = assemble(t, t.TempDir(), bin, "loose")
	rep = runCertify(t, dir)
	if rep.Certified {
		t.Fatalf("the loose yard was certified:\n%s", rep.Text())
	}
	for _, id := range criteria {
		if r := rep.Result(id); r.Status != certify.Fail {
			t.Errorf("loose %s: %s %s, want fail", id, r.Status, r.Detail)
		}
	}
}
