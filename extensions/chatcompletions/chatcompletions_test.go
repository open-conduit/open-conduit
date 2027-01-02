package chatcompletions_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/chatcompletions"
)

// request is one request the fake endpoint received.
type request struct {
	Header   http.Header
	Body     map[string]json.RawMessage
	Messages []map[string]any
	Tools    []struct {
		Function struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"function"`
	}
}

func (r request) toolNames() []string {
	var out []string
	for _, t := range r.Tools {
		out = append(out, t.Function.Name)
	}
	return out
}

// answer is the fake endpoint's reply to one request.
type answer struct {
	status int
	header map[string]string
	body   string
	// gate, when set, is waited on before answering.
	gate chan struct{}
}

// fakeEndpoint answers requests from a script, one answer each, and
// records them.
type fakeEndpoint struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	script []answer
	got    []request
	seen   chan struct{}
}

func newEndpoint(t *testing.T, script ...answer) *fakeEndpoint {
	f := &fakeEndpoint{t: t, script: script, seen: make(chan struct{}, 100)}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var req request
		req.Header = r.Header.Clone()
		_ = json.Unmarshal(raw, &req.Body)
		_ = json.Unmarshal(req.Body["messages"], &req.Messages)
		_ = json.Unmarshal(req.Body["tools"], &req.Tools)
		f.mu.Lock()
		f.got = append(f.got, req)
		var a answer
		if len(f.script) > 0 {
			a, f.script = f.script[0], f.script[1:]
		} else {
			a = answer{status: 500, body: `{"error":{"message":"script exhausted"}}`}
		}
		f.mu.Unlock()
		f.seen <- struct{}{}
		if a.gate != nil {
			select {
			case <-a.gate:
			case <-r.Context().Done():
				return
			}
		}
		for k, v := range a.header {
			w.Header().Set(k, v)
		}
		if a.status == 0 {
			a.status = 200
		}
		w.WriteHeader(a.status)
		_, _ = io.WriteString(w, a.body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEndpoint) url() string { return f.srv.URL + "/v1" }

func (f *fakeEndpoint) requests() []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.got)
}

// text is a reply with text only.
func text(s string) answer {
	b, _ := json.Marshal(s)
	return answer{body: fmt.Sprintf(`{"model":"fake-1","choices":[{"message":{"role":"assistant","content":%s},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`, b)}
}

// calls is a reply asking for tool calls, each "id name args" with args a
// JSON text the reply carries as a string.
func calls(cs ...[3]string) answer {
	var out []map[string]any
	for _, c := range cs {
		tc := map[string]any{"type": "function", "function": map[string]any{"name": c[1], "arguments": c[2]}}
		if c[0] != "" {
			tc["id"] = c[0]
		}
		out = append(out, tc)
	}
	raw, _ := json.Marshal(out)
	return answer{body: fmt.Sprintf(`{"model":"fake-1","choices":[{"message":{"role":"assistant","content":null,"tool_calls":%s},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":20,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":4},"cost":0.001}}`, raw)}
}

// fakeToolbelt is the toolbelt: a guide and recorded calls.
type fakeToolbelt struct {
	mu     sync.Mutex
	guide  client.ToolbeltGuide
	calls  []client.ToolCall
	refuse map[string]error
	// block, when set, holds every call until the call's context ends,
	// after saying so on entered.
	block   chan struct{}
	entered chan struct{}
	// outputs are what files.get answers by ID, and files the content the
	// host holds for them (file).
	outputs map[string]*client.Payload
	files   map[string][]byte
}

func (b *fakeToolbelt) ToolbeltGuide(context.Context) (client.ToolbeltGuide, error) {
	return b.guide, nil
}
func (b *fakeToolbelt) ToolbeltCall(ctx context.Context, c client.ToolCall) (client.ToolResult, error) {
	b.mu.Lock()
	b.calls = append(b.calls, c)
	block := b.block
	b.mu.Unlock()
	if block != nil {
		b.entered <- struct{}{}
		select {
		case <-block:
		case <-ctx.Done():
			return client.ToolResult{}, ctx.Err()
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.refuse[c.Operation]; err != nil {
		return client.ToolResult{}, err
	}
	switch c.Operation {
	case "files.get":
		var in struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		_ = json.Unmarshal(c.Input, &in)
		return client.ToolResult{Output: b.outputs[in.Data.ID]}, nil
	case "notes.undescribed":
		// Escaped, as the host's answer is.
		return client.ToolResult{Output: &client.Payload{Schema: "out.v1", Data: json.RawMessage(`{"z":"\u003cb\u003e \u0026 \\u003c","a":12345678901234567890}`)}}, nil
	case "setup.ask":
		// A package's wait operation: its result parks the run.
		return client.ToolResult{Output: &client.Payload{Schema: "setup.v1", Data: json.RawMessage(`{"asked":true}`)}, Wait: &client.Wait{ID: "wait/2", Description: "an answer to: which repo?"}}, nil
	case extension.Wait:
		return client.ToolResult{Wait: &client.Wait{ID: "wait/1"}}, nil
	case extension.DeclareOutcome:
		return client.ToolResult{}, nil
	case extension.ReadContext:
		return client.ToolResult{Context: &client.Payload{Schema: "ctx.v1", Data: json.RawMessage(`{"k":"v"}`)}}, nil
	}
	return client.ToolResult{Output: &client.Payload{Schema: "out.v1", Data: json.RawMessage(`{"note":"note a"}`)}}, nil
}

func (b *fakeToolbelt) recorded() []client.ToolCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.calls)
}

func defaultGuide() client.ToolbeltGuide {
	return client.ToolbeltGuide{
		Guidance:   []string{"Look notes up with notes.lookup."},
		Operations: []client.OperationDoc{{Name: "notes.lookup", Summary: "Look a note up.", Input: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`)}, {Name: "github.issue.comment", Summary: "Comment."}},
		Granted:    []string{"read_context", "notes.lookup", "wait", "declare_outcome", "github.issue.comment", "notes.undescribed"},
	}
}

type harness struct {
	t     *testing.T
	e     *chatcompletions.Executor
	ep    *fakeEndpoint
	belt  *fakeToolbelt
	store *memStore
	n     int
}

func newHarness(t *testing.T, script ...answer) *harness {
	h := &harness{t: t, ep: newEndpoint(t, script...), belt: &fakeToolbelt{guide: defaultGuide()}, store: newMemStore()}
	h.e = h.host("")
	return h
}

// host is another executor on the harness's store, as a daemon on another
// host has: it shares nothing else with the last.
func (h *harness) host(stateDir string) *chatcompletions.Executor {
	h.t.Helper()
	e, err := chatcompletions.New(chatcompletions.Options{Store: h.store, StateDir: stateDir, Dial: func(endpoint, token string) (chatcompletions.Toolbelt, error) {
		if endpoint != "unix:///toolbelt.sock" || token != "tok" {
			h.t.Errorf("dialled %q %q", endpoint, token)
		}
		return h.belt, nil
	}})
	if err != nil {
		h.t.Fatal(err)
	}
	return e
}

func (h *harness) request(config map[string]any, inputs ...domain.Event) extension.RunRequest {
	h.n++
	if config == nil {
		config = map[string]any{}
	}
	if config["base_url"] == nil {
		config["base_url"] = h.ep.url()
	}
	if config["model"] == nil {
		config["model"] = "fake-model"
	}
	raw, _ := json.Marshal(config)
	if len(inputs) == 0 {
		inputs = []domain.Event{event(fmt.Sprintf("in-%d", h.n), "drill.start", `{"text":"hello"}`)}
	}
	return extension.RunRequest{
		Work:      domain.Work{ID: "work/one", ScopeID: "scope", CorrelationKeys: []domain.CorrelationKey{{Source: "github", ExternalID: "issue/42"}}},
		Execution: domain.Execution{ID: domain.ID(fmt.Sprintf("exec-%d", h.n)), WorkID: "work/one", Attempt: uint32(h.n), Lease: domain.Lease{Epoch: 1}},
		Trigger:   inputs[0],
		Inputs:    inputs,
		Context:   extension.ExecutionContext{Config: domain.Payload{Data: raw}, ToolbeltEndpoint: "unix:///toolbelt.sock", ToolbeltToken: "tok", Secrets: map[string]string{"router": "sk-secret"}},
		PersistRecovery: func(domain.Payload) error {
			return nil
		},
	}
}

func event(id, typ, data string) domain.Event {
	return domain.Event{ID: domain.ID(id), Type: typ, Source: "drill", DeliveryID: id, Data: domain.Payload{Schema: "drill.v1", Data: json.RawMessage(data)}, OccurredAt: time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)}
}

func (h *harness) run(r extension.RunRequest) extension.Result {
	h.t.Helper()
	handle, err := h.e.Run(context.Background(), r)
	if err != nil {
		h.t.Fatal(err)
	}
	res, err := handle.Wait(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	if err := extension.ValidateResult(res); err != nil {
		h.t.Fatal(err)
	}
	return res
}

func resultData(t *testing.T, r extension.Result) map[string]any {
	t.Helper()
	var d map[string]any
	if err := json.Unmarshal(r.Outcome.Data.Data, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestConformance(t *testing.T) {
	ep := newEndpoint(t, text("one"), text("two"))
	raw, _ := json.Marshal(map[string]any{"base_url": ep.url(), "model": "m"})
	conformance.RunExecutor(t, func() extension.Executor {
		e, err := chatcompletions.New(chatcompletions.Options{Store: newMemStore()})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}, extension.RunRequest{Work: domain.Work{ID: "w"}, Execution: domain.Execution{ID: "x", Lease: domain.Lease{Epoch: 1}}, Context: extension.ExecutionContext{Config: domain.Payload{Data: raw}}})
}

func TestUsageConformance(t *testing.T) {
	reply := answer{body: fmt.Sprintf(`{"model":"fake-1","choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d}}}`,
		conformance.UsageInput, conformance.UsageOutput, conformance.UsageCacheRead)}
	h := newHarness(t, reply, reply)
	turn := func() extension.RunRequest {
		r := h.request(nil)
		r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken = "", ""
		return r
	}
	conformance.RunExecutorUsage(t, conformance.UsageFixture{Executor: func() extension.Executor { return h.host("") }, Requests: []extension.RunRequest{turn(), turn()}})
}

func TestInjectConformance(t *testing.T) {
	gate := make(chan struct{})
	ep := newEndpoint(t, answer{body: text("first").body, gate: gate}, text("took it in"))
	raw, _ := json.Marshal(map[string]any{"base_url": ep.url(), "model": "m"})
	e, err := chatcompletions.New(chatcompletions.Options{Store: newMemStore()})
	if err != nil {
		t.Fatal(err)
	}
	conformance.RunInjectExecutor(t, func() conformance.InjectFixture {
		return conformance.InjectFixture{Executor: e,
			Request: extension.RunRequest{Work: domain.Work{ID: "w"}, Execution: domain.Execution{ID: "x", Lease: domain.Lease{Epoch: 1}}, Context: extension.ExecutionContext{Config: domain.Payload{Data: raw}}},
			Ready:   func() error { <-ep.seen; return nil },
			Finish:  func() error { close(gate); return nil }}
	})
	got := ep.requests()
	if len(got) != 2 || !strings.Contains(fmt.Sprint(got[1].Messages[len(got[1].Messages)-1]["content"]), "## Arrived during this turn") {
		t.Fatalf("the injected event was not folded into a second request: %+v", got)
	}
}

// TestToolLoop drives a turn: the tools are the granted operations (named
// for the provider, typed from their inputs) and builtins; a call goes
// through the toolbelt with its input as the payload's data and a stable
// request ID; declare_outcome ends the turn with its status as the turn's.
func TestToolLoop(t *testing.T) {
	h := newHarness(t,
		calls([3]string{"c1", "notes_lookup", `{"id":"a"}`}),
		calls([3]string{"c2", "declare_outcome", `{"kind":"handoff","summary":"looked it up","status":"review","result":"note a"}`}))
	res := h.run(h.request(map[string]any{"api_key_secret": "router", "headers": map[string]string{"HTTP-Referer": "https://example.com"}, "request": map[string]any{"temperature": 0.2}}))
	if res.Outcome.Kind != domain.OutcomeHandoff || res.Outcome.Summary != "looked it up" || res.Outcome.Data.Schema != domain.TurnSchema {
		t.Fatalf("outcome: %+v", res.Outcome)
	}
	d := resultData(t, res)
	if d["status"] != "review" || d["asks"] != "a review" || d["result"] != "note a" || d["reason"] != "declared" || d["tool_calls"] != float64(2) || len(d["rounds"].([]any)) != 2 {
		t.Fatalf("data: %v", d)
	}
	if *res.Usage.InputTokens != 40 || *res.Usage.OutputTokens != 10 || *res.Usage.CachedTokens != 8 || res.Usage.Currency != "USD" || *res.Usage.Cost < 0.0019 {
		t.Fatalf("usage: %+v", res.Usage)
	}
	if a := res.Usage.Attribution; a["model"] == "" || a["billing"] != "metered" {
		t.Fatalf("a priced turn on a key is attributed %v", a)
	}
	got := h.ep.requests()
	first := got[0]
	if names := first.toolNames(); strings.Join(names, ",") != "read_context,wait,declare_outcome,notes_lookup,github_issue_comment,notes_undescribed" {
		t.Fatalf("tools: %v", names)
	}
	if first.Header.Get("Authorization") != "Bearer sk-secret" || first.Header.Get("HTTP-Referer") != "https://example.com" || string(first.Body["temperature"]) != "0.2" || string(first.Body["model"]) != `"fake-model"` {
		t.Fatalf("request: %v %v", first.Header, first.Body)
	}
	if first.Messages[0]["role"] != "system" || !strings.Contains(first.Messages[0]["content"].(string), "Look notes up with notes.lookup.") {
		t.Fatalf("system message: %v", first.Messages[0])
	}
	if !strings.Contains(first.Messages[1]["content"].(string), "## Already waiting") {
		t.Fatalf("first message: %v", first.Messages[1])
	}
	if tool := got[1].Messages[len(got[1].Messages)-1]; tool["role"] != "tool" || tool["tool_call_id"] != "c1" || tool["content"] != `{"note":"note a"}` {
		t.Fatalf("tool result: %v", tool)
	}
	belt := h.belt.recorded()
	if len(belt) != 2 || belt[0].Operation != "notes.lookup" || string(belt[0].Input) != `{"data":{"id":"a"}}` || !strings.HasPrefix(belt[0].RequestID, "chat-") {
		t.Fatalf("toolbelt calls: %+v", belt)
	}
	if belt[1].Operation != "declare_outcome" || string(belt[1].Input) != `{"kind":"handoff","summary":"looked it up"}` {
		t.Fatalf("declare: %+v", belt[1])
	}
}

// TestToolResultReadsPlainly: the model reads <, > and & in a result as
// themselves, though the host's answer escapes them, and the rest of the
// result as it was sent.
func TestToolResultReadsPlainly(t *testing.T) {
	h := newHarness(t,
		calls([3]string{"c1", "notes_undescribed", `{}`}),
		calls([3]string{"c2", "declare_outcome", `{"kind":"completed","summary":"ok"}`}))
	h.run(h.request(nil))
	messages := h.ep.requests()[1].Messages
	if got := messages[len(messages)-1]["content"]; got != `{"z":"<b> & \\u003c","a":12345678901234567890}` {
		t.Fatalf("the model reads %s", got)
	}
}

// TestOperationsNarrowing offers only the operations the binding names,
// plus wait and declare_outcome.
func TestOperationsNarrowing(t *testing.T) {
	h := newHarness(t, calls([3]string{"c", "declare_outcome", `{"kind":"completed","summary":"ok"}`}))
	h.run(h.request(map[string]any{"operations": []string{"github.*"}}))
	if names := h.ep.requests()[0].toolNames(); strings.Join(names, ",") != "wait,declare_outcome,github_issue_comment" {
		t.Fatalf("tools: %v", names)
	}
}

// TestProviderQuirks: malformed argument JSON is answered as an error the
// model can correct, a call without an ID gets one, arguments sent as an
// object are read, and of parallel calls those after a wait are answered
// as not run.
func TestProviderQuirks(t *testing.T) {
	objectArgs := answer{body: `{"choices":[{"message":{"role":"assistant","tool_calls":[{"type":"function","function":{"name":"notes_lookup","arguments":{"id":"b"}}}]}}]}`}
	h := newHarness(t,
		calls([3]string{"c1", "notes_lookup", `{"id":`}),
		objectArgs,
		calls([3]string{"", "read_context", ``}, [3]string{"", "wait", `{"match":{"types":["drill.more"]},"description":"more"}`}, [3]string{"", "notes_lookup", `{"id":"c"}`}))
	res := h.run(h.request(nil))
	if res.Outcome.Kind != domain.OutcomeHandoff || res.Outcome.Summary != "more" || resultData(t, res)["reason"] != "wait" {
		t.Fatalf("outcome: %+v", res.Outcome)
	}
	got := h.ep.requests()
	if bad := got[1].Messages[len(got[1].Messages)-1]; !strings.Contains(bad["content"].(string), "not a JSON object") {
		t.Fatalf("malformed arguments: %v", bad)
	}
	belt := h.belt.recorded()
	ops := []string{}
	for _, c := range belt {
		ops = append(ops, c.Operation)
	}
	if strings.Join(ops, ",") != "notes.lookup,read_context,wait" || string(belt[0].Input) != `{"data":{"id":"b"}}` {
		t.Fatalf("calls: %+v", belt)
	}
	// The conversation kept answers every call by a unique ID.
	th := thread(t, h.e)
	ids := map[string]bool{}
	for _, m := range th {
		for _, tc := range m.ToolCalls {
			if tc.ID == "" || ids[tc.ID] {
				t.Fatalf("tool call IDs: %+v", th)
			}
			ids[tc.ID] = true
		}
	}
	last := th[len(th)-1]
	if last.Role != "tool" || !strings.Contains(last.Content, "not run") {
		t.Fatalf("the call after wait: %+v", last)
	}
}

// thread is the Work's stored conversation.
func thread(t *testing.T, e *chatcompletions.Executor) []chatcompletions.Message {
	t.Helper()
	out, err := e.Continuity(context.Background(), "work/one", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || out[0].Name != "state" || out[1].Name != "conversation" {
		t.Fatalf("outputs: %+v", out)
	}
	var messages []chatcompletions.Message
	for line := range strings.Lines(string(out[1].Content)) {
		var m chatcompletions.Message
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		messages = append(messages, m)
	}
	return messages
}

// TestRateLimitRetries ends the attempt with a retry hint at the
// provider's Retry-After, and the next attempt carries the open turn on
// without showing its inputs again.
func TestRateLimitRetries(t *testing.T) {
	h := newHarness(t,
		calls([3]string{"c1", "notes_lookup", `{"id":"a"}`}),
		answer{status: 429, header: map[string]string{"Retry-After": "30"}, body: `{"error":{"message":"slow down"}}`},
		calls([3]string{"c2", "declare_outcome", `{"kind":"completed","summary":"done"}`}))
	r := h.request(nil)
	res := h.run(r)
	if res.Outcome.Kind != domain.OutcomeFailed || res.RetryHint == nil || res.RetryHint.ResetAt == nil || time.Until(*res.RetryHint.ResetAt) < 20*time.Second || res.Permanent {
		t.Fatalf("rate limit: %+v %+v", res.Outcome, res.RetryHint)
	}
	if d := resultData(t, res); d["reason"] != "rate_limit" {
		t.Fatalf("data: %v", d)
	}
	// The retry: the same inputs, as the runtime presents them again.
	r2 := h.request(nil, r.Inputs...)
	res = h.run(r2)
	if res.Outcome.Kind != domain.OutcomeCompleted || resultData(t, res)["kind"] != "continue" {
		t.Fatalf("retry: %+v %s", res.Outcome, res.Outcome.Data.Data)
	}
	got := h.ep.requests()
	if len(got[2].Messages) != len(got[1].Messages) {
		t.Fatalf("the retry changed the conversation: %d then %d messages", len(got[1].Messages), len(got[2].Messages))
	}
	if n := len(h.belt.recorded()); n != 2 {
		t.Fatalf("toolbelt calls: %d, want 2 (none repeated)", n)
	}
}

// TestFailuresClassified: a rate limit that says when to come back carries a
// retry hint; one that doesn't is an ordinary failure, retried on the
// runtime's delays; a provider that didn't answer is an outage, with the hint
// for a host that knows none; bad credentials won't and are permanent; a
// context-length refusal starts the next turn on a fresh conversation from the
// note.
func TestFailuresClassified(t *testing.T) {
	for _, c := range []struct {
		name      string
		a         answer
		reason    string
		retry     bool
		permanent bool
	}{
		{"server", answer{status: 503, body: `oops`}, "provider_unavailable", false, false},
		{"overloaded", answer{status: 529, body: `{"error":{"message":"Overloaded"}}`}, "provider_unavailable", false, false},
		{"timeout", answer{status: 408, body: `slow`}, "provider_unavailable", false, false},
		{"server that names the context", answer{status: 500, body: `{"error":{"message":"maximum context length"}}`}, "provider_unavailable", false, false},
		{"server with retry-after", answer{status: 503, header: map[string]string{"Retry-After": "60"}, body: `busy`}, "provider_unavailable", true, false},
		{"auth", answer{status: 401, body: `{"error":{"message":"bad key"}}`}, "auth", false, true},
		{"no credit", answer{status: 402, body: `{"error":{"message":"Payment required"}}`}, "no_credit", false, true},
		{"no credit in a 200", answer{body: `{"error":{"code":402,"message":"Payment required"}}`}, "no_credit", false, true},
		{"bad key in a 200", answer{body: `{"error":{"code":401,"message":"bad key"}}`}, "auth", false, true},
		{"quota", answer{status: 429, body: `{"error":{"message":"You exceeded your current quota"}}`}, "no_credit", false, false},
		{"no credit on a 400", answer{status: 400, body: `{"error":{"message":"Your credit balance is too low"}}`}, "no_credit", false, true},
		{"model", answer{status: 404, body: `{"error":{"message":"no such model"}}`}, "not_found", false, true},
		{"credit named on a 401", answer{status: 401, body: `{"error":{"message":"insufficient credit balance"}}`}, "no_credit", false, true},
		{"credit named on a 401 in a 200", answer{body: `{"error":{"code":401,"message":"insufficient credit balance"}}`}, "no_credit", false, true},
		{"model in a 200", answer{body: `{"error":{"code":404,"message":"no such model"}}`}, "not_found", false, true},
		{"no code in a 200", answer{body: `{"error":{"message":"upstream failed"}}`}, "request_refused", false, false},
		{"a word for a code in a 200", answer{body: `{"error":{"code":"model_not_found","message":"No such model"}}`}, "request_refused", false, false},
		{"server error in a 200", answer{body: `{"error":{"code":502,"message":"upstream failed"}}`}, "provider_unavailable", false, false},
		{"error in a 200", answer{body: `{"error":{"code":429,"message":"upstream rate limited"}}`}, "rate_limit", false, false},
		{"rate limit", answer{status: 429, body: `slow down`}, "rate_limit", false, false},
		{"rate limit with retry-after", answer{status: 429, header: map[string]string{"Retry-After": "2"}, body: `slow down`}, "rate_limit", true, false},
		{"spend cap", answer{status: 429, body: `{"type":"error","error":{"type":"rate_limit_error","message":"You have reached your API usage limits: your organization has crossed its monthly API usage threshold.","details":{"error_code":"enforced_spend_limit_reached"}}}`}, "no_credit", false, true},
		{"spend cap in OpenAI's shape", answer{status: 429, body: `{"error":{"code":"contract_spend_limit_reached","message":"You have reached your API usage limits: your organization has crossed its monthly API usage threshold."}}`}, "no_credit", false, true},
		{"spend cap with retry-after", answer{status: 429, header: map[string]string{"Retry-After": "2"}, body: `{"error":{"message":"capped","details":{"error_code":"enforced_spend_limit_reached"}}}`}, "no_credit", false, true},
		{"spend cap in a 200", answer{body: `{"error":{"code":429,"message":"capped","details":{"error_code":"enforced_spend_limit_reached"}}}`}, "no_credit", false, true},
		{"rate limit with another code", answer{status: 429, body: `{"error":{"message":"slow down","details":{"error_code":"ramp_limit_exceeded"}}}`}, "rate_limit", false, false},
		{"rate limit with details of another shape", answer{status: 429, body: `{"error":{"code":429,"message":"slow down","details":["x"]}}`}, "rate_limit", false, false},
		{"no choices", answer{body: `{"choices":[]}`}, "malformed_reply", false, false},
		{"context", answer{status: 400, body: `{"error":{"message":"This model's maximum context length is 8192 tokens"}}`}, "context_limit", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, c.a)
			res := h.run(h.request(nil))
			d := resultData(t, res)
			if res.Outcome.Kind != domain.OutcomeFailed || d["reason"] != c.reason || (res.RetryHint != nil) != c.retry || res.Permanent != c.permanent {
				t.Fatalf("%+v %+v %v", res.Outcome, res.RetryHint, d)
			}
			if service := strings.TrimPrefix(h.ep.srv.URL, "http://"); (res.Outage != nil) != (c.reason == "provider_unavailable") || res.Outage != nil && res.Outage.Service != service {
				t.Fatalf("outage %+v for %s, want one of %s only when it didn't answer", res.Outage, c.reason, service)
			}
			if strings.Contains(string(res.Outcome.Data.Data), "sk-secret") {
				t.Fatal("the result holds the key")
			}
			if res.Outcome.Summary == c.reason || res.Outcome.Summary == "" || d["remedy"] == nil || d["remedy"] == "" {
				t.Fatalf("not explained: summary %q, remedy %v", res.Outcome.Summary, d["remedy"])
			}
		})
	}
}

// TestProviderOutOfReach: a provider that can't be connected to, or that cuts
// the connection off, didn't answer.
func TestProviderOutOfReach(t *testing.T) {
	cut := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	defer cut.Close()
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	for name, at := range map[string]string{"cut off": cut.URL, "refused": gone.URL} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			r := h.request(map[string]any{"base_url": at + "/v1"})
			answered := false
			r.Answered = func() { answered = true }
			res := h.run(r)
			if d := resultData(t, res); res.Outcome.Kind != domain.OutcomeFailed || d["reason"] != "provider_unavailable" || res.Outage == nil || res.Outage.Service != strings.TrimPrefix(at, "http://") {
				t.Fatalf("%+v outage %+v %v", res.Outcome, res.Outage, d)
			}
			if answered {
				t.Fatal("it said the provider answered")
			}
		})
	}
}

// TestRedirectsWithoutEnd: an endpoint that only redirects has answered, so it
// is no outage.
func TestRedirectsWithoutEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path, http.StatusPermanentRedirect)
	}))
	defer srv.Close()
	h := newHarness(t)
	res := h.run(h.request(map[string]any{"base_url": srv.URL + "/v1"}))
	if d := resultData(t, res); res.Outcome.Kind != domain.OutcomeFailed || d["reason"] != "request_refused" || res.Outage != nil {
		t.Fatalf("%+v outage %+v %v", res.Outcome, res.Outage, d)
	}
}

// TestAnsweredAtTheFirstReply: the host hears that the provider answered while
// the turn goes on, and a tool that says 503 is no outage of the provider's.
func TestAnsweredAtTheFirstReply(t *testing.T) {
	gate := make(chan struct{})
	last := calls([3]string{"c2", "declare_outcome", `{"kind":"completed","summary":"the service said HTTP 503 Service Unavailable"}`})
	last.gate = gate
	h := newHarness(t, calls([3]string{"c1", "notes_lookup", `{"id":"503 Service Unavailable"}`}), last)
	r := h.request(nil)
	answered := make(chan struct{}, 4)
	r.Answered = func() { answered <- struct{}{} }
	handle, err := h.e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	<-answered
	close(gate)
	res, err := handle.Wait(context.Background())
	if err != nil || res.Outcome.Kind != domain.OutcomeCompleted || res.Outage != nil {
		t.Fatalf("%+v outage %+v (%v)", res.Outcome, res.Outage, err)
	}
	if len(answered) != 0 {
		t.Fatal("it said so again")
	}
}

// TestFailureExplained says why a turn failed in plain words, with what to
// do, and keeps a key the provider quotes back out of the result.
func TestFailureExplained(t *testing.T) {
	for _, c := range []struct {
		name    string
		a       answer
		reason  string
		summary string
	}{
		{"refused key", answer{status: 401, body: `{"error":{"message":"Incorrect API key provided: sk-proj-abcd****************wxyz. You can find your API key at https://platform.openai.com/account/api-keys."}}`}, "auth", "The model provider refused the API key"},
		{"no credit", answer{status: 402, body: `{"error":{"message":"Insufficient credits"}}`}, "no_credit", "The model provider's account is out of credit or at its spending limit"},
		{"quota", answer{status: 429, body: `{"error":{"message":"You exceeded your current quota, please check your plan and billing details.","type":"insufficient_quota"}}`}, "no_credit", "The model provider's account is out of credit or at its spending limit"},
		{"too long", answer{status: 400, body: `{"error":{"message":"This model's maximum context length is 8192 tokens"}}`}, "context_limit", "The conversation is too long for the model"},
		{"bearer echoed", answer{status: 400, body: `{"error":{"message":"bad header Authorization: Bearer abcdefghijklmnop1234 and token 0123456789abcdefABCDEF0123456789abcd"}}`}, "request_refused", "The model provider refused the request"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, c.a)
			res := h.run(h.request(nil))
			d := resultData(t, res)
			if d["reason"] != c.reason || res.Outcome.Summary != c.summary {
				t.Fatalf("reason %v, summary %q", d["reason"], res.Outcome.Summary)
			}
			if r, _ := d["remedy"].(string); r == "" {
				t.Fatal("no remedy")
			}
			raw := string(res.Outcome.Data.Data)
			for _, leak := range []string{"sk-proj", "abcd****", "abcdefghijklmnop1234", "0123456789abcdefABCDEF"} {
				if strings.Contains(raw, leak) {
					t.Fatalf("the detail holds %q: %v", leak, d["detail"])
				}
			}
		})
	}
	// An unresolved key is named as such.
	h := newHarness(t)
	res := h.run(h.request(map[string]any{"api_key_secret": "missing"}))
	if res.Outcome.Summary != "No API key resolved for the model provider" {
		t.Fatalf("%+v %s", res.Outcome, res.Outcome.Data.Data)
	}
}

// TestWaitAndResume parks the turn on wait, and the wake replays the
// conversation with the events since.
func TestWaitAndResume(t *testing.T) {
	h := newHarness(t,
		calls([3]string{"c1", "wait", `{"match":{"types":["drill.more"]},"description":"a reply"}`}),
		calls([3]string{"c2", "declare_outcome", `{"kind":"completed","summary":"done"}`}))
	res := h.run(h.request(map[string]any{"playbook": "triage", "plugin_dir": playbooks(t)}))
	if res.Outcome.Kind != domain.OutcomeHandoff || res.Outcome.Summary != "a reply" {
		t.Fatalf("wait: %+v", res.Outcome)
	}
	r := h.request(map[string]any{"playbook": "triage", "plugin_dir": playbooks(t)}, event("more", "drill.more", `{"text":"here it is"}`))
	handle, err := h.e.Resume(context.Background(), r, domain.Payload{})
	if err != nil {
		t.Fatal(err)
	}
	if res, err = handle.Wait(context.Background()); err != nil || res.Outcome.Kind != domain.OutcomeCompleted {
		t.Fatalf("resume: %+v %v", res, err)
	}
	got := h.ep.requests()
	first, second := got[0].Messages, got[1].Messages
	if !strings.HasPrefix(first[1]["content"].(string), "Triage the issue.\n\nARGUMENTS: 42\n\n## Already waiting") {
		t.Fatalf("first turn: %q", first[1]["content"])
	}
	last := second[len(second)-1]["content"].(string)
	if len(second) != len(first)+3 || !strings.HasPrefix(last, "ARGUMENTS: 42 events\n\n## Since your last turn") || !strings.Contains(last, "here it is") {
		t.Fatalf("resume replayed %d messages after %d: %q", len(second), len(first), last)
	}
}

// TestWaitCarriesStatus records the status a waiting turn ended in, as
// declare_outcome does, without sending it to the host. One of the wrong
// shape is refused before the run is parked, so the model can correct it.
func TestWaitCarriesStatus(t *testing.T) {
	wait := func(id, status string) answer {
		return calls([3]string{id, "wait", `{"match":{"types":["drill.more"]},"description":"a reply","status":` + status + `}`})
	}
	h := newHarness(t, wait("c1", `"Needs Help"`), wait("c2", `7`), wait("c3", `"help"`))
	res := h.run(h.request(nil))
	if turn, ok := domain.TurnOf(&res.Outcome); !ok || turn.Status != "help" || res.Outcome.Summary != "a reply" || resultData(t, res)["reason"] != "wait" {
		t.Fatalf("outcome: %+v %s", res.Outcome, res.Outcome.Data.Data)
	}
	got := h.ep.requests()
	if len(got) != 3 {
		t.Fatalf("requests: %d, want 3", len(got))
	}
	for _, r := range got[1:] {
		if last := r.Messages[len(r.Messages)-1]["content"].(string); !strings.Contains(last, "status must be") {
			t.Fatalf("a malformed status was answered %q", last)
		}
	}
	belt := h.belt.recorded()
	if len(belt) != 1 || belt[0].Operation != "wait" || string(belt[0].Input) != `{"description":"a reply","match":{"types":["drill.more"]}}` {
		t.Fatalf("toolbelt calls: %+v", belt)
	}

	// A wait for a time alone goes to the host as it was given.
	h = newHarness(t, calls([3]string{"c1", "wait", `{"timeout_seconds":15}`}))
	h.run(h.request(nil))
	if belt := h.belt.recorded(); len(belt) != 1 || string(belt[0].Input) != `{"timeout_seconds":15}` {
		t.Fatalf("a wait for a time alone: %+v", belt)
	}

	// A wait that names no status declares none.
	h = newHarness(t, calls([3]string{"c1", "wait", `{"match":{"types":["drill.more"]}}`}))
	res = h.run(h.request(nil))
	if turn, ok := domain.TurnOf(&res.Outcome); ok {
		t.Fatalf("a status nobody gave: %+v", turn)
	}
}

// TestPackageWaitEndsTurn parks the turn on a package operation whose
// result carries a Wait, as on the core wait: the calls after it aren't
// run, no further request is made, and the wake resumes the conversation
// with the answer.
func TestPackageWaitEndsTurn(t *testing.T) {
	h := newHarness(t,
		calls([3]string{"c1", "setup_ask", `{"question":"which repo?"}`}, [3]string{"c2", "notes_lookup", `{"id":"a"}`}),
		calls([3]string{"c3", "declare_outcome", `{"kind":"completed","summary":"set up"}`}))
	h.belt.guide.Granted = append(h.belt.guide.Granted, "setup.ask")
	res := h.run(h.request(nil))
	if res.Outcome.Kind != domain.OutcomeHandoff || res.Outcome.Summary != "an answer to: which repo?" || resultData(t, res)["reason"] != "wait" {
		t.Fatalf("parked: %+v %v", res.Outcome, resultData(t, res))
	}
	if n := len(h.ep.requests()); n != 1 {
		t.Fatalf("requests after the wait: %d, want 1", n)
	}
	if belt := h.belt.recorded(); len(belt) != 1 || belt[0].Operation != "setup.ask" {
		t.Fatalf("toolbelt calls: %+v, want only setup.ask", belt)
	}
	handle, err := h.e.Resume(context.Background(), h.request(nil, event("answer", "setup.answer", `{"text":"open-conduit"}`)), domain.Payload{})
	if err != nil {
		t.Fatal(err)
	}
	if res, err = handle.Wait(context.Background()); err != nil || res.Outcome.Kind != domain.OutcomeCompleted || res.Outcome.Summary != "set up" {
		t.Fatalf("resume: %+v %v", res, err)
	}
	got := h.ep.requests()
	if len(got) != 2 {
		t.Fatalf("requests: %d, want 2", len(got))
	}
	msgs := got[1].Messages
	var asked, skipped bool
	for _, m := range msgs {
		switch m["tool_call_id"] {
		case "c1":
			c := m["content"].(string)
			asked = strings.Contains(c, `"asked":true`) && strings.Contains(c, "an answer to: which repo?")
		case "c2":
			skipped = strings.HasPrefix(m["content"].(string), "not run: your turn ended with wait")
		}
	}
	if last := msgs[len(msgs)-1]["content"].(string); !asked || !skipped || !strings.Contains(last, "open-conduit") {
		t.Fatalf("resumed conversation: asked=%v skipped=%v last=%q", asked, skipped, last)
	}
}

func playbooks(t *testing.T) string {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "skills", "triage"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "skills", "triage", "SKILL.md"), []byte("---\nname: triage\n---\nTriage the issue.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// lastTold is the text of a request's last message.
func lastTold(r request) string {
	s, _ := r.Messages[len(r.Messages)-1]["content"].(string)
	return s
}

// TestNudgeThenNoOutcome tells a model that replied without ending its turn
// that nobody has seen the reply (#1903), then fails the attempt when it answers
// that with text too.
func TestNudgeThenNoOutcome(t *testing.T) {
	h := newHarness(t, text("I think it's fine"), text("still fine"))
	res := h.run(h.request(nil))
	if res.Outcome.Kind != domain.OutcomeFailed || resultData(t, res)["reason"] != "no_outcome" {
		t.Fatalf("%+v", res.Outcome)
	}
	got := h.ep.requests()
	if len(got) != 2 {
		t.Fatalf("%d requests", len(got))
	}
	if system, _ := got[0].Messages[0]["content"].(string); !strings.Contains(system, "text you write outside one is sent to nobody") {
		t.Errorf("the system message doesn't say where text goes: %q", system)
	}
	if told := lastTold(got[1]); !strings.HasPrefix(told, "Nobody has seen what you just wrote") || !strings.Contains(told, "declare_outcome") {
		t.Errorf("reminded with %q", told)
	}
}

// TestTextAfterACallIsRemindedAgain (#1903): a model that sent its answer once
// reminded, then wrote text, is told again that nobody has seen the text, rather
// than failed for an answer it did send, and not to send that answer twice.
func TestTextAfterACallIsRemindedAgain(t *testing.T) {
	h := newHarness(t,
		text("The answer is 4."),
		calls([3]string{"c1", "github_issue_comment", `{"body":"The answer is 4."}`}),
		text("I've answered."),
		calls([3]string{"c2", "declare_outcome", `{"kind":"completed","summary":"answered"}`}))
	res := h.run(h.request(nil))
	if res.Outcome.Kind != domain.OutcomeCompleted {
		t.Fatalf("%+v", res.Outcome)
	}
	got := h.ep.requests()
	if len(got) != 4 || lastTold(got[1]) != lastTold(got[3]) || !strings.HasPrefix(lastTold(got[3]), "Nobody has seen what you just wrote") {
		t.Fatalf("not reminded twice: %+v", got)
	}
	if !strings.Contains(lastTold(got[3]), "already sent your answer, don't send it again") {
		t.Errorf("reminded with %q", lastTold(got[3]))
	}
}

// TestTextWithTheEndingCallIsHeldOnce (#1903): an answer written in the reply that
// ends the turn would be lost with no reminder, so the call is held back and the
// model told. A model that makes the call again has decided, and isn't held again.
func TestTextWithTheEndingCallIsHeldOnce(t *testing.T) {
	declare := calls([3]string{"c1", "declare_outcome", `{"kind":"completed","summary":"answered"}`})
	for name, script := range map[string][]answer{
		"sends it": {saying("The answer is 4.", declare), calls([3]string{"c2", "github_issue_comment", `{"body":"The answer is 4."}`}), declare},
		"repeats":  {saying("All done.", declare), saying("All done.", declare)},
	} {
		h := newHarness(t, script...)
		res := h.run(h.request(nil))
		got, belt := h.ep.requests(), h.belt.recorded()
		if res.Outcome.Kind != domain.OutcomeCompleted || len(got) != len(script) || len(belt) != len(script)-1 {
			t.Fatalf("%s: %+v after %d requests and calls %+v", name, res.Outcome, len(got), belt)
		}
		if told := lastTold(got[1]); !strings.HasPrefix(told, "not run: nobody has seen the text you wrote with this call") {
			t.Errorf("%s: told %q", name, told)
		}
	}
}

// TestUnknownOutcomeKindSaysWhatToGive (#1903): a playbook's state given as the
// kind is answered with the kinds there are and that nothing else needs redoing.
// The host's refusal says neither, and a model answered with it posted again.
func TestUnknownOutcomeKindSaysWhatToGive(t *testing.T) {
	h := newHarness(t,
		calls([3]string{"c1", "declare_outcome", `{"kind":"done","summary":"answered"}`}),
		calls([3]string{"c2", "declare_outcome", `{"kind":"completed","status":"done","summary":"answered"}`}))
	res := h.run(h.request(nil))
	if belt := h.belt.recorded(); res.Outcome.Kind != domain.OutcomeCompleted || len(belt) != 1 {
		t.Fatalf("%+v, calls %+v", res.Outcome, belt)
	}
	told := lastTold(h.ep.requests()[1])
	for _, want := range []string{"error: kind must be completed, handoff or failed", "goes in status", "Only this call needs making again"} {
		if !strings.Contains(told, want) {
			t.Errorf("told %q, without %q", told, want)
		}
	}
}

// TestOperationCalledByItsOwnName (#1903): guidance and playbooks name an
// operation with its dots, so a call by that name is the operation's. The
// conversation sent back has the function's name, the only one a provider takes.
func TestOperationCalledByItsOwnName(t *testing.T) {
	h := newHarness(t,
		calls([3]string{"c1", "github.issue.comment", `{"body":"hi"}`}, [3]string{"c2", "github.issue.close", `{}`}),
		calls([3]string{"c3", "declare_outcome", `{"kind":"completed","summary":"done"}`}))
	h.run(h.request(nil))
	belt := h.belt.recorded()
	if len(belt) != 2 || belt[0].Operation != "github.issue.comment" || string(belt[0].Input) != `{"data":{"body":"hi"}}` {
		t.Fatalf("calls: %+v", belt)
	}
	msgs := h.ep.requests()[1].Messages
	raw, _ := json.Marshal(msgs[len(msgs)-3]["tool_calls"])
	if s := string(raw); !strings.Contains(s, `"name":"github_issue_comment"`) || strings.Contains(s, "github.issue.comment") {
		t.Errorf("sent back as %s", s)
	}
	// One it isn't granted is no tool of its, whichever way it is written.
	if told := lastTold(h.ep.requests()[1]); told != `error: there is no tool called "github.issue.close"` {
		t.Errorf("an operation it isn't granted: %q", told)
	}
}

// TestHandoffOnSize starts a fresh conversation from the last turn's note
// once its last request carried more than handoff_tokens.
func TestHandoffOnSize(t *testing.T) {
	h := newHarness(t,
		calls([3]string{"c1", "declare_outcome", `{"kind":"handoff","summary":"halfway through the list"}`}),
		calls([3]string{"c1", "declare_outcome", `{"kind":"completed","summary":"done"}`}))
	cfg := map[string]any{"handoff_tokens": 10}
	h.run(h.request(cfg))
	res := h.run(h.request(cfg))
	if d := resultData(t, res); d["kind"] != "handoff" || d["handoff_reason"] != "size" {
		t.Fatalf("data: %v", d)
	}
	msgs := h.ep.requests()[1].Messages
	if len(msgs) != 2 || !strings.Contains(msgs[1]["content"].(string), "## Handoff from your last session\n\nhalfway through the list") {
		t.Fatalf("fresh conversation: %v", msgs)
	}
	// The fresh conversation's first call has the same place and ID as the
	// last one's, but not the same request ID: the turn is in it.
	if belt := h.belt.recorded(); len(belt) != 2 || belt[0].RequestID == belt[1].RequestID {
		t.Fatalf("request IDs repeat across a handoff: %+v", belt)
	}
}

// TestInterrupt cancels the request in flight.
func TestInterrupt(t *testing.T) {
	gate := make(chan struct{})
	defer close(gate)
	h := newHarness(t, answer{body: text("late").body, gate: gate})
	r := h.request(nil)
	handle, err := h.e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	<-h.ep.seen
	if err := h.e.Interrupt(context.Background(), r.Execution.ID); err != nil {
		t.Fatal(err)
	}
	res, err := handle.Wait(context.Background())
	if err != nil || res.Outcome.Kind != domain.OutcomeFailed || resultData(t, res)["reason"] != "interrupted" {
		t.Fatalf("%+v %v", res, err)
	}
	if err := h.e.Inject(context.Background(), r.Execution.ID, event("late", "x", `{}`)); !errors.Is(err, extension.ErrNotAccepting) {
		t.Fatalf("inject after the end: %v", err)
	}
}

// TestStop ends a running attempt; a newer epoch refuses an older stop.
func TestStop(t *testing.T) {
	gate := make(chan struct{})
	defer close(gate)
	h := newHarness(t, answer{body: text("late").body, gate: gate})
	r := h.request(nil)
	r.Execution.Lease.Epoch = 3
	handle, err := h.e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	<-h.ep.seen
	if err := h.e.Stop(context.Background(), r.Execution.ID, 2); !errors.Is(err, chatcompletions.ErrSuperseded) {
		t.Fatalf("older stop: %v", err)
	}
	if err := h.e.Stop(context.Background(), r.Execution.ID, 3); err != nil {
		t.Fatal(err)
	}
	if res, _ := handle.Wait(context.Background()); resultData(t, res)["reason"] != "stopped" {
		t.Fatalf("%+v", res.Outcome)
	}
	if err := h.e.Stop(context.Background(), "unknown", 1); err != nil {
		t.Fatalf("stop of nothing: %v", err)
	}
	if err := h.e.Forget(context.Background(), r.Execution.ID); err != nil {
		t.Fatal(err)
	}
}

// TestCutOffCallsNotRepeated: a call an interrupt cuts off is left
// unanswered rather than saved as failed, and the next attempt (a new
// execution, whose calls the host doesn't replay) answers it as maybe run
// and doesn't make it again.
func TestCutOffCallsNotRepeated(t *testing.T) {
	h := newHarness(t,
		calls([3]string{"c1", "notes_lookup", `{"id":"a"}`}),
		calls([3]string{"c2", "declare_outcome", `{"kind":"completed","summary":"checked"}`}))
	h.belt.block = make(chan struct{})
	h.belt.entered = make(chan struct{}, 1)
	r := h.request(nil)
	handle, err := h.e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	<-h.belt.entered
	if err := h.e.Interrupt(context.Background(), r.Execution.ID); err != nil {
		t.Fatal(err)
	}
	if res, _ := handle.Wait(context.Background()); resultData(t, res)["reason"] != "interrupted" {
		t.Fatalf("%+v", res.Outcome)
	}
	if last := thread(t, h.e); last[len(last)-1].Role != "assistant" {
		t.Fatalf("the cut-off call was answered: %+v", last[len(last)-1])
	}
	h.belt.block = nil
	res := h.run(h.request(nil, r.Inputs...))
	if res.Outcome.Kind != domain.OutcomeCompleted {
		t.Fatalf("%+v %s", res.Outcome, res.Outcome.Data.Data)
	}
	if n := len(h.belt.recorded()); n != 2 {
		t.Fatalf("toolbelt calls: %+v, want the cut-off lookup once and the declaration", h.belt.recorded())
	}
	msgs := h.ep.requests()[1].Messages
	if tool := msgs[len(msgs)-1]; tool["role"] != "tool" || tool["tool_call_id"] != "c1" || !strings.Contains(tool["content"].(string), "may or may not have taken effect") {
		t.Fatalf("the cut-off call's answer: %v", tool)
	}
}

// TestModelFromWork: a binding with models sends the model the Work's
// context names when it is listed, and the binding's model otherwise.
func TestModelFromWork(t *testing.T) {
	declare := calls([3]string{"c1", "declare_outcome", `{"kind":"completed","summary":"done"}`})
	for _, c := range []struct{ context, want string }{
		{`{"model":"anthropic/claude-opus-5-5"}`, `"anthropic/claude-opus-5-5"`},
		{`{"model":"not-listed"}`, `"fake-model"`},
		{``, `"fake-model"`},
	} {
		h := newHarness(t, declare)
		r := h.request(map[string]any{"models": []string{"anthropic/claude-opus-5-5", "openai/gpt-5"}})
		if c.context != "" {
			r.Work.Context = domain.Payload{Schema: "setup.context.v1", Data: json.RawMessage(c.context)}
		}
		h.run(r)
		if got := string(h.ep.requests()[0].Body["model"]); got != c.want {
			t.Errorf("context %s: model %s, want %s", c.context, got, c.want)
		}
	}
	// Negative control: without models, the context's model is ignored.
	h := newHarness(t, declare)
	r := h.request(nil)
	r.Work.Context = domain.Payload{Schema: "setup.context.v1", Data: json.RawMessage(`{"model":"openai/gpt-5"}`)}
	h.run(r)
	if got := string(h.ep.requests()[0].Body["model"]); got != `"fake-model"` {
		t.Errorf("without models: %s", got)
	}
}

func TestConfig(t *testing.T) {
	ok := `{"base_url":"https://openrouter.ai/api/v1","model":"m"}`
	if _, err := chatcompletions.ParseConfig([]byte(ok)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{}`,
		`{"base_url":"ftp://x","model":"m"}`,
		`{"base_url":"https://u:p@x/v1","model":"m"}`,
		`{"base_url":"https://x/v1"}`,
		`{"base_url":"https://x/v1","model":"m","headers":{"Authorization":"Bearer x"}}`,
		`{"base_url":"https://x/v1","model":"m","headers":{"X-Api-Key":"x"}}`,
		`{"base_url":"https://x/v1","model":"m","request":{"messages":[]}}`,
		`{"base_url":"https://x/v1","model":"m","operations":["Bad Name"]}`,
		`{"base_url":"https://x/v1","model":"m","operations":["@github.author"]}`,
		`{"base_url":"https://x/v1","model":"m","operations":["!@github.author"]}`,
		`{"base_url":"https://x/v1","model":"m","operations":["!!github.issue.view"]}`,
		`{"base_url":"https://x/v1","model":"m","operations":["!declare_outcome"]}`,
		`{"base_url":"https://x/v1","model":"m","max_rounds":-1}`,
		`{"base_url":"https://x/v1","model":"m","unknown":1}`,
		`{"base_url":"https://x/v1","model":"m","models":[" "]}`,
	} {
		if _, err := chatcompletions.ParseConfig([]byte(bad)); !errors.Is(err, chatcompletions.ErrConfig) {
			t.Errorf("%s accepted", bad)
		}
	}
	if err := chatcompletions.ValidateConfig(json.RawMessage(`{"base_url":"https://x/v1","model":"m","api_key_secret":"k"}`), nil); err == nil {
		t.Error("an unselected api_key_secret accepted")
	}
	// A header carrying a selected secret is refused at run time.
	h := newHarness(t)
	res := h.run(h.request(map[string]any{"headers": map[string]string{"X-Title": "sk-secret"}}))
	if !res.Permanent || resultData(t, res)["reason"] != "invalid_config" || len(h.ep.requests()) != 0 {
		t.Fatalf("%+v", res)
	}
}

// TestLive shows the conversation so far while the attempt runs, in the
// transcript's form and tailed, and nothing once it has ended.
func TestLive(t *testing.T) {
	gate := make(chan struct{})
	h := newHarness(t,
		calls([3]string{"c1", "notes_lookup", `{"id":"a"}`}),
		answer{body: calls([3]string{"c2", "declare_outcome", `{"kind":"completed","summary":"done"}`}).body, gate: gate})
	r := h.request(nil)
	if _, err := h.e.Live(context.Background(), r.Execution.ID, 0); !errors.Is(err, extension.ErrNotLive) {
		t.Fatalf("live before the attempt: %v", err)
	}
	handle, err := h.e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	<-h.ep.seen
	<-h.ep.seen // the second request waits on the gate, after the tool result was saved
	out, err := h.e.Live(context.Background(), r.Execution.ID, 0)
	if err != nil || len(out) != 2 || out[0].Name != "transcript" || out[0].MediaType != chatcompletions.TranscriptMediaType {
		t.Fatalf("live: %+v %v", out, err)
	}
	lines := strings.Split(strings.TrimSuffix(string(out[0].Content), "\n"), "\n")
	var roles []string
	for _, l := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("line %q: %v", l, err)
		}
		roles = append(roles, fmt.Sprint(m["role"]))
	}
	if !slices.Equal(roles, []string{"system", "user", "assistant", "tool"}) || !strings.Contains(lines[3], "note a") || out[0].Size != int64(len(out[0].Content)) {
		t.Fatalf("live transcript: %v\n%s", roles, out[0].Content)
	}
	tailed, err := h.e.Live(context.Background(), r.Execution.ID, 10)
	if err != nil || len(tailed[0].Content) != 10 || tailed[0].Size != out[0].Size || !strings.HasSuffix(string(out[0].Content), string(tailed[0].Content)) {
		t.Fatalf("tailed: %+v %v", tailed, err)
	}
	close(gate)
	res, err := handle.Wait(context.Background())
	if err != nil || res.Outcome.Kind != domain.OutcomeCompleted {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := h.e.Live(context.Background(), r.Execution.ID, 0); !errors.Is(err, extension.ErrNotLive) {
		t.Fatalf("live after the attempt: %v", err)
	}
}
