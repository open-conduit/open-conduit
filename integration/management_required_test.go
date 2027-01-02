package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// requiredConfig is managementConfig with a second binding to rebind to,
// and a submitted include, web, under the scope teams.
const requiredConfig = `{
  "version": 1,
  "settings": {},
  "connections": [],
  "includes": [{"name": "web", "parent": "teams", "executors": ["fixture"]}],
  "scopes": [{
    "id": "ops", "name": "Operations",
    "authorization": {"connections": [], "operations": ["emit", "read_context", "declare_outcome", "create_work", "wait"], "read_scopes": []},
    "bindings": [
      {"name": "run", "executor": "fixture", "requires": {"toolbelt": "cli"}, "operations": ["emit", "read_context", "declare_outcome", "create_work", "wait"], "secret_names": ["api"], "config": {}},
      {"name": "spare", "executor": "fixture", "requires": {"toolbelt": "cli"}, "operations": ["read_context"], "secret_names": [], "config": {}}
    ],
    "routes": [{"name": "incoming", "handler": "manual", "binding": "run", "active_policy": "queue", "config": {}}],
    "secret_refs": {"api": "cmd:printf super-secret-value"}
  }, {"id": "teams", "name": "teams",
    "authorization": {"connections": [], "operations": ["emit", "read_context", "declare_outcome"], "read_scopes": []}}]
}`

// TestManagementRequiredFields checks the published description's request
// fields and success statuses against what the handlers do, for every
// operation that takes a body. A field marked required is one the handler
// refuses the request without: each request with only the required fields
// (and one of each group of alternatives) succeeds with the status the
// case expects, which the description lists, and leaving out any one of
// them is refused (4XX). The same holds inside each nested object, and
// for each alternative of a group. So a field marked required that the
// handler doesn't need, a needed one left unmarked and a status the
// description doesn't list each fail it; TestManagementRequiredFieldsControls
// shows that they do.
func TestManagementRequiredFields(t *testing.T) {
	h, api := requiredHarness(t)
	doc := managementDescription(t)
	ctx := context.Background()

	// work makes ready Work in ops, as POST /v1/work does.
	work := func() string {
		t.Helper()
		r := api.send("POST", "/v1/work", map[string]any{"scope_id": "ops", "kind": "fixture.work", "binding": "run"}, "")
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
	start := func(id string) runtime.Attempt {
		t.Helper()
		a, err := h.scheduler.Start(ctx, domain.ID(id))
		if err != nil {
			t.Fatal(err)
		}
		<-h.tokens
		<-h.secrets
		return a
	}
	// operator issues a credential, returning its ID and token.
	operator := func(name, role string) (string, string) {
		t.Helper()
		r := api.send("POST", "/v1/auth/operators", map[string]any{"name": name, "role": role}, "")
		var out struct {
			TokenID string `json:"token_id"`
			Token   string `json:"token"`
		}
		if r.status != 201 || json.Unmarshal(r.data, &out) != nil {
			t.Fatalf("POST /v1/auth/operators: %d %s", r.status, r.raw)
		}
		return out.TokenID, out.Token
	}
	// current is what a config apply needs: the active generation, and the
	// hash of the config the request carries, as validate gives it.
	cfg := map[string]any{}
	if err := json.Unmarshal([]byte(requiredConfig), &cfg); err != nil {
		t.Fatal(err)
	}
	cfgText, _ := json.Marshal(cfg)
	current := func(body map[string]any) {
		var c struct {
			Generation string `json:"generation"`
		}
		r := api.send("GET", "/v1/config", nil, "")
		_ = json.Unmarshal(r.data, &c)
		var v struct {
			Hash string `json:"candidate_hash"`
		}
		r = api.send("POST", "/v1/config/validate", map[string]any{"config": cfg}, "")
		_ = json.Unmarshal(r.data, &v)
		if _, ok := body["expected_generation"]; ok {
			body["expected_generation"] = c.Generation
		}
		if _, ok := body["candidate_hash"]; ok {
			body["candidate_hash"] = v.Hash
		}
	}
	fragment := map[string]any{}
	fragmentText := teamFragment("web")
	if err := json.Unmarshal(fragmentText, &fragment); err != nil {
		t.Fatal(err)
	}
	fragmentText, _ = json.Marshal(fragment)
	includeHash := func(body map[string]any) {
		var inc struct {
			Hash string `json:"hash"`
		}
		r := api.send("GET", "/v1/config/includes/web", nil, "")
		_ = json.Unmarshal(r.data, &inc)
		if _, ok := body["expected_hash"]; ok {
			body["expected_hash"] = inc.Hash
		}
	}
	names := 0
	freshName := func(body map[string]any) {
		if _, ok := body["name"]; ok {
			names++
			body["name"] = "ci-" + strconv.Itoa(names)
		}
	}
	// The same delivery for another key is a conflict, so each is its own.
	deliveries := 0
	freshDelivery := func(body map[string]any) {
		if _, ok := body["delivery_id"]; ok {
			deliveries++
			body["delivery_id"] = "note-" + strconv.Itoa(deliveries)
		}
	}
	key := map[string]any{"source": "ops", "external_id": "k-1"}
	wakeKey := map[string]any{"source": "ops", "external_id": "thread-1"}
	payload := map[string]any{"schema": "fixture.v1", "data": map[string]any{"n": 1}}

	var ran, attempt, live string
	var stopped runtime.Attempt
	var unrouted string
	cases := []func() requiredCase{
		func() requiredCase {
			return requiredCase{op: "POST /v1/events", want: 201, prepare: freshDelivery, sample: map[string]any{
				"scope_id": "ops", "type": "operator.noted", "delivery_id": "note-1", "correlation_key": map[string]any{"source": "ops", "external_id": "note"}, "data": payload,
			}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/work", want: 201, sample: map[string]any{
				"scope_id": "ops", "kind": "fixture.work", "binding": "run", "context": payload, "correlation_keys": []any{key},
			}}
		},
		// An attempt cancelled, then held Work with that attempt behind it
		// to attach to, released and retried.
		func() requiredCase {
			ran = work()
			stopped = start(ran)
			attempt = string(stopped.Lease.ExecutionID)
			return requiredCase{op: "POST /v1/executions/{id}/cancel", path: "/v1/executions/" + url.PathEscape(attempt) + "/cancel", want: 202, sample: map[string]any{"reason": "moot"}}
		},
		func() requiredCase {
			if err := h.scheduler.ConfirmStopped(ctx, stopped.Lease.ExecutionID, stopped.Lease.Epoch); err != nil {
				t.Fatal(err)
			}
			return requiredCase{op: "POST /v1/work/{id}/hold", path: workPath(ran, "hold"), want: 202, sample: map[string]any{"reason": "look"}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/work/{id}/attach", path: workPath(ran, "attach"), want: 200, sample: map[string]any{}}
		},
		// It ran on the host, not in a container: the request is read
		// whole and refused for the Work's state.
		func() requiredCase {
			return requiredCase{op: "POST /v1/work/{id}/container-attach", path: workPath(ran, "container-attach"), want: 409, sample: map[string]any{}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/work/{id}/container-detach", path: workPath(ran, "container-detach"), want: 200, sample: map[string]any{"ref": "attach-1"}}
		},
		// The stopped attempt's executor is the one asked to clear.
		func() requiredCase {
			return requiredCase{op: "POST /v1/work/{id}/clear-continuity", path: workPath(ran, "clear-continuity"), want: 202, sample: map[string]any{"reason": "afresh"}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/work/{id}/release", path: workPath(ran, "release"), want: 202, sample: map[string]any{"reason": "done"}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/work/{id}/retry", path: workPath(ran, "retry"), want: 202, sample: map[string]any{"reason": "again"}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/work/{id}/rebind", path: workPath(ran, "rebind"), want: 202, sample: map[string]any{"binding": "spare", "reason": "move"}}
		},
		func() requiredCase {
			h.executor.Caps.Interrupt = true
			live = work()
			start(live)
			return requiredCase{op: "POST /v1/work/{id}/interrupt", path: workPath(live, "interrupt"), want: 202, sample: map[string]any{"reason": "stop"}}
		},
		// Work waiting on its key for a reply: an Event of another type
		// is taken without waking it, so it waits on for the next.
		func() requiredCase {
			r := api.send("POST", "/v1/work", map[string]any{"scope_id": "ops", "kind": "fixture.work", "binding": "run", "correlation_keys": []any{wakeKey}}, "")
			var out struct {
				Work struct {
					ID string `json:"id"`
				} `json:"work"`
			}
			if r.status != 201 || json.Unmarshal(r.data, &out) != nil {
				t.Fatalf("POST /v1/work: %d %s", r.status, r.raw)
			}
			a, err := h.scheduler.Start(ctx, domain.ID(out.Work.ID))
			if err != nil {
				t.Fatal(err)
			}
			token := <-h.tokens
			<-h.secrets
			if _, err = h.execClient(token, token).ToolbeltCall(ctx, client.ToolCall{Operation: "wait", Input: json.RawMessage(`{"match":{"keys":[{"source":"ops","external_id":"thread-1"}],"types":["operator.reply"]},"timeout_seconds":3600}`)}); err != nil {
				t.Fatal(err)
			}
			if err = h.scheduler.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}); err != nil {
				t.Fatal(err)
			}
			return requiredCase{op: "POST /v1/work/{id}/wake", path: workPath(out.Work.ID, "wake"), want: 202, sample: map[string]any{
				"type": "operator.note", "delivery_id": "wake-1", "correlation_key": wakeKey, "data": payload,
			}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/work/{id}/cancel", path: workPath(work(), "cancel"), want: 202, sample: map[string]any{"reason": "moot"}}
		},
		func() requiredCase {
			ended := work()
			if r := api.send("POST", workPath(ended, "cancel"), map[string]any{"reason": "moot"}, ""); r.status != 202 {
				t.Fatalf("cancel: %d %s", r.status, r.raw)
			}
			return requiredCase{op: "POST /v1/work/{id}/erase", path: workPath(ended, "erase"), want: 200, sample: map[string]any{"shared": true}}
		},
		// An Event accepted but not yet routed, skipped, then routed again.
		func() requiredCase {
			now := h.clock.Now()
			if err := h.store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
				a, _, err := runtime.AcceptInTx(tx, "ops", domain.Event{ID: "fixture/unrouted", Type: "fixture.reported", Source: "fixture", DeliveryID: "unrouted-1", OccurredAt: now, ReceivedAt: now})
				unrouted = string(a.Event.ID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return requiredCase{op: "POST /v1/events/{id}/skip", path: "/v1/events/" + url.PathEscape(unrouted) + "/skip", want: 202, sample: map[string]any{"reason": "noise"}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/events/{id}/reroute", path: "/v1/events/" + url.PathEscape(unrouted) + "/reroute", want: 202, sample: map[string]any{"reason": "again"}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/scopes/{id}/reconcile", path: "/v1/scopes/ops/reconcile", want: 202, sample: map[string]any{}}
		},
		func() requiredCase { return traceCase(ran) },
		func() requiredCase {
			return requiredCase{op: "POST /v1/scopes/{id}/actions/{provider}/{action}", path: "/v1/scopes/ops/actions/fixture/note", want: 201, sample: map[string]any{"input": "yes"}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/work/{id}/actions/{provider}/{action}", path: workPath(ran, "actions/fixture/note"), want: 201, sample: map[string]any{"input": "yes"}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/config/validate", want: 200, sample: map[string]any{"config": cfg}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/config/apply", want: 200, prepare: current, sample: map[string]any{
				"config": cfg, "config_text": string(cfgText), "candidate_hash": "", "expected_generation": "",
			}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/config/includes/{id}/validate", path: "/v1/config/includes/web/validate", want: 200, sample: map[string]any{
				"fragment": fragment, "fragment_text": string(fragmentText),
			}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/config/includes/{id}/apply", path: "/v1/config/includes/web/apply", want: 200, prepare: includeHash, sample: map[string]any{
				"fragment": fragment, "fragment_text": string(fragmentText), "expected_hash": "",
			}}
		},
		func() requiredCase {
			return requiredCase{op: "PUT /v1/secrets/{id}", path: "/v1/secrets/fixture-one", want: 200, sample: map[string]any{"value": "v", "store": "file"}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/secrets/{id}/refresh", path: "/v1/secrets/fixture-one/refresh", want: 200, sample: map[string]any{}}
		},
		func() requiredCase {
			return requiredCase{op: "DELETE /v1/secrets/{id}", path: "/v1/secrets/fixture-one", want: 200, sample: map[string]any{}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/addresses/{id}/reveal", path: "/v1/addresses/" + url.PathEscape(revealedSource) + "/reveal", want: 200, sample: map[string]any{}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/probes/{probe}", path: "/v1/probes/fixture.look", want: 200, sample: map[string]any{
				"args": map[string]any{"url": "https://x.example"}, "secrets": map[string]any{"token": "stored:fixture-one"}, "scope_id": "ops",
			}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/sign-ins/{id}", path: "/v1/sign-ins/crm", want: 200, sample: map[string]any{
				"kind": "fixture.account", "args": map[string]any{"url": "https://x.example"}, "secrets": map[string]any{"client": "stored:fixture-one"},
				"redirect_uri": "https://app.example/back",
			}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/sign-ins/{id}/complete", path: "/v1/sign-ins/crm/complete", want: 200, sample: map[string]any{"query": "code=c&state=s"}}
		},
		func() requiredCase {
			return requiredCase{op: "DELETE /v1/sign-ins/{id}", path: "/v1/sign-ins/crm", want: 200, sample: map[string]any{}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/releases/install", want: 200, sample: map[string]any{"version": "1.0.0"}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/auth/operators", want: 201, prepare: freshName, sample: map[string]any{
				"name": "ci", "role": "view", "grants": []any{map[string]any{"scope": "ops", "role": "view"}}, "ttl": "1h",
			}}
		},
		func() requiredCase {
			id, token := operator("rotator", "operate")
			return requiredCase{op: "POST /v1/auth/rotate", want: 200, token: token, sample: map[string]any{"expected_token_id": id}}
		},
		func() requiredCase {
			id, _ := operator("leaver", "view")
			return requiredCase{op: "POST /v1/auth/revoke", want: 200, sample: map[string]any{"token_id": id, "reason": "left"}}
		},
		func() requiredCase {
			return requiredCase{op: "PUT /v1/auth/issuers/{id}", path: "/v1/auth/issuers/corp", want: 200, sample: map[string]any{
				"type": "fixture", "config": map[string]any{}, "groups": map[string]any{"eng": "view"},
				"grants": []any{map[string]any{"group": "eng", "scope": "ops", "role": "view"}},
			}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/drain", want: 200, sample: map[string]any{"reason": "move"}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/backups", want: 202, sample: map[string]any{}}
		},
		func() requiredCase {
			return requiredCase{op: "POST /v1/quiescence/stop", want: 200, sample: map[string]any{}}
		},
	}
	checked := map[string]bool{}
	for _, next := range cases {
		c := next()
		checked[c.op] = true
		for _, p := range checkRequired(doc, c, api) {
			t.Error(p)
		}
	}
	// Every operation that takes a body has a case.
	for _, op := range bodyOperations(doc) {
		if !checked[op] {
			t.Errorf("%s takes a body but has no case", op)
		}
	}
}

// TestManagementRequiredFieldsControls is the negative control: the check
// fails a description that marks a field required the handler doesn't
// need, one that leaves a field it needs unmarked, at the top or nested,
// and one that lists a success status the handler doesn't answer with.
func TestManagementRequiredFieldsControls(t *testing.T) {
	_, api := requiredHarness(t)
	r := api.send("POST", "/v1/work", map[string]any{"scope_id": "ops", "kind": "fixture.work", "binding": "run"}, "")
	var created struct {
		Work struct {
			ID string `json:"id"`
		} `json:"work"`
	}
	if r.status != 201 || json.Unmarshal(r.data, &created) != nil {
		t.Fatalf("POST /v1/work: %d %s", r.status, r.raw)
	}
	c := traceCase(created.Work.ID)
	if problems := checkRequired(managementDescription(t), c, api); len(problems) > 0 {
		t.Fatalf("the trace's own description: %v", problems)
	}
	trace := func(doc map[string]any) map[string]any {
		return resolveSchema(doc, requestSchema(doc, c.op))
	}
	controls := map[string]struct {
		change func(doc map[string]any)
		want   string
	}{
		"a field the handler needs, unmarked": {
			change: func(doc map[string]any) { trace(doc)["required"] = []any{} },
			want:   "is a field it needs left unmarked",
		},
		"a field the handler doesn't need, marked required": {
			change: func(doc map[string]any) { trace(doc)["required"] = []any{"type", "work_id"} },
			want:   "work_id is marked required",
		},
		"a nested field the handler doesn't need, marked required": {
			change: func(doc map[string]any) {
				key := resolveSchema(doc, trace(doc)["properties"].(map[string]any)["correlation_key"].(map[string]any))
				key["required"] = []any{"external_id", "source"}
				data := resolveSchema(doc, trace(doc)["properties"].(map[string]any)["data"].(map[string]any))
				data["required"] = []any{"data"}
			},
			want: "data.data is marked required",
		},
		"a nested field the handler needs, unmarked": {
			change: func(doc map[string]any) {
				key := resolveSchema(doc, trace(doc)["properties"].(map[string]any)["correlation_key"].(map[string]any))
				key["required"] = []any{"source"}
			},
			want: "with correlation_key it answered 400",
		},
		"a success status the handler doesn't answer with": {
			change: func(doc map[string]any) {
				responses := operation(doc, c.op)["responses"].(map[string]any)
				responses["201"] = responses["200"]
				delete(responses, "200")
			},
			want: "answered 200, which the description doesn't list",
		},
	}
	for name, control := range controls {
		doc := managementDescription(t)
		control.change(doc)
		problems := checkRequired(doc, c, api)
		if !strings.Contains(strings.Join(problems, "\n"), control.want) {
			t.Errorf("%s: the check reported %q, want %q", name, problems, control.want)
		}
	}
}

// traceCase is a route trace in ops naming the Work id: read-only, so it
// can be checked again and again.
func traceCase(id string) requiredCase {
	return requiredCase{op: "POST /v1/scopes/{id}/route/trace", path: "/v1/scopes/ops/route/trace", want: 200, sample: map[string]any{
		"type": "operator.noted", "source": "ops", "work_id": id,
		"correlation_key": map[string]any{"source": "ops", "external_id": "k-1"},
		"data":            map[string]any{"schema": "fixture.v1", "data": map[string]any{"n": 1}},
	}}
}

func workPath(id, rest string) string { return "/v1/work/" + url.PathEscape(id) + "/" + rest }

// requiredHarness is a management harness whose daemon has every
// optional part a body-taking route reaches: an action provider that
// takes any input, a credential verifier type, a secret delivery address,
// an attach, an attach container's removal, an executor that keeps something
// between attempts, a probe, sign-ins, a drain and a stop on request.
func requiredHarness(t *testing.T) (*managementHarness, *rawAPI) {
	h := newManagementHarnessWith(t, requiredConfig, nil)
	h.actions = map[string]extension.ActionProvider{"fixture": anyInputProvider{}}
	h.verifiers = map[string]management.Verifier{"fixture": {}}
	h.addresses = map[string]management.AddressProvider{"fixture": oneAddress{}}
	h.attach = func(context.Context, string, domain.Work) (management.AttachSpec, error) {
		return management.AttachSpec{Argv: []string{"sh"}}, nil
	}
	h.containerDetach = func(context.Context, domain.Work, string) error { return nil }
	h.continuity = clearedContinuity{}
	h.probe = func(context.Context, management.ProbeRun) (extension.ProbeResult, error) {
		return extension.ProbeResult{Output: map[string]any{"found": true}}, nil
	}
	h.signIns = &recordedSignIns{}
	h.drain = &recordedDrain{}
	h.stopIfQuiescent = func(ctx context.Context, inTx func(storage.Tx) error) (management.QuiescenceStop, error) {
		return management.QuiescenceStop{Stopped: false}, nil
	}
	f, err := client.ReadTokenFile(filepath.Join(h.state, "private", "operator.token"))
	if err != nil {
		t.Fatal(err)
	}
	socket := strings.TrimPrefix(h.endpoint, "unix://")
	return h, &rawAPI{t: t, token: f.Token, http: &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}}
}

// anyInputProvider offers the action note on any target, and records it as
// an Event whatever its input.
type anyInputProvider struct{}

func (anyInputProvider) Actions(context.Context, extension.ActionTarget) ([]extension.Action, error) {
	return []extension.Action{{ID: "note", Label: "Note it"}}, nil
}

func (anyInputProvider) Invoke(_ context.Context, c extension.ActionCall) (extension.ActionPlan, error) {
	return extension.ActionPlan{Event: domain.Event{Type: "fixture.noted"}, Message: "noted " + c.Input}, nil
}

// oneAddress reports one entry's only address, a secret.
type oneAddress struct{}

const revealedSource = "fixture/ops/alarms"

func (oneAddress) AddressScopes() []domain.ID { return []domain.ID{"ops"} }
func (oneAddress) Addresses(context.Context) ([]management.Address, error) {
	return []management.Address{{ScopeID: "ops", DeliveryAddress: extension.DeliveryAddress{Source: revealedSource, Secret: true}}}, nil
}
func (oneAddress) RevealAddress(_ context.Context, source, name string) (management.Address, error) {
	if source != revealedSource || name != "" {
		return management.Address{}, storage.ErrNotFound
	}
	return management.Address{ScopeID: "ops", DeliveryAddress: extension.DeliveryAddress{Source: source, Path: "/fixture/token", Secret: true}}, nil
}

// clearedContinuity keeps nothing, so clearing it always succeeds.
type clearedContinuity struct{}

func (clearedContinuity) Continuity(context.Context, string, domain.ID, int64) ([]extension.LiveOutput, error) {
	return nil, extension.ErrNoContinuity
}
func (clearedContinuity) ClearContinuity(context.Context, string, domain.ID) error { return nil }

// recordedDrain is a drain that only remembers it began.
type recordedDrain struct{ status runtime.DrainStatus }

func (d *recordedDrain) DrainStatus(context.Context) (runtime.DrainStatus, error) {
	return d.status, nil
}
func (d *recordedDrain) BeginDrain(_ context.Context, reason string) (runtime.DrainStatus, error) {
	d.status = runtime.DrainStatus{Draining: true, Reason: reason}
	return d.status, nil
}
func (d *recordedDrain) EndDrain(context.Context) (runtime.DrainStatus, error) {
	d.status = runtime.DrainStatus{}
	return d.status, nil
}

// rawAPI calls the management API with a body as given, and answers with
// the status, so a test sees exactly what the server does with it.
type rawAPI struct {
	t     *testing.T
	token string
	http  *http.Client
	keys  int
}

type rawResult struct {
	status int
	data   json.RawMessage
	code   string
	raw    string
}

func (a *rawAPI) send(method, path string, body map[string]any, token string) rawResult {
	a.t.Helper()
	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			a.t.Fatal(err)
		}
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	r, err := http.NewRequest(method, "http://localhost"+path, reader)
	if err != nil {
		a.t.Fatal(err)
	}
	if token == "" {
		token = a.token
	}
	r.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
		a.keys++
		r.Header.Set("Idempotency-Key", "required-"+strconv.Itoa(a.keys))
	}
	resp, err := a.http.Do(r)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	var raw bytes.Buffer
	_, _ = raw.ReadFrom(resp.Body)
	var env struct {
		Data  json.RawMessage `json:"data"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw.Bytes(), &env)
	return rawResult{status: resp.StatusCode, data: env.Data, code: env.Error.Code, raw: raw.String()}
}

// requiredCase is one operation's check: its path (the operation's own
// when it has no parameters), a sample with a value for each field the
// check sends, the status the request with only the required fields
// answers in the harness's state, the credential to call with (the
// owner's when empty), and prepare, which fills in what a request needs
// from the state when it is sent.
type requiredCase struct {
	op, path string
	sample   map[string]any
	want     int
	token    string
	prepare  func(map[string]any)
}

// checkRequired checks c's operation against the handler: see
// TestManagementRequiredFields. It returns what it found wrong.
func checkRequired(doc map[string]any, c requiredCase, api *rawAPI) []string {
	method, path, _ := strings.Cut(c.op, " ")
	if c.path != "" {
		path = c.path
	}
	var problems []string
	fail := func(format string, args ...any) {
		problems = append(problems, c.op+": "+fmt.Sprintf(format, args...))
	}
	schema := requestSchema(doc, c.op)
	if schema == nil {
		return []string{c.op + ": the description has no request body for it"}
	}
	declared := operation(doc, c.op)["responses"].(map[string]any)
	send := func(body map[string]any) rawResult {
		body = cloneJSON(body)
		if c.prepare != nil {
			c.prepare(body)
		}
		return api.send(method, path, body, c.token)
	}
	success := func(r rawResult) bool {
		if r.status < 200 || r.status > 299 {
			return false
		}
		if _, ok := declared[strconv.Itoa(r.status)]; !ok {
			fail("answered %d, which the description doesn't list", r.status)
		}
		return true
	}
	// refused checks that each required field at a node of body, and
	// each group, is refused when left out.
	refused := func(body map[string]any, at []string) {
		for _, n := range objectNodes(doc, schema, body, nil) {
			if !hasPrefix(n.path, at) {
				continue
			}
			o := objectOf(doc, n.schema)
			omissions := map[string][]string{}
			for _, f := range o.required {
				omissions[f] = []string{f}
			}
			for _, g := range o.groups {
				omissions[strings.Join(g, " or ")] = g
			}
			for _, name := range sortedKeys(omissions) {
				without := cloneJSON(body)
				node := lookup(without, n.path).(map[string]any)
				for _, f := range omissions[name] {
					delete(node, f)
				}
				if r := send(without); r.status < 400 || r.status > 499 {
					fail("%s is marked required, but the handler answered %d without it", dotted(append(n.path, name)), r.status)
				}
			}
		}
	}

	base, err := minimal(doc, schema, c.sample, nil)
	if err != nil {
		return append(problems, c.op+": "+err.Error())
	}
	variants := variantsOf(doc, schema, base, c.sample)

	refused(base, nil)
	for _, v := range variants {
		refused(v.body, v.at)
	}
	r := send(base)
	if r.status != c.want {
		fail("with only its required fields it answered %d %s, want %d: is a field it needs left unmarked?", r.status, r.code, c.want)
	} else if c.want < 300 {
		success(r)
	} else if len(objectOf(doc, schema).props) > 0 {
		fail("a request with fields must succeed for its check to mean anything, not answer %d", c.want)
	}
	for _, v := range variants {
		if r := send(v.body); !success(r) {
			fail("with %s it answered %d %s, want a success", dotted(v.at), r.status, r.code)
		}
	}
	return problems
}

// variant is the minimal body with one more object filled in (an optional
// one, or another alternative of a group), at the path at.
type variant struct {
	body map[string]any
	at   []string
}

// variantsOf is base with each optional object the sample has, and each
// other alternative of a group, in turn.
func variantsOf(doc, schema map[string]any, base, sample map[string]any) []variant {
	var out []variant
	for _, n := range objectNodes(doc, schema, base, nil) {
		o := objectOf(doc, n.schema)
		s, _ := lookup(sample, n.path).(map[string]any)
		if s == nil {
			continue
		}
		grouped := map[string]bool{}
		for _, g := range o.groups {
			for _, f := range g {
				grouped[f] = true
			}
		}
		for _, f := range sortedKeys(o.props) {
			v, given := s[f]
			if !given || slicesContains(o.required, f) {
				continue
			}
			node := lookup(base, n.path).(map[string]any)
			if _, present := node[f]; present {
				continue
			}
			if !grouped[f] && !holdsObjects(doc, o.props[f].(map[string]any)) {
				continue
			}
			value, err := minimalValue(doc, o.props[f].(map[string]any), v)
			if err != nil {
				continue
			}
			body := cloneJSON(base)
			at := lookup(body, n.path).(map[string]any)
			for _, g := range o.groups {
				if slicesContains(g, f) {
					for _, other := range g {
						delete(at, other)
					}
				}
			}
			at[f] = value
			out = append(out, variant{body: body, at: append(append([]string{}, n.path...), f)})
		}
	}
	return out
}

// minimal is sample's value of each required field of schema, and of the
// first alternative of each group it has (or alt's choice), recursively.
func minimal(doc, schema, sample map[string]any, alt map[string]string) (map[string]any, error) {
	o := objectOf(doc, schema)
	out := map[string]any{}
	for _, f := range o.required {
		v, ok := sample[f]
		if !ok {
			return nil, fmt.Errorf("the case's sample has no %s, which the description marks required", f)
		}
		value, err := minimalValue(doc, o.props[f].(map[string]any), v)
		if err != nil {
			return nil, err
		}
		out[f] = value
	}
	for _, g := range o.groups {
		chosen := ""
		for _, f := range g {
			if _, ok := sample[f]; ok {
				chosen = f
				break
			}
		}
		if chosen == "" {
			return nil, fmt.Errorf("the case's sample has none of %s", strings.Join(g, ", "))
		}
		value, err := minimalValue(doc, o.props[chosen].(map[string]any), sample[chosen])
		if err != nil {
			return nil, err
		}
		out[chosen] = value
	}
	return out, nil
}

func minimalValue(doc, schema map[string]any, v any) (any, error) {
	s := resolveSchema(doc, schema)
	switch value := v.(type) {
	case map[string]any:
		if _, ok := s["properties"]; ok {
			return minimal(doc, s, value, nil)
		}
	case []any:
		if items, ok := s["items"].(map[string]any); ok && len(value) > 0 {
			first, err := minimalValue(doc, items, value[0])
			return []any{first}, err
		}
	}
	return v, nil
}

// holdsObjects reports whether schema is an object with properties, or an
// array of them.
func holdsObjects(doc, schema map[string]any) bool {
	s := resolveSchema(doc, schema)
	if items, ok := s["items"].(map[string]any); ok {
		s = resolveSchema(doc, items)
	}
	_, ok := s["properties"]
	return ok
}

// node is an object in a body: its path (a field name, or an array
// index) and schema.
type node struct {
	path   []string
	schema map[string]any
}

func objectNodes(doc, schema map[string]any, v any, path []string) []node {
	s := resolveSchema(doc, schema)
	var out []node
	switch value := v.(type) {
	case map[string]any:
		props, ok := s["properties"].(map[string]any)
		if !ok {
			return nil
		}
		out = append(out, node{path: path, schema: s})
		for _, f := range sortedKeys(value) {
			if p, ok := props[f].(map[string]any); ok {
				out = append(out, objectNodes(doc, p, value[f], append(append([]string{}, path...), f))...)
			}
		}
	case []any:
		if items, ok := s["items"].(map[string]any); ok {
			for i, x := range value {
				out = append(out, objectNodes(doc, items, x, append(append([]string{}, path...), strconv.Itoa(i)))...)
			}
		}
	}
	return out
}

// objectSpec is an object schema's properties, required fields and
// groups of alternatives.
type objectSpec struct {
	props    map[string]any
	required []string
	groups   [][]string
}

func objectOf(doc, schema map[string]any) objectSpec {
	s := resolveSchema(doc, schema)
	o := objectSpec{props: map[string]any{}}
	if p, ok := s["properties"].(map[string]any); ok {
		o.props = p
	}
	o.required = append(o.required, asStrings(s["required"])...)
	all, _ := s["allOf"].([]any)
	for _, part := range all {
		p := part.(map[string]any)
		alts, ok := p["oneOf"].([]any)
		if !ok {
			alts, _ = p["anyOf"].([]any)
		}
		var g []string
		for _, a := range alts {
			g = append(g, asStrings(a.(map[string]any)["required"])...)
		}
		o.groups = append(o.groups, g)
	}
	return o
}

func asStrings(v any) []string {
	var out []string
	switch xs := v.(type) {
	case []any:
		for _, x := range xs {
			out = append(out, x.(string))
		}
	case []string:
		out = xs
	}
	return out
}

// managementDescription is the published description as JSON values.
func managementDescription(t *testing.T) map[string]any {
	t.Helper()
	b, err := management.OpenAPI()
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// operation is op ("POST /v1/work") in the description.
func operation(doc map[string]any, op string) map[string]any {
	method, path, _ := strings.Cut(op, " ")
	item, _ := doc["paths"].(map[string]any)[path].(map[string]any)
	o, _ := item[strings.ToLower(method)].(map[string]any)
	return o
}

func requestSchema(doc map[string]any, op string) map[string]any {
	o := operation(doc, op)
	body, ok := o["requestBody"].(map[string]any)
	if !ok {
		return nil
	}
	return body["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
}

// bodyOperations are the description's operations that take a body.
func bodyOperations(doc map[string]any) []string {
	var out []string
	for path, item := range doc["paths"].(map[string]any) {
		for method, o := range item.(map[string]any) {
			if op, ok := o.(map[string]any); ok && method != "parameters" && op["requestBody"] != nil {
				out = append(out, strings.ToUpper(method)+" "+path)
			}
		}
	}
	sort.Strings(out)
	return out
}

func resolveSchema(doc, s map[string]any) map[string]any {
	for {
		ref, ok := s["$ref"].(string)
		if !ok {
			return s
		}
		s = doc["components"].(map[string]any)["schemas"].(map[string]any)[strings.TrimPrefix(ref, "#/components/schemas/")].(map[string]any)
	}
}

func lookup(v any, path []string) any {
	for _, p := range path {
		switch x := v.(type) {
		case map[string]any:
			v = x[p]
		case []any:
			i, _ := strconv.Atoi(p)
			if i >= len(x) {
				return nil
			}
			v = x[i]
		default:
			return nil
		}
	}
	return v
}

func cloneJSON(m map[string]any) map[string]any {
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	if out == nil {
		out = map[string]any{}
	}
	return out
}

func hasPrefix(path, prefix []string) bool {
	if len(path) < len(prefix) {
		return false
	}
	for i := range prefix {
		if path[i] != prefix[i] {
			return false
		}
	}
	return true
}

func dotted(path []string) string { return strings.Join(path, ".") }

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func slicesContains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}
