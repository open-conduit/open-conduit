package integration_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensiontest"
)

// TestDaemonStartsWorkAsAContainerIsFreed (#1294): Work an installed
// provider refused because its only place was in use starts as the run in it
// ends, in the order it arrived. The provider says to come back in an hour, so
// the hold's own time never comes.
func TestDaemonStartsWorkAsAContainerIsFreed(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a daemon")
	}
	dir := t.TempDir()
	gate, order := filepath.Join(dir, "gate"), filepath.Join(dir, "order")
	cfg, err := json.Marshal(map[string]any{"version": 1, "connections": []any{}, "settings": map[string]any{"retry_delays_seconds": []int{}},
		"scopes": []any{map[string]any{"id": "pool", "name": "Pool",
			"authorization": map[string]any{"connections": []any{}, "operations": []any{}, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "run", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": []any{}, "secret_names": []any{},
				"config":    map[string]any{"command": `echo "$OS_WORK_ID" >> "$ORDER"; while [ ! -e "$GATE" ]; do sleep 0.05; done`, "env": map[string]string{"GATE": gate, "ORDER": order}},
				"container": map[string]any{"provider": "onepool", "config": map[string]any{"image": "example.test/pool@sha256:" + strings.Repeat("a", 64)}}}},
			"routes": []any{map[string]any{"name": "incoming", "handler": "manual", "binding": "run", "active_policy": "queue", "config": map[string]any{}}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	d := extensiontest.Daemon(t, extensiontest.Package("testdata/onepool"), extensiontest.Options{Config: cfg})
	ctx := context.Background()
	var works []string
	for _, name := range []string{"first", "second", "third"} {
		w, err := d.Client().CreateWork(ctx, client.WorkRequest{ScopeID: "pool", Kind: "pool.work", Binding: "run"}, name)
		if err != nil {
			t.Fatal(err)
		}
		works = append(works, w.Work.ID)
		if name == "first" {
			d.Until("the first to take the place", extensiontest.Deadline, func() bool { return exists(order) })
			continue
		}
		d.Until(name+" to be held for capacity", extensiontest.Deadline, func() bool {
			w, err := d.Client().Work(ctx, w.Work.ID)
			return err == nil && w.Hold != nil && strings.HasPrefix(w.Hold.Reason, "Waiting for container capacity: the only place is in use. Next try at ")
		})
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, id := range works {
		d.WaitWork(id, "completed")
	}
	if got := strings.Fields(readFile(t, order)); !slices.Equal(got, works) {
		t.Fatalf("started %v, want %v", got, works)
	}
}
