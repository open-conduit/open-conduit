// Package mcpext packages the MCP bridge (extensions/mcp) as an
// installable subprocess extension served over protocol version 1 through
// protocol/sdk. Nothing in the daemon knows about MCP: the bridge's two
// entry types declare their tools as entry operations and their events as
// entry wait operations, an mcp-stdio entry's server launches through
// sandbox.entry_plan in the sandbox the entry names, and the events a
// subscription delivers come in through each entry's own ingress source,
// on a webhook path of the package or from the mcp-events task's polls.
package mcpext

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/mcp"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// Name is the package's registration name.
const Name = mcp.Name

// Version is this package build's own version.
const Version = "0.1.0"

// markAge is how long a mark of a call sent is kept.
const markAge = 7 * 24 * time.Hour

func fields(stdio bool) []protocol.FieldDecl {
	tools := protocol.FieldDecl{Name: "tools", Verbatim: true, Help: "The tools taken from the server, each with name, its description and input_schema exactly as the server lists them, and optionally operation, summary, toolset (default tools), retry_safe (default false) and task (default false: true lets a server that offers MCP tasks run a call as a task, and gives the tool the wait operation <operation>_wait for its result). An entry lists tools, events or both."}
	events := protocol.FieldDecl{Name: "events", Verbatim: true, Help: "The event types taken from the server (MCP 2026-07-28 with the events extension), each with name, its description, input_schema and payload_schema exactly as events/list gives them, and optionally operation (default the name with dots as underscores), summary, toolset (default events) and delivery (webhook, poll or both, the default). Each becomes the wait operation <operation>_wait."}
	subscriptions := protocol.FieldDecl{Name: "subscriptions", Help: `Standing subscriptions, [{"event": "email.received", "arguments": {}, "correlation_key": "/thread_id"}]: each names one of the entry's events, with arguments checked against its input schema and an optional JSON pointer into an occurrence's data naming the Work it joins. An mcp-event route turns them into Work.`}
	timeout := protocol.FieldDecl{Name: "timeout_seconds", Default: "60", Help: "How long one call, or the server's start, may take."}
	if stdio {
		return []protocol.FieldDecl{
			{Name: "command", Required: true, Help: "The server's argv, run in the entry's sandbox."},
			{Name: "env", Help: "Variables the server sees, besides PATH, HOME and LANG."},
			{Name: "secret_env", Help: "Variables set from the entry's secrets: variable to secret name."},
			timeout, tools, events, subscriptions,
		}
	}
	return []protocol.FieldDecl{
		{Name: "url", Required: true, Help: "The server's streamable HTTP endpoint (https)."},
		{Name: "headers", Help: "Headers sent with every request."},
		{Name: "secret_headers", Help: "Headers set from the entry's secrets: header to secret name."},
		{Name: "bearer_secret", Help: "A secret the entry selects, sent as the bearer token."},
		{Name: "oauth_secret", Help: "In place of bearer_secret, a secret the entry selects that holds a person's OAuth sign-in to the server (open-conduit extension sign-in), which the bridge keeps renewed."},
		timeout, tools, events, subscriptions,
	}
}

// eventHost serves the bridge's event waits from the SDK's host.
type eventHost struct{ *sdk.Host }

func (h eventHost) Work(ctx context.Context, id domain.ID) (domain.Work, error) {
	var out protocol.Work
	if err := h.Call(ctx, "state.work", protocol.StateParams{ID: string(id)}, &out); err != nil {
		return domain.Work{}, notFound(err)
	}
	return out.Domain(), nil
}

func (h eventHost) Waits(ctx context.Context, work domain.ID) ([]domain.Wait, error) {
	var out []protocol.Wait
	if err := h.Call(ctx, "state.waits", protocol.StateParams{ID: string(work)}, &out); err != nil {
		return nil, notFound(err)
	}
	waits := make([]domain.Wait, 0, len(out))
	for _, w := range out {
		waits = append(waits, w.Domain())
	}
	return waits, nil
}

// notFound maps the host's not-found answer to storage's.
func notFound(err error) error {
	if protocol.ErrorCode(err) == protocol.CodeNotFound {
		return storage.ErrNotFound
	}
	return err
}

// ingress is an entry's ingress source: the bridge's own deliveries,
// turned into Events.
type ingress struct{}

func (ingress) Spec() extension.IngressSpec { return extension.IngressSpec{Families: mcp.Families()} }
func (ingress) Push(_ context.Context, src extension.Source, d extension.Delivery) (extension.PushResult, error) {
	return mcp.Push(src, d)
}

// Reconcile has nothing to read: the server keeps no history.
func (ingress) Reconcile(_ context.Context, scan extension.Scan) (extension.Snapshot, error) {
	return extension.Snapshot{ScanID: "none", Complete: true}, nil
}

func families() []protocol.Family {
	var out []protocol.Family
	for _, f := range mcp.Families() {
		out = append(out, protocol.Family{Type: f.Type, ReDerivable: f.ReDerivable, Loss: f.Loss})
	}
	return out
}

// Build returns the served extension around a bridge.
func Build(b *mcp.Bridge) *sdk.Extension {
	ext := sdk.New(Name, sdk.Version(Version), sdk.Summary("Bridges the tools an operator lists from MCP servers into toolbelt operations."))
	ext.Manifest.Title = "MCP bridge"
	ext.Manifest.Command = protocol.HostRunCommand(Name)
	ext.Manifest.Provides.Webhooks = true
	ext.Manifest.Provides.Render = true
	ext.Manifest.Provides.Schemas = append(ext.Manifest.Provides.Schemas,
		protocol.SchemaDecl{Name: strings.TrimSuffix(mcp.SchemaEvent, ".v1"), Versions: []int{1}},
		protocol.SchemaDecl{Name: strings.TrimSuffix(mcp.SchemaTask, ".v1"), Versions: []int{1}})
	var host atomic.Pointer[sdk.Host]
	call := func(ctx context.Context, c sdk.EntryCall) mcp.Call {
		return mcp.Call{Type: c.Type, Entry: c.Entry, Scope: c.Authority.ScopeID, Config: c.Config,
			Operation: c.Operation.Name, RequestID: extension.CallRequestID(ctx), Input: c.Input, Work: c.Authority.WorkID}
	}
	serve := func(ctx context.Context, h *sdk.Host, c sdk.EntryCall) (domain.Payload, error) {
		return b.Serve(ctx, eventHost{h}, call(ctx, c))
	}
	wait := func(ctx context.Context, h *sdk.Host, c sdk.EntryCall) (extension.WaitPlan, error) {
		return b.Wait(ctx, eventHost{h}, c.Authority, call(ctx, c))
	}
	var sources atomic.Pointer[map[string]bool]
	sources.Store(&map[string]bool{})
	lookup := func(name string) (extension.Ingress, bool) {
		if (*sources.Load())[name] {
			return ingress{}, true
		}
		return nil, false
	}
	// Each entry with events is an ingress source of its own in each scope
	// it is in effect in, registered at configure, which carries only what
	// that scope's waits subscribed to; so its config names no scope, and
	// an inherited entry keeps working in each scope that inherits it.
	ext.IngressType(mcp.StdioType, lookup, families()...)
	ext.IngressType(mcp.HTTPType, func(string) (extension.Ingress, bool) { return nil, false })
	for i := range ext.Manifest.Provides.Extensions {
		ext.Manifest.Provides.Extensions[i].IngressScope = protocol.IngressScopeInEffect
	}
	for _, t := range []struct {
		typ, sandbox string
	}{{mcp.StdioType, protocol.EntrySandboxRequired}, {mcp.HTTPType, ""}} {
		typ := t.typ
		ext.EntryOperations(typ, sdk.EntryType{Sandbox: t.sandbox, Serve: serve, Wait: wait,
			Declared: func(raw json.RawMessage) ([]extension.EntryOperationDecl, error) { return mcp.Declared(typ, raw) }})
	}
	ext.Webhooks = func(path string) (http.Handler, bool) {
		h := host.Load()
		rest, ok := strings.CutPrefix(path, "/"+Name+mcp.WebhookPath+"/")
		if h == nil || !ok || rest == "" {
			return nil, false
		}
		return http.StripPrefix("/"+Name, b.Webhook(eventHost{h})), true
	}
	ext.Route(mcp.RouteHandler, mcp.Route{}, sdk.RouteConfig())
	ext.Manifest.Provides.Routes[len(ext.Manifest.Provides.Routes)-1].Fields = []protocol.FieldDecl{
		{Name: "entries", Help: "the entries whose standing subscriptions the route takes (every one of the scope's when empty)"},
		{Name: "events", Help: "the events the route takes, as the server names them (every one when empty)"},
	}
	ext.WorkKind(mcp.WorkKind)
	ext.Check("mcp-subscriptions", func(ctx context.Context, h *sdk.Host, _ bool) (string, error) {
		return b.Check(ctx, eventHost{h})
	})
	ext.Check("mcp-subscriptions-drift", func(ctx context.Context, h *sdk.Host, _ bool) (string, error) {
		return b.CheckDrift(ctx, eventHost{h})
	}, sdk.Deep())
	ext.Check("mcp-tools", func(ctx context.Context, h *sdk.Host, _ bool) (string, error) {
		return b.CheckTools(ctx, eventHost{h})
	})
	ext.Check("mcp-tools-drift", func(ctx context.Context, h *sdk.Host, _ bool) (string, error) {
		return b.CheckToolsNow(ctx, eventHost{h})
	}, sdk.Deep())
	ext.Probe(b.Probes(func() mcp.Host {
		if h := host.Load(); h != nil {
			return eventHost{h}
		}
		return nil
	}))
	ext.SignIn(mcp.SignInKind())
	ext.StartSignIn = func(ctx context.Context, h *sdk.Host, s extension.SignInStart) (extension.SignInPage, error) {
		return b.StartSignIn(ctx, eventHost{h}, s)
	}
	ext.CompleteSignIn = func(ctx context.Context, h *sdk.Host, r extension.SignInReturn) (extension.SignIn, error) {
		return b.CompleteSignIn(ctx, eventHost{h}, r)
	}
	ext.SignIns = func(ctx context.Context, h *sdk.Host) ([]extension.SignIn, error) {
		return b.SignIns(ctx, eventHost{h})
	}
	ext.ForgetSignIn = func(ctx context.Context, h *sdk.Host, name string) error {
		return b.ForgetSignIn(ctx, eventHost{h}, name)
	}
	ext.Check("mcp-sign-ins", func(ctx context.Context, h *sdk.Host, _ bool) (string, error) {
		return b.CheckSignIns(ctx, eventHost{h})
	})
	ext.Manifest.Provides.Checks = append(ext.Manifest.Provides.Checks, protocol.CheckDecl{Name: configCheckName, Config: true})
	ext.CheckRuns = map[string]func(context.Context, *sdk.Host, protocol.CheckRunParams) (protocol.CheckRunResult, error){configCheckName: configCheck}
	ext.Render = func(e domain.Event) (string, bool) {
		h := host.Load()
		var source func(domain.ID) (domain.Event, bool)
		if h != nil {
			source = func(id domain.ID) (domain.Event, bool) {
				var out protocol.AcceptedEvent
				if err := h.Call(context.Background(), "state.event", protocol.StateParams{ID: string(id)}, &out); err != nil {
					return domain.Event{}, false
				}
				return out.Domain().Event, true
			}
		}
		return mcp.RenderEvent(e, source)
	}
	for i := range ext.Manifest.Provides.Extensions {
		ext.Manifest.Provides.Extensions[i].Fields = fields(ext.Manifest.Provides.Extensions[i].Type == mcp.StdioType)
	}
	ext.OnWorkErased(func(ctx context.Context, h *sdk.Host, e extension.WorkErasure) ([]domain.CorrelationKey, error) {
		return b.EraseWork(ctx, eventHost{h}, e.Work)
	})
	ext.Validate = func(_ context.Context, p protocol.ValidateParams) error {
		if p.Kind == protocol.ValidateRoute && p.Type == mcp.RouteHandler {
			_, err := mcp.ParseRoute(p.Config)
			return err
		}
		if p.Kind != protocol.ValidateExtension || p.Type != mcp.StdioType && p.Type != mcp.HTTPType {
			return nil
		}
		return mcp.Validate(p.Type, p.Config, p.SecretNames)
	}
	ext.Configure = func(ctx context.Context, h *sdk.Host, p protocol.ConfigureParams) (protocol.ConfigureResult, error) {
		var out protocol.ConfigureResult
		var entries []mcp.ConfiguredEntry
		next := map[string]bool{}
		webhooks := false
		var decl []protocol.EventFamily
		for _, f := range mcp.Families() {
			decl = append(decl, protocol.EventFamily{Type: f.Type, ReDerivable: f.ReDerivable, Loss: f.Loss})
		}
		for _, e := range p.Entries {
			entries = append(entries, mcp.ConfiguredEntry{Scope: domain.ID(e.ScopeID), Name: e.Name, Type: e.Type, Config: e.Config})
			cfg, err := mcp.Parse(e.Type, e.Config)
			if err != nil || !cfg.Follows() || p.DryRun {
				continue
			}
			// Each entry with events or task tools is an ingress source,
			// which its subscriptions' and tasks' Events are accepted
			// through.
			ns := mcp.Namespace(domain.ID(e.ScopeID), e.Name)
			next[ns] = true
			out.Sources = append(out.Sources, protocol.SourceDecl{Name: ns, Source: protocol.Source{Namespace: ns, ScopeID: e.ScopeID}, Families: decl})
			webhooks = webhooks || e.Type == mcp.HTTPType && len(cfg.Events) > 0
		}
		for _, e := range p.Disabled {
			entries = append(entries, mcp.ConfiguredEntry{Scope: domain.ID(e.ScopeID), Name: e.Name, Type: e.Type, Config: e.Config, Disabled: true})
		}
		if webhooks {
			out.WebhookPaths = append(out.WebhookPaths, "/"+Name+mcp.WebhookPath)
		}
		if !p.DryRun {
			host.Store(h)
			sources.Store(&next)
			b.SetPublicURL(p.PublicURL)
			b.Configure(entries)
			// The events task opens the standing subscriptions the
			// generation lists and lets go of those it dropped.
			_ = h.WakeTask(ctx, mcp.EventsTask)
			_ = h.WakeTask(ctx, mcp.SignInsTask)
		}
		return out, nil
	}
	ext.Task("mcp-sweep-calls", time.Hour, func(ctx context.Context, h *sdk.Host) error {
		return mcp.Sweep(ctx, h, time.Now(), markAge)
	})
	// Idle has the host run it within the hour while the daemon is up, and at
	// once for a new configuration, and owe it nothing while it is stopped.
	ext.PlannedTask(mcp.LookTask, time.Hour, func(ctx context.Context, h *sdk.Host) (protocol.TaskRunResult, error) {
		return protocol.TaskRunResult{Idle: true}, b.Look(ctx, eventHost{h}, false)
	})
	ext.PlannedTask(mcp.SignInsTask, time.Hour, func(ctx context.Context, h *sdk.Host) (protocol.TaskRunResult, error) {
		return protocol.TaskRunResult{Idle: true}, b.TendSignIns(ctx, eventHost{h})
	})
	ext.PlannedTask(mcp.EventsTask, 5*time.Minute, func(ctx context.Context, h *sdk.Host) (protocol.TaskRunResult, error) {
		next, err := b.Tick(ctx, eventHost{h})
		if err != nil {
			return protocol.TaskRunResult{}, err
		}
		return protocol.TaskRunResult{NextRunAt: &next}, nil
	})
	return ext
}

// Manifest is the package's manifest.
func Manifest() protocol.Manifest { return Build(mcp.New(mcp.Options{})).Manifest }

// Main serves the package over protocol version 1 on stdin and stdout, as
// `open-conduit extension-run mcp` does; package-manifest and
// package-certification print the package files, and certify-fixture
// serves the conformance runner's fixture. It returns the process's exit
// status.
func Main(args []string) int {
	if sdk.PackageCommand(args, Manifest(), Certification(), os.Stdout) {
		return 0
	}
	if len(args) == 1 && args[0] == "certify-fixture" {
		if err := ServeFixture(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	b := mcp.New(mcp.Options{})
	defer b.Close()
	out := os.Stdout
	os.Stdout = os.Stderr
	<-sdk.NewServer(Build(b), os.Stdin, out).Done()
	return 0
}
