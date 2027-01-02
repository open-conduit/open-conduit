package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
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
	if r := api.send("POST", "/v1/events", event(map[string]any{"delivery_id": "suggested", "data": map[string]any{"schema": "operator.task.v1", "data": task}}), ""); r.status != 201 {
		t.Fatalf("the Event the messages suggest: %d %s", r.status, r.raw)
	}
	wake := "/v1/work/" + url.PathEscape("manual/any") + "/wake"

	// What only storage refuses. The longest and deepest it takes is accepted.
	long, nul := strings.Repeat("k", storage.MaxTextBytes+1), "a\x00b"
	longName := "manual." + strings.Repeat("k", storage.MaxTextBytes-len("manual."))
	nested := func(depth int) map[string]any {
		return map[string]any{"schema": "operator.task.v1", "data": json.RawMessage(strings.Repeat("[", depth) + strings.Repeat("]", depth))}
	}
	key := func(source, id string) map[string]any { return map[string]any{"source": source, "external_id": id} }
	keys := func(k ...any) map[string]any { return map[string]any{"correlation_keys": k} }
	if r := api.send("POST", "/v1/work", work(map[string]any{"kind": longName, "context": nested(storage.MaxPayloadDepth - 2), "correlation_keys": []any{key("ops", long[1:])}}), ""); r.status != 201 {
		t.Fatalf("Work at the bounds: %d %s", r.status, r.raw)
	}
	if r := api.send("POST", "/v1/events", event(map[string]any{"type": longName, "delivery_id": "at-the-bounds", "data": nested(storage.MaxPayloadDepth), "correlation_key": key(long[1:], "k")}), ""); r.status != 201 {
		t.Fatalf("an Event at the bounds: %d %s", r.status, r.raw)
	}
	waiting := waitingWork(t, h, api, work(keys(key("ops", "waits"))))
	wakeWaiting := "/v1/work/" + url.PathEscape(waiting) + "/wake"
	rebind := "/v1/work/" + url.PathEscape(readyWork(t, api, work(nil))) + "/rebind"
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
		{"a rebind to a binding the scope hasn't", rebind, map[string]any{"binding": "nope"}, []string{"binding names none"}},
		{"a wake with a key the Work hasn't", wakeWaiting, map[string]any{"type": "operator.reply", "delivery_id": "w", "correlation_key": key("ops", "other")}, []string{"correlation_key is none of the Work's"}},
		{"a wake with a type too long", wakeWaiting, map[string]any{"type": "manual." + long, "delivery_id": "w", "correlation_key": key("ops", "waits")}, []string{"type must be at most 1024 bytes"}},
		{"a Work key without a source", "/v1/work", work(keys(key("ops", "a"), key("", "b"))), []string{"correlation_keys[1] must have both"}},
		{"a Work key without an external ID", "/v1/work", work(keys(key("ops", ""))), []string{"correlation_keys[0] must have both"}},
		{"the same Work key twice", "/v1/work", work(keys(key("ops", "a"), key("ops", "a"))), []string{"correlation_keys[1] repeats"}},
		{"a Work key too long", "/v1/work", work(keys(key("ops", long))), []string{"correlation_keys[0].external_id must be at most 1024 bytes"}},
		{"a Work key with a NUL", "/v1/work", work(keys(key(nul, "a"))), []string{"correlation_keys[0].source must", "no NUL"}},
		{"a kind too long", "/v1/work", work(map[string]any{"kind": "manual." + long}), []string{"kind must be at most 1024 bytes"}},
		{"a kind with a NUL", "/v1/work", work(map[string]any{"kind": "manual." + nul}), []string{"kind must", "no NUL"}},
		{"a context too deep", "/v1/work", work(map[string]any{"context": nested(storage.MaxPayloadDepth - 1)}), []string{"context.data must nest at most 510"}},
		{"an Event key without a source", "/v1/events", event(map[string]any{"correlation_key": key("", "k")}), []string{"correlation_key must have both"}},
		{"an Event key without an external ID", "/v1/events", event(map[string]any{"correlation_key": key("ops", "")}), []string{"correlation_key must have both"}},
		{"an Event key too long", "/v1/events", event(map[string]any{"correlation_key": key(long, "k")}), []string{"correlation_key.source must be at most 1024 bytes"}},
		{"an Event type too long", "/v1/events", event(map[string]any{"type": "manual." + long}), []string{"type must be at most 1024 bytes"}},
		{"a delivery ID with a NUL", "/v1/events", event(map[string]any{"delivery_id": nul}), []string{"delivery_id must", "no NUL"}},
		{"Event data too deep", "/v1/events", event(map[string]any{"data": nested(storage.MaxPayloadDepth + 1)}), []string{"data.data must nest at most 512"}},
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

// readyWork is the ID of new Work made with body.
func readyWork(t *testing.T, api *rawAPI, body map[string]any) string {
	t.Helper()
	r := api.send("POST", "/v1/work", body, "")
	var out struct {
		Work struct {
			ID string `json:"id"`
		} `json:"work"`
	}
	if r.status != 201 || json.Unmarshal(r.data, &out) != nil {
		t.Fatalf("POST /v1/work: %d %s", r.status, r.raw)
	}
	return out.Work.ID
}

// waitingWork is readyWork whose first turn has ended waiting for a reply.
func waitingWork(t *testing.T, h *managementHarness, api *rawAPI, body map[string]any) string {
	t.Helper()
	ctx := context.Background()
	id := readyWork(t, api, body)
	a, err := h.scheduler.Start(ctx, domain.ID(id))
	if err != nil {
		t.Fatal(err)
	}
	token := <-h.tokens
	<-h.secrets
	if _, err = h.execClient(token, token).ToolbeltCall(ctx, client.ToolCall{Operation: "wait", Input: json.RawMessage(`{"match":{"types":["operator.reply"]},"timeout_seconds":3600}`)}); err != nil {
		t.Fatal(err)
	}
	if err = h.scheduler.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}); err != nil {
		t.Fatal(err)
	}
	return id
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
