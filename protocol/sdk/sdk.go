// Package sdk is the minimal extension-side runtime of protocol version 1
// (07-02): it serves the public Go contracts (extension.Ingress, Executor,
// RouteHandler, Operation and the optional executor controls) over the
// protocol and gives the extension a Host client for the scoped
// extension-to-host methods. An external extension written against it passes
// the same conformance suites as an in-process one, because the host adapts
// the wire back onto the same interfaces.
//
// 07-03 gave it its shape (provisional): one Extension field per manifest
// surface, Host for the scoped extension-to-host methods, Store
// (storage.Store over the host) and Artifacts (storage.Artifacts over the
// host) so in-process code runs unchanged, and PackageCommand for packaging.
// New and its registrations (declare.go) fill those fields and derive the
// manifest from them, so each surface is declared once.
// The guide is site/src/content/docs/architecture/extension-packaging.md.
package sdk

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
)

// RecurrenceFunc mirrors the host's calendar recurrence callback.
type RecurrenceFunc func(spec []byte, fired domain.Timer, now time.Time) (*domain.Event, *domain.Timer, error)

// Upcaster upgrades a payload of one schema base from version `from` to
// from+1. The SDK chains upcasters up to the manifest's current version
// before handing an older persisted payload to extension code.
type Upcaster func(from int, data json.RawMessage) (json.RawMessage, error)

// Extension is what an extension process serves. Only the surfaces its
// manifest declares are reachable; the host refuses the rest.
type Extension struct {
	Manifest protocol.Manifest
	// Migrate upgrades the extension's own KV namespaces from the stored
	// layout version to Manifest.KVVersion with precondition-guarded
	// kv.commit batches. It must be idempotent: a crash mid-migration is
	// retried at the next start.
	Migrate func(ctx context.Context, h *Host, from, to int) error
	// Configure applies a configuration generation and returns the ingress
	// sources and webhook paths the extension registers.
	Configure func(ctx context.Context, h *Host, p protocol.ConfigureParams) (protocol.ConfigureResult, error)
	// Ingress returns the adapter of a registered source by name.
	Ingress    func(name string) (extension.Ingress, bool)
	Routes     map[string]extension.RouteHandler
	Operations []extension.Operation
	Filter     func(filter domain.Payload, event domain.Event) bool
	// Gate decides on calls of other extensions' operations
	// (extension.Gate; Manifest.Provides.OperationGate).
	Gate extension.Gate
	// Start answers work.admit (extension.StartGate;
	// Manifest.Provides.StartGate).
	Start       extension.StartGate
	Executors   map[string]extension.Executor
	Recurrences map[string]RecurrenceFunc
	Triggers    map[string]func([]domain.Event) int
	Tasks       map[string]func(ctx context.Context, h *Host) error
	// TaskPlans are tasks that say when they next have something to do. A
	// name here is served instead of the same name in Tasks.
	TaskPlans map[string]func(ctx context.Context, h *Host) (protocol.TaskRunResult, error)
	Checks    map[string]func(ctx context.Context, h *Host, deep bool) (string, error)
	// Probes are the read-only setup probes the extension offers
	// (Manifest.Provides.Probes), served through probe.serve.
	Probes []extension.SetupProbe
	// CheckRuns are checks that read the host's view of the configuration
	// (p.Config) or report a status, code and items of their own. A name in
	// both maps runs from CheckRuns.
	CheckRuns map[string]func(ctx context.Context, h *Host, p protocol.CheckRunParams) (protocol.CheckRunResult, error)
	Render    func(domain.Event) (string, bool)
	// DescribeEvents says what Events of the extension's own families are to a
	// person reading a Work's history (Manifest.Provides.DescribeEvents;
	// extension.EventDescriber).
	DescribeEvents func(ctx context.Context, work domain.Work, events []domain.Event) (map[domain.ID]extension.EventDescription, error)
	// TargetResolvers resolve the wait target kinds the extension declares
	// (Manifest.Provides.Targets; inproc.Targeter): the correlation key and
	// Event types, of its own families, that end the target named in scope.
	TargetResolvers map[string]func(ctx context.Context, h *Host, scope domain.ID, name string) (domain.CorrelationKey, []string, bool)
	// SegmentEnded is told an execution's container segment ended
	// (Manifest.Provides.SegmentEnd; inproc.SegmentEnder).
	SegmentEnded func(ctx context.Context, h *Host, execution domain.ID)
	// WorkErased takes the words out of what the extension keeps of ended
	// Work an operator had erased (Manifest.Provides.WorkErased;
	// extension.WorkEraser), and returns the keys of its Events about the
	// Work that no Work owns. An error has the host tell it again later.
	WorkErased func(ctx context.Context, h *Host, e extension.WorkErasure) (eventsOn []domain.CorrelationKey, err error)
	// Upcasters by schema base name.
	Upcasters map[string]Upcaster

	// Surfaces adapted in 07-03.

	// Validate checks one opaque config object of a declared connection,
	// extension, route, executor or resource type (the config.Registry
	// validators). A nil Validate accepts every object of a declared type.
	// Return an error to refuse; the host reports only that the object is
	// invalid, never the message.
	Validate func(ctx context.Context, p protocol.ValidateParams) error
	// Describe says what a valid extension entry or route config sets up,
	// for the operator's view of the config (protocol.ValidateResult): it
	// is asked after Validate accepts an object of kind extension or route.
	Describe func(p protocol.ValidateParams) []protocol.DescribeLine
	// WorkKinds, for a route handler that binds child Work, are the kinds
	// a valid route config binds, each with what it is for
	// (protocol.ValidateResult.WorkKinds): a binding may be granted a kind
	// only when an enabled route binds it, and an asking agent is shown
	// the description. It is asked after Validate accepts an object of
	// kind route.
	WorkKinds func(p protocol.ValidateParams) []protocol.WorkKind
	// Bindings, for an extension entry type whose config names bindings,
	// are the binding names a valid entry's config refers to
	// (protocol.ValidateResult.Bindings): config check refuses a name the
	// entry's scope has no enabled binding of. It is asked after Validate
	// accepts an object of kind extension.
	Bindings func(p protocol.ValidateParams) []string
	// References, for an extension entry type whose config names other
	// extensions' operations or Work kinds, are those a valid entry's
	// config names (protocol.ValidateResult.References): config check
	// refuses an exact operation nothing registers, and warns about a
	// prefix or a kind that matches nothing. It is asked after Validate
	// accepts an object of kind extension.
	References func(p protocol.ValidateParams) []extension.ConfigReference
	// Sources, by ingress entry type, say which sources Configure would
	// declare for an entry (EntrySources).
	Sources map[string]EntrySourcesFunc
	// EntryTypes are the extension entry types whose config declares
	// toolbelt operations, by type (EntryOperations).
	EntryTypes map[string]EntryType
	// Webhooks returns the handler of a webhook path the last configure
	// registered. The handler verifies the request and pushes through
	// Host.Deliver before writing a 2xx status.
	Webhooks func(path string) (http.Handler, bool)
	// Addresses say where outside services send what the entries of the
	// last configure take, and who is connected (manifest addresses;
	// extension.AddressProvider). An address marked Secret goes without its
	// path, which RevealAddress (extension.AddressRevealer) answers when an
	// admin asks for that one: it resolves that entry's secrets and no
	// other, and needs setting only when an address is secret.
	Addresses     func(ctx context.Context, h *Host) ([]extension.DeliveryAddress, error)
	RevealAddress func(ctx context.Context, h *Host, source, name string) (string, error)
	// Choices lists what a field of an entry's config can name, as the
	// outside service has it now (manifest extensions[].choices;
	// extension.ChoiceProvider). Return an *extension.OperationError when
	// the service refuses or can't be reached, never an empty list.
	Choices func(ctx context.Context, h *Host, q extension.ChoiceQuery) (extension.ChoiceList, error)
	// StartSignIn, CompleteSignIn, SignIns and ForgetSignIn serve the
	// sign-ins the manifest declares (sign_ins; extension.SignInProvider,
	// Extension.SignIn). Keep what a sign-in gave with Host.KeepSecret, and
	// return an *extension.OperationError for a refusal the person should
	// read.
	StartSignIn    func(ctx context.Context, h *Host, s extension.SignInStart) (extension.SignInPage, error)
	CompleteSignIn func(ctx context.Context, h *Host, r extension.SignInReturn) (extension.SignIn, error)
	SignIns        func(ctx context.Context, h *Host) ([]extension.SignIn, error)
	ForgetSignIn   func(ctx context.Context, h *Host, name string) error
	// Providers are resource providers by declared type.
	Providers map[string]extension.ResourceProvider
	// Sandboxes are process sandbox providers by declared type (manifest
	// sandboxes).
	Sandboxes map[string]extension.SandboxProvider
	// Containers are container providers by declared type (manifest
	// containers). One declared with forward implements
	// extension.ContainerForwarder, one declared with place
	// extension.ContainerPlacer, one declared with collect
	// extension.ContainerCollector, one declared with reattach
	// extension.ContainerReattacher, and one declared with deliver_forward
	// extension.ContainerForwardDeliverer.
	Containers map[string]extension.ContainerProvider
	// Tunnels are tunnel providers by declared type (manifest tunnels),
	// served through tunnel.run.
	Tunnels map[string]extension.TunnelProvider
	// BackupDestinations are backup destinations by declared type (manifest
	// backup_destinations), served through backup_destination.*; one that
	// is also an extension.BackupPruner, for a type declared with prune,
	// serves backup_destination.stored and backup_destination.delete.
	BackupDestinations map[string]extension.BackupDestination
	backups            backupUploads
	// Verifiers are credential verifiers by declared type (manifest
	// verifiers), served through credential.verify.
	Verifiers map[string]extension.CredentialVerifier
	// Secrets are secret providers by declared scheme (manifest
	// secret_schemes), served through secret.serve; one that is also an
	// extension.SecretWriter, for a scheme declared writable, serves
	// secret.store and secret.delete.
	Secrets map[string]extension.SecretProvider
	// Exporter receives telemetry batches (manifest exporters) and is shut
	// down with the extension.
	Exporter observability.Exporter
	// Metrics receives each collection of the host's meter (permission
	// telemetry.metrics).
	Metrics observability.MetricExporter
	// Traces receives the host's finished spans, in batches (permission
	// telemetry.traces).
	Traces observability.SpanExporter
	// Sink receives every named telemetry event the host records, from
	// every scope (permission telemetry.sink). Write them with
	// Host.Capture (permission telemetry.capture).
	Sink func(ctx context.Context, h *Host, e protocol.TelemetryEvent) error
	// RunEnvironment contributes an environment layer to a run of a Work in
	// a scope that uses the extension (manifest run_environment).
	RunEnvironment func(ctx context.Context, h *Host, r extension.RunEnvironmentRequest) (map[string]string, error)
	// RunLayer, when set, is asked instead of RunEnvironment, and its
	// layer can carry files for the host to write into the run
	// (extension.RunLayer) as well as environment variables.
	RunLayer func(ctx context.Context, h *Host, r extension.RunEnvironmentRequest) (extension.RunLayer, error)
	// Annotate contributes Work annotations (manifest annotate).
	Annotate func(ctx context.Context, h *Host, w domain.Work) ([]protocol.Annotation, error)
	// Actions lists the actions available on a target now and Act
	// authorises one invocation (manifest actions; extension.ActionProvider).
	// Act refuses with *extension.OperationError, which reaches the caller
	// verbatim.
	Actions func(ctx context.Context, h *Host, t extension.ActionTarget) ([]extension.Action, error)
	Act     func(ctx context.Context, h *Host, c extension.ActionCall) (extension.ActionPlan, error)
	// Requests reports the requests the actions answer on a target, open
	// and settled, with who may answer each (manifest actions;
	// extension.RequestProvider). Optional: without it none are reported.
	Requests func(ctx context.Context, h *Host, t extension.ActionTarget) ([]extension.Request, error)
	// Panels returns the panels to show on a target now (manifest panels;
	// extension.PanelProvider). Their buttons name Actions' IDs.
	Panels func(ctx context.Context, h *Host, t extension.ActionTarget) ([]extension.Panel, error)
	// ConfigCandidate says what a Work proposes for the operator to review
	// and apply (manifest config_candidate, permission config.read;
	// extension.ConfigCandidate): storage.ErrNotFound for a Work with
	// nothing proposed. Its handles are ones Host.ConfigBase and
	// Host.ConfigEdit returned.
	ConfigCandidate func(ctx context.Context, h *Host, w domain.Work) (extension.Candidate, error)
	// Setups are `open-conduit init <type>` flows by declared setup type.
	Setups map[string]extension.Setup
}

// Server is one served connection.
type Server struct {
	ext   *Extension
	conn  *jsonrpc.Conn
	host  *Host
	state string
	// executors are the declared executors' state directories
	// (protocol.InitializeParams.ExecutorDirs).
	executors map[string]string
	// resources are the declared resource types' state directories and
	// configDir the config file's directory
	// (protocol.InitializeParams.ResourceDirs and ConfigDir).
	resources map[string]string
	configDir string
	// containers are the declared container types' state directories and
	// containerHost the host's container label
	// (protocol.InitializeParams.ContainerDirs and ContainerHost).
	containers    map[string]string
	containerHost string
	// containerFormer are the host's former container labels
	// (protocol.InitializeParams.ContainerFormerHosts).
	containerFormer []string

	mu       sync.Mutex
	ready    bool
	draining bool
	handles  map[string]extension.RunHandle
	commits  map[string]func(extension.Emitted) (extension.EmitCommit, error)
	order    []string
}

// Serve runs ext on the process's stdin and stdout until the host closes
// stdin (a host crash also ends here: an extension never outlives its host).
// os.Stdout is moved to stderr first, so a stray print in extension code
// cannot corrupt the protocol stream.
func Serve(ext *Extension) error {
	out := os.Stdout
	os.Stdout = os.Stderr
	s := NewServer(ext, os.Stdin, out)
	<-s.Done()
	return nil
}

// NewServer serves ext on r/w (used by Serve and by in-process pipe tests).
func NewServer(ext *Extension, r io.Reader, w io.Writer) *Server {
	s := &Server{ext: ext, handles: map[string]extension.RunHandle{}, commits: map[string]func(extension.Emitted) (extension.EmitCommit, error){}}
	// The connection starts reading at once, so a request can arrive
	// before s.conn and s.host are set. Each request waits for them: a
	// handler that ran first would see a nil Host and crash the process.
	built := make(chan struct{})
	s.conn = jsonrpc.NewConn(r, w, func(ctx context.Context, method string, raw json.RawMessage) (any, error) {
		<-built
		return s.handle(ctx, method, raw)
	}, jsonrpc.Options{Lane: protocol.LaneOf, OnUnauthored: func(method string, err error) {
		// The host sees only "internal"; the reason stays in this
		// process's log, which the host keeps as the extension's log. The
		// time is what matches it to the host's own line about the call.
		fmt.Fprintf(os.Stderr, "%s open-conduit extension: %s failed: %v\n", time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), method, err)
	}})
	s.host = &Host{conn: s.conn, srv: s}
	// A provider that makes resources at sites reaches them later through
	// the host (site.run naming the site).
	for typ, p := range ext.Providers {
		if u, ok := p.(extension.ResourceSiteUser); ok {
			u.UseSites(func(_ context.Context, id string) (extension.Site, error) {
				return &site{conn: s.conn, typ: typ, id: id}, nil
			})
		}
	}
	close(built)
	return s
}

// Done is closed when the connection ends.
func (s *Server) Done() <-chan struct{} { return s.conn.Done() }

// Host returns the client for extension-to-host calls.
func (s *Server) Host() *Host { return s.host }

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func notFound(method string) error {
	return protocol.Errorf(protocol.CodeMethodNotFound, "no such method "+method)
}

type hostKey struct{}

// HostFrom returns the Host of the connection serving ctx's request, so an
// operation handler or adapter can call the host while it serves.
func HostFrom(ctx context.Context) *Host {
	h, _ := ctx.Value(hostKey{}).(*Host)
	return h
}

func (s *Server) handle(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	ctx = context.WithValue(ctx, hostKey{}, s.host)
	if method == "initialize" {
		return s.initialize(raw)
	}
	s.mu.Lock()
	ready, draining := s.ready, s.draining
	s.mu.Unlock()
	if !ready {
		return nil, protocol.Errorf(protocol.CodeInvalid, "initialize first")
	}
	if draining {
		return nil, protocol.Errorf(protocol.CodeShuttingDown, "shutting down")
	}
	switch method {
	case "configure":
		return s.configure(ctx, raw)
	case "shutdown":
		s.mu.Lock()
		s.draining = true
		s.mu.Unlock()
		if s.ext.Exporter != nil {
			_ = s.ext.Exporter.Shutdown(ctx)
		}
		return struct{}{}, nil
	case "ingress.push", "ingress.reconcile":
		return s.ingress(ctx, method, raw)
	case "telemetry.sink":
		var p protocol.TelemetryEvent
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.Sink == nil {
			return nil, notFound(method)
		}
		return struct{}{}, s.ext.Sink(ctx, s.host, p)
	case "route.match":
		var p protocol.RouteMatchParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		h, ok := s.ext.Routes[p.Handler]
		if !ok {
			return nil, notFound(method)
		}
		in := p.Input.Extension()
		var err error
		if in.Event.Event.Data, err = s.Upcast(in.Event.Event.Data); err != nil {
			return nil, err
		}
		d, err := h.Match(ctx, in)
		if err != nil {
			return nil, err
		}
		return protocol.FromRouteDecision(d), nil
	case "route.samples":
		var p protocol.RouteSamplesParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		h, ok := s.ext.Routes[p.Handler]
		if !ok {
			return nil, notFound(method)
		}
		out := protocol.RouteSamplesResult{Samples: []protocol.RouteSample{}}
		if sampler, ok := h.(extension.RouteSampler); ok {
			for _, x := range sampler.Samples(ctx, extension.SampleInput{Scope: p.Scope.Domain(), Route: p.Route.Domain(), Now: p.Now}) {
				out.Samples = append(out.Samples, protocol.FromRouteSample(x))
			}
		}
		return out, nil
	case "work_kind.trigger":
		var p protocol.WorkKindTriggerParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		f, ok := s.ext.Triggers[p.Kind]
		if !ok {
			return nil, notFound(method)
		}
		events, err := s.upcastEvents(protocol.ToEvents(p.Inputs))
		if err != nil {
			return nil, err
		}
		return protocol.WorkKindTriggerResult{Index: f(events)}, nil
	case "recurrence.next":
		var p protocol.RecurrenceNextParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		f, ok := s.ext.Recurrences[p.Kind]
		if !ok {
			return nil, notFound(method)
		}
		occ, next, err := f(p.Spec, p.Fired.Domain(), p.Now)
		if err != nil {
			return nil, err
		}
		var out protocol.RecurrenceNextResult
		if occ != nil {
			e := protocol.FromEvent(*occ)
			out.Occurrence = &e
		}
		if next != nil {
			t := protocol.FromTimer(*next)
			out.Next = &t
		}
		return out, nil
	case "dependency.filter":
		var p protocol.DependencyFilterParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.Filter == nil {
			return nil, notFound(method)
		}
		e := p.Event.Domain()
		var err error
		if e.Data, err = s.Upcast(e.Data); err != nil {
			return nil, err
		}
		return protocol.DependencyFilterResult{Match: s.ext.Filter(p.Filter.Domain(), e)}, nil
	case "operation.call", "operation.wait", "operation.emit":
		return s.operation(ctx, method, raw)
	case "operation.gate":
		var p protocol.OperationGateParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.Gate == nil {
			return nil, notFound(method)
		}
		plan, err := s.ext.Gate(ctx, p.Authority.Extension(), extension.GateCall{Operation: p.Operation, Owner: p.Owner, Input: p.Input.Domain(), Capability: p.Capability, Wants: p.Wants})
		if err != nil {
			return nil, err
		}
		var out protocol.OperationGateResult
		if plan != nil {
			w := protocol.FromWaitPlan(*plan)
			out.Wait = &w
		}
		return out, nil
	case "work.admit":
		var p protocol.WorkAdmitParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.Start == nil {
			return nil, notFound(method)
		}
		hold, err := s.ext.Start(ctx, extension.StartCall{Work: p.Work.Domain(), Binding: p.Binding, Event: p.Event.Domain()})
		if err != nil {
			return nil, err
		}
		var out protocol.WorkAdmitResult
		if hold != nil {
			out.Hold = &protocol.StartHold{Reason: hold.Reason}
		}
		return out, nil
	case "emit.commit":
		var p protocol.EmitCommitParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		// The commit stays callable: the host may ask again when its
		// transaction aborts and runs again (storage.Retry), possibly
		// over a different acceptance. It is dropped oldest first below.
		s.mu.Lock()
		f := s.commits[p.CommitID]
		s.mu.Unlock()
		if f == nil {
			return nil, protocol.Errorf(protocol.CodeNotFound, "unknown commit")
		}
		c, err := f(p.Emitted.Extension())
		if err != nil {
			return nil, err
		}
		return protocol.FromEmitCommit(c), nil
	case "target.resolve":
		var p protocol.TargetResolveParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		f, ok := s.ext.TargetResolvers[p.Kind]
		if !ok {
			return nil, notFound(method)
		}
		key, types, found := f(ctx, s.host, domain.ID(p.ScopeID), p.Name)
		if !found {
			return protocol.TargetResolveResult{}, nil
		}
		return protocol.TargetResolveResult{Key: protocol.FromKey(key), Types: types, OK: true}, nil
	case "segment.ended":
		var p protocol.SegmentEndedParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.SegmentEnded == nil {
			return nil, notFound(method)
		}
		s.ext.SegmentEnded(ctx, s.host, domain.ID(p.ExecutionID))
		return struct{}{}, nil
	case "work.erased":
		var p protocol.WorkErasedParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.WorkErased == nil {
			return nil, notFound(method)
		}
		eventsOn, err := s.ext.WorkErased(ctx, s.host, p.Extension())
		var out protocol.WorkErasedResult
		for _, k := range eventsOn {
			out.EventsOn = append(out.EventsOn, protocol.FromKey(k))
		}
		return out, err
	case "event.render":
		var p protocol.EventRenderParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.Render == nil {
			return nil, notFound(method)
		}
		e := p.Event.Domain()
		var err error
		if e.Data, err = s.Upcast(e.Data); err != nil {
			return nil, err
		}
		text, ok := s.ext.Render(e)
		return protocol.EventRenderResult{Text: text, OK: ok}, nil
	case "event.describe":
		var p protocol.EventDescribeParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.DescribeEvents == nil {
			return nil, notFound(method)
		}
		events := make([]domain.Event, 0, len(p.Events))
		for _, w := range p.Events {
			e := w.Domain()
			var err error
			if e.Data, err = s.Upcast(e.Data); err != nil {
				return nil, err
			}
			events = append(events, e)
		}
		ds, err := s.ext.DescribeEvents(ctx, p.Work.Domain(), events)
		if err != nil {
			return nil, err
		}
		return protocol.EventDescribeResult{Descriptions: protocol.FromDescriptions(events, ds)}, nil
	case "task.run":
		var p protocol.TaskRunParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if plan, ok := s.ext.TaskPlans[p.Task]; ok {
			return plan(ctx, s.host)
		}
		f, ok := s.ext.Tasks[p.Task]
		if !ok {
			return nil, notFound(method)
		}
		return protocol.TaskRunResult{}, f(ctx, s.host)
	case "check.run":
		var p protocol.CheckRunParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if run, ok := s.ext.CheckRuns[p.Check]; ok {
			return run(ctx, s.host, p)
		}
		f, ok := s.ext.Checks[p.Check]
		if !ok {
			return nil, notFound(method)
		}
		detail, err := f(ctx, s.host, p.Deep)
		if err != nil {
			return protocol.CheckRunResult{OK: false, Detail: detail}, nil
		}
		return protocol.CheckRunResult{OK: true, Detail: detail}, nil
	}
	if len(method) > 9 && method[:9] == "executor." {
		return s.executor(ctx, method, raw)
	}
	// surface refuses what it doesn't know, so a new method is added there
	// and not listed here as well.
	return s.surface(ctx, method, raw)
}

func (s *Server) initialize(raw json.RawMessage) (any, error) {
	var p protocol.InitializeParams
	if err := jsonrpc.Params(raw, &p); err != nil {
		return nil, err
	}
	v, err := protocol.Negotiate(p.ProtocolVersions, s.ext.Manifest.Protocol)
	if err != nil {
		return nil, protocol.Errorf(protocol.CodeUnsupportedVersion, "no common protocol version")
	}
	manifest, err := json.Marshal(s.ext.Manifest)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.ready, s.state, s.executors, s.resources, s.configDir = true, p.StateDir, p.ExecutorDirs, p.ResourceDirs, p.ConfigDir
	s.containers, s.containerHost, s.containerFormer = p.ContainerDirs, p.ContainerHost, append([]string(nil), p.ContainerFormerHosts...)
	s.mu.Unlock()
	return protocol.InitializeResult{ProtocolVersion: v, Manifest: manifest}, nil
}

// ExecutorDir is the state directory the host named at initialize for one
// of the extension's executors ("" when it named none).
func (s *Server) ExecutorDir(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.executors[name]
}

// ResourceDir is the state directory the host named at initialize for one
// of the extension's resource provider types ("" when it named none).
func (s *Server) ResourceDir(typ string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resources[typ]
}

// ContainerDir is the state directory the host named at initialize for one
// of the extension's container provider types ("" when it named none).
func (s *Server) ContainerDir(typ string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.containers[typ]
}

// ContainerHost is the host's container label the host named at initialize
// (extension.ContainerLabelHost; "" when it named none).
func (s *Server) ContainerHost() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.containerHost
}

// ContainerFormerHosts are the labels the host made containers under before
// and named at initialize (protocol.InitializeParams.ContainerFormerHosts):
// a container carrying one is the host's too, but no new one is labelled
// with one.
func (s *Server) ContainerFormerHosts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.containerFormer...)
}

// ConfigDir is the directory of the operator's config file the host named
// at initialize, against which a relative path in a config object resolves
// ("" for none).
func (s *Server) ConfigDir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configDir
}

// StateDir is the private state directory the host gave at initialize.
func (s *Server) StateDir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *Server) configure(ctx context.Context, raw json.RawMessage) (any, error) {
	var p protocol.ConfigureParams
	if err := jsonrpc.Params(raw, &p); err != nil {
		return nil, err
	}
	if p.KV.Stored < p.KV.Declared {
		if s.ext.Migrate == nil && p.KV.Stored != 0 {
			return nil, protocol.Errorf(protocol.CodeUnsupported, "no KV migration")
		}
		if s.ext.Migrate != nil {
			if err := s.ext.Migrate(ctx, s.host, p.KV.Stored, p.KV.Declared); err != nil {
				return nil, err
			}
		}
	}
	out := protocol.ConfigureResult{}
	if s.ext.Configure != nil {
		var err error
		if out, err = s.ext.Configure(ctx, s.host, p); err != nil {
			return nil, err
		}
	}
	out.KVVersion = s.ext.Manifest.KVVersion
	return out, nil
}

func (s *Server) ingress(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	if s.ext.Ingress == nil {
		return nil, notFound(method)
	}
	if method == "ingress.push" {
		var p protocol.IngressPushParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		in, ok := s.ext.Ingress(p.Name)
		if !ok {
			return nil, protocol.Errorf(protocol.CodeNotFound, "unknown source")
		}
		r, err := in.Push(ctx, p.Source.Extension(), p.Delivery.Extension())
		if err != nil {
			return nil, err
		}
		return protocol.FromPushResult(r), nil
	}
	var p protocol.IngressReconcileParams
	if err := jsonrpc.Params(raw, &p); err != nil {
		return nil, err
	}
	in, ok := s.ext.Ingress(p.Name)
	if !ok {
		return nil, protocol.Errorf(protocol.CodeNotFound, "unknown source")
	}
	snap, err := in.Reconcile(ctx, p.Scan.Extension())
	if err != nil {
		return nil, err
	}
	return protocol.FromSnapshot(snap), nil
}

// entryOperation serves a call of an entry operation: only of an
// operation the entry's config, as the host sent it, declares under the
// name called, and only through the entry type's Serve (operation.call) or
// Wait (operation.wait, for one of kind extension.EntryKindWait).
func (s *Server) entryOperation(ctx context.Context, method string, p protocol.OperationParams) (any, error) {
	e := p.Entry
	t, ok := s.ext.EntryTypes[e.Type]
	if method != "operation.call" && method != "operation.wait" || !ok || t.Declared == nil {
		return nil, protocol.Errorf(protocol.CodeUndeclared, "unknown operation")
	}
	decls, err := t.Declared(e.Config)
	if err != nil {
		return nil, protocol.Errorf(protocol.CodeUndeclared, "unknown operation")
	}
	i := slices.IndexFunc(decls, func(d extension.EntryOperationDecl) bool { return d.Name == e.Operation })
	if i < 0 || p.Operation != extension.EntryOperationName(s.ext.Manifest.Name, e.Name, e.Operation) {
		return nil, protocol.Errorf(protocol.CodeUndeclared, "unknown operation")
	}
	ctx = extension.WithCallRequestID(ctx, p.RequestID)
	call := EntryCall{Type: e.Type, Entry: e.Name, Config: e.Config, Operation: decls[i], Authority: p.Authority.Extension(), Input: p.Input.Domain()}
	if wait := decls[i].Kind == extension.EntryKindWait; wait != (method == "operation.wait") || wait && t.Wait == nil || !wait && t.Serve == nil {
		return nil, protocol.Errorf(protocol.CodeUndeclared, "operation kind mismatch")
	}
	if method == "operation.wait" {
		plan, err := t.Wait(ctx, s.host, call)
		if err != nil {
			return nil, err
		}
		return protocol.FromWaitPlan(plan), nil
	}
	out, err := t.Serve(ctx, s.host, call)
	if err != nil {
		return nil, err
	}
	return protocol.OperationResult{Output: protocol.FromPayload(out)}, nil
}

func (s *Server) operation(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	var p protocol.OperationParams
	if err := jsonrpc.Params(raw, &p); err != nil {
		return nil, err
	}
	if p.Entry != nil {
		return s.entryOperation(ctx, method, p)
	}
	var op *extension.Operation
	for i := range s.ext.Operations {
		if s.ext.Operations[i].Name == p.Operation {
			op = &s.ext.Operations[i]
		}
	}
	if op == nil {
		return nil, protocol.Errorf(protocol.CodeUndeclared, "unknown operation")
	}
	ctx = extension.WithCallRequestID(ctx, p.RequestID)
	a, in := p.Authority.Extension(), p.Input.Domain()
	switch {
	case method == "operation.call" && op.Handler != nil:
		out, err := op.Handler(ctx, a, in)
		if err != nil {
			return nil, err
		}
		return protocol.OperationResult{Output: protocol.FromPayload(out)}, nil
	case method == "operation.wait" && op.Wait != nil:
		plan, err := op.Wait(ctx, a, in)
		if err != nil {
			return nil, err
		}
		return protocol.FromWaitPlan(plan), nil
	case method == "operation.emit" && op.Emit != nil:
		plan, err := op.Emit(ctx, a, in)
		if err != nil {
			return nil, err
		}
		out := protocol.EmitPlan{Event: protocol.FromEvent(plan.Event), Cause: string(plan.Cause), Once: plan.Once}
		if plan.Commit != nil {
			out.CommitID = newID()
			s.mu.Lock()
			s.commits[out.CommitID] = plan.Commit
			s.order = append(s.order, out.CommitID)
			// Commits are dropped oldest first, whether the host called
			// them or never did (its transaction failed before acceptance).
			for len(s.order) > 1024 {
				delete(s.commits, s.order[0])
				s.order = s.order[1:]
			}
			s.mu.Unlock()
		}
		return out, nil
	}
	return nil, protocol.Errorf(protocol.CodeUndeclared, "operation kind mismatch")
}

func (s *Server) executor(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "executor.run", "executor.recover", "executor.resume":
		var p protocol.ExecutorRunParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		e, ok := s.ext.Executors[p.Executor]
		if !ok {
			return nil, notFound(method)
		}
		r := p.Request.Extension()
		var err error
		if r.Trigger.Data, err = s.Upcast(r.Trigger.Data); err != nil {
			return nil, err
		}
		if r.Inputs, err = s.upcastEvents(r.Inputs); err != nil {
			return nil, err
		}
		run := p.RunID
		r.PersistRecovery = func(state domain.Payload) error {
			// Not the request context: an executor may re-acknowledge
			// metadata after Run returned (adoption under a new lease).
			return s.conn.Call(context.Background(), "execution.persist_recovery", protocol.PersistRecoveryParams{RunID: run, State: protocol.FromPayload(state)}, nil)
		}
		r.Answered = func() {
			// A host from before the method refuses it, and learns the same
			// from the result.
			_ = s.conn.Call(context.Background(), "execution.answered", protocol.ExecutionAnsweredParams{RunID: run}, nil)
		}
		r.Render = func(ctx context.Context, e domain.Event) (string, bool) {
			// An Event that couldn't be asked about is worded in general
			// terms, as one nothing owns is.
			text, ok, err := s.host.RenderOwned(ctx, e)
			return text, ok && err == nil
		}
		if p.Request.Context.Resources {
			r.Context.Resources = &broker{conn: s.conn, run: run}
		}
		if p.Request.Context.Sandbox {
			r.Context.Sandbox = &sandboxBroker{conn: s.conn, run: run}
		}
		if p.Request.Context.Container {
			r.Context.Container = &containerBroker{conn: s.conn, run: run}
		}
		var h extension.RunHandle
		switch method {
		case "executor.run":
			h, err = e.Run(ctx, r)
		case "executor.recover":
			if p.State == nil {
				return nil, protocol.Errorf(protocol.CodeInvalid, "missing state")
			}
			h, err = e.Recover(ctx, r, p.State.Domain())
		default:
			re, ok := e.(extension.ResumeExecutor)
			if !ok || p.State == nil {
				return nil, protocol.Errorf(protocol.CodeUnsupported, "resume")
			}
			h, err = re.Resume(ctx, r, p.State.Domain())
		}
		if err != nil {
			return nil, err
		}
		if h == nil {
			return nil, protocol.Errorf(protocol.CodeInvalid, "no handle")
		}
		id := newID()
		s.mu.Lock()
		s.handles[id] = h
		s.mu.Unlock()
		return protocol.ExecutorRunResult{Handle: id}, nil
	case "executor.wait":
		var p protocol.ExecutorWaitParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		s.mu.Lock()
		h := s.handles[p.Handle]
		s.mu.Unlock()
		if h == nil {
			return nil, protocol.Errorf(protocol.CodeNotFound, "unknown handle")
		}
		r, err := h.Wait(ctx)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		delete(s.handles, p.Handle)
		s.mu.Unlock()
		return protocol.FromResult(r), nil
	case "executor.sweep":
		var p protocol.ExecutorSweepParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		e, ok := s.ext.Executors[p.Executor]
		if !ok {
			return nil, notFound(method)
		}
		x, ok := e.(extension.StateSweeper)
		if !ok {
			return nil, protocol.Errorf(protocol.CodeUnsupported, method)
		}
		known := func(ctx context.Context, ids []domain.ID) (map[domain.ID]bool, error) {
			p := protocol.ExecutorKnownParams{Sweep: p.Sweep, Executions: make([]string, 0, len(ids))}
			for _, id := range ids {
				p.Executions = append(p.Executions, string(id))
			}
			var out protocol.ExecutorKnown
			if err := s.conn.Call(ctx, "executor.known", p, &out); err != nil {
				return nil, err
			}
			got := map[domain.ID]bool{}
			for _, id := range out.Known {
				got[domain.ID(id)] = true
			}
			return got, nil
		}
		rep, err := x.SweepState(ctx, known)
		if err != nil {
			return nil, err
		}
		return protocol.FromStateSweepReport(rep), nil
	case "executor.container_attach":
		var p protocol.ContainerAttachParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		e, ok := s.ext.Executors[p.Executor]
		if !ok {
			return nil, notFound(method)
		}
		x, ok := e.(extension.ContainerAttachExecutor)
		if !ok {
			return nil, protocol.Errorf(protocol.CodeUnsupported, method)
		}
		spec, err := x.ContainerAttach(ctx, extension.ContainerAttachRequest{Work: p.Work.Domain(), Config: p.Config.Domain(), Secrets: p.Secrets, Home: p.Home})
		if err != nil {
			return nil, err
		}
		return protocol.ContainerAttachSpec{Needs: protocol.FromSandboxNeeds(spec.Needs), Launch: protocol.FromSandboxLaunch(spec.Launch)}, nil
	case "executor.account":
		var p protocol.ExecutorAccountParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		e, ok := s.ext.Executors[p.Executor]
		if !ok {
			return nil, notFound(method)
		}
		x, ok := e.(extension.AccountExecutor)
		if !ok {
			return nil, protocol.Errorf(protocol.CodeUnsupported, method)
		}
		a, err := x.Account(ctx, extension.AccountRequest{Work: p.Work.Domain(), Config: p.Config.Domain(), Secrets: p.Secrets, HostEnv: p.HostEnv, Container: p.Container, Key: p.Key})
		if err != nil {
			return nil, err
		}
		return protocol.AccountResult{ID: a.ID, Name: a.Name, Agent: a.Agent, Class: a.Class}, nil
	case "executor.interactive_launch":
		var p protocol.InteractiveLaunchParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		e, ok := s.ext.Executors[p.Executor]
		if !ok {
			return nil, notFound(method)
		}
		x, ok := e.(extension.InteractiveLauncher)
		if !ok {
			return nil, protocol.Errorf(protocol.CodeUnsupported, method)
		}
		spec, err := x.InteractiveLaunch(ctx, extension.InteractiveLaunchRequest{Playbook: p.Playbook, Name: p.Name, Summary: p.Summary, Allow: p.Allow, Dir: p.Dir, FilesDir: p.FilesDir, Program: p.Program})
		if err != nil {
			return nil, err
		}
		return protocol.InteractiveLaunchSpec{Argv: spec.Argv, Dir: spec.Dir, SetEnv: spec.SetEnv}, nil
	}
	var p protocol.ExecutorTargetParams
	if err := jsonrpc.Params(raw, &p); err != nil {
		return nil, err
	}
	e, ok := s.ext.Executors[p.Executor]
	if !ok {
		return nil, notFound(method)
	}
	unsupported := protocol.Errorf(protocol.CodeUnsupported, method)
	switch method {
	case "executor.interrupt":
		if x, ok := e.(extension.InterruptExecutor); ok {
			return struct{}{}, x.Interrupt(ctx, domain.ID(p.ExecutionID))
		}
	case "executor.inject":
		if x, ok := e.(extension.InjectExecutor); ok && p.Event != nil {
			ev := p.Event.Domain()
			return struct{}{}, x.Inject(ctx, domain.ID(p.ExecutionID), ev)
		}
	case "executor.stop":
		if x, ok := e.(extension.StopExecutor); ok {
			return struct{}{}, x.Stop(ctx, domain.ID(p.ExecutionID), p.Epoch)
		}
	case "executor.forget":
		if x, ok := e.(extension.ForgetExecutor); ok {
			return struct{}{}, x.Forget(ctx, domain.ID(p.ExecutionID))
		}
	case "executor.attach":
		if x, ok := e.(extension.AttachExecutor); ok {
			spec, err := x.Attach(ctx, domain.ID(p.WorkID))
			if err != nil {
				return nil, err
			}
			return protocol.AttachSpec{Argv: spec.Argv, Dir: spec.Dir}, nil
		}
	case "executor.taken_in":
		if x, ok := e.(extension.IntakeExecutor); ok {
			ids, err := x.TakenIn(ctx, domain.ID(p.ExecutionID))
			if err != nil {
				return nil, err
			}
			res := protocol.TakenInResult{Events: []string{}}
			for _, id := range ids {
				res.Events = append(res.Events, string(id))
			}
			return res, nil
		}
	case "executor.live":
		if x, ok := e.(extension.LiveExecutor); ok {
			outs, err := x.Live(ctx, domain.ID(p.ExecutionID), p.Tail)
			if err != nil {
				return nil, err
			}
			return liveResult(outs), nil
		}
	case "executor.continuity":
		if x, ok := e.(extension.ContinuityExecutor); ok {
			outs, err := x.Continuity(ctx, domain.ID(p.WorkID), p.Tail)
			if err != nil {
				return nil, err
			}
			return liveResult(outs), nil
		}
	case "executor.clear_continuity":
		if x, ok := e.(extension.ContinuityExecutor); ok {
			return struct{}{}, x.ClearContinuity(ctx, domain.ID(p.WorkID))
		}
	default:
		return nil, notFound(method)
	}
	return nil, unsupported
}

func liveResult(outs []extension.LiveOutput) protocol.LiveResult {
	res := protocol.LiveResult{Outputs: []protocol.LiveOutput{}}
	for _, o := range outs {
		res.Outputs = append(res.Outputs, protocol.LiveOutput{Name: o.Name, MediaType: o.MediaType, Size: o.Size, Content: o.Content})
	}
	return res
}

// Upcast chains the registered upcasters from p's version to the manifest's
// current version. Foreign and current payloads pass unchanged; a retired,
// newer or undeclared own payload is CodeSchema (the host normally filters
// those before calling).
func (s *Server) Upcast(p domain.Payload) (domain.Payload, error) {
	return Upcast(s.ext.Manifest, s.ext.Upcasters, p)
}

// Upcast is Server.Upcast for a given manifest and upcaster set.
func Upcast(m protocol.Manifest, ups map[string]Upcaster, p domain.Payload) (domain.Payload, error) {
	switch m.PayloadStatus(p) {
	case protocol.SchemaForeign, protocol.SchemaCurrent:
		return p, nil
	case protocol.SchemaUpcast:
	default:
		return p, protocol.Errorf(protocol.CodeSchema, "unreadable payload schema")
	}
	base, v, _ := protocol.ParseSchemaID(p.Schema)
	var current int
	for _, d := range m.Provides.Schemas {
		if d.Name == base {
			current = d.Versions[len(d.Versions)-1]
		}
	}
	up := ups[base]
	if up == nil {
		return p, protocol.Errorf(protocol.CodeSchema, "no upcaster for "+base)
	}
	data := p.Data
	for ; v < current; v++ {
		var err error
		if data, err = up(v, data); err != nil {
			return p, protocol.Errorf(protocol.CodeSchema, fmt.Sprintf("upcast %s from v%d failed", base, v))
		}
	}
	return domain.Payload{Schema: protocol.SchemaID(base, current), Data: data}, nil
}

func (s *Server) upcastEvents(es []domain.Event) ([]domain.Event, error) {
	for i := range es {
		var err error
		if es[i].Data, err = s.Upcast(es[i].Data); err != nil {
			return nil, err
		}
	}
	return es, nil
}

// broker is the resource broker an executor sees: resource.* on the host,
// bound by the host to the run's trusted owner.
type broker struct {
	conn *jsonrpc.Conn
	run  string
}

func (b *broker) Acquire(ctx context.Context, r extension.ResourceRequest) (extension.Resource, error) {
	var out protocol.ResourceResult
	err := b.conn.Call(ctx, "resource.acquire", protocol.ResourceAcquireParams{RunID: b.run, Mode: r.Mode, Params: protocol.FromPayload(r.Params), Files: r.Files}, &out)
	if r.Log != nil && out.Log != "" {
		_, _ = io.WriteString(r.Log, out.Log)
	}
	if err != nil {
		return extension.Resource{}, err
	}
	if out.SetupFailed {
		return out.Resource.Extension(), extension.ErrResourceSetup
	}
	return out.Resource.Extension(), nil
}
func (b *broker) Lookup(ctx context.Context, ref string) (extension.Resource, error) {
	var out protocol.ResourceResult
	if err := b.conn.Call(ctx, "resource.lookup", protocol.ResourceLookupParams{RunID: b.run, Ref: ref}, &out); err != nil {
		return extension.Resource{}, err
	}
	return out.Resource.Extension(), nil
}

// site is a site a resource provider runs commands at through site.run:
// its acquisition's, under the call the host gave it, or one the host
// resolves by ID.
type site struct {
	conn    *jsonrpc.Conn
	typ, id string
	call    string
	// store names the acquisition's site's store, "" for none.
	store string
}

func (s *site) ID() string { return s.id }

func (s *site) Run(ctx context.Context, cmd extension.SiteCommand) (extension.SiteResult, error) {
	var out protocol.SiteResult
	if err := s.conn.Call(ctx, "site.run", protocol.SiteRunParams{Type: s.typ, Call: s.call, Site: s.id, Command: protocol.FromSiteCommand(cmd)}, &out); err != nil {
		return extension.SiteResult{}, err
	}
	return out.Extension(), nil
}

func (s *site) Store() string { return s.store }

func (s *site) StoreRun(ctx context.Context, cmd extension.StoreCommand) (extension.StoreResult, error) {
	if s.store == "" {
		return extension.StoreResult{}, fmt.Errorf("%w: it has no store", extension.ErrSiteUnavailable)
	}
	var out protocol.StoreResult
	if err := s.conn.Call(ctx, "site.store_run", protocol.SiteStoreRunParams{Type: s.typ, Call: s.call, Command: protocol.FromStoreCommand(cmd)}, &out); err != nil {
		return extension.StoreResult{}, err
	}
	return out.Extension(), nil
}

// sandboxBroker is the run's extension.SandboxBroker over sandbox.plan
// and sandbox.adopt: the host plans and checks the launch with the
// provider bound to the attempt.
type sandboxBroker struct {
	conn *jsonrpc.Conn
	run  string
}

func (b *sandboxBroker) Plan(ctx context.Context, needs extension.SandboxNeeds, launch extension.SandboxLaunch) (extension.SandboxPlan, error) {
	var out protocol.SandboxPlan
	err := b.conn.Call(ctx, "sandbox.plan", protocol.LaunchParams{RunID: b.run, Needs: protocol.FromSandboxNeeds(needs), Launch: protocol.FromSandboxLaunch(launch)}, &out)
	return out.Extension(), err
}
func (b *sandboxBroker) Adopt(ctx context.Context, parent int) error {
	return b.conn.Call(ctx, "sandbox.adopt", protocol.SandboxAdoptParams{RunID: b.run, Parent: parent}, nil)
}

// containerBroker is the run's extension.ContainerBroker over
// container.launch, container.adopt and container.reattach.
type containerBroker struct {
	conn *jsonrpc.Conn
	run  string
}

func (b *containerBroker) Launch(ctx context.Context, needs extension.SandboxNeeds, launch extension.SandboxLaunch) (extension.SandboxPlan, error) {
	var out protocol.SandboxPlan
	err := b.conn.Call(ctx, "container.launch", protocol.LaunchParams{RunID: b.run, Needs: protocol.FromSandboxNeeds(needs), Launch: protocol.FromSandboxLaunch(launch)}, &out)
	return out.Extension(), err
}
func (b *containerBroker) Adopt(ctx context.Context, alive bool) (extension.ContainerExit, error) {
	var out protocol.ContainerExit
	err := b.conn.Call(ctx, "container.adopt", protocol.ContainerAdoptParams{RunID: b.run, Alive: alive}, &out)
	return extension.ContainerExit{Exited: out.Exited, ExitCode: out.ExitCode, Interrupted: out.Interrupted}, err
}
func (b *containerBroker) Reattach(ctx context.Context, run string) (extension.SandboxPlan, error) {
	var out protocol.SandboxPlan
	err := b.conn.Call(ctx, "container.reattach", protocol.ContainerReattachParams{RunID: b.run, Run: run}, &out)
	return out.Extension(), err
}

// PackageCommand answers the packaging subcommands every packaged binary
// serves (07-03): `package-manifest` prints the manifest file's JSON and
// `package-certification` prints the package's certification.json content
// (certification is marshaled as is; nil prints nothing). It reports
// whether args named one, so main returns after it.
func PackageCommand(args []string, m protocol.Manifest, certification any, out io.Writer) bool {
	if len(args) != 1 {
		return false
	}
	var v any
	switch args[0] {
	case "package-manifest":
		v = m
	case "package-certification":
		if certification == nil {
			return true
		}
		v = certification
	default:
		return false
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	_, _ = out.Write(append(b, '\n'))
	return true
}
