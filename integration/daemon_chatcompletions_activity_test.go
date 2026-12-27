package integration_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensiontest"
)

// TestDaemonChatCompletionsActivity (#1517) reads the web view's activity of an
// agent on chat-completions, from the composed daemon and the installed
// package: what it was told, what it said, and the operation it called with the
// result, while the turn runs and once it has ended.
func TestDaemonChatCompletionsActivity(t *testing.T) {
	if testing.Short() {
		t.Skip("daemon with installed packages")
	}
	bins := packageBinaries(t)
	notesPkg, _ := assemble(t, t.TempDir(), bins["notes-extension"])
	chatPkg, _ := hostPackage(t, t.TempDir(), "chat-completions")

	// The model looks a note up, then ends its turn once gate is closed.
	asked, gate := make(chan struct{}), make(chan struct{})
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(raw), `"role":"tool"`) {
			_, _ = io.WriteString(w, strings.Replace(toolCalls(`{"id":"c1","type":"function","function":{"name":"notes_lookup","arguments":"{\"id\":\"n1\"}"}}`),
				`"content":null`, `"content":"I'll look the note up."`, 1))
			return
		}
		close(asked)
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, toolCalls(`{"id":"c1","type":"function","function":{"name":"declare_outcome","arguments":"{\"kind\":\"completed\",\"summary\":\"Read the note.\"}"}}`))
	}))
	t.Cleanup(model.Close)

	service := filepath.Join(t.TempDir(), "notes.json")
	if err := os.WriteFile(service, []byte(`{"notes":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ops := []string{"declare_outcome", "notes.lookup"}
	cfg, _ := json.Marshal(map[string]any{
		"version": 1, "settings": map[string]any{}, "connections": []any{},
		"scopes": []any{map[string]any{
			"id": "drill", "name": "Drill",
			"authorization": map[string]any{"connections": []any{}, "operations": ops, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "agent", "executor": "chat-completions", "requires": map[string]any{"toolbelt": "sdk"}, "operations": ops, "secret_names": []any{},
				"config": map[string]any{"base_url": model.URL + "/v1", "model": "fake-model", "args": "Read the note the event names."}}},
			"routes":      []any{map[string]any{"name": "incoming", "handler": "manual", "binding": "agent", "active_policy": "queue", "config": map[string]any{}}},
			"extensions":  []any{map[string]any{"name": "notes", "type": "notes", "config": map[string]any{"service": service, "scope": "drill"}, "secret_names": []any{}}},
			"secret_refs": map[string]any{},
		}},
	})
	d := extensiontest.Daemon(t, extensiontest.Package(notesPkg), extensiontest.Package(chatPkg), extensiontest.Options{Config: cfg})
	browser, base := newBrowser(t, d.Client())
	if _, err := d.Client().SubmitEvent(context.Background(), client.EventRequest{ScopeID: "drill", Type: "drill.start", DeliveryID: "d1", CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit-d1"); err != nil {
		t.Fatal(err)
	}
	d.Until("the model asked for its second reply", extensiontest.Deadline, func() bool {
		select {
		case <-asked:
			return true
		default:
			return false
		}
	})
	runs, err := d.Client().Runs(context.Background(), url.Values{"scope_id": {"drill"}})
	if err != nil || len(runs.Items) != 1 {
		t.Fatalf("runs: %+v %v", runs.Items, err)
	}
	run := runs.Items[0]

	type activity struct {
		HTML  string `json:"html"`
		Live  bool   `json:"live"`
		Model string `json:"model"`
		Tools int    `json:"tools"`
	}
	view := func() (a activity) {
		t.Helper()
		resp, err := browser.Get(base + "/run/activity?" + url.Values{"run": {run.ID}}.Encode())
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if err := json.Unmarshal(raw, &a); err != nil {
			t.Fatalf("activity: %d %v\n%s", resp.StatusCode, err, raw)
		}
		return a
	}
	check := func(when string, a activity, live bool, tools int, want ...string) {
		t.Helper()
		missing := slices.DeleteFunc(want, func(s string) bool { return strings.Contains(a.HTML, s) })
		if a.Live != live || a.Tools != tools || a.Model != "fake-model" || len(missing) > 0 {
			t.Errorf("%s: live %v, %d tool calls, model %q, without %q:\n%s", when, a.Live, a.Tools, a.Model, missing, a.HTML)
		}
	}
	// The package has no such note, and its answer names the one asked for.
	said := []string{"Input to the executor", "Read the note the event names.", "drill.start", "I&#39;ll look the note up.", "notes.lookup", "n1"}
	check("while it runs", view(), true, 1, said...)
	close(gate)
	d.WaitWork(run.WorkID, "completed")
	check("once it has ended", view(), false, 2, append(said, "declare_outcome", "Read the note.")...)
}
