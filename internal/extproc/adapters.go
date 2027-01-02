package extproc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
)

// Remote presents one supervised extension through the public contracts.
type Remote struct {
	p *Process
	s *Service
	m protocol.Manifest
	// skipped counts decisions answered by the host without a call because
	// the payload's schema is unreadable by the running manifest.
	skipped atomic.Int64
	// described are the describe lines of the config objects validate
	// accepted lately (Described).
	described describedCache
	// hooks are the turns of the extension's webhook requests (Webhook).
	hooks webhookTurns
}

// NewRemote adapts a started process and its service.
func NewRemote(p *Process, s *Service) *Remote {
	return &Remote{p: p, s: s, m: p.o.Found.Manifest}
}

// Process returns the supervised process.
func (r *Remote) Process() *Process { return r.p }

// Manifest returns the extension's manifest.
func (r *Remote) Manifest() protocol.Manifest { return r.m }

// Service returns the extension's scoped host service.
func (r *Remote) Service() *Service { return r.s }

// SchemaSkips counts host-side deterministic answers for unreadable
// payload schemas (route no-match, filter false, generic render).
func (r *Remote) SchemaSkips() int64 { return r.skipped.Load() }

func (r *Remote) readable(p domain.Payload) bool {
	if r.m.PayloadStatus(p).Readable() {
		return true
	}
	r.skipped.Add(1)
	return false
}

func schemaError(err error) error { return protocol.Errorf(protocol.CodeSchema, err.Error()) }

// answered reports whether a call that failed (a dependency.filter, a
// validate) reached a live extension that answered with a failure of its own
// about what it was asked, as opposed to no answer: a dead transport, the deadline, or a process that
// is overloaded, shutting down or refusing a reentrant call.
func answered(err error) bool {
	if errors.As(err, new(*extension.OperationError)) {
		return true
	}
	var p *protocol.Error
	if !errors.As(err, &p) {
		return false
	}
	switch p.Code {
	case protocol.CodeOverloaded, protocol.CodeShuttingDown, protocol.CodeCancelled, protocol.CodeReentrant:
		return false
	}
	return true
}

// filterRefused reports whether a dependency.filter call failed with the
// extension's own definite refusal (it can't read the Event, or the call
// isn't declared), which asking again would repeat, rather than with no
// answer (a timeout, a transport failure, an overloaded or restarting
// process).
func filterRefused(err error) bool {
	if errors.As(err, new(*extension.OperationError)) {
		return true
	}
	var p *protocol.Error
	if !errors.As(err, &p) {
		return false
	}
	switch p.Code {
	case protocol.CodeSchema, protocol.CodeInvalid, protocol.CodeUndeclared, protocol.CodeMethodNotFound:
		return true
	}
	return false
}

// Ingress.

// Ingress returns the adapter of a source the extension registered at
// configure (protocol.SourceDecl).
func (r *Remote) Ingress(decl protocol.SourceDecl) extension.Ingress {
	spec := extension.IngressSpec{}
	for _, f := range decl.Families {
		spec.Families = append(spec.Families, extension.EventFamily{Type: f.Type, ReDerivable: f.ReDerivable, Loss: f.Loss})
	}
	return &remoteIngress{r: r, name: decl.Name, spec: spec}
}

type remoteIngress struct {
	r    *Remote
	name string
	spec extension.IngressSpec
}

func (i *remoteIngress) Spec() extension.IngressSpec { return i.spec }

// Push carries one delivery, asking again while the extension is at its
// request limit: its sender may never send it again. A crash mid-call is
// protocol.ErrTransport: nothing was accepted, so the delivery is not
// acknowledged (reconcile is the backstop).
func (i *remoteIngress) Push(ctx context.Context, s extension.Source, d extension.Delivery) (extension.PushResult, error) {
	return i.push(ctx, i.r.p.CallAdmitted, s, d)
}

func (i *remoteIngress) push(ctx context.Context, call func(context.Context, string, any, any) error, s extension.Source, d extension.Delivery) (extension.PushResult, error) {
	var out protocol.PushResult
	if err := call(ctx, "ingress.push", protocol.IngressPushParams{Name: i.name, Source: protocol.FromSource(s), Delivery: protocol.FromDelivery(d)}, &out); err != nil {
		return extension.PushResult{}, err
	}
	res := out.Extension()
	for _, o := range res.Observations {
		if err := i.r.m.CheckWrite(o.Event.Data); err != nil {
			return extension.PushResult{}, schemaError(err)
		}
	}
	for _, e := range res.Events {
		if err := i.r.m.CheckWrite(e.Data); err != nil {
			return extension.PushResult{}, schemaError(err)
		}
	}
	return res, nil
}

// PushWithin is Push with a limit on the extension's own time
// (runtime.TimedPusher): reading a delivery may itself write to the host's
// database.
func (i *remoteIngress) PushWithin(ctx context.Context, limit time.Duration, s extension.Source, d extension.Delivery) (extension.PushResult, error) {
	defer i.r.s.own.asked(ctx)()
	ctx, release := i.r.s.own.limit(ctx, limit)
	defer release()
	res, err := i.push(ctx, i.r.p.callUntilAdmitted, s, d)
	if err = outOfTime(ctx, err); errors.Is(err, errOutOfTime) {
		err = runtime.ErrPushTimeout
	}
	return res, err
}

// Reconcile carries one page. A crash mid-page is a failed page: no absence
// is inferred and no checkpoint advances.
func (i *remoteIngress) Reconcile(ctx context.Context, s extension.Scan) (extension.Snapshot, error) {
	var out protocol.Snapshot
	if err := i.r.p.Call(ctx, "ingress.reconcile", protocol.IngressReconcileParams{Name: i.name, Scan: protocol.FromScan(s)}, &out); err != nil {
		return extension.Snapshot{}, err
	}
	snap := out.Extension()
	for _, o := range snap.Observations {
		if err := i.r.m.CheckWrite(o.Event.Data); err != nil {
			return extension.Snapshot{}, schemaError(err)
		}
	}
	return snap, nil
}

// Routing and in-transaction callbacks.

// RouteHandler returns the route handler adapter. An event whose payload
// schema the running manifest cannot read is answered "no match" by the
// host without a call, so the outcome is deterministic. A handler the
// manifest declares with samples is also an extension.RouteSampler.
func (r *Remote) RouteHandler(handler string) extension.RouteHandler {
	match := r.routeMatch(handler)
	for _, d := range r.m.Provides.Routes {
		if d.Handler == handler && d.Samples {
			return remoteSampler{routeFunc: match, r: r, handler: handler}
		}
	}
	return match
}

// routeMatch asks again while the extension is at its request limit, within
// the router's deadline: failing the route instead would leave the Event, and
// its Work's later input, waiting for the router's next try.
func (r *Remote) routeMatch(handler string) routeFunc {
	return routeFunc(func(ctx context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
		if !r.readable(in.Event.Event.Data) {
			return extension.Skip("the extension does not read this event's data schema"), nil
		}
		var out protocol.RouteDecision
		if err := r.p.CallAdmitted(ctx, "route.match", protocol.RouteMatchParams{Handler: handler, Input: protocol.FromRouteInput(in)}, &out); err != nil {
			if protocol.Panicked(err) {
				// It answered, so this is its verdict on the Event even if
				// its process has gone since.
				return extension.RouteDecision{}, fmt.Errorf("%w in extension %s, whose log has the stack: %w", runtime.ErrHandlerPanicked, r.m.Name, err)
			}
			if r.p.Err() != nil {
				// It has no process and won't get one by itself: that is
				// no verdict on the Event, which waits for it.
				return extension.RouteDecision{}, fmt.Errorf("%w: %w", runtime.ErrHandlerNotRunning, err)
			}
			return extension.RouteDecision{}, err
		}
		d := out.Extension()
		if undeclaredKind(d, in.Work, r.ownKind) {
			return extension.RouteDecision{}, protocol.Errorf(protocol.CodeUndeclared, "work kind not declared")
		}
		if d.RequestedBy != "" && !extension.MayVouchFor(r.m.Name, in.Event.Event.Actor, d.RequestedBy) {
			// Somebody else's budget would be charged for the Work.
			return extension.RouteDecision{}, protocol.Errorf(protocol.CodeUndeclared, "requested_by is neither one of the extension's own people nor the event's actor")
		}
		if err := extension.ValidateDisplay(d.Display); err != nil {
			// A display is optional: drop it rather than stop routing.
			// Certification refuses it (routes.decisions).
			r.p.o.Log.Warn("extension route display dropped", "extension", r.m.Name, "handler", handler, "reason", err.Error())
			d.Display = nil
		}
		return d, nil
	})
}

// undeclaredKind reports whether a route's decision d, for input of
// Work w (nil for none), would create Work of a kind the extension does
// not declare. A route creates Work only of its extension's kinds, except
// a successor that carries on the finished Work it was asked about as
// that Work's own kind (a reply to the Slack post of a finished webhook
// delivery): that creates no new kind of Work.
func undeclaredKind(d extension.RouteDecision, w *domain.Work, own func(string) bool) bool {
	if !d.Match || d.Kind == "" || own(d.Kind) {
		return false
	}
	return !(d.Successor && w != nil && w.State.Terminal() && d.Kind == w.Kind)
}

type routeFunc func(context.Context, extension.RouteInput) (extension.RouteDecision, error)

// remoteSampler carries route.samples. Samples are an aid to a route trace,
// so a failed call or a sample whose payload the extension may not write is
// logged and left out rather than failing the list.
type remoteSampler struct {
	routeFunc
	r       *Remote
	handler string
}

func (s remoteSampler) Samples(ctx context.Context, in extension.SampleInput) []extension.RouteSample {
	var out protocol.RouteSamplesResult
	if err := s.r.p.Call(ctx, "route.samples", protocol.RouteSamplesParams{Handler: s.handler, Scope: protocol.FromScope(in.Scope), Route: protocol.FromRoute(in.Route), Now: in.Now}, &out); err != nil {
		s.r.p.o.Log.Warn("extension route samples failed", "extension", s.r.m.Name, "handler", s.handler, "reason", err.Error())
		return nil
	}
	var samples []extension.RouteSample
	for _, x := range out.Samples {
		if err := s.r.m.CheckWrite(x.Event.Data.Domain()); err != nil {
			s.r.p.o.Log.Warn("extension route sample dropped", "extension", s.r.m.Name, "handler", s.handler, "sample", x.ID, "reason", err.Error())
			continue
		}
		samples = append(samples, x.Extension())
	}
	return samples
}

func (f routeFunc) Match(ctx context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	return f(ctx, in)
}

func (r *Remote) ownKind(kind string) bool {
	for _, k := range r.m.Provides.WorkKinds {
		if k.Kind == kind {
			return true
		}
	}
	return false
}

// Recurrence returns the bounded in-transaction recurrence callback. A
// timeout or crash returns an error, which aborts the timer's
// fire-and-rearm transaction; the timer stays due and is retried.
func (r *Remote) Recurrence(kind string) runtime.RecurrenceFunc {
	return func(spec []byte, fired domain.Timer, now time.Time) (*domain.Event, *domain.Timer, error) {
		var out protocol.RecurrenceNextResult
		if err := r.p.CallInTx(context.Background(), "recurrence.next", protocol.RecurrenceNextParams{Kind: kind, Spec: spec, Fired: protocol.FromTimer(fired), Now: now}, &out); err != nil {
			return nil, nil, err
		}
		var occ *domain.Event
		var next *domain.Timer
		if out.Occurrence != nil {
			e := out.Occurrence.Domain()
			if !r.s.ownFamily(e.Type) || !protocol.SourceNamespace(r.m.Name, e.Source) {
				return nil, nil, protocol.Errorf(protocol.CodeUnauthorized, "occurrence is not the extension's")
			}
			if err := r.m.CheckWrite(e.Data); err != nil {
				return nil, nil, schemaError(err)
			}
			occ = &e
		}
		if out.Next != nil {
			t := out.Next.Domain()
			next = &t
		}
		return occ, next, nil
	}
}

// WorkKind returns the declared lifecycle policy of an own Work kind. Its
// trigger selection is a bounded in-transaction call; on a timeout or crash
// it returns -1, the runtime's documented fallback (the first input).
func (r *Remote) WorkKind(kind string) (runtime.WorkKindPolicy, bool) {
	for _, k := range r.m.Provides.WorkKinds {
		if k.Kind != kind {
			continue
		}
		policy := runtime.WorkKindPolicy{Standing: k.Standing, RunOnce: k.RunOnce}
		if k.Trigger {
			policy.Trigger = func(inputs []domain.Event) int {
				var out protocol.WorkKindTriggerResult
				if err := r.p.CallInTx(context.Background(), "work_kind.trigger", protocol.WorkKindTriggerParams{Kind: kind, Inputs: protocol.FromEvents(inputs)}, &out); err != nil {
					return -1
				}
				return out.Index
			}
		}
		return policy, true
	}
	return runtime.WorkKindPolicy{}, false
}

// Toolbelt registration.

// Registration returns the toolbelt registration of the extension's
// declared operations; the toolbelt applies the same authority, family,
// causation and limit checks as for an in-process registration.
func (r *Remote) Registration() extension.Registration {
	reg := extension.Registration{Version: extension.ContractVersion, Name: r.m.Name}
	for _, f := range r.m.Provides.Families {
		reg.EventTypes = append(reg.EventTypes, f.Type)
		if f.Sealed {
			reg.SealedEventTypes = append(reg.SealedEventTypes, f.Type)
		}
	}
	for _, decl := range r.m.Provides.Operations {
		name := decl.Name
		op := extension.Operation{Name: name, Summary: decl.Summary, Input: decl.Input, Guidance: decl.Guidance, Wants: decl.Wants, Serves: decl.Serves, ReadOnly: decl.ReadOnly, SecretOutput: decl.SecretOutput, Answers: decl.Answers}
		params := func(ctx context.Context, a extension.Authority, in domain.Payload) protocol.OperationParams {
			return protocol.OperationParams{Operation: name, Authority: protocol.FromAuthority(a), Input: protocol.FromPayload(in), RequestID: extension.CallRequestID(ctx)}
		}
		switch decl.Kind {
		case protocol.OperationHandler:
			op.Handler = func(ctx context.Context, a extension.Authority, in domain.Payload) (domain.Payload, error) {
				var out protocol.OperationResult
				defer r.s.grantCall(a)()
				defer r.s.grantReads(extension.CallFiles(ctx))()
				if err := r.p.Call(ctx, "operation.call", params(ctx, a, in), &out); err != nil {
					return domain.Payload{}, err
				}
				return r.s.handedFile(out.Output.Domain())
			}
		case protocol.OperationWait:
			op.Wait = func(ctx context.Context, a extension.Authority, in domain.Payload) (extension.WaitPlan, error) {
				var out protocol.WaitPlan
				defer r.s.grantCall(a)()
				if err := r.p.Call(ctx, "operation.wait", params(ctx, a, in), &out); err != nil {
					return extension.WaitPlan{}, err
				}
				return out.Extension(), nil
			}
		case protocol.OperationEmit:
			op.Emit = func(ctx context.Context, a extension.Authority, in domain.Payload) (extension.EmitPlan, error) {
				var out protocol.EmitPlan
				defer r.s.grantCall(a)()
				if err := r.p.Call(ctx, "operation.emit", params(ctx, a, in), &out); err != nil {
					return extension.EmitPlan{}, err
				}
				plan := extension.EmitPlan{Event: out.Event.Domain(), Cause: domain.ID(out.Cause), Once: out.Once}
				if err := r.m.CheckWrite(plan.Event.Data); err != nil {
					return extension.EmitPlan{}, schemaError(err)
				}
				if out.CommitID != "" {
					commit := out.CommitID
					plan.Commit = func(em extension.Emitted) (extension.EmitCommit, error) {
						var c protocol.EmitCommit
						if err := r.p.CallInTx(context.Background(), "emit.commit", protocol.EmitCommitParams{CommitID: commit, Emitted: protocol.FromEmitted(em)}, &c); err != nil {
							return extension.EmitCommit{}, err
						}
						return c.Extension(), nil
					}
				}
				return plan, nil
			}
		}
		reg.Operations = append(reg.Operations, op)
	}
	if r.m.Provides.DependencyFilter {
		// A payload the manifest can't read, or a call the extension
		// refuses as unreadable or undeclared, is a definite "does not
		// match": asking again would get the same answer. A timeout, a
		// crash or a restart is no answer at all, so it is an error and
		// core asks about the Event again for as long as it lasts; a
		// dependency such as a merge happens once, so passing it by would
		// strand the wait. A failure the live extension returned about the
		// Event (extension.ErrFilterFailed) is asked again within a bound.
		reg.DependencyFilter = func(filter domain.Payload, e domain.Event) (bool, error) {
			if !r.readable(e.Data) {
				return false, nil
			}
			var out protocol.DependencyFilterResult
			if err := r.p.CallInTx(context.Background(), "dependency.filter", protocol.DependencyFilterParams{Filter: protocol.FromPayload(filter), Event: protocol.FromEvent(e)}, &out); err != nil {
				if filterRefused(err) {
					return false, nil
				}
				if answered(err) {
					return false, fmt.Errorf("%w: %w", extension.ErrFilterFailed, err)
				}
				return false, err
			}
			return out.Match, nil
		}
	}
	if r.m.Provides.OperationGate && r.m.Allows(protocol.PermissionOperationGate) {
		// The gate needs the operator's consent at install (the
		// operation.gate permission), and sees only calls in scopes the
		// package is configured for. A gate that cannot answer (a timeout,
		// a crash, an unreadable plan) refuses: the host fails closed.
		reg.Gate = func(ctx context.Context, a extension.Authority, c extension.GateCall) (*extension.WaitPlan, error) {
			if r.s == nil || r.s.deps.Scopes == nil || !r.s.allowedScopes()[a.ScopeID] {
				return nil, nil
			}
			var out protocol.OperationGateResult
			if err := r.p.Call(ctx, "operation.gate", protocol.OperationGateParams{Operation: c.Operation, Owner: c.Owner, Authority: protocol.FromAuthority(a), Input: protocol.FromPayload(c.Input), Capability: c.Capability, Wants: c.Wants}, &out); err != nil {
				var oe *extension.OperationError
				if errors.As(err, &oe) {
					return nil, oe
				}
				return nil, &extension.OperationError{Code: "gate_failed", Message: r.m.Name + " could not decide whether this call may proceed, so it was refused"}
			}
			if out.Wait == nil {
				return nil, nil
			}
			plan := out.Wait.Extension()
			return &plan, nil
		}
	}
	if r.m.Provides.StartGate && r.m.Allows(protocol.PermissionStartGate) {
		// Like the operation gate: consented to at install, asked only
		// about Work in the package's scopes, and failing closed.
		reg.StartGate = func(ctx context.Context, c extension.StartCall) (*extension.StartHold, error) {
			if r.s == nil || r.s.deps.Scopes == nil || !r.s.allowedScopes()[c.Work.ScopeID] {
				return nil, nil
			}
			var out protocol.WorkAdmitResult
			if err := r.p.Call(ctx, "work.admit", protocol.WorkAdmitParams{Work: protocol.FromWork(c.Work), Binding: c.Binding, Event: protocol.FromEvent(c.Event)}, &out); err != nil {
				return nil, err
			}
			if out.Hold == nil {
				return nil, nil
			}
			return &extension.StartHold{Reason: out.Hold.Reason}, nil
		}
	}
	return reg
}

// Render renders an own event for an agent prompt; an unreadable payload
// or a failed call falls back to the host's generic rendering (false).
func (r *Remote) Render(ctx context.Context, e domain.Event) (string, bool) {
	if !r.m.Provides.Render || !r.readable(e.Data) {
		return "", false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var out protocol.EventRenderResult
	if err := r.p.Call(ctx, "event.render", protocol.EventRenderParams{Event: protocol.FromEvent(e)}, &out); err != nil {
		return "", false
	}
	return out.Text, out.OK
}

// DescribeEvents asks the package what its own Events say to a person
// reading work's history (event.describe). One whose payload the manifest
// can't read isn't asked about, one it wasn't asked about is dropped, and so
// is one that can't be shown (extension.EventDescription.Validate). It is
// asked only about Work in scopes the package is configured for.
func (r *Remote) DescribeEvents(ctx context.Context, work domain.Work, events []domain.Event) (map[domain.ID]extension.EventDescription, error) {
	if !r.m.Provides.DescribeEvents {
		return nil, nil
	}
	if r.s == nil || r.s.deps.Scopes == nil || !r.s.allowedScopes()[work.ScopeID] {
		return nil, nil
	}
	out := map[domain.ID]extension.EventDescription{}
	var asked []protocol.Event
	for _, e := range events {
		if r.readable(e.Data) {
			asked = append(asked, protocol.FromEvent(e))
		}
	}
	for part := range slices.Chunk(asked, extension.MaxDescribeEvents) {
		known := map[string]bool{}
		for _, e := range part {
			known[e.ID] = true
		}
		var res protocol.EventDescribeResult
		if err := r.p.Call(ctx, "event.describe", protocol.EventDescribeParams{Work: protocol.FromWork(work), Events: part}, &res); err != nil {
			return nil, err
		}
		for _, w := range res.Descriptions {
			d := w.Extension()
			if d.Item != nil && !protocol.SourceNamespace(r.m.Name, d.Item.Key.Source) {
				d.Item = nil // another extension's item isn't its to speak of
			}
			if known[w.EventID] && d.Validate() == nil {
				out[domain.ID(w.EventID)] = d
			}
		}
	}
	return out, nil
}

// DeliveryAddresses asks the package where outside services send what its
// entries take (address.list). One that can't be shown, names a source the
// latest configure didn't register or a path it didn't declare is dropped:
// the operator is never told to paste an address the package doesn't serve.
func (r *Remote) DeliveryAddresses(ctx context.Context) ([]extension.DeliveryAddress, error) {
	if !r.m.Provides.Addresses {
		return nil, nil
	}
	var res protocol.AddressListResult
	if err := r.p.Call(ctx, "address.list", struct{}{}, &res); err != nil {
		return nil, err
	}
	return ownAddresses(res, r.p.Configured()), nil
}

// ownAddresses are the addresses of res that can be shown and that the
// configure result bears out, each once.
func ownAddresses(res protocol.AddressListResult, configured protocol.ConfigureResult) []extension.DeliveryAddress {
	var out []extension.DeliveryAddress
	for _, w := range res.Addresses {
		a := w.Extension()
		if a.Validate() != nil || !registers(configured, a.Source) || !a.Secret && !serves(configured, a.Path) {
			continue
		}
		if slices.ContainsFunc(out, func(o extension.DeliveryAddress) bool { return o.Source == a.Source && o.Name == a.Name }) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// revealTimeout bounds address.reveal, which may resolve a secret through a
// command or a service, as a deep check does.
const revealTimeout = 20 * time.Second

// RevealAddress asks the package for the path of an address it lists as
// secret (address.reveal), refusing one the package doesn't serve. No error
// carries the path.
func (r *Remote) RevealAddress(ctx context.Context, source, name string) (string, error) {
	if !r.m.Provides.Addresses {
		return "", extension.ErrUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, revealTimeout)
	defer cancel()
	var res protocol.AddressRevealResult
	if err := r.p.Call(ctx, "address.reveal", protocol.AddressRevealParams{Source: source, Name: name}, &res); err != nil {
		return "", err
	}
	if configured := r.p.Configured(); !registers(configured, source) || !serves(configured, res.Path) {
		return "", &extension.OperationError{Code: "address_invalid", Message: "the extension answered with an address it doesn't serve"}
	}
	return res.Path, nil
}

// registers reports whether a configure result registered the source.
func registers(res protocol.ConfigureResult, source string) bool {
	return slices.ContainsFunc(res.Sources, func(s protocol.SourceDecl) bool { return s.Name == source })
}

// serves reports whether an address's path is one a configure result
// declared, or beneath one, as the webhook listener would match it.
func serves(res protocol.ConfigureResult, path string) bool {
	path, err := extension.AddressPath(path)
	return err == nil && slices.ContainsFunc(res.WebhookPaths, func(mount string) bool {
		return path == mount || strings.HasPrefix(path, strings.TrimSuffix(mount, "/")+"/")
	})
}

// Target resolves a wait target of a kind the package declares (manifest
// targets) through target.resolve, only in scopes the package is
// configured for: it never learns another scope's targets, and never
// claims one there; a failed call resolves nothing.
func (r *Remote) Target(kind string) func(ctx context.Context, scope domain.ID, name string) (domain.CorrelationKey, []string, bool) {
	return func(ctx context.Context, scope domain.ID, name string) (domain.CorrelationKey, []string, bool) {
		if !r.s.allowedScopes()[scope] {
			return domain.CorrelationKey{}, nil, false
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var out protocol.TargetResolveResult
		if err := r.p.Call(ctx, "target.resolve", protocol.TargetResolveParams{ScopeID: string(scope), Kind: kind, Name: name}, &out); err != nil || !out.OK {
			return domain.CorrelationKey{}, nil, false
		}
		// Only the package's own Event families end its targets.
		for _, t := range out.Types {
			if !r.s.ownFamily(t) {
				return domain.CorrelationKey{}, nil, false
			}
		}
		return out.Key.Domain(), out.Types, true
	}
}

// SegmentEnded tells the package an execution's container segment ended
// (segment.ended), so it revokes what it issued for it. It is best effort
// (the package sweeps what it misses itself), so it doesn't wait: the call
// runs on its own goroutine with its own deadline, and a slow package
// never holds up the execution's settle.
func (r *Remote) SegmentEnded(_ context.Context, execution domain.ID) {
	if !r.m.Provides.SegmentEnd {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = r.p.Call(ctx, "segment.ended", protocol.SegmentEndedParams{ExecutionID: string(execution)}, nil)
	}()
}

// eraseTimeout bounds one work.erased: an extension may have many records to
// go through, and one that runs out is told again on a later pass.
const eraseTimeout = 2 * time.Minute

// ErasesWork says whether the package takes part when Work is erased.
func (r *Remote) ErasesWork() bool { return r.m.Provides.WorkErased }

// EraseWork has the package take the words out of what it keeps of Work an
// operator had erased (work.erased). One that doesn't take part is
// extension.ErrUnsupported.
func (r *Remote) EraseWork(ctx context.Context, e extension.WorkErasure) ([]domain.CorrelationKey, error) {
	if !r.ErasesWork() {
		return nil, extension.ErrUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, eraseTimeout)
	defer cancel()
	defer r.s.grantErasure(e)()
	var out protocol.WorkErasedResult
	err := r.p.Call(ctx, "work.erased", protocol.FromWorkErasure(e), &out)
	var eventsOn []domain.CorrelationKey
	for _, k := range out.EventsOn {
		eventsOn = append(eventsOn, k.Domain())
	}
	return eventsOn, err
}

// Task runs one declared background pass.
func (r *Remote) Task(ctx context.Context, task string) error {
	_, err := r.RunTask(ctx, task)
	return err
}

// RunTask runs one declared background pass and returns what the task said
// about its next run. An older package's empty result keeps its interval.
func (r *Remote) RunTask(ctx context.Context, task string) (protocol.TaskRunResult, error) {
	var out protocol.TaskRunResult
	err := r.p.Call(ctx, "task.run", protocol.TaskRunParams{Task: task}, &out)
	return out, err
}

// Check runs one declared doctor check on the host's view of the
// configuration.
func (r *Remote) Check(ctx context.Context, check string, deep bool, cfg protocol.CheckConfig) (protocol.CheckRunResult, error) {
	var out protocol.CheckRunResult
	err := r.p.Call(ctx, "check.run", protocol.CheckRunParams{Check: check, Deep: deep, Config: cfg}, &out)
	return out, err
}

// Executors.

// Executor returns the adapter of a declared executor. Every optional
// control is implemented; one the manifest does not declare returns
// extension.ErrUnsupported without a call (so a stop is never confirmed and
// replacement stays blocked, exactly as for an executor without Stop).
func (r *Remote) Executor(name string) (extension.Executor, bool) {
	for _, x := range r.m.Provides.Executors {
		if x.Name == name {
			return &remoteExecutor{r: r, decl: x}, true
		}
	}
	return nil, false
}

type remoteExecutor struct {
	r    *Remote
	decl protocol.ExecutorDecl
}

func (e *remoteExecutor) Capabilities() domain.Capabilities { return e.decl.Capabilities.Domain() }

// ValidateConfig checks a binding's executor config through validate
// (config.ConfigValidator), so a binding is refused at load or apply time,
// exactly as for an in-process executor.
func (e *remoteExecutor) ValidateConfig(raw json.RawMessage, secretNames []string) error {
	return e.ValidateConfigWithResource(raw, secretNames, false)
}

// ValidateConfigWithResource is ValidateConfig for a binding that has a
// resource or doesn't (extension.ResourceConfigValidator).
func (e *remoteExecutor) ValidateConfigWithResource(raw json.RawMessage, secretNames []string, resource bool) error {
	return e.r.ExecutorValidator(e.decl.Name)(raw, secretNames, resource)
}

// ConfigWarnings are the package's warnings about a valid binding config
// (config.ConfigWarner), asked through validate with kind executor; none
// when the call fails or an older package answers without any.
func (e *remoteExecutor) ConfigWarnings(raw json.RawMessage) []string {
	return e.r.ExecutorWarnings(e.decl.Name)(raw)
}

// ResourceMode is the resource mode a binding config makes the executor
// request (config.ResourceModer), asked through validate when the manifest
// declares resource_mode; "" (the resource config's default) otherwise.
func (e *remoteExecutor) ResourceMode(raw json.RawMessage) string {
	if !e.decl.ResourceMode {
		return ""
	}
	return e.r.ExecutorResourceMode(e.decl.Name)(raw)
}

// Playbook is the playbook a binding config starts the executor's turns
// on (extension.PlaybookNamer), asked through validate when the manifest
// declares playbook; "" otherwise.
func (e *remoteExecutor) Playbook(raw json.RawMessage) string {
	if !e.decl.Playbook {
		return ""
	}
	return e.r.ExecutorPlaybook(e.decl.Name)(raw)
}

// FolderConfig adapts a binding config from an included folder
// (extension.FolderConfigurer), asked through validate when the manifest
// declares folder_config; the config unchanged otherwise.
func (e *remoteExecutor) FolderConfig(raw json.RawMessage, folder string, resource bool) (json.RawMessage, error) {
	if !e.decl.FolderConfig {
		return raw, nil
	}
	return e.r.ExecutorFolderConfig(e.decl.Name)(raw, folder, resource)
}

// SessionPaths are the paths under a Work's container home the manifest
// says hold the executor's session (extension.SessionKeeper).
func (e *remoteExecutor) SessionPaths() []string { return e.decl.SessionPaths }

// LaunchNeeds is what every confined launch of a binding config needs
// (extension.LaunchNeeder), asked through validate when the manifest
// declares launch_needs; none otherwise.
func (e *remoteExecutor) LaunchNeeds(raw json.RawMessage) extension.SandboxNeeds {
	return e.LaunchNeedsPassing(raw, nil)
}

// LaunchNeedsPassing is LaunchNeeds for a binding whose pass_env names
// passEnv (extension.PassedEnvLaunchNeeder).
func (e *remoteExecutor) LaunchNeedsPassing(raw json.RawMessage, passEnv []string) extension.SandboxNeeds {
	if !e.decl.LaunchNeeds {
		return extension.SandboxNeeds{}
	}
	return e.r.ExecutorLaunchNeeds(e.decl.Name)(raw, passEnv)
}

// VersionProbe is the command that shows the executor is installed where a
// binding config runs it (extension.VersionProber), asked through validate
// when the manifest declares version_probe; none otherwise.
func (e *remoteExecutor) VersionProbe(raw json.RawMessage) ([]string, []string) {
	if !e.decl.VersionProbe {
		return nil, nil
	}
	return e.r.ExecutorVersionProbe(e.decl.Name)(raw)
}

// open binds the RunRequest's trusted callbacks to a fresh run ID. The run
// remembers the last metadata persisted through it, so the host can
// re-adopt the execution after the extension crashes.
func (e *remoteExecutor) open(req extension.RunRequest) (string, *trackedRun) {
	id := newID()
	t := &trackedRun{}
	persist := req.PersistRecovery
	e.r.s.openRun(id, &run{resources: req.Context.Resources, sandbox: req.Context.Sandbox, container: req.Context.Container, answered: req.Answered, persist: func(p domain.Payload) error {
		if persist == nil {
			return protocol.Errorf(protocol.CodeUnsupported, "no persistence")
		}
		err := persist(p)
		t.mu.Lock()
		if err != nil {
			t.persistErr = err
		} else {
			t.state, t.persisted = p, true
		}
		t.mu.Unlock()
		return err
	}})
	return id, t
}

type trackedRun struct {
	mu         sync.Mutex
	state      domain.Payload
	persisted  bool
	persistErr error
}

func (e *remoteExecutor) start(ctx context.Context, method string, req extension.RunRequest, state *domain.Payload) (extension.RunHandle, error) {
	id, t := e.open(req)
	params := protocol.ExecutorRunParams{Executor: e.decl.Name, RunID: id, Request: protocol.FromRunRequest(req)}
	if state != nil {
		s := protocol.FromPayload(*state)
		params.State = &s
		t.state, t.persisted = *state, true
	}
	gen := e.r.p.Generation()
	var out protocol.ExecutorRunResult
	if err := e.r.p.CallAdmitted(ctx, method, params, &out); err != nil {
		e.r.s.closeRun(id)
		t.mu.Lock()
		perr := t.persistErr
		t.mu.Unlock()
		if perr != nil {
			// The extension failed because the host refused persistence:
			// report the host's own error, not its echo.
			return nil, perr
		}
		if protocol.ErrorCode(err) == protocol.CodeOverloaded && method != "executor.recover" {
			// Refused, so nothing ran: the Work waits without spending a retry.
			return nil, &extension.NoCapacityError{Reason: "the extension is at its request limit", Executor: true}
		}
		if method == "executor.recover" {
			err = undecided(err)
		}
		return nil, err
	}
	return &remoteHandle{e: e, run: id, handle: out.Handle, gen: gen, req: req, t: t}, nil
}

// undecided is the error of an executor.recover or executor.wait. An extension
// that crashed, is stopping, isn't running or had no room for the call never
// answered it, which says nothing of the run: it is left going and recovered
// again (extension.ErrAdoptionUnavailable). Any other error is the extension's
// answer.
func undecided(err error) error {
	code := protocol.ErrorCode(err)
	if errors.Is(err, protocol.ErrTransport) || errors.Is(err, ErrStopped) || errors.Is(err, ErrRefused) || errors.Is(err, ErrNotRunning) ||
		code == protocol.CodeShuttingDown || code == protocol.CodeOverloaded {
		return errors.Join(extension.ErrAdoptionUnavailable, err)
	}
	return err
}

func (e *remoteExecutor) Run(ctx context.Context, req extension.RunRequest) (extension.RunHandle, error) {
	return e.start(ctx, "executor.run", req, nil)
}

func (e *remoteExecutor) Recover(ctx context.Context, req extension.RunRequest, state domain.Payload) (extension.RunHandle, error) {
	return e.start(ctx, "executor.recover", req, &state)
}

func (e *remoteExecutor) Resume(ctx context.Context, req extension.RunRequest, state domain.Payload) (extension.RunHandle, error) {
	if !e.decl.Capabilities.Resume {
		return nil, extension.ErrUnsupported
	}
	return e.start(ctx, "executor.resume", req, &state)
}

func (e *remoteExecutor) target(ctx context.Context, method string, declared bool, p protocol.ExecutorTargetParams, out any) error {
	if !declared {
		return extension.ErrUnsupported
	}
	p.Executor = e.decl.Name
	return e.r.p.CallAdmitted(ctx, method, p, out)
}

func (e *remoteExecutor) Interrupt(ctx context.Context, id domain.ID) error {
	return e.target(ctx, "executor.interrupt", e.decl.Capabilities.Interrupt, protocol.ExecutorTargetParams{ExecutionID: string(id)}, nil)
}

// Inject keeps the contract's three answers: nil (accepted for delivery),
// ErrNotAccepting (definitely not delivered) and anything else, including a
// crash mid-call, ambiguous.
func (e *remoteExecutor) Inject(ctx context.Context, id domain.ID, ev domain.Event) error {
	w := protocol.FromEvent(ev)
	return e.target(ctx, "executor.inject", e.decl.Capabilities.Inject, protocol.ExecutorTargetParams{ExecutionID: string(id), Event: &w}, nil)
}

func (e *remoteExecutor) Stop(ctx context.Context, id domain.ID, epoch uint64) error {
	return e.target(ctx, "executor.stop", e.decl.Controls.Stop, protocol.ExecutorTargetParams{ExecutionID: string(id), Epoch: epoch}, nil)
}

func (e *remoteExecutor) Forget(ctx context.Context, id domain.ID) error {
	return e.target(ctx, "executor.forget", e.decl.Controls.Forget, protocol.ExecutorTargetParams{ExecutionID: string(id)}, nil)
}

// SweepState binds known to a fresh ID for the call, as a provider's sweep
// binds its status, so the package's executor.known quoting it is answered
// from the host's coordination state.
func (e *remoteExecutor) SweepState(ctx context.Context, known extension.ExecutionKnownFunc) (extension.StateSweepReport, error) {
	if !e.decl.Controls.Sweep {
		return extension.StateSweepReport{}, extension.ErrUnsupported
	}
	id := newID()
	// The host's own failure, kept: the package's sweep fails with its
	// echo, and the caller is told the host's error, as a refused
	// persist_recovery is reported.
	var mu sync.Mutex
	var knownErr error
	e.r.s.mu.Lock()
	e.r.s.sweeps[id] = func(ctx context.Context, ids []domain.ID) (map[domain.ID]bool, error) {
		got, err := known(ctx, ids)
		if err != nil {
			mu.Lock()
			knownErr = err
			mu.Unlock()
		}
		return got, err
	}
	e.r.s.mu.Unlock()
	defer func() {
		e.r.s.mu.Lock()
		delete(e.r.s.sweeps, id)
		e.r.s.mu.Unlock()
	}()
	var out protocol.StateSweepReport
	if err := e.r.p.Call(ctx, "executor.sweep", protocol.ExecutorSweepParams{Executor: e.decl.Name, Sweep: id}, &out); err != nil {
		mu.Lock()
		defer mu.Unlock()
		if knownErr != nil {
			return extension.StateSweepReport{}, knownErr
		}
		return extension.StateSweepReport{}, err
	}
	return out.Extension(), nil
}

func (e *remoteExecutor) Attach(ctx context.Context, work domain.ID) (extension.AttachSpec, error) {
	var out protocol.AttachSpec
	if err := e.target(ctx, "executor.attach", e.decl.Controls.Attach, protocol.ExecutorTargetParams{WorkID: string(work)}, &out); err != nil {
		return extension.AttachSpec{}, err
	}
	return extension.AttachSpec{Argv: out.Argv, Dir: out.Dir}, nil
}

// ContainerAttach asks the package for the attach container's launch; the
// host's container broker plans and runs it under the binding's policy.
func (e *remoteExecutor) ContainerAttach(ctx context.Context, r extension.ContainerAttachRequest) (extension.ContainerAttachSpec, error) {
	if !e.decl.Controls.ContainerAttach {
		return extension.ContainerAttachSpec{}, extension.ErrUnsupported
	}
	var out protocol.ContainerAttachSpec
	p := protocol.ContainerAttachParams{Executor: e.decl.Name, Work: protocol.FromWork(r.Work), Config: protocol.FromPayload(r.Config), Secrets: r.Secrets, Home: r.Home}
	if err := e.r.p.Call(ctx, "executor.container_attach", p, &out); err != nil {
		return extension.ContainerAttachSpec{}, err
	}
	return extension.ContainerAttachSpec{Needs: out.Needs.Extension(), Launch: out.Launch.Extension()}, nil
}

// InteractiveLaunch asks the package for the command that starts its
// CLI's interactive session; the host adds the variables it names to the
// session's environment and runs it.
func (e *remoteExecutor) InteractiveLaunch(ctx context.Context, r extension.InteractiveLaunchRequest) (extension.InteractiveLaunchSpec, error) {
	if !e.decl.Controls.InteractiveLaunch {
		return extension.InteractiveLaunchSpec{}, extension.ErrUnsupported
	}
	var out protocol.InteractiveLaunchSpec
	p := protocol.InteractiveLaunchParams{Executor: e.decl.Name, Playbook: r.Playbook, Name: r.Name, Summary: r.Summary, Allow: r.Allow, Dir: r.Dir, FilesDir: r.FilesDir, Program: r.Program}
	if err := e.r.p.Call(ctx, "executor.interactive_launch", p, &out); err != nil {
		return extension.InteractiveLaunchSpec{}, err
	}
	return extension.InteractiveLaunchSpec{Argv: out.Argv, Dir: out.Dir, SetEnv: out.SetEnv}, nil
}

// LaunchNames are the names the manifest declares for an interactive
// launch.
func (e *remoteExecutor) LaunchNames() []string { return e.decl.LaunchNames }

// TakenIn is which injected Events a running attempt has taken in, from the
// package.
func (e *remoteExecutor) TakenIn(ctx context.Context, execution domain.ID) ([]domain.ID, error) {
	var out protocol.TakenInResult
	if err := e.target(ctx, "executor.taken_in", e.decl.Controls.TakenIn, protocol.ExecutorTargetParams{ExecutionID: string(execution)}, &out); err != nil {
		return nil, err
	}
	ids := make([]domain.ID, 0, len(out.Events))
	for _, id := range out.Events {
		ids = append(ids, domain.ID(id))
	}
	return ids, nil
}

// Account is which account a binding's runs sign in with, from the package.
func (e *remoteExecutor) Account(ctx context.Context, r extension.AccountRequest) (extension.Account, error) {
	if !e.decl.Controls.Account {
		return extension.Account{}, extension.ErrNoAccount
	}
	var out protocol.AccountResult
	p := protocol.ExecutorAccountParams{Executor: e.decl.Name, Work: protocol.FromWork(r.Work), Config: protocol.FromPayload(r.Config), Secrets: r.Secrets, HostEnv: r.HostEnv, Container: r.Container, Key: r.Key}
	if err := e.r.p.Call(ctx, "executor.account", p, &out); err != nil {
		return extension.Account{}, err
	}
	return extension.Account{ID: out.ID, Name: out.Name, Agent: out.Agent, Class: out.Class}, nil
}

// Live is a running attempt's output so far, from the package.
func (e *remoteExecutor) Live(ctx context.Context, execution domain.ID, tail int64) ([]extension.LiveOutput, error) {
	var out protocol.LiveResult
	if err := e.target(ctx, "executor.live", e.decl.Controls.Live, protocol.ExecutorTargetParams{ExecutionID: string(execution), Tail: tail}, &out); err != nil {
		return nil, err
	}
	return liveOutputs(out), nil
}

func liveOutputs(r protocol.LiveResult) []extension.LiveOutput {
	outs := make([]extension.LiveOutput, 0, len(r.Outputs))
	for _, o := range r.Outputs {
		outs = append(outs, extension.LiveOutput{Name: o.Name, MediaType: o.MediaType, Size: o.Size, Content: o.Content})
	}
	return outs
}

// Continuity is what the package's executor keeps for a Work.
func (e *remoteExecutor) Continuity(ctx context.Context, work domain.ID, tail int64) ([]extension.LiveOutput, error) {
	var out protocol.LiveResult
	if err := e.target(ctx, "executor.continuity", e.decl.Controls.Continuity, protocol.ExecutorTargetParams{WorkID: string(work), Tail: tail}, &out); err != nil {
		return nil, err
	}
	return liveOutputs(out), nil
}

// ClearContinuity has the package's executor discard it.
func (e *remoteExecutor) ClearContinuity(ctx context.Context, work domain.ID) error {
	return e.target(ctx, "executor.clear_continuity", e.decl.Controls.Continuity, protocol.ExecutorTargetParams{WorkID: string(work)}, nil)
}

type remoteHandle struct {
	e      *remoteExecutor
	run    string
	handle string
	// gen is the process generation that issued handle.
	gen uint64
	req extension.RunRequest
	t   *trackedRun
}

// Wait observes the execution. The extension's crash is not the
// execution's failure: once the process has restarted, the host re-adopts
// the execution with executor.recover and the last metadata persisted
// through this run (never by reattaching to the old process), under the
// same lease-fenced persistence, so a superseded observer is fenced by the
// scheduler. When the restarted extension can't tell whether the run can be
// adopted, or never comes back to say, that is returned too
// (ErrAdoptionUnavailable), for the scheduler to record and recover the run
// again. ErrNotAdoptable, or a crash before
// anything was persisted, is returned for its stop-and-retry policy.
func (h *remoteHandle) Wait(ctx context.Context) (extension.Result, error) {
	fail := func(err error) (extension.Result, error) {
		if ctx.Err() == nil {
			h.e.r.s.closeRun(h.run)
		}
		h.t.mu.Lock()
		perr := h.t.persistErr
		h.t.mu.Unlock()
		if perr != nil {
			return extension.Result{}, perr
		}
		return extension.Result{}, err
	}
	for {
		if gen := h.e.r.p.Generation(); gen != h.gen {
			h.t.mu.Lock()
			state, persisted := h.t.state, h.t.persisted
			h.t.mu.Unlock()
			if !persisted {
				return fail(fmt.Errorf("extproc: executor process failed before recovery metadata: %w", protocol.ErrTransport))
			}
			params := protocol.ExecutorRunParams{Executor: h.e.decl.Name, RunID: h.run, Request: protocol.FromRunRequest(h.req), State: ptr(protocol.FromPayload(state))}
			var re protocol.ExecutorRunResult
			if err := h.e.r.p.CallAdmitted(ctx, "executor.recover", params, &re); err != nil {
				if errors.Is(err, protocol.ErrTransport) {
					if err := h.e.r.p.AwaitGeneration(ctx, gen); err != nil {
						return fail(undecided(err))
					}
					continue
				}
				return fail(undecided(err))
			}
			h.handle, h.gen = re.Handle, gen
		}
		gen := h.gen
		var out protocol.Result
		err := h.e.r.p.Call(ctx, "executor.wait", protocol.ExecutorWaitParams{Executor: h.e.decl.Name, Handle: h.handle}, &out)
		switch {
		case err == nil:
			h.e.r.s.closeRun(h.run)
			res := out.Extension()
			if verr := extension.ValidateResult(res); verr != nil {
				return extension.Result{}, verr
			}
			if res.Artifacts, err = h.e.r.s.completeArtifacts(ctx, res.Artifacts); err != nil {
				return extension.Result{}, err
			}
			return res, nil
		case errors.Is(err, protocol.ErrTransport) || protocol.ErrorCode(err) == protocol.CodeShuttingDown:
			if err := h.e.r.p.AwaitGeneration(ctx, gen); err != nil {
				return fail(undecided(err))
			}
		case protocol.ErrorCode(err) == protocol.CodeOverloaded:
			// An extension on an older SDK counts waits against its bound.
			// The attempt is still running, so go on observing it.
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return extension.Result{}, ctx.Err()
			}
		case protocol.ErrorCode(err) == protocol.CodeNotFound && h.e.r.p.Generation() != gen:
			// The handle belonged to a process that has since restarted.
		default:
			return fail(undecided(err))
		}
	}
}

func ptr[T any](v T) *T { return &v }
