package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	githubext "github.com/open-conduit/open-conduit/extensions/github/pkg"
	shellext "github.com/open-conduit/open-conduit/extensions/shell/pkg"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	slackext "github.com/open-conduit/open-conduit/extensions/slack/pkg"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/examples/notes"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// 07-03 round trips through the subprocess boundary with the first-party
// workloads themselves (Slack, shell), and the surfaces 07-03 adapted
// (webhook.handle, provider.*, telemetry.export, work.annotate, setup.*,
// validate) through the example package.

// TestExternalSlackRoundTrip runs the first-party Slack extension as a
// subprocess: a Socket Mode envelope is delivered through ingress.deliver
// and acknowledged only after durable acceptance, the remote route starts a
// conversation, the slack.reply tool binds the Work through state reads and
// posts through the projector (KV over sdk.Store), and the projection task
// runs over the protocol.
func TestExternalSlackRoundTrip(t *testing.T) {
	const team, channel = "T0TEAM", "C0SUPPORT"
	fake := slacktest.New(team, "xoxb-test")
	t.Cleanup(fake.Close)
	fake.AddAppToken("xapp-test")
	fake.SetClock(time.Now().UTC().Truncate(time.Second).Add(-time.Minute))
	fake.Join(channel, "UBOB")
	fake.SetUserName("UALICE", "Alice Example")

	e := newExtEnv(t)
	entry := json.RawMessage(`{"namespace":"slack/` + team + `","scope":"support","team":"` + team + `","channels":["` + channel + `"],"bot_user_id":"UBOT","claim_from":"all"}`)
	meta, _ := json.Marshal(map[string]any{"enabled": true, "extensions": []map[string]any{{"name": "helpdesk", "type": "slack", "connection": "slack", "config": entry, "secret_names": []string{}}}})
	if err := e.store.Transact(context.Background(), storage.Guard{Now: time.Now()}, func(tx storage.Tx) error {
		return tx.PutScope(domain.Scope{ID: "support", Name: "support", Bindings: []domain.Binding{{Name: "agent", Executor: "fixture"}},
			Routes: []domain.Route{{Name: "threads", Handler: "slack", Binding: "agent", ActivePolicy: "queue"}},
			Config: domain.Payload{Schema: "core.config.scope.v1", Data: meta}}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	ingress, err := runtime.NewIngress(e.store, time.Now, runtime.IngressOptions{})
	if err != nil {
		t.Fatal(err)
	}
	deps := e.deps()
	deps.Now = time.Now
	deps.Scopes = func() []domain.ID { return []domain.ID{"support"} }
	deps.Secrets = func(_ context.Context, scope domain.ID, connection string, names []string) (map[string]string, error) {
		values := map[string]string{sl.SecretBotToken: "xoxb-test", sl.SecretAppToken: "xapp-test"}
		out := map[string]string{}
		for _, n := range names {
			if scope != "support" || connection != "slack" || values[n] == "" {
				return nil, extension.ErrUnauthorized
			}
			out[n] = values[n]
		}
		return out, nil
	}
	deps.Deliver = func(ctx context.Context, name string, d extension.Delivery) ([]domain.AcceptedEvent, []bool, error) {
		return ingress.Deliver(ctx, name, d)
	}
	o := e.options(slackext.Name)
	o.Configure = func() protocol.ConfigureParams {
		return protocol.ConfigureParams{Generation: "1", Entries: []protocol.ConfigEntry{{ScopeID: "support", Type: "slack", Name: "helpdesk", Config: entry,
			Connection: &protocol.ConnectionEntry{ID: "slack", Type: "slack", Config: json.RawMessage(`{"api_url":"` + fake.URL + `"}`), Secrets: []string{sl.SecretAppToken, sl.SecretBotToken}}}}}
	}
	r := e.load(e.install(slackext.Manifest(), daemonBinary(t)), deps, o)
	srcs := r.Process().Configured().Sources
	if len(srcs) != 1 || srcs[0].Name != "slack/support/helpdesk" || srcs[0].Source.Namespace != "slack/"+team {
		t.Fatalf("configure registered %+v", srcs)
	}
	if err := ingress.Register(context.Background(), srcs[0].Name, srcs[0].Source.Extension(), r.Ingress(srcs[0]), 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	// The extension opens its socket from its paced sockets task, which
	// the daemon's loop runs; this harness runs it by hand.
	if err := r.Task(context.Background(), "slack-sockets"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "socket connected", func() bool { return fake.SocketsOpen() == 1 })

	root := fake.Post(channel, "UALICE", "the export is broken")
	envelope := fake.SocketSend(fake.MessageEvent(channel, root))
	waitFor(t, "envelope acknowledged after acceptance", func() bool { return fake.Acked(envelope) })
	var accepted domain.AcceptedEvent
	if err := e.store.Transact(context.Background(), storage.Guard{Now: time.Now()}, func(tx storage.Tx) error {
		events, err := tx.Events(0, 0)
		for _, a := range events {
			if a.Event.Type == sl.TypeMessageHuman {
				accepted = a
			}
		}
		return err
	}); err != nil || accepted.Event.ID == "" {
		t.Fatalf("socket delivery not accepted: %v", err)
	}

	router, err := runtime.NewRouter(e.store, time.Now, runtime.RouterOptions{Generation: "1", Handlers: map[string]extension.RouteHandler{"slack": r.RouteHandler("slack")}, Bindings: map[string]runtime.RouteBinding{"fixture": {}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := router.Route(context.Background(), accepted.Event.ID); err != nil {
		t.Fatal(err)
	}
	var work domain.Work
	if err := e.store.Transact(context.Background(), storage.Guard{Now: time.Now()}, func(tx storage.Tx) error {
		works, err := tx.ListWorks()
		for _, w := range works {
			if w.Kind == sl.WorkKind {
				work = w
			}
		}
		return err
	}); err != nil || work.ID == "" {
		t.Fatalf("the remote route started no conversation: %v", err)
	}
	if work.Display == nil || work.Display.Requester != "Alice Example" {
		t.Fatalf("the Work doesn't say who asked by name: %+v", work.Display)
	}

	// The package offers trace samples through route.samples, written as of
	// the host's clock rather than its own.
	hostNow := time.Date(2031, 3, 4, 5, 6, 7, 0, time.UTC)
	var scope domain.Scope
	if err := e.store.Transact(context.Background(), storage.Guard{Now: time.Now()}, func(tx storage.Tx) error {
		var err error
		scope, err = tx.Scope("support")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	sampler, ok := r.RouteHandler("slack").(extension.RouteSampler)
	if !ok {
		t.Fatal("a handler declared with samples is not a sampler")
	}
	samples := sampler.Samples(context.Background(), extension.SampleInput{Scope: scope, Route: scope.Routes[0], Now: hostNow})
	if len(samples) == 0 || samples[0].Event.Type != sl.TypeMessageHuman {
		t.Fatalf("samples through the subprocess: %+v", samples)
	}
	var mention sl.MessagePayload
	if err := json.Unmarshal(samples[0].Event.Data.Data, &mention); err != nil || mention.TS != sl.TS(hostNow) {
		t.Fatalf("the sample is not written by the host's clock: %+v %v", mention, err)
	}
	if listed, err := router.Samples(context.Background(), "support"); err != nil || len(listed) != len(samples) || listed[0].Handler != "slack" {
		t.Fatalf("router samples: %+v %v", listed, err)
	}

	var reply extension.Operation
	for _, op := range r.Registration().Operations {
		if op.Name == sl.OpReply {
			reply = op
		}
	}
	// The reply's binding is read from the calling attempt's stored
	// Execution, as the host's toolbelt always has one.
	if err := e.store.Transact(context.Background(), storage.Guard{Now: time.Now()}, func(tx storage.Tx) error {
		return tx.PutExecution(domain.Execution{ID: "exec-1", WorkID: work.ID, ExecutorBinding: "agent", Attempt: 1, State: domain.ExecutionPending, TriggerID: accepted.Event.ID}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	ctx := extension.WithCallRequestID(context.Background(), "reply-1")
	out, err := reply.Handler(ctx, extension.Authority{ScopeID: "support", WorkID: work.ID, ExecutionID: "exec-1"}, domain.Payload{Schema: "slack.tool.v1", Data: json.RawMessage(`{"text":"looking into it"}`)})
	if err != nil || !strings.Contains(string(out.Data), `"posted"`) {
		t.Fatalf("slack.reply through the subprocess: %s %v", out.Data, err)
	}
	replies := fake.AgentReplies(channel, root)
	if len(replies) != 1 || replies[0].Text != "looking into it" {
		t.Fatalf("agent replies in the fake: %+v", replies)
	}
	// A retried call (same request ID) never posts twice.
	if _, err := reply.Handler(ctx, extension.Authority{ScopeID: "support", WorkID: work.ID, ExecutionID: "exec-1"}, domain.Payload{Schema: "slack.tool.v1", Data: json.RawMessage(`{"text":"looking into it"}`)}); err != nil {
		t.Fatal(err)
	}
	if n := len(fake.AgentReplies(channel, root)); n != 1 {
		t.Fatalf("retried reply posted %d times", n)
	}
	// Another scope's Work is refused (state reads are scoped).
	if _, err := reply.Handler(ctx, extension.Authority{ScopeID: "other-scope", WorkID: work.ID, ExecutionID: "exec-1"}, domain.Payload{Data: json.RawMessage(`{"text":"x"}`)}); !errors.Is(err, extension.ErrUnauthorized) {
		t.Fatalf("foreign authority: %v", err)
	}
	if err := r.Task(context.Background(), slackext.ProjectTask); err != nil {
		t.Fatalf("projection task: %v", err)
	}
	if res, err := r.Check(context.Background(), "slack", false, protocol.CheckConfig{}); err != nil || !res.OK || !strings.Contains(strings.Join(res.Items, "\n"), "receiver socket") {
		t.Fatalf("check: %+v %v", res, err)
	}
	if text, ok := r.Render(context.Background(), accepted.Event); !ok || !strings.Contains(text, "the export is broken") {
		t.Fatalf("render: %q %v", text, ok)
	}
	foreign := accepted.Event
	foreign.ID, foreign.Data.Schema = "foreign", "slack.message.v9"
	said, err := r.DescribeEvents(context.Background(), work, []domain.Event{accepted.Event, foreign})
	if d := said[accepted.Event.ID]; err != nil || len(said) != 1 || d.Speaker != extension.SpeakerPerson || !strings.Contains(d.Text, "the export is broken") || len(d.Links) != 1 {
		t.Fatalf("descriptions: %+v %v", said, err)
	}
	if n := r.Service().Refused(); n != 0 {
		t.Fatalf("%d unauthorized host calls", n)
	}
}

// TestExternalShellAdoptionAndArtifacts runs the first-party shell executor
// as a subprocess: its process group outlives a crash of the extension, the
// host re-adopts the run through executor.recover, and the combined log is
// written to the host's artifact store through artifact.*.
func TestExternalShellAdoptionAndArtifacts(t *testing.T) {
	e := newExtEnv(t)
	arts, err := artifacts.Open(filepath.Join(t.TempDir(), "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = arts.Close() })
	deps := e.deps()
	deps.Artifacts = arts
	f := e.install(shellext.Manifest(), daemonBinary(t))
	r := e.load(f, deps, e.options(shellext.Name))
	x, ok := r.Executor(shellext.Name)
	if !ok {
		t.Fatal("shell executor not declared")
	}
	gate := filepath.Join(t.TempDir(), "go")
	cfg, _ := json.Marshal(map[string]string{"command": "while [ ! -e '" + gate + "' ]; do [ -d '" + filepath.Dir(gate) + "' ] || exit 1; sleep 0.02; done; printf adopted"})
	var mu sync.Mutex
	var persisted []domain.Payload
	req := extension.RunRequest{Work: domain.Work{ID: "work", ScopeID: extensionScope}, Execution: domain.Execution{ID: "shell-exec", WorkID: "work", Attempt: 1, Lease: domain.Lease{Epoch: 1}},
		Context: extension.ExecutionContext{Config: domain.Payload{Schema: "shell.config.v1", Data: cfg}},
		PersistRecovery: func(p domain.Payload) error {
			mu.Lock()
			persisted = append(persisted, p)
			mu.Unlock()
			return nil
		}}
	h, err := x.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	crash(t, r)
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := h.Wait(ctx)
	if err != nil {
		t.Fatalf("wait across the extension crash: %v", err)
	}
	if res.Outcome.Kind != domain.OutcomeCompleted || len(res.Artifacts) == 0 {
		t.Fatalf("result: %+v", res)
	}
	mu.Lock()
	n := len(persisted)
	same := n >= 2 && bytes.Equal(persisted[0].Data, persisted[n-1].Data)
	mu.Unlock()
	if !same {
		t.Fatalf("re-adoption must re-acknowledge the same recovery metadata: %d persisted", n)
	}
	rc, err := arts.Open(context.Background(), res.Artifacts[0])
	if err != nil {
		t.Fatal(err)
	}
	log, _ := io.ReadAll(rc)
	rc.Close()
	if !strings.Contains(string(log), "adopted") {
		t.Fatalf("log artifact: %q", log)
	}
	if err := x.(extension.ForgetExecutor).Forget(context.Background(), "shell-exec"); err != nil {
		t.Fatalf("forget: %v", err)
	}
	// The executor's binding config is validated by the package.
	if err := x.(interface {
		ValidateConfig(json.RawMessage, []string) error
	}).ValidateConfig(json.RawMessage(`{"command":"a","argv":["b"]}`), nil); err == nil {
		t.Fatal("invalid shell config accepted")
	}
}

type setupHostFake struct {
	printed []string
	answer  string
}

func (h *setupHostFake) Printf(format string, args ...any) { h.printed = append(h.printed, format) }
func (h *setupHostFake) Prompt(string, extension.Prompt) (string, error) {
	return h.answer, nil
}
func (h *setupHostFake) Choose(string, []string) (int, error)                 { return 0, extension.ErrSetupNoInput }
func (h *setupHostFake) OpenURL(string) error                                 { return nil }
func (h *setupHostFake) StoreSecret(name, _ string) (string, error)           { return "keyring:" + name, nil }
func (h *setupHostFake) LookPath(string) (string, bool)                       { return "", false }
func (h *setupHostFake) Run(context.Context, string, string, ...string) error { return nil }
func (h *setupHostFake) Config() []byte                                       { return nil }
func (h *setupHostFake) Cwd() string                                          { return "/work" }
func (h *setupHostFake) StateDir() string                                     { return "/state" }
func (h *setupHostFake) DryRun() bool                                         { return false }

// TestExternalSurfacesRoundTrip exercises the surfaces 07-03 adapted
// through the example package's process.
func TestExternalSurfacesRoundTrip(t *testing.T) {
	notesPath, _ := extensionBinaries(t)
	e := newExtEnv(t)
	var delivered []extension.Delivery
	var mu sync.Mutex
	deps := e.deps()
	deps.Deliver = func(_ context.Context, name string, d extension.Delivery) ([]domain.AcceptedEvent, []bool, error) {
		if name != notes.Name+"/"+string(extensionScope) {
			return nil, nil, errors.New("wrong source")
		}
		mu.Lock()
		delivered = append(delivered, d)
		mu.Unlock()
		return []domain.AcceptedEvent{{Event: domain.Event{ID: "accepted"}}}, []bool{true}, nil
	}
	o := e.options(notes.Name)
	r := e.load(e.install(notes.Manifest(notes.Options{Release: 2}), notesPath), deps, o)
	ctx := context.Background()

	t.Run("validate", func(t *testing.T) {
		v := r.Validator(protocol.ValidateExtension, "notes")
		if err := v(json.RawMessage(`{}`), nil); !errors.Is(err, extproc.ErrInvalidConfig) {
			t.Fatalf("an entry without a service file: %v", err)
		}
		if err := v(json.RawMessage(`{"service":"/x.json"}`), nil); err != nil {
			t.Fatalf("a valid entry: %v", err)
		}
	})
	t.Run("webhook", func(t *testing.T) {
		paths := r.Process().Configured().WebhookPaths
		if len(paths) != 1 || paths[0] != "/notes/"+string(extensionScope) {
			t.Fatalf("webhook paths %v", paths)
		}
		h := r.Webhook(paths[0], nil)
		body, _ := json.Marshal(map[string]any{"note": notes.Note{ID: "c", Rev: "r1", Text: "pushed", At: extensionNoteTime}})
		for _, c := range []struct {
			token string
			want  int
		}{{"wrong", http.StatusUnauthorized}, {notes.WebhookToken, http.StatusAccepted}} {
			req := httptest.NewRequest(http.MethodPost, paths[0], bytes.NewReader(body))
			req.Header.Set("X-Notes-Token", c.token)
			req.Header.Set("X-Notes-Delivery", "hook-1")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != c.want {
				t.Fatalf("token %q: status %d, want %d (%s)", c.token, w.Code, c.want, w.Body)
			}
		}
		// The example declares no webhook_max_bytes, so the host reads at
		// most protocol.DefaultWebhookBodyBytes: a 2 MiB body, and the
		// 5 MiB delivery the GitHub package takes
		// (TestDaemonGitHubLargeDelivery), are refused before they reach
		// the package.
		if got := r.WebhookBodyLimit(); got != protocol.DefaultWebhookBodyBytes {
			t.Fatalf("default limit %d", got)
		}
		gh := githubtest.New("octo/widgets", "tok")
		defer gh.Close()
		large := paddedDelivery(t, gh.IssuesHook("opened", gh.OpenIssue("Large", "", githubtest.User{Login: "alice", Type: "User"})), 5<<20)
		var refusals []int64
		// The host is told the registered path only: the rest may be a token.
		limited := r.Webhook(paths[0]+"/token", func(mount string, limit, _ int64) {
			if mount != paths[0] {
				t.Errorf("a refusal names %q, want %q", mount, paths[0])
			}
			refusals = append(refusals, limit)
		})
		for _, big := range [][]byte{bytes.Repeat([]byte("x"), 2<<20), large} {
			req := httptest.NewRequest(http.MethodPost, paths[0], bytes.NewReader(big))
			req.Header.Set("X-Notes-Token", notes.WebhookToken)
			req.Header.Set("X-Notes-Delivery", "hook-big")
			w := httptest.NewRecorder()
			limited.ServeHTTP(w, req)
			if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), "at most 1048576 bytes") {
				t.Fatalf("%d-byte body: status %d (%s)", len(big), w.Code, w.Body)
			}
		}
		if len(refusals) != 2 || refusals[0] != protocol.DefaultWebhookBodyBytes {
			t.Fatalf("refusals %v", refusals)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(delivered) != 1 || delivered[0].ID != "hook-1" || !bytes.Equal(delivered[0].Body, body) {
			t.Fatalf("delivered %+v", delivered)
		}
	})
	t.Run("provider", func(t *testing.T) {
		p, ok := r.Provider(notes.Scratch)
		if !ok {
			t.Fatal("provider not declared")
		}
		owner := extension.ResourceOwner{ScopeID: extensionScope, WorkID: "work-1", ExecutionID: "exec-1"}
		var log bytes.Buffer
		res, err := p.Acquire(ctx, extension.ResourceAcquisition{Owner: owner, Request: extension.ResourceRequest{Mode: extension.ResourceWork, Log: &log}})
		if err != nil || res.Dir == "" || !strings.Contains(log.String(), "scratch") {
			t.Fatalf("acquire: %+v %v %q", res, err, log.String())
		}
		if _, err := os.Stat(res.Dir); err != nil {
			t.Fatal(err)
		}
		again, err := p.Acquire(ctx, extension.ResourceAcquisition{Owner: owner, Request: extension.ResourceRequest{Mode: extension.ResourceWork}})
		if err != nil || again.Ref != res.Ref || again.Dir != res.Dir {
			t.Fatalf("acquire is idempotent per owner: %+v %v", again, err)
		}
		if got, err := p.Lookup(ctx, owner, res.Ref); err != nil || got.Dir != res.Dir {
			t.Fatalf("lookup: %+v %v", got, err)
		}
		active, err := p.Reconcile(ctx, func(context.Context, extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
			return extension.ResourceOwnerStatus{Known: true}, nil
		})
		if err != nil || active.Active != 1 || active.Released != 0 {
			t.Fatalf("reconcile while running: %+v %v", active, err)
		}
		done, err := p.Reconcile(ctx, func(_ context.Context, o extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
			if o != owner {
				return extension.ResourceOwnerStatus{}, errors.New("wrong owner")
			}
			return extension.ResourceOwnerStatus{Known: true, WorkDone: true, ExecutionDone: true}, nil
		})
		if err != nil || done.Released != 1 {
			t.Fatalf("reconcile after the owner finished: %+v %v", done, err)
		}
		if _, err := os.Stat(res.Dir); !os.IsNotExist(err) {
			t.Fatalf("released scratch directory still exists: %v", err)
		}
		// owner_status is answered only while a reconcile runs.
		host := pipeHost(t, r.Service())
		if err := host.Call(ctx, "provider.owner_status", protocol.OwnerStatusParams{Reconcile: "stale", Owner: protocol.FromOwner(owner)}, nil); !errors.Is(err, storage.ErrConflict) {
			t.Fatalf("owner_status outside a reconcile: %v", err)
		}
	})
	t.Run("sandbox", func(t *testing.T) {
		p, ok := r.Sandbox(notes.Jail)
		if !ok {
			t.Fatal("sandbox provider not declared")
		}
		owner := extension.ResourceOwner{ScopeID: extensionScope, WorkID: "work-1", ExecutionID: "exec-1"}
		policy := extension.SandboxPolicy{Config: domain.Payload{Schema: "core.config.sandbox.v1", Data: json.RawMessage(`{"hosts":["example.com"]}`)}}
		launch := extension.SandboxLaunch{Argv: []string{"true"}, Dir: t.TempDir()}
		plan, err := p.Plan(ctx, owner, policy, extension.SandboxNeeds{Hosts: []string{"example.com"}}, launch)
		if err != nil || len(plan.Argv) != 2 || plan.Argv[1] != "true" || plan.Signals != extension.SandboxTerm {
			t.Fatalf("plan: %+v %v", plan, err)
		}
		// A need outside the policy is a denial, a policy the provider
		// can't apply is unavailable, and both cross as themselves.
		if _, err := p.Plan(ctx, owner, policy, extension.SandboxNeeds{Hosts: []string{"other.example"}}, launch); !errors.Is(err, extension.ErrSandboxDenied) {
			t.Fatalf("a need outside the policy: %v", err)
		}
		bad := extension.SandboxPolicy{Config: domain.Payload{Schema: "core.config.sandbox.v1", Data: json.RawMessage(`{"paths":["/"]}`)}}
		if _, err := p.Plan(ctx, owner, bad, extension.SandboxNeeds{}, launch); !errors.Is(err, extension.ErrSandboxUnavailable) {
			t.Fatalf("an unusable policy: %v", err)
		}
		if err := p.Adopt(ctx, plan, 1, 0); err != nil {
			t.Fatalf("adopt its own plan: %v", err)
		}
		if err := p.Adopt(ctx, extension.SandboxPlan{Argv: []string{"true"}}, 1, 0); !errors.Is(err, extension.ErrSandboxUnavailable) {
			t.Fatalf("adopt a plan it never made: %v", err)
		}
		// Bound by the host, the plan carries the host's digest.
		var pinned extension.SandboxPlan
		runs := t.TempDir()
		bound := launch
		bound.RunDir = filepath.Join(runs, "exec-1")
		if err := os.MkdirAll(bound.RunDir, 0o700); err != nil {
			t.Fatal(err)
		}
		b := extension.BindSandbox(extension.SandboxBinding{Provider: p, Owner: owner, Config: policy.Config, RunRoot: runs, Records: t.TempDir(),
			Pin: func(sp extension.SandboxPlan) error { pinned = sp; return nil }})
		got, err := extension.WrapLaunch(ctx, b, extension.SandboxNeeds{Hosts: []string{"example.com"}}, bound)
		if err != nil || got.Digest == "" || pinned.Digest != got.Digest {
			t.Fatalf("bound plan: %+v %v (pinned %q)", got, err, pinned.Digest)
		}
	})
	t.Run("container", func(t *testing.T) {
		p, ok := r.Container(notes.Pod)
		if !ok {
			t.Fatal("container provider not declared")
		}
		if _, ok := p.(extension.ContainerForwarder); ok {
			t.Fatal("a provider not declared with forward is a forwarder")
		}
		owner := extension.ResourceOwner{ScopeID: extensionScope, WorkID: "work-1", ExecutionID: "exec-1"}
		image := "notes@sha256:" + strings.Repeat("0", 64)
		policy := extension.ContainerPolicy{Config: domain.Payload{Schema: extension.ContainerConfigSchema, Data: json.RawMessage(`{"image":"` + image + `"}`)}}
		plan, err := p.Plan(ctx, owner, policy, extension.SandboxNeeds{}, extension.SandboxLaunch{Argv: []string{"true"}})
		if err != nil || plan.Image != image || plan.Data.Schema == "" {
			t.Fatalf("plan: %+v %v", plan, err)
		}
		// A policy the provider can't apply is unavailable, and crosses
		// as itself.
		bad := extension.ContainerPolicy{Config: domain.Payload{Schema: extension.ContainerConfigSchema, Data: json.RawMessage(`{"image":"notes:latest"}`)}}
		if _, err := p.Plan(ctx, owner, bad, extension.SandboxNeeds{}, extension.SandboxLaunch{Argv: []string{"true"}}); !errors.Is(err, extension.ErrSandboxUnavailable) {
			t.Fatalf("an unusable policy: %v", err)
		}
		labels := map[string]string{extension.ContainerLabelHost: "h", extension.ContainerLabelExecution: "exec-1"}
		created, err := p.Create(ctx, plan, labels)
		if err != nil || created.Ref.ID == "" || created.Ref.Labels[extension.ContainerLabelExecution] != "exec-1" || len(created.Argv) == 0 {
			t.Fatalf("create: %+v %v", created, err)
		}
		if st, err := p.Inspect(ctx, created.Ref); err != nil || st.Gone || st.Image != image {
			t.Fatalf("inspect: %+v %v", st, err)
		}
		if err := p.Signal(ctx, created.Ref, "TERM"); err != nil {
			t.Fatal(err)
		}
		if err := p.Stop(ctx, created.Ref, 1500*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		if got, err := p.List(ctx, owner); err != nil || len(got) != 1 || got[0].Ref.ID != created.Ref.ID {
			t.Fatalf("list: %+v %v", got, err)
		}
		if got, err := p.List(ctx, extension.ResourceOwner{ExecutionID: "exec-2"}); err != nil || len(got) != 0 {
			t.Fatalf("another execution's list: %+v %v", got, err)
		}
		if err := p.Remove(ctx, created.Ref); err != nil {
			t.Fatal(err)
		}
		if st, err := p.Inspect(ctx, created.Ref); err != nil || !st.Gone {
			t.Fatalf("inspect after remove: %+v %v", st, err)
		}
	})
	t.Run("telemetry", func(t *testing.T) {
		x, ok := r.Exporter()
		if !ok {
			t.Fatal("exporter not declared")
		}
		if err := x.Export(ctx, []observability.Record{{Name: "execution.completed", At: time.Now(), Correlation: observability.Correlation{WorkID: "work-9", ScopeID: extensionScope, EventID: "e", TraceID: "t"}}}); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(o.StateDir, "telemetry.log"))
		if err != nil || !strings.Contains(string(raw), "execution.completed work-9") {
			t.Fatalf("exported records: %q %v", raw, err)
		}
	})
	t.Run("annotate", func(t *testing.T) {
		got := r.Annotate(ctx, domain.Work{ID: "work-a", ScopeID: extensionScope, CorrelationKeys: []domain.CorrelationKey{{Source: notes.Name, ExternalID: "a"}}})
		if len(got) != 1 || got[0].Name != "note" {
			t.Fatalf("annotations: %+v", got)
		}
		// A Work's display reaches an annotating extension only for Work
		// in the extension's scopes.
		shown := &domain.WorkDisplay{Title: "Note a"}
		got = r.Annotate(ctx, domain.Work{ID: "work-a", ScopeID: extensionScope, Display: shown, CorrelationKeys: []domain.CorrelationKey{{Source: notes.Name, ExternalID: "a"}}})
		if len(got) != 2 || got[1].Name != "shown" || got[1].Value != "Note a" {
			t.Fatalf("annotations in scope: %+v", got)
		}
		got = r.Annotate(ctx, domain.Work{ID: "work-b", ScopeID: "another-scope", Display: shown, CorrelationKeys: []domain.CorrelationKey{{Source: notes.Name, ExternalID: "a"}}})
		if len(got) != 1 || got[0].Name != "note" {
			t.Fatalf("another scope's display reached the extension: %+v", got)
		}
	})
	t.Run("run_environment", func(t *testing.T) {
		env, err := r.RunEnvironment(ctx, extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: extensionScope, WorkID: "work-e", ExecutionID: "work-e/1"}, Connection: "notes-service"})
		if err != nil || env["NOTES_WORK"] != "work-e" || env["NOTES_CONNECTION"] != "notes-service" {
			t.Fatalf("run environment: %v %v", env, err)
		}
		// A layer's files cross the protocol with the binding and the
		// directory they go in; with no directory they are dropped.
		layer, err := r.RunLayer(ctx, extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: extensionScope, WorkID: "work-e", ExecutionID: "work-e/1"}, Binding: "writer", FilesDir: "/run/files/notes"})
		if err != nil || layer.Env["NOTES_BINDING"] != "writer" || layer.Env["NOTES_CONFIG"] != "/run/files/notes/notes.conf" || layer.Files["notes.conf"] != "work = work-e\n" {
			t.Fatalf("run layer: %+v %v", layer, err)
		}
		if layer, err = r.RunLayer(ctx, extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: extensionScope, WorkID: "work-e", ExecutionID: "work-e/1"}}); err != nil || layer.Files != nil {
			t.Fatalf("run layer without a files dir: %+v %v", layer, err)
		}
	})
	t.Run("setup", func(t *testing.T) {
		s, ok := r.Setup()
		if !ok || s.SetupInfo().Type != notes.Name {
			t.Fatal("setup not declared")
		}
		host := &setupHostFake{answer: "service.json"}
		res, err := s.Setup(ctx, host, nil)
		if err != nil || !strings.Contains(string(res.Scope), "/work/service.json") || len(host.printed) == 0 {
			t.Fatalf("setup: %s %v %v", res.Scope, err, host.printed)
		}
		// setup.* callbacks quoting no running setup are refused.
		hc := pipeHost(t, r.Service())
		if err := hc.Call(ctx, "setup.print", protocol.SetupPrintParams{Run: "stale", Text: "x"}, nil); !errors.Is(err, storage.ErrConflict) {
			t.Fatalf("setup callback outside a run: %v", err)
		}
	})
	if n := r.Service().Refused(); n != 0 {
		t.Fatalf("%d unauthorized host calls", n)
	}
}

// TestSDKStoreOverProtocol: sdk.Store is storage.Store over the host: KV
// writes commit atomically with preconditions on what was read, core
// records are read-only, and state reads are scoped.
func TestSDKStoreOverProtocol(t *testing.T) {
	e := newExtEnv(t)
	svc, err := extproc.NewService(notes.Manifest(notes.Options{Release: 2}), e.deps())
	if err != nil {
		t.Fatal(err)
	}
	host := pipeHost(t, svc)
	store := sdk.NewStore(host)
	ctx := context.Background()
	g := storage.Guard{Now: time.Now()}
	if err := store.Transact(ctx, g, func(tx storage.Tx) error {
		if _, err := tx.Get(notes.IndexNS, "k"); !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		if err := tx.Put(notes.IndexNS, "k", []byte("1")); err != nil {
			return err
		}
		v, err := tx.Get(notes.IndexNS, "k") // read-your-writes
		if err != nil || string(v) != "1" {
			return errors.New("own write not visible")
		}
		return tx.Put(notes.IndexNS, "j", []byte("2"))
	}); err != nil {
		t.Fatal(err)
	}
	// A concurrent change to a key the transaction read applies nothing and
	// is a transient abort, which storage.Retry reruns.
	err = store.Transact(ctx, g, func(tx storage.Tx) error {
		if _, err := tx.Get(notes.IndexNS, "k"); err != nil {
			return err
		}
		if err := host.Commit(ctx, protocol.KVCommitParams{Puts: []protocol.KVPut{{Namespace: notes.IndexNS, Key: "k", Value: []byte("other")}}}); err != nil {
			return err
		}
		return tx.Put(notes.IndexNS, "j", []byte("3"))
	})
	if !errors.Is(err, storage.ErrTransient) {
		t.Fatalf("concurrent change: %v", err)
	}
	if v, _, _ := host.Get(ctx, notes.IndexNS, "j"); string(v) != "2" {
		t.Fatalf("a conflicting batch applied a write: %q", v)
	}
	if err := store.Transact(ctx, g, func(tx storage.Tx) error {
		rows, err := tx.List(notes.IndexNS, "")
		if err != nil || len(rows) != 2 {
			return errors.New("list")
		}
		if err := tx.PutWork(domain.Work{ID: "w"}, 0); !errors.Is(err, sdk.ErrReadOnly) {
			return errors.New("core write allowed")
		}
		if _, err := tx.Scope("other-scope"); !errors.Is(err, storage.ErrNotFound) {
			return errors.New("an unconfigured scope is visible")
		}
		scopes, err := tx.ListScopes()
		if err != nil || len(scopes) != 1 || scopes[0].ID != extensionScope {
			return errors.New("scoped list")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A foreign namespace is refused at commit.
	if err := store.Transact(ctx, g, func(tx storage.Tx) error { return tx.Put("slack.projection.x", "k", []byte("x")) }); !errors.Is(err, extension.ErrUnauthorized) {
		t.Fatalf("foreign namespace: %v", err)
	}
}

// TestSDKStoreEventsSkipOtherScopes: a package reads every event of its
// scopes through sdk.Store however many other scopes' events sit between
// them, because state.events filters by scope before it applies the limit
// and so returns a short page only at the end of the log (#251).
func TestSDKStoreEventsSkipOtherScopes(t *testing.T) {
	e := newExtEnv(t)
	ctx := context.Background()
	accept := func(scope domain.ID, id string) {
		t.Helper()
		if err := e.store.Transact(ctx, storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
			_, _, err := runtime.AcceptInTx(tx, scope, domain.Event{ID: domain.ID(id), Type: "other.thing", Source: "other", DeliveryID: id, OccurredAt: e.clock.Now(), ReceivedAt: e.clock.Now()})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	accept(extensionScope, "own-1")
	if err := e.store.Transact(ctx, storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
		for i := range 2500 { // more than two of the host's pages
			id := "foreign-" + strconv.Itoa(i)
			if _, _, err := runtime.AcceptInTx(tx, "other-scope", domain.Event{ID: domain.ID(id), Type: "other.thing", Source: "other", DeliveryID: id, OccurredAt: e.clock.Now(), ReceivedAt: e.clock.Now()}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	accept(extensionScope, "own-2")

	svc, err := extproc.NewService(notes.Manifest(notes.Options{Release: 2}), e.deps())
	if err != nil {
		t.Fatal(err)
	}
	host := pipeHost(t, svc)
	// One host page holds only the extension's events.
	page, err := host.Events(ctx, 0, 1)
	if err != nil || len(page) != 1 || page[0].Event.ID != "own-1" {
		t.Fatalf("first page: %+v %v", page, err)
	}
	page, err = host.Events(ctx, page[0].Sequence, 1)
	if err != nil || len(page) != 1 || page[0].Event.ID != "own-2" {
		t.Fatalf("page after the other scope's events: %+v %v", page, err)
	}
	if err := sdk.NewStore(host).Transact(ctx, storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
		all, err := tx.Events(0, 0)
		if err != nil {
			return err
		}
		var ids []string
		for _, a := range all {
			ids = append(ids, string(a.Event.ID))
		}
		if !reflect.DeepEqual(ids, []string{"own-1", "own-2"}) {
			t.Errorf("events through sdk.Store: %v", ids)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestWaitProgressOverProtocol: wait.progress is enabled by a wait
// operation, reaches the host as the extension's own manifest name, and the
// host's refusal of another's Wait crosses as unauthorized.
func TestWaitProgressOverProtocol(t *testing.T) {
	e := newExtEnv(t)
	type call struct {
		owner    string
		work     domain.ID
		progress string
	}
	var calls []call
	deps := e.deps()
	deps.WaitProgress = func(_ context.Context, owner string, work domain.ID, progress string) error {
		calls = append(calls, call{owner, work, progress})
		if work == "work/other" {
			return extension.ErrUnauthorized
		}
		return nil
	}
	ctx := context.Background()
	// Only an extension with a wait operation can own a Wait.
	plain, err := extproc.NewService(notes.Manifest(notes.Options{Release: 2}), deps)
	if err != nil {
		t.Fatal(err)
	}
	if err := pipeHost(t, plain).WaitProgress(ctx, "work/example", "1 of 2 example checks finished"); !errors.Is(err, extension.ErrUndeclared) {
		t.Fatalf("without a wait operation: %v", err)
	}
	m := notes.Manifest(notes.Options{Fixture: true})
	svc, err := extproc.NewService(m, deps)
	if err != nil {
		t.Fatal(err)
	}
	host := pipeHost(t, svc)
	if err := host.WaitProgress(ctx, "work/example", "1 of 2 example checks finished"); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitProgress(ctx, "work/other", "1 of 2 example checks finished"); !errors.Is(err, extension.ErrUnauthorized) {
		t.Fatalf("another's wait: %v", err)
	}
	want := []call{{m.Name, "work/example", "1 of 2 example checks finished"}, {m.Name, "work/other", "1 of 2 example checks finished"}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls %+v, want %+v", calls, want)
	}
}

// TestPermissionsOverProtocol runs the example package, which declares
// every permission, through the methods they gate: it records telemetry
// events and runs the host's probes from a task, and receives the host's
// telemetry events as a sink. A manifest without the permissions is refused
// each call, and the host checks what a permitted call asks.
func TestPermissionsOverProtocol(t *testing.T) {
	notesPath, _ := extensionBinaries(t)
	e := newExtEnv(t)
	type captured struct{ scope, name string }
	var mu sync.Mutex
	var captures []captured
	deps := e.deps()
	deps.Capture = func(_ context.Context, scope, name string, at time.Time, props map[string]any) error {
		mu.Lock()
		defer mu.Unlock()
		if at.IsZero() || props["release"] != 2.0 {
			return errors.New("an event without its time or properties")
		}
		captures = append(captures, captured{scope, name})
		return nil
	}
	deps.Probes = func() map[string]extension.SetupProbe {
		return map[string]extension.SetupProbe{
			notes.ProbeName: {Name: "echo", Summary: "says its argument back", Args: []extension.ProbeArg{{Name: "say", Required: true}},
				Run: func(_ context.Context, args map[string]string) (extension.ProbeResult, error) {
					return extension.ProbeResult{Command: "echo " + args["say"], Output: map[string]string{"said": args["say"]}}, nil
				}},
			"host.broken": {Name: "broken", Summary: "fails", Run: func(context.Context, map[string]string) (extension.ProbeResult, error) {
				return extension.ProbeResult{Command: "false"}, errors.New("gh is not signed in")
			}},
		}
	}
	var acts []extension.ActRequest
	var actors []string
	deps.Act = func(_ context.Context, owner string, r extension.ActRequest) (extension.ActResult, error) {
		mu.Lock()
		defer mu.Unlock()
		acts, actors = append(acts, r), append(actors, owner)
		return extension.ActResult{Added: true, Message: "answered"}, nil
	}
	deps.Actions = func(_ context.Context, owner string, scope, work domain.ID) ([]extension.ActionOffer, error) {
		if owner != notes.Name || work != "work/1" {
			return nil, errors.New("wrong request")
		}
		return []extension.ActionOffer{{Provider: "decisions", Action: extension.Action{ID: "answer", Label: "Approve", Prompt: "choose", Choices: []string{"approve", "refuse"}, Awaited: true}}}, nil
	}
	o := e.options(notes.Name)
	r := e.load(e.install(notes.Manifest(notes.Options{Release: 2}), notesPath), deps, o)
	ctx := context.Background()

	t.Run("capture_and_probes", func(t *testing.T) {
		if err := r.Task(ctx, notes.TelemetryTask); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		got := append([]captured(nil), captures...)
		mu.Unlock()
		if want := []captured{{string(extensionScope), notes.PassEvent}, {"", notes.PassEvent}}; !reflect.DeepEqual(got, want) {
			t.Fatalf("captured %+v, want %+v", got, want)
		}
		raw, err := os.ReadFile(filepath.Join(o.StateDir, "probes.json"))
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Probes []protocol.ProbeInfo    `json:"probes"`
			Result protocol.ProbeRunResult `json:"result"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Probes) != 2 || out.Probes[1].Name != notes.ProbeName || !out.Probes[1].Args[0].Required {
			t.Fatalf("probes %+v", out.Probes)
		}
		if out.Result.Command != "echo hello" || string(out.Result.Output) != `{"said":"hello"}` || out.Result.Error != "" {
			t.Fatalf("probe result %+v", out.Result)
		}
	})
	t.Run("sink", func(t *testing.T) {
		if !r.Sinks() {
			t.Fatal("the package declares telemetry.sink")
		}
		if err := r.Capture(ctx, "any-scope", "agent_turn", time.Now(), map[string]any{"outcome": "completed"}); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(o.StateDir, "sink.log"))
		if err != nil || string(raw) != "any-scope agent_turn\n" {
			t.Fatalf("sink log %q %v", raw, err)
		}
	})
	t.Run("act", func(t *testing.T) {
		host := pipeHost(t, r.Service())
		res, err := host.Act(ctx, extension.ActRequest{Scope: extensionScope, Work: "work/1", Action: "answer", Input: "approve", Caller: "U1", Key: "press/1"})
		if err != nil || !res.Added || res.Message != "answered" {
			t.Fatalf("act: %+v %v", res, err)
		}
		mu.Lock()
		defer mu.Unlock()
		offers, err := host.Actions(ctx, extensionScope, "work/1")
		if err != nil || len(offers) != 1 || offers[0].Provider != "decisions" || offers[0].ID != "answer" || len(offers[0].Choices) != 2 || !offers[0].Awaited {
			t.Fatalf("offers: %+v %v", offers, err)
		}
		if len(acts) != 1 || actors[0] != notes.Name || acts[0].Caller != "U1" || acts[0].Work != "work/1" || acts[0].Input != "approve" || acts[0].Key != "press/1" {
			t.Fatalf("acts %+v by %v", acts, actors)
		}
	})
	t.Run("checked", func(t *testing.T) {
		host := pipeHost(t, r.Service())
		if _, err := host.Actions(ctx, "other-scope", ""); !errors.Is(err, extension.ErrUnauthorized) {
			t.Fatalf("actions in a scope that does not use the package: %v", err)
		}
		if _, err := host.Act(ctx, extension.ActRequest{Scope: "other-scope", Action: "answer", Caller: "U1", Key: "k"}); !errors.Is(err, extension.ErrUnauthorized) {
			t.Fatalf("act in a scope that does not use the package: %v", err)
		}
		if err := host.Capture(ctx, "other-scope", notes.PassEvent, time.Time{}, nil); !errors.Is(err, extension.ErrUnauthorized) {
			t.Fatalf("capture for a scope that does not use the package: %v", err)
		}
		if err := host.Capture(ctx, "", notes.PassEvent, time.Time{}, map[string]any{"scope": "x"}); !errors.Is(err, extension.ErrInvalid) {
			t.Fatalf("a scope among the properties: %v", err)
		}
		if _, err := host.Probe(ctx, notes.ProbeName, nil); !errors.Is(err, extension.ErrInvalid) {
			t.Fatalf("a probe without its required argument: %v", err)
		}
		// The refusal says what the probe does take.
		if _, err := host.Probe(ctx, notes.ProbeName, map[string]string{"say": "x", "cmd": "rm"}); !errors.Is(err, extension.ErrInvalid) || !strings.Contains(err.Error(), "its arguments, each a string, are say (required)") {
			t.Fatalf("a probe with an undeclared argument: %v", err)
		}
		if _, err := host.Probe(ctx, "host.missing", nil); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("an unknown probe: %v", err)
		}
		res, err := host.Probe(ctx, "host.broken", nil)
		if err != nil || res.Error != "gh is not signed in" || res.Code != extension.ProbeFailed || res.Command != "false" {
			t.Fatalf("a failing probe answers its reason: %+v %v", res, err)
		}
	})
	t.Run("undeclared", func(t *testing.T) {
		m := notes.Manifest(notes.Options{Fixture: true})
		if len(m.Permissions) != 0 {
			t.Fatal("the fixture profile declares no permissions")
		}
		svc, err := extproc.NewService(m, deps)
		if err != nil {
			t.Fatal(err)
		}
		host := pipeHost(t, svc)
		if err := host.Capture(ctx, "", "fixture_event", time.Time{}, nil); !errors.Is(err, extension.ErrUndeclared) {
			t.Fatalf("capture without telemetry.capture: %v", err)
		}
		if _, err := host.Probes(ctx); !errors.Is(err, extension.ErrUndeclared) {
			t.Fatalf("probe.list without probes: %v", err)
		}
		if _, err := host.Act(ctx, extension.ActRequest{Scope: extensionScope, Action: "answer", Caller: "U1", Key: "k"}); !errors.Is(err, extension.ErrUndeclared) {
			t.Fatalf("action.submit without its permission: %v", err)
		}
		if _, err := host.Actions(ctx, extensionScope, ""); !errors.Is(err, extension.ErrUndeclared) {
			t.Fatalf("action.list without its permission: %v", err)
		}
		if _, err := host.Probe(ctx, notes.ProbeName, map[string]string{"say": "x"}); !errors.Is(err, extension.ErrUndeclared) {
			t.Fatalf("probe.run without probes: %v", err)
		}
		if _, err := host.ConfigBase(ctx); !errors.Is(err, extension.ErrUndeclared) {
			t.Fatalf("config.base without config.read: %v", err)
		}
		if _, err := host.ConfigEdit(ctx, "cfg_x", "add", "/scopes/-", json.RawMessage(`{}`)); !errors.Is(err, extension.ErrUndeclared) {
			t.Fatalf("config.edit without config.read: %v", err)
		}
		if _, err := host.ConfigValidate(ctx, "cfg_x"); !errors.Is(err, extension.ErrUndeclared) {
			t.Fatalf("config.validate without config.read: %v", err)
		}
		if _, err := host.ConfigTrace(ctx, "cfg_x", "notes-scope", ""); !errors.Is(err, extension.ErrUndeclared) {
			t.Fatalf("config.trace without config.read: %v", err)
		}
	})
}

// TestHostResolversOverProtocol: wait.target (a wait operation's),
// scope.authorize (any extension's) and event.render_owned (an executor's)
// reach the host for the extension's own scopes only, and each is refused
// to a manifest that doesn't enable it.
func TestHostResolversOverProtocol(t *testing.T) {
	e := newExtEnv(t)
	ctx := context.Background()
	deps := e.deps()
	deps.WaitTarget = func(_ context.Context, scope domain.ID, kind, name string) (domain.CorrelationKey, []string, bool) {
		if scope != extensionScope || kind != "job" || name != "nightly" {
			return domain.CorrelationKey{}, nil, false
		}
		return domain.CorrelationKey{Source: "schedule/notes-scope", ExternalID: "nightly"}, []string{"schedule.run.completed"}, true
	}
	var asked []string
	deps.Authorize = func(kind string, from, to domain.ID) error {
		asked = append(asked, kind+" "+string(from)+" "+string(to))
		if to == "private" {
			return errors.New("scope private is not in authorization.read_scopes")
		}
		return nil
	}
	deps.Render = func(_ context.Context, ev domain.Event) (string, bool) {
		return "rendered " + ev.Type, ev.Type == "acme.ping"
	}

	// A plain extension may authorize but neither resolve wait targets nor
	// render through the owner.
	plain, err := extproc.NewService(notes.Manifest(notes.Options{Release: 2}), deps)
	if err != nil {
		t.Fatal(err)
	}
	ph := pipeHost(t, plain)
	if _, _, _, err := ph.WaitTarget(ctx, extensionScope, "job", "nightly"); !errors.Is(err, extension.ErrUndeclared) {
		t.Fatalf("wait.target without a wait operation: %v", err)
	}
	if _, _, err := ph.RenderOwned(ctx, domain.Event{Type: "acme.ping"}); !errors.Is(err, extension.ErrUndeclared) {
		t.Fatalf("event.render_owned without an executor: %v", err)
	}
	if err := ph.Authorize(ctx, "read", extensionScope, "shared"); err != nil {
		t.Fatalf("an allowed read: %v", err)
	}
	if err := ph.Authorize(ctx, "read", extensionScope, "private"); err == nil || !strings.Contains(err.Error(), "authorization.read_scopes") {
		t.Fatalf("a refused read: %v", err)
	}
	if err := ph.Authorize(ctx, "read", "other-scope", "shared"); !errors.Is(err, extension.ErrUnauthorized) {
		t.Fatalf("asking for a scope not its own: %v", err)
	}
	if err := ph.Authorize(ctx, "admin", extensionScope, "shared"); err == nil {
		t.Fatal("an unknown kind was answered")
	}
	if want := []string{"read notes-scope shared", "read notes-scope private"}; !reflect.DeepEqual(asked, want) {
		t.Fatalf("asked %v, want %v", asked, want)
	}

	m := notes.Manifest(notes.Options{Fixture: true})
	m.Provides.Executors = append(m.Provides.Executors, protocol.ExecutorDecl{Name: m.Name + "-run", Capabilities: protocol.Capabilities{Toolbelt: "none"}})
	svc, err := extproc.NewService(m, deps)
	if err != nil {
		t.Fatal(err)
	}
	host := pipeHost(t, svc)
	key, types, ok, err := host.WaitTarget(ctx, extensionScope, "job", "nightly")
	if err != nil || !ok || key.ExternalID != "nightly" || !reflect.DeepEqual(types, []string{"schedule.run.completed"}) {
		t.Fatalf("wait.target: %+v %v %v %v", key, types, ok, err)
	}
	if _, _, ok, err := host.WaitTarget(ctx, extensionScope, "job", "missing"); err != nil || ok {
		t.Fatalf("an unknown target: %v %v", ok, err)
	}
	if _, _, _, err := host.WaitTarget(ctx, "other-scope", "job", "nightly"); !errors.Is(err, extension.ErrUnauthorized) {
		t.Fatalf("a target in a scope not its own: %v", err)
	}
	if text, ok, err := host.RenderOwned(ctx, domain.Event{Type: "acme.ping"}); err != nil || !ok || text != "rendered acme.ping" {
		t.Fatalf("event.render_owned: %q %v %v", text, ok, err)
	}
	if _, ok, err := host.RenderOwned(ctx, domain.Event{Type: "other.thing"}); err != nil || ok {
		t.Fatalf("an Event no extension renders: %v %v", ok, err)
	}
}

// TestPackageSetupProbes runs the GitHub package's setup probes through the
// subprocess boundary (#428): it declares them, the host runs one through
// probe.serve, and a refusal comes back as the probe's reason.
func TestPackageSetupProbes(t *testing.T) {
	useHostBinary(t)
	e := newExtEnv(t)
	m := githubext.Manifest()
	r := e.load(e.install(m, daemonBinary(t)), e.deps(), e.options(m.Name))
	probes := map[string]extension.SetupProbe{}
	for _, p := range r.Probes() {
		probes[p.Name] = p
	}
	if _, ok := probes["accounts"]; !ok {
		t.Fatalf("probes: %v", probes)
	}
	repos, ok := probes["repos"]
	if !ok || len(repos.Args) != 2 || !repos.Args[0].Required || !repos.Args[1].Connection {
		t.Fatalf("repos probe: %+v", repos)
	}
	if _, err := repos.Run(context.Background(), map[string]string{"owner": "not a login"}); err == nil || !strings.Contains(err.Error(), "owner is a GitHub login") {
		t.Fatalf("a refused probe: %v", err)
	}
}

// TestPackageProbeThroughAConnection runs the real GitHub package's repos
// probe the way a setup session does, from another package through
// probe.run. The host hands it only a connection the caller's scope grants,
// its secret reaches GitHub and nothing else, and the grant ends with the
// run. The negative control is a scope that doesn't grant the connection.
func TestPackageProbeThroughAConnection(t *testing.T) {
	useHostBinary(t)
	const canary = "ghp_probe_canary_value"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+canary {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`[{"full_name":"octo/widgets"},{"full_name":"other/thing"}]`))
	}))
	defer api.Close()
	cfg, _ := json.Marshal(map[string]string{"api_url": api.URL, "auth": "token"})
	e := newExtEnv(t)
	m := githubext.Manifest()
	deps := e.deps()
	deps.ProbeConnection = func(scope domain.ID, id string) (protocol.ConnectionEntry, bool) {
		if scope != "granted" || id != "gh" {
			return protocol.ConnectionEntry{}, false
		}
		return protocol.ConnectionEntry{ID: id, Type: "github", Config: cfg, Secrets: []string{"token"}}, true
	}
	var resolved atomic.Int32
	deps.ProbeSecrets = func(_ context.Context, scope domain.ID, id string, names []string) (map[string]string, error) {
		resolved.Add(1)
		if scope != "granted" || id != "gh" || !slices.Equal(names, []string{"token"}) {
			return nil, extension.ErrUnauthorized
		}
		return map[string]string{"token": canary}, nil
	}
	r := e.load(e.install(m, daemonBinary(t)), deps, e.options(m.Name))
	probes := map[string]extension.SetupProbe{}
	for _, p := range r.Probes() {
		probes["github."+p.Name] = p
	}
	callerManifest := protocol.Manifest{Name: "caller", Version: "1.0.0", Protocol: m.Protocol, Command: []string{"./caller"}, Permissions: []string{protocol.PermissionProbes}}
	caller, err := extproc.NewService(callerManifest, extproc.Deps{
		Now: time.Now, Scopes: func() []domain.ID { return []domain.ID{"granted", "ungranted"} },
		Probes: func() map[string]extension.SetupProbe { return probes }})
	if err != nil {
		t.Fatal(err)
	}
	run := func(scope string) protocol.ProbeRunResult {
		t.Helper()
		raw, _ := json.Marshal(protocol.ProbeRunParams{Name: "github.repos", ScopeID: scope, Args: map[string]string{"owner": "octo", "connection": "gh"}})
		out, err := caller.Handle(context.Background(), "probe.run", raw)
		if err != nil {
			t.Fatal(err)
		}
		return out.(protocol.ProbeRunResult)
	}
	got := run("granted")
	if got.Error != "" || string(got.Output) != `{"repos":["octo/widgets"]}` {
		t.Fatalf("through the connection: %+v", got)
	}
	if strings.Contains(string(got.Output)+got.Command+got.Error, canary) {
		t.Fatalf("the secret reached the probe's result: %+v", got)
	}
	before := resolved.Load()
	if refused := run("ungranted"); refused.Error == "" || len(refused.Output) != 0 {
		t.Fatalf("a scope without the connection: %+v", refused)
	}
	if resolved.Load() != before {
		t.Fatal("a refused run resolved a secret")
	}
	// A scope the caller isn't configured in is refused before any probe.
	raw, _ := json.Marshal(protocol.ProbeRunParams{Name: "github.repos", ScopeID: "elsewhere", Args: map[string]string{"owner": "octo", "connection": "gh"}})
	if _, err := caller.Handle(context.Background(), "probe.run", raw); err == nil {
		t.Fatal("a caller spoke for a scope it isn't in")
	}
	// The package's own resolver has no grant once the run has ended.
	stale, _ := json.Marshal(protocol.SecretResolveParams{ScopeID: "granted", Connection: "gh", ProbeGrant: "ended", Names: []string{"token"}})
	if _, err := r.Service().Handle(context.Background(), "secret.resolve", stale); err == nil {
		t.Fatal("secret.resolve honoured a grant no run holds")
	}
}

// countingStore counts the events the host reads from the store for an
// extension's state reads: what a read costs on the host's side.
type countingStore struct {
	storage.Store
	read *int
}

func (s countingStore) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return s.Store.Transact(ctx, g, func(tx storage.Tx) error { return fn(countingTx{tx, s.read}) })
}

type countingTx struct {
	storage.Tx
	read *int
}

func (t countingTx) Events(after uint64, limit int) ([]domain.AcceptedEvent, error) {
	out, err := t.Tx.Events(after, limit)
	*t.read += len(out)
	return out, err
}

func (t countingTx) ScopeEvents(scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	out, err := t.Tx.ScopeEvents(scopes, after, limit)
	*t.read += len(out)
	return out, err
}

func (t countingTx) TypeEvents(eventType string, scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	out, err := t.Tx.TypeEvents(eventType, scopes, after, limit)
	*t.read += len(out)
	return out, err
}

func (t countingTx) QueryEvents(q storage.EventQuery) ([]domain.AcceptedEvent, error) {
	out, err := t.Tx.QueryEvents(q)
	*t.read += len(out)
	return out, err
}

func (t countingTx) WorkEvents(work domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	out, err := t.Tx.WorkEvents(work, after, limit)
	*t.read += len(out)
	return out, err
}

// scanningWorkEvents is the negative control: a client answering one
// Work's events by scanning state.events, as sdk.Store did before
// state.work_events (#536).
type scanningWorkEvents struct{ storage.Tx }

func (t scanningWorkEvents) WorkEvents(work domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	all, err := t.Events(after, 0)
	out := []domain.AcceptedEvent{}
	for _, a := range all {
		if a.Event.WorkID == work || a.RoutedWorkID == work {
			out = append(out, a)
		}
	}
	return out, err
}

// TestSDKStoreWorkEventsFollowTheWork: sdk.Store reads one Work's events,
// named by it or routed to it, through state.work_events, which the host
// answers from the store's index within the extension's scopes (another
// scope's Work reads as empty). The host
// reads that Work's events and not the 2,500 others in the log; a client
// that scans state.events instead gets the same answer but fails the bound
// (#536).
func TestSDKStoreWorkEventsFollowTheWork(t *testing.T) {
	e := newExtEnv(t)
	ctx := context.Background()
	g := storage.Guard{Now: e.clock.Now()}
	accept := func(tx storage.Tx, scope domain.ID, id string, work domain.ID) error {
		_, _, err := runtime.AcceptInTx(tx, scope, domain.Event{ID: domain.ID(id), Type: "other.thing", Source: "other", DeliveryID: id, WorkID: work, OccurredAt: e.clock.Now(), ReceivedAt: e.clock.Now()})
		return err
	}
	if err := e.store.Transact(ctx, g, func(tx storage.Tx) error {
		if err := tx.PutWork(domain.Work{ID: "work/thread", Kind: "notes.thread", ScopeID: extensionScope, State: domain.WorkReady}, 0); err != nil {
			return err
		}
		if err := tx.PutWork(domain.Work{ID: "work/foreign", Kind: "notes.thread", ScopeID: "other-scope", State: domain.WorkReady}, 0); err != nil {
			return err
		}
		if err := accept(tx, extensionScope, "named", "work/thread"); err != nil {
			return err
		}
		for i := range 2500 {
			if err := accept(tx, extensionScope, "unrelated-"+strconv.Itoa(i), ""); err != nil {
				return err
			}
		}
		if err := accept(tx, extensionScope, "routed", ""); err != nil {
			return err
		}
		// The Work's earlier input is routed first, as the runtime would.
		if err := tx.MarkRouted("named", "work/thread", "test"); err != nil {
			return err
		}
		if err := tx.MarkRouted("routed", "work/thread", "test"); err != nil {
			return err
		}
		return accept(tx, "other-scope", "foreign", "work/foreign")
	}); err != nil {
		t.Fatal(err)
	}

	read := 0
	deps := e.deps()
	deps.Store = countingStore{e.store, &read}
	svc, err := extproc.NewService(notes.Manifest(notes.Options{Release: 2}), deps)
	if err != nil {
		t.Fatal(err)
	}
	store := sdk.NewStore(pipeHost(t, svc))
	workEvents := func(wrap func(storage.Tx) storage.Tx, work domain.ID, after uint64, limit int) ([]string, int) {
		t.Helper()
		read = 0
		var ids []string
		if err := store.Transact(ctx, g, func(tx storage.Tx) error {
			list, err := wrap(tx).WorkEvents(work, after, limit)
			for _, a := range list {
				ids = append(ids, string(a.Event.ID))
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return ids, read
	}
	direct := func(tx storage.Tx) storage.Tx { return tx }
	// The Work's own two events, named and routed.
	const bound = 2
	if ids, n := workEvents(direct, "work/thread", 0, 0); !reflect.DeepEqual(ids, []string{"named", "routed"}) || n > bound {
		t.Fatalf("WorkEvents: %v, %d events read on the host, want [named routed] within %d", ids, n, bound)
	}
	if ids, n := workEvents(direct, "work/thread", 0, 1); !reflect.DeepEqual(ids, []string{"named"}) || n > bound {
		t.Fatalf("WorkEvents limit 1: %v, %d events read", ids, n)
	}
	if ids, _ := workEvents(direct, "work/thread", 1, 0); !reflect.DeepEqual(ids, []string{"routed"}) {
		t.Fatalf("WorkEvents after the first: %v", ids)
	}
	// Another scope's Work's events stay there: an empty page, as for a
	// Work that doesn't exist.
	if ids, _ := workEvents(direct, "work/foreign", 0, 0); len(ids) != 0 {
		t.Fatalf("WorkEvents of another scope's Work: %v", ids)
	}
	ids, n := workEvents(func(tx storage.Tx) storage.Tx { return scanningWorkEvents{tx} }, "work/thread", 0, 0)
	if !reflect.DeepEqual(ids, []string{"named", "routed"}) {
		t.Fatalf("negative control answered %v", ids)
	}
	if n <= bound {
		t.Fatalf("negative control: scanning state.events read %d events on the host; the bound catches nothing", n)
	}
	// An empty Work ID names nothing.
	host := pipeHost(t, svc)
	if list, err := host.WorkEvents(ctx, "", 0, 0); err != nil || len(list) != 0 {
		t.Fatalf("WorkEvents of no Work: %v %v", list, err)
	}
}

// noInputHost is a SetupHost with no operator, as the setup session's
// init probe is: it can ask nothing.
type noInputHost struct{ setupHostFake }

func (*noInputHost) Prompt(string, extension.Prompt) (string, error) {
	return "", extension.ErrSetupNoInput
}
func (*noInputHost) DryRun() bool { return true }

// TestPackageSetupRefusalsCross runs the real Slack package's init flow
// through its process, as the init probe and `init slack` do. A usage
// error comes back as one, with the flow's text, and a question it can't
// ask as ErrSetupNoInput, so the probe can say what to pass; before, both
// came back as a bare internal error.
func TestPackageSetupRefusalsCross(t *testing.T) {
	useHostBinary(t)
	e := newExtEnv(t)
	m := slackext.Manifest()
	r := e.load(e.install(m, daemonBinary(t)), e.deps(), e.options(m.Name))
	setup, ok := r.Setup()
	if !ok {
		t.Fatal("the slack package declares no setup")
	}
	ctx := context.Background()
	_, err := setup.Setup(ctx, &noInputHost{}, []string{"--receiver", "carrier-pigeon"})
	if !errors.Is(err, extension.ErrSetupUsage) || !strings.Contains(err.Error(), "--receiver is socket or http") {
		t.Fatalf("a usage error: %v", err)
	}
	_, err = setup.Setup(ctx, &noInputHost{}, nil)
	if !errors.Is(err, extension.ErrSetupNoInput) || strings.Contains(err.Error(), "internal") {
		t.Fatalf("a question with no one to ask: %v", err)
	}
}
