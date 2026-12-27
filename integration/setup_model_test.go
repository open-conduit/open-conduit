package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensiontest"
)

// setupModel is the model of a setup session's agent: it makes the tool calls
// it is given, one a reply, and keeps what each answered.
type setupModel struct {
	*httptest.Server
	t       *testing.T
	mu      sync.Mutex
	replies []string
	results map[string]string // by the call's ID
}

func newSetupModel(t *testing.T) *setupModel {
	m := &setupModel{t: t, results: map[string]string{}}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				ID      string `json:"tool_call_id"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &body)
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, msg := range body.Messages {
			if msg.Role == "tool" {
				m.results[msg.ID] = fmt.Sprint(msg.Content)
			}
		}
		reply := `{"error":{"message":"script exhausted"}}`
		if len(m.replies) > 0 {
			reply, m.replies = m.replies[0], m.replies[1:]
		}
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(m.Close)
	return m
}

// scope is a setup scope whose agent runs on the model. It is authorized for
// no connection.
func (m *setupModel) scope() map[string]any {
	ops := []string{"read_context", "wait", "declare_outcome", "setup.say", "setup.read", "setup.probe"}
	return map[string]any{
		"id": "setup", "name": "Setup",
		"authorization": map[string]any{"connections": []any{}, "operations": ops, "read_scopes": []any{}},
		"extensions":    []any{map[string]any{"name": "setup", "type": "setup", "config": map[string]any{}, "secret_names": []any{}}},
		"routes":        []any{map[string]any{"name": "setup", "handler": "setup", "binding": "agent", "active_policy": "inject", "unsupported_fallback": "queue", "error_fallback": "queue", "config": map[string]any{}}},
		"bindings": []any{map[string]any{"name": "agent", "executor": "chat-completions", "requires": map[string]any{"toolbelt": "sdk"}, "operations": ops, "secret_names": []any{},
			"config": map[string]any{"base_url": m.URL + "/v1", "model": "fake-a", "models": []string{"fake-a"}, "playbook": "-"}}},
	}
}

// setupCall is the reply that calls a tool.
func setupCall(id, name string, args map[string]any) string {
	raw, _ := json.Marshal(args)
	text, _ := json.Marshal(string(raw))
	return toolCalls(`{"id":"` + id + `","type":"function","function":{"name":"` + name + `","arguments":` + string(text) + `}}`)
}

// session runs a setup session that makes the calls and ends, and returns what
// each answered.
func (m *setupModel) session(d *extensiontest.Instance, calls ...string) map[string]string {
	m.t.Helper()
	m.mu.Lock()
	m.replies = append(calls, setupCall("done", "declare_outcome", map[string]any{"kind": "completed", "summary": "looked"}))
	m.mu.Unlock()
	res, err := d.Client().InvokeAction(context.Background(), client.ActionTarget{ScopeID: "setup"}, "setup", "start", "fake-a", "start")
	if err != nil {
		m.t.Fatal(err)
	}
	d.WaitWork(res.Event.RoutedWorkID, "completed")
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.results
}
