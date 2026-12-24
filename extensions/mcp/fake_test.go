package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// The test binary is also the fake MCP server: run with fakeServerEnv set,
// it serves MCP over stdin and stdout. Its tools are read from the file
// fakeToolsEnv names on every tools/list, so a test changes them by
// rewriting it, and each tools/call it serves is appended to the file
// fakeCallsEnv names.
const (
	fakeServerEnv = "MCP_FAKE_SERVER"
	fakeToolsEnv  = "MCP_FAKE_TOOLS"
	fakeCallsEnv  = "MCP_FAKE_CALLS"
	// fakePackageEnv runs the test binary as a package: it starts the
	// fake server for the entry config the variable holds, prints the
	// server's pid and waits to be killed.
	fakePackageEnv = "MCP_FAKE_PACKAGE"
	// fakeLingerEnv keeps the fake server running after its stdin closes.
	fakeLingerEnv = "MCP_FAKE_LINGER"
	// fakeRunsEnv is the directory a package makes its servers' run
	// directories in, so the test that started it removes them.
	fakeRunsEnv = "MCP_FAKE_RUNS"
	// fakeLegacyEnv makes the fake speak only LegacyVersion: it knows no
	// server/discover and must be initialized. Without it the fake speaks
	// only ModernVersion and knows no initialize.
	fakeLegacyEnv = "MCP_FAKE_LEGACY"
	// fakeEventsEnv names the file the ModernVersion fake reads its event
	// types from on every events/list; fakeQueueEnv the file of
	// occurrences it has, which a poll's cursor indexes; fakePollErrEnv a
	// file whose JSON-RPC error, when it holds one, answers every poll;
	// and fakeTruncatedEnv a file whose presence marks a poll's result
	// truncated. Each events request is appended to the calls file as
	// <method>:<event>.
	fakeEventsEnv    = "MCP_FAKE_EVENTS"
	fakeQueueEnv     = "MCP_FAKE_QUEUE"
	fakePollErrEnv   = "MCP_FAKE_POLL_ERR"
	fakeTruncatedEnv = "MCP_FAKE_TRUNCATED"
	// fakeTasksEnv names the file of the tasks the fake holds, by ID;
	// with it the ModernVersion fake offers the tasks extension, and its
	// deploy tool answers a call that declares tasks with a new working
	// task. Each tasks request is appended to the calls file as
	// <method>:<task ID>.
	fakeTasksEnv = "MCP_FAKE_TASKS"
)

// fakeEnv is the environment an entry config gives the fake server: the
// file it reads its tools from and the one it records its calls in. The
// fake is this test binary, so in a race run it is race-built, and it gets
// the run's race detector settings (GORACE) the same way. A stdio server
// sees nothing else of its host's environment, and a race-built process
// sleeps a second as it exits unless GORACE says otherwise, which a test
// waited out for every server it stopped.
func fakeEnv(tools, calls string) map[string]string {
	env := map[string]string{fakeServerEnv: "1", fakeToolsEnv: tools, fakeCallsEnv: calls}
	if gorace := os.Getenv("GORACE"); gorace != "" {
		env["GORACE"] = gorace
	}
	return env
}

// fakeTask is a task the fake holds: a test sets its status, and its
// result or error, by rewriting the tasks file.
type fakeTask struct {
	Status string          `json:"status"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  map[string]any  `json:"error,omitempty"`
}

func readFakeTasks(path string) map[string]fakeTask {
	tasks := map[string]fakeTask{}
	raw, _ := os.ReadFile(path)
	_ = json.Unmarshal(raw, &tasks)
	return tasks
}

func writeFakeTasks(path string, tasks map[string]fakeTask) {
	b, _ := json.Marshal(tasks)
	_ = os.WriteFile(path, b, 0o600)
}

// declaresTasks reports whether a ModernVersion request declares the tasks
// extension in its client capabilities.
func declaresTasks(m message) bool {
	var p struct {
		Meta struct {
			Caps struct {
				Extensions map[string]json.RawMessage `json:"extensions"`
			} `json:"io.modelcontextprotocol/clientCapabilities"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(m.Params, &p)
	_, ok := p.Meta.Caps.Extensions[TasksExtension]
	return ok
}

// answerTasks answers a tasks request, or a call of deploy that becomes a
// task; ok is false for anything else.
func answerTasks(m message, f fakeEventFiles, callsFile string, reply map[string]any) bool {
	if f.tasks == "" {
		return false
	}
	var p struct {
		Name   string `json:"name"`
		TaskID string `json:"taskId"`
	}
	_ = json.Unmarshal(m.Params, &p)
	logCall := func(s string) {
		c, _ := os.OpenFile(callsFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		fmt.Fprintln(c, s)
		c.Close()
	}
	tasks := readFakeTasks(f.tasks)
	switch {
	case m.Method == "tools/call" && p.Name == "deploy" && declaresTasks(m):
		logCall("deploy")
		id := "task-" + strconv.Itoa(len(tasks)+1)
		tasks[id] = fakeTask{Status: "working"}
		writeFakeTasks(f.tasks, tasks)
		reply["result"] = map[string]any{"resultType": "task", "taskId": id, "status": "working", "createdAt": "2026-11-29T10:00:00Z",
			"lastUpdatedAt": "2026-11-29T10:00:00Z", "ttlMs": 86400000, "pollIntervalMs": 5000}
	case m.Method == "tasks/get" || m.Method == "tasks/cancel":
		logCall(m.Method + ":" + p.TaskID)
		if !declaresTasks(m) {
			reply["error"] = map[string]any{"code": -32021, "message": "Missing required client capability"}
			return true
		}
		t, ok := tasks[p.TaskID]
		if !ok {
			reply["error"] = map[string]any{"code": -32602, "message": "Task has expired"}
			return true
		}
		if m.Method == "tasks/cancel" {
			if t.Status == "working" || t.Status == "input_required" {
				tasks[p.TaskID] = fakeTask{Status: "cancelled"}
				writeFakeTasks(f.tasks, tasks)
			}
			reply["result"] = map[string]any{"resultType": "complete"}
			return true
		}
		res := map[string]any{"resultType": "complete", "taskId": p.TaskID, "status": t.Status, "createdAt": "2026-11-29T10:00:00Z",
			"lastUpdatedAt": "2026-11-29T10:00:00Z", "ttlMs": 86400000, "pollIntervalMs": 5000}
		switch t.Status {
		case "completed":
			res["result"] = t.Result
		case "failed":
			res["error"] = t.Error
		case "input_required":
			res["inputRequests"] = map[string]any{"q1": map[string]any{"method": "elicitation/create", "params": map[string]any{"message": "Which region?"}}}
		}
		reply["result"] = res
	default:
		return false
	}
	return true
}

// fakeEventFiles are the files of the fake's events.
type fakeEventFiles struct{ events, queue, pollErr, truncated, tasks string }

func fakeEventFilesFromEnv() fakeEventFiles {
	return fakeEventFiles{os.Getenv(fakeEventsEnv), os.Getenv(fakeQueueEnv), os.Getenv(fakePollErrEnv), os.Getenv(fakeTruncatedEnv), os.Getenv(fakeTasksEnv)}
}

// answerEvents answers an events request other than events/subscribe and
// events/unsubscribe, which only the HTTP fake serves; ok is false for
// any other method.
func answerEvents(m message, f fakeEventFiles, callsFile string, reply map[string]any) bool {
	if !strings.HasPrefix(m.Method, "events/") || f.events == "" {
		return false
	}
	var p struct {
		Name   string  `json:"name"`
		Cursor *string `json:"cursor"`
	}
	_ = json.Unmarshal(m.Params, &p)
	if m.Method != "events/list" {
		c, _ := os.OpenFile(callsFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		fmt.Fprintln(c, m.Method+":"+p.Name)
		c.Close()
	}
	switch m.Method {
	case "events/list":
		var events []ServerEvent
		raw, _ := os.ReadFile(f.events)
		_ = json.Unmarshal(raw, &events)
		reply["result"] = map[string]any{"resultType": "complete", "events": events}
	case "events/poll":
		if raw, _ := os.ReadFile(f.pollErr); len(raw) > 0 {
			if string(raw) == "exit" {
				// A stdio server that dies mid-request (stdio fakes
				// only: it is a process of its own).
				os.Exit(3)
			}
			reply["error"] = json.RawMessage(raw)
			return true
		}
		var queue []Occurrence
		raw, _ := os.ReadFile(f.queue)
		_ = json.Unmarshal(raw, &queue)
		from := len(queue)
		if p.Cursor != nil {
			from, _ = strconv.Atoi(*p.Cursor)
		}
		from = min(from, len(queue))
		_, err := os.Stat(f.truncated)
		reply["result"] = map[string]any{"resultType": "complete", "events": append([]Occurrence{}, queue[from:]...), "cursor": strconv.Itoa(len(queue)),
			"truncated": err == nil, "hasMore": false, "nextPollMs": 30000}
	default:
		reply["error"] = map[string]any{"code": -32601, "message": "unknown method"}
	}
	return true
}

// fakeExtensions are the extensions the ModernVersion fake offers.
var fakeExtensions = map[string]any{EventsExtension: map[string]any{"listChanged": true}}

// packageHost launches a server as it is asked, in a fresh directory
// under fakeRunsEnv.
type packageHost struct{}

func (packageHost) EntrySandbox(_ context.Context, _ domain.ID, entry string, _ extension.SandboxNeeds, l extension.SandboxLaunch) (extension.SandboxPlan, string, error) {
	dir, err := os.MkdirTemp(os.Getenv(fakeRunsEnv), entry+"-")
	return extension.SandboxPlan{Argv: l.Argv, Env: l.Env, Digest: "sha256:test"}, dir, err
}
func (packageHost) Secrets(_ context.Context, _ domain.ID, names ...string) (map[string]string, error) {
	out := map[string]string{}
	for _, n := range names {
		out[n] = "s3cret"
	}
	return out, nil
}
func (packageHost) Update(context.Context, string, string, func([]byte, bool) ([]byte, error)) error {
	return nil
}

func runPackage(raw string) int {
	b := New(Options{})
	out, err := b.Serve(context.Background(), packageHost{}, Call{Type: StdioType, Entry: "crm", Scope: "org", Config: json.RawMessage(raw), Operation: "lookup", Input: domain.Payload{Data: json.RawMessage(`{"id":"c-1"}`)}})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var res Result
	_ = json.Unmarshal(out.Data, &res)
	var block struct{ Text string }
	_ = json.Unmarshal(res.Content[0], &block)
	var seen struct{ PID int }
	_ = json.Unmarshal([]byte(block.Text), &seen)
	fmt.Println(seen.PID)
	_, _ = io.Copy(io.Discard, os.Stdin)
	return 0
}

func TestMain(m *testing.M) {
	if os.Getenv(fakeServerEnv) != "" {
		serveStdio(os.Stdin, os.Stdout)
		if os.Getenv(fakeLingerEnv) != "" {
			// A server that doesn't exit when its input closes. (A bare
			// select would be reported as a deadlock, which exits.)
			wait := make(chan os.Signal, 1)
			signal.Notify(wait, syscall.SIGUSR1)
			<-wait
		}
		os.Exit(0)
	}
	if raw := os.Getenv(fakePackageEnv); raw != "" {
		os.Exit(runPackage(raw))
	}
	os.Exit(m.Run())
}

func serveStdio(in io.Reader, out io.Writer) {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), maxMessage)
	for sc.Scan() {
		var m message
		if json.Unmarshal(sc.Bytes(), &m) != nil || len(m.ID) == 0 {
			continue
		}
		legacy := os.Getenv(fakeLegacyEnv) != ""
		// Ask the client something first, as a server of an older
		// revision may: the bridge must answer it and carry on.
		if legacy && m.Method == "tools/call" {
			fmt.Fprintln(out, `{"jsonrpc":"2.0","id":"s1","method":"roots/list"}`)
		}
		reply := answer(m, legacy, os.Getenv(fakeToolsEnv), os.Getenv(fakeCallsEnv), fakeEventFilesFromEnv())
		b, _ := json.Marshal(reply)
		fmt.Fprintln(out, string(b))
	}
}

// answer is the fake server's response to one request, as a server of
// LegacyVersion (legacy) or ModernVersion would give it. The tools are
// listed one to a page, so a client must follow the cursor. A
// ModernVersion request that doesn't name the revision in its _meta, with
// the client's capabilities, is refused.
func answer(m message, legacy bool, toolsFile, callsFile string, ev fakeEventFiles) map[string]any {
	reply := map[string]any{"jsonrpc": "2.0", "id": m.ID}
	if !legacy {
		var p struct {
			Meta map[string]json.RawMessage `json:"_meta"`
		}
		_ = json.Unmarshal(m.Params, &p)
		if string(p.Meta[metaVersion]) != `"`+ModernVersion+`"` || p.Meta[metaCapabilities] == nil {
			reply["error"] = map[string]any{"code": codeUnsupportedVersion, "message": "Unsupported protocol version", "data": map[string]any{"supported": []string{ModernVersion}}}
			return reply
		}
	}
	switch {
	case m.Method == "initialize" && legacy:
		reply["result"] = map[string]any{"protocolVersion": LegacyVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "fake", "version": "1"}}
	case m.Method == "server/discover" && !legacy:
		exts := maps.Clone(fakeExtensions)
		if ev.tasks != "" {
			exts[TasksExtension] = map[string]any{}
		}
		reply["result"] = map[string]any{"resultType": "complete", "supportedVersions": []string{ModernVersion},
			"capabilities": map[string]any{"tools": map[string]any{}, "extensions": exts},
			"_meta":        map[string]any{"io.modelcontextprotocol/serverInfo": map[string]string{"name": "fake", "version": "1"}}}
	case m.Method == "tools/list":
		var tools []ServerTool
		raw, _ := os.ReadFile(toolsFile)
		_ = json.Unmarshal(raw, &tools)
		var p struct{ Cursor string }
		_ = json.Unmarshal(m.Params, &p)
		i, _ := strconv.Atoi(p.Cursor)
		page := map[string]any{"tools": []ServerTool{}}
		if i < len(tools) {
			page["tools"] = tools[i : i+1]
			if i+1 < len(tools) {
				page["nextCursor"] = strconv.Itoa(i + 1)
			}
		}
		reply["result"] = page
	case !legacy && answerTasks(m, ev, callsFile, reply):
	case m.Method == "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.Unmarshal(m.Params, &p)
		f, _ := os.OpenFile(callsFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		fmt.Fprintln(f, p.Name)
		f.Close()
		switch p.Name {
		case "ask":
			reply["result"] = map[string]any{"resultType": "input_required", "requestState": "opaque"}
			return reply
		case "fail":
			reply["result"] = map[string]any{"isError": true, "content": []any{map[string]string{"type": "text", "text": "no such customer"}}}
		case "reject":
			reply["error"] = map[string]any{"code": -32602, "message": "bad arguments"}
		default:
			wd, _ := os.Getwd()
			text, _ := json.Marshal(map[string]any{"args": p.Arguments, "dir": wd, "token": os.Getenv("CRM_TOKEN"), "pid": os.Getpid(), "jailed": os.Getenv("JAILED"), "leaked": os.Getenv("DAEMON_SECRET")})
			reply["result"] = map[string]any{"content": []any{map[string]string{"type": "text", "text": string(text)}}, "structuredContent": map[string]any{"ok": true}}
		}
		if res, ok := reply["result"].(map[string]any); ok && !legacy {
			res["resultType"] = "complete"
		}
	default:
		if legacy || !answerEvents(m, ev, callsFile, reply) {
			reply["error"] = map[string]any{"code": -32601, "message": "unknown method"}
		}
	}
	return reply
}

// httpServer serves the fake over streamable HTTP: it requires the bearer
// token and answers tools/call as an event stream. As a LegacyVersion
// server (legacy) it assigns a session at initialize and requires it
// after; as a ModernVersion one it requires the revision, the method and
// a call's tool name as headers matching the body, and answers an error
// with an error status.
type httpServer struct {
	toolsFile, callsFile, token string
	legacy                      bool
	mu                          sync.Mutex
	sessions                    int
	headers                     []http.Header
	methods                     []string
	// events are the fake's event files. post delivers a signed body to
	// a webhook URL, as the server would, returning the status and body;
	// now is the server's clock, for the grants it makes. subscribed
	// holds each webhook subscription's URL and secret, by URL.
	events     fakeEventFiles
	post       func(url string, h http.Header, body []byte) (int, []byte)
	now        func() time.Time
	subscribed map[string]string
	// refuseSubscribe, when set, answers every subscribe with it.
	refuseSubscribe map[string]any
}

// send POSTs a signed body to url with secret, as the server delivers.
func (s *httpServer) send(url, secret, id string, body []byte) (int, []byte) {
	ts := strconv.FormatInt(s.now().Unix(), 10)
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("webhook-id", id)
	h.Set("webhook-timestamp", ts)
	h.Set("webhook-signature", Sign(secret, id, ts, body))
	h.Set("X-MCP-Subscription-Id", "sub_1")
	return s.post(url, h, body)
}

// subscribeEvents answers events/subscribe and events/unsubscribe.
func (s *httpServer) subscribeEvents(m message, reply map[string]any) {
	var p struct {
		Name     string `json:"name"`
		Delivery struct {
			URL    string `json:"url"`
			Secret string `json:"secret"`
		} `json:"delivery"`
		TTLMs int64 `json:"ttlMs"`
	}
	_ = json.Unmarshal(m.Params, &p)
	c, _ := os.OpenFile(s.callsFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	fmt.Fprintln(c, m.Method+":"+p.Name)
	c.Close()
	if m.Method == "events/unsubscribe" {
		s.mu.Lock()
		delete(s.subscribed, p.Delivery.URL)
		s.mu.Unlock()
		reply["result"] = map[string]any{"resultType": "complete"}
		return
	}
	if s.refuseSubscribe != nil {
		reply["error"] = s.refuseSubscribe
		return
	}
	if !strings.HasPrefix(p.Delivery.URL, "https://") || !strings.HasPrefix(p.Delivery.Secret, "whsec_") {
		reply["error"] = map[string]any{"code": -32602, "message": "InvalidParams"}
		return
	}
	s.mu.Lock()
	_, known := s.subscribed[p.Delivery.URL]
	s.mu.Unlock()
	if !known {
		// Verify the endpoint before delivering to it.
		nonce := "nonce-" + strconv.Itoa(len(p.Delivery.URL))
		status, body := s.send(p.Delivery.URL, p.Delivery.Secret, "msg_verification_1", []byte(`{"type":"verification","challenge":"`+nonce+`"}`))
		var echo struct{ Challenge string }
		if status/100 != 2 || json.Unmarshal(body, &echo) != nil || echo.Challenge != nonce {
			reply["error"] = map[string]any{"code": -32027, "message": "CallbackEndpointError", "data": map[string]any{"reason": "challenge_failed"}}
			return
		}
	}
	s.mu.Lock()
	if s.subscribed == nil {
		s.subscribed = map[string]string{}
	}
	s.subscribed[p.Delivery.URL] = p.Delivery.Secret
	s.mu.Unlock()
	reply["result"] = map[string]any{"resultType": "complete", "id": "sub_1", "refreshBefore": s.now().Add(time.Duration(p.TTLMs) * time.Millisecond).UTC().Format(time.RFC3339), "cursor": "c0", "truncated": false}
}

func (s *httpServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.headers = append(s.headers, r.Header.Clone())
	s.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+s.token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodDelete {
		if !s.legacy {
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
		return
	}
	var m message
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.methods = append(s.methods, m.Method)
	s.mu.Unlock()
	if s.legacy {
		if m.Method == "initialize" {
			s.mu.Lock()
			s.sessions++
			w.Header().Set("Mcp-Session-Id", "session-"+strconv.Itoa(s.sessions))
			s.mu.Unlock()
		} else if !strings.HasPrefix(r.Header.Get("Mcp-Session-Id"), "session-") {
			http.Error(w, "no session", http.StatusBadRequest)
			return
		}
	} else {
		var p struct{ Name string }
		_ = json.Unmarshal(m.Params, &p)
		var tp struct {
			TaskID string `json:"taskId"`
		}
		_ = json.Unmarshal(m.Params, &tp)
		named := m.Method == "tools/call" || strings.HasPrefix(m.Method, "events/") && m.Method != "events/list"
		task := strings.HasPrefix(m.Method, "tasks/")
		if r.Header.Get("MCP-Protocol-Version") != ModernVersion || r.Header.Get("Mcp-Method") != m.Method || (named && r.Header.Get("Mcp-Name") != p.Name) || (task && r.Header.Get("Mcp-Name") != tp.TaskID) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32020,"message":"Header mismatch"}}`, m.ID)
			return
		}
	}
	if len(m.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var reply map[string]any
	if !s.legacy && (m.Method == "events/subscribe" || m.Method == "events/unsubscribe") {
		reply = map[string]any{"jsonrpc": "2.0", "id": m.ID}
		s.subscribeEvents(m, reply)
	} else {
		reply = answer(m, s.legacy, s.toolsFile, s.callsFile, s.events)
	}
	b, _ := json.Marshal(reply)
	if e, ok := reply["error"].(map[string]any); ok && !s.legacy {
		w.Header().Set("Content-Type", "application/json")
		if e["code"] == -32601 {
			w.WriteHeader(http.StatusNotFound)
		} else {
			w.WriteHeader(http.StatusBadRequest)
		}
		_, _ = w.Write(b)
		return
	}
	if m.Method == "tools/call" {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{}}\n\n")
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

// writeTools writes the fake's tools.
func writeTools(t *testing.T, path string, tools ...ServerTool) {
	t.Helper()
	b, _ := json.Marshal(tools)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// calls are the tools the fake has served, in order.
func calls(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(raw))
}

func tempFile(t *testing.T, name string) string { return filepath.Join(t.TempDir(), name) }
