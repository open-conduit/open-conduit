package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Route trace verdicts.
const (
	VerdictMatch      = "match"
	VerdictSkip       = "skip"
	VerdictNotReached = "not_reached"
	// VerdictBypassed: the route was not consulted (the Work is waiting
	// or terminal).
	VerdictBypassed = "bypassed"
)

// Route trace effects.
const (
	EffectStart     = "start"
	EffectQueue     = "queue"
	EffectInject    = "inject"
	EffectInterrupt = "interrupt"
	EffectWake      = "wake"
	EffectDrop      = "drop"
	// EffectAttach: the route attached keys to the Work and recorded the
	// Event in its history without making it input (extension.DeliverNone),
	// or no route took one that only a route may make input
	// (domain.Event.RouteOnly).
	EffectAttach    = extension.DispositionAttach
	EffectUnmatched = "unmatched"
	// EffectHeld: a dependency subscription's filter could not answer
	// about the Event now, so the subscription holds before it and asks
	// again on a later pass; the Work stays parked until it answers.
	EffectHeld = "held"
)

// RouteTrace is a dry run of routing for a hypothetical Event against the
// active generation and current Work state. Producing it accepts, routes and
// records nothing.
type RouteTrace struct {
	Generation string
	ScopeID    domain.ID
	// Work is the Work the Event resolves to before routing, if any.
	Work   *domain.Work
	Routes []RouteStep
	Effect RouteEffect
	// Also lists other wakes: Work woken through a dependency
	// subscription, or another input waking the Event's own Work first.
	Also []RouteEffect
}

// RouteStep is one effective route in order with the verdict on the Event.
type RouteStep struct {
	Route, Handler, Binding, Verdict, Reason string
}

// RouteEffect is what routing would do: Kind is one of the Effect constants.
type RouteEffect struct {
	Kind    string
	WorkID  domain.ID
	Binding string
	Detail  string
}

// TraceSample is a handler's named sample Event for one route of a scope.
type TraceSample struct {
	Route, Handler string
	extension.RouteSample
}

// traceWait is what an Event would do to a waiting Work's active wait,
// decided by the same winner selection WakeWaitInTx uses.
type traceWait struct {
	wait domain.Wait
	meta waitMetadata
	work domain.Work
	// inherited are the keys that route to work from the Work it succeeds.
	inherited []domain.CorrelationKey
	// wakes: the Event itself wakes the Work. first: another input (an
	// earlier accepted Event or the due timeout) wakes it first. refused:
	// the causal limits would refuse the wake's core.wait.woken bridge
	// ("depth_limit"), so the wait would be blocked instead.
	wakes   bool
	first   string
	refused string
	// unanswered: a dependency subscription's filter couldn't answer about
	// the Event (the dependency and the error), so it holds before it.
	unanswered string
}

// Trace explains how the router would route e in scopeID now. It reads the
// state routing reads and calls the same handlers, winner selection and
// policy decision; it never writes. filter evaluates a subscription's opaque
// filter (nil: a filtered subscription never matches, as in the scheduler).
func (r *Router) Trace(ctx context.Context, scopeID domain.ID, e domain.Event, filter func(string, domain.Payload, domain.Event) (bool, error)) (RouteTrace, error) {
	return r.trace(ctx, scopeID, e, filter, nil)
}

// CandidateGeneration is a candidate trace's generation.
const CandidateGeneration = "candidate"

// TraceCandidate is Trace against candidate scopes (a configuration not yet
// applied, such as a setup session's) in place of the stored ones: the
// routes and bindings it would have, over the Work and Waits there are now.
// Like Trace, it writes nothing.
func (r *Router) TraceCandidate(ctx context.Context, scopeID domain.ID, e domain.Event, filter func(string, domain.Payload, domain.Event) (bool, error), scopes []domain.Scope) (RouteTrace, error) {
	return r.trace(ctx, scopeID, e, filter, candidateScopes(scopes))
}

func candidateScopes(scopes []domain.Scope) map[domain.ID]domain.Scope {
	out := make(map[domain.ID]domain.Scope, len(scopes))
	for _, s := range scopes {
		out[s.ID] = s
	}
	return out
}

// candidateTx reads candidate scopes in place of the stored ones.
type candidateTx struct {
	storage.Tx
	scopes map[domain.ID]domain.Scope
}

func (t candidateTx) Scope(id domain.ID) (domain.Scope, error) {
	if s, ok := t.scopes[id]; ok {
		return s, nil
	}
	return domain.Scope{}, storage.ErrNotFound
}

// attachDetail says how the Event comes to be in work's history without being
// its input.
func (p routePlan) attachDetail(work domain.ID) string {
	if p.kept {
		return "no route matched, and only a route may make this event input; it is recorded in the history of " + string(work)
	}
	return p.selected.Name + " attaches its keys to " + string(work) + " and records the event in its history"
}

func (r *Router) trace(ctx context.Context, scopeID domain.ID, e domain.Event, filter func(string, domain.Payload, domain.Event) (bool, error), candidate map[domain.ID]domain.Scope) (RouteTrace, error) {
	out := RouteTrace{Generation: r.options.Generation}
	if candidate != nil {
		out.Generation = CandidateGeneration
	}
	if scopeID == "" || e.Type == "" {
		return out, storage.ErrInvalid
	}
	var s routeSnapshot
	var waiting *traceWait
	var wakes []traceWait
	err := storage.View(ctx, r.store, r.now(), func(tx storage.Tx) error {
		s, waiting, wakes = routeSnapshot{}, nil, nil
		if candidate != nil {
			tx = candidateTx{Tx: tx, scopes: candidate}
		}
		scope, err := resolveScope(tx, e, scopeID)
		if err != nil {
			return err
		}
		if err = scopeSnapshot(tx, scope, &s); err != nil {
			return err
		}
		latest, err := tx.LatestSequence()
		if err != nil {
			return err
		}
		s.event = domain.AcceptedEvent{Event: e, Sequence: latest + 1}
		w, err := routeOwner(tx, e)
		if err == nil {
			s.work = &w
			if s.addressed, err = addressedBindingInTx(tx, e, s.work); err != nil {
				return err
			}
			if w.State == domain.WorkWaiting {
				if waiting, err = r.waitOutcomeInTx(tx, w, s.event); err != nil {
					return err
				}
			}
		} else if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		wakes, err = r.subscriptionWakes(tx, s.scope.ID, s.event, filter)
		return err
	})
	if err != nil {
		return out, err
	}
	out.ScopeID = s.scope.ID
	out.Work = s.work
	for _, route := range s.routes {
		out.Routes = append(out.Routes, RouteStep{Route: route.Name, Handler: route.Handler, Binding: route.Binding, Verdict: VerdictNotReached})
	}
	var held []RouteEffect
	for _, w := range wakes {
		if w.unanswered != "" {
			held = append(held, RouteEffect{Kind: EffectHeld, WorkID: w.work.ID, Binding: w.meta.Binding, Detail: string(w.work.ID) + " in scope " + string(w.work.ScopeID) + " stays parked for now: " + w.unanswered + "; its subscription holds before this event and asks again on the next pass"})
			continue
		}
		if s.work == nil || w.work.ID != s.work.ID {
			out.Also = append(out.Also, wakeEffect(w, "through its dependency on this event"))
		}
	}
	// Held dependencies come after the wakes; only a wake can become the
	// Event's effect below.
	out.Also = append(out.Also, held...)
	if waiting != nil {
		// A match that only attaches keys isn't input, so the wait has
		// nothing to decide (as routing does it).
		steps := slices.Clone(out.Routes)
		p, err := r.evaluate(ctx, s, traceVerdicts(steps))
		if err == nil && p.selected != nil && p.decision.Deliver == extension.DeliverNone {
			out.Routes = steps
			out.Effect = RouteEffect{Kind: EffectAttach, WorkID: waiting.work.ID, Detail: p.attachDetail(waiting.work.ID) + "; it is not input, and " + string(waiting.work.ID) + " keeps waiting" + waitingFor(waiting.wait)}
			return out, nil
		}
	}
	if waiting != nil && waiting.wakes {
		// Routes are not consulted for input that wakes waiting Work.
		for i := range out.Routes {
			out.Routes[i].Verdict, out.Routes[i].Reason = VerdictBypassed, string(waiting.work.ID)+" is waiting; its wait decides, routes are not consulted"
		}
		out.Effect = wakeEffect(*waiting, "")
		return out, nil
	}
	if waiting != nil && waiting.first == "" {
		// Input that doesn't wake it reaches it as context only when a
		// route passes it to the Work or it matches the wait.
		p, err := r.evaluate(ctx, s, traceVerdicts(out.Routes))
		if err != nil {
			return out, err
		}
		if p.selected != nil && p.decision.Wake && !waiting.meta.Blocked && waiting.refused == "" {
			if err = r.transact(ctx, nil, func(tx storage.Tx) (e error) {
				waiting.refused, e = wakeRefusalInTx(tx, r.now(), r.options.CausalLimits, waiting.wait, s.event.Event.ID, false)
				return e
			}); err != nil {
				return out, err
			}
			if waiting.refused == "" {
				out.Effect = wakeEffect(*waiting, "because "+p.selected.Name+" passes it on whatever the Work waits for")
				return out, nil
			}
		}
		keeps := string(waiting.work.ID) + " keeps waiting" + waitingFor(waiting.wait)
		if p.selected == nil && !waitMatches(waiting.wait, asSuccessorInput(waiting.inherited, waiting.work, s.event)) && !timeoutMatches(waiting.meta, s.event) {
			out.Effect = RouteEffect{Kind: EffectUnmatched, Detail: "no route matched; the event is recorded as unmatched; " + keeps}
			return out, nil
		}
		out.Effect = RouteEffect{Kind: EffectQueue, WorkID: waiting.work.ID, Binding: waiting.meta.Binding, Detail: "kept as context; " + keeps + contextWhy(*waiting)}
		return out, nil
	}
	if waiting != nil {
		// Something else wakes it first; this Event then routes to the
		// ready Work like any other input.
		out.Also = append([]RouteEffect{{Kind: EffectWake, WorkID: waiting.work.ID, Binding: waiting.meta.Binding, Detail: waiting.first + " wakes " + string(waiting.work.ID) + " first"}}, out.Also...)
		w := *s.work
		w.State = domain.WorkReady
		s.work = &w
	}
	if s.work != nil && s.work.State.Terminal() {
		// Only a route asking for a successor acts on finished Work.
		steps := append([]RouteStep(nil), out.Routes...)
		p, err := r.evaluate(ctx, s, traceVerdicts(steps))
		if err == nil && p.selected != nil && !p.addressed && p.decision.Successor {
			next, e := successorWork(s.event.Event.ID, *s.work, p.selected.Name, p.decision)
			if e != nil {
				return out, e
			}
			binding := p.selected.Binding
			if p.decision.Deliver == extension.DeliverCurrent {
				// The successor runs where its predecessor did
				// (deliveryRouteInTx).
				if e = storage.View(ctx, r.store, r.now(), func(tx storage.Tx) error {
					binding = p.selected.Binding
					b, e := workBindingInTx(tx, *s.work)
					if e == nil && b == "" {
						b, e = predecessorBindingInTx(tx, s.work.ID)
					}
					if e == nil && b != "" {
						if _, be := r.binding(s.scope, b); be == nil {
							binding = b
						}
					}
					return e
				}); e != nil {
					return out, e
				}
			}
			out.Routes = steps
			out.Effect = RouteEffect{Kind: EffectStart, WorkID: next.ID, Binding: binding,
				Detail: string(s.work.ID) + " is " + string(s.work.State) + "; " + p.selected.Name + " starts new " + next.Kind + " Work " + string(next.ID) + " to succeed it on " + binding}
			return out, nil
		}
		for i := range out.Routes {
			out.Routes[i].Verdict, out.Routes[i].Reason = VerdictBypassed, string(s.work.ID)+" is "+string(s.work.State)+"; no route asks for a successor"
		}
		out.Effect = RouteEffect{Kind: EffectDrop, WorkID: s.work.ID, Detail: string(s.work.ID) + " is " + string(s.work.State) + "; the event is recorded as terminal"}
		return out, nil
	}
	p, err := r.evaluate(ctx, s, traceVerdicts(out.Routes))
	if err != nil {
		return out, err
	}
	if p.selected == nil {
		if s.work == nil && len(out.Also) > 0 && out.Also[0].Kind == EffectWake {
			// The Event's only consequence is waking other Work.
			out.Effect, out.Also = out.Also[0], out.Also[1:]
			return out, nil
		}
		out.Effect = RouteEffect{Kind: EffectUnmatched, Detail: "no route matched; the event is recorded as unmatched"}
		return out, nil
	}
	route := *p.selected
	if p.decision.Deliver == extension.DeliverNone {
		if s.work == nil {
			out.Effect = RouteEffect{Kind: EffectUnmatched, Detail: route.Name + " matched, but it only attaches keys and there is no Work to attach them to"}
			return out, nil
		}
		out.Effect = RouteEffect{Kind: EffectAttach, WorkID: s.work.ID, Detail: p.attachDetail(s.work.ID) + "; it is not input and starts no turn"}
		return out, nil
	}
	if s.work == nil {
		if e.CorrelationKey == nil && p.decision.CreateID == "" {
			out.Effect = RouteEffect{Kind: EffectUnmatched, Detail: route.Name + " matched, but the event has no correlation key for new Work to own"}
			return out, nil
		}
		if p.decision.Kind == "" {
			return out, extension.ErrInvalid
		}
		detail := "starts new " + p.decision.Kind + " Work"
		if p.decision.CreateID != "" {
			detail += " " + string(p.decision.CreateID)
		}
		if e.CorrelationKey != nil {
			detail += " owning " + e.CorrelationKey.ExternalID
		}
		out.Effect = RouteEffect{Kind: EffectStart, WorkID: p.decision.CreateID, Binding: route.Binding, Detail: detail + " on " + route.Binding}
		return out, nil
	}
	w := *s.work
	var policy, reason string
	var target *domain.Execution
	var renews bool
	if err = storage.View(ctx, r.store, r.now(), func(tx storage.Tx) error {
		var e error
		if route, e = r.deliveryRouteInTx(tx, p, w, s.scope); e != nil {
			return e
		}
		if policy, reason, target, e = r.policyInTx(tx, route, w, s.scope); e != nil || !p.renews() {
			return e
		}
		state, e := retryState(tx, w.ID)
		if errors.Is(e, storage.ErrNotFound) {
			return nil
		}
		renews = state.retriesSpent()
		return e
	}); err != nil {
		return out, err
	}
	out.Effect = RouteEffect{Kind: policy, WorkID: w.ID, Binding: route.Binding}
	switch policy {
	case EffectDrop:
		out.Effect.Detail = route.Name + " drops it while " + string(w.ID) + " is running"
	case EffectInject, EffectInterrupt:
		out.Effect.Detail = policy + " into " + string(w.ID) + "'s running attempt " + string(target.ID)
	default:
		out.Effect.Detail = "queued for " + string(w.ID) + "'s next turn (it is " + string(w.State) + ")"
		if renews {
			out.Effect.Detail += ", with a fresh retry budget since its retries are spent"
		}
	}
	if route.Binding != p.selected.Binding {
		out.Effect.Detail += " on " + route.Binding + ", the binding " + string(w.ID) + " runs on, not the route's " + p.selected.Binding
	}
	if p.addressed {
		out.Effect.Detail = "no route matched; the operator addressed it to " + string(w.ID) + ", so it is " + out.Effect.Detail + " on " + route.Binding + ", the binding it runs on"
	}
	if why, ok := fallbackWhy[reason]; ok {
		out.Effect.Detail += "; " + why + ", so the route's " + policy + " fallback applies"
	}
	return out, nil
}

// traceVerdicts records each consulted route's verdict into steps, which
// list the effective routes in evaluation order.
func traceVerdicts(steps []RouteStep) func(domain.Route, extension.RouteDecision) {
	i := 0
	return func(route domain.Route, d extension.RouteDecision) {
		for steps[i].Route != route.Name {
			i++
		}
		steps[i].Verdict, steps[i].Reason = VerdictSkip, d.Reason
		if d.Match {
			steps[i].Verdict = VerdictMatch
		}
		if steps[i].Reason == "" {
			steps[i].Reason = map[bool]string{true: "matched", false: "no match"}[d.Match]
		}
	}
}

var fallbackWhy = map[string]string{
	"unsupported_control":        "the binding's executor cannot do the route's active policy",
	"target_control_unsupported": "the running attempt's pinned executor cannot do the route's active policy",
	"target_binding_mismatch":    "the running attempt is on another binding",
}

func contextWhy(w traceWait) string {
	switch {
	case w.meta.Blocked:
		return "; its wake is blocked by the causal limits"
	case w.refused == refusedRate:
		return "; the causal limits would refuse its wake until the minute turns (rate_limit)"
	case w.refused != "":
		return "; the causal limits would refuse its wake (" + w.refused + "), which blocks the wait"
	}
	return "; the event does not match its wait"
}

// waitOutcomeInTx decides, without writing, what a wakes Work w's active wait:
// WakeWaitInTx's winner selection with a appended as the newest input, then
// its due timeout. Routing refuses a waiting Work with no active wait.
func (r *Router) waitOutcomeInTx(tx storage.Tx, w domain.Work, a domain.AcceptedEvent) (*traceWait, error) {
	waits, err := tx.ListWaits(w.ID)
	if err != nil {
		return nil, err
	}
	var out *traceWait
	for _, wait := range waits {
		if wait.State == domain.WaitActive {
			out = &traceWait{wait: wait, work: w}
			if out.inherited, err = inheritedKeysInTx(tx, w); err != nil {
				return nil, err
			}
			break
		}
	}
	if out == nil {
		return nil, storage.ErrInvalid
	}
	if err = getJSON(tx, waitNamespace, identity(string(out.wait.ID)), &out.meta); err != nil {
		return nil, err
	}
	if out.meta.Blocked {
		return out, nil
	}
	all, _, err := waitCandidatesInTx(tx, out.wait, out.meta, out.inherited)
	if err != nil {
		return nil, err
	}
	winner, err := waitWinnerInTx(tx, out.wait, out.meta, w, out.inherited, append(all, a))
	if err != nil {
		return nil, err
	}
	switch {
	case winner.Event.ID == a.Event.ID && winner.Sequence == a.Sequence:
		out.wakes = true
	case winner.Event.ID != "":
		out.first = "accepted event " + string(winner.Event.ID)
	case out.meta.Timer.ID != "" && !r.now().Before(out.meta.Timer.FireAt):
		out.first = "its due timeout"
		return out, nil
	default:
		return out, nil
	}
	// A wake of a parked attempt derives a bridge the causal limits may
	// refuse, which blocks the wait rather than waking it (WakeWaitInTx).
	if out.refused, err = wakeRefusalInTx(tx, r.now(), r.options.CausalLimits, out.wait, winner.Event.ID, !out.wakes); err != nil {
		return nil, err
	}
	if out.refused != "" {
		out.wakes, out.first = false, ""
	}
	return out, nil
}

// subscriptionWakes finds the waiting Work that active dependency
// subscriptions on a, accepted in scope, would wake: the alias they would
// publish wins that Work's wait.
func (r *Router) subscriptionWakes(tx storage.Tx, scope domain.ID, a domain.AcceptedEvent, filter func(string, domain.Payload, domain.Event) (bool, error)) ([]traceWait, error) {
	if a.Event.CorrelationKey == nil {
		return nil, nil
	}
	active, err := activeSubscriptionsInTx(tx)
	if err != nil {
		return nil, err
	}
	var out []traceWait
	seen := map[domain.ID]bool{}
	for _, row := range active {
		sub := row.sub
		// The subscription reads only its own source scope's input.
		if seen[sub.WorkID] || sub.Request.SourceScopeID != scope || sub.Request.SourceKey != *a.Event.CorrelationKey {
			continue
		}
		if len(sub.Request.Types) > 0 && !contains(sub.Request.Types, a.Event.Type) {
			continue
		}
		if sub.Request.Filter != nil {
			if filter == nil {
				continue
			}
			match, err := filter(sub.Request.Namespace, *sub.Request.Filter, a.Event)
			if err != nil {
				// Shown, not folded into "no match": it is why the wait
				// isn't woken now.
				w, er := tx.Work(sub.WorkID)
				if er != nil {
					return nil, er
				}
				wait, er := tx.Wait(sub.Request.WaitID)
				if er != nil {
					return nil, er
				}
				var meta waitMetadata
				if er = getJSON(tx, waitNamespace, identity(string(wait.ID)), &meta); er != nil && !errors.Is(er, storage.ErrNotFound) {
					return nil, er
				}
				if w.State == domain.WorkWaiting {
					seen[w.ID] = true
					out = append(out, traceWait{wait: wait, meta: meta, work: w, unanswered: sub.Request.Namespace + "'s filter for " + sub.Request.Label + " could not answer (" + err.Error() + ")"})
				}
				continue
			}
			if !match {
				continue
			}
		}
		w, err := tx.Work(sub.WorkID)
		if err != nil {
			return nil, err
		}
		if w.State != domain.WorkWaiting {
			continue
		}
		key := sub.Request.TargetKey
		alias := a
		alias.Event.ID = domain.ID("alias/" + identity(sub.Request.Namespace, sub.Request.ID, string(a.Event.ID)))
		alias.Event.Source, alias.Event.Type, alias.Event.WorkID, alias.Event.CorrelationKey = subscriptionSource, sub.Request.AliasType, sub.WorkID, &key
		wait, err := r.waitOutcomeInTx(tx, w, alias)
		if err != nil {
			return nil, err
		}
		if wait.wait.ID != sub.Request.WaitID || !wait.wakes {
			continue
		}
		seen[w.ID] = true
		out = append(out, *wait)
	}
	return out, nil
}

func wakeEffect(w traceWait, how string) RouteEffect {
	detail := "wakes " + string(w.work.ID) + " in scope " + string(w.work.ScopeID)
	if how != "" {
		detail += " " + how
	}
	return RouteEffect{Kind: EffectWake, WorkID: w.work.ID, Binding: w.meta.Binding, Detail: detail + waitingFor(w.wait) + "; it resumes on " + w.meta.Binding}
}

func waitingFor(w domain.Wait) string {
	var keys []string
	for _, k := range w.Match.Keys {
		keys = append(keys, k.ExternalID)
	}
	out := " (wait " + string(w.ID)
	if len(keys) > 0 {
		out += " on " + strings.Join(keys, ", ")
	}
	if len(w.Match.Types) > 0 {
		out += " for " + strings.Join(w.Match.Types, ", ")
	}
	return out + ")"
}

// Samples lists the sample Events the scope's route handlers offer, in route
// order, each sample once per handler. Samplers are given the router's clock.
func (r *Router) Samples(ctx context.Context, scopeID domain.ID) ([]TraceSample, error) {
	return r.samples(ctx, scopeID, nil)
}

// SamplesCandidate is Samples for a scope of candidate scopes.
func (r *Router) SamplesCandidate(ctx context.Context, scopeID domain.ID, scopes []domain.Scope) ([]TraceSample, error) {
	return r.samples(ctx, scopeID, candidateScopes(scopes))
}

func (r *Router) samples(ctx context.Context, scopeID domain.ID, candidate map[domain.ID]domain.Scope) ([]TraceSample, error) {
	var s routeSnapshot
	if err := storage.View(ctx, r.store, r.now(), func(tx storage.Tx) error {
		s = routeSnapshot{}
		if candidate != nil {
			tx = candidateTx{Tx: tx, scopes: candidate}
		}
		return scopeSnapshot(tx, scopeID, &s)
	}); err != nil {
		return nil, err
	}
	out := []TraceSample{}
	seen := map[string]bool{}
	for _, route := range s.routes {
		sampler, ok := r.options.Handlers[route.Handler].(extension.RouteSampler)
		if !ok {
			continue
		}
		in := extension.SampleInput{Scope: detachedInput(s).Scope, Route: route, Now: r.now()}
		for _, sample := range sampler.Samples(ctx, in) {
			id := route.Handler + "\x00" + sample.ID
			if sample.ID == "" || sample.Event.Type == "" || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, TraceSample{Route: route.Name, Handler: route.Handler, RouteSample: sample})
		}
	}
	return out, nil
}

// CheckTraceEvent refuses a hypothetical Event whose envelope acceptance
// would refuse from any source: a type or payload schema that is not
// namespaced, data that is not JSON, and the host's own core types and
// sources, which no ingress, extension or operator may submit. An operator's
// Event (ManualSource) and an action's (extension.ActionSource) are core
// sources the host itself accepts for the operator, so a trace may explain
// them. Which types a source may send is the caller's to check
// (Ingress.AdmitsTrace).
func CheckTraceEvent(e domain.Event) error {
	switch {
	case !validType(e.Type):
		return fmt.Errorf("type %q is not namespaced (source.name)", e.Type)
	case strings.HasPrefix(e.Type, "core."):
		return fmt.Errorf("%s is a core event; only the host records those", e.Type)
	case e.Source == "":
		return errors.New("source is required")
	case strings.HasPrefix(e.Source, "core.") && e.Source != ManualSource && e.Source != extension.ActionSource:
		return fmt.Errorf("source %s is the host's own", e.Source)
	case e.CorrelationKey != nil && (e.CorrelationKey.Source == "" || e.CorrelationKey.ExternalID == ""):
		return errors.New("a correlation key needs a source and an external ID")
	case e.Data.Schema == "" && len(e.Data.Data) == 0:
		return nil
	case !validType(e.Data.Schema):
		return fmt.Errorf("payload schema %q is not namespaced", e.Data.Schema)
	case !json.Valid(e.Data.Data):
		return errors.New("payload data is not JSON")
	}
	return nil
}

// TraceRoute is Router.Trace with the scheduler's subscription filter.
func (c *Control) TraceRoute(ctx context.Context, scope domain.ID, e domain.Event) (RouteTrace, error) {
	if c.router == nil {
		return RouteTrace{}, fmt.Errorf("%w: no router", storage.ErrInvalid)
	}
	return c.router.Trace(ctx, scope, e, c.scheduler.options.AliasFilter)
}

// RouteSamples is Router.Samples.
func (c *Control) RouteSamples(ctx context.Context, scope domain.ID) ([]TraceSample, error) {
	return c.router.Samples(ctx, scope)
}

// TraceCandidate is Router.TraceCandidate with the scheduler's subscription
// filter.
func (c *Control) TraceCandidate(ctx context.Context, scope domain.ID, e domain.Event, scopes []domain.Scope) (RouteTrace, error) {
	if c.router == nil {
		return RouteTrace{}, fmt.Errorf("%w: no router", storage.ErrInvalid)
	}
	return c.router.TraceCandidate(ctx, scope, e, c.scheduler.options.AliasFilter, scopes)
}

// SamplesCandidate is Router.SamplesCandidate.
func (c *Control) SamplesCandidate(ctx context.Context, scope domain.ID, scopes []domain.Scope) ([]TraceSample, error) {
	return c.router.SamplesCandidate(ctx, scope, scopes)
}
