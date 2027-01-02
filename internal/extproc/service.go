package extproc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/storage"
)

// Armer is the timer surface timer.arm and timer.cancel adapt
// (runtime.Timers).
type Armer interface {
	ArmRecurrence(ctx context.Context, scope domain.ID, timer domain.Timer, expected domain.Revision, kind string, spec []byte) error
	Cancel(ctx context.Context, id domain.ID, expected domain.Revision) error
}

// Deps are the trusted host surfaces the service adapts. Now is required;
// a nil optional surface refuses its methods as unsupported. Store is
// optional only for a CLI-time process (setup), which has no coordination
// store: KV, state and event methods then refuse as unsupported.
type Deps struct {
	Store storage.Store
	// History serves the state reads of Events across the live log and an
	// archive; its zero value reads the live log.
	History storage.EventHistory
	Now     func() time.Time
	// AfterFunc runs a function once Now has moved on by a duration, for a
	// host whose Now isn't real time; nil is time.AfterFunc.
	AfterFunc func(time.Duration, func()) (stop func() bool)
	Limits    runtime.CausalLimits
	// Scopes returns the scopes whose current configuration uses the
	// extension. State reads, event.accept, timers, secrets and work.cancel
	// are limited to them, but for the lookups an operation call needs of
	// the Work that made it (grantCall).
	Scopes func() []domain.ID
	// Secrets resolves names bound to the extension's entries in scope: an
	// entry's selected secret names, or with connection set the secret names
	// of a connection one of its entries or one of the scope's bindings
	// names, of one of its connection types. The host refuses any other
	// name (B05 isolation).
	Secrets func(ctx context.Context, scope domain.ID, connection string, names []string) (map[string]string, error)
	// DeliverySecrets resolves as Secrets does, for a check of a webhook
	// delivery (secret.resolve with delivery): it may answer with what it
	// resolved up to a minute ago. Nil has Secrets answer those too.
	DeliverySecrets func(ctx context.Context, scope domain.ID, connection string, names []string) (map[string]string, error)
	// BindingSecrets resolves names a binding in scope selects, when the
	// binding's executor is one of the extension's own (secret.resolve with
	// a binding). The host refuses any other binding or name.
	BindingSecrets func(ctx context.Context, scope domain.ID, binding string, names []string) (map[string]string, error)
	// UnresolvedBindingSecrets reports which secrets a binding in scope
	// selects for its runs, with the named grants applied, don't resolve
	// now, when one of the extension's route handlers serves a route of the
	// scope that binds it (secret.unresolved). Names and codes only.
	UnresolvedBindingSecrets func(ctx context.Context, scope domain.ID, binding string, grants []string) ([]extension.UnresolvedSecret, error)
	// Kept are the secrets the extension keeps for itself in the daemon's
	// secret store (secret.keep, secret.kept and secret.drop, provides
	// sign_ins).
	Kept extension.KeptSecrets
	// ProbeConnection is connection as probe.serve carries it, when scope
	// is enabled, its authorization grants the connection and the
	// connection is of a type this package declares. ProbeSecrets resolves
	// that connection's secrets, for a probe running through it.
	ProbeConnection func(scope domain.ID, connection string) (protocol.ConnectionEntry, bool)
	ProbeSecrets    func(ctx context.Context, scope domain.ID, connection string, names []string) (map[string]string, error)
	// CurrentLimits, when set, supplies the causal limits of the current
	// configuration generation instead of Limits.
	CurrentLimits func() runtime.CausalLimits
	// Deliver is the runtime ingress push for one of the extension's own
	// registered sources; it returns after durable acceptance, with whether
	// the delivery added each Event (false for one already accepted).
	Deliver func(ctx context.Context, name string, d extension.Delivery) ([]domain.AcceptedEvent, []bool, error)
	// Missed has the named sources scanned soon, because a webhook that could
	// have been for them was dropped, and returns those a scan can read
	// (runtime.Ingress.Missed). It must not wait for the store.
	Missed     func(sources []string) (scans []string)
	Artifacts  storage.Artifacts
	Timers     Armer
	CancelWork func(ctx context.Context, work domain.ID, expected domain.Revision, reason, key string) (domain.ID, error)
	// WaitProgress sets the progress line of work's active Wait for owner,
	// the extension whose operation declared it.
	WaitProgress func(ctx context.Context, owner string, work domain.ID, progress string) error
	// Nudge asks the host loop for an early pass after the extension made
	// something the loop acts on (an accepted Event, an armed timer).
	Nudge func()
	// WakeTask runs one of the extension's own declared tasks on the next
	// pass (task.wake).
	WakeTask func(task string)
	// Capture writes a named telemetry event to the host's telemetry events
	// log and hands it to every sink (telemetry.capture, permission
	// telemetry.capture).
	Capture func(ctx context.Context, scope, name string, at time.Time, props map[string]any) error
	// Act invokes an action for a person owner identified on its own
	// surface (action.submit, permission action.submit): the caller's kind
	// is owner.
	Act func(ctx context.Context, owner string, r extension.ActRequest) (extension.ActResult, error)
	// Actions lists what every provider offers on a scope or Work in it,
	// for owner (action.list, permission action.submit).
	Actions func(ctx context.Context, owner string, scope, work domain.ID) ([]extension.ActionOffer, error)
	// Requests lists the requests every provider reports on Work in a
	// scope, for owner (request.list, permission action.submit).
	Requests func(ctx context.Context, owner string, scope, work domain.ID) ([]extension.RequestOffer, error)
	// Probes are the setup probes the host, its extensions and executors
	// offer, by full name (probe.list and probe.run, permission probes).
	Probes func() map[string]extension.SetupProbe
	// SettleHold settles the hold owner's start gate placed on work
	// (work.settle_hold, permission work.start_gate).
	SettleHold func(ctx context.Context, owner string, work domain.ID, admit bool, reason, key string) (domain.ID, error)
	// StartDelay is why ready work hasn't started: the code of what kept its
	// last start back, "" when nothing is known to, and whether it only waits
	// its turn (state.start_delay).
	StartDelay func(ctx context.Context, work domain.Work) (code string, queued bool, err error)
	// Render renders an input Event for an agent's prompt through the
	// extension that owns its family (event.render_owned, for executors).
	Render func(ctx context.Context, e domain.Event) (string, bool)
	// WaitTarget resolves a named wait target through the extensions that
	// resolve its kind (wait.target, for wait operations).
	WaitTarget func(ctx context.Context, scope domain.ID, kind, name string) (domain.CorrelationKey, []string, bool)
	// Authorize answers whether scope from may read ("read") or file in
	// ("file") scope to under the operator's authorization config
	// (scope.authorize); the error says how to allow it.
	Authorize func(kind string, from, to domain.ID) error
	// Config is the host's config service, which keeps config text behind
	// handles and answers only redacted copies (config.base, config.edit,
	// config.validate, config.trace; permission config.read).
	Config ConfigHost
	// EntrySandbox plans a launch of one of the extension's own processes
	// for its config entry in scope, with the entry's sandbox
	// (sandbox.entry_plan, provides extensions.sandbox).
	EntrySandbox extension.EntrySandbox
	// Sites resolves a site for one of the extension's resource types
	// declared with sites (site.run without a call;
	// extension.SiteResolver). The host resolves only a site it gave that
	// resource type in an acquisition, of a container provider a binding
	// still pairs with it.
	Sites func(ctx context.Context, resourceType, id string) (extension.Site, error)
}

// run is the host side of one executor call: the trusted, lease-fenced
// PersistRecovery and resource broker of that RunRequest. Runs are
// addressed by an unguessable ID the host assigns per call; a closed run
// refuses persistence, so a restarted or stale process cannot persist for
// an attempt the host no longer serves through it.
type run struct {
	persist   func(domain.Payload) error
	answered  func()
	resources extension.ResourceBroker
	sandbox   extension.SandboxBroker
	container extension.ContainerBroker
	closed    bool
}

// Service serves the extension-to-host methods for one extension. Every
// call is scoped by the identity the host bound at start (the manifest
// name), never by anything the extension sends.
type Service struct {
	name     string
	manifest protocol.Manifest
	enabled  map[string]bool
	deps     Deps
	// hold waits out any in-transaction method of this extension the host
	// is waiting on, and refuses a callback that method may be stuck on
	// (reentrant_call); see txGate.
	hold func(context.Context) error
	// own is the extension's own time, which its calls that wait for the
	// store don't use.
	own ownTime

	mu         sync.Mutex
	runs       map[string]*run
	writers    map[string]storage.ArtifactWriter
	sources    map[string]bool
	reconciles map[string]extension.ResourceStatusFunc
	sweeps     map[string]extension.ExecutionKnownFunc
	sites      map[string]acquireSite
	steps      map[string]acquireStep
	tunnels    map[string]func(string)
	setups     map[string]extension.SetupHost
	// probeGrants are the connections running probes read through, by
	// grant (grantProbeConnection).
	probeGrants map[string]probeGrant
	refused     int64
	eventsSent  int64
	// reads are the files the calls the extension is serving name, which
	// it may read (artifact.read), and written the content it committed
	// lately, which it may hand back as a file (files.go).
	reads   map[string]*readGrant
	written map[string]writtenArtifact
	// serving are the Work whose operation calls the extension is serving,
	// which it may look up in any scope (calls.go).
	serving map[domain.ID]*servedWork
	// erasing counts, by key, the erasures the extension is being told of
	// (grantErasure).
	erasing map[domain.CorrelationKey]int
}

// NewService returns the scoped service for a validated manifest.
func NewService(m protocol.Manifest, deps Deps) (*Service, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	if deps.Now == nil {
		return nil, storage.ErrInvalid
	}
	if deps.Scopes == nil {
		deps.Scopes = func() []domain.ID { return nil }
	}
	s := &Service{name: m.Name, manifest: m, enabled: map[string]bool{}, deps: deps, hold: func(context.Context) error { return nil }, runs: map[string]*run{}, writers: map[string]storage.ArtifactWriter{}, sources: map[string]bool{}, reconciles: map[string]extension.ResourceStatusFunc{}, sweeps: map[string]extension.ExecutionKnownFunc{}, sites: map[string]acquireSite{}, steps: map[string]acquireStep{}, tunnels: map[string]func(string){}, setups: map[string]extension.SetupHost{}}
	s.own.now, s.own.after = deps.Now, deps.AfterFunc
	for _, method := range m.Enabled() {
		s.enabled[method] = true
	}
	return s, nil
}

// SetSources replaces the source names ingress.deliver may push to (the
// names the last configure registered).
func (s *Service) SetSources(names []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sources = map[string]bool{}
	for _, n := range names {
		s.sources[n] = true
	}
}

func (s *Service) openRun(id string, r *run) {
	s.mu.Lock()
	s.runs[id] = r
	s.mu.Unlock()
}

// closeRun fences a run: later persistence or resource calls under its ID
// are refused.
func (s *Service) closeRun(id string) {
	s.mu.Lock()
	if r := s.runs[id]; r != nil {
		r.closed = true
		delete(s.runs, id)
	}
	s.mu.Unlock()
}

func (s *Service) allowedScopes() map[domain.ID]bool {
	out := map[domain.ID]bool{}
	for _, id := range s.deps.Scopes() {
		out[id] = true
	}
	return out
}

// ownKind says whether a Work kind is one the extension declares. Its own
// Work is readable and cancellable in any scope, so it can retire Work
// left in a scope that no longer uses it (introspection's removal policy).
func (s *Service) ownKind(kind string) bool {
	for _, k := range s.manifest.Provides.WorkKinds {
		if k.Kind == kind {
			return true
		}
	}
	return false
}

func unauthorized(msg string) error { return protocol.Errorf(protocol.CodeUnauthorized, msg) }
func invalid(msg string) error      { return protocol.Errorf(protocol.CodeInvalid, msg) }

// Refused counts authorization refusals (unauthorized answers) served to
// the extension: a certification signal that it reached outside its
// namespaces, scopes or sources.
func (s *Service) Refused() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refused
}

// EventsSent counts the Events the extension's state reads were answered with,
// however many times each was sent. A read that should cost what it returns
// and goes through the whole log instead shows here first (#1688).
func (s *Service) EventsSent() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eventsSent
}

// eventsIn is how many Events an answer carries.
func eventsIn(out any) int64 {
	switch got := out.(type) {
	case protocol.AcceptedEvent:
		return 1
	case []protocol.AcceptedEvent:
		return int64(len(got))
	case protocol.EventsPage:
		return int64(len(got.Events))
	}
	return 0
}

// Handle serves one extension-to-host request.
func (s *Service) Handle(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	if waitsForStore(method) {
		defer s.own.wait()()
	}
	out, err := s.handle(ctx, method, raw)
	refused, sent := protocol.ErrorCode(err) == protocol.CodeUnauthorized, int64(0)
	if err == nil {
		sent = eventsIn(out)
	}
	if refused || sent > 0 {
		s.mu.Lock()
		if refused {
			s.refused++
		}
		s.eventsSent += sent
		s.mu.Unlock()
	}
	return out, err
}

var storeMethods = map[string]bool{"kv.get": true, "kv.list": true, "kv.commit": true, "state.work": true, "state.works": true, "state.executions": true, "state.execution": true, "state.event": true, "state.delivery": true, "state.events": true, "state.work_events": true, "state.scopes": true, "state.timers": true, "state.waits": true, "state.pending": true, "state.retry": true, "state.hold": true, "state.start_delay": true, "state.sequence": true, "event.accept": true, "timer.cancel": true, "work.cancel": true, "wait.progress": true}

func (s *Service) handle(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	m, ok := protocol.Lookup(method)
	if !ok || m.Direction == protocol.HostToExtension {
		return nil, protocol.Errorf(protocol.CodeMethodNotFound, "no such host method")
	}
	if !s.enabled[method] {
		return nil, protocol.Errorf(protocol.CodeUndeclared, "method not enabled by the manifest")
	}
	if err := s.hold(ctx); err != nil {
		return nil, err
	}
	if s.deps.Store == nil && storeMethods[method] {
		return nil, protocol.Errorf(protocol.CodeUnsupported, "no coordination store in this host process")
	}
	switch method {
	case "kv.get":
		var p protocol.KVGetParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		return s.kvGet(ctx, p)
	case "kv.list":
		var p protocol.KVListParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		return s.kvList(ctx, p)
	case "kv.commit":
		var p protocol.KVCommitParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		return s.kvCommit(ctx, p)
	case "state.work", "state.works", "state.executions", "state.execution", "state.event", "state.delivery", "state.events", "state.work_events", "state.scopes", "state.timers", "state.waits", "state.pending", "state.retry", "state.hold", "state.sequence":
		var p protocol.StateParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		return s.state(ctx, method, p)
	case "state.start_delay":
		var p protocol.StateParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		return s.startDelay(ctx, p)
	case "event.accept":
		var p protocol.EventAcceptParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		return s.accept(ctx, p)
	case "task.wake":
		var p protocol.TaskWakeParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(s.manifest.Provides.Tasks, func(t protocol.TaskDecl) bool { return t.Name == p.Task }) {
			return nil, unauthorized("not one of this extension's tasks")
		}
		if s.deps.WakeTask != nil {
			s.deps.WakeTask(p.Task)
		}
		return struct{}{}, nil
	case "timer.arm":
		var p protocol.TimerArmParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		return struct{}{}, s.arm(ctx, p)
	case "timer.cancel":
		var p protocol.TimerCancelParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		return struct{}{}, s.cancelTimer(ctx, p)
	case "work.cancel":
		var p protocol.WorkCancelParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		return s.cancelWork(ctx, p)
	case "wait.progress":
		var p protocol.WaitProgressParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.deps.WaitProgress == nil {
			return nil, protocol.Errorf(protocol.CodeUnsupported, "wait.progress")
		}
		return struct{}{}, s.deps.WaitProgress(ctx, s.name, domain.ID(p.WorkID), p.Progress)
	case "work.settle_hold":
		var p protocol.WorkSettleHoldParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.deps.SettleHold == nil {
			return nil, protocol.Errorf(protocol.CodeUnsupported, "work.settle_hold")
		}
		// Only a hold this extension's start gate placed settles. A Work
		// it doesn't hold (never held, or settled under another key) is
		// not_found, so the package can tell a stale record of its own from
		// a failure, which crosses as internal.
		id, err := s.deps.SettleHold(ctx, s.name, domain.ID(p.WorkID), p.Admit, p.Reason, p.Key)
		if errors.Is(err, runtime.ErrHeld) {
			return nil, protocol.Errorf(protocol.CodeNotFound, "the Work is not held by this extension's start gate")
		}
		if err != nil {
			return nil, err
		}
		return protocol.WorkSettleHoldResult{EventID: string(id)}, nil
	case "event.render_owned":
		var p protocol.EventRenderOwnedParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.deps.Render == nil {
			return nil, protocol.Errorf(protocol.CodeUnsupported, "event.render_owned")
		}
		text, ok := s.deps.Render(ctx, p.Event.Domain())
		return protocol.EventRenderResult{Text: text, OK: ok}, nil
	case "wait.target":
		var p protocol.WaitTargetParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if !s.allowedScopes()[domain.ID(p.ScopeID)] {
			return nil, unauthorized("scope is not configured for this extension")
		}
		if s.deps.WaitTarget == nil {
			return nil, protocol.Errorf(protocol.CodeUnsupported, "wait.target")
		}
		key, types, ok := s.deps.WaitTarget(ctx, domain.ID(p.ScopeID), p.Kind, p.Name)
		if !ok {
			return protocol.WaitTargetResult{}, nil
		}
		return protocol.WaitTargetResult{Key: protocol.FromKey(key), Types: types, OK: true}, nil
	case "scope.authorize":
		var p protocol.ScopeAuthorizeParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		// The extension asks on behalf of one of its own scopes, or of the
		// scope of a call it is serving.
		if from := domain.ID(p.From); !s.allowedScopes()[from] && !s.servesScope(from) {
			return nil, unauthorized("scope is not configured for this extension")
		}
		if p.Kind != "read" && p.Kind != "file" {
			return nil, invalid("kind is read or file")
		}
		if s.deps.Authorize == nil {
			return nil, protocol.Errorf(protocol.CodeUnsupported, "scope.authorize")
		}
		if err := s.deps.Authorize(p.Kind, domain.ID(p.From), domain.ID(p.To)); err != nil {
			return protocol.ScopeAuthorizeResult{Reason: err.Error()}, nil
		}
		return protocol.ScopeAuthorizeResult{Allowed: true}, nil
	case "artifact.create", "artifact.write", "artifact.commit", "artifact.abort":
		return s.artifact(ctx, method, raw)
	case "artifact.read":
		return s.readArtifact(ctx, raw)
	case "secret.resolve":
		var p protocol.SecretResolveParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		// A probe's owner may have no entry in the scope it runs for, so
		// its grant stands in for the configured-scope check.
		if p.Delivery && (p.ProbeGrant != "" || p.Binding != "") {
			return nil, invalid("delivery goes with neither a binding nor a probe grant")
		}
		if p.ProbeGrant != "" {
			return s.probeSecrets(ctx, p)
		}
		if !s.allowedScopes()[domain.ID(p.ScopeID)] {
			return nil, unauthorized("scope is not configured for this extension")
		}
		if p.Binding != "" {
			if p.Connection != "" {
				return nil, invalid("connection and binding are exclusive")
			}
			if s.deps.BindingSecrets == nil {
				return nil, protocol.Errorf(protocol.CodeUnsupported, "binding secrets")
			}
			values, err := s.deps.BindingSecrets(ctx, domain.ID(p.ScopeID), p.Binding, p.Names)
			if err != nil {
				return nil, err
			}
			return protocol.SecretResolveResult{Values: values}, nil
		}
		if s.deps.Secrets == nil {
			return nil, protocol.Errorf(protocol.CodeUnsupported, "secrets")
		}
		resolve := s.deps.Secrets
		if p.Delivery && s.deps.DeliverySecrets != nil {
			resolve = s.deps.DeliverySecrets
		}
		values, err := resolve(ctx, domain.ID(p.ScopeID), p.Connection, p.Names)
		if err != nil {
			return nil, err
		}
		return protocol.SecretResolveResult{Values: values}, nil
	case "secret.unresolved":
		var p protocol.SecretUnresolvedParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if !s.allowedScopes()[domain.ID(p.ScopeID)] {
			return nil, unauthorized("scope is not configured for this extension")
		}
		if p.Binding == "" {
			return nil, invalid("binding is required")
		}
		if s.deps.UnresolvedBindingSecrets == nil {
			return nil, protocol.Errorf(protocol.CodeUnsupported, "unresolved binding secrets")
		}
		unresolved, err := s.deps.UnresolvedBindingSecrets(ctx, domain.ID(p.ScopeID), p.Binding, p.Grants)
		if err != nil {
			return nil, err
		}
		return protocol.SecretUnresolvedResult{Secrets: protocol.FromUnresolvedSecrets(unresolved)}, nil
	case "secret.keep", "secret.kept", "secret.drop":
		return s.keptSecret(ctx, method, raw)
	case "ingress.deliver":
		var p protocol.IngressDeliverParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		s.mu.Lock()
		own := s.sources[p.Name]
		s.mu.Unlock()
		if !own || s.deps.Deliver == nil {
			return nil, unauthorized("not a source this extension registered")
		}
		accepted, added, err := s.deps.Deliver(delivering(ctx), p.Name, p.Delivery.Extension())
		if err != nil {
			return nil, err
		}
		return protocol.IngressDeliverResult{Accepted: protocol.FromAcceptedList(accepted), Added: added}, nil
	case "execution.persist_recovery":
		var p protocol.PersistRecoveryParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		s.mu.Lock()
		r := s.runs[p.RunID]
		s.mu.Unlock()
		if r == nil || r.closed || r.persist == nil {
			return nil, protocol.Errorf(protocol.CodeConflict, "run is not served by this process")
		}
		return struct{}{}, r.persist(p.State.Domain())
	case "execution.answered":
		var p protocol.ExecutionAnsweredParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		s.mu.Lock()
		r := s.runs[p.RunID]
		s.mu.Unlock()
		if r == nil || r.closed {
			return nil, protocol.Errorf(protocol.CodeConflict, "run is not served by this process")
		}
		if r.answered != nil {
			r.answered()
		}
		return struct{}{}, nil
	case "resource.acquire", "resource.lookup":
		return s.resource(ctx, method, raw)
	case "sandbox.plan", "sandbox.adopt", "container.launch", "container.adopt", "container.reattach":
		return s.confine(ctx, method, raw)
	case "sandbox.entry_plan":
		var p protocol.EntrySandboxParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if !s.allowedScopes()[domain.ID(p.Scope)] {
			return nil, unauthorized("scope is not configured for this extension")
		}
		if s.deps.EntrySandbox == nil {
			return nil, protocol.Errorf(protocol.CodeUnsupported, "sandbox.entry_plan")
		}
		plan, dir, err := s.deps.EntrySandbox(ctx, domain.ID(p.Scope), p.Entry, p.Needs.Extension(), p.Launch.Extension())
		if err != nil {
			return nil, err
		}
		return protocol.EntrySandboxResult{Plan: protocol.FromSandboxPlan(plan), Dir: dir}, nil
	case "provider.owner_status":
		var p protocol.OwnerStatusParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		s.mu.Lock()
		status := s.reconciles[p.Reconcile]
		s.mu.Unlock()
		if status == nil {
			return nil, protocol.Errorf(protocol.CodeConflict, "no provider call in progress under that ID")
		}
		st, err := status(ctx, p.Owner.Extension())
		if err != nil {
			return nil, err
		}
		return protocol.FromOwnerStatus(st), nil
	case "executor.known":
		var p protocol.ExecutorKnownParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if len(p.Executions) > extension.MaxKnownBatch {
			return nil, protocol.Errorf(protocol.CodeInvalid, fmt.Sprintf("executor.known takes at most %d executions", extension.MaxKnownBatch))
		}
		s.mu.Lock()
		known := s.sweeps[p.Sweep]
		s.mu.Unlock()
		if known == nil {
			return nil, protocol.Errorf(protocol.CodeConflict, "no executor.sweep in progress under that ID")
		}
		ids := make([]domain.ID, 0, len(p.Executions))
		for _, id := range p.Executions {
			ids = append(ids, domain.ID(id))
		}
		got, err := known(ctx, ids)
		if err != nil {
			return nil, err
		}
		var out protocol.ExecutorKnown
		for _, id := range ids {
			if got[id] {
				out.Known = append(out.Known, string(id))
			}
		}
		return out, nil
	case "provider.step":
		var p protocol.ProviderStepParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		s.mu.Lock()
		at, ok := s.steps[p.Call]
		s.mu.Unlock()
		if !ok || at.typ != p.Type {
			return nil, protocol.Errorf(protocol.CodeConflict, "no provider.acquire in progress under that call")
		}
		at.step(p.Step)
		return struct{}{}, nil
	case "site.run":
		var p protocol.SiteRunParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		site, err := s.site(ctx, p)
		if err != nil {
			return nil, err
		}
		res, err := site.Run(ctx, p.Command.Extension())
		if err != nil {
			if errors.Is(err, extension.ErrSiteUnavailable) {
				return nil, err
			}
			return nil, errors.Join(extension.ErrSiteUnavailable, err)
		}
		return protocol.FromSiteResult(res), nil
	case "site.store_run":
		var p protocol.SiteStoreRunParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if p.Call == "" {
			// A run's sign-in is what lets anything out of a store, and
			// only an acquisition has a run.
			return nil, invalid("site.store_run names no call")
		}
		site, err := s.site(ctx, protocol.SiteRunParams{Type: p.Type, Call: p.Call})
		if err != nil {
			return nil, err
		}
		store, ok := extension.StoreAt(site)
		if !ok {
			return nil, fmt.Errorf("%w: it has no store", extension.ErrSiteUnavailable)
		}
		res, err := store.StoreRun(ctx, p.Command.Extension())
		if err != nil {
			if errors.Is(err, extension.ErrSiteUnavailable) {
				return nil, err
			}
			return nil, errors.Join(extension.ErrSiteUnavailable, err)
		}
		return protocol.FromStoreResult(res), nil
	case "tunnel.url":
		var p protocol.TunnelURLParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		s.mu.Lock()
		publish := s.tunnels[p.Run]
		s.mu.Unlock()
		if publish == nil {
			return nil, protocol.Errorf(protocol.CodeConflict, "no tunnel.run in progress under that ID")
		}
		// Webhooks are pointed at this URL: the host takes only what the
		// operator's own public_url could be.
		if p.URL != "" {
			if err := extension.CheckPublicURL(p.URL); err != nil {
				return nil, invalid(err.Error())
			}
		}
		publish(p.URL)
		return struct{}{}, nil
	case "setup.print", "setup.prompt", "setup.choose", "setup.open_url", "setup.store_secret", "setup.look_path", "setup.run_command":
		return s.setup(ctx, method, raw)
	case "telemetry.capture":
		var p protocol.TelemetryEvent
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		return struct{}{}, s.capture(ctx, p)
	case "action.list":
		var p protocol.ActionListParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		return s.actionList(ctx, p)
	case "request.list":
		var p protocol.RequestListParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		return s.requestList(ctx, p)
	case "action.submit":
		var p protocol.ActionSubmitParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		return s.actionSubmit(ctx, p)
	case "probe.list":
		return s.probeList()
	case "probe.run":
		var p protocol.ProbeRunParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		return s.probeRun(ctx, p)
	case "config.base", "config.edit", "config.validate", "config.trace":
		return s.config(ctx, method, raw)
	}
	return nil, protocol.Errorf(protocol.CodeUnsupported, "host method not offered in this release")
}

// KV.

// Version is the KV version token: a digest of the value.
func Version(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:16])
}

func (s *Service) ownNamespace(ns, key string) error {
	if key == "" || !protocol.Namespace(s.name, ns) {
		return unauthorized("namespace " + ns + " is not owned by " + s.name)
	}
	return nil
}

// kvGet and kvList read in a View, as the state reads do (state): a
// package's transaction is optimistic, and kv.commit checks what it read.
func (s *Service) kvGet(ctx context.Context, p protocol.KVGetParams) (protocol.KVGetResult, error) {
	var out protocol.KVGetResult
	if err := s.ownNamespace(p.Namespace, p.Key); err != nil {
		return out, err
	}
	err := storage.View(ctx, s.deps.Store, s.deps.Now(), func(tx storage.Tx) error {
		out = protocol.KVGetResult{}
		v, err := tx.Get(p.Namespace, p.Key)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		out = protocol.KVGetResult{Found: true, Entry: protocol.KVEntry{Key: p.Key, Value: v, Version: Version(v)}}
		return nil
	})
	return out, err
}

func (s *Service) kvList(ctx context.Context, p protocol.KVListParams) (protocol.KVListResult, error) {
	out := protocol.KVListResult{Entries: []protocol.KVEntry{}}
	if err := s.ownNamespace(p.Namespace, "-"); err != nil {
		return out, err
	}
	err := storage.View(ctx, s.deps.Store, s.deps.Now(), func(tx storage.Tx) error {
		rows, err := tx.List(p.Namespace, p.Prefix)
		if err != nil {
			return err
		}
		entries := make([]protocol.KVEntry, len(rows))
		for i, r := range rows {
			entries[i] = protocol.KVEntry{Key: r.Key, Value: r.Value}
		}
		out = p.Page(entries)
		for i, e := range out.Entries {
			out.Entries[i].Version = Version(e.Value)
		}
		return nil
	})
	return out, err
}

// applyKV checks preconditions and applies puts and deletes inside tx.
func (s *Service) applyKV(tx storage.Tx, checks []protocol.KVCheck, puts []protocol.KVPut, deletes []protocol.KVDelete) error {
	for _, c := range checks {
		v, err := tx.Get(c.Namespace, c.Key)
		switch {
		case errors.Is(err, storage.ErrNotFound):
			if !c.Absent {
				return storage.ErrConflict
			}
		case err != nil:
			return err
		case c.Absent || Version(v) != c.Version:
			return storage.ErrConflict
		}
	}
	for _, p := range puts {
		if err := tx.Put(p.Namespace, p.Key, p.Value); err != nil {
			return err
		}
	}
	for _, d := range deletes {
		if err := tx.Delete(d.Namespace, d.Key); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) checkBatch(checks []protocol.KVCheck, puts []protocol.KVPut, deletes []protocol.KVDelete) error {
	for _, c := range checks {
		if err := s.ownNamespace(c.Namespace, c.Key); err != nil {
			return err
		}
		if c.Absent == (c.Version != "") {
			return invalid("a check names a version or absence")
		}
	}
	for _, p := range puts {
		if err := s.ownNamespace(p.Namespace, p.Key); err != nil {
			return err
		}
		if p.Value == nil {
			return invalid("a put needs a value")
		}
	}
	for _, d := range deletes {
		if err := s.ownNamespace(d.Namespace, d.Key); err != nil {
			return err
		}
	}
	return nil
}

// kvCommit applies one batch in one transaction: the checks, then each
// Emission's acceptance, then the writes. An Emission over its chain's
// causal bounds is refused alone and the rest commits; any other refusal or
// failure applies nothing. A batch naming a lease is fenced by it, as the
// store fences any transaction.
func (s *Service) kvCommit(ctx context.Context, p protocol.KVCommitParams) (protocol.KVCommitResult, error) {
	var out protocol.KVCommitResult
	if err := s.checkBatch(p.Checks, p.Puts, p.Deletes); err != nil {
		return out, err
	}
	if p.Lease == nil && len(p.Puts)+len(p.Deletes)+len(p.Emissions)+len(p.Opened) == 0 {
		return out, invalid("empty batch")
	}
	now := s.deps.Now()
	guard := storage.Guard{Now: now}
	if p.Lease != nil {
		lease := p.Lease.Domain()
		guard.Lease = &lease
	}
	events := make([]domain.Event, len(p.Emissions))
	for i, em := range p.Emissions {
		e, err := s.emitted(em.ScopeID, em.Event, now)
		if err != nil {
			return out, err
		}
		events[i] = e
	}
	opened, err := s.opened(p.Opened)
	if err != nil {
		return out, err
	}
	ctx = storage.WithTransactionName(ctx, "extension."+s.name+".commit")
	err = s.deps.Store.Transact(ctx, guard, func(tx storage.Tx) error {
		out = protocol.KVCommitResult{}
		if err := s.applyKV(tx, p.Checks, nil, nil); err != nil {
			return err
		}
		for i, em := range p.Emissions {
			scope := domain.ID(em.ScopeID)
			var accepted domain.AcceptedEvent
			var added bool
			var err error
			if em.Parent == "" {
				accepted, added, err = runtime.AcceptInTx(tx, scope, events[i])
			} else {
				var parent domain.AcceptedEvent
				if parent, err = s.parentInTx(tx, scope, em.Parent); err != nil {
					return err
				}
				accepted, added, err = runtime.AcceptDerivedInTx(tx, now, s.limits(), scope, parent.Event.ID, events[i])
				if errors.Is(err, runtime.ErrCausalRejected) {
					// The host has recorded the refusal; the batch commits.
					out.Emissions = append(out.Emissions, protocol.EmissionResult{Refused: protocol.CodeCausalLimit})
					continue
				}
			}
			if err != nil {
				return err
			}
			out.Emissions = append(out.Emissions, protocol.EmissionResult{Event: protocol.FromAccepted(accepted), Added: added})
		}
		for _, o := range opened {
			r, err := s.openedInTx(tx, now, o)
			if err != nil {
				return err
			}
			out.Opened = append(out.Opened, r)
		}
		return s.applyKV(tx, nil, p.Puts, p.Deletes)
	})
	if errors.Is(err, storage.ErrLeaseLost) {
		return protocol.KVCommitResult{}, protocol.Errorf(protocol.CodeLeaseLost, "the lease is not held")
	}
	if err != nil {
		return protocol.KVCommitResult{}, err
	}
	for _, r := range out.Emissions {
		if r.Added {
			s.nudge()
			break
		}
	}
	return out, nil
}

// opened checks what a batch says the extension opened: that each item is well
// formed and named in the extension's own source namespace, so that no extension
// claims another's.
func (s *Service) opened(items []protocol.Opened) ([]extension.Opened, error) {
	out := make([]extension.Opened, len(items))
	for i, o := range items {
		out[i] = o.Extension()
		if err := out[i].Validate(); err != nil {
			return nil, invalid(err.Error())
		}
		for _, k := range out[i].Keys {
			if !protocol.SourceNamespace(s.name, k.Source) {
				return nil, unauthorized("source is outside the extension's namespace")
			}
		}
	}
	return out, nil
}

// openedInTx records an item for Work the extension has standing with: it is
// serving a call of the Work, or uses the Work's scope, or recorded the item
// while it did. Anything else is refused alone, and the batch commits.
func (s *Service) openedInTx(tx storage.Tx, now time.Time, o extension.Opened) (protocol.OpenedResult, error) {
	refused := protocol.OpenedResult{Refused: protocol.CodeUnauthorized}
	w, err := tx.Work(o.WorkID)
	if errors.Is(err, storage.ErrNotFound) {
		return refused, nil
	}
	if err != nil {
		return refused, err
	}
	allowed := s.allowedScopes()
	standing := allowed[w.ScopeID] || s.serves(w.ID, w.ScopeID)
	if !standing {
		if standing, err = runtime.HasOpenedInTx(tx, s.name, o); err != nil {
			return refused, err
		}
	}
	if !standing || o.ScopeID != "" && o.ScopeID != w.ScopeID && !allowed[o.ScopeID] {
		return refused, nil
	}
	err = runtime.OpenedInTx(tx, now, s.name, o)
	if errors.Is(err, runtime.ErrOpenedRefused) || errors.Is(err, storage.ErrNotFound) {
		return refused, nil
	}
	return protocol.OpenedResult{}, err
}

// startDelay is why a Work the extension may read hasn't started, null when
// nothing is known to keep it back. A held Work's answer is state.hold's. The
// host works it out in reads of its own, so it is asked once the Work's is over.
func (s *Service) startDelay(ctx context.Context, p protocol.StateParams) (*protocol.StartDelay, error) {
	if s.deps.StartDelay == nil {
		return nil, protocol.Errorf(protocol.CodeUnsupported, "state.start_delay")
	}
	allowed := s.allowedScopes()
	var work domain.Work
	held := false
	err := storage.View(ctx, s.deps.Store, s.deps.Now(), func(tx storage.Tx) (err error) {
		if work, err = tx.Work(domain.ID(p.ID)); err != nil {
			return err
		}
		if !allowed[work.ScopeID] && !s.ownKind(work.Kind) && !s.serves(work.ID, work.ScopeID) {
			return protocol.Errorf(protocol.CodeNotFound, "not found")
		}
		_, held, err = runtime.HoldInTx(tx, work.ID)
		return err
	})
	if err != nil || held {
		return nil, err
	}
	code, queued, err := s.deps.StartDelay(ctx, work)
	if err != nil || code == "" {
		return nil, err
	}
	return &protocol.StartDelay{Code: code, Queued: queued}, nil
}

// State reads, limited to configured scopes, Work of the extension's own
// kinds wherever it is, and the Work whose operation calls it is serving
// (grantCall). A record outside them is not_found, so a read
// is never an existence oracle for other scopes. They run in a View, so a
// read never holds the writer: routing, claims and toolbelt calls don't
// queue behind an extension's reads.

func (s *Service) state(ctx context.Context, method string, p protocol.StateParams) (any, error) {
	allowed := s.allowedScopes()
	readable := func(w domain.Work) bool {
		return allowed[w.ScopeID] || s.ownKind(w.Kind) || s.serves(w.ID, w.ScopeID)
	}
	notFound := protocol.Errorf(protocol.CodeNotFound, "not found")
	var out any
	err := storage.View(ctx, s.deps.Store, s.deps.Now(), func(tx storage.Tx) (err error) {
		out = nil
		switch method {
		case "state.work":
			w, err := tx.Work(domain.ID(p.ID))
			if err != nil {
				return err
			}
			if !readable(w) {
				return notFound
			}
			out = protocol.FromWork(w)
		case "state.works":
			if p.ScopeID != "" && !allowed[domain.ID(p.ScopeID)] {
				return unauthorized("scope is not configured for this extension")
			}
			q, key, err := p.Query()
			if err != nil {
				return invalid("malformed works query")
			}
			if p.Paged {
				out, err = p.WorksPage(func(q storage.WorkQuery) ([]domain.Work, error) { return s.works(tx, allowed, q, key) })
				return err
			}
			// As with Events (eventsAnswer), a caller that predates pages
			// gets all it asked for or is refused.
			works, err := s.works(tx, allowed, q, key)
			if err != nil {
				return err
			}
			list := make([]protocol.Work, 0, len(works))
			for _, w := range works {
				list = append(list, protocol.FromWork(w))
			}
			out = list
		case "state.executions":
			w, err := tx.Work(domain.ID(p.ID))
			if err != nil {
				return err
			}
			if !readable(w) {
				return notFound
			}
			if p.Paged {
				page, err := p.ExecutionsPage(w.ID, tx.QueryExecutions)
				if errors.Is(err, storage.ErrInvalid) {
					return invalid("malformed executions query")
				}
				out = page
				return err
			}
			// A caller that predates pages gets every attempt, or is
			// refused when they don't fit one message: never some of them
			// as though they were all.
			xs, err := tx.ListExecutions(w.ID)
			if err != nil {
				return err
			}
			list := []protocol.Execution{}
			for _, x := range xs {
				list = append(list, protocol.FromExecution(x))
			}
			out = list
		case "state.execution":
			x, err := tx.Execution(domain.ID(p.ID))
			if err != nil {
				return err
			}
			w, err := tx.Work(x.WorkID)
			if err != nil {
				return err
			}
			if !readable(w) {
				return notFound
			}
			out = protocol.FromExecution(x)
		case "state.delivery":
			if p.Source == "" || p.DeliveryID == "" {
				return notFound
			}
			a, err := s.deps.History.EventByDelivery(ctx, tx, p.Source, p.DeliveryID)
			if err != nil {
				return err
			}
			scope, err := runtime.EventScopeInTx(tx, a)
			if err != nil || !allowed[scope] && !s.servesEvent(a, scope) {
				return notFound
			}
			event := protocol.FromAccepted(a)
			event.ScopeID = string(scope)
			out = event
		case "state.sequence":
			seq, err := tx.LatestSequence()
			if err != nil {
				return err
			}
			out = protocol.StateSequenceResult{Sequence: seq}
		case "state.event":
			a, err := s.deps.History.Event(ctx, tx, domain.ID(p.ID))
			if err != nil {
				return err
			}
			scope, err := runtime.EventScopeInTx(tx, a)
			if err != nil || !allowed[scope] && !s.servesEvent(a, scope) {
				return notFound
			}
			event := protocol.FromAccepted(a)
			event.ScopeID = string(scope)
			out = event
		case "state.events":
			// The allowed scopes' events from storage's scope index, with
			// those whose scope isn't recorded yet ("") resolved one by
			// one, so a page costs the extension's own events, not the log.
			// With a correlation or a type, that key's or type's events from
			// its index instead, kept to the same scopes. Scopes narrows the
			// allowed ones and never adds to them, and a source narrows any
			// of these.
			within := allowed
			if p.Scopes != nil {
				within = map[domain.ID]bool{}
				for _, id := range p.Scopes {
					if allowed[domain.ID(id)] {
						within[domain.ID(id)] = true
					}
				}
			}
			if len(within) == 0 {
				out, err = eventsAnswer(p, noEvents)
				return err
			}
			scopes := []domain.ID{""}
			for id := range within {
				scopes = append(scopes, id)
			}
			out, err = eventsAnswer(p, scopedEvents(tx, func(e domain.Event, scope domain.ID) bool {
				return within[scope] && (p.Type == "" || e.Type == p.Type) && (p.Source == "" || e.Source == p.Source)
			}, func(after uint64, limit int) ([]domain.AcceptedEvent, error) {
				switch k := p.Correlation; {
				case k != nil:
					return s.deps.History.CorrelationEvents(ctx, tx, domain.CorrelationKey{Source: k.Source, ExternalID: k.ExternalID}, after, limit)
				case p.Source != "":
					return s.deps.History.QueryEvents(ctx, tx, storage.EventQuery{Type: p.Type, Source: p.Source, Within: scopes, After: after, Limit: limit})
				case p.Type != "":
					return s.deps.History.TypeEvents(ctx, tx, p.Type, scopes, after, limit)
				}
				return s.deps.History.ScopeEvents(ctx, tx, scopes, after, limit)
			}))
			return err
		case "state.work_events":
			// One Work's events from the store's index, so the read follows
			// the Work's own events rather than the retained log. An
			// unknown or foreign Work's page is empty, never an existence
			// oracle. Of Work of its own kinds in a scope
			// it isn't configured for, it reads that the host ended the Work
			// because its source moved: the entry that has the source now
			// is the only one left to say so.
			read := noEvents
			if p.ID != "" {
				scopes := allowed
				if served, ok := s.servedScope(domain.ID(p.ID)); ok && !allowed[served] {
					scopes = maps.Clone(allowed)
					scopes[served] = true
				}
				w, err := tx.Work(domain.ID(p.ID))
				if err != nil && !errors.Is(err, storage.ErrNotFound) {
					return err
				}
				own := err == nil && s.ownKind(w.Kind)
				read = scopedEvents(tx, func(e domain.Event, scope domain.ID) bool {
					return scopes[scope] || own && scope == w.ScopeID && e.Type == domain.TypeSourceMoved
				}, func(after uint64, limit int) ([]domain.AcceptedEvent, error) {
					return s.deps.History.WorkEvents(ctx, tx, domain.ID(p.ID), after, limit)
				})
			}
			out, err = eventsAnswer(p, read)
			return err
		case "state.scopes":
			if p.ID != "" {
				if !allowed[domain.ID(p.ID)] {
					return notFound
				}
				sc, err := tx.Scope(domain.ID(p.ID))
				if err != nil {
					return err
				}
				out = protocol.FromScope(sc)
				return nil
			}
			scopes, err := tx.ListScopes()
			if err != nil {
				return err
			}
			list := []protocol.Scope{}
			for _, sc := range scopes {
				if allowed[sc.ID] {
					list = append(list, protocol.FromScope(sc))
				}
			}
			out = list
		case "state.waits":
			w, err := tx.Work(domain.ID(p.ID))
			if err != nil {
				return err
			}
			if !allowed[w.ScopeID] && !s.serves(w.ID, w.ScopeID) {
				return notFound
			}
			waits, err := tx.ListWaits(w.ID)
			if err != nil {
				return err
			}
			list := []protocol.Wait{}
			for _, x := range waits {
				list = append(list, protocol.FromWait(x))
			}
			out = list
		case "state.pending":
			// The input for the Work that no attempt has read, queued or
			// accepted and not yet routed: the read that tells Work that
			// has read everything from Work about to start on something
			// new, both of which are ready.
			w, err := tx.Work(domain.ID(p.ID))
			if err != nil {
				return err
			}
			if !readable(w) {
				return notFound
			}
			unread, err := runtime.UnreadInputsInTx(tx, w.ID)
			if err != nil {
				return err
			}
			list := []protocol.PendingInput{}
			for _, q := range unread {
				list = append(list, protocol.PendingInput{EventID: string(q.EventID), Sequence: q.Sequence, Type: q.Type, Binding: q.Binding, Unrouted: q.Unrouted})
			}
			out = list
		case "state.retry":
			// What the runtime will do about the Work's latest failure,
			// null when its latest attempt didn't fail.
			w, err := tx.Work(domain.ID(p.ID))
			if err != nil {
				return err
			}
			if !readable(w) {
				return notFound
			}
			st, failed, err := runtime.RetryStateInTx(tx, w.ID)
			if err != nil {
				return err
			}
			var status *protocol.RetryStatus
			if failed {
				status = &protocol.RetryStatus{ExecutionID: string(st.FailedExecutionID), Failures: st.FailureCount, Blocked: st.Blocked, Exhausted: st.Exhausted}
				if !st.EligibleAt.IsZero() {
					at := st.EligibleAt
					status.EligibleAt = &at
				}
			}
			out = status
		case "state.hold":
			// What keeps the Work from starting, null when nothing does.
			w, err := tx.Work(domain.ID(p.ID))
			if err != nil {
				return err
			}
			if !readable(w) {
				return notFound
			}
			h, held, err := runtime.HoldInTx(tx, w.ID)
			if err != nil {
				return err
			}
			var status *protocol.HoldStatus
			if held {
				status = &protocol.HoldStatus{Kind: h.Kind, Reason: h.Reason, At: h.At}
				if h.Limit != nil {
					status.Until, status.ResetsAt = &h.Limit.Until, h.Limit.ResetsAt
				}
				if c := h.Capacity; c != nil {
					status.Until, status.ResetsAt = &c.RetryAt, c.EndsAt
					status.ReasonCode, status.Detail = c.ReasonCode, c.Detail
				}
				if o := h.Outage; o != nil {
					status.Until = &o.Until
					status.ReasonCode, status.Detail = extension.ReasonOutage, o.Service+" isn't answering"
				}
				if b := h.Person; b != nil {
					status.ReasonCode, status.Detail, status.ResetsAt = extension.ReasonPersonBudget, b.Limit, b.ResetsAt
				}
				if h.Secret != nil {
					status.ReasonCode, status.Detail = domain.FailureSecret, "the secret `"+h.Secret.Name+"` isn't stored"
				}
			}
			out = status
		case "state.timers":
			timers, err := tx.ListTimers()
			if err != nil {
				return err
			}
			list := []protocol.Timer{}
			for _, t := range timers {
				if s.ownFamily(t.Event.Type) {
					list = append(list, protocol.FromTimer(t))
				}
			}
			out = list
		}
		return nil
	})
	return out, err
}

// works is the page of Work q selects that the extension may read: Work of
// its configured scopes, and of its own kinds wherever it is. Each part is
// one indexed QueryWorks (the scopes as q.Within, each own kind as q.Kind),
// and the page is the first q.Limit of their union in q.Order, so it costs
// the Work it selects, never every Work ever made. With a correlation key
// it is the one Work owning that key, when q selects it.
func (s *Service) works(tx storage.Tx, allowed map[domain.ID]bool, q storage.WorkQuery, key *domain.CorrelationKey) ([]domain.Work, error) {
	readable := func(w domain.Work) bool { return allowed[w.ScopeID] || s.ownKind(w.Kind) }
	if key != nil {
		w, err := tx.WorkByCorrelation(*key)
		if errors.Is(err, storage.ErrNotFound) || err == nil && !readable(w) {
			return []domain.Work{}, nil
		}
		if err != nil {
			return nil, err
		}
		page, _ := storage.SelectWorks([]domain.Work{w}, q)
		return page, nil
	}
	scoped := q
	scoped.Within = make([]domain.ID, 0, len(allowed))
	for id := range allowed {
		scoped.Within = append(scoped.Within, id)
	}
	slices.Sort(scoped.Within)
	parts := []storage.WorkQuery{scoped}
	if q.ScopeID == "" {
		// Own kinds are readable outside the configured scopes too; a
		// named scope is a configured one, which the first part covers.
		for _, k := range s.manifest.Provides.WorkKinds {
			if q.Kind == "" || q.Kind == k.Kind {
				own := q
				own.Kind = k.Kind
				parts = append(parts, own)
			}
		}
	}
	if len(parts) == 1 {
		return tx.QueryWorks(scoped)
	}
	seen := map[domain.ID]bool{}
	var union []domain.Work
	for _, part := range parts {
		page, err := tx.QueryWorks(part)
		if err != nil {
			return nil, err
		}
		for _, w := range page {
			if !seen[w.ID] {
				seen[w.ID] = true
				union = append(union, w)
			}
		}
	}
	page, _ := storage.SelectWorks(union, q)
	return page, nil
}

// eventReader reads the Events a request selects after a sequence, at most
// limit of them, and fewer only at the end.
type eventReader = func(after uint64, limit int) ([]protocol.AcceptedEvent, error)

func noEvents(uint64, int) ([]protocol.AcceptedEvent, error) {
	return []protocol.AcceptedEvent{}, nil
}

// eventsAnswer answers p, a state.events or state.work_events request, from
// read. A caller that predates pages takes a short answer for the end, so it
// gets as many Events as it asked for (at most MaxEventsPage), or is refused
// when they don't fit one message: never fewer as though they were the last.
func eventsAnswer(p protocol.StateParams, read eventReader) (any, error) {
	if p.Paged {
		return p.EventsPage(read)
	}
	limit := p.Limit
	if limit <= 0 || limit > protocol.MaxEventsPage {
		limit = protocol.MaxEventsPage
	}
	return read(p.After, limit)
}

// scopedEvents reads the events allowed of those read returns (ScopeEvents,
// TypeEvents, CorrelationEvents or WorkEvents). It filters before the limit:
// it reads a batch at a time until it has limit of them or read runs out, so
// it comes back short only at the end, however many other events sit between
// those allowed.
func scopedEvents(tx storage.Tx, allowed func(e domain.Event, scope domain.ID) bool, read func(after uint64, limit int) ([]domain.AcceptedEvent, error)) eventReader {
	return func(after uint64, limit int) ([]protocol.AcceptedEvent, error) {
		list := []protocol.AcceptedEvent{}
		for len(list) < limit {
			events, err := read(after, limit)
			if err != nil {
				return nil, err
			}
			for _, a := range events {
				if len(list) == limit {
					break
				}
				if scope, err := runtime.EventScopeInTx(tx, a); err == nil && allowed(a.Event, scope) {
					event := protocol.FromAccepted(a)
					event.ScopeID = string(scope)
					list = append(list, event)
				}
			}
			if len(events) < limit {
				break
			}
			after = events[len(events)-1].Sequence
		}
		return list, nil
	}
}

func (s *Service) ownFamily(t string) bool {
	for _, f := range s.manifest.Provides.Families {
		if f.Type == t {
			return true
		}
	}
	return false
}

// Derived events.

func (s *Service) accept(ctx context.Context, p protocol.EventAcceptParams) (protocol.EventAcceptResult, error) {
	var out protocol.EventAcceptResult
	scope := domain.ID(p.ScopeID)
	if p.Parent == "" {
		return out, unauthorized("event.accept derives an Event; a root Event is an Emission of kv.commit")
	}
	now := s.deps.Now()
	e, err := s.emitted(p.ScopeID, p.Event, now)
	if err != nil {
		return out, err
	}
	if err := s.checkBatch(p.Checks, p.Records, p.Deletes); err != nil {
		return out, err
	}
	var refusal error
	err = s.deps.Store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		out, refusal = protocol.EventAcceptResult{}, nil
		parent, err := s.parentInTx(tx, scope, p.Parent)
		if err != nil {
			return err
		}
		if err := s.applyKV(tx, p.Checks, nil, nil); err != nil {
			return err
		}
		accepted, added, err := runtime.AcceptDerivedInTx(tx, now, s.limits(), scope, parent.Event.ID, e)
		if errors.Is(err, runtime.ErrCausalRejected) {
			refusal = protocol.Errorf(protocol.CodeCausalLimit, "causal depth or rate bound")
			return nil // commit only the redacted diagnostic
		}
		if err != nil {
			return err
		}
		out = protocol.EventAcceptResult{Event: protocol.FromAccepted(accepted), Added: added}
		if !added {
			return nil
		}
		return s.applyKV(tx, nil, p.Records, p.Deletes)
	})
	if err != nil {
		return protocol.EventAcceptResult{}, err
	}
	if refusal != nil {
		return protocol.EventAcceptResult{}, refusal
	}
	if out.Added {
		s.nudge()
	}
	return out, nil
}

// emitted checks an Event the extension emits into scope (event.accept or
// an Emission) and completes it: its own family, source namespace and
// payload schema, no causation or execution of its own, and the host's ID
// and receipt time.
func (s *Service) emitted(scopeID string, ev protocol.Event, now time.Time) (domain.Event, error) {
	if !s.allowedScopes()[domain.ID(scopeID)] {
		return domain.Event{}, unauthorized("scope is not configured for this extension")
	}
	e := ev.Domain()
	if !s.ownFamily(e.Type) {
		return domain.Event{}, protocol.Errorf(protocol.CodeUndeclared, "family not declared")
	}
	if !protocol.SourceNamespace(s.name, e.Source) || e.DeliveryID == "" {
		return domain.Event{}, unauthorized("source is outside the extension's namespace")
	}
	if e.CausationID != "" || e.ExecutionID != "" {
		return domain.Event{}, unauthorized("causation and execution are assigned by the host")
	}
	if err := s.manifest.CheckWrite(e.Data); err != nil {
		return domain.Event{}, protocol.Errorf(protocol.CodeSchema, err.Error())
	}
	if e.ReceivedAt.IsZero() {
		e.ReceivedAt = now
	}
	if e.OccurredAt.IsZero() {
		e.OccurredAt = e.ReceivedAt
	}
	e.ID = domain.ID(protocol.EmittedEventID(e.Source, e.DeliveryID))
	return e, nil
}

// parentInTx is an emitted Event's parent: an accepted Event in scope.
func (s *Service) parentInTx(tx storage.Tx, scope domain.ID, id string) (domain.AcceptedEvent, error) {
	parent, err := tx.Event(domain.ID(id))
	if err != nil {
		return parent, unauthorized("parent is not an accepted event")
	}
	if ps, err := runtime.EventScopeInTx(tx, parent); err != nil || ps != scope {
		return parent, unauthorized("parent is outside the scope")
	}
	return parent, nil
}

func (s *Service) limits() runtime.CausalLimits {
	if s.deps.CurrentLimits != nil {
		return s.deps.CurrentLimits()
	}
	return s.deps.Limits
}

func (s *Service) arm(ctx context.Context, p protocol.TimerArmParams) error {
	if s.deps.Timers == nil {
		return protocol.Errorf(protocol.CodeUnsupported, "timers")
	}
	scope := domain.ID(p.ScopeID)
	if !s.allowedScopes()[scope] {
		return unauthorized("scope is not configured for this extension")
	}
	if !slices.Contains(s.manifest.Provides.Recurrences, p.Kind) {
		return protocol.Errorf(protocol.CodeUndeclared, "recurrence not declared")
	}
	t := p.Timer.Domain()
	if !s.ownFamily(t.Event.Type) || !protocol.SourceNamespace(s.name, t.Event.Source) {
		return unauthorized("timer event is not the extension's")
	}
	if err := s.manifest.CheckWrite(t.Event.Data); err != nil {
		return protocol.Errorf(protocol.CodeSchema, err.Error())
	}
	if err := s.deps.Timers.ArmRecurrence(ctx, scope, t, domain.Revision(p.Expected), p.Kind, p.Spec); err != nil {
		return err
	}
	s.nudge()
	return nil
}

func (s *Service) nudge() {
	if s.deps.Nudge != nil {
		s.deps.Nudge()
	}
}

func (s *Service) cancelTimer(ctx context.Context, p protocol.TimerCancelParams) error {
	if s.deps.Timers == nil {
		return protocol.Errorf(protocol.CodeUnsupported, "timers")
	}
	var own bool
	err := storage.View(ctx, s.deps.Store, s.deps.Now(), func(tx storage.Tx) error {
		t, err := tx.Timer(domain.ID(p.ID))
		if errors.Is(err, storage.ErrNotFound) {
			own = true // cancelling an absent timer is a no-op
			return nil
		}
		own = err == nil && s.ownFamily(t.Event.Type)
		return err
	})
	if err != nil {
		return err
	}
	if !own {
		return unauthorized("timer is not the extension's")
	}
	return s.deps.Timers.Cancel(ctx, domain.ID(p.ID), domain.Revision(p.Expected))
}

func (s *Service) cancelWork(ctx context.Context, p protocol.WorkCancelParams) (protocol.WorkCancelResult, error) {
	if s.deps.CancelWork == nil {
		return protocol.WorkCancelResult{}, protocol.Errorf(protocol.CodeUnsupported, "work.cancel")
	}
	var w domain.Work
	err := storage.View(ctx, s.deps.Store, s.deps.Now(), func(tx storage.Tx) error {
		var err error
		w, err = tx.Work(domain.ID(p.WorkID))
		return err
	})
	if err != nil {
		return protocol.WorkCancelResult{}, err
	}
	if !s.ownKind(w.Kind) {
		return protocol.WorkCancelResult{}, unauthorized("work is not of the extension's kinds")
	}
	id, err := s.deps.CancelWork(ctx, w.ID, domain.Revision(p.Expected), p.Reason, s.name+"/"+p.Key)
	return protocol.WorkCancelResult{EventID: string(id)}, err
}

// Artifacts.

func (s *Service) artifact(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	if s.deps.Artifacts == nil {
		return nil, protocol.Errorf(protocol.CodeUnsupported, "artifacts")
	}
	if method == "artifact.create" {
		var p protocol.ArtifactCreateParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		w, err := s.deps.Artifacts.Create(ctx, p.MediaType)
		if err != nil {
			return nil, err
		}
		id := newID()
		s.mu.Lock()
		s.writers[id] = w
		s.mu.Unlock()
		return protocol.ArtifactCreateResult{Writer: id}, nil
	}
	var target protocol.ArtifactWriteParams
	if err := jsonrpc.Params(raw, &target); err != nil {
		return nil, err
	}
	s.mu.Lock()
	w := s.writers[target.Writer]
	if method != "artifact.write" {
		delete(s.writers, target.Writer)
	}
	s.mu.Unlock()
	if w == nil {
		return nil, protocol.Errorf(protocol.CodeNotFound, "unknown artifact writer")
	}
	switch method {
	case "artifact.write":
		if len(target.Chunk) > protocol.MaxChunkBytes {
			return nil, invalid("chunk exceeds the protocol bound")
		}
		_, err := w.Write(target.Chunk)
		return struct{}{}, err
	case "artifact.commit":
		ref, err := w.Commit(ctx)
		if err != nil {
			return nil, err
		}
		s.wrote(ref)
		return protocol.FromArtifact(ref), nil
	}
	return struct{}{}, w.Close()
}

// completeArtifacts gives every ref in an executor's result the digest the
// host's store holds for it, so each ref the runtime records carries one.
// An extension built on an SDK that predates digests returns
// artifact.commit's ref without its sha256; the host reads that content to
// its end, which checks it against what the store recorded, and takes the
// digest of what it read. A ref that doesn't name stored content is
// refused, as a result naming content the host can't vouch for.
func (s *Service) completeArtifacts(ctx context.Context, refs []domain.ArtifactRef) ([]domain.ArtifactRef, error) {
	var out []domain.ArtifactRef
	for i, ref := range refs {
		if ref.SHA256 != "" {
			continue
		}
		if out == nil {
			out = slices.Clone(refs)
		}
		if s.deps.Artifacts == nil {
			return nil, invalid("an artifact reference without its digest")
		}
		r, err := s.deps.Artifacts.Open(ctx, ref)
		if err != nil {
			return nil, invalid(fmt.Sprintf("artifact %s: %v", ref.ID, err))
		}
		h := sha256.New()
		_, err = io.Copy(h, r)
		if err = errors.Join(err, r.Close()); err != nil {
			return nil, invalid(fmt.Sprintf("artifact %s: %v", ref.ID, err))
		}
		out[i].SHA256 = hex.EncodeToString(h.Sum(nil))
	}
	if out == nil {
		return refs, nil
	}
	return out, nil
}

// abandonWriters aborts every open artifact writer (the process died).
func (s *Service) abandonWriters() {
	s.mu.Lock()
	writers := s.writers
	s.writers = map[string]storage.ArtifactWriter{}
	s.mu.Unlock()
	for _, w := range writers {
		_ = w.Close()
	}
}

func (s *Service) resource(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	var p struct {
		RunID string `json:"run_id"`
	}
	if err := jsonrpc.Params(raw, &p); err != nil {
		return nil, err
	}
	s.mu.Lock()
	r := s.runs[p.RunID]
	s.mu.Unlock()
	if r == nil || r.closed {
		return nil, protocol.Errorf(protocol.CodeConflict, "run is not served by this process")
	}
	if r.resources == nil {
		return nil, protocol.Errorf(protocol.CodeUnsupported, "the binding declares no resource provider")
	}
	if method == "resource.lookup" {
		var lp protocol.ResourceLookupParams
		if err := jsonrpc.Params(raw, &lp); err != nil {
			return nil, err
		}
		res, err := r.resources.Lookup(ctx, lp.Ref)
		if err != nil {
			return nil, err
		}
		return protocol.ResourceResult{Resource: protocol.FromResource(res)}, nil
	}
	var ap protocol.ResourceAcquireParams
	if err := jsonrpc.Params(raw, &ap); err != nil {
		return nil, err
	}
	var log strings.Builder
	res, err := r.resources.Acquire(ctx, extension.ResourceRequest{Mode: ap.Mode, Params: ap.Params.Domain(), Log: &log, Files: ap.Files})
	out := protocol.ResourceResult{Resource: protocol.FromResource(res), Log: log.String()}
	if errors.Is(err, extension.ErrResourceSetup) {
		out.SetupFailed = true
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// confine serves a run's sandbox and container brokers: the provider the
// host bound to the attempt plans, launches and adopts, never the package.
// A run without one is refused, so a package can't confine itself to a
// provider its binding didn't name.
func (s *Service) confine(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	var p struct {
		RunID string `json:"run_id"`
	}
	if err := jsonrpc.Params(raw, &p); err != nil {
		return nil, err
	}
	s.mu.Lock()
	r := s.runs[p.RunID]
	s.mu.Unlock()
	if r == nil || r.closed {
		return nil, protocol.Errorf(protocol.CodeConflict, "run is not served by this process")
	}
	switch method {
	case "sandbox.plan", "container.launch":
		var lp protocol.LaunchParams
		if err := jsonrpc.Params(raw, &lp); err != nil {
			return nil, err
		}
		var plan extension.SandboxPlan
		var err error
		if method == "sandbox.plan" {
			if r.sandbox == nil {
				return nil, protocol.Errorf(protocol.CodeUnsupported, "the binding declares no sandbox")
			}
			plan, err = r.sandbox.Plan(ctx, lp.Needs.Extension(), lp.Launch.Extension())
		} else {
			if r.container == nil {
				return nil, protocol.Errorf(protocol.CodeUnsupported, "the binding declares no container")
			}
			plan, err = r.container.Launch(ctx, lp.Needs.Extension(), lp.Launch.Extension())
		}
		if err != nil {
			return nil, err
		}
		return protocol.FromSandboxPlan(plan), nil
	case "sandbox.adopt":
		var ap protocol.SandboxAdoptParams
		if err := jsonrpc.Params(raw, &ap); err != nil {
			return nil, err
		}
		if r.sandbox == nil {
			return nil, protocol.Errorf(protocol.CodeUnsupported, "the binding declares no sandbox")
		}
		return struct{}{}, r.sandbox.Adopt(ctx, ap.Parent)
	case "container.reattach":
		var ap protocol.ContainerReattachParams
		if err := jsonrpc.Params(raw, &ap); err != nil {
			return nil, err
		}
		if r.container == nil {
			return nil, protocol.Errorf(protocol.CodeUnsupported, "the binding declares no container")
		}
		plan, err := r.container.Reattach(ctx, ap.Run)
		if err != nil {
			return nil, err
		}
		return protocol.FromSandboxPlan(plan), nil
	default:
		var ap protocol.ContainerAdoptParams
		if err := jsonrpc.Params(raw, &ap); err != nil {
			return nil, err
		}
		if r.container == nil {
			return nil, protocol.Errorf(protocol.CodeUnsupported, "the binding declares no container")
		}
		exit, err := r.container.Adopt(ctx, ap.Alive)
		if err != nil {
			return nil, err
		}
		return protocol.ContainerExit{Exited: exit.Exited, ExitCode: exit.ExitCode, Interrupted: exit.Interrupted}, nil
	}
}

// LocalKV is the service's KV surface called in-process, without the wire:
// the in-process side of the shared extension KV suite.
type LocalKV struct{ S *Service }

func (k LocalKV) Get(ctx context.Context, namespace, key string) ([]byte, string, error) {
	out, err := k.S.kvGet(ctx, protocol.KVGetParams{Namespace: namespace, Key: key})
	if err != nil {
		return nil, "", err
	}
	if !out.Found {
		return nil, "", storage.ErrNotFound
	}
	return out.Entry.Value, out.Entry.Version, nil
}
func (k LocalKV) List(ctx context.Context, namespace, prefix string) ([]protocol.KVEntry, error) {
	out, err := k.S.kvList(ctx, protocol.KVListParams{Namespace: namespace, Prefix: prefix})
	return out.Entries, err
}
func (k LocalKV) Commit(ctx context.Context, b protocol.KVCommitParams) error {
	_, err := k.S.kvCommit(ctx, b)
	return err
}

// CommitBatch is Commit answering each Emission's outcome.
func (k LocalKV) CommitBatch(ctx context.Context, b protocol.KVCommitParams) (protocol.KVCommitResult, error) {
	return k.S.kvCommit(ctx, b)
}

// acquireSite is the site one provider.acquire, provider.refresh or provider.read was given,
// for site.run quoting its call while it runs.
type acquireSite struct {
	typ  string
	site extension.Site
}

// acquireStep is where one provider.acquire's steps go
// (extension.ResourceRequest.Step), for provider.step quoting its call
// while it runs.
type acquireStep struct {
	typ  string
	step func(string)
}

// site is the site a site.run names: its acquisition's or refresh's, while
// that runs, or one the host resolves for a resource type the extension declares
// with sites. Anything else is refused.
func (s *Service) site(ctx context.Context, p protocol.SiteRunParams) (extension.Site, error) {
	declared := false
	for _, r := range s.manifest.Provides.Resources {
		declared = declared || (r.Type == p.Type && r.Sites)
	}
	if !declared {
		return nil, unauthorized("the extension declares no resource type with sites by that name")
	}
	if p.Call != "" {
		s.mu.Lock()
		at, ok := s.sites[p.Call]
		s.mu.Unlock()
		if !ok || at.typ != p.Type {
			return nil, protocol.Errorf(protocol.CodeConflict, "no provider.acquire, provider.refresh or provider.read in progress under that call")
		}
		if p.Site != "" && p.Site != at.site.ID() {
			return nil, unauthorized("the call's acquisition is at another site")
		}
		return at.site, nil
	}
	if p.Site == "" {
		return nil, invalid("site.run names no call and no site")
	}
	if s.deps.Sites == nil {
		return nil, errors.Join(extension.ErrSiteUnavailable, errors.New("the host resolves no sites"))
	}
	return s.deps.Sites(ctx, p.Type, p.Site)
}
