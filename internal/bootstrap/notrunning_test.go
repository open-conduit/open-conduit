package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

type confinedExecutor struct{ connTestExecutor }

func (confinedExecutor) Capabilities() domain.Capabilities {
	return domain.Capabilities{Toolbelt: "mcp", Workspace: true, Sandbox: true, Container: true}
}

// launchNeedsDaemon is a daemon with a package for each thing a launch can
// need, none of them running or known to have failed, and a scope whose
// bindings each need some. Scope env has an entry of the package that gives
// runs an environment.
func launchNeedsDaemon(t *testing.T) *daemon {
	t.Helper()
	binding := func(name string, extra map[string]any) any {
		b := map[string]any{"name": name, "executor": "agent", "requires": map[string]any{"toolbelt": "mcp"}, "operations": []any{}, "secret_names": []any{}, "config": map[string]any{}}
		for k, v := range extra {
			b[k] = v
		}
		return b
	}
	scope := func(id string, entries []any, bindings ...any) any {
		return map[string]any{"id": id, "name": id, "authorization": map[string]any{"connections": []any{"registry", "api"}, "operations": []any{"tools.look", "signs.git"}, "read_scopes": []any{}},
			"bindings": bindings, "routes": []any{}, "extensions": entries, "secret_refs": map[string]any{"plain": "env:PLAIN", "served": "vault:kv/served", "written": "stored:written"}}
	}
	image := "ghcr.io/acme/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	raw, err := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{},
		"connections": []any{
			map[string]any{"id": "registry", "type": "registry", "config": map[string]any{}, "secret_refs": map[string]any{"token": "vault:kv/registry"}},
			map[string]any{"id": "api", "type": "tools", "config": map[string]any{}, "secret_refs": map[string]any{"token": "vault:kv/api"}},
		},
		"scopes": []any{
			scope("work", []any{},
				binding("plain", map[string]any{"secret_names": []any{"plain"}}),
				binding("workspace", map[string]any{"resource": map[string]any{"provider": "disk", "config": map[string]any{}}}),
				binding("sandboxed", map[string]any{"sandbox": map[string]any{"provider": "jail", "config": map[string]any{}}}),
				binding("contained", map[string]any{"container": map[string]any{"provider": "pod", "config": map[string]any{"image": image}}}),
				binding("private-image", map[string]any{"container": map[string]any{"provider": "pod", "config": map[string]any{"image": image, "connection": "registry"}}}),
				binding("secret", map[string]any{"secret_names": []any{"served"}}),
				binding("stored-secret", map[string]any{"secret_names": []any{"written"}}),
				binding("granted-secret", map[string]any{"grants": []any{map[string]any{"name": "more", "secret_names": []any{"served"}}}}),
				binding("operations", map[string]any{"operations": []any{"tools.look"}, "connection": "api"}),
			),
			scope("signed", []any{}, binding("reader", map[string]any{"operations": []any{"signs.git"}})),
			scope("env", []any{map[string]any{"name": "layer", "type": "layer", "config": map[string]any{}, "secret_names": []any{}}}, binding("plain", nil)),
		}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err = os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	ok := func(json.RawMessage) error { return nil }
	reg := config.Registry{Executors: map[string]extension.Executor{"agent": confinedExecutor{}}, Operations: []string{"tools.look", "signs.git"},
		Connections: map[string]func(json.RawMessage) error{"tools": ok, "registry": ok}, ConnectionOwners: map[string]string{"tools": "tools", "registry": "pod"}, ContainerOwners: map[string]string{"pod": "pod"}, Extensions: map[string]config.ExtensionType{"layer": {}},
		Resources: map[string]bool{"disk": true}, Sandboxes: map[string]func(json.RawMessage) error{"jail": ok}, Containers: map[string]func(json.RawMessage) error{"pod": ok},
		SecretSchemes: map[string]string{"vault": "vault"}}
	f := runtimetest.RoutingFixture(t, runtimetest.Store(t, "direct"), runtimetest.Options(runtimetest.HandlerFunc(runtimetest.Decision), "queue"))
	d := &daemon{coord: f.Store, now: f.Clock.Now, resolver: &config.Resolver{Stored: func(_ context.Context, name string) (string, error) { return "vault:kv/" + name, nil }}}
	if d.configs, err = management.OpenConfig(context.Background(), d.coord, d.now, reg, path, nil); err != nil {
		t.Fatal(err)
	}
	s, gen := d.configs.Current()
	d.publishGeneration(s, gen)
	for _, m := range []protocol.Manifest{
		{Name: "agent", Provides: protocol.Provides{Executors: []protocol.ExecutorDecl{{Name: "agent"}}}},
		{Name: "disk", Provides: protocol.Provides{Resources: []protocol.ResourceDecl{{Type: "disk"}}}},
		{Name: "jail", Provides: protocol.Provides{Sandboxes: []protocol.SandboxDecl{{Type: "jail"}}}},
		{Name: "pod", Provides: protocol.Provides{Containers: []protocol.ContainerDecl{{Type: "pod"}}}},
		{Name: "vault", Provides: protocol.Provides{SecretSchemes: []protocol.SecretSchemeDecl{{Scheme: "vault"}}}},
		{Name: "layer", Provides: protocol.Provides{Extensions: []protocol.ExtensionDecl{{Type: "layer"}}, RunEnvironment: true}},
		{Name: "tools", Provides: protocol.Provides{Operations: []protocol.OperationDecl{{Name: "tools.look"}}, Connections: []protocol.TypeDecl{{Type: "tools"}}}},
		{Name: "signs", Provides: protocol.Provides{Operations: []protocol.OperationDecl{{Name: "signs.git", Serves: extension.CapabilityGitCredential}}, RunEnvironment: true}},
	} {
		d.external.catalogue = append(d.external.catalogue, &installed{m: m})
	}
	return d
}

// attemptOn is an attempt of scope's binding that hasn't been launched.
func attemptOn(scope domain.ID, binding string, grants ...string) runtime.AttemptState {
	return runtime.AttemptState{ScopeID: scope, WorkID: "work/a", Generation: "1", Executor: "agent", Binding: domain.Binding{Name: binding, Executor: "agent"}, Grants: grants}
}

// TestLaunchWaitsFor: with each package down in turn, exactly the bindings
// whose launch asks something of it wait, and say which package and what for.
// The package that only adds operations and a connection holds back nobody, and
// one whose operation signs a run's git in holds back the run granted it.
func TestLaunchWaitsFor(t *testing.T) {
	ctx := context.Background()
	d := launchNeedsDaemon(t)
	attempts := map[string]runtime.AttemptState{"layered": attemptOn("env", "plain"), "signed": attemptOn("signed", "reader"), "granted": attemptOn("work", "granted-secret", "more")}
	for _, name := range []string{"plain", "workspace", "sandboxed", "contained", "private-image", "secret", "stored-secret", "granted-secret", "operations"} {
		attempts[name] = attemptOn("work", name)
	}
	waiting := func() map[string]string {
		out := map[string]string{}
		for name, state := range attempts {
			if why := d.launchWaitsFor(ctx, state); why != "" {
				out[name] = why
			}
		}
		return out
	}
	if got := waiting(); len(got) != 0 {
		t.Fatalf("control: with nothing down, %v", got)
	}
	for _, tc := range []struct {
		pkg, what string
		held      []string
	}{
		{"disk", "its workspace", []string{"workspace"}},
		{"jail", "its sandbox", []string{"sandboxed"}},
		{"pod", "its container", []string{"contained", "private-image"}},
		{"vault", "its secrets", []string{"private-image", "secret", "stored-secret", "granted"}},
		{"layer", "its run environment", []string{"layered"}},
		{"tools", "", nil},
		{"signs", "its run environment", []string{"signed"}},
	} {
		d.external.absent = map[string]*absentPackage{tc.pkg: {}}
		got := waiting()
		if len(got) != len(tc.held) {
			t.Errorf("%s down holds %v, want %v", tc.pkg, got, tc.held)
		}
		for _, name := range tc.held {
			if want := "waiting for the " + tc.pkg + " extension (" + tc.what + "), which isn't running"; !strings.HasPrefix(got[name], want) {
				t.Errorf("%s down: %s says %q, want %q", tc.pkg, name, got[name], want)
			}
		}
	}
	d.external.absent = map[string]*absentPackage{"agent": {}, "disk": {}}
	if got := d.launchWaitsFor(ctx, attempts["workspace"]); !strings.Contains(got, "the agent extension (its executor) and the disk extension (its workspace), which aren't running") {
		t.Errorf("two down: %q", got)
	}
	// A launch the config no longer allows isn't held: it fails on that.
	if got := d.launchWaitsFor(ctx, attemptOn("work", "gone")); strings.Contains(got, "disk") {
		t.Errorf("a binding that is gone waits: %q", got)
	}
	// Nor is one for a package nothing will start, or an attempt would wait
	// for ever for one that was started and then found unused.
	d.external.absent = nil
	if got := waiting(); len(got) != 0 {
		t.Errorf("packages nothing starts are waited for: %v", got)
	}
	// One that has started but hasn't heard of its entries is still waited for.
	d.external.byName = map[string]*installed{"disk": {m: protocol.Manifest{Name: "disk"}}}
	if got := waiting(); len(got) != 1 || got["workspace"] == "" {
		t.Errorf("a package not configured yet: %v", got)
	}
}

// TestWorkSaysWhichExtensionItWaitsFor: Work whose start is refused because an
// extension isn't running stays ready, and its page, doctor and the log say
// which one. It starts, with nothing left to say, once the extension runs.
func TestWorkSaysWhichExtensionItWaitsFor(t *testing.T) {
	ctx := context.Background()
	why := "waiting for the git extension (its workspace), which isn't running; open-conduit doctor says why"
	waiting := why
	d, f, executor := startFixture(t, runtimetest.Store(t, "direct"), func(o *runtime.SchedulerOptions) {
		o.NotRunning = func(context.Context, runtime.AttemptState) string { return waiting }
	})
	var log bytes.Buffer
	d.log = slog.New(slog.NewTextHandler(&log, nil))
	id := arrive(t, f, "a")
	notes := func() []management.Annotation {
		t.Helper()
		var w domain.Work
		runtimetest.Read(t, f, func(tx storage.Tx) (e error) { w, e = tx.Work(id); return e })
		return d.capacityAnnotation(ctx, w)
	}
	d.startReady(ctx)
	d.startReady(ctx)
	if got := notes(); len(got) != 1 || got[0].Name != "waiting" || got[0].Value != why {
		t.Fatalf("the Work says %+v", got)
	}
	if c := d.diagnosticsCheck(ctx); c.Status != runtime.CheckWarn || len(c.Items) != 1 || !strings.Contains(c.Items[0], "code=extension_not_running") || !strings.Contains(c.Items[0], why) {
		t.Fatalf("runtime_diagnostics: %+v", c)
	}
	if n := strings.Count(log.String(), "code=extension_not_running"); n != 1 || !strings.Contains(log.String(), why) {
		t.Fatalf("logged %d times, want one warning saying why:\n%s", n, log.String())
	}
	if runs, _, _, _ := executor.Counts(); runs != 0 {
		t.Fatalf("%d runs without the extension", runs)
	}
	waiting = ""
	d.startReady(ctx)
	d.wg.Wait()
	if runs, _, _, _ := executor.Counts(); runs != 1 || len(notes()) != 0 || d.reportedCode("start", string(id)) != "" {
		t.Fatalf("with the extension: %d runs, notes %+v, code %q", runs, notes(), d.reportedCode("start", string(id)))
	}
}
