package integration_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// The engineering tools, waits and holds (03-04) through the production
// toolbelt and scheduler, over SQLite, against the GitHub fake:
// toolbelt operations, translated waits and the `github-hold` route.

// toolsEnv adds the toolbelt, scheduler, timers and the hold executor to
// the GitHub runtime environment, exactly as bootstrap composes them.
type toolsEnv struct {
	*ghEnv
	belt      *runtime.Toolbelt
	scheduler *runtime.Scheduler
	timers    *runtime.Timers
	agent     *schedulerExecutor
	hold      *gh.HoldExecutorImpl
	tools     *gh.Tools
	// files is the artifact store the toolbelt keeps files in.
	files   storage.ArtifactStore
	extra   []gh.Source
	aliasOK bool
	// fileOK grants another scope in file_scopes.
	fileOK bool
	// access is the agents' binding's access.github, nil for none.
	access json.RawMessage
	// jobs resolves job: conditions (05-02); nil refuses them.
	jobs func(context.Context, domain.ID, string) (domain.CorrelationKey, []string, bool)
	// connection is the connection the agent binding names, pinned on each
	// new attempt's authority as the runtime pins it from the config.
	connection string
	// resource is the agent binding's workspace resource, pinned as connection is.
	resource *extension.BindingResource
	// executor is the agent binding's, one of agentExecutors, as of the next
	// putScope; "" is "fixture".
	executor string
	mu       sync.Mutex
	tokens   map[domain.ID]string
	// configs, when set, grants and authorizes the agent binding's
	// toolbelt from a config document, as the daemon does, in place of
	// agentOps.
	configs *management.ConfigService
	// limits, when set before compose, changes the scheduler's options.
	limits func(*runtime.SchedulerOptions)
	// toolStore, when set before compose, is the store the tools read in
	// place of store: over the protocol, as in the extension's own process.
	toolStore storage.Store
	// delay, when set, is why ready Work hasn't started, as the daemon's last
	// pass of starts found it (inproc.Host.StartDelay).
	delay func(domain.ID) (inproc.StartDelay, bool)
}

var agentOps = append([]string{extension.ReadContext, extension.Emit, extension.Wait, extension.DeclareOutcome}, gh.Operations()...)

// agentExecutors are the names the agent's fixture executor is known by: its
// own, and some whose name says what wrote a comment.
var agentExecutors = []string{"fixture", "claude-code", "chat-completions", "shell"}

func newToolsEnv(t *testing.T) *toolsEnv {
	t.Helper()
	return newToolsEnvWith(t, "")
}

// newToolsEnvWith is newToolsEnv whose agent binding is granted and
// authorized by the config document cfg ("" for agentOps), through the
// daemon's config service.
func newToolsEnvWith(t *testing.T, cfg string) *toolsEnv {
	t.Helper()
	fake := githubtest.New(ghRepo, "tok")
	t.Cleanup(fake.Close)
	e := &toolsEnv{ghEnv: &ghEnv{t: t, fake: fake, clock: &ghClock{t: fake.Now()}, path: filepath.Join(t.TempDir(), "conduit.db")}, tokens: map[domain.ID]string{}}
	e.open()
	// The config service projects its scopes into the store; the
	// scope the GitHub runtime needs is put over it.
	if cfg != "" {
		toolsets := map[string]extension.Toolset{}
		for _, ts := range gh.Toolsets() {
			toolsets[ts.Name] = ts
		}
		registry := config.Registry{Executors: map[string]extension.Executor{"fixture": &schedulerExecutor{Caps: domain.Capabilities{Toolbelt: extension.ToolbeltCLI}}},
			Handlers: map[string]bool{"github": true}, Operations: gh.Operations(), Toolsets: toolsets}
		path := filepath.Join(t.TempDir(), "config.json")
		if err := config.SaveAtomic(path, []byte(cfg)); err != nil {
			t.Fatal(err)
		}
		var err error
		if e.configs, err = management.OpenConfig(context.Background(), e.store, e.clock.Now, registry, path, nil); err != nil {
			t.Fatal(err)
		}
	}
	e.putScope(ghScope, ghExtensionConfig())
	e.register()
	e.compose()
	return e
}

func (e *toolsEnv) putScope(id domain.ID, ext string) {
	meta, _ := json.Marshal(map[string]any{"enabled": true, "extensions": []map[string]any{
		{"name": "widgets", "type": "github", "connection": "github", "config": json.RawMessage(ext), "secret_names": []string{"hook"}},
	}})
	if err := e.store.Transact(context.Background(), storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
		// Over a scope the config service projected, when there is one.
		var rev domain.Revision
		if old, err := tx.Scope(id); err == nil {
			rev = old.Revision
		}
		return tx.PutScope(domain.Scope{ID: id, Name: string(id), Bindings: []domain.Binding{{Name: "agent", Executor: cmp.Or(e.executor, "fixture"), Requires: domain.Capabilities{Toolbelt: extension.ToolbeltCLI}}, {Name: "hold", Executor: gh.HoldExecutor, Requires: domain.Capabilities{Toolbelt: extension.ToolbeltSDK}}},
			Routes: []domain.Route{{Name: "held", Handler: gh.HoldHandler, Binding: "hold", ActivePolicy: "queue"}, {Name: "issues", Handler: "github", Binding: "agent", ActivePolicy: "queue"},
				{Name: "requests", Handler: "request", Binding: "agent", ActivePolicy: "queue"}},
			Config: domain.Payload{Schema: "core.config.scope.v1", Data: meta}}, rev)
	}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *toolsEnv) compose() {
	t := e.t
	e.agent = &schedulerExecutor{Caps: domain.Capabilities{Toolbelt: extension.ToolbeltCLI}}
	e.agent.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		e.mu.Lock()
		e.tokens[r.Execution.ID] = r.Context.ToolbeltToken
		e.mu.Unlock()
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff}}}, nil
	}
	e.hold = gh.NewHoldExecutor()
	executors := map[string]extension.Executor{gh.HoldExecutor: e.hold}
	bindings := map[string]runtime.RouteBinding{gh.HoldExecutor: {Executor: e.hold}}
	for _, name := range agentExecutors {
		executors[name], bindings[name] = e.agent, runtime.RouteBinding{Executor: e.agent}
	}
	var err error
	e.router, err = runtime.NewRouter(e.store, e.clock.Now, runtime.RouterOptions{Generation: "1",
		Handlers: map[string]extension.RouteHandler{"github": gh.Route{}, gh.HoldHandler: gh.HoldRoute{}, "request": requestRoute},
		Bindings: bindings})
	if err != nil {
		t.Fatal(err)
	}
	authorize := func(context.Context, runtime.AliasAuthorization) error {
		e.mu.Lock()
		defer e.mu.Unlock()
		if !e.aliasOK {
			return errors.New("read_scopes does not grant it")
		}
		return nil
	}
	if e.files == nil {
		if e.files, err = artifacts.Open(filepath.Join(t.TempDir(), "artifacts")); err != nil {
			t.Fatal(err)
		}
	}
	var belt *runtime.Toolbelt
	options := runtime.ToolbeltOptions{
		Artifacts: e.files,
		Grant: func(ctx context.Context, s runtime.AttemptState) (runtime.ToolbeltGrant, error) {
			if s.Binding.Name == "hold" {
				return runtime.ToolbeltGrant{Operations: []string{extension.Emit, gh.OpHoldStatus, gh.OpHold}, EventTypes: belt.EventTypes()}, nil
			}
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.configs != nil {
				g, err := e.configs.Grant(belt.EventTypes, nil)(ctx, s)
				g.Connection = e.connection
				return g, err
			}
			return runtime.ToolbeltGrant{Operations: agentOps, EventTypes: belt.EventTypes(), Connection: e.connection, Resource: e.resource}, nil
		},
		AuthorizeAlias: authorize,
		Access: func(runtime.AuthorityCheck, string) (json.RawMessage, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.access, nil
		},
	}
	if e.configs != nil {
		options.Authorize = func(ctx context.Context, c runtime.AuthorityCheck) error {
			if c.Binding == "hold" {
				return nil
			}
			err := e.configs.Authorize(ctx, c)
			return err
		}
	}
	belt, err = runtime.NewToolbelt(e.store, e.clock.Now, e.router, options)
	if err != nil {
		t.Fatal(err)
	}
	progress := func(ctx context.Context, work domain.ID, text string) error {
		return e.store.Transact(ctx, storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
			return runtime.SetWaitProgressInTx(tx, gh.Type, work, text)
		})
	}
	mayRead := func(reader, target domain.ID) error {
		return authorize(context.Background(), runtime.AliasAuthorization{SourceScopeID: target, TargetScopeID: reader})
	}
	mayFile := func(filer, target domain.ID) error {
		e.mu.Lock()
		defer e.mu.Unlock()
		if filer != target && !e.fileOK {
			return errors.New("file_scopes does not grant it")
		}
		return nil
	}
	// As the host accepts an extension's own Event (inproc.Host).
	own := func(ctx context.Context, scope, cause domain.ID, ev domain.Event) error {
		ev.ID = domain.ID(protocol.EmittedEventID(ev.Source, ev.DeliveryID))
		return e.store.Transact(ctx, storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
			var err error
			if cause != "" {
				_, _, err = runtime.AcceptDerivedInTx(tx, e.clock.Now(), runtime.CausalLimits{}, scope, cause, ev)
			} else {
				_, _, err = runtime.AcceptInTx(tx, scope, ev)
			}
			return err
		})
	}
	startDelay := func(_ context.Context, work domain.ID) (d inproc.StartDelay, delayed bool, err error) {
		if e.delay != nil {
			d, delayed = e.delay(work)
		}
		return d, delayed, nil
	}
	toolStore := e.toolStore
	if toolStore == nil {
		toolStore = e.store
	}
	if e.tools, err = gh.NewTools(gh.ToolsOptions{Store: toolStore, Now: e.clock.Now, Jobs: e.jobs, WaitProgress: progress, Pending: hostPending(e.store, e.clock.Now), Retry: hostRetry(e.store, e.clock.Now), Hold: hostHold(e.store, e.clock.Now), StartDelay: startDelay, Writers: e.writers, MayRead: mayRead, MayFile: mayFile, Own: own, Opened: hostOpened(e.clock.Now), Artifacts: e.files, Accounts: e.holds, Sources: func() []gh.Source {
		return append([]gh.Source{{Settings: e.settings, Connection: "github", Client: e.client, Projector: e.projector}}, e.extra...)
	}}); err != nil {
		t.Fatal(err)
	}
	e.observed = e.tools.ObserveChecks
	// Described as the host registers them (inproc.Declarer), so the
	// toolbelt lists them as an agent sees them.
	if err = belt.Register(inproc.Describe(e.tools.Registration(), gh.Declared())); err != nil {
		t.Fatal(err)
	}
	e.belt = belt
	e.hold.Dial = func(_ string, token string) (gh.ToolbeltClient, error) {
		return beltClient{belt: belt, token: token}, nil
	}
	scheduling := runtime.SchedulerOptions{Owner: "test", LeaseDuration: time.Hour, Generation: "1",
		Executors: executors, Toolbelt: belt, ToolbeltEndpoints: fixtureEndpoint("unix:///fixture.sock"), AuthorizeAlias: authorize, AliasFilter: belt.DependencyFilter}
	if e.limits != nil {
		e.limits(&scheduling)
	}
	if e.scheduler, err = runtime.NewScheduler(e.store, e.clock.Now, e.router, scheduling); err != nil {
		t.Fatal(err)
	}
	if e.timers, err = runtime.NewTimers(e.store, e.clock.Now, runtime.TimerOptions{}); err != nil {
		t.Fatal(err)
	}
}

// beltClient serves the hold executor's SDK calls in process, decoding the
// same wire inputs the management endpoint does.
type beltClient struct {
	belt  *runtime.Toolbelt
	token string
}

func (b beltClient) ToolbeltCall(ctx context.Context, c client.ToolCall) (client.ToolResult, error) {
	call := extension.ToolCall{Operation: c.Operation}
	if c.Operation == extension.Emit {
		var in struct {
			Type       string         `json:"type"`
			DeliveryID string         `json:"delivery_id"`
			Data       client.Payload `json:"data"`
			Key        client.Key     `json:"correlation_key"`
		}
		if err := json.Unmarshal(c.Input, &in); err != nil {
			return client.ToolResult{}, err
		}
		call.Event = &domain.Event{Type: in.Type, DeliveryID: in.DeliveryID, Data: domain.Payload{Schema: in.Data.Schema, Data: in.Data.Data}, CorrelationKey: &domain.CorrelationKey{Source: in.Key.Source, ExternalID: in.Key.ExternalID}}
	} else {
		var p client.Payload
		if err := json.Unmarshal(c.Input, &p); err != nil {
			return client.ToolResult{}, err
		}
		call.Input = domain.Payload{Schema: p.Schema, Data: p.Data}
	}
	out, err := b.belt.CallRequest(ctx, b.token, c.RequestID, call)
	if err != nil {
		return client.ToolResult{}, err
	}
	res := client.ToolResult{}
	if out.Output.Schema != "" || len(out.Output.Data) > 0 {
		res.Output = &client.Payload{Schema: out.Output.Schema, Data: out.Output.Data}
	}
	return res, nil
}

// sync reconciles, routes and installs subscriptions.
func (e *toolsEnv) sync() {
	e.t.Helper()
	e.reconcile()
	e.route()
	if err := e.scheduler.ReconcileSubscriptions(context.Background(), 50); err != nil {
		e.t.Fatal(err)
	}
	e.route()
}

func (e *toolsEnv) start(work domain.ID) runtime.Attempt {
	e.t.Helper()
	a, err := e.scheduler.Start(context.Background(), work)
	if err != nil {
		e.t.Fatalf("start %s: %v", work, err)
	}
	return a
}

// finish observes the attempt's handle and completes it, as the host loop does.
func (e *toolsEnv) finish(a runtime.Attempt, override *extension.Result) {
	e.t.Helper()
	res, err := a.Handle.Wait(context.Background())
	if err != nil {
		e.t.Fatalf("attempt %s: %v", a.Lease.ExecutionID, err)
	}
	if override != nil {
		res = *override
	}
	if err := e.scheduler.Complete(context.Background(), a.Lease, res); err != nil {
		e.t.Fatalf("complete %s: %v", a.Lease.ExecutionID, err)
	}
	e.route()
}

func (e *toolsEnv) call(a runtime.Attempt, op, request string, input any) (extension.ToolResult, error) {
	e.mu.Lock()
	token := e.tokens[a.Lease.ExecutionID]
	e.mu.Unlock()
	data, _ := json.Marshal(input)
	return e.belt.CallRequest(context.Background(), token, request, extension.ToolCall{Operation: op, Input: domain.Payload{Data: data}})
}

func (e *toolsEnv) must(a runtime.Attempt, op, request string, input any) map[string]any {
	e.t.Helper()
	out, err := e.call(a, op, request, input)
	if err != nil {
		e.t.Fatalf("%s: %v", op, err)
	}
	var m map[string]any
	if err := json.Unmarshal(out.Output.Data, &m); err != nil {
		e.t.Fatalf("%s output: %s", op, out.Output.Data)
	}
	return m
}

// put sends content as a file a's execution holds, as the os client does
// for a file_path.
func (e *toolsEnv) put(a runtime.Attempt, name string, content []byte) extension.File {
	e.t.Helper()
	e.mu.Lock()
	token := e.tokens[a.Lease.ExecutionID]
	e.mu.Unlock()
	f, err := e.belt.PutFile(context.Background(), token, name, "application/octet-stream", bytes.NewReader(content))
	if err != nil {
		e.t.Fatalf("put %s: %v", name, err)
	}
	return f
}

// saved is the content of the file a FileSchema output hands back, read as
// the os client reads it, and the path it saves it to.
func (e *toolsEnv) saved(a runtime.Attempt, out domain.Payload) ([]byte, string) {
	e.t.Helper()
	var f struct {
		File   *extension.File `json:"file"`
		SaveTo string          `json:"save_to"`
		Base64 string          `json:"base64"`
	}
	if out.Schema != gh.FileSchema || json.Unmarshal(out.Data, &f) != nil || f.File == nil || f.Base64 != "" {
		e.t.Fatalf("not a file by reference: %s %s", out.Schema, out.Data)
	}
	e.mu.Lock()
	token := e.tokens[a.Lease.ExecutionID]
	e.mu.Unlock()
	_, r, err := e.belt.OpenFile(context.Background(), token, f.File.ID)
	if err != nil {
		e.t.Fatalf("open %s: %v", f.File.ID, err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		e.t.Fatalf("read %s: %v", f.File.ID, err)
	}
	return b, f.SaveTo
}

func refused(t *testing.T, err error, code string) {
	t.Helper()
	var op *extension.OperationError
	if !errors.As(err, &op) || op.Code != code {
		t.Fatalf("want refusal %s, got %v", code, err)
	}
}

// refusedSaying is refused whose message says each of want.
func refusedSaying(t *testing.T, err error, code string, want ...string) {
	t.Helper()
	refused(t, err, code)
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("refusal %q doesn't say %q", err, w)
		}
	}
}

func (e *toolsEnv) claim(title, body string, labels ...string) (int, domain.Work) {
	e.t.Helper()
	n := e.fake.OpenIssue(title, body, ghAlice, labels...)
	e.sync()
	w, ok := e.workFor(gh.IssueKey(n, ""))
	if !ok {
		e.t.Fatalf("issue %d not claimed", n)
	}
	return n, w
}

func (e *toolsEnv) work(id domain.ID) domain.Work {
	var w domain.Work
	e.read(func(tx storage.Tx) error { var err error; w, err = tx.Work(id); return err })
	return w
}

func (e *toolsEnv) agentComments(n int) []githubtest.Comment {
	var out []githubtest.Comment
	for _, c := range e.fake.Comments(n) {
		if gh.ParseAgent(c.Body) != nil {
			out = append(out, c)
		}
	}
	return out
}

func TestGitHubToolsWorkAnIssue(t *testing.T) {
	e := newToolsEnv(t)
	n, w := e.claim("Header wobbles", "It wobbles on scroll.", "bug")
	e.fake.AddComment(n, ghAlice, "Also on mobile, please.")
	e.sync()
	a := e.start(w.ID)

	ctx := e.must(a, gh.OpContext, "", map[string]any{})
	if ctx["repo"] != ghRepo || ctx["issue"] != float64(n) || ctx["branch"] != "agent/issue-1" || ctx["base"] != "main" {
		t.Fatalf("context: %v", ctx)
	}
	view := e.must(a, gh.OpIssueView, "", map[string]any{})
	if view["title"] != "Header wobbles" || !strings.Contains(string(mustJSON(view["comments"])), "Also on mobile") {
		t.Fatalf("issue view: %v", view)
	}

	// Comments are marked and posted once per request, even when retried.
	for i := 0; i < 2; i++ {
		out := e.must(a, gh.OpIssueComment, "start", map[string]any{"body": "Working on this on branch `agent/issue-1`."})
		if out["state"] != "posted" || out["url"] == nil {
			t.Fatalf("comment: %v", out)
		}
	}
	if mine := e.agentComments(n); len(mine) != 1 || gh.ParseAgent(mine[0].Body).Work != string(w.ID) {
		t.Fatalf("marked comments: %+v", mine)
	}
	if _, err := e.call(a, gh.OpIssueComment, "start", map[string]any{"body": "something else"}); !errors.Is(err, runtime.ErrRequestConflict) {
		t.Fatalf("reused request with another body: %v", err)
	}
	// The outbox proves whose it is: a person's comment copying the mark, body
	// and all, is nobody's Work's.
	mine := e.agentComments(n)[0]
	forged := e.fake.AddComment(n, ghAlice, mine.Body)
	for id, want := range map[int64]domain.ID{mine.ID: w.ID, forged: ""} {
		if by, err := e.projector.PostedBy(context.Background(), gh.ParseAgent(mine.Body), id); err != nil || by != want {
			t.Fatalf("comment %d posted by %q, want %q (%v)", id, by, want, err)
		}
	}
	if by, err := e.projector.PostedBy(context.Background(), &gh.Agent{Work: string(w.ID), Intent: "i"}, mine.ID); err != nil || by != "" {
		t.Fatalf("a mark with no whole intent proved %q (%v)", by, err)
	}
	// The agent's own note is never handed back to it as input; the copy is
	// an admitted person's, so it is.
	e.sync()
	var heard []int64
	e.read(func(tx storage.Tx) error {
		inputs, err := runtime.PendingInputsInTx(tx, w.ID)
		for _, in := range inputs {
			a, err := tx.Event(in.EventID)
			if err != nil {
				return err
			}
			var c gh.CommentPayload
			if a.Event.Type == gh.TypeCommentAgent && json.Unmarshal(a.Event.Data.Data, &c) == nil {
				heard = append(heard, c.ID)
			}
		}
		return err
	})
	if len(heard) != 1 || heard[0] != forged {
		t.Fatalf("marked comments queued as input: %v, want only the copy %d", heard, forged)
	}

	// Opening the PR links it to the issue; a retried create finds it.
	pr := e.must(a, gh.OpPRCreate, "pr", map[string]any{"title": "Fix the wobble", "body": "Steadies the header."})
	number := int(pr["number"].(float64))
	if body := e.fake.Issue(number).Body; !strings.HasPrefix(body, "Closes #1\n\n") {
		t.Fatalf("PR body: %q", body)
	}
	again := e.must(a, gh.OpPRCreate, "pr-retry", map[string]any{"title": "Fix the wobble", "body": "Steadies the header."})
	if int(again["number"].(float64)) != number || again["note"] == nil {
		t.Fatalf("retried create: %v", again)
	}
	if list := e.must(a, gh.OpPRList, "", map[string]any{}); !strings.Contains(string(mustJSON(list["prs"])), `"number":2`) {
		t.Fatalf("pr list: %v", list)
	}

	// An inline review comment, viewed and answered in its thread.
	inline := e.fake.AddReviewComment(number, ghAlice, "Use a constant here.", "header.css", 12)
	prView := e.must(a, gh.OpPRView, "", map[string]any{"number": number})
	if s := string(mustJSON(prView["comments"])); !strings.Contains(s, "Use a constant here.") || !strings.Contains(s, gh.OpPRReply) {
		t.Fatalf("pr view: %s", s)
	}
	reply := e.must(a, gh.OpPRReply, "reply", map[string]any{"number": number, "comment_id": inline, "body": "Done in abc1234."})
	if reply["state"] != "posted" {
		t.Fatalf("reply: %v", reply)
	}
	var replies []githubtest.Comment
	for _, c := range e.fake.InlineComments(number) {
		if c.ReplyTo == inline {
			replies = append(replies, c)
		}
	}
	if len(replies) != 1 || !replies[0].Inline || gh.ParseAgent(replies[0].Body) == nil {
		t.Fatalf("inline reply: %+v", replies)
	}
	if out := e.must(a, gh.OpPRComment, "", map[string]any{"number": number, "body": "Pushed the constant."}); out["state"] != "posted" {
		t.Fatalf("pr comment: %v", out)
	}

	// Checks on the PR's head.
	head := e.fake.Pull(number).HeadSHA
	e.fake.SetCheck(head, "ci", "completed", "failure")
	if c := e.must(a, gh.OpChecks, "", map[string]any{}); c["state"] != "failed" || !strings.Contains(string(mustJSON(c["failed"])), "ci") {
		t.Fatalf("checks: %v", c)
	}

	// Attachments: a deterministic path keeps one file per request.
	png := []byte("\x89PNG\r\n\x1a\nfake")
	up := e.must(a, gh.OpUpload, "shot", map[string]any{"name": "screen shot.png", "content_base64": base64.StdEncoding.EncodeToString(png)})
	up2 := e.must(a, gh.OpUpload, "shot", map[string]any{"name": "screen shot.png", "content_base64": base64.StdEncoding.EncodeToString(png)})
	if up["url"] != up2["url"] || !strings.Contains(up["url"].(string), "/blob/"+gh.AttachBranch+"/1/") || !strings.HasPrefix(up["markdown"].(string), "![screen-shot.png](") {
		t.Fatalf("upload: %v %v", up, up2)
	}

	// A file over what one protocol message carries inline goes by
	// reference: the agent sends it to the host, the call names it, and the
	// extension reads it from the host (#1047).
	big := bytes.Repeat([]byte("load"), (protocol.MaxOperationFileBytes+2<<20)/4)
	held := e.put(a, "load-run.tar.gz", big)
	upBig := e.must(a, gh.OpUpload, "big", map[string]any{"name": "load-run.tar.gz", "file": held})
	link, _ := upBig["url"].(string)
	at := link[strings.Index(link, "/blob/"+gh.AttachBranch+"/")+len("/blob/"+gh.AttachBranch+"/") : strings.Index(link, "?")]
	if got, ok := e.fake.Content(at); !ok || !bytes.Equal(got, big) {
		t.Fatalf("the uploaded file isn't the one sent: %d bytes of %d at %s", len(got), len(big), at)
	}
	// A file the execution doesn't hold is refused before the operation
	// runs: one never sent, and one with another file's ID but its own
	// size.
	for _, forged := range []extension.File{{ID: "artifact/not-held", Size: 4}, {ID: held.ID + "x", Size: held.Size}} {
		if _, err := e.call(a, gh.OpUpload, "forged", map[string]any{"name": "x.bin", "file": forged}); !errors.Is(err, extension.ErrUnauthorized) {
			t.Fatalf("a file the execution doesn't hold: %v", err)
		}
	}

	// Authenticated fetch: signed in on this host, the token never leaves it.
	e.fake.ServeFile("private.png", png, "")
	out, err := e.call(a, gh.OpFetch, "", map[string]any{"url": e.fake.URL + "/" + ghRepo + "/files/private.png", "save_to": ".local/private.png"})
	if err != nil || out.Output.Schema != gh.FileSchema {
		t.Fatalf("fetch: %v %+v", err, out)
	}
	if got, save := e.saved(a, out.Output); string(got) != string(png) || save != ".local/private.png" {
		t.Fatalf("fetched content differs: %q to %s", got, save)
	}
	var leaked string
	signed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("Authorization")
		_, _ = w.Write(png)
	}))
	defer signed.Close()
	e.fake.ServeFile("redirected.png", nil, signed.URL+"/signed?sig=x")
	if _, err := e.call(a, gh.OpFetch, "", map[string]any{"url": e.fake.URL + "/" + ghRepo + "/files/redirected.png"}); err != nil || leaked != "" {
		t.Fatalf("redirected fetch: %v, authorization sent to storage: %q", err, leaked)
	}
	before := len(e.fake.Requests())
	_, err = e.call(a, gh.OpFetch, "", map[string]any{"url": signed.URL + "/elsewhere.png"})
	refused(t, err, "foreign_link")
	if len(e.fake.Requests()) != before || leaked != "" {
		t.Fatal("a foreign link was fetched with the token")
	}

	// Only this Work's repositories are fetched from: a link to another
	// repository the token can see is refused before anything is sent.
	e.fake.ServeFile("secret.env", []byte("TOKEN=x"), "")
	if _, err := e.call(a, gh.OpFetch, "", map[string]any{"url": e.fake.URL + "/user-attachments/files/secret.env"}); err != nil {
		t.Fatalf("a comment attachment: %v", err)
	}
	before = len(e.fake.FileReads())
	for _, link := range []string{"/octo/private-b/files/secret.env", "/repos/octo/private-b/contents/.env", "/octo/widgets/../private-b/files/secret.env", "/settings/files/secret.env"} {
		_, err = e.call(a, gh.OpFetch, "", map[string]any{"url": e.fake.URL + link})
		refused(t, err, "not_allowed")
	}
	if len(e.fake.FileReads()) != before {
		t.Fatalf("another repository was fetched: %+v", e.fake.FileReads()[before:])
	}

	// Follow-up child work, held until a PR merges; opened once.
	for i := 0; i < 2; i++ {
		out := e.must(a, gh.OpIssueCreate, "wave2", map[string]any{"title": "Wave 2", "body": "After wave 1.", "wait": []string{"pr:2:merged"}})
		if out["number"] != float64(3) || out["held"] != "it waits for PR #2 to merge" {
			t.Fatalf("issue create: %v", out)
		}
	}
	created := e.fake.Issue(3)
	if !strings.Contains(created.Body, "<!-- waitFor: pr:2:merged -->") || !equal(created.Labels, "scheduled") || gh.ParseAgent(created.Body) == nil {
		t.Fatalf("held follow-up: %+v", created)
	}
	if list := e.must(a, gh.OpIssueList, "", map[string]any{}); !strings.Contains(string(mustJSON(list["issues"])), "Wave 2") {
		t.Fatalf("issue list: %v", list)
	}
	e.finish(a, nil)
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

func TestGitHubToolsRefuseOutsideTheirWork(t *testing.T) {
	e := newToolsEnv(t)
	_, w := e.claim("One", "", "bug")
	a := e.start(w.ID)
	if _, err := e.call(a, gh.OpPRView, "", map[string]any{"number": 99}); err == nil {
		t.Fatal("a missing PR was viewed")
	}
	_, err := e.call(a, gh.OpIssueComment, "", map[string]any{"body": " "})
	refused(t, err, "empty_body")
	_, err = e.call(a, gh.OpIssueComment, "", map[string]any{"body": "x", "extra": true})
	refused(t, err, "invalid_input")
	e.finish(a, nil)
	// Released authority: the tools refuse a finished attempt's token.
	if _, err := e.call(a, gh.OpContext, "", map[string]any{}); !errors.Is(err, extension.ErrUnauthorized) {
		t.Fatalf("finished attempt still acted: %v", err)
	}
}

// A wait on another PR wakes the agent when it merges, through a translated
// wait.
func TestGitHubWaitOnAnotherPRWakesTheAgentWhenItMerges(t *testing.T) {
	e := newToolsEnv(t)
	e.fake.OpenIssue("Twenty-nine", "", ghAlice, "backlog")
	n, w := e.claim("Thirty", "", "bug")
	pr := e.fake.OpenPull("Schema", "", "agent/issue-1", "s50", ghAlice)
	other := e.fake.OpenPull("Elsewhere", "", "elsewhere", "s51", ghAlice)
	e.sync()
	a := e.start(w.ID)
	out, err := e.call(a, gh.OpWait, "w1", map[string]any{"conditions": []string{"pr:" + itoa(pr) + ":merged"}, "reason": "Waiting for the schema PR."})
	if err != nil || out.Wait == nil {
		t.Fatalf("wait: %v", err)
	}
	if mine := e.agentComments(n); len(mine) != 1 || !strings.Contains(mine[0].Body, "<!-- waitFor: pr:"+itoa(pr)+":merged -->") {
		t.Fatalf("reason comment: %+v", mine)
	}
	e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("done")}})
	if got := e.work(w.ID); got.State != domain.WorkWaiting {
		t.Fatalf("not parked: %v", got.State)
	}
	e.converge()
	if labels := e.fake.Labels(n); !equal(labels, "agent-in-progress", "bug", "scheduled") {
		t.Fatalf("waiting labels: %v", labels)
	}
	// Some other PR merging does not wake it.
	e.fake.MergePull(other)
	e.sync()
	if got := e.work(w.ID); got.State != domain.WorkWaiting {
		t.Fatalf("woke on another PR: %v", got.State)
	}
	e.fake.MergePull(pr)
	e.sync()
	got := e.work(w.ID)
	if got.State != domain.WorkReady {
		t.Fatalf("PR merge did not wake: %v", got.State)
	}
	var wake domain.Event
	e.read(func(tx storage.Tx) error {
		waits, err := tx.ListWaits(w.ID)
		for _, wt := range waits {
			if wt.ID == out.Wait.ID {
				a, er := tx.Event(wt.WakeEventID)
				wake = a.Event
				return er
			}
		}
		return err
	})
	text, ok := gh.RenderEvent(wake, nil)
	if !ok || !strings.Contains(text, "You were waiting for PR #"+itoa(pr)+" to merge. That has happened: PR #"+itoa(pr)+" was merged.") {
		t.Fatalf("wake turn reads:\n%s", text)
	}
	e.converge()
	// Woken, the hold label comes off; the last turn's status shows until
	// the next turn runs.
	if labels := e.fake.Labels(n); !equal(labels, "agent-in-progress", "bug", "might-be-done") {
		t.Fatalf("labels after waking: %v", labels)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func statusData(state string) domain.Payload {
	data, _ := json.Marshal(map[string]string{"status": state})
	return domain.Payload{Schema: domain.TurnSchema, Data: data}
}

// An already-met wait wakes at once: the agent hears it already happened;
// a held issue whose condition already happened starts through the core path.
func TestGitHubAlreadyMetWaits(t *testing.T) {
	e := newToolsEnv(t)
	merged := e.fake.OpenPull("Done", "", "elsewhere", "s61", ghAlice)
	e.fake.MergePull(merged)
	_, w := e.claim("Agent", "", "bug")
	a := e.start(w.ID)
	_, err := e.call(a, gh.OpWait, "", map[string]any{"conditions": []string{"pr:" + itoa(merged) + ":merged"}, "reason": "x"})
	refused(t, err, "already_met")
	_, err = e.call(a, gh.OpWait, "", map[string]any{"conditions": []string{"job:backup"}, "reason": "x"})
	refused(t, err, "jobs_unavailable")
	_, err = e.call(a, gh.OpWait, "", map[string]any{"until": "2020-01-01T00:00Z", "reason": "x"})
	refused(t, err, "time_past")
	_, err = e.call(a, gh.OpWait, "", map[string]any{"reason": "x"})
	refused(t, err, "nothing_to_wait_for")
	// The refusals kept authority.
	e.must(a, gh.OpContext, "", map[string]any{})
	e.finish(a, nil)

	held, hw := e.heldClaim("Later", "<!-- waitFor: pr:"+itoa(merged)+":merged -->")
	why := e.runHold(hw.ID)
	if why != "" {
		t.Fatalf("first hold attempt released at once: %q", why)
	}
	if why = e.runHold(hw.ID); !strings.Contains(why, "This issue was held, waiting for PR #"+itoa(merged)+" to merge. That has happened: PR #"+itoa(merged)+" was merged.") {
		t.Fatalf("release: %q", why)
	}
	if q := e.queued(hw.ID); len(q) != 1 || q[0] != gh.TypeHoldReleased {
		t.Fatalf("agent input after release: %v", q)
	}
	_ = held
	// A hold nothing here can meet (a job before stage 05) and with no time
	// starts at once and says so, rather than being held for ever.
	_, jw := e.heldClaim("After the backup", "<!-- waitFor: job:backup -->")
	if why := e.runHold(jw.ID); !strings.Contains(why, "which nothing here can tell has happened") {
		t.Fatalf("unmeetable hold: %q", why)
	}
	// A scheduled issue with no marker is a scheduled task: it starts now.
	_, sw := e.heldClaim("Nightly routine", "Run the routine.")
	if why := e.runHold(sw.ID); why != "This issue was scheduled to start now." {
		t.Fatalf("scheduled task: %q", why)
	}
}

// A hold on another project's issue that this project may not read can
// never register until the config changes (issue 300). The hold attempt
// does not fail and retry: it starts the issue now and says why and how to
// allow the wait. With a time as well, it waits for the time and says
// which condition it can't wait on.
func TestGitHubHeldOnAnUnreadableProject(t *testing.T) {
	e := newToolsEnv(t)
	ops := e.opsScope()
	n := ops.OpenIssue("Set up", "", ghAlice)
	cond := "issue:ops/" + itoa(n) + ":closed"
	_, w := e.heldClaim("After the setup", "<!-- waitFor: "+cond+" -->")
	why := e.runHold(w.ID)
	if !strings.Contains(why, "which nothing here can tell has happened; it starts now.") || !strings.Contains(why, `add "ops" to `+string(ghScope)+"'s authorization.read_scopes") {
		t.Fatalf("release: %q", why)
	}
	if q := e.queued(w.ID); len(q) != 1 || q[0] != gh.TypeHoldReleased {
		t.Fatalf("agent input after release: %v", q)
	}

	at := e.clock.Now().Add(2 * time.Hour).UTC().Format("2006-01-02T15:04Z")
	_, tw := e.heldClaim("After the setup or a time", "<!-- waitFor: "+cond+"; until "+at+" -->")
	a := e.start(tw.ID)
	res, err := a.Handle.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Outcome.Summary, "it can't wait on "+cond+": project ") || !strings.Contains(res.Outcome.Summary, "authorization.read_scopes") {
		t.Fatalf("held summary: %q", res.Outcome.Summary)
	}
	if err = e.scheduler.Complete(context.Background(), a.Lease, res); err != nil {
		t.Fatal(err)
	}
	if got := e.work(tw.ID); got.State != domain.WorkWaiting {
		t.Fatalf("held Work: %v", got.State)
	}
}

// A read of GitHub that fails for now, while a hold is being set up, never
// starts the issue or costs the hold a condition (#1410). The issue stays held
// and GitHub is asked again, at a rate limit's own time, for as long as it
// takes: no attempt fails, so no retry is spent.
func TestGitHubHoldOutlastsAGitHubOutage(t *testing.T) {
	for _, c := range []struct {
		name  string
		until bool
		// unread is the path GitHub can't answer for: the PR's, or the held
		// issue's own.
		unread func(pull, issue int) string
		// early merges the PR before GitHub answers for it.
		early bool
	}{
		{name: "condition", unread: func(pull, _ int) string { return "pulls/" + itoa(pull) }},
		{name: "condition and a time", until: true, unread: func(pull, _ int) string { return "pulls/" + itoa(pull) }},
		{name: "merged during the outage", early: true, unread: func(pull, _ int) string { return "pulls/" + itoa(pull) }},
		{name: "the held issue itself", until: true, unread: func(_, issue int) string { return "issues/" + itoa(issue) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newToolsEnv(t)
			pull := e.fake.OpenPull("Groundwork", "", "elsewhere", "s12", ghAlice)
			marker := "<!-- waitFor: pr:" + itoa(pull) + ":merged"
			if c.until {
				marker += "; until " + e.clock.Now().Add(72*time.Hour).UTC().Format("2006-01-02T15:04Z")
			}
			issue, w := e.heldClaim("After the groundwork", marker+" -->")
			path := "/repos/" + ghRepo + "/" + c.unread(pull, issue)

			// More failures than the retry policy allows attempts.
			for i := range 5 {
				e.fake.FailNext(path, 1)
				if got := e.tryHold(w.ID); !strings.Contains(got, "GitHub couldn't be read, so it asks again at ") {
					t.Fatalf("attempt %d while GitHub fails: %q", i, got)
				}
				if e.tick(4*time.Minute, w.ID) != domain.WorkWaiting || e.tick(2*time.Minute, w.ID) != domain.WorkReady {
					t.Fatalf("attempt %d: GitHub isn't asked again after five minutes: %v", i, e.work(w.ID).State)
				}
			}
			e.fake.RateLimitPath(path, e.clock.Now().Add(40*time.Minute))
			if got := e.tryHold(w.ID); !strings.Contains(got, "GitHub's rate limit is in force, so it asks again at ") {
				t.Fatalf("attempt under a rate limit: %q", got)
			}
			if e.tick(39*time.Minute, w.ID) != domain.WorkWaiting || e.tick(2*time.Minute, w.ID) != domain.WorkReady {
				t.Fatalf("GitHub isn't asked again once its limit lifts: %v", e.work(w.ID).State)
			}

			if c.early {
				e.fake.MergePull(pull)
			}
			if got := e.tryHold(w.ID); !strings.HasPrefix(got, "held: waiting for PR #"+itoa(pull)+" to merge") || strings.Contains(got, "asks again") {
				t.Fatalf("attempt once GitHub answers: %q", got)
			}
			if !c.early {
				if e.tick(time.Hour, w.ID) != domain.WorkWaiting {
					t.Fatal("the registered hold ended with its PR still open")
				}
				e.fake.MergePull(pull)
			}
			e.sync()
			if why := e.runHold(w.ID); !strings.Contains(why, "That has happened: PR #"+itoa(pull)+" was merged.") {
				t.Fatalf("release: %q", why)
			}
			e.read(func(tx storage.Tx) error {
				xs, err := tx.ListExecutions(w.ID)
				for _, x := range xs {
					if x.State == domain.ExecutionFailed {
						t.Errorf("attempt %s failed: %+v", x.ID, x.Outcome)
					}
				}
				return err
			})
		})
	}
}

// A hold whose time comes before GitHub answers starts at that time.
func TestGitHubHoldKeepsItsTimeThroughAnOutage(t *testing.T) {
	e := newToolsEnv(t)
	pull := e.fake.OpenPull("Groundwork", "", "elsewhere", "s12", ghAlice)
	at := e.clock.Now().Add(3 * time.Minute).UTC().Truncate(time.Minute)
	_, w := e.heldClaim("After the groundwork", "<!-- waitFor: pr:"+itoa(pull)+":merged; until "+at.Format("2006-01-02T15:04Z")+" -->")
	e.fake.FailNext("/repos/"+ghRepo+"/pulls/"+itoa(pull), 1)
	e.tryHold(w.ID)
	if e.tick(3*time.Minute, w.ID) != domain.WorkReady {
		t.Fatalf("the hold's time did not wake it: %v", e.work(w.ID).State)
	}
	if why := e.runHold(w.ID); !strings.Contains(why, "That time has come, and none of the rest was seen to happen.") {
		t.Fatalf("release: %q", why)
	}
}

// What GitHub does answer isn't an outage. A condition on something that isn't
// there is left out, so a hold on it alone starts at once and says why. A read
// the connection isn't allowed fails the attempt, for the operator to see, and
// the issue stays held.
func TestGitHubHoldOnWhatGitHubRefuses(t *testing.T) {
	e := newToolsEnv(t)
	e.jobs = func(context.Context, domain.ID, string) (domain.CorrelationKey, []string, bool) {
		return domain.CorrelationKey{}, nil, false
	}
	e.compose()
	moved := e.fake.OpenIssue("Elsewhere now", "", ghAlice)
	e.fake.TransferIssue(moved)
	for cond, says := range map[string]string{
		"pr:999:merged":                    "PR #999 doesn't exist",
		"job:backup":                       "there is no job called backup",
		"issue:" + itoa(moved) + ":closed": "has moved to another repository",
	} {
		_, w := e.heldClaim("After "+cond, "<!-- waitFor: "+cond+" -->")
		if why := e.runHold(w.ID); !strings.Contains(why, "which nothing here can tell has happened; it starts now.") || !strings.Contains(why, says) {
			t.Errorf("%s: release %q, want it to say %q", cond, why, says)
		}
	}

	pull := e.fake.OpenPull("Groundwork", "", "elsewhere", "s12", ghAlice)
	_, w := e.heldClaim("After the groundwork", "<!-- waitFor: pr:"+itoa(pull)+":merged -->")
	e.fake.Answer("/repos/"+ghRepo+"/pulls/"+itoa(pull), 403)
	_, err := e.start(w.ID).Handle.Wait(context.Background())
	refused(t, err, "github_forbidden")
	if q := e.queued(w.ID); slices.Contains(q, gh.TypeHoldReleased) {
		t.Fatalf("a forbidden read started the issue: %v", q)
	}
}

// tryHold runs the held Work's next hold attempt without reading GitHub for
// anything else, and returns the attempt's summary.
func (e *toolsEnv) tryHold(work domain.ID) string {
	e.t.Helper()
	a := e.start(work)
	res, err := a.Handle.Wait(context.Background())
	if err != nil {
		e.t.Fatalf("hold attempt: %v", err)
	}
	e.finish(a, &res)
	if err := e.scheduler.ReconcileSubscriptions(context.Background(), 50); err != nil {
		e.t.Fatal(err)
	}
	e.route()
	return res.Outcome.Summary
}

// tick moves the clock on by d, fires the timers due by then and returns the
// Work's state.
func (e *toolsEnv) tick(d time.Duration, work domain.ID) domain.WorkState {
	e.t.Helper()
	e.clock.Add(d)
	if _, err := e.scheduler.Poll(context.Background(), e.timers, 50); err != nil {
		e.t.Fatal(err)
	}
	e.route()
	return e.work(work).State
}

// heldClaim opens a scheduled issue and lets the hold route claim it.
func (e *toolsEnv) heldClaim(title, body string) (int, domain.Work) {
	e.t.Helper()
	n, w := e.claim(title, body, "scheduled")
	if w.Kind != gh.WorkKindHeld {
		e.t.Fatalf("scheduled issue claimed as %s", w.Kind)
	}
	return n, w
}

// runHold runs the held Work's next hold attempt; it returns the release
// reason, or "" when the attempt parked on its wait.
func (e *toolsEnv) runHold(work domain.ID) string {
	e.t.Helper()
	a := e.start(work)
	e.finish(a, nil)
	e.sync()
	var why string
	for _, ev := range e.events() {
		if ev.Event.Type == gh.TypeHoldReleased && ev.Event.ExecutionID == a.Lease.ExecutionID {
			var p gh.ReleasedPayload
			_ = json.Unmarshal(ev.Event.Data.Data, &p)
			why = p.Why
		}
	}
	return why
}

// A wait that times out and a scheduled start time: the
// hold parks on a core timeout timer and starts the agent when it fires.
func TestGitHubHeldIssueStartsAtItsTime(t *testing.T) {
	e := newToolsEnv(t)
	at := e.clock.Now().Add(2 * time.Hour).UTC().Format("2006-01-02T15:04Z")
	n, w := e.heldClaim("Match day", "Report on the match.\n\n<!-- runAt: "+at+" -->")
	if why := e.runHold(w.ID); why != "" {
		t.Fatalf("released before its time: %q", why)
	}
	if got := e.work(w.ID); got.State != domain.WorkWaiting {
		t.Fatalf("held Work: %v", got.State)
	}
	e.converge()
	if labels := e.fake.Labels(n); !equal(labels, "scheduled") {
		t.Fatalf("held labels (not claimed yet): %v", labels)
	}
	e.clock.Add(3 * time.Hour)
	if _, err := e.scheduler.Poll(context.Background(), e.timers, 50); err != nil {
		t.Fatal(err)
	}
	e.route()
	if got := e.work(w.ID); got.State != domain.WorkReady {
		t.Fatalf("timeout did not wake the hold: %v", got.State)
	}
	if why := e.runHold(w.ID); !strings.Contains(why, "This issue was scheduled to start at") {
		t.Fatalf("release: %q", why)
	}
	a := e.start(w.ID)
	e.converge()
	if labels := e.fake.Labels(n); !equal(labels, "agent-in-progress") {
		t.Fatalf("labels once the first agent turn runs: %v", labels)
	}
	e.finish(a, nil)
}

// The owner taking the scheduled label off a held issue starts it now,
// whatever time its marker names; the projection never puts it back.
func TestGitHubHeldIssueStartsWhenUnscheduled(t *testing.T) {
	e := newToolsEnv(t)
	at := e.clock.Now().Add(30 * 24 * time.Hour).UTC().Format("2006-01-02T15:04Z")
	n, w := e.heldClaim("Next month", "Check the release first.\n\n<!-- runAt: "+at+" -->")
	if why := e.runHold(w.ID); why != "" {
		t.Fatalf("released before its time: %q", why)
	}
	e.fake.SetLabels(n)
	e.converge()
	if labels := e.fake.Labels(n); len(labels) != 0 {
		t.Fatalf("the projection put the scheduled label back: %v", labels)
	}
	e.sync()
	if got := e.work(w.ID); got.State != domain.WorkReady {
		t.Fatalf("taking the label off did not wake the hold: %v", got.State)
	}
	if why := e.runHold(w.ID); why != "The scheduled label was taken off this issue, so it starts now." {
		t.Fatalf("release: %q", why)
	}
	if q := e.queued(w.ID); len(q) != 1 || q[0] != gh.TypeHoldReleased {
		t.Fatalf("agent input after release: %v", q)
	}
	a := e.start(w.ID)
	e.converge()
	if labels := e.fake.Labels(n); !equal(labels, "agent-in-progress") {
		t.Fatalf("labels once the first agent turn runs: %v", labels)
	}
	e.finish(a, nil)

	// Taken off before the hold first parks, it starts at once.
	m, v := e.heldClaim("Also later", "<!-- runAt: "+at+" -->")
	e.fake.SetLabels(m)
	if why := e.runHold(v.ID); why != "The scheduled label was taken off this issue, so it starts now." {
		t.Fatalf("unscheduled before the hold parked: %q", why)
	}
}

// A held issue starts when another agent reports: issue:21:review waits on
// the turn-ended Event the host publishes with the other agent's outcome.
func TestGitHubHeldIssueStartsWhenAnotherAgentReports(t *testing.T) {
	e := newToolsEnv(t)
	n21, w21 := e.claim("Wave 1", "", "bug")
	_, w20 := e.heldClaim("Wave 2", "after wave 1\n\n<!-- waitFor: issue:"+itoa(n21)+":review -->")
	if why := e.runHold(w20.ID); why != "" {
		t.Fatalf("released early: %q", why)
	}
	a := e.start(w21.ID)
	e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("building")}})
	e.publishTurns()
	if got := e.work(w20.ID); got.State != domain.WorkWaiting {
		t.Fatalf("a building turn met a review wait: %v", got.State)
	}
	e.fake.AddComment(n21, ghAlice, "Looks close")
	e.sync()
	b := e.start(w21.ID)
	e.finish(b, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("review")}})
	e.publishTurns()
	if got := e.work(w20.ID); got.State != domain.WorkReady {
		t.Fatalf("the review turn did not wake wave 2: %v", got.State)
	}
	if why := e.runHold(w20.ID); !strings.Contains(why, "This issue was held, waiting for the agent on #"+itoa(n21)+" to end a turn in review. That has happened") {
		t.Fatalf("release: %q", why)
	}
	// Turn Events are never input for the reporting issue's own Work.
	for _, typ := range e.queued(w21.ID) {
		if typ == domain.TypeTurnEnded {
			t.Fatal("turn event queued for its own Work")
		}
	}
	// One Event per turn on the issue's key.
	if got := e.countType(domain.TypeTurnEnded); got != 2 {
		t.Fatalf("turn events: %d", got)
	}
}

// A turn may end in any status, not only the work-issue playbook's: a job
// or a person approving ends in "approved", and issue:<n>:approved waits on
// it like any other.
func TestGitHubHeldIssueWaitsOnAnyTurnStatus(t *testing.T) {
	e := newToolsEnv(t)
	n21, w21 := e.claim("Needs sign-off", "", "bug")
	_, w20 := e.heldClaim("Ship it", "after sign-off\n\n<!-- waitFor: issue:"+itoa(n21)+":approved -->")
	if why := e.runHold(w20.ID); why != "" {
		t.Fatalf("released early: %q", why)
	}
	a := e.start(w21.ID)
	e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("approved")}})
	e.publishTurns()
	if got := e.work(w20.ID); got.State != domain.WorkReady {
		t.Fatalf("the approved turn did not wake the held issue: %v", got.State)
	}
	if got := e.countType(domain.TypeTurnEnded); got != 1 {
		t.Fatalf("turn events: %d", got)
	}
}

// publishTurns lets the host's turn-ended Events reach their waiters.
func (e *toolsEnv) publishTurns() {
	e.t.Helper()
	e.route()
	if err := e.scheduler.ReconcileSubscriptions(context.Background(), 50); err != nil {
		e.t.Fatal(err)
	}
	e.route()
}

// opsScope registers a second scope, ops, with its own GitHub repository.
func (e *toolsEnv) opsScope() *githubtest.Server {
	t := e.t
	ops := githubtest.New("octo/ops", "tok")
	t.Cleanup(ops.Close)
	opsExt := `{"namespace":"github/github.com/octo/ops","scope":"ops","repo":"octo/ops"}`
	e.putScope("ops", opsExt)
	cfg, _ := gh.ParseConnection([]byte(`{"api_url":"` + ops.URL + `"}`))
	c, _ := gh.NewClient(cfg, func(context.Context, string) (string, error) { return "tok", nil }, gh.ClientOptions{Now: e.clock.Now})
	s, _ := gh.ParseExtension([]byte(opsExt), nil)
	p, _ := gh.NewProjector(gh.ProjectorOptions{Store: e.store, Client: c, Settings: s, Now: e.clock.Now})
	e.extra = []gh.Source{{Settings: s, Client: c, Projector: p}}
	in := gh.NewIngress(s, c, e.clock.Now, gh.IngressOptions{})
	if err := e.ingress.Register(context.Background(), "github/ops", extension.Source{Namespace: s.Namespace, ScopeID: "ops"}, in, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	return ops
}

// A wait on another scope's PR needs that scope in read_scopes (B04). The
// refusal comes when the condition is resolved and says how to allow it.
func TestGitHubCrossScopeWaitNeedsAuthorization(t *testing.T) {
	e := newToolsEnv(t)
	ops := e.opsScope()
	opsPR := ops.OpenPull("Deploy", "", "deploy", "d1", ghAlice)
	_, w := e.claim("Needs the deploy", "", "bug")
	a := e.start(w.ID)
	cond := "pr:ops/" + itoa(opsPR) + ":merged"
	_, err := e.call(a, gh.OpWait, "", map[string]any{"conditions": []string{cond}, "reason": "after the deploy"})
	refused(t, err, "not_allowed")
	if !strings.Contains(err.Error(), `add "ops" to `+string(ghScope)+"'s authorization.read_scopes") {
		t.Fatalf("refusal does not say how to allow it: %v", err)
	}
	e.mu.Lock()
	e.aliasOK = true
	e.mu.Unlock()
	if _, err = e.call(a, gh.OpWait, "", map[string]any{"conditions": []string{cond}, "reason": "after the deploy"}); err != nil {
		t.Fatalf("authorized cross-scope wait: %v", err)
	}
	e.finish(a, nil)
	ops.MergePull(opsPR)
	for i := 0; i < 50; i++ {
		res, err := e.ingress.Reconcile(context.Background(), "github/ops")
		if err != nil {
			t.Fatal(err)
		}
		if res.Complete {
			break
		}
	}
	e.route()
	if err := e.scheduler.ReconcileSubscriptions(context.Background(), 50); err != nil {
		t.Fatal(err)
	}
	if got := e.work(w.ID); got.State != domain.WorkReady {
		t.Fatalf("cross-scope merge did not wake: %v", got.State)
	}
}

// github.attachment.get reads another project's repository only when
// this project may read it (read_scopes); without the grant the link is
// refused before anything is fetched.
func TestGitHubFetchFromAnotherProjectNeedsReadScope(t *testing.T) {
	e := newToolsEnv(t)
	ops := e.opsScope()
	ops.ServeFile("runbook.md", []byte("# Runbook"), "")
	_, w := e.claim("Follow the runbook", "", "bug")
	a := e.start(w.ID)
	link := map[string]any{"url": ops.URL + "/octo/ops/files/runbook.md"}
	_, err := e.call(a, gh.OpFetch, "", link)
	refused(t, err, "not_allowed")
	if !strings.Contains(err.Error(), "authorization.read_scopes") || len(ops.FileReads()) != 0 {
		t.Fatalf("refusal %v, reads %+v", err, ops.FileReads())
	}
	e.mu.Lock()
	e.aliasOK = true
	e.mu.Unlock()
	if out, err := e.call(a, gh.OpFetch, "", link); err != nil || out.Output.Schema != gh.FileSchema {
		t.Fatalf("fetch with read_scopes: %v %+v", err, out)
	}
	if reads := ops.FileReads(); len(reads) != 1 || reads[0].Token != "tok" {
		t.Fatalf("ops reads: %+v", reads)
	}
}

// A comment attachment's link doesn't name its repository, so one posted
// on another project's issue is fetched by naming that project, which
// needs the same grant as reading its issues; without project, the
// refusal says to pass it.
func TestGitHubFetchAttachmentFromAnotherProject(t *testing.T) {
	e := newToolsEnv(t)
	ops := e.opsScope()
	ops.ServeFile("shot.png", []byte("png"), "")
	_, w := e.claim("Look at the ops screenshot", "", "bug")
	a := e.start(w.ID)
	url := ops.URL + "/user-attachments/files/shot.png"
	_, err := e.call(a, gh.OpFetch, "", map[string]any{"url": url})
	refused(t, err, "not_allowed")
	if !strings.Contains(err.Error(), "as project") {
		t.Fatalf("refusal doesn't say to pass project: %v", err)
	}
	_, err = e.call(a, gh.OpFetch, "", map[string]any{"url": url, "project": "ops"})
	refused(t, err, "not_allowed")
	if len(ops.FileReads()) != 0 {
		t.Fatalf("fetched without the grant: %+v", ops.FileReads())
	}
	e.mu.Lock()
	e.aliasOK = true
	e.mu.Unlock()
	if out, err := e.call(a, gh.OpFetch, "", map[string]any{"url": url, "project": "ops"}); err != nil || out.Output.Schema != gh.FileSchema {
		t.Fatalf("attachment with project: %v %+v", err, out)
	}
	// One missing from the Work's own repositories says how to look elsewhere.
	_, err = e.call(a, gh.OpFetch, "", map[string]any{"url": e.fake.URL + "/user-attachments/files/missing.png"})
	refused(t, err, "not_found")
	if !strings.Contains(err.Error(), "pass that project as project") {
		t.Fatalf("not-found refusal: %v", err)
	}
}

// A Work in a scope that registers no repository (a Slack thread) files an
// issue in another project and waits for it to close: conditions naming that
// project resolve there, one naming its own project is refused, and the
// close wakes it.
func TestGitHubWaitFromAScopeWithoutARepository(t *testing.T) {
	e := newToolsEnv(t)
	ops := e.opsScope()
	n := ops.OpenIssue("Add the export button", "Asked for in Slack.", ghAlice)
	e.putScope("bare", `{"namespace":"github/github.com/octo/bare","scope":"bare","repo":"octo/bare"}`)
	key := domain.CorrelationKey{Source: "slack/T1", ExternalID: "thread-9"}
	at := e.clock.Now()
	if _, _, err := e.ingress.Accept(context.Background(), "bare", domain.Event{ID: "request-thread-9", Type: "fixture.request", Source: "slack/T1",
		DeliveryID: "thread-9", OccurredAt: at, ReceivedAt: at, CorrelationKey: &key}); err != nil {
		t.Fatal(err)
	}
	e.route()
	w := e.work("work/thread-9")
	a := e.start(w.ID)
	e.mu.Lock()
	e.aliasOK = true
	e.mu.Unlock()
	_, err := e.call(a, gh.OpWait, "", map[string]any{"conditions": []string{"issue:" + itoa(n) + ":closed"}, "reason": "until it ships"})
	refused(t, err, "no_repository")
	out := e.must(a, gh.OpWait, "", map[string]any{"conditions": []string{"issue:ops/" + itoa(n) + ":closed"}, "until": e.clock.Now().Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339), "reason": "until it ships"})
	if !strings.Contains(string(mustJSON(out)), "end your turn now") {
		t.Fatalf("wait: %v", out)
	}
	e.finish(a, nil)
	if got := e.work(w.ID); got.State != domain.WorkWaiting {
		t.Fatalf("thread Work after its wait: %v", got.State)
	}
	ops.CloseIssue(n, "completed")
	for i := 0; i < 50; i++ {
		res, err := e.ingress.Reconcile(context.Background(), "github/ops")
		if err != nil {
			t.Fatal(err)
		}
		if res.Complete {
			break
		}
	}
	e.route()
	if err := e.scheduler.ReconcileSubscriptions(context.Background(), 50); err != nil {
		t.Fatal(err)
	}
	if got := e.work(w.ID); got.State != domain.WorkReady {
		t.Fatalf("the other project's close did not wake the thread: %v", got.State)
	}
}

// An agent finds and files issues in another project by naming it. Filing
// and commenting need that project in file_scopes, and looking needs it in
// file_scopes or read_scopes; each refusal names the grant to add.
func TestGitHubIssuesInAnotherProject(t *testing.T) {
	e := newToolsEnv(t)
	ops := e.opsScope()
	existing := ops.OpenIssue("Deploys are slow", "Ten minutes.", ghAlice)
	_, w := e.claim("Needs faster deploys", "", "bug")
	a := e.start(w.ID)

	_, err := e.call(a, gh.OpIssueList, "", map[string]any{"project": "ops"})
	refused(t, err, "not_allowed")
	if !strings.Contains(err.Error(), `add "ops" to `+string(ghScope)+"'s authorization.file_scopes (or read_scopes)") {
		t.Fatalf("list refusal does not say how to allow it: %v", err)
	}
	e.mu.Lock()
	e.aliasOK = true
	e.mu.Unlock()
	list := e.must(a, gh.OpIssueList, "", map[string]any{"project": "ops"})
	if !strings.Contains(string(mustJSON(list)), "Deploys are slow") || strings.Contains(string(mustJSON(list)), "Needs faster deploys") {
		t.Fatalf("list in ops: %v", list)
	}
	ops.AddComment(existing, ghAlice, "Mostly the image build.")
	view := e.must(a, gh.OpIssueView, "", map[string]any{"project": "ops", "number": existing})
	if view["title"] != "Deploys are slow" || !strings.Contains(string(mustJSON(view["comments"])), `\"project\": \"ops\", \"number\": `+itoa(existing)) {
		t.Fatalf("view in ops: %v", view)
	}
	if _, err = e.call(a, gh.OpIssueView, "", map[string]any{"project": "ops"}); err == nil {
		t.Fatal("a view in another project needs a number")
	}
	// read_scopes alone doesn't let it write there.
	_, err = e.call(a, gh.OpIssueCreate, "", map[string]any{"project": "ops", "title": "Cache the image build", "body": "From the widgets work."})
	refused(t, err, "not_allowed")
	if !strings.Contains(err.Error(), `may not file issues in ops; to allow it, add "ops" to `+string(ghScope)+"'s authorization.file_scopes") {
		t.Fatalf("create refusal does not say how to allow it: %v", err)
	}
	_, err = e.call(a, gh.OpIssueComment, "", map[string]any{"project": "ops", "number": existing, "body": "Same here."})
	refused(t, err, "not_allowed")
	_, err = e.call(a, gh.OpIssueCreate, "", map[string]any{"project": "nowhere", "title": "x", "body": "y"})
	refused(t, err, "no_project")

	e.mu.Lock()
	e.aliasOK, e.fileOK = false, true
	e.mu.Unlock()
	_, err = e.call(a, gh.OpIssueCreate, "", map[string]any{"project": "ops", "title": "Held", "body": "y", "until": "2030-01-01T00:00Z"})
	refused(t, err, "hold_unsupported")
	out := e.must(a, gh.OpIssueCreate, "create-ops", map[string]any{"project": "ops", "title": "Cache the image build", "body": "From the widgets work."})
	if out["state"] != "posted" {
		t.Fatalf("create in ops: %v", out)
	}
	n := int(out["number"].(float64))
	if got := ops.Issue(n); got.Title != "Cache the image build" || gh.ParseAgent(got.Body) == nil {
		t.Fatalf("ops issue: %+v", got)
	}
	if again := e.must(a, gh.OpIssueCreate, "create-ops", map[string]any{"project": "ops", "title": "Cache the image build", "body": "From the widgets work."}); again["number"] != out["number"] {
		t.Fatalf("retried create opened another: %v", again)
	}
	if strings.Contains(string(mustJSON(e.must(a, gh.OpIssueList, "", map[string]any{}))), "Cache the image build") {
		t.Fatal("the issue was opened in the Work's own repository")
	}
	if c := e.must(a, gh.OpIssueComment, "", map[string]any{"project": "ops", "number": existing, "body": "Filed the cache work."}); c["state"] != "posted" {
		t.Fatalf("comment in ops: %v", c)
	}
	var mine int
	for _, c := range ops.Comments(existing) {
		if gh.ParseAgent(c.Body) != nil && strings.Contains(c.Body, "Filed the cache work.") {
			mine++
		}
	}
	if mine != 1 {
		t.Fatalf("agent comments in ops: %+v", ops.Comments(existing))
	}
	_, err = e.call(a, gh.OpIssueComment, "", map[string]any{"project": "ops", "body": "no number"})
	refused(t, err, "number_required")
}

// A PR head with no checks at all reports "No checks ran" after
// no_checks_minutes, as an ordinary routed input.
func TestGitHubNoChecksRanIsObserved(t *testing.T) {
	e := newToolsEnv(t)
	_, w := e.claim("No CI", "", "bug")
	pr := e.fake.OpenPull("Change", "", "agent/issue-1", "h1", ghAlice)
	e.sync()
	if e.countType(gh.TypeChecksNone) != 0 {
		t.Fatal("no-checks reported before the delay")
	}
	e.clock.Add(11 * time.Minute)
	e.sync()
	if q := e.queued(w.ID); len(q) == 0 || q[len(q)-1] != gh.TypeChecksNone {
		t.Fatalf("queued: %v", q)
	}
	var none domain.Event
	for _, ev := range e.events() {
		if ev.Event.Type == gh.TypeChecksNone {
			none = ev.Event
		}
	}
	if text, _ := gh.RenderEvent(none, nil); !strings.Contains(text, "No checks ran on PR #"+itoa(pr)) {
		t.Fatalf("render: %s", text)
	}
	before := e.countType(gh.TypeChecksNone)
	e.sync()
	if e.countType(gh.TypeChecksNone) != before {
		t.Fatal("no-checks observed twice for one head")
	}
}

// A fine-grained personal access token cannot hold the Checks permission,
// so GitHub refuses check runs with an ordinary 403 (seen on the real sandbox
// in 03-06, where it failed every reconcile once a PR existed). Reconcile must
// keep working: Actions workflow runs stand in for check runs when readable;
// when they are refused too, nothing is observed for the head (never a false
// "No checks ran") and the checks tool says why.
func TestGitHubChecksWithoutTheChecksPermission(t *testing.T) {
	t.Run("workflow runs stand in", func(t *testing.T) {
		e := newToolsEnv(t)
		_, w := e.claim("CI via Actions", "", "bug")
		e.fake.OpenPull("Change", "", "agent/issue-1", "h1", ghAlice)
		e.fake.SetCheck("h1", "build", "completed", "success")
		e.fake.RefuseCheckRuns(true)
		e.sync()
		if q := e.queued(w.ID); len(q) == 0 || q[len(q)-1] != gh.TypeChecksPassed {
			t.Fatalf("queued: %v", q)
		}
	})
	t.Run("nothing readable", func(t *testing.T) {
		e := newToolsEnv(t)
		_, w := e.claim("No readable CI", "", "bug")
		pr := e.fake.OpenPull("Change", "", "agent/issue-1", "h1", ghAlice)
		e.fake.RefuseCheckRuns(false)
		e.sync()
		e.clock.Add(11 * time.Minute)
		e.sync()
		if n := e.countType(gh.TypeChecksNone); n != 0 {
			t.Fatalf("no-checks reported although check runs are unreadable (%d)", n)
		}
		a := e.start(w.ID)
		out := e.must(a, gh.OpChecks, "", map[string]any{"number": pr})
		if out["state"] != "unknown" || !strings.Contains(fmt.Sprint(out["note"]), "Checks permission") {
			t.Fatalf("checks tool: %v", out)
		}
		e.finish(a, nil)
	})
}

// An agent reads a failed run that has no PR, such as a deploy on main, by its
// ID or link, within the repositories its Work may read.
func TestGitHubChecksLogOfARun(t *testing.T) {
	e := newToolsEnv(t)
	_, w := e.claim("Deploy failed", "", "bug")
	at := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	e.fake.SetCheck("m1", "build", "completed", "success")
	e.fake.SetCheck("m1", "deploy-api", "completed", "failure")
	e.fake.SetJobLog("m1", "deploy-api", []byte("2026-11-21T10:00:00.000Z migration failed\n2026-11-21T10:00:01.000Z ##[error]Process completed with exit code 1.\n"))
	e.fake.SetJobSteps("m1", "deploy-api",
		githubtest.Step{Name: "Migrate", Conclusion: "failure", Started: at, Completed: at.Add(time.Second)},
		githubtest.Step{Name: "Open an issue", Conclusion: "success", Started: at.Add(time.Second), Completed: at.Add(2 * time.Second)})
	run, jobs := e.fake.GroupRun("m1", "build", "deploy-api")
	id := strconv.FormatInt(run, 10)
	link := e.fake.URL + "/" + e.fake.Repo + "/actions/runs/" + id
	a := e.start(w.ID)
	refused := func(what, want string, in map[string]any) {
		t.Helper()
		if _, err := e.call(a, gh.OpChecksLog, "", in); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", what, err)
		}
	}
	read := func(in map[string]any) {
		t.Helper()
		out := e.must(a, gh.OpChecksLog, "", in)
		if out["check"] != "deploy-api" || out["step"] != "Migrate" || out["sha"] != "m1" || fmt.Sprint(out["run"]) != id || out["pr"] != nil || !strings.Contains(fmt.Sprint(out["log"]), "migration failed") {
			t.Fatalf("%v: %v", in, out)
		}
	}
	refused("no PR", "pass run", map[string]any{"check": "deploy-api"})
	read(map[string]any{"run": id})
	read(map[string]any{"run": link, "check": "deploy-api"})
	jobLink := link + "/job/" + strconv.FormatInt(jobs[1], 10)
	read(map[string]any{"run": jobLink})
	// A link to another of its jobs still answers for the check named.
	read(map[string]any{"run": link + "/job/" + strconv.FormatInt(jobs[0], 10), "check": "deploy-api"})
	refused("both", "not both", map[string]any{"run": id, "number": 1})
	refused("unknown job", "no GitHub Actions job named", map[string]any{"run": id, "check": "nope"})
	refused("not a run", "run must be", map[string]any{"run": "deploy"})
	refused("another repository", "isn't a repository", map[string]any{"run": e.fake.URL + "/other/repo/actions/runs/" + id})
	refused("two repositories", "the run's link is in", map[string]any{"run": link, "repo": "other/repo"})
	refused("another host", "the run's link is on", map[string]any{"run": "https://example.com/" + e.fake.Repo + "/actions/runs/" + id})
	refused("another run's job", "isn't one of run", map[string]any{"run": e.fake.URL + "/" + e.fake.Repo + "/actions/runs/1/job/" + strconv.FormatInt(jobs[1], 10)})
	// Re-running the job leaves the failed attempt readable by its link.
	e.fake.RerunCheck("m1", "deploy-api")
	read(map[string]any{"run": link + "/attempts/1"})
	read(map[string]any{"run": jobLink})
	refused("the latest attempt", "still in_progress", map[string]any{"run": id, "check": "deploy-api"})
	// A run named without an attempt says how to read an earlier one.
	refused("a running job's earlier attempt", "until it finishes; if the run is being run again, pass the failed job's link", map[string]any{"run": id, "check": "deploy-api"})
	refused("no failed job's earlier attempt", "github.checks gives; if the run is being run again, pass the failed job's link", map[string]any{"run": id})
	if _, err := e.call(a, gh.OpChecksLog, "", map[string]any{"run": link + "/attempts/2", "check": "deploy-api"}); err == nil || !strings.Contains(err.Error(), "still in_progress") || strings.Contains(err.Error(), "run again") {
		t.Fatalf("an attempt named: %v", err)
	}
	e.finish(a, nil)
}

// An agent reads a failed job's log through the toolbelt: the failing part
// by default, the whole log to a file, and a clear refusal when the job is
// ambiguous, unfinished or not readable.
func TestGitHubChecksLog(t *testing.T) {
	e := newToolsEnv(t)
	_, w := e.claim("Red CI", "", "bug")
	pr := e.fake.OpenPull("Change", "", "agent/issue-1", "h1", ghAlice)
	e.fake.SetCheck("h1", "build", "completed", "success")
	e.fake.SetCheck("h1", "test", "completed", "failure")
	e.fake.SetJobLog("h1", "test", []byte("2026-11-21T10:00:00.000Z --- FAIL: TestThing\n2026-11-21T10:00:01.000Z ##[error]Process completed with exit code 1.\n"))
	a := e.start(w.ID)
	out := e.must(a, gh.OpChecksLog, "", map[string]any{"number": pr})
	if out["check"] != "test" || out["truncated"] != false || !strings.Contains(fmt.Sprint(out["log"]), "--- FAIL: TestThing") {
		t.Fatalf("log: %v", out)
	}
	saved, err := e.call(a, gh.OpChecksLog, "", map[string]any{"number": pr, "save_to": "test.log"})
	if err != nil {
		t.Fatal(err)
	}
	if raw, save := e.saved(a, saved.Output); !strings.HasPrefix(string(raw), "2026-11-21T10:00:00.000Z --- FAIL") || save != "test.log" {
		t.Fatalf("saved log: %q %s", raw, save)
	}
	if _, err := e.call(a, gh.OpChecksLog, "", map[string]any{"number": pr, "check": "nope"}); err == nil || !strings.Contains(err.Error(), "no GitHub Actions job") {
		t.Fatalf("unknown check: %v", err)
	}
	e.fake.SetCheck("h1", "lint", "completed", "failure")
	if _, err := e.call(a, gh.OpChecksLog, "", map[string]any{"number": pr}); err == nil || !strings.Contains(err.Error(), "lint, test") {
		t.Fatalf("two failed jobs: %v", err)
	}
	e.fake.SetCheck("h1", "slow", "in_progress", "")
	if _, err := e.call(a, gh.OpChecksLog, "", map[string]any{"number": pr, "check": "slow"}); err == nil || !strings.Contains(err.Error(), "still in_progress") {
		t.Fatalf("running job: %v", err)
	} else if strings.Contains(err.Error(), "run again") {
		t.Fatalf("a PR's running job points at a run's attempts: %v", err)
	}
	green := e.fake.OpenPull("Green", "", "agent/green", "h2", ghAlice)
	e.fake.SetCheck("h2", "build", "completed", "success")
	if _, err := e.call(a, gh.OpChecksLog, "", map[string]any{"number": green}); err == nil || !strings.Contains(err.Error(), "no GitHub Actions job has failed") || strings.Contains(err.Error(), "run again") {
		t.Fatalf("no failed job on a PR: %v", err)
	}
	e.fake.RefuseCheckRuns(false)
	if _, err := e.call(a, gh.OpChecksLog, "", map[string]any{"number": pr, "check": "test"}); err == nil || !strings.Contains(err.Error(), "Actions read") {
		t.Fatalf("refused: %v", err)
	}
	e.finish(a, nil)
}

// A cancelled check counts as a failure and a skipped one as a pass, so
// github.checks also gives GitHub's own conclusion, and github.checks.log says
// that a job which never ran has no log rather than that it can't be seen.
func TestGitHubChecksTellCancelledFromFailedAndSkippedFromPassed(t *testing.T) {
	e := newToolsEnv(t)
	_, w := e.claim("Cancelled CI", "", "bug")
	pr := e.fake.OpenPull("Change", "", "agent/issue-1", "h1", ghAlice)
	at := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	for name, conclusion := range map[string]string{"build": "success", "commitlint": "cancelled", "deploy": "skipped", "never-started": "failure", "test": "failure"} {
		e.fake.SetCheck("h1", name, "completed", conclusion)
	}
	e.fake.SetCheck("h1", "slow", "in_progress", "")
	e.fake.SetJobSteps("h1", "test", githubtest.Step{Name: "Test", Conclusion: "failure", Started: at, Completed: at.Add(time.Second)})
	e.fake.SetStatus("h1", "external", "success", "")
	a := e.start(w.ID)
	out := e.must(a, gh.OpChecks, "", map[string]any{"number": pr})
	got := map[string]string{}
	for _, r := range out["runs"].([]any) {
		r := r.(map[string]any)
		got[fmt.Sprint(r["name"])] = fmt.Sprint(r["state"], " ", r["conclusion"])
	}
	// What hasn't finished, and a commit status, have no conclusion.
	want := map[string]string{"build": "success success", "commitlint": "failure cancelled", "deploy": "success skipped", "never-started": "failure failure",
		"test": "failure failure", "slow": "pending <nil>", "external": "success <nil>"}
	if !maps.Equal(got, want) {
		t.Fatalf("checks %v, want %v", got, want)
	}
	for name, says := range map[string]string{
		"commitlint":    `"commitlint" was cancelled before it ran, so GitHub has no log for it`,
		"deploy":        `"deploy" was skipped, so GitHub has no log for it`,
		"never-started": `"never-started" concluded failure without running a step`,
		"test":          `GitHub has no log for "test", which concluded failure`,
	} {
		_, err := e.call(a, gh.OpChecksLog, "", map[string]any{"number": pr, "check": name})
		var refused *extension.OperationError
		if !errors.As(err, &refused) || refused.Code != "no_log" || !strings.Contains(refused.Message, says) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// Negative control: a cancelled job that did write a log still gives it.
	e.fake.SetJobLog("h1", "commitlint", []byte("2026-11-21T10:00:00.000Z ##[error]The operation was canceled.\n"))
	if out := e.must(a, gh.OpChecksLog, "", map[string]any{"number": pr, "check": "commitlint"}); out["conclusion"] != "cancelled" || !strings.Contains(fmt.Sprint(out["log"]), "was canceled") {
		t.Fatalf("a cancelled job's log: %v", out)
	}
	e.finish(a, nil)
}

// A tool comment or issue whose response is lost is never written twice:
// the call reports it pending, and the projector confirms it by marker.
func TestGitHubToolWritesWithLostResponsesAreRecovered(t *testing.T) {
	e := newToolsEnv(t)
	n, w := e.claim("Lossy", "", "bug")
	a := e.start(w.ID)
	e.fake.LoseNextResponse("/repos/"+ghRepo+"/issues/"+itoa(n)+"/comments", 1)
	out := e.must(a, gh.OpIssueComment, "c", map[string]any{"body": "Started."})
	if out["state"] != "pending" {
		t.Fatalf("lost comment: %v", out)
	}
	// A retry inside the search delay does not post again.
	if again := e.must(a, gh.OpIssueComment, "c", map[string]any{"body": "Started."}); again["state"] != "pending" {
		t.Fatalf("retry: %v", again)
	}
	e.fake.LoseNextResponse("/repos/"+ghRepo+"/issues", 1)
	created := e.must(a, gh.OpIssueCreate, "i", map[string]any{"title": "Follow-up", "body": "Later."})
	if created["state"] != "pending" {
		t.Fatalf("lost issue: %v", created)
	}
	e.finish(a, nil)
	e.clock.Add(31 * time.Second)
	if res := e.converge(); res.Recovered != 1 {
		t.Fatalf("comment recovery: %+v", res)
	}
	e.converge()
	if mine := e.agentComments(n); len(mine) != 1 {
		t.Fatalf("%d agent comments", len(mine))
	}
	issues := 0
	for i := 1; i <= 3; i++ {
		func() {
			defer func() { _ = recover() }()
			if e.fake.Issue(i).Title == "Follow-up" {
				issues++
			}
		}()
	}
	if issues != 1 {
		t.Fatalf("%d follow-up issues", issues)
	}
}

// requestRoute stands in for a Slack route: a request Event starts Work keyed
// to its thread, which owns no GitHub issue. One in a thread whose Work has
// finished starts Work that succeeds it, under a key of its own.
var requestRoute = routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
	e := in.Event.Event
	if e.Type != "fixture.request" || e.CorrelationKey == nil {
		return extension.RouteDecision{}, nil
	}
	if w := in.Work; w != nil && w.State.Terminal() {
		key := w.CorrelationKeys[0]
		key.ExternalID += "/again"
		return extension.RouteDecision{Match: true, Successor: true, CreateID: w.ID + "/again", Kind: "fixture.request", AttachKeys: []domain.CorrelationKey{key}}, nil
	}
	return extension.RouteDecision{Match: true, CreateID: domain.ID("work/" + e.CorrelationKey.ExternalID), Kind: "fixture.request"}, nil
})

// request starts Work from a Slack-like thread in the GitHub scope.
func (e *toolsEnv) request(thread string) domain.Work {
	e.t.Helper()
	key := domain.CorrelationKey{Source: "slack/T1", ExternalID: thread}
	at := e.clock.Now()
	if _, _, err := e.ingress.Accept(context.Background(), ghScope, domain.Event{ID: domain.ID("request-" + thread), Type: "fixture.request", Source: "slack/T1",
		DeliveryID: thread, OccurredAt: at, ReceivedAt: at, CorrelationKey: &key}); err != nil {
		e.t.Fatal(err)
	}
	e.route()
	return e.work(domain.ID("work/" + thread))
}

// Work that owns no issue (a Slack request to review a PR) reaches a PR in a
// repository its scope registers: it views it, comments and replies in a
// review thread through marked durable intents, recovered by marker after a
// lost response, without taking the PR from the Work that owns it.
func TestGitHubPROperationsWithoutAnIssue(t *testing.T) {
	e := newToolsEnv(t)
	n, owner := e.claim("Header wobbles", "", "bug")
	pr := e.fake.OpenPull("Fix the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
	inline := e.fake.AddReviewComment(pr, ghAlice, "Why this offset?", "header.go", 12)
	e.fake.SetCheck("h1", "ci", "completed", "success")
	e.sync()
	w := e.request("thread-1")
	a := e.start(w.ID)

	// It opens no PR without naming its branch, and lists none it didn't open.
	_, err := e.call(a, gh.OpPRCreate, "", map[string]any{"title": "t", "body": "b"})
	refused(t, err, "head_required")
	if list := e.must(a, gh.OpPRList, "", map[string]any{}); len(list["prs"].([]any)) != 0 {
		t.Fatalf("list: %v", list)
	}
	view := e.must(a, gh.OpPRView, "", map[string]any{"number": pr})
	if view["repo"] != ghRepo || view["title"] != "Fix the header" || !strings.Contains(string(mustJSON(view["comments"])), `\"repo\": \"`+ghRepo+`\"`) {
		t.Fatalf("view: %v", view)
	}
	if c := e.must(a, gh.OpChecks, "", map[string]any{"number": pr, "repo": ghRepo}); c["state"] != "passed" {
		t.Fatalf("checks: %v", c)
	}
	_, err = e.call(a, gh.OpChecks, "", map[string]any{})
	refused(t, err, "missing_field")

	// A lost response leaves each post pending; the marker confirms it once.
	e.fake.LoseNextResponse("/repos/"+ghRepo+"/issues/"+itoa(pr)+"/comments", 1)
	if out := e.must(a, gh.OpPRComment, "review", map[string]any{"number": pr, "body": "Looks good apart from the offset."}); out["state"] != "pending" {
		t.Fatalf("lost PR comment: %v", out)
	}
	e.fake.LoseNextResponse("/repos/"+ghRepo+"/pulls/"+itoa(pr)+"/comments/", 1)
	if out := e.must(a, gh.OpPRReply, "reply", map[string]any{"number": pr, "comment_id": inline, "body": "Same question here."}); out["state"] != "pending" {
		t.Fatalf("lost reply: %v", out)
	}
	if again := e.must(a, gh.OpPRComment, "review", map[string]any{"number": pr, "body": "Looks good apart from the offset."}); again["state"] != "pending" {
		t.Fatalf("retry: %v", again)
	}
	e.finish(a, nil)
	e.clock.Add(31 * time.Second)
	if res := e.converge(); res.Recovered != 2 {
		t.Fatalf("recovery: %+v", res)
	}
	e.converge()
	if mine := e.agentComments(pr); len(mine) != 1 || gh.ParseAgent(mine[0].Body).Work != string(w.ID) {
		t.Fatalf("PR comments: %+v", mine)
	}
	replies := 0
	for _, c := range e.fake.InlineComments(pr) {
		if a := gh.ParseAgent(c.Body); a != nil && a.Work == string(w.ID) {
			replies++
		}
	}
	if replies != 1 {
		t.Fatalf("%d replies", replies)
	}

	// The PR stays the issue Work's: it hears the review, the requester
	// neither takes the PR's key nor hears its own posts back.
	e.sync()
	if got := e.work(w.ID); len(got.CorrelationKeys) != 1 || got.CorrelationKeys[0].Source != "slack/T1" {
		t.Fatalf("requester keys: %+v", got.CorrelationKeys)
	}
	if q := e.queued(w.ID); len(q) != 0 {
		t.Fatalf("requester heard: %v", q)
	}
	if q := strings.Join(e.queued(owner.ID), " "); !strings.Contains(q, gh.TypeCommentAgent) {
		t.Fatalf("owner queued: %v", q)
	}
}

// A label rule changed while a Work runs holds for its operations at once, as
// it does for the routes, though the registered entry keeps the settings it
// started with until the daemon restarts (#1255).
func TestGitHubIssueOperationsFollowTheCurrentLabels(t *testing.T) {
	e := newToolsEnv(t)
	labelled := func(labels string) string {
		return strings.TrimSuffix(ghExtensionConfig(), "}") + `,"labels":` + labels + `}`
	}
	was := labelled(`{"require":["start-now"]}`)
	e.putScope(ghScope, was)
	var err error
	if e.settings, err = gh.ParseExtension([]byte(was), []string{"hook"}); err != nil {
		t.Fatal(err)
	}
	_, w := e.claim("Orchestrate", "", "start-now")
	a := e.start(w.ID)

	// While the rule stands, it keeps a released issue back.
	n := e.fake.OpenIssue("Wave one", "", ghAlice, "backlog")
	if r := e.must(a, gh.OpIssueRelease, "", map[string]any{"number": n}); !strings.Contains(fmt.Sprint(r["kept_back"]), "start-now") {
		t.Fatalf("release under the rule: %v", r)
	}

	// The rule is removed: nothing keeps the next one back, and it starts.
	e.putScope(ghScope, ghExtensionConfig())
	n = e.fake.OpenIssue("Wave two", "", ghAlice, "backlog")
	if r := e.must(a, gh.OpIssueRelease, "", map[string]any{"number": n}); r["state"] != "released" || r["kept_back"] != nil {
		t.Fatalf("release once the rule is gone: %v", r)
	}
	e.sync()
	if _, ok := e.workFor(gh.IssueKey(n, "")); !ok {
		t.Fatal("the released issue was not claimed")
	}

	// Renamed backlog and scheduled labels are the ones new issues get, and
	// a hold under the new name is a hold.
	e.putScope(ghScope, labelled(`{"skip":["later"],"scheduled":"held"}`))
	r := e.must(a, gh.OpIssueCreate, "later", map[string]any{"title": "Someday", "body": "x", "backlog": true})
	if got := e.fake.Labels(int(r["number"].(float64))); !equal(got, "later") {
		t.Fatalf("backlogged with %v", got)
	}
	r = e.must(a, gh.OpIssueCreate, "held", map[string]any{"title": "In two hours", "body": "x", "until": e.clock.Now().Add(2 * time.Hour).UTC().Format("2006-01-02T15:04Z")})
	n = int(r["number"].(float64))
	if got := e.fake.Labels(n); !equal(got, "held") {
		t.Fatalf("held with %v", got)
	}
	e.sync()
	held, ok := e.workFor(gh.IssueKey(n, ""))
	if !ok || held.Kind != gh.WorkKindHeld {
		t.Fatalf("held issue's Work: %+v", held)
	}
	if why := e.runHold(held.ID); why != "" {
		t.Fatalf("released before its time: %q", why)
	}
}

// Reading or listing issues and PRs says when each was opened and last
// updated, so a triage can tell a stale one nobody has commented on, and
// whose a PR is.
func TestGitHubReadsGiveDates(t *testing.T) {
	e := newToolsEnv(t)
	n, w := e.claim("Header wobbles", "", "bug")
	pr := e.fake.OpenPull("Fix the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
	e.fake.Advance(48 * time.Hour)
	e.fake.SetLabels(n, append(e.fake.Labels(n), "web")...)
	e.fake.SetDraft(pr, true)
	a := e.start(w.ID)
	job := e.start(e.request("triage-dates").ID)

	dated := func(what string, got map[string]any, number int) {
		t.Helper()
		i := e.fake.Issue(number)
		created, updated := i.Created.UTC().Format(time.RFC3339), i.Updated.UTC().Format(time.RFC3339)
		if created == updated {
			t.Fatalf("%s: #%d was never updated, so the test can't tell the dates apart", what, number)
		}
		if got["created_at"] != created || got["updated_at"] != updated {
			t.Fatalf("%s: created_at %v, updated_at %v; want %s and %s", what, got["created_at"], got["updated_at"], created, updated)
		}
	}
	only := func(out map[string]any, key string) map[string]any {
		t.Helper()
		list := out[key].([]any)
		if len(list) != 1 {
			t.Fatalf("%s: %v, want one", key, list)
		}
		return list[0].(map[string]any)
	}
	dated("issue.view", e.must(job, gh.OpIssueView, "", map[string]any{"number": n}), n)
	dated("issue.list", only(e.must(job, gh.OpIssueList, "", map[string]any{}), "issues"), n)
	dated("pr.list", only(e.must(a, gh.OpPRList, "", map[string]any{}), "prs"), pr)
	dated("pr.list open", only(e.must(job, gh.OpPRList, "", map[string]any{"open": true}), "prs"), pr)
	view := e.must(job, gh.OpPRView, "", map[string]any{"number": pr})
	dated("pr.view", view, pr)
	if view["author"] != ghAlice.Login {
		t.Fatalf("pr.view author: %v", view["author"])
	}
}

// Work that owns no issue (a triage, a scheduled job, a Slack thread) files
// and reads issues: in its own project's tracker, naming the issue to view
// or comment on, and in another project through file_scopes, as an issue's
// Work does (#336).
func TestGitHubIssueOperationsWithoutAnIssue(t *testing.T) {
	e := newToolsEnv(t)
	ops := e.opsScope()
	existing := ops.OpenIssue("Deploys are slow", "Ten minutes.", ghAlice)
	own, _ := e.claim("Header wobbles", "", "bug")
	w := e.request("triage-1")
	a := e.start(w.ID)

	// Its own project: list, view by number, comment by number, create.
	if list := e.must(a, gh.OpIssueList, "", map[string]any{}); !strings.Contains(string(mustJSON(list)), "Header wobbles") {
		t.Fatalf("own list: %v", list)
	}
	_, err := e.call(a, gh.OpIssueView, "", map[string]any{})
	refused(t, err, "number_required")
	e.fake.AddComment(own, ghAlice, "Only on mobile.")
	view := e.must(a, gh.OpIssueView, "", map[string]any{"number": own})
	if view["title"] != "Header wobbles" || !strings.Contains(string(mustJSON(view["comments"])), `\"number\": `+itoa(own)) {
		t.Fatalf("own view: %v", view)
	}
	_, err = e.call(a, gh.OpIssueComment, "", map[string]any{"body": "no number"})
	refused(t, err, "number_required")
	if c := e.must(a, gh.OpIssueComment, "", map[string]any{"number": own, "body": "Seen in triage."}); c["state"] != "posted" {
		t.Fatalf("own comment: %v", c)
	}
	if mine := e.agentComments(own); len(mine) != 1 || gh.ParseAgent(mine[0].Body).Work != string(w.ID) {
		t.Fatalf("own comments: %+v", mine)
	}
	out := e.must(a, gh.OpIssueCreate, "create-own", map[string]any{"title": "Wobble on resize", "body": "From triage."})
	if out["state"] != "posted" {
		t.Fatalf("own create: %v", out)
	}
	if got := e.fake.Issue(int(out["number"].(float64))); got.Title != "Wobble on resize" || gh.ParseAgent(got.Body) == nil {
		t.Fatalf("own issue: %+v", got)
	}
	// Held in its own project: a condition with no project resolves against
	// the scope's tracker, and the issue carries the hold and its label.
	held := e.must(a, gh.OpIssueCreate, "create-held", map[string]any{"title": "After the wobble", "body": "Once it's fixed.", "wait": []string{"issue:" + itoa(own) + ":closed"}})
	if got := e.fake.Issue(int(held["number"].(float64))); held["state"] != "posted" || !strings.Contains(got.Body, "waitFor: issue:"+itoa(own)+":closed") || !slices.Contains(got.Labels, "scheduled") {
		t.Fatalf("held create: %v %+v", held, got)
	}
	timed := e.must(a, gh.OpIssueCreate, "create-timed", map[string]any{"title": "Check the wobble", "body": "Next year.", "until": "2030-01-01T00:00Z"})
	if got := e.fake.Issue(int(timed["number"].(float64))); timed["state"] != "posted" || !strings.Contains(got.Body, "runAt: 2030-01-01T00:00Z") || !slices.Contains(got.Labels, "scheduled") {
		t.Fatalf("timed create: %v %+v", timed, got)
	}
	// Backlogged: opened with the skip label, so no route claims it, and
	// never held as well.
	backlog := e.must(a, gh.OpIssueCreate, "create-backlog", map[string]any{"title": "Wobble on rotate", "body": "Someday.", "backlog": true})
	if got := e.fake.Issue(int(backlog["number"].(float64))); backlog["state"] != "posted" || backlog["backlog"] == nil || !equal(got.Labels, "backlog") {
		t.Fatalf("backlog create: %v %+v", backlog, got)
	}
	_, err = e.call(a, gh.OpIssueCreate, "", map[string]any{"title": "x", "body": "y", "backlog": true, "until": "2030-01-01T00:00Z"})
	refused(t, err, "backlog_held")
	// Released: the backlog label comes off and the route claims the issue
	// on its next observation; a second release leaves it as it is.
	parked := int(backlog["number"].(float64))
	if _, ok := e.workFor(gh.IssueKey(parked, "")); ok {
		t.Fatal("a backlogged issue was claimed")
	}
	if r := e.must(a, gh.OpIssueRelease, "", map[string]any{"number": parked}); r["state"] != "released" || r["kept_back"] != nil || len(e.fake.Labels(parked)) != 0 {
		t.Fatalf("release: %v %v", r, e.fake.Labels(parked))
	}
	e.sync()
	if _, ok := e.workFor(gh.IssueKey(parked, "")); !ok {
		t.Fatal("a released issue was not claimed")
	}
	if r := e.must(a, gh.OpIssueRelease, "", map[string]any{"number": parked}); r["state"] != "not_on_backlog" {
		t.Fatalf("second release: %v", r)
	}
	// Another skip label a person put there stays, and the result says it
	// still keeps the issue back.
	human := e.fake.OpenIssue("Pick a palette", "Needs a designer.", ghAlice, "Backlog", "human")
	if r := e.must(a, gh.OpIssueRelease, "", map[string]any{"number": human}); r["state"] != "released" || !strings.Contains(fmt.Sprint(r["kept_back"]), "human") || !equal(e.fake.Labels(human), "human") {
		t.Fatalf("release kept back: %v %v", r, e.fake.Labels(human))
	}
	_, err = e.call(a, gh.OpIssueRelease, "", map[string]any{})
	refused(t, err, "number_required")
	// Refused by GitHub, the agent hears what releasing needs, and the
	// label stays.
	refusedLabel := e.fake.OpenIssue("Tidy the footer", "Later.", ghAlice, "backlog")
	e.fake.RefuseLabelEdits()
	_, err = e.call(a, gh.OpIssueRelease, "", map[string]any{"number": refusedLabel})
	refusedSaying(t, err, "github_forbidden", "Resource not accessible by integration", "Issues write")
	if !equal(e.fake.Labels(refusedLabel), "backlog") {
		t.Fatalf("a refused release removed the label: %v", e.fake.Labels(refusedLabel))
	}
	e.fake.CloseIssue(human, "completed")
	_, err = e.call(a, gh.OpIssueRelease, "", map[string]any{"number": human})
	refused(t, err, "issue_closed")

	// Another project: refused until file_scopes grants it, then filed there.
	_, err = e.call(a, gh.OpIssueCreate, "", map[string]any{"project": "ops", "title": "Cache the image build", "body": "From triage."})
	refused(t, err, "not_allowed")
	e.mu.Lock()
	e.fileOK = true
	e.mu.Unlock()
	if list := e.must(a, gh.OpIssueList, "", map[string]any{"project": "ops"}); !strings.Contains(string(mustJSON(list)), "Deploys are slow") {
		t.Fatalf("ops list: %v", list)
	}
	out = e.must(a, gh.OpIssueCreate, "create-ops", map[string]any{"project": "ops", "title": "Cache the image build", "body": "From triage."})
	if got := ops.Issue(int(out["number"].(float64))); out["state"] != "posted" || got.Title != "Cache the image build" {
		t.Fatalf("ops create: %v %+v", out, got)
	}
	if c := e.must(a, gh.OpIssueComment, "", map[string]any{"project": "ops", "number": existing, "body": "Filed the cache work."}); c["state"] != "posted" {
		t.Fatalf("ops comment: %v", c)
	}
	e.finish(a, nil)

	// A scope that registers no tracker has nowhere of its own to file: the
	// refusal says to name a project.
	e.putScope("bare", `{"namespace":"github/github.com/octo/bare","scope":"bare","repo":"octo/bare"}`)
	key := domain.CorrelationKey{Source: "slack/T1", ExternalID: "bare-1"}
	at := e.clock.Now()
	if _, _, err := e.ingress.Accept(context.Background(), "bare", domain.Event{ID: "request-bare-1", Type: "fixture.request", Source: "slack/T1",
		DeliveryID: "bare-1", OccurredAt: at, ReceivedAt: at, CorrelationKey: &key}); err != nil {
		t.Fatal(err)
	}
	e.route()
	b := e.start(e.work("work/bare-1").ID)
	_, err = e.call(b, gh.OpIssueList, "", map[string]any{})
	refused(t, err, "no_repository")
	_, err = e.call(b, gh.OpIssueCreate, "", map[string]any{"title": "x", "body": "y"})
	refused(t, err, "no_repository")
	e.finish(b, nil)
}

// Work that owns no issue (a Slack thread) does code work in its scope's
// repository: it opens a PR from a branch it names, the PR becomes its own,
// it lists and edits it, and the PR's checks and comments reach it, while
// another Work can't take or edit the PR (#590).
func TestGitHubWorkWithoutAnIssueOpensAndKeepsItsPR(t *testing.T) {
	ghBob := githubtest.User{Login: "bob", Type: "User"}
	e := newToolsEnv(t)
	w := e.request("thread-pr")
	a := e.start(w.ID)

	if c := e.must(a, gh.OpContext, "", map[string]any{}); c["repo"] != ghRepo || c["base"] == "" || len(c["prs"].([]any)) != 0 {
		t.Fatalf("context: %v", c)
	}
	_, err := e.call(a, gh.OpPRCreate, "", map[string]any{"title": "t", "body": "b", "head": "agent/issue-3"})
	refused(t, err, "issue_branch")
	_, err = e.call(a, gh.OpPRCreate, "", map[string]any{"title": "t", "body": "Closes #3", "head": "fix/header"})
	refused(t, err, "issue_link")
	_, err = e.call(a, gh.OpPRCreate, "", map[string]any{"title": "t", "body": "b", "head": "fix/header", "closes_issue": false})
	refused(t, err, "no_issue")
	_, err = e.call(a, gh.OpPRCreate, "", map[string]any{"title": "t", "body": "b", "head": "fix/header", "repo": "octo/elsewhere"})
	refused(t, err, "unregistered_repo")

	out := e.must(a, gh.OpPRCreate, "c1", map[string]any{"title": "Fix the header", "body": "Centres the logo.", "head": "fix/header"})
	pr := int(out["number"].(float64))
	if out["state"] != "open" || out["repo"] != ghRepo || out["note"] != nil {
		t.Fatalf("create: %v", out)
	}
	if a := gh.ParseAgent(e.fake.Issue(pr).Body); a == nil || a.Work != string(w.ID) {
		t.Fatalf("body: %q", e.fake.Issue(pr).Body)
	}
	// A retry finds the PR the first call opened, and gives it once.
	if again := e.must(a, gh.OpPRCreate, "c2", map[string]any{"title": "Fix the header", "body": "Centres the logo.", "head": "fix/header"}); again["number"] != out["number"] || again["note"] == nil {
		t.Fatalf("retry: %v", again)
	}
	e.route()
	key := domain.CorrelationKey{Source: e.settings.Namespace, ExternalID: gh.PullKey(pr)}
	if got := e.work(w.ID); !slices.Contains(got.CorrelationKeys, key) {
		t.Fatalf("keys: %+v", got.CorrelationKeys)
	}
	if q := e.queued(w.ID); len(q) != 0 {
		t.Fatalf("the attachment was input: %v", q)
	}
	if list := e.must(a, gh.OpPRList, "", map[string]any{}); !strings.Contains(string(mustJSON(list)), `"title":"Fix the header"`) {
		t.Fatalf("list: %v", list)
	}
	if c := e.must(a, gh.OpContext, "", map[string]any{}); len(c["prs"].([]any)) != 1 {
		t.Fatalf("context: %v", c)
	}
	if ed := e.must(a, gh.OpPREdit, "", map[string]any{"number": pr, "title": "Centre the header logo"}); ed["state"] != "edited" {
		t.Fatalf("edit: %v", ed)
	}
	_, err = e.call(a, gh.OpPREdit, "", map[string]any{"number": pr, "closes_issue": true})
	refused(t, err, "no_issue")
	e.finish(a, nil)

	// Its checks and comments reach it.
	e.fake.SetCheck(e.fake.Pull(pr).HeadSHA, "ci", "completed", "failure")
	e.fake.AddComment(pr, ghBob, "The logo is still off.")
	e.sync()
	q := strings.Join(e.queued(w.ID), " ")
	if !strings.Contains(q, gh.TypeChecksFailed) || !strings.Contains(q, gh.TypeCommentHuman) {
		t.Fatalf("queued: %v", q)
	}

	// Another Work neither takes the PR nor edits it.
	other := e.request("thread-other")
	b := e.start(other.ID)
	_, err = e.call(b, gh.OpPRCreate, "", map[string]any{"title": "Mine", "body": "b", "head": "fix/header"})
	refused(t, err, "head_taken")
	_, err = e.call(b, gh.OpPREdit, "", map[string]any{"number": pr, "title": "Mine"})
	refused(t, err, "not_own_pull_request")
	if list := e.must(b, gh.OpPRList, "", map[string]any{}); len(list["prs"].([]any)) != 0 {
		t.Fatalf("other's list: %v", list)
	}
	e.finish(b, nil)
	e.route()
	if got := e.work(other.ID); slices.Contains(got.CorrelationKeys, key) {
		t.Fatalf("the other Work took the PR: %+v", got.CorrelationKeys)
	}

	// Parked on something else, it is woken by its PR's news too.
	a = e.start(w.ID)
	parked, err := e.call(a, gh.OpWait, "w1", map[string]any{"until": e.clock.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339), "reason": "Waiting for the release."})
	if err != nil || parked.Wait == nil {
		t.Fatalf("wait: %v", err)
	}
	e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("done")}})
	e.sync()
	if got := e.work(w.ID); got.State != domain.WorkWaiting {
		t.Fatalf("not waiting: %v", got.State)
	}
	e.fake.AddComment(pr, ghBob, "Any news?")
	e.sync()
	if got := e.work(w.ID); got.State != domain.WorkReady {
		t.Fatalf("its PR's comment did not wake it: %v", got.State)
	}
}

// The repository must be one the scope registers, and named when it
// registers several.
func TestGitHubPROperationsNeedARegisteredRepository(t *testing.T) {
	e := newToolsEnv(t)
	pr := e.fake.OpenPull("Change", "", "feature", "h1", ghAlice)
	s, err := gh.ParseExtension([]byte(`{"namespace":"github/github.com/octo/gadgets","scope":"`+ghScope+`","repo":"octo/gadgets"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	w := e.request("thread-2")
	a := e.start(w.ID)
	_, err = e.call(a, gh.OpPRComment, "", map[string]any{"number": pr, "body": "x", "repo": "octo/elsewhere"})
	refused(t, err, "unregistered_repo")
	e.mu.Lock()
	e.extra = []gh.Source{{Settings: s, Client: e.client, Projector: e.projector}}
	e.mu.Unlock()
	_, err = e.call(a, gh.OpPRView, "", map[string]any{"number": pr})
	refused(t, err, "repo_required")
	if v := e.must(a, gh.OpPRView, "", map[string]any{"number": pr, "repo": ghRepo}); v["title"] != "Change" {
		t.Fatalf("named repo: %v", v)
	}
	e.finish(a, nil)
}

// A review is one marked durable intent: requesting changes with inline
// comments posts one review across a retry and a lost response, recovered by
// marker, and neither the review nor its inline comments come back as a
// person's news. GitHub's refusals post nothing and leave nothing to redo.
func TestGitHubPRReviewIsSubmittedOnce(t *testing.T) {
	e := newToolsEnv(t)
	n, owner := e.claim("Header wobbles", "", "bug")
	pr := e.fake.OpenPull("Fix the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
	own := e.fake.OpenPull("The bot's own change", "", "agent/elsewhere", "h2", githubtest.User{Login: "open-conduit[bot]", Type: "Bot"})
	e.sync()
	w := e.request("thread-review")
	a := e.start(w.ID)

	_, err := e.call(a, gh.OpPRReview, "", map[string]any{"number": pr, "event": "merge"})
	refused(t, err, "missing_field")
	_, err = e.call(a, gh.OpPRReview, "", map[string]any{"number": pr, "event": "request_changes"})
	refused(t, err, "missing_field")
	_, err = e.call(a, gh.OpPRReview, "", map[string]any{"number": pr, "event": "comment", "body": "x", "comments": []map[string]any{{"path": "a.go", "body": "no line"}}})
	refused(t, err, "invalid_comment")
	_, err = e.call(a, gh.OpPRReview, "bad-line", map[string]any{"number": pr, "event": "comment", "body": "x", "comments": []map[string]any{{"path": "a.go", "line": 5000, "body": "off the diff"}}})
	refused(t, err, "github_unprocessable")
	_, err = e.call(a, gh.OpPRReview, "own", map[string]any{"number": own, "event": "approve"})
	refused(t, err, "own_pull_request")
	// An approval needs no body and reports the review it posted.
	if out := e.must(a, gh.OpPRReview, "approve", map[string]any{"number": pr, "event": "approve"}); out["state"] != "posted" || out["review_id"] == nil {
		t.Fatalf("approve: %v", out)
	}

	review := map[string]any{"number": pr, "event": "request_changes", "body": "The offset needs a constant.",
		"comments": []map[string]any{{"path": "header.go", "line": 12, "body": "Name this."}, {"path": "header.go", "line": 30, "side": "left", "body": "Why removed?"}}}
	e.fake.LoseNextResponse("/repos/"+ghRepo+"/pulls/"+itoa(pr)+"/reviews", 1)
	if out := e.must(a, gh.OpPRReview, "review", review); out["state"] != "pending" {
		t.Fatalf("lost review: %v", out)
	}
	if again := e.must(a, gh.OpPRReview, "review", review); again["state"] != "pending" {
		t.Fatalf("retry: %v", again)
	}
	e.finish(a, nil)
	e.clock.Add(31 * time.Second)
	if res := e.converge(); res.Recovered != 1 {
		t.Fatalf("recovery: %+v", res)
	}
	e.converge()
	reviews := e.fake.Reviews(pr)
	if len(reviews) != 2 || reviews[0].State != "APPROVED" || reviews[1].State != "CHANGES_REQUESTED" || gh.ParseAgent(reviews[1].Body).Work != string(w.ID) {
		t.Fatalf("reviews: %+v", reviews)
	}
	inline := e.fake.InlineComments(pr)
	if len(inline) != 2 {
		t.Fatalf("inline: %+v", inline)
	}
	for _, c := range inline {
		if a := gh.ParseAgent(c.Body); a == nil || a.Work != string(w.ID) {
			t.Fatalf("unmarked inline comment: %+v", c)
		}
	}
	if len(e.fake.Reviews(own)) != 0 {
		t.Fatalf("refused review posted")
	}
	posts := 0
	for _, x := range e.fake.Writes() {
		if x.Method == "POST" && strings.HasSuffix(x.Path, "/reviews") {
			posts++
		}
	}
	if posts != 4 { // the bad line, the own PR, the approval and the lost review, each once
		t.Fatalf("%d review posts", posts)
	}

	e.sync()
	if q := e.queued(w.ID); len(q) != 0 {
		t.Fatalf("requester heard: %v", q)
	}
	if q := strings.Join(e.queued(owner.ID), " "); strings.Contains(q, gh.TypeCommentHuman) || !strings.Contains(q, gh.TypeCommentAgent) {
		t.Fatalf("owner queued: %v", q)
	}
}

// A binding whose connection is a second `github` connection writes as that
// connection's account: it can approve and request changes on a PR the
// builder bot opened, a lost review is still recovered once, and labels and
// the builder's own writes stay on the entry's connection. A binding that
// names no connection, the entry's, or one of another type writes as the
// entry's connection, as before.
func TestGitHubReviewerBindingWritesAsItsOwnConnection(t *testing.T) {
	e := newToolsEnv(t)
	reviewer := githubtest.User{Login: "open-conduit-reviewer[bot]", Type: "Bot"}
	e.fake.AddToken("tok-reviewer")
	e.fake.SetIdentity("tok-reviewer", reviewer)
	e.connMu.Lock()
	e.connections = map[string]string{"github-reviewer": "tok-reviewer"}
	e.connMu.Unlock()

	n, owner := e.claim("Header wobbles", "", "bug")
	builder := githubtest.User{Login: "open-conduit[bot]", Type: "Bot"}
	pr := e.fake.OpenPull("Fix the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", builder)
	e.sync()

	// The default is unchanged: these bindings write as the builder.
	for _, conn := range []string{"", "github", "slack"} {
		e.mu.Lock()
		e.connection = conn
		e.mu.Unlock()
		d := e.request("thread-default-" + conn)
		da := e.start(d.ID)
		_, err := e.call(da, gh.OpPRReview, "before", map[string]any{"number": pr, "event": "approve"})
		refused(t, err, "own_pull_request")
		e.finish(da, nil)
	}

	e.mu.Lock()
	e.connection = "github-reviewer"
	e.mu.Unlock()
	w := e.request("thread-review")
	a := e.start(w.ID)
	before := len(e.fake.Writes())
	if out := e.must(a, gh.OpPRReview, "approve", map[string]any{"number": pr, "event": "approve", "body": "Looks right."}); out["state"] != "posted" {
		t.Fatalf("approve: %v", out)
	}
	if out := e.must(a, gh.OpPRComment, "note", map[string]any{"number": pr, "body": "One more thing."}); out["state"] != "posted" {
		t.Fatalf("comment: %v", out)
	}
	e.fake.LoseNextResponse("/repos/"+ghRepo+"/pulls/"+itoa(pr)+"/reviews", 1)
	changes := map[string]any{"number": pr, "event": "request_changes", "body": "Name the offset.", "comments": []map[string]any{{"path": "header.go", "line": 12, "body": "Here."}}}
	if out := e.must(a, gh.OpPRReview, "changes", changes); out["state"] != "pending" {
		t.Fatalf("lost review: %v", out)
	}
	e.finish(a, nil)
	e.clock.Add(31 * time.Second)
	if res := e.converge(); res.Recovered != 1 {
		t.Fatalf("recovery: %+v", res)
	}

	reviews := e.fake.Reviews(pr)
	if len(reviews) != 2 || reviews[0].State != "APPROVED" || reviews[1].State != "CHANGES_REQUESTED" {
		t.Fatalf("reviews: %+v", reviews)
	}
	for _, r := range reviews {
		if r.User != reviewer || gh.ParseAgent(r.Body).Work != string(w.ID) {
			t.Fatalf("review not the reviewer's: %+v", r)
		}
	}
	for _, x := range e.fake.Writes()[before:] {
		review := strings.HasSuffix(x.Path, "/reviews") || strings.HasSuffix(x.Path, "/issues/"+itoa(pr)+"/comments")
		if x.Method == "POST" && review && x.Token != "tok-reviewer" {
			t.Fatalf("reviewer write as %s: %s", x.Token, x.Path)
		}
	}
	labels := 0
	for _, x := range e.fake.Writes() {
		if strings.Contains(x.Path, "/labels") {
			labels++
			if x.Token != "tok" {
				t.Fatalf("label write as %s", x.Token)
			}
		}
	}
	if labels == 0 {
		t.Fatal("no label writes")
	}
	e.sync()
	if q := e.queued(w.ID); len(q) != 0 {
		t.Fatalf("reviewer heard its own posts: %v", q)
	}
	if q := strings.Join(e.queued(owner.ID), " "); strings.Contains(q, gh.TypeCommentHuman) || !strings.Contains(q, gh.TypeCommentAgent) {
		t.Fatalf("owner queued: %v", q)
	}
}

// An agent resolves a review thread by naming any inline comment in it,
// never its GraphQL node: as the binding's own connection, once (a resolved
// thread is left alone), across pages of threads. A conversation comment, a
// connection without Pull requests write and a missing field are refused.
func TestGitHubPRResolveResolvesTheCommentsThread(t *testing.T) {
	e := newToolsEnv(t)
	reviewer := githubtest.User{Login: "open-conduit-reviewer[bot]", Type: "Bot"}
	e.fake.AddToken("tok-reviewer")
	e.fake.SetIdentity("tok-reviewer", reviewer)
	e.connMu.Lock()
	e.connections = map[string]string{"github-reviewer": "tok-reviewer"}
	e.connMu.Unlock()
	e.mu.Lock()
	e.connection = "github-reviewer"
	e.mu.Unlock()

	n, _ := e.claim("Header wobbles", "", "bug")
	pr := e.fake.OpenPull("Fix the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", githubtest.User{Login: "open-conduit[bot]", Type: "Bot"})
	first := e.fake.AddReviewComment(pr, reviewer, "Name the offset.", "header.go", 12)
	point := e.fake.AddReviewComment(pr, reviewer, "Why removed?", "header.go", 30)
	other := e.fake.AddReviewComment(pr, ghAlice, "Is this tested?", "header.go", 40)
	talk := e.fake.AddComment(pr, ghAlice, "A conversation comment.")
	e.fake.SetThreadPage(1)
	e.sync()
	w := e.request("thread-resolve")
	a := e.start(w.ID)

	_, err := e.call(a, gh.OpPRResolve, "", map[string]any{"number": pr})
	refused(t, err, "missing_field")
	_, err = e.call(a, gh.OpPRResolve, "", map[string]any{"number": pr, "comment_id": talk})
	refused(t, err, "no_thread")

	// A reply in the second thread names it as well as its first comment.
	reply := e.must(a, gh.OpPRReply, "reply", map[string]any{"number": pr, "comment_id": point, "body": "Restored in abc1234."})
	if reply["state"] != "posted" {
		t.Fatalf("reply: %v", reply)
	}
	var replyID int64
	for _, c := range e.fake.InlineComments(pr) {
		if c.ReplyTo == point {
			replyID = c.ID
		}
	}
	before := len(e.fake.Writes())
	if out := e.must(a, gh.OpPRResolve, "resolve", map[string]any{"number": pr, "comment_id": strconv.FormatInt(replyID, 10)}); out["state"] != "resolved" || out["note"] != nil {
		t.Fatalf("resolve: %v", out)
	}
	if by := e.fake.ThreadResolvedBy(point); by != reviewer.Login {
		t.Fatalf("resolved by %q", by)
	}
	if e.fake.ThreadResolvedBy(first) != "" || e.fake.ThreadResolvedBy(other) != "" {
		t.Fatal("another thread was resolved")
	}
	if out := e.must(a, gh.OpPRResolve, "again", map[string]any{"number": pr, "comment_id": point}); out["state"] != "resolved" || out["note"] == nil {
		t.Fatalf("again: %v", out)
	}
	mutations := 0
	for _, x := range e.fake.Writes()[before:] {
		if x.Token != "tok-reviewer" {
			t.Fatalf("resolve call as %s: %s", x.Token, x.Path)
		}
		if strings.Contains(string(x.Body), "resolveReviewThread") {
			mutations++
		}
	}
	if mutations != 1 {
		t.Fatalf("%d resolve mutations", mutations)
	}

	// Refused, the agent hears what GitHub said and what resolving needs,
	// and where GitHub names the missing permission, that permission
	// rather than a guess.
	e.fake.RefuseThreadResolution()
	_, err = e.call(a, gh.OpPRResolve, "refused", map[string]any{"number": pr, "comment_id": other})
	refusedSaying(t, err, "github_forbidden", "Resource not accessible by integration", "needs Pull requests write and Contents write")
	e.fake.SetAcceptedPermissions("contents=write")
	_, err = e.call(a, gh.OpPRResolve, "refused-named", map[string]any{"number": pr, "comment_id": other})
	refusedSaying(t, err, "github_forbidden", "GitHub says it needs Contents write")
	if msg := err.Error(); strings.Contains(msg, "Pull requests write") {
		t.Fatalf("the refusal still guesses: %s", msg)
	}
	if e.fake.ThreadResolvedBy(other) != "" {
		t.Fatal("a refused thread was resolved")
	}
}

// An agent edits the title, description and draft state of the PR it
// opened, and only that PR: another PR, a closed one and a connection
// without Pull requests write are refused, a repeated edit changes nothing,
// and the edit isn't handed back to the Work as news.
func TestGitHubPREditChangesOnlyTheWorksOwnPR(t *testing.T) {
	e := newToolsEnv(t)
	n, w := e.claim("Header wobbles", "", "bug")
	a := e.start(w.ID)
	marker := "<!-- open-conduit:agent work=" + string(w.ID) + " -->"
	markers := func(body string) int { return strings.Count(body, "<!-- open-conduit:agent") }

	pr := e.must(a, gh.OpPRCreate, "pr", map[string]any{"title": "Fix the wobble", "body": "Not done yet: the mobile layout.", "draft": true})
	number := int(pr["number"].(float64))
	if body := e.fake.Issue(number).Body; !strings.HasPrefix(body, "Closes #"+itoa(n)+"\n\n") || !strings.Contains(body, marker) || markers(body) != 1 || strings.Contains(body, "intent=") {
		t.Fatalf("created PR body: %q", body)
	}

	_, err := e.call(a, gh.OpPREdit, "", map[string]any{"number": number})
	refused(t, err, "missing_field")
	_, err = e.call(a, gh.OpPREdit, "", map[string]any{"number": number, "title": " "})
	refused(t, err, "missing_field")

	// A new description keeps the issue link and the marker, once each,
	// even when the agent sends back a body it read with the marker in it.
	out := e.must(a, gh.OpPREdit, "body", map[string]any{"number": number, "title": "Steady the header", "body": "Steadies the header on desktop and mobile.\n\n" + marker})
	if out["state"] != "edited" || !strings.Contains(string(mustJSON(out["changed"])), "body") {
		t.Fatalf("edit: %v", out)
	}
	got := e.fake.Issue(number)
	if got.Title != "Steady the header" || !strings.HasPrefix(got.Body, "Closes #"+itoa(n)+"\n\nSteadies the header on desktop and mobile.") || markers(got.Body) != 1 || !strings.Contains(got.Body, marker) {
		t.Fatalf("edited PR: %q %q", got.Title, got.Body)
	}

	// A rewrite that only refers to the issue keeps it closing on merge.
	e.must(a, gh.OpPREdit, "refs", map[string]any{"number": number, "body": "Refs #" + itoa(n) + "\n\nSteadies the header on desktop and mobile."})
	if body := e.fake.Issue(number).Body; !strings.HasPrefix(body, "Closes #"+itoa(n)+"\n\nSteadies the header") {
		t.Fatalf("a rewrite dropped the closing link: %q", body)
	}

	// Ready for review, through GraphQL; applying it again changes nothing.
	before := len(e.fake.Writes())
	if out := e.must(a, gh.OpPREdit, "ready", map[string]any{"number": number, "draft": false}); out["state"] != "edited" || e.fake.Pull(number).Draft {
		t.Fatalf("ready: %v, draft %v", out, e.fake.Pull(number).Draft)
	}
	mutations := 0
	for _, x := range e.fake.Writes()[before:] {
		if strings.Contains(string(x.Body), "markPullRequestReadyForReview") {
			mutations++
		}
	}
	if mutations != 1 {
		t.Fatalf("%d ready mutations", mutations)
	}
	before = len(e.fake.Writes())
	again := e.must(a, gh.OpPREdit, "ready-again", map[string]any{"number": number, "draft": false, "title": "Steady the header", "body": "Refs #" + itoa(n) + "\n\nSteadies the header on desktop and mobile."})
	if again["state"] != "unchanged" || len(e.fake.Writes()) != before {
		t.Fatalf("repeated edit: %v, %d writes", again, len(e.fake.Writes())-before)
	}
	if out := e.must(a, gh.OpPREdit, "draft", map[string]any{"number": number, "draft": true}); out["state"] != "edited" || !e.fake.Pull(number).Draft {
		t.Fatalf("back to draft: %v", out)
	}

	// Its own edits aren't news for the Work.
	e.sync()
	for _, typ := range e.queued(w.ID) {
		if typ == gh.TypePullOpen {
			t.Fatal("the Work's own PR edit was queued as input")
		}
	}

	// Negative controls: a PR this Work didn't open, whether it carries no
	// marker or another Work's, is refused without a write.
	other := e.fake.OpenPull("Someone else's", "Refs #"+itoa(n)+"\n\nTheirs.", "feature/other", "o1", ghAlice)
	stolen := e.fake.OpenPull("Another Work's", "Theirs.\n\n<!-- open-conduit:agent work=other-work -->", "feature/stolen", "s1", ghAlice)
	// The marker is copyable: a PR that carries this Work's own marker but
	// isn't from its branch in this repository (a fork's, or another
	// branch's) is still refused.
	forked := e.fake.OpenPull("A fork's", "Copied.\n\n"+marker, "agent/issue-"+itoa(n), "f1", ghAlice)
	e.fake.SetHeadRepo(forked, "mallory/widgets")
	elsewhere := e.fake.OpenPull("Another branch's", "Copied.\n\n"+marker, "feature/copied", "c1", ghAlice)
	before = len(e.fake.Writes())
	for _, p := range []int{other, stolen, forked, elsewhere} {
		_, err = e.call(a, gh.OpPREdit, "", map[string]any{"number": p, "title": "Mine now"})
		refused(t, err, "not_own_pull_request")
	}
	if len(e.fake.Writes()) != before || e.fake.Issue(other).Title != "Someone else's" {
		t.Fatal("another PR was edited")
	}

	// A connection without Pull requests write, which GitHub names.
	e.fake.RefusePullEdits()
	e.fake.SetAcceptedPermissions("pull_requests=write")
	_, err = e.call(a, gh.OpPREdit, "", map[string]any{"number": number, "title": "Refused"})
	refusedSaying(t, err, "github_forbidden", "GitHub says it needs Pull requests write")
	_, err = e.call(a, gh.OpPREdit, "", map[string]any{"number": number, "draft": false})
	refused(t, err, "github_forbidden")
	if e.fake.Issue(number).Title != "Steady the header" || !e.fake.Pull(number).Draft {
		t.Fatal("a refused edit changed the PR")
	}

	// A closed PR.
	e.fake.CloseIssue(number, "")
	_, err = e.call(a, gh.OpPREdit, "", map[string]any{"number": number, "title": "Too late"})
	refused(t, err, "pull_request_closed")
	e.finish(a, nil)
}

// An agent stops a PR it opened closing its issue, and that holds through
// later edits until it says otherwise.
func TestGitHubPREditChangesWhetherThePRClosesItsIssue(t *testing.T) {
	e := newToolsEnv(t)
	n, w := e.claim("Header wobbles", "", "bug")
	a := e.start(w.ID)
	closes, refs := "Closes #"+itoa(n)+"\n\n", "Refs #"+itoa(n)+"\n\n"
	pr := e.must(a, gh.OpPRCreate, "pr", map[string]any{"title": "Fix the wobble", "body": "Steadies the header."})
	number := int(pr["number"].(float64))
	step := func(id string, in map[string]any, state, want string) {
		t.Helper()
		in["number"] = number
		if out := e.must(a, gh.OpPREdit, id, in); out["state"] != state {
			t.Fatalf("%s: %v", id, out)
		}
		body := e.fake.Issue(number).Body
		if !strings.HasPrefix(body, want) || strings.Contains(body, "Closes") != strings.HasPrefix(want, "Closes") || strings.Count(body, "<!-- open-conduit:agent") != 1 {
			t.Fatalf("%s: %q", id, body)
		}
	}
	if body := e.fake.Issue(number).Body; !strings.HasPrefix(body, closes) {
		t.Fatalf("created PR body: %q", body)
	}
	step("off", map[string]any{"closes_issue": false}, "edited", refs+"Steadies the header.")
	step("off-again", map[string]any{"closes_issue": false}, "unchanged", refs+"Steadies the header.")
	step("body", map[string]any{"body": "Only the desktop header."}, "edited", refs+"Only the desktop header.")
	step("stale-body", map[string]any{"body": closes + "Only the header."}, "edited", refs+"Only the header.")
	step("on", map[string]any{"closes_issue": true}, "edited", closes+"Only the header.")
	step("body-closing", map[string]any{"body": "Both headers."}, "edited", closes+"Both headers.")
	step("off-with-body", map[string]any{"closes_issue": false, "body": "One header."}, "edited", refs+"One header.")
	e.finish(a, nil)
}

// A work-issue execution granted what `init github` grants its agent
// binding (the author toolset, #480) finds github.pr.edit in its toolbelt
// and may edit and mark ready the PR it opened. Negative control: a binding
// that lists the toolset's operations by name as of an earlier version (as
// a config written before github.pr.edit joined does) neither lists it nor
// may call it, and the refusal is the host's, before the extension's own
// PR ownership check.
func TestGitHubWorkIssueBindingMayEditItsOwnPR(t *testing.T) {
	scope := gh.GitHubScope{Repo: ghRepo, Scope: ghScope, Connection: "github", Token: "env:GITHUB_TOKEN", Checkout: t.TempDir()}.ScopeConfig()
	initOps := scope["bindings"].([]any)[0].(map[string]any)["operations"].([]string)
	initAuth := scope["authorization"].(map[string]any)["operations"].([]string)
	var author extension.Toolset
	for _, ts := range gh.Toolsets() {
		if ts.Name == gh.ToolsetAuthor {
			author = ts
		}
	}
	doc := func(ops, auth []string) string {
		b, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{}, "connections": []any{},
			"scopes": []any{map[string]any{"id": ghScope, "name": ghRepo,
				"authorization": map[string]any{"connections": []string{}, "operations": auth, "read_scopes": []string{}},
				"bindings": []any{map[string]any{"name": "agent", "executor": "fixture", "requires": map[string]any{"toolbelt": "cli"},
					"operations": ops, "secret_names": []string{}, "config": map[string]any{}}},
				"routes":      []any{map[string]any{"name": "issues", "handler": "github", "binding": "agent", "active_policy": "queue", "config": map[string]any{}}},
				"secret_refs": map[string]any{}}}})
		return string(b)
	}
	listed := func(e *toolsEnv, a runtime.Attempt) []string {
		e.mu.Lock()
		token := e.tokens[a.Lease.ExecutionID]
		e.mu.Unlock()
		ops, err := e.belt.Described(context.Background(), token, a.Lease.ExecutionID)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, op := range ops {
			names = append(names, op.Name)
		}
		return names
	}

	e := newToolsEnvWith(t, doc(initOps, initAuth))
	_, w := e.claim("Header wobbles", "", "bug")
	a := e.start(w.ID)
	if names := listed(e, a); !slices.Contains(names, gh.OpPREdit) || !slices.Contains(names, gh.OpPRResolve) {
		t.Fatalf("the work-issue toolbelt lists %v, without github.pr.edit", names)
	}
	pr := e.must(a, gh.OpPRCreate, "pr", map[string]any{"title": "Fix the wobble", "body": "Not done yet.", "draft": true})
	number := int(pr["number"].(float64))
	if out := e.must(a, gh.OpPREdit, "body", map[string]any{"number": number, "body": "Steadies the header."}); out["state"] != "edited" {
		t.Fatalf("edit: %v", out)
	}
	if out := e.must(a, gh.OpPREdit, "ready", map[string]any{"number": number, "draft": false}); out["state"] != "edited" || e.fake.Pull(number).Draft {
		t.Fatalf("ready: %v", out)
	}
	e.finish(a, nil)

	// The pre-#394 grant: the author toolset's version 2, by name.
	e = newToolsEnvWith(t, doc(author.At(2), append([]string{extension.Emit}, author.At(2)...)))
	_, w = e.claim("Header wobbles", "", "bug")
	a = e.start(w.ID)
	if names := listed(e, a); slices.Contains(names, gh.OpPREdit) || !slices.Contains(names, gh.OpPRCreate) {
		t.Fatalf("the earlier grant lists %v", names)
	}
	pr = e.must(a, gh.OpPRCreate, "pr", map[string]any{"title": "Fix the wobble", "body": "Not done yet.", "draft": true})
	number = int(pr["number"].(float64))
	before := len(e.fake.Writes())
	if _, err := e.call(a, gh.OpPREdit, "", map[string]any{"number": number, "body": "Steadies the header."}); !errors.Is(err, extension.ErrUnauthorized) {
		t.Fatalf("an ungranted github.pr.edit: %v", err)
	}
	if len(e.fake.Writes()) != before {
		t.Fatal("a refused edit wrote to GitHub")
	}
	e.finish(a, nil)
}

// A reviewing agent waits for the next reply on a PR and, separately, the
// next push to it: each wakes it once, its own posts on the PR don't, and
// the wait survives a restart.
func TestGitHubWaitOnPRActivity(t *testing.T) {
	ghBob := githubtest.User{Login: "bob", Type: "User"}
	for _, tc := range []struct{ on, render string }{
		{"commented", "That has happened: someone replied on PR #"},
		{"pushed", "got a new push"},
	} {
		t.Run(tc.on, func(t *testing.T) {
			e := newToolsEnv(t)
			n, w := e.claim("Review", "", "bug")
			pr := e.fake.OpenPull("Feature", "", "feature", "s70", ghBob)
			e.fake.AddComment(pr, ghBob, "An earlier comment.")
			e.sync()
			a := e.start(w.ID)
			// The agent reviews the PR, then waits.
			e.must(a, gh.OpPRComment, "c1", map[string]any{"number": pr, "body": "Please rename this."})
			cond := "pr:" + itoa(pr) + ":" + tc.on
			out, err := e.call(a, gh.OpWait, "w1", map[string]any{"conditions": []string{cond}, "reason": "Waiting for the author."})
			if err != nil || out.Wait == nil {
				t.Fatalf("wait: %v", err)
			}
			if mine := e.agentComments(n); len(mine) != 1 || !strings.Contains(mine[0].Body, "<!-- waitFor: "+cond+" -->") {
				t.Fatalf("reason comment: %+v", mine)
			}
			e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("done")}})
			e.sync()
			if got := e.work(w.ID); got.State != domain.WorkWaiting {
				t.Fatalf("woke on earlier activity or its own post: %v", got.State)
			}
			e.reopen()
			e.compose()
			// The other kind of activity does not wake it.
			if tc.on == "commented" {
				e.fake.PushPull(pr, "s71")
			} else {
				e.fake.AddComment(pr, ghBob, "Done, I think.")
			}
			e.sync()
			if got := e.work(w.ID); got.State != domain.WorkWaiting {
				t.Fatalf("woke on the wrong activity: %v", got.State)
			}
			if tc.on == "commented" {
				e.fake.AddReviewComment(pr, ghBob, "Renamed.", "main.go", 3)
			} else {
				e.fake.PushPull(pr, "s72")
			}
			e.sync()
			if got := e.work(w.ID); got.State != domain.WorkReady {
				t.Fatalf("%s did not wake: %v", tc.on, got.State)
			}
			var wake domain.Event
			e.read(func(tx storage.Tx) error {
				waits, err := tx.ListWaits(w.ID)
				for _, wt := range waits {
					if wt.ID == out.Wait.ID {
						a, er := tx.Event(wt.WakeEventID)
						wake = a.Event
						return er
					}
				}
				return err
			})
			if text, ok := gh.RenderEvent(wake, nil); !ok || !strings.Contains(text, tc.render) {
				t.Fatalf("wake turn reads:\n%s", text)
			}
		})
	}
}

// A Slack-started Work (no GitHub issue) reviewing a PR waits for the next
// reply, then for the next push: each wakes it once, its own posts don't,
// the reason goes on no issue or PR, and the wait survives a restart.
func TestGitHubWaitOnPRActivityWithoutAnIssue(t *testing.T) {
	ghBob := githubtest.User{Login: "bob", Type: "User"}
	e := newToolsEnv(t)
	n, _ := e.claim("Header wobbles", "", "bug")
	pr := e.fake.OpenPull("Fix the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghBob)
	e.sync()
	w := e.request("thread-2")
	wakeText := func(wait *domain.Wait) string {
		var wake domain.Event
		e.read(func(tx storage.Tx) error {
			got, err := tx.Wait(wait.ID)
			if err != nil {
				return err
			}
			a, err := tx.Event(got.WakeEventID)
			wake = a.Event
			return err
		})
		text, _ := gh.RenderEvent(wake, nil)
		return text
	}
	before := len(e.fake.Comments(n)) + len(e.fake.Comments(pr))

	a := e.start(w.ID)
	e.must(a, gh.OpPRComment, "c1", map[string]any{"number": pr, "body": "Please explain the offset."})
	out, err := e.call(a, gh.OpWait, "w1", map[string]any{"conditions": []string{"pr:" + itoa(pr) + ":commented"}, "reason": "Waiting for the author's answer."})
	if err != nil || out.Wait == nil {
		t.Fatalf("wait: %v", err)
	}
	var res map[string]any
	_ = json.Unmarshal(out.Output.Data, &res)
	if res["waiting_for"] != "a reply or review on PR #"+itoa(pr) || res["comment"] != nil {
		t.Fatalf("wait output: %v", res)
	}
	e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("done")}})
	e.sync()
	if got := e.work(w.ID); got.State != domain.WorkWaiting {
		t.Fatalf("woke on its own post: %v", got.State)
	}
	if after := len(e.fake.Comments(n)) + len(e.fake.Comments(pr)); after != before+1 {
		t.Fatalf("the reason was posted on GitHub: %d comments, want %d", after, before+1)
	}
	e.reopen()
	e.compose()
	e.fake.AddComment(pr, ghBob, "It centres the logo.")
	e.sync()
	if got := e.work(w.ID); got.State != domain.WorkReady {
		t.Fatalf("reply did not wake: %v", got.State)
	}
	if text := wakeText(out.Wait); !strings.Contains(text, "someone replied on PR #"+itoa(pr)) {
		t.Fatalf("wake reads:\n%s", text)
	}

	a = e.start(w.ID)
	out, err = e.call(a, gh.OpWait, "w2", map[string]any{"conditions": []string{"pr:" + itoa(pr) + ":pushed"}, "repo": ghRepo, "reason": "Waiting for the fix."})
	if err != nil || out.Wait == nil {
		t.Fatalf("second wait: %v", err)
	}
	e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("done")}})
	e.fake.AddComment(pr, ghBob, "Pushing shortly.")
	e.sync()
	if got := e.work(w.ID); got.State != domain.WorkWaiting {
		t.Fatalf("a comment woke a push wait: %v", got.State)
	}
	e.fake.PushPull(pr, "h2")
	e.sync()
	if got := e.work(w.ID); got.State != domain.WorkReady {
		t.Fatalf("push did not wake: %v", got.State)
	}
	if text := wakeText(out.Wait); !strings.Contains(text, "got a new push") {
		t.Fatalf("wake reads:\n%s", text)
	}

	// Work without an issue still can't wait on a repository its scope
	// doesn't register.
	a = e.start(w.ID)
	_, err = e.call(a, gh.OpWait, "w3", map[string]any{"conditions": []string{"pr:" + itoa(pr) + ":merged"}, "repo": "elsewhere/repo", "reason": "x"})
	refused(t, err, "unregistered_repo")
}

// pr:N:checks waits for the checks on the PR's head as the wait begins:
// a result already in is met, a re-run's earlier result never wakes it, a
// new push or a merge first wakes it with what happened, and a closed PR
// is refused.
func TestGitHubWaitOnPRChecks(t *testing.T) {
	ghBob := githubtest.User{Login: "bob", Type: "User"}
	// waitOn parks an agent on pr:N:checks and returns its wait.
	waitOn := func(t *testing.T, e *toolsEnv, pr int) (domain.Work, extension.ToolResult) {
		t.Helper()
		_, w := e.claim("Review", "", "bug")
		a := e.start(w.ID)
		out, err := e.call(a, gh.OpWait, "w1", map[string]any{"conditions": []string{"pr:" + itoa(pr) + ":checks"}, "reason": "Waiting for CI."})
		if err != nil || out.Wait == nil {
			t.Fatalf("wait: %v", err)
		}
		e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("done")}})
		e.sync()
		if got := e.work(w.ID); got.State != domain.WorkWaiting {
			t.Fatalf("woke at once: %v", got.State)
		}
		e.read(func(tx storage.Tx) error {
			wt, err := tx.Wait(out.Wait.ID)
			if err != nil || wt.Description != "checks on PR #"+itoa(pr) {
				t.Fatalf("wait description %q %v", wt.Description, err)
			}
			return nil
		})
		return w, out
	}
	woke := func(t *testing.T, e *toolsEnv, w domain.Work, out extension.ToolResult, says string) {
		t.Helper()
		if got := e.work(w.ID); got.State != domain.WorkReady {
			t.Fatalf("did not wake: %v", got.State)
		}
		var wake domain.Event
		e.read(func(tx storage.Tx) error {
			wt, err := tx.Wait(out.Wait.ID)
			if err != nil {
				return err
			}
			a, err := tx.Event(wt.WakeEventID)
			wake = a.Event
			return err
		})
		if text, ok := gh.RenderEvent(wake, nil); !ok || !strings.Contains(text, says) {
			t.Fatalf("wake turn reads:\n%s", text)
		}
	}

	t.Run("an earlier result", func(t *testing.T) {
		e := newToolsEnv(t)
		pr := e.fake.OpenPull("Feature", "", "feature", "c1", ghBob)
		e.fake.SetCheck("c1", "test", "completed", "failure")
		e.sync()
		_, w := e.claim("Review", "", "bug")
		a := e.start(w.ID)
		_, err := e.call(a, gh.OpWait, "", map[string]any{"conditions": []string{"pr:" + itoa(pr) + ":checks"}, "reason": "x"})
		refused(t, err, "already_met")
	})
	t.Run("a re-run", func(t *testing.T) {
		e := newToolsEnv(t)
		pr := e.fake.OpenPull("Feature", "", "feature", "c1", ghBob)
		e.fake.SetCheck("c1", "test", "completed", "failure")
		e.sync()
		e.fake.RerunCheck("c1", "test")
		e.sync()
		w, out := waitOn(t, e, pr)
		e.reopen()
		e.compose()
		e.sync()
		if got := e.work(w.ID); got.State != domain.WorkWaiting {
			t.Fatalf("the earlier run's failure woke it: %v", got.State)
		}
		e.fake.SetCheck("c1", "test", "completed", "success")
		e.sync()
		woke(t, e, w, out, "checks on PR #"+itoa(pr)+" finished: passed")
	})
	// The checks finish after the wait has read them as pending, while it
	// posts its reason (#1355). GitHub's later reads of the same result are
	// the same Event, so nothing would bring it again.
	t.Run("a result that lands while the wait is set up", func(t *testing.T) {
		e := newToolsEnv(t)
		pr := e.fake.OpenPull("Feature", "", "feature", "c1", ghBob)
		e.fake.SetCheck("c1", "test", "in_progress", "")
		e.sync()
		_, w := e.claim("Review", "", "bug")
		a := e.start(w.ID)
		landed := 0
		serve := e.fake.Config.Handler
		e.fake.Config.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments") && landed == 0 {
				landed++
				e.fake.SetCheck("c1", "test", "completed", "success")
				for range 200 { // a whole scan, as reconcile does
					res, err := e.ingress.Reconcile(context.Background(), ghSource)
					if err != nil {
						t.Errorf("scan while the wait is set up: %v", err)
					}
					if err != nil || res.Complete {
						break
					}
				}
			}
			serve.ServeHTTP(rw, r)
		})
		out, err := e.call(a, gh.OpWait, "w1", map[string]any{"conditions": []string{"pr:" + itoa(pr) + ":checks"}, "reason": "Waiting for CI."})
		if err != nil || out.Wait == nil {
			t.Fatalf("wait: %v", err)
		}
		if landed != 1 || e.countType(gh.TypeChecksPassed) != 1 {
			t.Fatalf("the result didn't land while the wait was set up: %d posts, %d results", landed, e.countType(gh.TypeChecksPassed))
		}
		e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("done")}})
		e.sync()
		e.sync()
		woke(t, e, w, out, "checks on PR #"+itoa(pr)+" finished: passed")
		if n := e.countType(gh.TypeChecksPassed); n != 1 {
			t.Fatalf("the result was recorded %d times", n)
		}
	})
	t.Run("progress", func(t *testing.T) {
		e := newToolsEnv(t)
		pr := e.fake.OpenPull("Feature", "", "feature", "c1", ghBob)
		e.fake.SetCheck("c1", "lint", "in_progress", "")
		e.fake.SetCheck("c1", "test", "in_progress", "")
		e.sync()
		w, out := waitOn(t, e, pr)
		progress := func() string {
			var p string
			e.read(func(tx storage.Tx) error {
				wt, err := tx.Wait(out.Wait.ID)
				p = wt.Progress
				return err
			})
			return p
		}
		e.fake.SetCheck("c1", "lint", "completed", "failure")
		e.sync()
		if got := e.work(w.ID); got.State != domain.WorkWaiting {
			t.Fatalf("one of two checks woke it: %v", got.State)
		}
		if got := progress(); got != "1 of 2 checks finished, 1 failed" {
			t.Fatalf("progress %q", got)
		}
		// The result wakes it; the progress stays as the last pending
		// observation left it.
		e.fake.SetCheck("c1", "test", "completed", "success")
		e.sync()
		woke(t, e, w, out, "checks on PR #"+itoa(pr)+" finished: failed")
		if got := progress(); got != "1 of 2 checks finished, 1 failed" {
			t.Fatalf("progress after waking %q", got)
		}
	})
	t.Run("a push", func(t *testing.T) {
		e := newToolsEnv(t)
		pr := e.fake.OpenPull("Feature", "", "feature", "c1", ghBob)
		e.fake.SetCheck("c1", "test", "in_progress", "")
		e.sync()
		w, out := waitOn(t, e, pr)
		e.fake.PushPull(pr, "c2")
		e.sync()
		woke(t, e, w, out, "got a new push before its checks finished")
	})
	t.Run("a merge", func(t *testing.T) {
		e := newToolsEnv(t)
		pr := e.fake.OpenPull("Feature", "", "feature", "c1", ghBob)
		e.fake.SetCheck("c1", "test", "in_progress", "")
		e.sync()
		w, out := waitOn(t, e, pr)
		e.fake.MergePull(pr)
		e.sync()
		woke(t, e, w, out, "was merged before its checks finished")
	})
	t.Run("a closed PR", func(t *testing.T) {
		e := newToolsEnv(t)
		pr := e.fake.OpenPull("Feature", "", "feature", "c1", ghBob)
		e.fake.CloseIssue(pr, "")
		e.sync()
		_, w := e.claim("Review", "", "bug")
		a := e.start(w.ID)
		_, err := e.call(a, gh.OpWait, "", map[string]any{"conditions": []string{"pr:" + itoa(pr) + ":checks"}, "reason": "x"})
		refused(t, err, "invalid_condition")
	})
}

// gatedBelt holds the first call it serves until release closes, so a
// test can move the attempt's lease while the hold executor decides.
type gatedBelt struct {
	gh.ToolbeltClient
	entered chan struct{}
	release chan struct{}
	once    *sync.Once
}

func (g gatedBelt) ToolbeltCall(ctx context.Context, c client.ToolCall) (client.ToolResult, error) {
	first := false
	g.once.Do(func() { first = true })
	if first {
		close(g.entered)
		<-g.release
	}
	return g.ToolbeltClient.ToolbeltCall(ctx, c)
}

// A held issue's attempt whose lease lapses while the hold executor
// decides (a stalled host missing its renewals) is recovered under a new
// epoch and still parks the issue: the executor re-acknowledges its state
// under the adopting lease and decides under the new credential, whether
// its old one was refused before the recovery or during it.
func TestGitHubHeldIssueSurvivesALostLease(t *testing.T) {
	for _, recoverFirst := range []bool{false, true} {
		t.Run("recovered_while_deciding="+strconv.FormatBool(recoverFirst), func(t *testing.T) {
			e := newToolsEnv(t)
			at := e.clock.Now().Add(2 * time.Hour).UTC().Format("2006-01-02T15:04Z")
			_, w := e.heldClaim("Match day", "Report on the match.\n\n<!-- runAt: "+at+" -->")
			dial := e.hold.Dial
			gate := gatedBelt{entered: make(chan struct{}), release: make(chan struct{}), once: &sync.Once{}}
			gated := false
			e.hold.Dial = func(endpoint, token string) (gh.ToolbeltClient, error) {
				c, err := dial(endpoint, token)
				if err != nil || gated {
					return c, err
				}
				gated = true
				gate.ToolbeltClient = c
				return gate, nil
			}
			a := e.start(w.ID)
			<-gate.entered
			// The lease is lost under the deciding attempt, as a stalled
			// host's lapses.
			if err := e.store.Transact(context.Background(), storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error { return tx.Release(a.Lease) }); err != nil {
				t.Fatal(err)
			}
			var recovered runtime.Attempt
			var err error
			if recoverFirst {
				if recovered, err = e.scheduler.Recover(context.Background(), a.Lease.ExecutionID); err != nil {
					t.Fatalf("recover while deciding: %v", err)
				}
				close(gate.release)
			} else {
				close(gate.release)
				if _, err = a.Handle.Wait(context.Background()); err == nil {
					t.Fatal("the lapsed lease's credential was not refused")
				}
				if recovered, err = e.scheduler.Recover(context.Background(), a.Lease.ExecutionID); err != nil {
					t.Fatalf("recover after the refusal: %v", err)
				}
			}
			if recovered.Lease.Epoch <= a.Lease.Epoch {
				t.Fatalf("recovered at epoch %d, was %d", recovered.Lease.Epoch, a.Lease.Epoch)
			}
			e.finish(recovered, nil)
			if got := e.work(w.ID); got.State != domain.WorkWaiting {
				t.Fatalf("held Work after recovery: %v", got.State)
			}
		})
	}
}

// A PR condition can name a project that tracks no issues (one that reviews
// or merges PRs), as a work_active refusal does for the PR's own Work in
// such a project (#627): it resolves to that project's entry for the
// waiting Work's repository, else its only entry. With several entries and
// none for that repository, which PR it means is unknown, so it is refused.
func TestGitHubPRConditionNamesAProjectWithoutATracker(t *testing.T) {
	e := newToolsEnv(t)
	ops := githubtest.New("octo/ops", "tok")
	t.Cleanup(ops.Close)
	opsPR := ops.OpenPull("Deploy", "", "deploy", "d1", ghAlice)
	// PR numbers the ops repository doesn't have, so a condition resolved
	// there instead of in the waiter's repository is refused not_found.
	e.fake.OpenPull("Tidy", "", "tidy", "t1", ghAlice)
	pr := e.fake.OpenPull("Fix the header", "", "fix", "h1", ghAlice)
	if pr == opsPR {
		t.Fatalf("PR #%d is in both repositories", pr)
	}
	source := func(scope, repo string, fake *githubtest.Server) gh.Source {
		t.Helper()
		s, err := gh.ParseExtension([]byte(`{"namespace":"github/`+scope+`/`+repo+`","scope":"`+scope+`","repo":"`+repo+`","track_issues":false,"track_pull_requests":true}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		cfg, _ := gh.ParseConnection([]byte(`{"api_url":"` + fake.URL + `"}`))
		c, _ := gh.NewClient(cfg, func(context.Context, string) (string, error) { return "tok", nil }, gh.ClientOptions{Now: e.clock.Now})
		return gh.Source{Settings: s, Client: c, Projector: e.projector}
	}
	for _, id := range []domain.ID{"review", "solo", "pair"} {
		e.putScope(id, `{"namespace":"github/`+string(id)+`/x","scope":"`+string(id)+`","repo":"octo/x","track_issues":false}`)
	}
	e.mu.Lock()
	e.aliasOK = true
	e.extra = []gh.Source{
		source("review", "octo/ops", ops), source("review", ghRepo, e.fake), // the waiter's repository, among others
		source("solo", "octo/ops", ops),                                      // its only one
		source("pair", "octo/ops", ops), source("pair", "octo/gadgets", ops), // several, none the waiter's
	}
	e.mu.Unlock()
	wait := func(cond string) error {
		_, w := e.claim("Needs "+cond, "", "bug")
		a := e.start(w.ID)
		defer e.finish(a, nil)
		_, err := e.call(a, gh.OpWait, "", map[string]any{"conditions": []string{cond}, "reason": "after the review"})
		return err
	}
	if err := wait("pr:review/" + itoa(pr) + ":review"); err != nil {
		t.Fatalf("the waiter's repository in a project without a tracker: %v", err)
	}
	if err := wait("pr:solo/" + itoa(opsPR) + ":done"); err != nil {
		t.Fatalf("the only repository of a project without a tracker: %v", err)
	}
	refusedSaying(t, wait("pr:pair/"+itoa(opsPR)+":done"), "no_project", "has no GitHub repository registered")
}

// In a dry run, github.issue.release says what it would remove and leaves
// the issue on the backlog, so a later real run doesn't claim it.
func TestGitHubIssueReleaseDryRun(t *testing.T) {
	e := newToolsEnv(t)
	e.mu.Lock()
	e.settings.Projection.DryRun = true
	e.mu.Unlock()
	n := e.fake.OpenIssue("Wobble on rotate", "Someday.", ghAlice, "backlog")
	e.sync()
	a := e.start(e.request("triage-dry").ID)
	before := len(e.fake.Writes())
	out := e.must(a, gh.OpIssueRelease, "", map[string]any{"number": n})
	if out["state"] != "dry_run" || !strings.Contains(fmt.Sprint(out["note"]), "would remove backlog from #"+itoa(n)) {
		t.Fatalf("dry-run release: %v", out)
	}
	if !equal(e.fake.Labels(n), "backlog") || len(e.fake.Writes()) != before {
		t.Fatalf("a dry run wrote: %v %v", e.fake.Labels(n), e.fake.Writes()[before:])
	}
}

// A marker counts in the issue's body, and in a comment by someone
// admit.authors admits (a private member by their permission) or by this
// connection; in anyone else's comment it changes nothing.
func TestGitHubHoldMarkersCountByAuthor(t *testing.T) {
	e := newToolsEnv(t)
	e.fake.SetCollaborator("priya", "write")
	later := e.clock.Now().Add(2 * time.Hour).UTC().Format("2006-01-02T15:04Z")
	for _, c := range []struct {
		name, login, association string
		counts                   bool
	}{
		{"an owner", "alice", "OWNER", true},
		{"a member GitHub calls a contributor", "priya", "CONTRIBUTOR", true},
		{"this connection", "open-conduit[bot]", "NONE", true},
		{"a stranger", "mallory", "NONE", false},
		{"a past contributor", "mallory", "CONTRIBUTOR", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			n, w := e.heldClaim("Later: "+c.name, "<!-- runAt: "+later+" -->")
			id := e.fake.AddComment(n, githubtest.User{Login: c.login, Type: "User"}, "<!-- waitFor: cancel -->")
			e.fake.SetCommentAssociation(id, c.association)
			if why := e.runHold(w.ID); (why != "") != c.counts {
				t.Fatalf("released %q, want the marker to count: %v", why, c.counts)
			}
		})
	}
}

// hostPending is input no attempt has read, as the host serves it
// (inproc.Host.Pending, state.pending).
func hostPending(store storage.Store, now func() time.Time) func(context.Context, domain.ID) ([]inproc.PendingInput, error) {
	return func(ctx context.Context, work domain.ID) (out []inproc.PendingInput, err error) {
		err = store.Transact(ctx, storage.Guard{Now: now()}, func(tx storage.Tx) error {
			unread, err := runtime.UnreadInputsInTx(tx, work)
			for _, q := range unread {
				out = append(out, inproc.PendingInput{EventID: q.EventID, Sequence: q.Sequence, Type: q.Type, Binding: q.Binding, Unrouted: q.Unrouted})
			}
			return err
		})
		return out, err
	}
}

// hostRetry is what follows a Work's failed attempt, as the host serves it
// (inproc.Host.Retry, state.retry).
func hostRetry(store storage.Store, now func() time.Time) func(context.Context, domain.ID) (inproc.RetryStatus, bool, error) {
	return func(ctx context.Context, work domain.ID) (out inproc.RetryStatus, failed bool, err error) {
		err = storage.View(ctx, store, now(), func(tx storage.Tx) error {
			var st runtime.RetryState
			st, failed, err = runtime.RetryStateInTx(tx, work)
			out = inproc.RetryStatus{Execution: st.FailedExecutionID, Failures: st.FailureCount, Blocked: st.Blocked, Exhausted: st.Exhausted, EligibleAt: st.EligibleAt}
			return err
		})
		return out, failed, err
	}
}

// hostHold is what keeps a Work from starting, as the host serves it
// (inproc.Host.Hold, state.hold).
func hostHold(store storage.Store, now func() time.Time) func(context.Context, domain.ID) (inproc.HoldStatus, bool, error) {
	return func(ctx context.Context, work domain.ID) (out inproc.HoldStatus, held bool, err error) {
		err = storage.View(ctx, store, now(), func(tx storage.Tx) error {
			var h runtime.Hold
			h, held, err = runtime.HoldInTx(tx, work)
			out = inproc.HoldStatus{Kind: h.Kind, Reason: h.Reason, At: h.At}
			if b := h.Person; b != nil {
				out.ReasonCode, out.Detail = extension.ReasonPersonBudget, b.Limit
				if b.ResetsAt != nil {
					out.ResetsAt = *b.ResetsAt
				}
			}
			return err
		})
		return out, held, err
	}
}

// What an agent posts in a dry run isn't kept for later: once the dry run is
// over, no pass posts what its caller was told wasn't posted.
func TestGitHubDryRunPostsNothingLater(t *testing.T) {
	e := newToolsEnv(t)
	n, w := e.claim("Dry", "", "bug")
	a := e.start(w.ID)
	dry := func(on bool) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.settings.Projection.DryRun = on
		var err error
		if e.projector, err = gh.NewProjector(gh.ProjectorOptions{Store: e.store, Client: e.client, Settings: e.settings, Now: e.clock.Now, Scope: ghScope}); err != nil {
			t.Fatal(err)
		}
	}
	dry(true)
	for op, in := range map[string]map[string]any{gh.OpIssueComment: {"body": "Started."}, gh.OpIssueCreate: {"title": "Follow-up", "body": "Later."}} {
		if out := e.must(a, op, op, in); out["state"] != "dry_run" {
			t.Fatalf("%s: %v", op, out)
		}
	}
	dry(false)
	e.clock.Add(time.Hour)
	e.converge()
	if mine := e.agentComments(n); len(mine) != 0 {
		t.Errorf("posted once the dry run was over: %+v", mine)
	}
	if issues := e.fake.Issues(); len(issues) != 1 {
		t.Errorf("%d issues once the dry run was over, want the one there was", len(issues))
	}
}
