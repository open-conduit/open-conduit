package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/claudecode"
	claudecodeext "github.com/open-conduit/open-conduit/extensions/claudecode/pkg"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// taskScript is the background task daemonClaude's task mode starts: it runs
// until go-<turn> appears, and says so if it is stopped first.
const taskScript = `trap ': > "$FAKE_DIR/stopped-$1"; exit 143' TERM
: > "$FAKE_DIR/running-$1"
while [ ! -e "$FAKE_DIR/go-$1" ]; do sleep 0.05; done
echo "built $1"
`

// tasksConfig is one scope for each name, with an agent that may run tasks.
// The scope named disabled is.
func tasksConfig(root, binary, disabled string, names ...string) []byte {
	ops := []string{"read_context", "@claude-code.tasks"}
	var scopes []any
	for _, name := range names {
		scopes = append(scopes, map[string]any{
			"id": name, "name": name, "enabled": name != disabled,
			"authorization": map[string]any{"connections": []any{}, "operations": ops, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "agent", "executor": "claude-code", "requires": map[string]any{"toolbelt": "mcp", "inject": true, "resume": true}, "operations": ops, "secret_names": []any{},
				"config": map[string]any{"binary": binary, "cold_turns": "resume",
					"env": map[string]string{"FAKE_DIR": filepath.Join(root, name), "CLAUDE_CONFIG_DIR": filepath.Join(root, name, "claude-config")}}}},
			"routes":      []any{map[string]any{"name": "incoming", "handler": "manual", "binding": "agent", "active_policy": "inject", "config": map[string]any{}}},
			"secret_refs": map[string]any{},
		})
	}
	b, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{1}}, "connections": []any{}, "scopes": scopes})
	return b
}

// TestDaemonClaudeCodeTasksOfADisabledScope (#1427): disabling a scope while
// a task runs there neither stops that task nor keeps the sweep from the
// tasks of other scopes. Each end wakes the Work parked on it, the disabled
// scope's once that scope is enabled again.
func TestDaemonClaudeCodeTasksOfADisabledScope(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	ctx := context.Background()
	d := newDrill(t)
	binary := filepath.Join(d.root, "claude")
	if err := os.WriteFile(binary, []byte(daemonClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	file := func(scope, name string) string { return filepath.Join(d.root, scope, name) }
	set := func(scope, name, value string) {
		t.Helper()
		if err := os.WriteFile(file(scope, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	scopes := []string{"alpha", "beta"}
	for _, scope := range scopes {
		if err := os.Mkdir(filepath.Join(d.root, scope), 0o700); err != nil {
			t.Fatal(err)
		}
		set(scope, "mode", "task")
		set(scope, "task.sh", taskScript)
	}
	if err := os.WriteFile(d.config, tasksConfig(d.root, binary, "", scopes...), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")

	state := func(scope string) string {
		page, err := d.c.Works(ctx, url.Values{"scope_id": {scope}})
		if err != nil || len(page.Items) != 1 {
			return ""
		}
		return page.Items[0].State
	}
	// parked waits until the scope's turn n has started its task and parked.
	parked := func(scope string, n int) {
		t.Helper()
		d.until(fmt.Sprintf("%s parked on task %d", scope, n), 30*time.Second, func() bool {
			return exists(file(scope, fmt.Sprint("running-", n))) && state(scope) == "waiting"
		})
	}
	taskID := regexp.MustCompile(`"task": ?"([0-9a-f]+)"`)
	ids := map[string]string{}
	for _, scope := range scopes {
		if _, err := d.c.SubmitEvent(ctx, client.EventRequest{ScopeID: scope, Type: "agent.start", DeliveryID: "start-" + scope, CorrelationKey: &client.Key{Source: "drill", ExternalID: scope}}, "submit-"+scope); err != nil {
			t.Fatal(err)
		}
		parked(scope, 1)
		m := taskID.FindStringSubmatch(readFile(t, file(scope, "start-1")))
		if m == nil {
			t.Fatalf("%s started no task: %s", scope, readFile(t, file(scope, "start-1")))
		}
		ids[scope] = m[1]
	}
	// The sweep takes tasks in the order of their IDs, and the disabled
	// scope's must come before the other's.
	off, on := "alpha", "beta"
	if ids[on] < ids[off] {
		off, on = on, off
	}
	dir := filepath.Join(d.state, "executors", "claude-code", "tasks", ids[off])
	apply := func(disabled string) {
		t.Helper()
		current, err := d.c.Config(ctx)
		if err != nil {
			t.Fatal(err)
		}
		next := tasksConfig(d.root, binary, disabled, scopes...)
		v, err := d.c.ValidateConfig(ctx, next)
		if err != nil || !v.Valid {
			t.Fatalf("validate: %+v %v", v, err)
		}
		if _, err := d.c.ApplyConfig(ctx, next, v.CandidateHash, current.Generation, "disable-"+disabled+"-"+current.Generation); err != nil {
			t.Fatal(err)
		}
	}
	// round ends the other scope's task and waits until its Work has woken,
	// read the log and parked on another task. A task's end is swept as it
	// happens, so each round is at least one sweep of every task.
	turn := 1
	round := func() {
		t.Helper()
		set(on, fmt.Sprint("go-", turn), "")
		turn++
		log := file(on, fmt.Sprint("log-", turn))
		d.until(on+" woken by its task", 30*time.Second, func() bool { return exists(log) })
		if got, want := readFile(t, log), fmt.Sprintf("built %d\n", turn-1); got != want {
			t.Fatalf("%s read the log %q, want %q", on, got, want)
		}
		parked(on, turn)
	}

	apply(off)
	for range 3 {
		round()
	}
	if exists(file(off, "stopped-1")) || exists(filepath.Join(dir, "stop.json")) || exists(filepath.Join(dir, "exit")) {
		t.Fatal("the disabled scope's task was stopped")
	}
	// It ends there, and its end and its log wait for the scope.
	set(off, "go-1", "")
	d.until("the disabled scope's task to end", 30*time.Second, func() bool { return exists(filepath.Join(dir, "exit")) })
	round()
	round()
	if got := state(off); got != "waiting" {
		t.Fatalf("the disabled scope's Work is %s", got)
	}
	if got := readFile(t, filepath.Join(dir, "log")); got != "built 1\n" {
		t.Fatalf("the disabled scope's log %q", got)
	}

	set(off, "mode", "task-read")
	apply("")
	round()
	d.until("the enabled scope's Work woken by its task", 30*time.Second, func() bool { return exists(file(off, "log-2")) })
	if got := readFile(t, file(off, "log-2")); got != "built 1\n" {
		t.Fatalf("the woken Work read the log %q", got)
	}
	if in := readFile(t, file(off, "stdin")); !strings.Contains(in, "Task t1 succeeded") || strings.Count(in, "### Task ") != 1 {
		t.Fatalf("the woken Work was told:\n%s", in)
	}
}

// TestClaudeCodeTasksEndWithTheirWork runs the claude-code package over the
// protocol, on a real store: in a scope the package can read, the sweep still
// stops and then releases the task of Work that completed, and of Work that
// is gone. The control is one of Work that is neither.
func TestClaudeCodeTasksEndWithTheirWork(t *testing.T) {
	e := newExtEnv(t)
	bridge, err := claudecodeext.New()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Cleanup(func() {
		if err := reapUnder(dir); err != nil {
			t.Error(err)
		}
	})
	claude := filepath.Join(dir, "claude")
	if err := os.WriteFile(claude, []byte(gatedClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "task.sh")
	if err := os.WriteFile(script, []byte(taskScript), 0o600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(e.state, "executors", claudecodeext.Name)
	o := e.options(claudecodeext.Name)
	o.Configure = func() protocol.ConfigureParams { return protocol.ConfigureParams{Generation: "generation-1"} }
	o.ExecutorDirs = map[string]string{claudecodeext.Name: state}
	r := e.load(e.install(bridge.Extension().Manifest, daemonBinary(t)), e.deps(), o)
	x, ok := r.Executor(claudecodeext.Name)
	if !ok {
		t.Fatal("the package declares no executor")
	}
	var begin func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error)
	for _, op := range r.Registration().Operations {
		if op.Name == claudecode.OpTaskStart {
			begin = op.Handler
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	transact := func(fn func(storage.Tx) error) {
		t.Helper()
		if err := e.store.Transact(ctx, storage.Guard{Now: e.clock.Now()}, fn); err != nil {
			t.Fatal(err)
		}
	}

	// Each Work's turn starts a task and ends.
	works := []domain.ID{"work-done", "work-gone", "work-live"}
	ids := map[domain.ID]string{}
	fake := func(work domain.ID, name string) string { return filepath.Join(dir, string(work), name) }
	for _, work := range works {
		id := "run-" + work
		gate := fake(work, "gate")
		if err := os.Mkdir(filepath.Dir(gate), 0o700); err != nil {
			t.Fatal(err)
		}
		e.putAttempt(work, id, 1)
		transact(func(tx storage.Tx) error { return tx.SetEventScope("trigger-"+id, extensionScope) })
		lease := e.claim(id)
		cfg, _ := json.Marshal(map[string]any{"binary": claude, "playbook": "-",
			"env": map[string]string{"GATE": gate, "NOTE": "ok", "FAKE_DIR": filepath.Dir(gate), "CLAUDE_CONFIG_DIR": filepath.Join(dir, "config")}})
		h, err := x.Run(ctx, extension.RunRequest{Work: domain.Work{ID: work, ScopeID: extensionScope, Kind: "fixture.item", State: domain.WorkRunning},
			Execution: domain.Execution{ID: id, WorkID: work, Attempt: 1, State: domain.ExecutionRunning, Lease: domain.Lease{Owner: lease.Owner, Epoch: lease.Epoch}},
			Trigger:   domain.Event{ID: "trigger-" + id, Type: "fixture.changed"}, Context: extension.ExecutionContext{Config: domain.Payload{Data: cfg}},
			PersistRecovery: func(domain.Payload) error { return nil }})
		if err != nil {
			t.Fatal(err)
		}
		if err := waitForFile(gate + ".started"); err != nil {
			t.Fatal(err)
		}
		// The task is the script itself. Linux's sh -c would keep a shell over
		// it, which a stop ends at once, so the task's end could be recorded
		// before the script's own trap had said that it was stopped.
		in, _ := json.Marshal(map[string]string{"command": "exec sh " + script + " 1"})
		out, err := begin(ctx, extension.Authority{ScopeID: extensionScope, WorkID: work, ExecutionID: id, Lease: lease, TriggerID: "trigger-" + id}, domain.Payload{Data: in})
		if err != nil {
			t.Fatal(err)
		}
		var started struct{ Task string }
		if err := json.Unmarshal(out.Data, &started); err != nil || started.Task == "" {
			t.Fatalf("started %s: %v", out.Data, err)
		}
		ids[work] = started.Task
		if err := waitForFile(fake(work, "running-1")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(gate, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	transact(func(tx storage.Tx) error {
		w, err := tx.Work("work-done")
		if err != nil {
			return err
		}
		w.State = domain.WorkCompleted
		if err := tx.PutWork(w, w.Revision); err != nil {
			return err
		}
		// No store deletes Work yet, so this one's task names Work that
		// was never there.
		raw, err := tx.Get(claudecodeext.Name, "task/"+ids["work-gone"])
		if err != nil {
			return err
		}
		return tx.Put(claudecodeext.Name, "task/"+ids["work-gone"], []byte(strings.Replace(string(raw), `"work":"work-gone"`, `"work":"work-never"`, 1)))
	})

	kept := func() map[domain.ID]bool {
		out := map[domain.ID]bool{}
		transact(func(tx storage.Tx) error {
			clear(out)
			for work, id := range ids {
				if _, err := tx.Get(claudecodeext.Name, "task/"+id); err == nil {
					out[work] = true
				}
			}
			return nil
		})
		return out
	}
	if !eventually(20*time.Second, func() bool {
		if _, err := r.RunTask(ctx, claudecodeext.Name+"-tasks"); err != nil {
			t.Fatal(err)
		}
		k := kept()
		return !k["work-done"] && !k["work-gone"]
	}) {
		t.Fatalf("tasks kept: %v", kept())
	}
	for _, work := range works[:2] {
		if !exists(fake(work, "stopped-1")) {
			t.Errorf("%s's task wasn't stopped", work)
		}
		if exists(filepath.Join(state, "tasks", ids[work])) {
			t.Errorf("%s's task files were kept", work)
		}
		ev, found := eventByDelivery(t, e.store, e.clock.Now(), "task/"+ids[work]+"/ended")
		if !found || !strings.Contains(string(ev.Event.Data.Data), `"outcome":"stopped"`) {
			t.Errorf("%s's task end: %v %s", work, found, ev.Event.Data.Data)
		}
	}
	if !kept()["work-live"] || exists(fake("work-live", "stopped-1")) {
		t.Error("the task of Work that isn't over was stopped or released")
	}
}
