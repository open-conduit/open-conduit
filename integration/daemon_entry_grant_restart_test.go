package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// TestDaemonRestartsOnAnEntrysToolset restarts a daemon on shared state whose
// stored config grants an mcp-http entry's toolset (#2016). Only the mcp
// package can say what the entry declares, and it isn't running when the
// daemon first checks the stored config. The restarted daemon serves it, and
// its agent calls the entry's tool.
func TestDaemonRestartsOnAnEntrysToolset(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	ctx := context.Background()
	lookup := map[string]any{"name": "lookup", "description": "Look up a page.", "inputSchema": map[string]any{"type": "object"}}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&m)
		if len(m.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "wiki", "version": "1"}}
		switch m.Method {
		case "tools/list":
			result = map[string]any{"tools": []any{lookup}}
		case "tools/call":
			result = map[string]any{"content": []any{map[string]string{"type": "text", "text": "the page on llamas"}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
	}))
	defer remote.Close()

	d := newDrill(t)
	shared := filepath.Join(d.root, "shared.db")
	script := `os call mcp.wiki.lookup --data '{}' --request-id lookup > "$DRILL_DIR/lookup.$OS_TRIGGER_TYPE" 2>&1
os outcome completed --summary done --request-id done >/dev/null`
	ops := []string{"declare_outcome", "@mcp.wiki.tools"}
	cfg, err := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{1}}, "connections": []any{},
		"scopes": []any{map[string]any{"id": "drill", "name": "Drill",
			"authorization": map[string]any{"connections": []any{}, "operations": ops, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "run", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": ops, "secret_names": []any{},
				"config": map[string]any{"command": script, "env": map[string]string{"DRILL_DIR": d.root}}}},
			"routes": []any{map[string]any{"name": "incoming", "handler": "manual", "binding": "run", "active_policy": "queue", "config": map[string]any{}}},
			"extensions": []any{map[string]any{"name": "wiki", "type": "mcp-http", "secret_names": []any{}, "config": map[string]any{"url": remote.URL + "/mcp",
				"tools": []any{map[string]any{"name": "lookup", "description": lookup["description"], "input_schema": lookup["inputSchema"]}}}}},
			"secret_refs": map[string]any{},
		}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}

	// calls has the agent of the serving daemon i call the entry's tool.
	calls := func(i *instanceDaemon, event string) {
		t.Helper()
		if _, err := i.c.SubmitEvent(ctx, client.EventRequest{ScopeID: "drill", Type: event, DeliveryID: event, CorrelationKey: &client.Key{Source: "drill", ExternalID: event}}, event); err != nil {
			t.Fatal(err)
		}
		var out []byte
		waitFor(t, "the tool's answer for "+event, func() bool {
			out, _ = os.ReadFile(filepath.Join(d.root, "lookup."+event))
			return len(out) > 0
		})
		if !strings.Contains(string(out), "the page on llamas") {
			t.Fatalf("%s: the entry's tool answered %s", event, out)
		}
	}
	first := startInstance(t, d, "a", shared)
	waitFor(t, "the first daemon serving", first.serving)
	calls(first, "drill.before")
	stored := activeGeneration(t, shared)
	if err := first.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first.exited:
	case <-time.After(45 * time.Second):
		t.Fatal("the first daemon kept running")
	}

	second := startInstance(t, d, "a", shared)
	waitFor(t, "the restarted daemon serving", func() bool {
		select {
		case <-second.exited:
			t.Fatalf("the restarted daemon exited:\n%s", second.log())
		default:
		}
		return second.serving()
	})
	calls(second, "drill.after")
	if got := activeGeneration(t, shared); got != stored {
		t.Fatalf("the restart changed the generation from %d to %d", stored, got)
	}
}
