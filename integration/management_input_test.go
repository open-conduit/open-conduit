package integration_test

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// A request an operator can put right says which field is wrong and what one
// that works looks like, over HTTP and from the CLI, and what it suggests is
// accepted (#1516, #1340).
func TestManagementRefusalNamesTheField(t *testing.T) {
	h, api := requiredHarness(t)
	work := func(change map[string]any) map[string]any {
		body := map[string]any{"scope_id": "ops", "kind": "manual.task", "binding": "run"}
		for k, v := range change {
			body[k] = v
		}
		return body
	}
	event := func(change map[string]any) map[string]any {
		body := map[string]any{"scope_id": "ops", "type": "operator.reply", "delivery_id": "names-the-field", "correlation_key": map[string]any{"source": "ops", "external_id": "k"}}
		for k, v := range change {
			body[k] = v
		}
		return body
	}
	task := map[string]any{"task": "Fix the login test"}
	created := api.send("POST", "/v1/work", work(map[string]any{"context": map[string]any{"schema": "operator.task.v1", "data": task}}), "")
	if created.status != 201 {
		t.Fatalf("the Work the messages suggest: %d %s", created.status, created.raw)
	}
	if r := api.send("POST", "/v1/events", event(map[string]any{"data": map[string]any{"schema": "operator.task.v1", "data": task}}), ""); r.status != 201 {
		t.Fatalf("the Event the messages suggest: %d %s", r.status, r.raw)
	}
	wake := "/v1/work/" + url.PathEscape("manual/any") + "/wake"
	for _, c := range []struct {
		name, path string
		body       map[string]any
		want       []string
	}{
		{"a kind without a dot", "/v1/work", work(map[string]any{"kind": "check"}), []string{"kind must", "manual.task"}},
		{"a kind with a space", "/v1/work", work(map[string]any{"kind": "manual.my task"}), []string{"kind must", "no spaces"}},
		{"a kind ending in a dot", "/v1/work", work(map[string]any{"kind": "manual."}), []string{"kind must", "manual.task"}},
		{"no kind", "/v1/work", work(map[string]any{"kind": ""}), []string{"kind must", "manual.task"}},
		{"no scope", "/v1/work", work(map[string]any{"scope_id": ""}), []string{"scope_id is required"}},
		{"no binding", "/v1/work", work(map[string]any{"binding": ""}), []string{"binding is required"}},
		{"a binding the scope hasn't", "/v1/work", work(map[string]any{"binding": "nope"}), []string{"binding names none"}},
		{"context data without a schema", "/v1/work", work(map[string]any{"context": map[string]any{"data": task}}), []string{"context.schema is required", "operator.task.v1"}},
		{"a context schema without a dot", "/v1/work", work(map[string]any{"context": map[string]any{"schema": "task", "data": task}}), []string{"context.schema must", "operator.task.v1"}},
		{"a context schema without data", "/v1/work", work(map[string]any{"context": map[string]any{"schema": "operator.task.v1"}}), []string{"context.data is required"}},
		{"an Event type without a dot", "/v1/events", event(map[string]any{"type": "reply"}), []string{"type must", "operator.reply"}},
		{"a core Event type", "/v1/events", event(map[string]any{"type": "core.reply"}), []string{"type can't begin with core."}},
		{"no delivery ID", "/v1/events", event(map[string]any{"delivery_id": ""}), []string{"delivery_id must"}},
		{"Event data without a schema", "/v1/events", event(map[string]any{"data": map[string]any{"data": task}}), []string{"data.schema is required", "operator.task.v1"}},
		{"wake data without a schema", wake, map[string]any{"type": "operator.reply", "delivery_id": "w", "correlation_key": map[string]any{"source": "ops", "external_id": "k"}, "data": map[string]any{"data": task}}, []string{"data.schema is required"}},
		{"a wake without a key", wake, map[string]any{"type": "operator.reply", "delivery_id": "w"}, []string{"correlation_key is required"}},
	} {
		r := api.send("POST", c.path, c.body, "")
		if r.status != 422 || r.code != "invalid_request" {
			t.Errorf("%s: %d %s", c.name, r.status, r.raw)
		}
		for _, want := range c.want {
			if !strings.Contains(string(r.raw), want) {
				t.Errorf("%s: %s doesn't say %q", c.name, r.raw, want)
			}
		}
	}

	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--kind", "check"}, "kind must have a namespace before a dot and no spaces, such as manual.task"},
		{[]string{"--kind", "manual.task", "--data", `{"task":"x"}`}, "context.schema is required with context.data"},
	} {
		if _, errOut, code := h.cli(append([]string{"work", "create", "--scope", "ops", "--binding", "run"}, c.args...)...); code != 1 || !strings.Contains(errOut, c.want) {
			t.Errorf("work create %v: exit %d: %s", c.args, code, errOut)
		}
	}
	h.mustCLI(nil, "work", "create", "--scope", "ops", "--binding", "run", "--kind", "manual.task")
}

// An agent's toolbelt call says the same of the payload it carries.
func TestToolbeltRefusalNamesTheField(t *testing.T) {
	h := newToolbeltHarness(t, "persistent")
	data := domain.Payload{Data: []byte(`{"task":"Fix the login test"}`)}
	for want, call := range map[string]extension.ToolCall{
		"context.schema is required": {Operation: extension.CreateWork, Child: &domain.Work{Kind: "fixture.child", Context: data}},
		"data.schema is required":    {Operation: extension.Emit, Event: &domain.Event{Type: "fixture.changed.v1", DeliveryID: "unschemed", Data: data}},
	} {
		_, err := h.belt.Call(context.Background(), h.token, call)
		var input *runtime.InputError
		if !errors.As(err, &input) || !errors.Is(err, storage.ErrInvalid) || !strings.Contains(input.Reason, want) {
			t.Errorf("%s: %v, want %q", call.Operation, err, want)
		}
	}
}
