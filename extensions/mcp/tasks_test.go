package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

var deploySchema = json.RawMessage(`{"type":"object","properties":{"sha":{"type":"string"}},"required":["sha"]}`)

const deployDescription = "Deploy a commit to production.\nTakes about ten minutes."

func deployTool() Tool {
	return Tool{Name: "deploy", Description: deployDescription, InputSchema: deploySchema, Task: true}
}

// taskFixture is a fake server that offers tasks (unless plain), with its
// tools, calls and tasks files, and an mcp-stdio entry config listing
// deploy as a task tool.
type taskFixture struct {
	tools, calls, tasks string
	cfg                 json.RawMessage
}

func newTaskFixture(t *testing.T, plain bool) *taskFixture {
	t.Helper()
	f := &taskFixture{tools: tempFile(t, "tools.json"), calls: tempFile(t, "calls.txt"), tasks: tempFile(t, "tasks.json")}
	writeTools(t, f.tools, ServerTool{Name: "deploy", Description: deployDescription, InputSchema: deploySchema})
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{fakeServerEnv: "1", fakeToolsEnv: f.tools, fakeCallsEnv: f.calls}
	if !plain {
		env[fakeTasksEnv] = f.tasks
	}
	f.cfg, _ = json.Marshal(Config{Command: []string{self}, Env: env, Tools: []Tool{deployTool()}})
	return f
}

// set sets the fake's task id.
func (f *taskFixture) set(id string, task fakeTask) {
	tasks := readFakeTasks(f.tasks)
	tasks[id] = task
	writeFakeTasks(f.tasks, tasks)
}

func (f *taskFixture) call(t *testing.T, b *Bridge, h Host, work domain.ID, request string) (domain.Payload, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return b.Serve(ctx, h, Call{Type: StdioType, Entry: "ci", Scope: "org", Config: f.cfg, Operation: "deploy", RequestID: request, Work: work, Input: domain.Payload{Data: json.RawMessage(`{"sha":"abc123"}`)}})
}

func (f *taskFixture) wait(t *testing.T, b *Bridge, h EventHost, work domain.ID) (extension.WaitPlan, error) {
	t.Helper()
	return b.Wait(context.Background(), h, extension.Authority{WorkID: work, ScopeID: "org"}, waitCall(StdioType, "ci", f.cfg, "deploy_wait", `{"reason":"the deploy of abc123"}`))
}

// started starts a task from w1, checks the answer and returns the plan
// of w1's wait on it, with w1 parked on it.
func (f *taskFixture) started(t *testing.T, b *Bridge, h *eventsHost, clk *clock) extension.WaitPlan {
	t.Helper()
	h.works["w1"] = domain.Work{ID: "w1", State: domain.WorkRunning}
	out, err := f.call(t, b, h, "w1", "req-1")
	if err != nil {
		t.Fatal(err)
	}
	p := taskPayloadOf(t, out)
	if p.Status != "working" || p.Task != "task-1" || p.Wait != "deploy_wait" || !strings.Contains(p.Next, "mcp.ci.deploy_wait") {
		t.Fatalf("the answer = %+v", p)
	}
	plan, err := f.wait(t, b, h, "w1")
	if err != nil {
		t.Fatal(err)
	}
	h.park("w1", clk.Now())
	return plan
}

func taskPayloadOf(t *testing.T, p domain.Payload) TaskPayload {
	t.Helper()
	var out TaskPayload
	if p.Schema != SchemaTask || json.Unmarshal(p.Data, &out) != nil {
		t.Fatalf("payload of %s %s", p.Schema, p.Data)
	}
	return out
}

// A call the server runs as a task returns at once saying it is running;
// the tool's wait parks the Work on the task's key; the mcp-events task
// polls tasks/get when the server suggests, never sooner; and the task's
// completion is accepted on that key with the tool's result, which the
// wait's dependency wakes the Work with.
func TestTaskCallParksAndWakes(t *testing.T) {
	f := newTaskFixture(t, false)
	clk := &clock{now: t0}
	b := New(Options{Now: clk.Now})
	defer b.Close()
	b.Configure([]ConfiguredEntry{{Scope: "org", Name: "ci", Type: StdioType, Config: f.cfg}})
	h := newEventsHost(t)
	if ops, _ := Declared(StdioType, f.cfg); len(ops) != 2 || ops[1].Name != "deploy_wait" || ops[1].Kind != extension.EntryKindWait || ops[1].Toolset != DefaultToolset {
		t.Fatalf("declared = %+v", ops)
	}
	plan := f.started(t, b, h, clk)
	if h.woken == 0 {
		t.Fatal("the events task wasn't woken")
	}
	dep := plan.Dependencies[0]
	key := dep.SourceKey.ExternalID
	if !slices.Equal(plan.Wait.Match.Types, []string{TypeTaskWoke}) || dep.AliasType != TypeTaskWoke || dep.FromNow ||
		dep.SourceKey.Source != Namespace("org", "ci") || !slices.Equal(dep.Types, []string{TypeTaskEnded}) || !strings.Contains(plan.Wait.Description, "the deploy of abc123") {
		t.Fatalf("plan = %+v", plan)
	}
	if got := h.events(TypeTaskStatus, key); len(got) != 1 || taskPayloadOf(t, got[0].Data).Status != "working" {
		t.Fatalf("trail = %+v", got)
	}
	next, err := b.Tick(context.Background(), h)
	if err != nil || !next.Equal(t0.Add(5*time.Second)) || slices.Contains(calls(t, f.calls), "tasks/get:task-1") {
		t.Fatalf("a poll before it was due: next %v, %v, calls %v", next, err, calls(t, f.calls))
	}
	clk.Add(5 * time.Second)
	if _, err := b.Tick(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(calls(t, f.calls), "tasks/get:task-1") || len(h.events(TypeTaskEnded, "")) != 0 {
		t.Fatalf("calls %v, ended %+v", calls(t, f.calls), h.events(TypeTaskEnded, ""))
	}
	f.set("task-1", fakeTask{Status: "completed", Result: json.RawMessage(`{"resultType":"complete","content":[{"type":"text","text":"deployed abc123"}],"structuredContent":{"url":"https://example.com"}}`)})
	clk.Add(5 * time.Second)
	if _, err := b.Tick(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	ended := h.events(TypeTaskEnded, key)
	if len(ended) != 1 {
		t.Fatalf("ended = %+v", h.events(TypeTaskEnded, ""))
	}
	p := taskPayloadOf(t, ended[0].Data)
	if p.Status != "completed" || p.Result == nil || !strings.Contains(string(p.Result.Content[0]), "deployed abc123") || string(p.Result.StructuredContent) != `{"url":"https://example.com"}` {
		t.Fatalf("outcome = %+v", p)
	}
	statuses := h.events(TypeTaskStatus, key)
	if len(statuses) != 2 || taskPayloadOf(t, statuses[1].Data).Status != "completed" {
		t.Fatalf("each status change isn't in the trail: %+v", statuses)
	}
	alias := domain.Event{Type: TypeTaskWoke, CausationID: ended[0].ID}
	text, ok := RenderEvent(alias, func(id domain.ID) (domain.Event, bool) { return ended[0], id == ended[0].ID })
	if !ok || !strings.Contains(text, "mcp.ci.deploy finished") || !strings.Contains(text, "deployed abc123") {
		t.Fatalf("render = %q", text)
	}
	// Waiting again after it ended wakes at once: the dependency counts
	// the outcome already accepted.
	again, err := f.wait(t, b, h, "w1")
	if err != nil || again.Dependencies[0].SourceKey != dep.SourceKey || again.Dependencies[0].FromNow {
		t.Fatalf("a second wait = %+v, %v", again, err)
	}
	// Once the Work ends the task is forgotten, and nothing more is asked.
	h.finish("w1", domain.WorkCompleted)
	before := len(calls(t, f.calls))
	clk.Add(doneRecheck)
	if _, err := b.Tick(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if left, _ := h.List(context.Background(), TasksNamespace, ""); len(left) != 0 || len(calls(t, f.calls)) != before {
		t.Fatalf("tasks left %d, calls %v", len(left), calls(t, f.calls))
	}
}

// A task that fails wakes the wait with the server's error; one whose
// tool reports an error with the tool's result and the error; one that
// asks for input, which the bridge can't give, is cancelled and wakes it
// with why; and one the server no longer knows wakes it as failed.
func TestTaskFailures(t *testing.T) {
	for _, c := range []struct {
		name   string
		task   *fakeTask
		want   string
		cancel bool
	}{
		{"failed", &fakeTask{Status: "failed", Error: map[string]any{"code": -32603, "message": "the build broke"}}, "the build broke", false},
		{"tool error", &fakeTask{Status: "completed", Result: json.RawMessage(`{"content":[{"type":"text","text":"no such commit"}],"isError":true}`)}, "no such commit", false},
		{"input required", &fakeTask{Status: "input_required"}, "asked for input", true},
		{"expired", nil, "no longer knows the task", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newTaskFixture(t, false)
			clk := &clock{now: t0}
			b := New(Options{Now: clk.Now})
			defer b.Close()
			b.Configure([]ConfiguredEntry{{Scope: "org", Name: "ci", Type: StdioType, Config: f.cfg}})
			h := newEventsHost(t)
			plan := f.started(t, b, h, clk)
			if c.task != nil {
				f.set("task-1", *c.task)
			} else {
				writeFakeTasks(f.tasks, map[string]fakeTask{})
			}
			clk.Add(5 * time.Second)
			if _, err := b.Tick(context.Background(), h); err != nil {
				t.Fatal(err)
			}
			ended := h.events(TypeTaskEnded, plan.Dependencies[0].SourceKey.ExternalID)
			if len(ended) != 1 {
				t.Fatalf("ended = %+v", ended)
			}
			p := taskPayloadOf(t, ended[0].Data)
			if p.Status != "failed" || !strings.Contains(p.Reason, c.want) {
				t.Fatalf("outcome = %+v", p)
			}
			if c.name == "failed" && (p.Error == nil || p.Error.Message != "the build broke") {
				t.Fatalf("the server's error = %+v", p.Error)
			}
			if c.name == "tool error" && p.Result == nil {
				t.Fatal("the tool's result is missing")
			}
			if got := slices.Contains(calls(t, f.calls), "tasks/cancel:task-1"); got != c.cancel {
				t.Fatalf("cancelled %v, calls %v", got, calls(t, f.calls))
			}
			if text, ok := RenderEvent(ended[0], nil); !ok || !strings.Contains(text, "mcp.ci.deploy failed") {
				t.Fatalf("render = %q", text)
			}
			// It isn't polled again.
			before := len(calls(t, f.calls))
			clk.Add(time.Minute)
			if _, err := b.Tick(context.Background(), h); err != nil {
				t.Fatal(err)
			}
			if len(calls(t, f.calls)) != before {
				t.Fatalf("polled after it ended: %v", calls(t, f.calls))
			}
		})
	}
}

// A Work that is cancelled while its task runs has the task cancelled on
// the server, which the trail records, and the bridge stops polling it.
func TestCancelledWorkCancelsItsTask(t *testing.T) {
	f := newTaskFixture(t, false)
	clk := &clock{now: t0}
	b := New(Options{Now: clk.Now})
	defer b.Close()
	b.Configure([]ConfiguredEntry{{Scope: "org", Name: "ci", Type: StdioType, Config: f.cfg}})
	h := newEventsHost(t)
	plan := f.started(t, b, h, clk)
	h.finish("w1", domain.WorkCancelled)
	clk.Add(5 * time.Second)
	if _, err := b.Tick(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if got := calls(t, f.calls); !slices.Contains(got, "tasks/cancel:task-1") || slices.Contains(got, "tasks/get:task-1") {
		t.Fatalf("calls = %v", got)
	}
	if readFakeTasks(f.tasks)["task-1"].Status != "cancelled" {
		t.Fatalf("the server's task = %+v", readFakeTasks(f.tasks))
	}
	trail := h.events(TypeTaskStatus, plan.Dependencies[0].SourceKey.ExternalID)
	if len(trail) != 2 || taskPayloadOf(t, trail[1].Data).Status != "cancelled" {
		t.Fatalf("trail = %+v", trail)
	}
	if left, _ := h.List(context.Background(), TasksNamespace, ""); len(left) != 0 {
		t.Fatalf("still followed: %d", len(left))
	}
	clk.Add(time.Hour)
	before := len(calls(t, f.calls))
	if _, err := b.Tick(context.Background(), h); err != nil || len(calls(t, f.calls)) != before {
		t.Fatalf("polled after the Work ended: %v %v", err, calls(t, f.calls))
	}
}

// A call that isn't retry_safe starts at most one task: a repeat of the
// same request answers that the first is running, and the mark records
// its task; one cut off after it reached the server isn't sent again, so
// it can't start a second.
func TestTaskCallRetries(t *testing.T) {
	f := newTaskFixture(t, false)
	clk := &clock{now: t0}
	b := New(Options{Now: clk.Now})
	defer b.Close()
	h := newEventsHost(t)
	h.works["w1"] = domain.Work{ID: "w1", State: domain.WorkRunning}
	first, err := f.call(t, b, h, "w1", "req-1")
	if err != nil {
		t.Fatal(err)
	}
	again, err := f.call(t, b, h, "w1", "req-1")
	if err != nil || again.Schema != SchemaTask || string(again.Data) != string(first.Data) {
		t.Fatalf("the repeat = %s %s %v", again.Schema, again.Data, err)
	}
	raw, _, _ := h.Get(context.Background(), CallsNamespace, markKey(Call{Scope: "org", Entry: "ci", Operation: "deploy", RequestID: "req-1", Work: "w1"}))
	var m callMark
	if json.Unmarshal(raw, &m) != nil || m.Task != "task-1" {
		t.Fatalf("mark = %s", raw)
	}
	if n := len(readFakeTasks(f.tasks)); n != 1 {
		t.Fatalf("the server holds %d tasks", n)
	}

	// Over HTTP, a call the server took and started a task for, whose
	// answer never came back.
	srv := &httpServer{toolsFile: f.tools, callsFile: tempFile(t, "calls.txt"), token: "tok", events: fakeEventFiles{tasks: tempFile(t, "tasks.json")}}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Mcp-Method") == "tools/call" {
			srv.ServeHTTP(httptest.NewRecorder(), r)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		srv.ServeHTTP(w, r)
	}))
	defer ts.Close()
	cfg, _ := json.Marshal(Config{URL: ts.URL + "/mcp", BearerSecret: "api", Tools: []Tool{deployTool()}})
	hb := New(Options{HTTPClient: ts.Client(), Now: clk.Now})
	defer hb.Close()
	call := func() error {
		_, err := hb.Serve(context.Background(), h, Call{Type: HTTPType, Entry: "ci", Scope: "org", Config: cfg, Operation: "deploy", RequestID: "req-2", Work: "w1", Input: domain.Payload{Data: json.RawMessage(`{"sha":"abc123"}`)}})
		return err
	}
	if err := call(); code(err) != "server_unavailable" {
		t.Fatalf("cut off = %v", err)
	}
	if err := call(); code(err) != "unknown_outcome" {
		t.Fatalf("the repeat = %v, want unknown_outcome", err)
	}
	if n := len(readFakeTasks(srv.events.tasks)); n != 1 {
		t.Fatalf("the server holds %d tasks, want 1", n)
	}
}

// A task tool on a server that doesn't offer tasks, or called outside a
// Work, is answered at once as any call is; and a wait with no task to
// wait on is refused.
func TestTaskToolAnsweredAtOnce(t *testing.T) {
	plain := newTaskFixture(t, true)
	b := New(Options{Now: (&clock{now: t0}).Now})
	defer b.Close()
	h := newEventsHost(t)
	out, err := plain.call(t, b, h, "w1", "")
	if err != nil || out.Schema != ResultSchema {
		t.Fatalf("a server without tasks = %s %s %v", out.Schema, out.Data, err)
	}
	if _, err := plain.wait(t, b, h, "w1"); code(err) != "no_task" {
		t.Fatalf("a wait with no task = %v", err)
	}
	f := newTaskFixture(t, false)
	if out, err := f.call(t, b, h, "", ""); err != nil || out.Schema != ResultSchema {
		t.Fatalf("outside a Work = %s %s %v", out.Schema, out.Data, err)
	}
	// A host that can't follow a task gets the answer at once too.
	if out, err := f.call(t, b, h.fakeHost, "w1", ""); err != nil || out.Schema != ResultSchema {
		t.Fatalf("a host without events = %s %v", out.Schema, err)
	}
	if n := len(readFakeTasks(f.tasks)); n != 0 {
		t.Fatalf("the server holds %d tasks", n)
	}
	if got := calls(t, f.calls); !slices.Equal(got, []string{"deploy", "deploy"}) {
		t.Fatalf("calls = %v", got)
	}
}

// A task tool's wait is named like an event's, and must not collide with
// another of the entry's operations.
func TestTaskToolConfig(t *testing.T) {
	for _, tools := range [][]Tool{
		{deployTool(), {Name: "deploy_wait", Description: "x", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		{{Name: "deploy_wait", Description: "x", InputSchema: json.RawMessage(`{"type":"object"}`)}, deployTool()},
	} {
		raw, _ := json.Marshal(Config{Command: []string{"srv"}, Tools: tools})
		if _, err := Parse(StdioType, raw); err == nil {
			t.Fatalf("%+v: accepted", tools)
		}
	}
	raw, _ := json.Marshal(Config{Command: []string{"srv"}, Tools: []Tool{deployTool()}, Events: []Event{{Name: "deploy", Description: "x", InputSchema: json.RawMessage(`{"type":"object"}`), PayloadSchema: json.RawMessage(`{"type":"object"}`)}}})
	if _, err := Parse(StdioType, raw); err == nil {
		t.Fatal("a tool's wait named like an event's was accepted")
	}
	cfg, _ := Parse(StdioType, json.RawMessage(`{"command":["srv"],"tools":[{"name":"deploy","description":"d","input_schema":{"type":"object"},"task":true}]}`))
	if !cfg.Follows() {
		t.Fatal("an entry with a task tool has no ingress source")
	}
}

// A Work that calls a task tool twice waits for each call's own task by
// the task each call answered with; without one the wait is refused as
// ambiguous, and each wait wakes with its own task's result.
func TestTwoTasksFromOneWork(t *testing.T) {
	f := newTaskFixture(t, false)
	clk := &clock{now: t0}
	b := New(Options{Now: clk.Now})
	defer b.Close()
	b.Configure([]ConfiguredEntry{{Scope: "org", Name: "ci", Type: StdioType, Config: f.cfg}})
	h := newEventsHost(t)
	h.works["w1"] = domain.Work{ID: "w1", State: domain.WorkRunning}
	var ids []string
	for _, req := range []string{"req-1", "req-2"} {
		out, err := f.call(t, b, h, "w1", req)
		if err != nil {
			t.Fatal(err)
		}
		p := taskPayloadOf(t, out)
		if !strings.Contains(p.Next, `task "`+p.Task+`"`) {
			t.Fatalf("next = %q", p.Next)
		}
		ids = append(ids, p.Task)
	}
	if _, err := f.wait(t, b, h, "w1"); code(err) != "ambiguous_task" {
		t.Fatalf("a wait that doesn't say which = %v", err)
	}
	waitFor := func(id string) (extension.WaitPlan, error) {
		return b.Wait(context.Background(), h, extension.Authority{WorkID: "w1", ScopeID: "org"}, waitCall(StdioType, "ci", f.cfg, "deploy_wait", `{"reason":"the deploy","task":"`+id+`"}`))
	}
	if _, err := waitFor("task-9"); code(err) != "no_task" {
		t.Fatalf("a task no call started = %v", err)
	}
	first, err := waitFor(ids[0])
	if err != nil {
		t.Fatal(err)
	}
	second, err := waitFor(ids[1])
	if err != nil {
		t.Fatal(err)
	}
	if first.Dependencies[0].SourceKey == second.Dependencies[0].SourceKey {
		t.Fatal("both waits are on the same task")
	}
	f.set(ids[0], fakeTask{Status: "completed", Result: json.RawMessage(`{"content":[{"type":"text","text":"first"}]}`)})
	f.set(ids[1], fakeTask{Status: "completed", Result: json.RawMessage(`{"content":[{"type":"text","text":"second"}]}`)})
	clk.Add(5 * time.Second)
	if _, err := b.Tick(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	for i, plan := range []extension.WaitPlan{first, second} {
		ended := h.events(TypeTaskEnded, plan.Dependencies[0].SourceKey.ExternalID)
		want := []string{"first", "second"}[i]
		if len(ended) != 1 || !strings.Contains(string(taskPayloadOf(t, ended[0].Data).Result.Content[0]), want) {
			t.Fatalf("task %s: %+v", ids[i], ended)
		}
	}
}

// A task whose entry no longer runs the tool as a task is cancelled on
// the server before the wait is told it failed, so failed means it isn't
// running; one whose entry is gone can't be, and the wait is told so.
func TestTaskConfigDropped(t *testing.T) {
	for _, dropped := range []bool{false, true} {
		f := newTaskFixture(t, false)
		clk := &clock{now: t0}
		b := New(Options{Now: clk.Now})
		b.Configure([]ConfiguredEntry{{Scope: "org", Name: "ci", Type: StdioType, Config: f.cfg}})
		h := newEventsHost(t)
		plan := f.started(t, b, h, clk)
		var cfg Config
		_ = json.Unmarshal(f.cfg, &cfg)
		cfg.Tools[0].Task = false
		raw, _ := json.Marshal(cfg)
		entries := []ConfiguredEntry{{Scope: "org", Name: "ci", Type: StdioType, Config: raw}}
		if dropped {
			entries = nil
		}
		b.Configure(entries)
		clk.Add(5 * time.Second)
		if _, err := b.Tick(context.Background(), h); err != nil {
			t.Fatal(err)
		}
		ended := h.events(TypeTaskEnded, plan.Dependencies[0].SourceKey.ExternalID)
		if len(ended) != 1 || taskPayloadOf(t, ended[0].Data).Status != "failed" {
			t.Fatalf("dropped %v: ended %+v", dropped, ended)
		}
		cancelled := slices.Contains(calls(t, f.calls), "tasks/cancel:task-1")
		if cancelled == dropped || (readFakeTasks(f.tasks)["task-1"].Status == "cancelled") == dropped {
			t.Fatalf("dropped %v: cancelled %v, calls %v", dropped, cancelled, calls(t, f.calls))
		}
		if reason := taskPayloadOf(t, ended[0].Data).Reason; dropped != strings.Contains(reason, "couldn't ask") {
			t.Fatalf("dropped %v: reason %q", dropped, reason)
		}
		b.Close()
	}
}
