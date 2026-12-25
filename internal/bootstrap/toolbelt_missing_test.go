package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

// TestMissingOS: a daemon has no `os` to give when none is beside it, none is
// where it was told to look, or the one there can't be used, and says where it
// looked. An `os` it could copy, or couldn't copy but can run where it is, is
// one it has.
func TestMissingOS(t *testing.T) {
	root := t.TempDir()
	dir := func(name string, mode os.FileMode) string {
		d := filepath.Join(root, name)
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if mode != 0 {
			if err := os.WriteFile(filepath.Join(d, "os"), []byte("#!/bin/sh\n"), mode); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}
	whole, plain, empty := dir("whole", 0o755), dir("plain", 0o644), dir("empty", 0)
	noexec := errors.New("state/toolbelt/os can't be executed: permission denied")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, dir string
		copied    error
		want      []string
	}{
		{"copied", whole, nil, nil},
		{"copied without its mode", plain, nil, nil},
		{"the copy can't run but the install's can", whole, noexec, nil},
		{"neither can run", plain, noexec, []string{"can't be used", noexec.Error()}},
		{"not where it was told", empty, &fs.PathError{Op: "open", Path: filepath.Join(empty, "os"), Err: fs.ErrNotExist}, []string{"no os binary in " + empty}},
		{"not beside it", "", nil, []string{"no os binary in ", filepath.Dir(self)}},
	} {
		got := missingOS(tc.dir, tc.copied)
		if (got == "") != (len(tc.want) == 0) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
		for _, want := range tc.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s: %q lacks %q", tc.name, got, want)
			}
		}
	}
}

// toolbeltDaemon is a daemon with the bindings given to scope work, and the
// binding cli again in scope off, which is disabled.
func toolbeltDaemon(t *testing.T, names ...string) *daemon {
	t.Helper()
	requires := map[string]map[string]any{
		"cli": {"toolbelt": "cli"}, "mcp": {"toolbelt": "mcp"}, "sdk": {"toolbelt": "sdk"}, "none": {"toolbelt": "none"}, "unsaid": {}, "contained": {"toolbelt": "mcp"},
	}
	binding := func(name string) any {
		executor := name
		if name == "contained" || name == "unsaid" {
			executor = "mcp"
		}
		b := map[string]any{"name": name, "executor": executor, "requires": requires[name], "operations": []any{}, "secret_names": []any{}, "config": map[string]any{}}
		if name == "contained" {
			b["container"] = map[string]any{"provider": "pod", "config": map[string]any{"image": "ghcr.io/acme/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}}
		}
		return b
	}
	scope := func(id string, enabled bool, names ...string) any {
		bindings := []any{}
		for _, name := range names {
			bindings = append(bindings, binding(name))
		}
		return map[string]any{"id": id, "name": id, "enabled": enabled, "authorization": map[string]any{"connections": []any{}, "operations": []any{}, "read_scopes": []any{}},
			"bindings": bindings, "routes": []any{}, "extensions": []any{}, "secret_refs": map[string]any{}}
	}
	raw, err := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{}, "connections": []any{}, "scopes": []any{scope("work", true, names...), scope("off", false, "cli")}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err = os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	reg := config.Registry{Executors: map[string]extension.Executor{}, Containers: map[string]func(json.RawMessage) error{"pod": nil}}
	for _, transport := range []string{"cli", "mcp", "sdk", "none"} {
		reg.Executors[transport] = transportExecutor{transport: transport}
	}
	f := runtimetest.RoutingFixture(t, runtimetest.Store(t, "direct"), runtimetest.Options(runtimetest.HandlerFunc(runtimetest.Decision), "queue"))
	d := &daemon{coord: f.Store, now: f.Clock.Now}
	if d.configs, err = management.OpenConfig(context.Background(), d.coord, d.now, reg, path, nil); err != nil {
		t.Fatal(err)
	}
	return d
}

type transportExecutor struct {
	connTestExecutor
	transport string
}

func (e transportExecutor) Capabilities() domain.Capabilities {
	return domain.Capabilities{Toolbelt: e.transport, Container: true}
}

// TestToolbeltCheck: with no `os`, doctor fails while an enabled scope has a
// binding whose runs reach the toolbelt it requires through it, naming where
// the daemon looked and those bindings, which are the ones the scheduler is
// told to refuse. Bindings that call the toolbelt themselves, require none or
// run in a container with an `os` of its own don't count, and a daemon with
// only those isn't failed, nor is one that has an `os`.
func TestToolbeltCheck(t *testing.T) {
	const missing = "there is no os binary in /opt/oc"
	ctx := context.Background()
	all := []string{"cli", "mcp", "sdk", "none", "unsaid", "contained"}
	d := toolbeltDaemon(t, all...)
	if c := d.toolbeltCheck(ctx); c.Status != runtime.CheckOK || d.toolbeltGap() != nil {
		t.Fatalf("control: with an os, %+v", c)
	}
	d.noOS = missing
	c := d.toolbeltCheck(ctx)
	if c.Status != runtime.CheckFail || c.Code != noToolbeltCode || !strings.Contains(c.Detail, missing) || !strings.Contains(c.Detail, "--toolbelt-dir") || !slices.Equal(c.Items, []string{"work/cli", "work/mcp"}) {
		t.Fatalf("without an os: %+v", c)
	}
	current, _ := d.configs.Current()
	scope, _ := current.Scope("work")
	var refused []string
	for _, b := range scope.Bindings {
		if why := d.toolbeltGap()(runtime.AttemptState{ScopeID: "work", Binding: domain.Binding{Name: b.Name, Requires: b.Requires}}); why != "" {
			refused = append(refused, "work/"+b.Name)
		}
	}
	if !slices.Equal(refused, c.Items) {
		t.Fatalf("the scheduler refuses %v, doctor names %v", refused, c.Items)
	}
	// A binding the config no longer has isn't refused for want of an os: its
	// launch fails on what is wrong, before any process (bindContainer).
	gone := runtime.AttemptState{ScopeID: "work", Binding: domain.Binding{Name: "gone", Requires: domain.Capabilities{Toolbelt: extension.ToolbeltCLI}}}
	if why := d.toolbeltGap()(gone); why != "" {
		t.Fatalf("a binding that is gone is refused with %q", why)
	}
	if _, err := d.bindContainer(ctx, gone, nil, nil, nil); !errors.Is(err, config.ErrDenied) {
		t.Fatalf("its launch: %v, want it to fail on the binding", err)
	}

	d = toolbeltDaemon(t, "sdk", "none", "unsaid", "contained")
	d.noOS = missing
	if c := d.toolbeltCheck(ctx); c.Status != runtime.CheckInfo || len(c.Items) != 0 || !strings.Contains(c.Detail, missing) {
		t.Fatalf("with no binding that needs one: %+v", c)
	}
}

// TestWorkSaysItWaitsForAToolbelt: Work whose start is refused for want of a
// toolbelt stays ready and says what it waits for, the daemon's log and
// runtime_diagnostics give the code, and it starts with nothing left to say
// once there is one.
func TestWorkSaysItWaitsForAToolbelt(t *testing.T) {
	ctx := context.Background()
	why := "there is no os binary in /opt/oc"
	d, f, executor := startFixture(t, runtimetest.Store(t, "direct"), func(o *runtime.SchedulerOptions) {
		o.NoToolbelt = func(runtime.AttemptState) string { return why }
	})
	var log bytes.Buffer
	d.log, d.noOS = slog.New(slog.NewTextHandler(&log, nil)), why
	id := arrive(t, f, "a")
	notes := func() []management.Annotation {
		t.Helper()
		var w domain.Work
		runtimetest.Read(t, f, func(tx storage.Tx) (e error) { w, e = tx.Work(id); return e })
		return d.capacityAnnotation(ctx, w)
	}
	d.startReady(ctx)
	d.startReady(ctx)
	if got := notes(); len(got) != 1 || got[0].Name != "waiting" || !strings.Contains(got[0].Value, why) {
		t.Fatalf("the Work says %+v", got)
	}
	if c := d.diagnosticsCheck(ctx); c.Status != runtime.CheckWarn || len(c.Items) != 1 || !strings.Contains(c.Items[0], "code="+noToolbeltCode) {
		t.Fatalf("runtime_diagnostics: %+v", c)
	}
	if n := strings.Count(log.String(), "code="+noToolbeltCode); n != 1 || !strings.Contains(log.String(), "level=WARN") {
		t.Fatalf("logged %d times, want one warning:\n%s", n, log.String())
	}
	if runs, _, _, _ := executor.Counts(); runs != 0 {
		t.Fatalf("%d runs without a toolbelt", runs)
	}
	why = ""
	d.startReady(ctx)
	d.wg.Wait()
	if runs, _, _, _ := executor.Counts(); runs != 1 || len(notes()) != 0 || d.reportedCode("start", string(id)) != "" {
		t.Fatalf("with a toolbelt: %d runs, notes %+v, code %q", runs, notes(), d.reportedCode("start", string(id)))
	}
}
