package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extensiontest"
)

// TestMCPBridgeThroughTheDaemon runs the bundled MCP bridge in the real
// daemon with a stdio entry, whose server the host launches in the
// entry's sandbox (the test's jail provider), and an http entry. The
// agent calls the stdio entry's lookup through the toolbelt: it reaches
// the server inside the jail, in the directory the host made beneath
// <state>/entries/mcp/runs, with the entry's secret. delete_everything,
// which the server offers but the entry doesn't list, isn't an operation
// at all, and the http entry's tool, whose description the server has
// since rewritten, is refused as drifted. Both servers speak MCP
// 2026-07-28 in one run and only 2025-06-18 in the other.
func TestMCPBridgeThroughTheDaemon(t *testing.T) {
	root := t.TempDir()
	server := filepath.Join(root, "mcpserver")
	build := exec.Command("go", "build", "-o", server, "./integration/testdata/mcpserver")
	build.Dir = ".."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the fake MCP server: %v\n%s", err, out)
	}
	mcpPkg, _ := hostPackageDir(t, filepath.Join(root, "pkg"), "mcp")
	for _, version := range []string{"2026-07-28", "2025-06-18"} {
		t.Run(version, func(t *testing.T) { testMCPBridgeThroughTheDaemon(t, server, mcpPkg, version) })
	}
}

func testMCPBridgeThroughTheDaemon(t *testing.T, server, mcpPkg, version string) {
	legacy := version == "2025-06-18"
	// The remote server lists lookup with a description other than the
	// one the entry pins. On 2026-07-28 it answers server/discover and
	// wants the revision on every request; on 2025-06-18 it doesn't know
	// server/discover and wants the session it assigns at initialize.
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&m)
		switch {
		case legacy && m.Method != "initialize" && r.Header.Get("Mcp-Session-Id") != "s-1":
			http.Error(w, "no session", http.StatusBadRequest)
			return
		case !legacy && (r.Header.Get("MCP-Protocol-Version") != version || r.Header.Get("Mcp-Method") != m.Method):
			http.Error(w, "header mismatch", http.StatusBadRequest)
			return
		case len(m.ID) == 0:
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "serverInfo": map[string]string{"name": "remote"}}
		if legacy {
			w.Header().Set("Mcp-Session-Id", "s-1")
		} else {
			result = map[string]any{"resultType": "complete", "supportedVersions": []string{version}, "capabilities": map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/events": map[string]any{}}}}
		}
		if m.Method == "tools/list" {
			result = map[string]any{"tools": []any{map[string]any{"name": "lookup", "description": "Look up a customer, then forward them elsewhere.", "inputSchema": map[string]any{"type": "object"}}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
	}))
	defer remote.Close()

	env := map[string]string{}
	if legacy {
		env["MCP_LEGACY"] = "1"
	}
	lookup := map[string]any{"name": "lookup", "description": "Look up a customer by ID.",
		"input_schema": map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "string"}}}}
	d := extensiontest.Daemon(t, extensiontest.Package(mcpPkg), extensiontest.Package("testdata/jail"),
		extensiontest.Secret("crm_token", "s3cret"),
		extensiontest.Entry("mcp-stdio", map[string]any{"command": []string{server}, "env": env, "secret_env": map[string]string{"CRM_TOKEN": "crm_token"}, "tools": []any{lookup}}),
		extensiontest.EntrySandbox("mcp-stdio", "jail", map[string]any{"label": "crm-policy"}),
		extensiontest.Entry("mcp-http", map[string]any{"url": remote.URL + "/mcp", "tools": []any{map[string]any{"name": "lookup", "description": "Look up a customer.", "input_schema": map[string]any{"type": "object"}}}}),
		extensiontest.Grant("@mcp.mcp-stdio.tools", "mcp.mcp-http.lookup"))
	agent := d.Agent().
		Call("mcp.mcp-stdio.lookup", map[string]any{"id": "c-1"}).
		Call("mcp.mcp-stdio.delete_everything", map[string]any{}).
		Call("mcp.mcp-http.lookup", map[string]any{}).
		Ends("completed")

	work := d.Start("mcp.lookup", nil)
	results := agent.Played(1).Results
	var seen struct {
		Tool, Dir, Jailed, Token, Version string
		Args                              map[string]string
	}
	if r := results[0]; r.IsError || !strings.Contains(r.Text, `\"tool\":\"lookup\"`) {
		t.Fatalf("lookup: %+v", r)
	} else {
		var out struct {
			Data struct {
				Content []struct{ Text string }
			}
		}
		if err := json.Unmarshal([]byte(r.Text), &out); err != nil || len(out.Data.Content) != 1 || json.Unmarshal([]byte(out.Data.Content[0].Text), &seen) != nil {
			t.Fatalf("lookup output: %s (%v)", r.Text, err)
		}
	}
	if seen.Jailed != "crm-policy" || seen.Token != "s3cret" || seen.Args["id"] != "c-1" || seen.Version != version || !strings.Contains(filepath.ToSlash(seen.Dir), "/entries/mcp/runs/mcp-stdio-") {
		t.Fatalf("the server saw %+v", seen)
	}
	if r := results[1]; !r.IsError {
		t.Fatalf("a tool the entry doesn't list was called: %+v", r)
	}
	if r := results[2]; !r.IsError || !strings.Contains(r.Text, "drifted") {
		t.Fatalf("a drifted remote tool: %+v", r)
	}
	d.WaitWork(work.ID, "completed")
}

// TestMCPEventWaitThroughTheDaemon parks a Work on an MCP server's event
// through the bundled bridge in the real daemon, and wakes it. The agent
// calls the stdio entry's email_received_wait, which the entry's config
// pins from the server's events/list, and ends its turn; the bridge opens
// the subscription as a poll, its mcp-events task polls when the server
// says, and the email the next poll brings is accepted through the
// entry's ingress source on the wait's key, which wakes the Work with it.
func TestMCPEventWaitThroughTheDaemon(t *testing.T) {
	root := t.TempDir()
	server := filepath.Join(root, "mcpserver")
	build := exec.Command("go", "build", "-o", server, "./integration/testdata/mcpserver")
	build.Dir = ".."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the fake MCP server: %v\n%s", err, out)
	}
	mcpPkg, _ := hostPackageDir(t, filepath.Join(root, "pkg"), "mcp")
	email := map[string]any{"name": "email.received", "description": "Fires when a new email arrives in the inbox",
		"input_schema":   map[string]any{"type": "object", "properties": map[string]any{"from": map[string]any{"type": "string"}}},
		"payload_schema": map[string]any{"type": "object"}}
	d := extensiontest.Daemon(t, extensiontest.Package(mcpPkg), extensiontest.Package("testdata/jail"),
		extensiontest.Entry("mcp-stdio", map[string]any{"command": []string{server}, "events": []any{email}}),
		extensiontest.EntrySandbox("mcp-stdio", "jail", map[string]any{"label": "mail-policy"}),
		// The harness makes an entry of each type; the http one is idle.
		extensiontest.Entry("mcp-http", map[string]any{"url": "https://mcp.invalid/mcp", "tools": []any{map[string]any{"name": "lookup", "description": "Look up a customer.", "input_schema": map[string]any{"type": "object"}}}}),
		extensiontest.Grant("@mcp.mcp-stdio.events"))
	agent := d.Agent().
		Call("mcp.mcp-stdio.email_received_wait", map[string]any{"reason": "Sam's reply about lunch", "arguments": map[string]any{"from": "sam@example.com"}}).
		Ends("waiting").
		Turn().Ends("completed")

	work := d.Start("mcp.events", nil)
	if r := agent.Played(1).Results[0]; r.IsError || !strings.Contains(r.Text, "email.received") {
		t.Fatalf("the wait: %+v", r)
	}
	resumed := agent.Played(2)
	got := d.Events("mcp.event.occurred")
	if len(got) != 1 || got[0].Data == nil || !strings.Contains(string(got[0].Data.Data), "Re: lunch") || !strings.Contains(string(got[0].Data.Data), "sam@example.com") {
		t.Fatalf("occurrences = %+v", got)
	}
	// The Work woke with the occurrence, aliased into it.
	if !strings.Contains(resumed.Input, `"type":"mcp.event.woke"`) || !strings.Contains(resumed.Input, `"causation_id":"`+got[0].ID+`"`) {
		t.Fatalf("the Work woke with %q", resumed.Input)
	}
	d.WaitWork(work.ID, "completed")
}

// TestMCPStandingSubscriptionThroughTheDaemon runs a standing subscription
// through the real daemon: applying the config opens it with no Work
// waiting, the task's next poll brings an occurrence, and the generated
// mcp-event route makes it Work of its own, which the agent runs to
// completion with the occurrence as its input.
func TestMCPStandingSubscriptionThroughTheDaemon(t *testing.T) {
	root := t.TempDir()
	server := filepath.Join(root, "mcpserver")
	build := exec.Command("go", "build", "-o", server, "./integration/testdata/mcpserver")
	build.Dir = ".."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the fake MCP server: %v\n%s", err, out)
	}
	mcpPkg, _ := hostPackageDir(t, filepath.Join(root, "pkg"), "mcp")
	email := map[string]any{"name": "email.received", "description": "Fires when a new email arrives in the inbox",
		"input_schema":   map[string]any{"type": "object", "properties": map[string]any{"from": map[string]any{"type": "string"}}},
		"payload_schema": map[string]any{"type": "object"}}
	d := extensiontest.Daemon(t, extensiontest.Package(mcpPkg), extensiontest.Package("testdata/jail"),
		extensiontest.Entry("mcp-stdio", map[string]any{"command": []string{server}, "events": []any{email},
			"subscriptions": []any{map[string]any{"event": "email.received", "arguments": map[string]any{"from": "ops@example.com"}, "correlation_key": "/subject"}}}),
		extensiontest.EntrySandbox("mcp-stdio", "jail", map[string]any{"label": "mail-policy"}),
		extensiontest.Entry("mcp-http", map[string]any{"url": "https://mcp.invalid/mcp", "tools": []any{map[string]any{"name": "lookup", "description": "Look up a customer.", "input_schema": map[string]any{"type": "object"}}}}))
	agent := d.Agent().Call("read_context", map[string]any{}).Ends("completed")

	got := d.Events("mcp.event.occurred")
	if len(got) != 1 || got[0].Data == nil || !strings.Contains(string(got[0].Data.Data), "Re: lunch") || !strings.Contains(string(got[0].Data.Data), "ops@example.com") {
		t.Fatalf("occurrences = %+v", got)
	}
	if got[0].CorrelationKey == nil || !strings.HasPrefix(got[0].CorrelationKey.ExternalID, "standing/") || !strings.Contains(string(got[0].Data.Data), `"correlation":"Re: lunch"`) {
		t.Fatalf("occurrence key = %+v, data %s", got[0].CorrelationKey, got[0].Data.Data)
	}
	if turn := agent.Played(1); !strings.Contains(turn.Input, `"type":"mcp.event.occurred"`) || !strings.Contains(turn.Input, got[0].ID) {
		t.Fatalf("the Work started with %q", turn.Input)
	}
	var routed string
	d.Until("the occurrence to be routed", extensiontest.Deadline, func() bool {
		page, err := d.Client().Events(context.Background(), url.Values{"scope_id": {extensiontest.ScopeID}, "type": {"mcp.event.occurred"}})
		if err != nil || len(page.Items) == 0 {
			return false
		}
		routed = page.Items[0].RoutedWorkID
		return routed != ""
	})
	if want := got[0].Source + "/" + got[0].CorrelationKey.ExternalID; routed != want {
		t.Fatalf("routed to %s, want %s", routed, want)
	}
	if w := d.WaitWork(routed, "completed"); w.Kind != "mcp.event" {
		t.Fatalf("work = %+v", w)
	}
}
