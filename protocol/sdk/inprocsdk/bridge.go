// Package inprocsdk serves an extension written against the in-process
// contract (extension/inproc) as an installed package over protocol
// version 1, unchanged. It is the proof that the in-process contract is
// fully carried by the wire (#357): a first-party extension and a package
// differ only in how they are run.
//
// The bridge derives the manifest from the extension's surfaces where they
// say enough (config types, routes, Work kinds, recurrences, executors,
// tasks, wait target kinds and the flags of the optional surfaces) and
// takes the rest from a base manifest the package supplies: its version,
// summary and command, Event families and schemas (an ingress declares its
// families only once configured), operation kinds (a toolbelt registration
// exists only once started) and the names of its doctor checks, by position
// (an inproc.Check is named by its result).
//
// The extension is started at the first configure, with an inproc.Host
// whose services are the host's methods: the store is sdk.Store (the
// extension's own KV and scoped state reads), secrets go through
// secret.resolve (a binding's, with its binding), deliveries through ingress.deliver, and Authorize,
// WaitTarget, WaitProgress, Pending, Retry, Hold, StartDelay, Render, Act, Actions, SettleHold and Capture
// through their methods. In-transaction acceptance returns the Event from
// the transaction as a kv.commit Emission, which the host accepts with the
// transaction's writes (services.go); timers go through timer.arm and
// timer.cancel, Work cancellation through work.cancel, and, with their
// permissions declared, the config host through config.* and the probes
// through probe.list and probe.run.
//
// Webhook paths are the registered sources the extension has a webhook
// handler for. Action providers, which an in-process extension offers per
// scope by name, are offered as one provider: the actions of every provider
// on the target's scope, an invocation going to the first that offers it.
package inprocsdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// Bridge serves one in-process extension.
type Bridge struct {
	x   inproc.Extension
	ext *sdk.Extension
	srv *sdk.Server

	mu      sync.Mutex
	started bool
	dryRun  bool
	sources map[string]inproc.Source
	types   map[string]inproc.ConfigType // by validate kind and type
	checks  []string                     // declared check names, in order

	// startMu serialises starting: the extension counts as started only
	// once Start has succeeded, so a configure after a failed Start tries
	// again rather than configuring an extension that never started.
	startMu sync.Mutex

	// log is the process's stderr, which the host keeps as the extension's
	// log.
	log *slog.Logger
	// reported is the code the extension last reported. Its lock is its own,
	// since an extension may report from inside any call.
	reportMu sync.Mutex
	reported string
}

// New bridges x, completing base into its manifest. It fails when base
// lacks what only it can say: an operation kind for each operation x
// registers, a family for each ingress type, a name for each check.
func New(x inproc.Extension, base protocol.Manifest) (*Bridge, error) {
	b := &Bridge{x: x, sources: map[string]inproc.Source{}, types: map[string]inproc.ConfigType{},
		log: slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("extension", x.Name())}
	m, err := b.manifest(base)
	if err != nil {
		return nil, err
	}
	b.ext = &sdk.Extension{Manifest: m}
	b.wire()
	b.wireSurfaces()
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return b, nil
}

// Extension is the served extension (for sdk.PackageCommand and tests).
func (b *Bridge) Extension() *sdk.Extension { return b.ext }

// Serve runs the bridge on the process's stdin and stdout until the host
// closes stdin, as sdk.Serve does.
func (b *Bridge) Serve() error {
	out := os.Stdout
	os.Stdout = os.Stderr
	b.Attach(sdk.NewServer(b.ext, os.Stdin, out))
	<-b.srv.Done()
	b.stop()
	return nil
}

// Attach binds the server serving the bridge (its state directory comes
// from initialize). Serve attaches its own; a test attaches a pipe server.
func (b *Bridge) Attach(s *sdk.Server) {
	b.mu.Lock()
	b.srv = s
	b.mu.Unlock()
}

func (b *Bridge) stop() {
	if s, ok := b.x.(inproc.Stopper); ok {
		b.mu.Lock()
		started := b.started
		b.mu.Unlock()
		if started {
			s.Stop()
		}
	}
}

func (b *Bridge) manifest(base protocol.Manifest) (protocol.Manifest, error) {
	m := base
	name := b.x.Name()
	if m.Name == "" {
		m.Name = name
	}
	if m.Name != name {
		return m, fmt.Errorf("inprocsdk: base manifest names %q, the extension %q", m.Name, name)
	}
	if len(m.Protocol) == 0 {
		m.Protocol = []int{protocol.Version}
	}
	if t, ok := b.x.(inproc.Titled); ok && m.Title == "" {
		m.Title = t.Title()
	}
	p := &m.Provides
	if t, ok := b.x.(inproc.Typed); ok {
		for _, ct := range t.Types() {
			b.types[ct.Kind+"/"+ct.Type] = ct
			switch ct.Kind {
			case protocol.ValidateConnection:
				p.Connections = appendType(p.Connections, ct.Type)
				for i := range p.Connections {
					if p.Connections[i].Type == ct.Type && len(p.Connections[i].Fields) == 0 {
						p.Connections[i].Fields = slices.Clone(ct.Fields)
					}
				}
			case protocol.ValidateAccess:
				p.Access = &protocol.AccessDecl{Fields: slices.Clone(ct.Fields)}
			case protocol.ValidateExtension:
				if !hasExtension(p.Extensions, ct.Type) {
					p.Extensions = append(p.Extensions, protocol.ExtensionDecl{Type: ct.Type, Ingress: ct.Ingress})
				}
				for i := range p.Extensions {
					if p.Extensions[i].Type == ct.Type && len(p.Extensions[i].Fields) == 0 {
						p.Extensions[i].Fields = slices.Clone(ct.Fields)
					}
					if p.Extensions[i].Type == ct.Type && ct.Connection != "" {
						p.Extensions[i].Connection = ct.Connection
					}
					if p.Extensions[i].Type == ct.Type && ct.Sources != nil {
						p.Extensions[i].Sources = true
					}
					if p.Extensions[i].Type == ct.Type && len(p.Extensions[i].Choices) == 0 {
						p.Extensions[i].Choices = slices.Clone(ct.Choices)
					}
				}
			}
		}
	}
	if r, ok := b.x.(inproc.Router); ok {
		routes := r.Routes()
		for _, h := range sortedKeys(routes) {
			if !hasRoute(p.Routes, h) {
				ct, configured := b.types[protocol.ValidateRoute+"/"+h]
				_, samples := routes[h].(extension.RouteSampler)
				p.Routes = append(p.Routes, protocol.RouteDecl{Handler: h, Config: configured && ct.Validate != nil, Binding: configured && ct.Binding != nil, Samples: samples})
			}
			if ct, ok := b.types[protocol.ValidateRoute+"/"+h]; ok {
				for i := range p.Routes {
					if p.Routes[i].Handler == h && len(p.Routes[i].Fields) == 0 {
						p.Routes[i].Fields = slices.Clone(ct.Fields)
					}
				}
			}
		}
	}
	if o, ok := b.x.(inproc.Operator); ok {
		for _, op := range o.Operations() {
			if !slices.ContainsFunc(p.Operations, func(d protocol.OperationDecl) bool { return d.Name == op }) {
				return m, fmt.Errorf("inprocsdk: the base manifest declares no kind for operation %q", op)
			}
		}
	}
	if d, ok := b.x.(inproc.Declarer); ok {
		for _, op := range d.Declarations() {
			i := slices.IndexFunc(p.Operations, func(d protocol.OperationDecl) bool { return d.Name == op.Name })
			if i < 0 {
				continue
			}
			// The extension's own declaration gives what the base leaves
			// unset, as the host does for an in-process registration.
			if p.Operations[i].Summary == "" {
				p.Operations[i].Summary = op.Summary
			}
			if len(p.Operations[i].Input) == 0 {
				p.Operations[i].Input = op.Input
			}
			if len(p.Operations[i].Answers) == 0 {
				p.Operations[i].Answers = op.Answers
			}
		}
	}
	if t, ok := b.x.(inproc.Toolsetter); ok && len(p.Toolsets) == 0 {
		for _, ts := range t.Toolsets() {
			p.Toolsets = append(p.Toolsets, protocol.ToolsetDecl{Name: ts.Name, Summary: ts.Summary, Operations: slices.Clone(ts.Operations)})
		}
	}
	if _, ok := b.x.(inproc.EntryGated); ok {
		p.EntryGated = true
	}
	if s, ok := b.x.(inproc.SetupFlower); ok && p.Setup == nil {
		if flow := s.SetupFlow(); flow != nil {
			p.Setup = protocol.DeclareSetup(flow.SetupInfo())
		}
	}
	if s, ok := b.x.(extension.SetupProbes); ok && len(p.Probes) == 0 {
		for _, pr := range s.SetupProbes() {
			info := protocol.ProbeInfo{Name: pr.Name, Summary: pr.Summary, Secrets: pr.Secrets}
			for _, a := range pr.Args {
				info.Args = append(info.Args, protocol.ProbeArg{Name: a.Name, Summary: a.Summary, Required: a.Required, Connection: a.Connection})
			}
			p.Probes = append(p.Probes, info)
		}
	}
	if s, ok := b.x.(extension.SignInProvider); ok && len(p.SignIns) == 0 {
		for _, k := range s.SignInKinds() {
			p.SignIns = append(p.SignIns, protocol.FromSignInKind(k))
		}
	}
	if k, ok := b.x.(inproc.WorkKinder); ok && len(p.WorkKinds) == 0 {
		for _, w := range k.WorkKinds() {
			p.WorkKinds = append(p.WorkKinds, protocol.WorkKindDecl{Kind: w.Kind, Standing: w.Standing, Trigger: w.Trigger != nil, Timed: w.Timed, RunOnce: w.RunOnce})
		}
	}
	if r, ok := b.x.(inproc.Recurring); ok && len(p.Recurrences) == 0 {
		p.Recurrences = sortedKeys(r.Recurrences())
	}
	if e, ok := b.x.(inproc.Executing); ok && len(p.Executors) == 0 {
		execs := e.Executors()
		for _, n := range sortedKeys(execs) {
			x := execs[n].Executor
			c := x.Capabilities()
			_, stop := x.(extension.StopExecutor)
			_, forget := x.(extension.ForgetExecutor)
			_, sweep := x.(extension.StateSweeper)
			_, attach := x.(extension.AttachExecutor)
			_, containerAttach := x.(extension.ContainerAttachExecutor)
			_, live := x.(extension.LiveExecutor)
			_, continuity := x.(extension.ContinuityExecutor)
			_, takenIn := x.(extension.IntakeExecutor)
			_, account := x.(extension.AccountExecutor)
			launcher, interactive := x.(extension.InteractiveLauncher)
			var launchNames []string
			if interactive {
				launchNames = launcher.LaunchNames()
			}
			_, moded := x.(extension.ResourceModer)
			_, playbook := x.(extension.PlaybookNamer)
			_, probe := x.(extension.VersionProber)
			_, needs := x.(extension.LaunchNeeder)
			_, folder := x.(extension.FolderConfigurer)
			var session []string
			if k, ok := x.(extension.SessionKeeper); ok {
				session = k.SessionPaths()
			}
			p.Executors = append(p.Executors, protocol.ExecutorDecl{Name: n, Pool: execs[n].Pool,
				Capabilities: protocol.Capabilities{Interrupt: c.Interrupt, Inject: c.Inject, Resume: c.Resume, Workspace: c.Workspace, Toolbelt: c.Toolbelt, Sandbox: c.Sandbox, Container: c.Container, NoProcess: c.NoProcess, OnDemand: c.OnDemand},
				Controls:     protocol.Controls{Stop: stop, Forget: forget, Sweep: sweep, Attach: attach, ContainerAttach: containerAttach, Live: live, InteractiveLaunch: interactive, Continuity: continuity, TakenIn: takenIn, Account: account},
				ResourceMode: moded, Playbook: playbook, VersionProbe: probe, LaunchNeeds: needs, SessionPaths: session, FolderConfig: folder, LaunchNames: launchNames, Fields: slices.Clone(execs[n].Fields)})
		}
	}
	if t, ok := b.x.(inproc.Tasker); ok && len(p.Tasks) == 0 {
		for _, task := range t.Tasks() {
			p.Tasks = append(p.Tasks, protocol.TaskDecl{Name: taskName(name, task.Name), IntervalSeconds: max(1, int(task.Pace/time.Second))})
		}
	}
	if c, ok := b.x.(inproc.Checker); ok {
		n := len(c.Checks())
		if len(p.Checks) != n {
			return m, fmt.Errorf("inprocsdk: the extension has %d checks and the base manifest names %d", n, len(p.Checks))
		}
		for i := range p.Checks {
			b.checks = append(b.checks, p.Checks[i].Name)
		}
		for i, ch := range c.Checks() {
			p.Checks[i].Deep = p.Checks[i].Deep || ch.Deep
			p.Checks[i].Config = p.Checks[i].Config || ch.Config
			p.Checks[i].Offline = p.Checks[i].Offline || ch.Offline || p.Checks[i].Config
		}
	}
	if t, ok := b.x.(inproc.Targeter); ok && len(p.Targets) == 0 {
		p.Targets = sortedKeys(t.Targets())
	}
	_, p.Webhooks = b.x.(inproc.Webhooker)
	_, p.Addresses = b.x.(extension.AddressProvider)
	_, p.Render = b.x.(inproc.Renderer)
	_, p.DescribeEvents = b.x.(extension.EventDescriber)
	_, p.Annotate = b.x.(inproc.Annotator)
	_, p.Actions = b.x.(inproc.Actor)
	_, p.RunEnvironment = b.x.(extension.RunEnvironment)
	_, p.SegmentEnd = b.x.(inproc.SegmentEnder)
	_, p.WorkErased = b.x.(extension.WorkEraser)
	_, p.Exporters = b.x.(inproc.Exporting)
	return m, nil
}

// wire sets the served surfaces.
func (b *Bridge) wire() {
	e, name := b.ext, b.x.Name()
	e.Validate = b.validate
	e.Configure = b.configure
	e.Describe = b.describe
	e.Bindings = b.bindings
	e.References = b.references
	e.Sources = b.entrySources()
	if s, ok := b.x.(extension.SetupProbes); ok {
		e.Probes = s.SetupProbes()
	}
	if s, ok := b.x.(inproc.SetupFlower); ok {
		if flow := s.SetupFlow(); flow != nil {
			e.Setups = map[string]extension.Setup{flow.SetupInfo().Type: flow}
		}
	}
	e.Ingress = func(source string) (extension.Ingress, bool) {
		b.mu.Lock()
		defer b.mu.Unlock()
		s, ok := b.sources[source]
		return s.Ingress, ok && s.Ingress != nil
	}
	if r, ok := b.x.(inproc.Router); ok {
		e.Routes = r.Routes()
	}
	// The registration exists once started; each operation's handler asks
	// it at call time.
	for _, d := range e.Manifest.Provides.Operations {
		e.Operations = append(e.Operations, b.operation(d))
	}
	// An in-process registration's filter answers from the Event alone
	// (extension.PureFilter), so it has no error to carry over the wire.
	e.Filter = func(filter domain.Payload, ev domain.Event) bool {
		if f := b.registration().DependencyFilter; f != nil {
			ok, err := f(filter, ev)
			return ok && err == nil
		}
		return false
	}
	if w, ok := b.x.(inproc.Webhooker); ok {
		e.Webhooks = func(path string) (http.Handler, bool) {
			rest, ok := strings.CutPrefix(path, "/"+name+"/")
			if !ok {
				return nil, false
			}
			h := w.Webhook(rest)
			return h, h != nil
		}
	}
	if a, ok := b.x.(extension.AddressProvider); ok {
		e.Addresses = func(ctx context.Context, _ *sdk.Host) ([]extension.DeliveryAddress, error) {
			return a.DeliveryAddresses(ctx)
		}
	}
	if a, ok := b.x.(extension.AddressRevealer); ok {
		e.RevealAddress = func(ctx context.Context, _ *sdk.Host, source, name string) (string, error) {
			return a.RevealAddress(ctx, source, name)
		}
	}
	if c, ok := b.x.(extension.ChoiceProvider); ok {
		e.Choices = func(ctx context.Context, _ *sdk.Host, q extension.ChoiceQuery) (extension.ChoiceList, error) {
			return c.Choices(ctx, q)
		}
	}
	if p, ok := b.x.(extension.SignInProvider); ok {
		e.StartSignIn = func(ctx context.Context, _ *sdk.Host, s extension.SignInStart) (extension.SignInPage, error) {
			return p.StartSignIn(ctx, s)
		}
		e.CompleteSignIn = func(ctx context.Context, _ *sdk.Host, r extension.SignInReturn) (extension.SignIn, error) {
			return p.CompleteSignIn(ctx, r)
		}
		e.SignIns = func(ctx context.Context, _ *sdk.Host) ([]extension.SignIn, error) { return p.SignIns(ctx) }
		e.ForgetSignIn = func(ctx context.Context, _ *sdk.Host, name string) error { return p.ForgetSignIn(ctx, name) }
	}
	if x, ok := b.x.(inproc.Executing); ok {
		e.Executors = map[string]extension.Executor{}
		for n, ex := range x.Executors() {
			e.Executors[n] = ex.Executor
		}
	}
	if k, ok := b.x.(inproc.WorkKinder); ok {
		e.Triggers = map[string]func([]domain.Event) int{}
		for _, w := range k.WorkKinds() {
			if w.Trigger != nil {
				e.Triggers[w.Kind] = w.Trigger
			}
		}
	}
	if r, ok := b.x.(inproc.Recurring); ok {
		e.Recurrences = map[string]sdk.RecurrenceFunc{}
		for kind, f := range r.Recurrences() {
			e.Recurrences[kind] = sdk.RecurrenceFunc(f)
		}
	}
	if t, ok := b.x.(inproc.Tasker); ok {
		e.Tasks = map[string]func(context.Context, *sdk.Host) error{}
		for _, task := range t.Tasks() {
			if plan := task.Plan; plan != nil {
				if e.TaskPlans == nil {
					e.TaskPlans = map[string]func(context.Context, *sdk.Host) (protocol.TaskRunResult, error){}
				}
				e.TaskPlans[taskName(name, task.Name)] = func(ctx context.Context, _ *sdk.Host) (protocol.TaskRunResult, error) {
					p, err := plan(ctx)
					return taskResult(p), err
				}
				continue
			}
			run := task.Run
			e.Tasks[taskName(name, task.Name)] = func(ctx context.Context, _ *sdk.Host) error { return run(ctx) }
		}
	}
	if c, ok := b.x.(inproc.Checker); ok {
		e.CheckRuns = map[string]func(context.Context, *sdk.Host, protocol.CheckRunParams) (protocol.CheckRunResult, error){}
		for i, ch := range c.Checks() {
			run := ch.Run
			e.CheckRuns[b.checks[i]] = func(ctx context.Context, _ *sdk.Host, p protocol.CheckRunParams) (protocol.CheckRunResult, error) {
				r := run(ctx, p.Config)
				out := protocol.CheckRunResult{OK: r.Status == inproc.CheckOK || r.Status == inproc.CheckInfo, Status: r.Status, Code: r.Code, Detail: r.Detail, Items: r.Items}
				if r.Data.Schema != "" || len(r.Data.Data) > 0 {
					data := protocol.FromPayload(r.Data)
					out.Data = &data
				}
				return out, nil
			}
		}
	}
	if r, ok := b.x.(inproc.Renderer); ok {
		e.Render = func(ev domain.Event) (string, bool) { return r.Render(context.Background(), ev) }
	}
	if d, ok := b.x.(extension.EventDescriber); ok {
		e.DescribeEvents = d.DescribeEvents
	}
	if a, ok := b.x.(inproc.Annotator); ok {
		e.Annotate = func(ctx context.Context, _ *sdk.Host, w domain.Work) ([]protocol.Annotation, error) {
			var out []protocol.Annotation
			for _, an := range a.Annotate(ctx, w) {
				out = append(out, protocol.Annotation{Name: an.Name, Value: an.Value})
			}
			return out, nil
		}
	}
	if a, ok := b.x.(inproc.Actor); ok {
		e.Actions = func(ctx context.Context, _ *sdk.Host, t extension.ActionTarget) ([]extension.Action, error) {
			var out []extension.Action
			seen := map[string]bool{}
			for _, p := range providers(a, t.Scope.ID) {
				actions, err := p.Actions(ctx, t)
				if err != nil {
					return nil, err
				}
				for _, act := range actions {
					if !seen[act.ID] {
						seen[act.ID] = true
						out = append(out, act)
					}
				}
			}
			return out, nil
		}
		e.Requests = func(ctx context.Context, _ *sdk.Host, t extension.ActionTarget) ([]extension.Request, error) {
			var out []extension.Request
			for _, p := range providers(a, t.Scope.ID) {
				rp, ok := p.(extension.RequestProvider)
				if !ok {
					continue
				}
				requests, err := rp.Requests(ctx, t)
				if err != nil {
					return nil, err
				}
				out = append(out, requests...)
			}
			return out, nil
		}
		// work.act names no provider: the call goes to the one offering
		// the action now, else to the scope's only provider, whose own
		// refusal (an answer to a closed question, say) says why, as the
		// host's call to a named in-process provider would.
		e.Act = func(ctx context.Context, _ *sdk.Host, c extension.ActionCall) (extension.ActionPlan, error) {
			ps := providers(a, c.Target.Scope.ID)
			for _, p := range ps {
				actions, err := p.Actions(ctx, c.Target)
				if err != nil {
					return extension.ActionPlan{}, err
				}
				for _, act := range actions {
					if act.ID == c.Action {
						return p.Invoke(ctx, c)
					}
				}
			}
			if len(ps) == 1 {
				return ps[0].Invoke(ctx, c)
			}
			return extension.ActionPlan{}, &extension.OperationError{Code: "unknown_action", Message: "no such action here"}
		}
	}
	if r, ok := b.x.(extension.RunLayerProvider); ok {
		e.RunLayer = func(ctx context.Context, _ *sdk.Host, req extension.RunEnvironmentRequest) (extension.RunLayer, error) {
			return r.RunLayer(ctx, req)
		}
	}
	if r, ok := b.x.(extension.RunEnvironment); ok {
		e.RunEnvironment = func(ctx context.Context, _ *sdk.Host, req extension.RunEnvironmentRequest) (map[string]string, error) {
			return r.RunEnvironment(ctx, req)
		}
	}
	if t, ok := b.x.(inproc.Targeter); ok {
		e.TargetResolvers = map[string]func(context.Context, *sdk.Host, domain.ID, string) (domain.CorrelationKey, []string, bool){}
		for kind, f := range t.Targets() {
			e.TargetResolvers[kind] = func(ctx context.Context, _ *sdk.Host, scope domain.ID, name string) (domain.CorrelationKey, []string, bool) {
				return f(ctx, scope, name)
			}
		}
	}
	if s, ok := b.x.(inproc.SegmentEnder); ok {
		e.SegmentEnded = func(ctx context.Context, _ *sdk.Host, execution domain.ID) { s.SegmentEnded(ctx, execution) }
	}
	if w, ok := b.x.(extension.WorkEraser); ok {
		e.WorkErased = func(ctx context.Context, _ *sdk.Host, erased extension.WorkErasure) ([]domain.CorrelationKey, error) {
			return w.EraseWork(ctx, erased)
		}
	}
}

// providers are an Actor's providers on a scope, in name order.
func providers(a inproc.Actor, scope domain.ID) []extension.ActionProvider {
	ps := a.Actions(scope)
	var out []extension.ActionProvider
	for _, n := range sortedKeys(ps) {
		out = append(out, ps[n])
	}
	return out
}

func (b *Bridge) registration() extension.Registration {
	if t, ok := b.x.(inproc.Tooled); ok {
		b.mu.Lock()
		started := b.started
		b.mu.Unlock()
		if started {
			return t.Registration()
		}
	}
	return extension.Registration{}
}

// operation is a declared operation whose handler is the started
// extension's, of the declared kind.
func (b *Bridge) operation(d protocol.OperationDecl) extension.Operation {
	find := func() (extension.Operation, error) {
		for _, op := range b.registration().Operations {
			if op.Name == d.Name {
				return op, nil
			}
		}
		return extension.Operation{}, extension.ErrUndeclared
	}
	out := extension.Operation{Name: d.Name, Summary: d.Summary, Input: d.Input, Guidance: d.Guidance, Wants: d.Wants, Serves: d.Serves, ReadOnly: d.ReadOnly, SecretOutput: d.SecretOutput, Answers: d.Answers}
	switch d.Kind {
	case protocol.OperationWait:
		out.Wait = func(ctx context.Context, a extension.Authority, in domain.Payload) (extension.WaitPlan, error) {
			op, err := find()
			if err != nil || op.Wait == nil {
				return extension.WaitPlan{}, errors.Join(err, extension.ErrUndeclared)
			}
			return op.Wait(ctx, a, in)
		}
	case protocol.OperationEmit:
		out.Emit = func(ctx context.Context, a extension.Authority, in domain.Payload) (extension.EmitPlan, error) {
			op, err := find()
			if err != nil || op.Emit == nil {
				return extension.EmitPlan{}, errors.Join(err, extension.ErrUndeclared)
			}
			return op.Emit(ctx, a, in)
		}
	default:
		out.Handler = func(ctx context.Context, a extension.Authority, in domain.Payload) (domain.Payload, error) {
			op, err := find()
			if err != nil || op.Handler == nil {
				return domain.Payload{}, errors.Join(err, extension.ErrUndeclared)
			}
			return op.Handler(ctx, a, in)
		}
	}
	return out
}

func (b *Bridge) validate(_ context.Context, p protocol.ValidateParams) error {
	ct, ok := b.types[p.Kind+"/"+p.Type]
	switch {
	case p.Kind == protocol.ValidateExecutor:
		if x, ok := b.ext.Executors[p.Type].(extension.ResourceConfigValidator); ok {
			return x.ValidateConfigWithResource(p.Config, p.SecretNames, p.Resource)
		}
		if x, ok := b.ext.Executors[p.Type].(interface {
			ValidateConfig(json.RawMessage, []string) error
		}); ok {
			return x.ValidateConfig(p.Config, p.SecretNames)
		}
		return nil
	case !ok:
		return nil
	case p.Kind == protocol.ValidateRoute && p.Binding != nil && ct.Binding != nil:
		return ct.Binding(p.Binding.Contract())
	case ct.Validate != nil:
		return ct.Validate(p.Config, p.SecretNames)
	}
	return nil
}

// describe is what a valid entry or route config sets up, by its config
// type's Describe.
func (b *Bridge) describe(p protocol.ValidateParams) []protocol.DescribeLine {
	ct, ok := b.types[p.Kind+"/"+p.Type]
	if !ok || ct.Describe == nil {
		return nil
	}
	var out []protocol.DescribeLine
	for _, e := range ct.Describe(p.Config) {
		out = append(out, protocol.DescribeLine{Name: e.Name, Detail: e.Detail})
	}
	return out
}

// bindings are the binding names a valid entry's config refers to, by its
// config type's Bindings.
func (b *Bridge) bindings(p protocol.ValidateParams) []string {
	ct, ok := b.types[p.Kind+"/"+p.Type]
	if !ok || ct.Bindings == nil {
		return nil
	}
	return ct.Bindings(p.Config)
}

// references are the operations and Work kinds a valid entry's config names,
// by its config type's References.
func (b *Bridge) references(p protocol.ValidateParams) []extension.ConfigReference {
	ct, ok := b.types[p.Kind+"/"+p.Type]
	if !ok || ct.References == nil {
		return nil
	}
	return ct.References(p.Config)
}

// entrySources are, by ingress entry type, the sources the extension would
// register for an entry, by its config type's Sources.
func (b *Bridge) entrySources() map[string]sdk.EntrySourcesFunc {
	out := map[string]sdk.EntrySourcesFunc{}
	for _, ct := range b.types {
		if ct.Kind != protocol.ValidateExtension || ct.Sources == nil {
			continue
		}
		out[ct.Type] = func(e protocol.ConfigEntry) ([]protocol.Source, error) {
			sources, err := ct.Sources(e)
			var wire []protocol.Source
			for _, s := range sources {
				wire = append(wire, protocol.FromSource(s))
			}
			return wire, err
		}
	}
	return out
}

// configure starts the extension unless it has started (retrying a
// failed Start), hands it the generation, and answers the sources it
// registers and the webhook paths it serves.
func (b *Bridge) configure(ctx context.Context, h *sdk.Host, p protocol.ConfigureParams) (protocol.ConfigureResult, error) {
	b.mu.Lock()
	b.dryRun = p.DryRun
	b.mu.Unlock()
	if err := b.start(ctx, h); err != nil {
		return protocol.ConfigureResult{}, err
	}
	if c, ok := b.x.(inproc.Configurer); ok {
		c.Configure(ctx, p)
	}
	var out protocol.ConfigureResult
	i, ok := b.x.(inproc.Ingester)
	if !ok {
		return out, nil
	}
	w, hooks := b.x.(inproc.Webhooker)
	b.mu.Lock()
	defer b.mu.Unlock()
	// A source declared as before keeps its registration, and is reconciled
	// as often as it asks to be now. One no longer declared is let go, as the
	// host does, so its name serves what is declared under it next.
	registered := b.sources
	b.sources = map[string]inproc.Source{}
	for _, s := range i.Sources() {
		if prior, ok := registered[s.Name]; ok && prior.Source == s.Source {
			s.Ingress = prior.Ingress
		}
		b.sources[s.Name] = s
		decl := protocol.SourceDecl{Name: s.Name, Source: protocol.FromSource(s.Source), IntervalSeconds: int(s.Interval / time.Second), PollIntervalSeconds: int(s.PollInterval / time.Second)}
		if s.Ingress != nil {
			for _, f := range s.Ingress.Spec().Families {
				decl.Families = append(decl.Families, protocol.EventFamily{Type: f.Type, ReDerivable: f.ReDerivable, Loss: f.Loss})
			}
		}
		out.Sources = append(out.Sources, decl)
		if rest, ok := strings.CutPrefix(s.Name, b.x.Name()+"/"); hooks && ok && w.Webhook(rest) != nil {
			out.WebhookPaths = append(out.WebhookPaths, "/"+s.Name)
		}
	}
	if p, ok := b.x.(inproc.WebhookPather); ok && hooks {
		for _, path := range p.WebhookPaths() {
			full := "/" + b.x.Name() + "/" + path
			if !slices.Contains(out.WebhookPaths, full) && w.Webhook(path) != nil {
				out.WebhookPaths = append(out.WebhookPaths, full)
			}
		}
	}
	return out, nil
}

// start starts the extension once: started is set only after Start
// succeeds, so a failed Start is retried by the next configure and the
// extension is never configured, registered or served unstarted.
func (b *Bridge) start(ctx context.Context, h *sdk.Host) error {
	b.startMu.Lock()
	defer b.startMu.Unlock()
	b.mu.Lock()
	started := b.started
	b.mu.Unlock()
	if started {
		return nil
	}
	if s, ok := b.x.(inproc.Starter); ok {
		if err := s.Start(ctx, b.host(h)); err != nil {
			return err
		}
	}
	b.mu.Lock()
	b.started = true
	b.mu.Unlock()
	return nil
}

// host is the inproc.Host the extension starts with, over the host's
// methods.
func (b *Bridge) host(h *sdk.Host) inproc.Host {
	// The directories come from the Host serving the call, not b.srv: the
	// server serves initialize and configure before Attach records it.
	host := inproc.Host{
		Store: storage.Retry(sdk.NewStore(h), storage.DefaultRetry),
		Now:   time.Now,
		Log:   b.log,
		Secrets: func(ctx context.Context, scope domain.ID, connection string, names []string) (map[string]string, error) {
			if connection == "" {
				return h.Secrets(ctx, scope, names...)
			}
			return h.ConnectionSecrets(ctx, scope, connection, names...)
		},
		BindingSecrets: func(ctx context.Context, scope domain.ID, binding string, names []string) (map[string]string, error) {
			return h.BindingSecrets(ctx, scope, binding, names...)
		},
		Kept: h,
		UnresolvedBindingSecrets: func(ctx context.Context, scope domain.ID, binding string, grants []string) ([]extension.UnresolvedSecret, error) {
			return h.UnresolvedBindingSecrets(ctx, scope, binding, grants...)
		},
		Report: b.report,
		Nudge:  func() {},
		// Sent apart from the caller: a package wakes its tasks from inside
		// configure, which the host is waiting on.
		WakeTask: func(task string) {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := h.WakeTask(ctx, taskName(b.x.Name(), task)); err != nil {
					b.log.Warn("task wake failed", "task", task, "error", err)
				}
			}()
		},
		StateDir:    h.StateDir(),
		ExecutorDir: h.ExecutorDir,
		DryRun:      b.isDryRun(),
		Artifacts:   sdk.NewArtifacts(h),
		// Rotated by size, as the daemon's own logs are.
		OpenLog: func(name string) (io.WriteCloser, error) {
			return sdk.OpenLog(filepath.Join(h.StateDir(), "logs", name+".jsonl"))
		},
		Deliver: func(ctx context.Context, source string, d extension.Delivery) error {
			_, err := h.Deliver(ctx, source, protocol.FromDelivery(d))
			return err
		},
		DeliverAdded: func(ctx context.Context, source string, d extension.Delivery) ([]domain.AcceptedEvent, []bool, error) {
			return h.DeliverAdded(ctx, source, protocol.FromDelivery(d))
		},
		Authorize: func(kind string, from, to domain.ID) error {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return h.Authorize(ctx, kind, from, to)
		},
		WaitTarget: func(ctx context.Context, scope domain.ID, kind, name string) (domain.CorrelationKey, []string, bool) {
			key, types, ok, err := h.WaitTarget(ctx, scope, kind, name)
			return key, types, ok && err == nil
		},
		WaitProgress: h.WaitProgress,
		Pending: func(ctx context.Context, work domain.ID) ([]inproc.PendingInput, error) {
			in, err := h.Pending(ctx, work)
			if err != nil {
				return nil, err
			}
			out := make([]inproc.PendingInput, 0, len(in))
			for _, p := range in {
				out = append(out, inproc.PendingInput{EventID: domain.ID(p.EventID), Sequence: p.Sequence, Type: p.Type, Binding: p.Binding, Unrouted: p.Unrouted})
			}
			return out, nil
		},
		Retry: func(ctx context.Context, work domain.ID) (inproc.RetryStatus, bool, error) {
			r, err := h.Retry(ctx, work)
			if err != nil || r == nil {
				return inproc.RetryStatus{}, false, err
			}
			out := inproc.RetryStatus{Execution: domain.ID(r.ExecutionID), Failures: r.Failures, Blocked: r.Blocked, Exhausted: r.Exhausted}
			if r.EligibleAt != nil {
				out.EligibleAt = *r.EligibleAt
			}
			return out, true, nil
		},
		Hold: func(ctx context.Context, work domain.ID) (inproc.HoldStatus, bool, error) {
			r, err := h.Hold(ctx, work)
			if err != nil || r == nil {
				return inproc.HoldStatus{}, false, err
			}
			out := inproc.HoldStatus{Kind: r.Kind, Reason: r.Reason, At: r.At, ReasonCode: r.ReasonCode, Detail: r.Detail}
			if r.Until != nil {
				out.Until = *r.Until
			}
			if r.ResetsAt != nil {
				out.ResetsAt = *r.ResetsAt
			}
			return out, true, nil
		},
		StartDelay: func(ctx context.Context, work domain.ID) (inproc.StartDelay, bool, error) {
			r, err := h.StartDelay(ctx, work)
			if err != nil || r == nil {
				return inproc.StartDelay{}, false, err
			}
			return inproc.StartDelay{Code: r.Code, Queued: r.Queued}, true, nil
		},
		SettleHold: h.SettleHold,
		Act:        h.Act,
		Actions:    h.Actions,
		Requests:   h.Requests,
		Capture: func(ctx context.Context, scope, name string, at time.Time, props map[string]any) error {
			return h.Capture(ctx, domain.ID(scope), name, at, props)
		},
	}
	b.services(&host, h)
	return host
}

// report logs the code the extension reports, unless it is the one it
// reported last. An extension reports on every pass, and the host empties the
// log when it is full, so repeats would push out what is logged once.
func (b *Bridge) report(code string) {
	b.reportMu.Lock()
	defer b.reportMu.Unlock()
	if code == b.reported {
		return
	}
	b.reported = code
	if code != "" {
		b.log.Warn("extension report", "code", code)
	}
}

func (b *Bridge) isDryRun() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dryRun
}

// taskResult is a plan on the wire; the zero plan keeps the declared interval.
func taskResult(p inproc.TaskPlan) protocol.TaskRunResult {
	var out protocol.TaskRunResult
	if !p.Next.IsZero() {
		next := p.Next
		out.NextRunAt = &next
	}
	if len(p.Families) > 0 || p.Work {
		out.Wake = &protocol.TaskWake{Families: slices.Clone(p.Families), Work: p.Work}
	}
	out.Idle = p.Idle && out.NextRunAt == nil
	return out
}

// taskName is a task's declared name: a package's tasks are named after
// it, so one named otherwise is prefixed with the package's name.
func taskName(pkg, task string) string {
	if task == pkg || strings.HasPrefix(task, pkg+"-") {
		return task
	}
	return pkg + "-" + strings.ReplaceAll(task, "_", "-")
}

func appendType(ts []protocol.TypeDecl, t string) []protocol.TypeDecl {
	for _, x := range ts {
		if x.Type == t {
			return ts
		}
	}
	return append(ts, protocol.TypeDecl{Type: t})
}

func hasExtension(xs []protocol.ExtensionDecl, t string) bool {
	for _, x := range xs {
		if x.Type == t {
			return true
		}
	}
	return false
}

func hasRoute(rs []protocol.RouteDecl, h string) bool {
	for _, r := range rs {
		if r.Handler == h {
			return true
		}
	}
	return false
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
