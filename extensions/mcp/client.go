package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-conduit/open-conduit/protocol/pipe"
)

// The MCP revisions the bridge speaks. ModernVersion is stateless: each
// request names its revision and the client's capabilities in its _meta,
// and the server's capabilities come from server/discover. LegacyVersion
// is what the bridge asks for at initialize when a server doesn't speak
// ModernVersion; a server that answers with another revision it supports
// is spoken to in that one, since the bridge uses only initialize,
// tools/list and tools/call, which every revision from 2024-11-05 to
// 2025-11-25 carries the same way.
const (
	ModernVersion = "2026-07-28"
	LegacyVersion = "2025-06-18"
)

// EventsExtension is the extension a server offers events with, which the
// bridge's event waits use; TasksExtension is the one a server runs a
// long tool call as a task with (tasks.go).
const (
	EventsExtension = "io.modelcontextprotocol/events"
	TasksExtension  = "io.modelcontextprotocol/tasks"
)

// The _meta keys of a ModernVersion request.
const (
	metaVersion      = "io.modelcontextprotocol/protocolVersion"
	metaClientInfo   = "io.modelcontextprotocol/clientInfo"
	metaCapabilities = "io.modelcontextprotocol/clientCapabilities"
)

// codeUnsupportedVersion is the error a ModernVersion server answers a
// request in a revision it doesn't speak with, listing those it does.
const codeUnsupportedVersion = -32022

// discoverWait bounds the wait for an answer to server/discover. A server
// that speaks only an older revision may never answer a request it
// doesn't know before initialize, and the bridge then initializes it.
var discoverWait = 5 * time.Second

var clientInfo = map[string]string{"name": "open-conduit-mcp-bridge", "version": "1"}

// maxMessage bounds one message from a server.
const maxMessage = 16 << 20

// ServerTool is a tool as a server lists it.
type ServerTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// CallResult is a tools/call result.
type CallResult struct {
	Content           []json.RawMessage `json:"content"`
	StructuredContent json.RawMessage   `json:"structuredContent,omitempty"`
	IsError           bool              `json:"isError,omitempty"`
	// ResultType is "complete", "input_required" or, to a client that
	// declared the tasks extension, "task" in ModernVersion, and absent
	// before it.
	ResultType string `json:"resultType,omitempty"`
	// The task, when ResultType is "task".
	ServerTask
}

// ServerTask is a task as the tasks extension describes it: in a
// tools/call result of resultType "task", or a tasks/get result, which
// carries the call's result once it completed and its error once it
// failed.
type ServerTask struct {
	TaskID         string          `json:"taskId,omitempty"`
	Status         string          `json:"status,omitempty"`
	StatusMessage  string          `json:"statusMessage,omitempty"`
	CreatedAt      string          `json:"createdAt,omitempty"`
	LastUpdatedAt  string          `json:"lastUpdatedAt,omitempty"`
	TTLMs          *int64          `json:"ttlMs,omitempty"`
	PollIntervalMs int64           `json:"pollIntervalMs,omitempty"`
	Result         json.RawMessage `json:"result,omitempty"`
	Error          *rpcError       `json:"error,omitempty"`
	InputRequests  json.RawMessage `json:"inputRequests,omitempty"`
}

// rpcError is a JSON-RPC error a server answered.
type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("server error %d: %s", e.Code, e.Message) }

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// transport carries JSON-RPC messages to one server. roundTrip sends a
// request and returns its response; notify sends a notification. headers
// are the request's HTTP headers, which only the HTTP transport sends.
type transport interface {
	roundTrip(ctx context.Context, id int64, req []byte, headers http.Header) (message, error)
	notify(ctx context.Context, msg []byte, headers http.Header) error
	close() error
}

// session is a connection to a server in the revision it was found to
// speak: ModernVersion (modern), or the one it answered initialize with.
type session struct {
	t       transport
	nextID  atomic.Int64
	modern  bool
	version string
	// extensions are the extensions a ModernVersion server offers, from
	// server/discover (capabilities.extensions), by identifier.
	extensions map[string]json.RawMessage
}

// offers reports whether the server offers the extension.
func (s *session) offers(extension string) bool {
	_, ok := s.extensions[extension]
	return ok
}

// request is a request's body and its HTTP headers. A ModernVersion
// request carries the revision, the client and its capabilities in its
// _meta, and over HTTP the revision, the method and, for tools/call, the
// tool's name (for tasks/*, the task's ID) as headers too. The client
// declares an extension only on the requests that use it: events on
// events/*, and tasks on tasks/* and on a tools/call that may become a
// task (tasks).
func (s *session) request(id int64, method string, params map[string]any, tasks bool) ([]byte, http.Header) {
	h := http.Header{}
	if s.version != "" {
		h.Set("MCP-Protocol-Version", s.version)
	}
	if s.modern {
		if params == nil {
			params = map[string]any{}
		}
		caps := map[string]any{}
		switch {
		case strings.HasPrefix(method, "events/"):
			caps["extensions"] = map[string]any{EventsExtension: map[string]any{}}
		case strings.HasPrefix(method, "tasks/") || tasks:
			caps["extensions"] = map[string]any{TasksExtension: map[string]any{}}
		}
		params["_meta"] = map[string]any{metaVersion: s.version, metaClientInfo: clientInfo, metaCapabilities: caps}
		h.Set("Mcp-Method", method)
		if name, ok := params["name"].(string); ok && (method == "tools/call" || strings.HasPrefix(method, "events/")) {
			h.Set("Mcp-Name", headerText(name))
		}
		if id, ok := params["taskId"].(string); ok && strings.HasPrefix(method, "tasks/") {
			h.Set("Mcp-Name", headerText(id))
		}
	}
	var p any
	if len(params) > 0 {
		p = params
	}
	b, _ := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int64  `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{"2.0", id, method, p})
	return b, h
}

// call sends a request, with extra headers (over HTTP), and decodes its
// result into out.
func (s *session) call(ctx context.Context, method string, params map[string]any, extra http.Header, out any) error {
	return s.send(ctx, method, params, extra, false, out)
}

// send is call, declaring the tasks extension on a tools/call when tasks.
func (s *session) send(ctx context.Context, method string, params map[string]any, extra http.Header, tasks bool, out any) error {
	id := s.nextID.Add(1)
	req, h := s.request(id, method, params, tasks)
	for k, v := range extra {
		h[k] = v
	}
	resp, err := s.t.roundTrip(ctx, id, req, h)
	if err != nil {
		return err
	}
	if resp.Error != nil {
		return resp.Error
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(resp.Result, out); err != nil {
		return fmt.Errorf("the server's %s result is malformed", method)
	}
	return nil
}

// start opens a session over t. It asks the server with server/discover
// whether it speaks ModernVersion, and initializes it in an older
// revision when it doesn't: when it answers with an error, an HTTP error
// status, a result that doesn't list ModernVersion, or not at all.
func start(ctx context.Context, t transport) (*session, error) {
	s := &session{t: t, modern: true, version: ModernVersion}
	modern, err := s.discover(ctx)
	if err != nil {
		return nil, err
	}
	if modern {
		return s, nil
	}
	s.modern, s.version, s.extensions = false, "", nil
	if err := s.initialize(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// errRevision is a server that speaks no revision the bridge does.
var errRevision = errors.New("the server speaks only revisions of MCP the bridge doesn't")

// discover asks the server for its revisions and capabilities, and
// reports whether it speaks ModernVersion.
func (s *session) discover(ctx context.Context) (bool, error) {
	probe, cancel := context.WithTimeout(ctx, discoverWait)
	defer cancel()
	var res struct {
		SupportedVersions []string `json:"supportedVersions"`
		Capabilities      struct {
			Extensions map[string]json.RawMessage `json:"extensions"`
		} `json:"capabilities"`
	}
	err := s.call(probe, "server/discover", nil, nil, &res)
	var rpc *rpcError
	var status *statusError
	switch {
	case err == nil:
		if !slices.Contains(res.SupportedVersions, ModernVersion) {
			return false, nil
		}
		s.extensions = res.Capabilities.Extensions
		return true, nil
	case errors.As(err, &rpc):
		if rpc.Code == codeUnsupportedVersion {
			// A server of a later revision: initialize serves it only
			// if it also speaks an older one.
			var data struct {
				Supported []string `json:"supported"`
			}
			_ = json.Unmarshal(rpc.Data, &data)
			if len(data.Supported) > 0 && !slices.ContainsFunc(data.Supported, func(v string) bool { return v < ModernVersion }) {
				return false, fmt.Errorf("server/discover: %w: %s", errRevision, strings.Join(data.Supported, ", "))
			}
		}
		return false, nil
	case errors.As(err, &status):
		return false, nil
	case ctx.Err() == nil && probe.Err() != nil:
		// No answer: a server that ignores what it doesn't know.
		return false, nil
	}
	return false, fmt.Errorf("server/discover: %w", err)
}

// initialize starts a session in an older revision.
func (s *session) initialize(ctx context.Context) error {
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	params := map[string]any{"protocolVersion": LegacyVersion, "capabilities": map[string]any{}, "clientInfo": clientInfo}
	if err := s.call(ctx, "initialize", params, nil, &init); err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	if init.ProtocolVersion == "" {
		return errors.New("initialize: the server named no protocol version")
	}
	s.version = init.ProtocolVersion
	h := http.Header{}
	h.Set("MCP-Protocol-Version", s.version)
	if err := s.t.notify(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`), h); err != nil {
		return fmt.Errorf("initialized: %w", err)
	}
	return nil
}

// maxPages bounds a tools/list walk.
const maxPages = 50

// tools lists every tool the server offers now.
func (s *session) tools(ctx context.Context) ([]ServerTool, error) {
	var all []ServerTool
	cursor := ""
	for range maxPages {
		var params map[string]any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		var page struct {
			Tools      []ServerTool `json:"tools"`
			NextCursor string       `json:"nextCursor,omitempty"`
		}
		if err := s.call(ctx, "tools/list", params, nil, &page); err != nil {
			return nil, fmt.Errorf("tools/list: %w", err)
		}
		all = append(all, page.Tools...)
		if page.NextCursor == "" {
			return all, nil
		}
		cursor = page.NextCursor
	}
	return nil, errors.New("tools/list: the server's list doesn't end")
}

// errInputRequired is a ModernVersion server asking for input before it
// completes a call. The bridge declares no client capabilities, so it has
// none to give.
var errInputRequired = errors.New("the server asked for input before completing the call, which the bridge can't give")

// callTool calls a tool. schema is the tool's pinned input schema: over
// HTTP in ModernVersion, the arguments it marks with x-mcp-header go as
// Mcp-Param headers too. With tasks, the call declares the tasks
// extension, so the server may answer with a task (resultType "task").
func (s *session) callTool(ctx context.Context, name string, schema, args json.RawMessage, tasks bool) (CallResult, error) {
	if len(bytes.TrimSpace(args)) == 0 || string(bytes.TrimSpace(args)) == "null" {
		args = json.RawMessage(`{}`)
	}
	var extra http.Header
	if _, ok := s.t.(*httpTransport); ok && s.modern {
		var err error
		if extra, err = paramHeaders(schema, args); err != nil {
			return CallResult{}, err
		}
	}
	var out CallResult
	err := s.send(ctx, "tools/call", map[string]any{"name": name, "arguments": args}, extra, tasks, &out)
	if err == nil && out.ResultType == "input_required" {
		return CallResult{}, &rpcError{Code: -32603, Message: errInputRequired.Error()}
	}
	if err == nil && out.ResultType == "task" && (!tasks || out.TaskID == "") {
		return CallResult{}, errors.New("the server answered with a task the bridge didn't ask for, or one without an ID")
	}
	return out, err
}

// getTask asks for a task's state, and its result once it has one.
func (s *session) getTask(ctx context.Context, id string) (ServerTask, error) {
	var out ServerTask
	err := s.call(ctx, "tasks/get", map[string]any{"taskId": id}, nil, &out)
	return out, err
}

// cancelTask asks the server to cancel a task. Cancelling is cooperative:
// the server may finish it anyway.
func (s *session) cancelTask(ctx context.Context, id string) error {
	return s.call(ctx, "tasks/cancel", map[string]any{"taskId": id}, nil, nil)
}

// ServerEvent is an event type as a server lists it (events/list).
type ServerEvent struct {
	Name          string          `json:"name"`
	Description   string          `json:"description,omitempty"`
	Delivery      []string        `json:"delivery,omitempty"`
	InputSchema   json.RawMessage `json:"inputSchema,omitempty"`
	PayloadSchema json.RawMessage `json:"payloadSchema,omitempty"`
}

// Occurrence is one event a server delivers: in a poll's result, or as a
// webhook's body.
type Occurrence struct {
	EventID   string          `json:"eventId"`
	Name      string          `json:"name"`
	Timestamp string          `json:"timestamp"`
	Data      json.RawMessage `json:"data"`
	Cursor    *string         `json:"cursor,omitempty"`
}

// pollResult is an events/poll result.
type pollResult struct {
	Events     []Occurrence `json:"events"`
	Cursor     *string      `json:"cursor"`
	Truncated  bool         `json:"truncated"`
	HasMore    bool         `json:"hasMore"`
	NextPollMs int64        `json:"nextPollMs"`
}

// subscribeResult is an events/subscribe result.
type subscribeResult struct {
	ID            string  `json:"id"`
	RefreshBefore *string `json:"refreshBefore"`
	Cursor        *string `json:"cursor"`
	Truncated     bool    `json:"truncated"`
}

// events lists every event type the server offers now.
func (s *session) events(ctx context.Context) ([]ServerEvent, error) {
	var all []ServerEvent
	cursor := ""
	for range maxPages {
		var params map[string]any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		var page struct {
			Events     []ServerEvent `json:"events"`
			NextCursor string        `json:"nextCursor,omitempty"`
		}
		if err := s.call(ctx, "events/list", params, nil, &page); err != nil {
			return nil, fmt.Errorf("events/list: %w", err)
		}
		all = append(all, page.Events...)
		if page.NextCursor == "" {
			return all, nil
		}
		cursor = page.NextCursor
	}
	return nil, errors.New("events/list: the server's list doesn't end")
}

// eventCall sends one of the events requests that names a subscription
// (events/poll, events/subscribe, events/unsubscribe): over HTTP, the
// arguments the event's pinned input schema marks with x-mcp-header go as
// Mcp-Param headers too.
func (s *session) eventCall(ctx context.Context, method, name string, schema, args json.RawMessage, params map[string]any, out any) error {
	var extra http.Header
	if _, ok := s.t.(*httpTransport); ok {
		var err error
		if extra, err = paramHeaders(schema, args); err != nil {
			return err
		}
	}
	params["name"], params["arguments"] = name, args
	return s.call(ctx, method, params, extra, out)
}

// poll asks for the events after cursor (nil: start from now).
func (s *session) poll(ctx context.Context, name string, schema, args json.RawMessage, cursor *string) (pollResult, error) {
	var out pollResult
	err := s.eventCall(ctx, "events/poll", name, schema, args, map[string]any{"cursor": cursor, "maxEvents": maxPollEvents}, &out)
	return out, err
}

// subscribe asks for, or refreshes, a webhook subscription to url, signed
// with secret, from cursor, for about ttl.
func (s *session) subscribe(ctx context.Context, name string, schema, args json.RawMessage, url, secret string, cursor *string, ttl time.Duration) (subscribeResult, error) {
	var out subscribeResult
	err := s.eventCall(ctx, "events/subscribe", name, schema, args, map[string]any{
		"delivery": map[string]any{"mode": "webhook", "url": url, "secret": secret},
		"cursor":   cursor, "ttlMs": ttl.Milliseconds()}, &out)
	return out, err
}

// unsubscribe ends a webhook subscription to url.
func (s *session) unsubscribe(ctx context.Context, name string, schema, args json.RawMessage, url string) error {
	return s.eventCall(ctx, "events/unsubscribe", name, schema, args, map[string]any{"delivery": map[string]any{"url": url}}, nil)
}

func (s *session) close() error { return s.t.close() }

// hide takes the tokens of the sign-in the session uses out of what its server
// answered.
func (s *session) hide(raw []byte) []byte {
	if t, ok := s.t.(*httpTransport); ok && t.signedIn != nil {
		return t.signedIn.hide(raw)
	}
	return raw
}

// stdioTransport speaks newline-delimited JSON-RPC over a process's stdin
// and stdout. A reader goroutine hands each response to the request
// waiting for its ID and answers the server's own requests: ping, and
// method-not-found for the rest (the bridge offers no client capabilities).
type stdioTransport struct {
	w       *pipe.Writer
	mu      sync.Mutex
	waiting map[int64]chan message
	done    chan struct{}
	err     error
	stop    func() error
}

func newStdioTransport(stdin io.WriteCloser, stdout io.Reader, stop func() error) *stdioTransport {
	t := &stdioTransport{w: pipe.NewWriter(stdin, nil), waiting: map[int64]chan message{}, done: make(chan struct{}), stop: stop}
	go t.read(stdout)
	return t
}

func (t *stdioTransport) read(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxMessage)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var m message
		if json.Unmarshal(line, &m) != nil {
			continue
		}
		switch {
		case m.Method != "" && len(m.ID) > 0:
			t.answer(m)
		case m.Method == "" && len(m.ID) > 0:
			id, err := strconv.ParseInt(string(m.ID), 10, 64)
			if err != nil {
				continue
			}
			t.mu.Lock()
			ch := t.waiting[id]
			delete(t.waiting, id)
			t.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		}
	}
	t.mu.Lock()
	t.err = errors.New("the server closed its output")
	if err := sc.Err(); err != nil {
		t.err = fmt.Errorf("reading the server's output: %w", err)
	}
	t.mu.Unlock()
	close(t.done)
}

// answer replies to a request the server sent.
func (t *stdioTransport) answer(m message) {
	var reply []byte
	if m.Method == "ping" {
		reply, _ = json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{}})
	} else {
		reply, _ = json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "the client offers no " + m.Method}})
	}
	t.w.Answer(reply)
}

func (t *stdioTransport) roundTrip(ctx context.Context, id int64, req []byte, _ http.Header) (message, error) {
	ch := make(chan message, 1)
	t.mu.Lock()
	if t.err != nil {
		err := t.err
		t.mu.Unlock()
		return message{}, err
	}
	t.waiting[id] = ch
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		delete(t.waiting, id)
		t.mu.Unlock()
	}()
	cancelled := func() (message, error) {
		cancel, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": id}})
		t.w.Post(cancel)
		return message{}, ctx.Err()
	}
	if begun, err := t.w.Write(ctx, req); err != nil {
		if begun && ctx.Err() != nil {
			return cancelled()
		}
		return message{}, fmt.Errorf("writing to the server: %w", err)
	}
	select {
	case m := <-ch:
		return m, nil
	case <-t.done:
		t.mu.Lock()
		defer t.mu.Unlock()
		return message{}, t.err
	case <-ctx.Done():
		return cancelled()
	}
}

func (t *stdioTransport) notify(ctx context.Context, msg []byte, _ http.Header) error {
	_, err := t.w.Write(ctx, msg)
	return err
}

func (t *stdioTransport) close() error {
	_ = t.w.Close()
	return t.stop()
}

// httpTransport speaks MCP's streamable HTTP transport: each message is a
// POST, answered with JSON or with an event stream that carries the
// response. A session ID a server of an older revision assigns at
// initialize goes with every later request; a ModernVersion server
// assigns none.
type httpTransport struct {
	url     string
	headers http.Header
	client  *http.Client
	session atomic.Value // string
	// signedIn gives each request its access token, for an entry that uses an
	// OAuth sign-in.
	signedIn *signedIn
}

// statusError is an HTTP error status that carried no JSON-RPC error.
type statusError struct{ code int }

func (e *statusError) Error() string { return fmt.Sprintf("the server answered HTTP %d", e.code) }

// do sends a message once, with an access token when there is one.
func (t *httpTransport) do(ctx context.Context, body []byte, headers http.Header, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range t.headers {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if s, _ := t.session.Load().(string); s != "" {
		req.Header.Set("Mcp-Session-Id", s)
	}
	for k, v := range headers {
		req.Header[k] = v
	}
	return t.client.Do(req)
}

func (t *httpTransport) post(ctx context.Context, body []byte, headers http.Header) (*http.Response, error) {
	token := ""
	if t.signedIn != nil {
		var err error
		if token, err = t.signedIn.token(ctx, ""); err != nil {
			return nil, err
		}
	}
	resp, err := t.do(ctx, body, headers, token)
	if err == nil && t.signedIn != nil {
		resp, err = t.answered(ctx, resp, body, headers, token)
		var ended *signInError
		if errors.As(err, &ended) {
			return nil, err
		}
	}
	if err != nil {
		// The URL and headers stay out of the error: they may carry what
		// the operator would keep private.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("the server couldn't be reached")
	}
	if s := resp.Header.Get("Mcp-Session-Id"); s != "" {
		t.session.Store(s)
	}
	return resp, nil
}

// answered is the server's answer to a message sent with a sign-in's token. A
// 401 is given before the server acts on a message, so it is sent once more
// with a new token.
func (t *httpTransport) answered(ctx context.Context, resp *http.Response, body []byte, headers http.Header, token string) (*http.Response, error) {
	discard := func(r *http.Response) {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxMessage))
		_ = r.Body.Close()
	}
	if resp.StatusCode == http.StatusUnauthorized {
		discard(resp)
		next, err := t.signedIn.token(ctx, token)
		if err != nil {
			return nil, err
		}
		if resp, err = t.do(ctx, body, headers, next); err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized {
			discard(resp)
			return nil, t.signedIn.rejected(ctx, "the server refuses the sign-in though it was just renewed", nil)
		}
	}
	if c := bearerChallenge(resp.Header); resp.StatusCode == http.StatusForbidden && c.err == "insufficient_scope" {
		discard(resp)
		return nil, t.signedIn.rejected(ctx, "the server wants more access than the person gave", strings.Fields(c.scope))
	}
	if resp.StatusCode/100 == 2 {
		t.signedIn.answered(ctx)
	}
	return resp, nil
}

func (t *httpTransport) roundTrip(ctx context.Context, id int64, req []byte, headers http.Header) (message, error) {
	resp, err := t.post(ctx, req, headers)
	if err != nil {
		return message{}, err
	}
	defer resp.Body.Close()
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	body := io.LimitReader(resp.Body, maxMessage)
	if resp.StatusCode/100 != 2 {
		// A ModernVersion server answers a request it refuses, before it
		// acts on it, with a 4xx and the JSON-RPC error in the body. A
		// 5xx stays a status error whatever its body: the server may
		// have failed partway through a call, so its outcome is unknown.
		var m message
		if resp.StatusCode/100 == 4 && media == "application/json" && json.NewDecoder(body).Decode(&m) == nil && m.Error != nil {
			_, _ = io.Copy(io.Discard, body)
			return message{Error: m.Error}, nil
		}
		_, _ = io.Copy(io.Discard, body)
		return message{}, &statusError{resp.StatusCode}
	}
	want := strconv.FormatInt(id, 10)
	if media == "text/event-stream" {
		return readEvents(body, want)
	}
	var m message
	if err := json.NewDecoder(body).Decode(&m); err != nil || string(m.ID) != want {
		return message{}, errors.New("the server's response is malformed")
	}
	return m, nil
}

// readEvents reads an event stream until the response with ID want.
func readEvents(r io.Reader, want string) (message, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxMessage)
	var data strings.Builder
	flush := func() (message, bool) {
		defer data.Reset()
		var m message
		if data.Len() == 0 || json.Unmarshal([]byte(data.String()), &m) != nil {
			return m, false
		}
		return m, m.Method == "" && string(m.ID) == want
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if m, ok := flush(); ok {
				return m, nil
			}
			continue
		}
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(v, " "))
		}
	}
	if m, ok := flush(); ok {
		return m, nil
	}
	return message{}, errors.New("the server's event stream ended without a response")
}

func (t *httpTransport) notify(ctx context.Context, msg []byte, headers http.Header) error {
	resp, err := t.post(ctx, msg, headers)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxMessage))
	if resp.StatusCode/100 != 2 {
		return &statusError{resp.StatusCode}
	}
	return nil
}

// close ends the server's session, when it assigned one (only a server of
// an older revision does).
func (t *httpTransport) close() error {
	s, _ := t.session.Load().(string)
	if s == "" {
		return nil
	}
	req, err := http.NewRequest(http.MethodDelete, t.url, nil)
	if err != nil {
		return err
	}
	for k, v := range t.headers {
		req.Header[k] = v
	}
	req.Header.Set("Mcp-Session-Id", s)
	if t.signedIn != nil {
		if token, err := t.signedIn.token(context.Background(), ""); err == nil {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return nil
	}
	return resp.Body.Close()
}
