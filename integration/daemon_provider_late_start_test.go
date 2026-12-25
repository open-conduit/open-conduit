package integration_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/protocol/examples/notes"
)

// lateProviderConfig is a scope whose binding has a workspace of the notes
// package's, one whose binding is only granted an operation of it, and one
// whose binding runs on the runner package's executor. A failed attempt is
// tried again once, after a second. Without packages no scope has a binding.
func lateProviderConfig(root string, packages bool) []byte {
	job := map[string]any{"name": "run", "executor": "runner", "requires": map[string]any{"toolbelt": "none"}, "operations": []any{}, "secret_names": []any{}, "config": map[string]any{"auto": true}}
	scope := func(id string, ops []string, resource any) any {
		b := map[string]any{"name": "run", "executor": "shell", "requires": map[string]any{"toolbelt": "cli", "workspace": resource != nil}, "operations": ops, "secret_names": []any{},
			"config": map[string]any{"command": `pwd -P >> "$DRILL_DIR/ran-` + id + `"`, "env": map[string]string{"DRILL_DIR": root}}}
		if resource != nil {
			b["resource"] = resource
		}
		if id == "job" {
			b = job
		}
		s := map[string]any{"id": id, "name": id, "secret_refs": map[string]any{},
			"authorization": map[string]any{"connections": []any{}, "operations": ops, "read_scopes": []any{}}}
		if packages {
			s["bindings"] = []any{b}
			s["routes"] = []any{map[string]any{"name": "incoming", "handler": "manual", "binding": "run", "active_policy": "queue", "config": map[string]any{}}}
		}
		return s
	}
	b, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{1}}, "connections": []any{}, "scopes": []any{
		scope("needs", []string{}, map[string]any{"provider": notes.Scratch, "config": map[string]any{}}),
		scope("granted", []string{"notes.lookup"}, nil),
		scope("job", []string{}, nil),
	}})
	return b
}

// TestDaemonHoldsWorkUntilItsWorkspaceProviderRuns (#1472): the package behind
// a binding's workspace fails its first start. Work on the binding makes no
// attempt until the package runs, says on its page and in doctor what it waits
// for, and then completes in one attempt. Work only granted one of the
// package's operations runs meanwhile. A package that ran, died and can't be
// started again holds the Work that needs it the same way.
func TestDaemonHoldsWorkUntilItsWorkspaceProviderRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	ctx := context.Background()
	d := newDrill(t)
	bins := packageBinaries(t)
	notesGate, runnerGate := gatedPackage(t, d, bins["notes-extension"]), gatedPackage(t, d, bins["runner-extension"])
	if err := os.WriteFile(d.config, lateProviderConfig(d.root, false), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	open := func(gate string) {
		t.Helper()
		if err := os.WriteFile(gate, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	shut := func(gate string) {
		t.Helper()
		if err := os.Remove(gate); err != nil {
			t.Fatal(err)
		}
	}
	// The package checks its config in a process of its own, which starts; the
	// one the apply then starts doesn't.
	open(notesGate)
	open(runnerGate)
	with := lateProviderConfig(d.root, true)
	v, err := d.c.ValidateConfig(ctx, with)
	if err != nil || !v.Valid {
		t.Fatalf("validate: %+v %v", v, err)
	}
	shut(notesGate)
	if _, err := d.c.ApplyConfig(ctx, with, v.CandidateHash, "1", "add-packages"); err != nil {
		t.Fatal(err)
	}

	submit := func(scope, id string) string {
		t.Helper()
		e, err := d.c.SubmitEvent(ctx, client.EventRequest{ScopeID: scope, Type: "ops.deploy", DeliveryID: id, CorrelationKey: &client.Key{Source: "late", ExternalID: id}}, "submit-"+id)
		if err != nil {
			t.Fatal(err)
		}
		var work string
		d.until(id+" routed", 20*time.Second, func() bool {
			r, err := d.c.EventRoute(ctx, e.ID)
			work = r.RoutedWorkID
			return err == nil && work != ""
		})
		return work
	}
	state := func(id string) client.Work {
		t.Helper()
		w, err := d.c.Work(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	held := func(id, waits string) {
		t.Helper()
		d.until(id+" to say what it waits for", 20*time.Second, func() bool {
			return slices.ContainsFunc(state(id).Annotations, func(a client.Annotation) bool { return a.Name == "waiting" && strings.HasPrefix(a.Value, waits) })
		})
		d.settle()
		if w := state(id); w.State != "ready" || len(d.executions(id)) != 0 {
			t.Fatalf("work whose package isn't running is %s with attempts %+v", w.State, d.executions(id))
		}
	}
	completed := func(id string) {
		t.Helper()
		d.until(id+" completed", 60*time.Second, func() bool { return state(id).State == "completed" })
		if xs := d.executions(id); len(xs) != 1 {
			t.Fatalf("%s took attempts %+v, want one", id, xs)
		}
	}

	const workspace = "waiting for the notes extension (its workspace, its run environment), which isn't running"
	first := submit("needs", "first")
	held(first, workspace)
	r, err := d.c.Doctor(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if c := check(r, "runtime_diagnostics"); !slices.ContainsFunc(c.Items, func(i string) bool {
		return strings.Contains(i, "id="+first+" ") && strings.Contains(i, "code=extension_not_running") && strings.Contains(i, workspace)
	}) {
		t.Fatalf("doctor doesn't say what the work waits for: %+v", c)
	}
	completed(submit("granted", "other"))
	held(first, workspace)
	open(notesGate)
	completed(first)
	if b, err := os.ReadFile(filepath.Join(d.root, "ran-needs")); err != nil || !strings.Contains(string(b), "/scratch/") {
		t.Fatalf("it ran in %q (%v), want its workspace", b, err)
	}

	completed(submit("job", "alive"))
	shut(runnerGate)
	// The package's command execs the shared binary, whose arguments don't
	// name the drill, so it is found as the daemon's child.
	ps := childrenRunning(t, d.cmd.Process.Pid, bins["runner-extension"])
	if len(ps) == 0 {
		t.Fatal("the runner package's process wasn't found")
	}
	for _, p := range ps {
		_ = syscall.Kill(-p.pgid, syscall.SIGKILL)
	}
	second := submit("job", "dead")
	held(second, "waiting for the runner extension (its executor), which isn't running")
	open(runnerGate)
	completed(second)
}
