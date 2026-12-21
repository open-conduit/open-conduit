package integration_test

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensiontest"
)

// TestDaemonCodexNoteOnANewHost (#1107): a Codex turn ends with a handoff
// note, and its host goes, with its state directory and codex's home. A
// daemon on an empty state directory over the same store runs the Work's
// next turn on a new thread, from that note.
func TestDaemonCodexNoteOnANewHost(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	ctx := context.Background()
	d := newDrill(t)
	fake, err := extensiontest.FakeCodex(filepath.Join(d.root, "fake"),
		extensiontest.Turn{State: "review", Summary: "first", Handoff: "the tests are left to write"},
		extensiontest.Turn{State: "review", Summary: "second"})
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(d.root, "codex-home")
	cfg, _ := json.Marshal(map[string]any{
		"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{1}}, "connections": []any{},
		"scopes": []any{map[string]any{
			"id": "drill", "name": "Drill",
			"authorization": map[string]any{"connections": []any{}, "operations": []string{"read_context"}, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "agent", "executor": "codex", "requires": map[string]any{"toolbelt": "mcp"}, "operations": []string{"read_context"}, "secret_names": []any{},
				"config": map[string]any{"binary": fake.Path, "playbook": "-", "env": map[string]string{"CODEX_HOME": home}}}},
			"routes":      []any{map[string]any{"name": "incoming", "handler": "manual", "binding": "agent", "active_policy": "queue", "config": map[string]any{}}},
			"secret_refs": map[string]any{},
		}},
	})
	if err := os.WriteFile(d.config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(d.root, "shared.db")
	// turn submits an Event to i and waits for the Work to be handed back
	// after n turns.
	turn := func(i *instanceDaemon, n int, delivery string) extensiontest.TurnRecord {
		t.Helper()
		waitFor(t, "the daemon serving", i.serving)
		if _, err := i.c.SubmitEvent(ctx, client.EventRequest{ScopeID: "drill", Type: "drill.turn", DeliveryID: delivery, CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit-"+delivery); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the turn handed back", func() bool {
			works, err := i.c.Works(ctx, url.Values{"scope_id": {"drill"}})
			if err != nil || len(works.Items) != 1 {
				return false
			}
			xs, err := i.c.Executions(ctx, url.Values{"work_id": {works.Items[0].ID}})
			if err != nil || len(xs.Items) != n {
				return false
			}
			for _, x := range xs.Items {
				if x.State != "handoff" {
					return false
				}
			}
			return true
		})
		r, ok := fake.Turn(n)
		if !ok {
			t.Fatalf("turn %d has no record", n)
		}
		return r
	}

	a := startInstance(t, d, "a", shared)
	turn(a, 1, "one-1")
	if err := a.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	<-a.exited
	for _, dir := range []string{filepath.Join(a.state, "executors"), filepath.Join(a.state, "extensions"), home} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}

	second := turn(startInstance(t, d, "b", shared), 2, "one-2")
	if args := strings.Join(second.Args, " "); strings.Contains(args, "exec resume") {
		t.Fatalf("the lost thread was resumed: %s", args)
	}
	if !strings.Contains(second.Input, "## Handoff from your last session\n\nthe tests are left to write") || !strings.Contains(second.Input, "drill.turn") {
		t.Fatalf("the turn on the new host didn't start from the note:\n%s", second.Input)
	}
}
