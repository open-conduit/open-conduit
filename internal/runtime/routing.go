package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

const routeNamespace = "core.routing"
const queueNamespace = "core.routing.queue"
const intentNamespace = "core.routing.intents"
const consumedNamespace = "core.routing.consumed"

// RouteBinding is supplied by validated composition. Capabilities must describe
// installed control implementations, not an executor's unsupported promises.
// This router commits intents; scheduling dispatches them outside transactions.
type RouteBinding struct {
	Executor     extension.Executor
	Capabilities domain.Capabilities
	Fallback     string
}
type RouterOptions struct {
	Generation string
	Handlers   map[string]extension.RouteHandler
	// Bindings is keyed by effective Binding.Executor registration, not name.
	Bindings     map[string]RouteBinding
	CausalLimits CausalLimits
	// RouteTimeout bounds one handler's decision (DefaultRouteTimeout
	// when zero).
	RouteTimeout time.Duration
	// MaxRouteFailures is how many retryable failures an Event gets before
	// it is routed as failed (DefaultMaxRouteFailures when zero).
	MaxRouteFailures int
	// RouteFailureWindow is the least time from an Event's first
	// retryable failure to giving up on it (DefaultRouteFailureWindow when
	// zero).
	RouteFailureWindow time.Duration
}
type Router struct {
	store   storage.Store
	now     func() time.Time
	options RouterOptions
}

type RouteRecord struct {
	EventID, WorkID                            domain.ID
	Route, Binding, Generation, Policy, Reason string
	// HandlerReason is why the route that took the Event did, or why it kept it
	// from being input (extension.DeliverNone), in its handler's words
	// (extension.RouteDecision.Reason), cut to MaxRefusalReason bytes. Reason is
	// the router's own word for what came of it.
	HandlerReason string `json:",omitempty"`
	// DisplayRefused says why the route's Work display was dropped (over a
	// limit, a link that is not http or https). The Work kept its display
	// and the Event was routed as usual.
	DisplayRefused string `json:",omitempty"`
	// Error and Attempts say why routing gave up on the Event (Policy
	// "failed") and after how many tries. For input of finished Work
	// (Policy "terminal"), Error is why a route failed, so none could
	// open a successor.
	Error    string `json:",omitempty"`
	Attempts int    `json:",omitempty"`
	// Refusals is, for an Event no route selected (Policy "unmatched", or
	// "attach" with ReasonRouteOnly), each route that declined it and why, in
	// route order. For input of
	// finished Work (Policy "terminal"), it is each route asked and why it
	// opened no successor.
	Refusals []RouteRefusal `json:",omitempty"`
	// Unowned says that no Work owned the Event's key when the routes were
	// asked, so none has judged the Event as news of the Work that has come to
	// own it since. A Wait of that Work has it routed again (askAgainInTx).
	Unowned bool `json:",omitempty"`
}

// RouteRefusal is one route declining an Event: the route's name and the
// reason its handler gave (extension.Skip), cut to MaxRefusalReason bytes.
type RouteRefusal struct {
	Route, Reason string
}

// MaxRefusalReason bounds each reason of a handler's that is recorded, in bytes.
const MaxRefusalReason = 500

// ReasonAddressed is a RouteRecord's reason when no route took an operator
// Event and it was queued for the Work it named (addressedBindingInTx).
const ReasonAddressed = "addressed"

// ReasonAwaited is a RouteRecord's reason when no route took an Event, one of
// them having failed on it first, and it was queued for the Work because a Wait
// of the Work's would have taken it at the time (awaitedInTx).
const ReasonAwaited = "awaited"

// ReasonRetryRenewed is a RouteRecord's reason when the Event was queued for
// Work whose automatic retries were spent and gave it a fresh retry budget
// (extension.RouteDecision.Renew).
const ReasonRetryRenewed = "retry_renewed"

// ReasonRouteOnly is a RouteRecord's reason when no route took an Event that only
// a route may make input (domain.Event.RouteOnly), so that it is in its Work's
// history and no Wait's to take.
const ReasonRouteOnly = "route_only"

type QueuedInput struct {
	EventID  domain.ID
	Sequence uint64
	Binding  string
	// Wake marks input that wakes the Work from any Wait
	// (extension.RouteDecision.Wake).
	Wake bool `json:",omitempty"`
	// Late marks input whose route failed at first and answered only once the
	// Work might have moved past it (storage.Tx.SetAside), and news that a route
	// never did (domain.TypeInputFailed). No turn has read it, so a Wait it
	// matches takes it though it is from before the Wait's boundary.
	Late bool `json:",omitempty"`
	// Finishing marks input that asks for no more work
	// (extension.RouteDecision.Finishing).
	Finishing bool `json:",omitempty"`
	// Topic is what the input is about (topicKey), "" when its route
	// didn't say (extension.RouteDecision.Topic).
	Topic string `json:",omitempty"`
}
type ControlIntent struct {
	ID                           string
	EventID, WorkID, ExecutionID domain.ID
	Epoch                        uint64
	Policy, Binding              string
	// Operator marks an operator's interrupt (Control.InterruptWork): its
	// Event is a control, not input, and a failed dispatch never takes the
	// binding's control_error_fallback.
	Operator bool `json:",omitempty"`
}

func NewRouter(s storage.Store, now func() time.Time, o RouterOptions) (*Router, error) {
	if s == nil || now == nil || o.Generation == "" {
		return nil, storage.ErrInvalid
	}
	if _, err := NewCausal(s, now, o.CausalLimits); err != nil {
		return nil, err
	}
	handlers := map[string]extension.RouteHandler{}
	for name, h := range o.Handlers {
		if name == "" || h == nil {
			return nil, extension.ErrInvalid
		}
		handlers[name] = h
	}
	bindings := map[string]RouteBinding{}
	for name, b := range o.Bindings {
		if name == "" || b.Fallback != "" && b.Fallback != "queue" && b.Fallback != "drop" {
			return nil, extension.ErrInvalid
		}
		if b.Executor != nil {
			if err := extension.ValidateBinding(domain.Binding{Name: name}, b.Executor); err != nil {
				return nil, err
			}
			b.Capabilities = b.Executor.Capabilities()
			// Freeze metadata for route commits, then verify this exact cached
			// advertisement also has the corresponding optional interfaces.
			if b.Capabilities.Inject {
				if _, ok := b.Executor.(extension.InjectExecutor); !ok {
					return nil, extension.ErrInvalid
				}
			}
			if b.Capabilities.Interrupt {
				if _, ok := b.Executor.(extension.InterruptExecutor); !ok {
					return nil, extension.ErrInvalid
				}
			}
			if b.Capabilities.Resume {
				if _, ok := b.Executor.(extension.ResumeExecutor); !ok {
					return nil, extension.ErrInvalid
				}
			}
		} else if b.Capabilities.Inject || b.Capabilities.Interrupt || b.Capabilities.Resume || b.Capabilities.Workspace || b.Capabilities.Toolbelt != "" && b.Capabilities.Toolbelt != extension.ToolbeltNone {
			return nil, extension.ErrInvalid
		}
		bindings[name] = b
	}
	o.Handlers, o.Bindings = handlers, bindings
	return &Router{s, now, o}, nil
}
func (r *Router) transact(ctx context.Context, lease *domain.LeaseRef, fn func(storage.Tx) error) error {
	return r.store.Transact(ctx, storage.Guard{Now: r.now(), Lease: lease}, fn)
}

// view reads committed state through a View, off the writer lock. Route's
// reads take it: what they decide is checked again by the transaction
// that writes (#1033).
func (r *Router) view(ctx context.Context, fn func(storage.Tx) error) error {
	return storage.View(ctx, r.store, r.now(), fn)
}

// routeOwner is the Work e is input for: the one it names (namedWork). A key
// alone names the Work its owner's successors lead to; an explicit Work or
// Execution names that Work and no other.
func routeOwner(tx storage.Tx, e domain.Event) (domain.Work, error) {
	w, err := namedWork(tx, e)
	if err != nil {
		return domain.Work{}, err
	}
	if w.ID == "" {
		return domain.Work{}, storage.ErrNotFound
	}
	if e.WorkID == "" && e.ExecutionID == "" {
		return latestSuccessor(tx, w)
	}
	return w, nil
}

// successorNamespace maps a finished Work to the Work a route opened to
// succeed it (RouteDecision.Successor), keyed by the predecessor's
// identity.
const successorNamespace = "core.routing.successor"

// predecessorNamespace is successorNamespace reversed: a successor to the
// finished Work it succeeds.
const predecessorNamespace = "core.routing.predecessor"

// inheritedKeysInTx are the keys that route to w from the Work it
// succeeds, and that one's, and so on back: keys w doesn't own.
func inheritedKeysInTx(tx storage.Tx, w domain.Work) ([]domain.CorrelationKey, error) {
	var keys []domain.CorrelationKey
	for range maxSuccessors {
		var prev domain.ID
		err := getJSON(tx, predecessorNamespace, identity(string(w.ID)), &prev)
		if errors.Is(err, storage.ErrNotFound) {
			return keys, nil
		}
		if err != nil {
			return nil, err
		}
		if w, err = tx.Work(prev); err != nil {
			return nil, err
		}
		keys = append(keys, w.CorrelationKeys...)
	}
	return nil, storage.ErrInvalid
}

// asSuccessorInput is a as successor w's Waits see it. A Wait subscribes on
// keys its Work owns, and input reaching w through a key of the Work it
// succeeds (inherited) carries that key, so to its Waits it carries w's
// generation key, the first key w owns.
func asSuccessorInput(inherited []domain.CorrelationKey, w domain.Work, a domain.AcceptedEvent) domain.AcceptedEvent {
	if a.Event.CorrelationKey == nil || len(w.CorrelationKeys) == 0 || !slices.Contains(inherited, *a.Event.CorrelationKey) || a.Event.WorkID != "" || a.Event.ExecutionID != "" {
		return a
	}
	k := w.CorrelationKeys[0]
	a.Event.CorrelationKey = &k
	return a
}

// maxSuccessors bounds a chain of successors routeOwner follows.
const maxSuccessors = 10000

// latestSuccessor follows finished Work to its successor, and that one's,
// to the last of the chain: the Work its keys route to.
func latestSuccessor(tx storage.Tx, w domain.Work) (domain.Work, error) {
	for range maxSuccessors {
		if !w.State.Terminal() {
			return w, nil
		}
		var next domain.ID
		err := getJSON(tx, successorNamespace, identity(string(w.ID)), &next)
		if errors.Is(err, storage.ErrNotFound) {
			return w, nil
		}
		if err != nil {
			return w, err
		}
		if w, err = tx.Work(next); err != nil {
			return w, err
		}
	}
	return w, storage.ErrInvalid
}

// scopeForEvent is the Scope accepted Event a belongs to: the one it was
// accepted into, which never changes, else (for an Event from before Scopes
// were recorded, or one storage accepted on its own) the one what it names
// leads to. It doesn't judge what a names, which routing does (inputOwner):
// an Event whose names disagree still belongs somewhere, so it can be read.
func scopeForEvent(tx storage.Tx, a domain.AcceptedEvent) (domain.ID, error) {
	scope, err := acceptedScope(tx, a)
	if err != nil || scope != "" {
		return scope, err
	}
	scope, err = resolveScope(tx, a.Event, "")
	var conflict *IdentityError
	if errors.As(err, &conflict) && conflict.scope != "" {
		return conflict.scope, nil
	}
	return scope, err
}

// acceptedScope is the Scope a was accepted into, "" when none was
// recorded. The Event's record carries it: AcceptInTx sets it once, to what
// it records under acceptanceNamespace, and BackfillEventScopes gives an
// older Event the scope it resolves to. So only an Event whose record has
// none costs a read of its own (#1033).
func acceptedScope(tx storage.Tx, a domain.AcceptedEvent) (domain.ID, error) {
	if a.ScopeID != "" {
		return a.ScopeID, nil
	}
	var scope domain.ID
	err := getJSON(tx, acceptanceNamespace, identity(string(a.Event.ID)), &scope)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return "", err
	}
	return scope, nil
}

type routeSnapshot struct {
	event  domain.AcceptedEvent
	scope  domain.Scope
	scopes []domain.Scope
	work   *domain.Work
	routes []domain.Route
	// addressed is the binding the Event is this Work's input on when no
	// route takes it, or "": an operator Event names the Work
	// (addressedBindingInTx), or a Wait of the Work's would have taken it
	// before a route failed on it (awaitedInTx).
	addressed string
}

func snapshot(tx storage.Tx, id domain.ID) (s routeSnapshot, err error) {
	s.event, err = tx.Event(id)
	if err != nil || s.event.Routed || SchedulerEvent(s.event.Event) {
		return
	}
	w, e := inputOwner(tx, s.event)
	if routeIdentityConflict(e) {
		return s, e
	}
	if err = routeContext(tx, &s); err != nil {
		return
	}
	if e == nil {
		s.work = &w
	} else if !errors.Is(e, storage.ErrNotFound) {
		return s, e
	}
	if s.addressed, err = addressedBindingInTx(tx, s.event.Event, s.work); err != nil || s.addressed != "" || s.work == nil {
		return
	}
	if awaited, e := awaitedInTx(tx, *s.work, s.event); e != nil || !awaited {
		return s, e
	}
	s.addressed, err = workBindingInTx(tx, *s.work)
	return
}

// inheritedKeysAtOnce bounds the inherited keys one storage read asks for: a
// read searches for each of its keys, and SQLite takes 500 searches in one
// statement.
const inheritedKeysAtOnce = 100

// unroutedInputTo is the unrouted Events accepted after sequence after and
// before sequence before (zero for no bound) that could be input to w: those
// naming it or one of its attempts, or carrying one of its keys. An Event that
// names no Work and carries a key of the Work w succeeds is one too, since
// that key leads to w (routeOwner). Storage
// reads them from its index, so the cost follows w's own input, not the
// unrouted backlog (#705). The scheduler's own Events are left out: they are
// controls Poll settles, so no batch may route one and an attempt's result
// doesn't wait for one. Storage still orders them with the rest: MarkRouted
// to the Work conflicts until an earlier one is settled.
func unroutedInputTo(tx storage.Tx, w domain.Work, after, before uint64) ([]domain.AcceptedEvent, error) {
	events, err := tx.UnroutedInput(storage.InputTarget{Work: w.ID, Keys: w.CorrelationKeys}, after, before)
	if err != nil {
		return nil, err
	}
	inherited, err := inheritedKeysInTx(tx, w)
	if err != nil {
		return nil, err
	}
	for keys := range slices.Chunk(inherited, inheritedKeysAtOnce) {
		more, err := tx.UnroutedInput(storage.InputTarget{Keys: keys}, after, before)
		if err != nil {
			return nil, err
		}
		for _, a := range more {
			// One that names w is among its own already, and one that
			// names other Work is never led on to w.
			if a.Event.WorkID == "" && a.Event.ExecutionID == "" {
				events = append(events, a)
			}
		}
	}
	if len(inherited) > 0 {
		slices.SortFunc(events, func(a, b domain.AcceptedEvent) int { return cmp.Compare(a.Sequence, b.Sequence) })
	}
	return slices.DeleteFunc(events, func(a domain.AcceptedEvent) bool { return SchedulerEvent(a.Event) }), nil
}

// setAside reports whether a waits for a route that failed on it, holding
// nothing else up meanwhile (storage.Tx.SetAside).
func setAside(a domain.AcceptedEvent) bool {
	return !a.Routed && a.Disposition == storage.DispositionUnanswered
}

// orderedInputTo is unroutedInputTo without what is set aside: the input w's
// later input is routed after.
func orderedInputTo(tx storage.Tx, w domain.Work, before uint64) ([]domain.AcceptedEvent, error) {
	events, err := unroutedInputTo(tx, w, 0, before)
	return slices.DeleteFunc(events, setAside), err
}

// earlierOnKeyInTx is the first unrouted Event accepted before a on a's key, or
// "" when there is none. No Work owns the key yet, and whether one will, whose
// input a then is, is what that Event's route has still to say. An Event that
// names Work isn't one: it is for that Work, whoever comes to own the key.
func earlierOnKeyInTx(tx storage.Tx, a domain.AcceptedEvent) (domain.ID, error) {
	if a.Event.CorrelationKey == nil {
		return "", nil
	}
	events, err := tx.UnroutedInput(storage.InputTarget{Keys: []domain.CorrelationKey{*a.Event.CorrelationKey}}, 0, a.Sequence)
	if err != nil {
		return "", err
	}
	for _, e := range events {
		if e.Event.WorkID != "" || e.Event.ExecutionID != "" || SchedulerEvent(e.Event) {
			continue
		}
		// One in no Scope has no routes, so it can neither be decided nor start
		// anything.
		if scope, err := scopeForEvent(tx, e); err != nil || scope != "" {
			return e.Event.ID, err
		}
	}
	return "", nil
}

// addressedEvent reports whether e is input for the Work it names without
// a route: an operator's Event (not a core type), a child's end or report, how
// something the Work asked to have made went, that an Event for it was given
// up on, or that it no longer hears from a source.
func addressedEvent(e domain.Event) bool {
	if e.Source == ManualSource {
		return !strings.HasPrefix(e.Type, "core.")
	}
	return e.Source == domain.LineageSource && (domain.IsChildNews(e.Type) || e.Type == domain.TypeResourceSettled || toldOfLoss(e))
}

// rebindNamespace holds each Work's last operator rebind (Control.Rebind),
// so input addressed to it later follows the rebind even when nothing was
// queued or held for retry when it was rebound.
const rebindNamespace = "core.routing.rebind"

// rebound is a Work's last rebind: its binding, and the number of the
// Work's latest attempt then (0 before the first), so a later attempt is
// told apart without a clock.
type rebound struct {
	Binding string
	After   uint32
}

// latestAttemptInTx is the Work's attempt with the highest number, or nil. It
// is one read, however many attempts there are: a scheduled job's Work has one
// for every time it ever ran.
func latestAttemptInTx(tx storage.Tx, work domain.ID) (*domain.Execution, error) {
	x, ok, err := storage.LatestAttempt(tx, work)
	if err != nil || !ok {
		return nil, err
	}
	return &x, nil
}

// unfinishedAttemptInTx is the Work's attempt that hasn't finished, or nil. A
// Work has one at most, its latest (storage.LatestAttempt).
func unfinishedAttemptInTx(tx storage.Tx, work domain.ID) (*domain.Execution, error) {
	x, err := latestAttemptInTx(tx, work)
	if err != nil || x == nil || x.State.Terminal() {
		return nil, err
	}
	return x, nil
}

// addressedBindingInTx is the binding on which an operator Event that names
// Work w directly (its WorkID) is that Work's input when no route takes it:
// the binding the Work runs on next (workBindingInTx). The operator named
// the Work, so the input needs no route to find it,
// and it continues on the binding the Work already runs on. Work created
// without a route (Control.CreateWork) has no route to take follow-up input
// at all. A child's domain.TypeChildEnded and domain.TypeChildReported
// Events are addressed to its parent the same way: the parent asked for
// the child, so its result needs no
// route. So is a domain.TypeResourceSettled Event to the Work that asked. Any
// other Event, Work that has ended, and Work with no binding to
// continue on get "", and routing is as usual.
func addressedBindingInTx(tx storage.Tx, e domain.Event, w *domain.Work) (string, error) {
	if w == nil || w.State.Terminal() || e.WorkID != w.ID || !addressedEvent(e) {
		return "", nil
	}
	return workBindingInTx(tx, *w)
}

// workBindingInTx is the binding Work w runs on next: its queued input's,
// else its retry state's (both of which Control.Rebind rewrites), else the
// newer of its last rebind and its latest attempt's, or "" for Work that has
// none yet.
func workBindingInTx(tx storage.Tx, w domain.Work) (string, error) {
	inputs, err := pendingInputs(tx, w.ID)
	if err != nil {
		return "", err
	}
	for _, in := range inputs {
		if in.Binding != "" {
			return in.Binding, nil
		}
	}
	if state, err := retryState(tx, w.ID); err == nil && state.Binding != "" {
		return state.Binding, nil
	} else if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return "", err
	}
	var last rebound
	if err := getJSON(tx, rebindNamespace, identity(string(w.ID)), &last); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return "", err
	}
	latest, err := latestAttemptInTx(tx, w.ID)
	if err != nil {
		return "", err
	}
	if latest != nil && (last.Binding == "" || latest.Attempt > last.After) {
		return latest.ExecutorBinding, nil
	}
	return last.Binding, nil
}

// predecessorBindingInTx is the binding the Work w succeeds ran on, or
// that one's predecessor's when it never ran, and so on back: "" when w
// succeeds nothing or no generation before it ran.
func predecessorBindingInTx(tx storage.Tx, w domain.ID) (string, error) {
	for range maxSuccessors {
		var prev domain.ID
		err := getJSON(tx, predecessorNamespace, identity(string(w)), &prev)
		if errors.Is(err, storage.ErrNotFound) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		pw, err := tx.Work(prev)
		if err != nil {
			return "", err
		}
		if b, err := workBindingInTx(tx, pw); err != nil || b != "" {
			return b, err
		}
		w = prev
	}
	return "", storage.ErrInvalid
}

// routeContext fills in s.event's Scope chain and its effective routes and
// bindings.
func routeContext(tx storage.Tx, s *routeSnapshot) error {
	scopeID, e := scopeForEvent(tx, s.event)
	if e != nil {
		return e
	}
	if scopeID == "" {
		return storage.ErrInvalid
	}
	return scopeSnapshot(tx, scopeID, s)
}

// scopeSnapshot resolves the scope chain, its effective routes (root to leaf)
// and its effective bindings into s.
func scopeSnapshot(tx storage.Tx, scopeID domain.ID, s *routeSnapshot) error {
	seen := map[domain.ID]bool{}
	for scopeID != "" {
		if seen[scopeID] {
			return extension.ErrInvalid
		}
		seen[scopeID] = true
		scope, e := tx.Scope(scopeID)
		if e != nil {
			return e
		}
		s.scopes = append(s.scopes, scope)
		scopeID = scope.ParentID
	}
	s.scope = s.scopes[0]
	effectiveBindings := map[string]domain.Binding{}
	for i := len(s.scopes) - 1; i >= 0; i-- {
		level := s.scopes[i]
		names := map[string]bool{}
		for _, route := range level.Routes {
			if route.Name == "" || names[route.Name] {
				return extension.ErrInvalid
			}
			names[route.Name] = true
		}
		s.routes = extension.InheritRoutes(s.routes, level.Routes)
		bindingNames := map[string]bool{}
		for _, b := range level.Bindings {
			if b.Name == "" || b.Executor == "" || bindingNames[b.Name] {
				return extension.ErrInvalid
			}
			bindingNames[b.Name] = true
			effectiveBindings[b.Name] = b
		}
	}
	s.scope.Routes, s.scope.Bindings = s.routes, nil
	for _, b := range effectiveBindings {
		s.scope.Bindings = append(s.scope.Bindings, b)
	}
	sort.Slice(s.scope.Bindings, func(i, j int) bool { return s.scope.Bindings[i].Name < s.scope.Bindings[j].Name })
	return nil
}
func detachedInput(s routeSnapshot) extension.RouteInput {
	a := s.event
	if setAside(a) {
		// It is as it was when the routes failed, so they answer as they
		// would have then.
		a.RoutedWorkID, a.Disposition = "", ""
	}
	a.Event.Data.Data = append([]byte(nil), a.Event.Data.Data...)
	if a.Event.CorrelationKey != nil {
		k := *a.Event.CorrelationKey
		a.Event.CorrelationKey = &k
	}
	scope := s.scope
	scope.Config.Data = append([]byte(nil), scope.Config.Data...)
	scope.Routes = append([]domain.Route(nil), scope.Routes...)
	for i := range scope.Routes {
		scope.Routes[i].Config.Data = append([]byte(nil), scope.Routes[i].Config.Data...)
	}
	scope.Bindings = append([]domain.Binding(nil), scope.Bindings...)
	for i := range scope.Bindings {
		scope.Bindings[i].Config.Data = append([]byte(nil), scope.Bindings[i].Config.Data...)
	}
	scope.SecretRefs = map[string]string{}
	for k, v := range s.scope.SecretRefs {
		scope.SecretRefs[k] = v
	}
	var work *domain.Work
	if s.work != nil {
		w := *s.work
		w.CorrelationKeys = append([]domain.CorrelationKey(nil), w.CorrelationKeys...)
		w.Context.Data = append([]byte(nil), w.Context.Data...)
		if w.Display != nil {
			d := *w.Display
			d.Links = append([]domain.Link(nil), d.Links...)
			w.Display = &d
		}
		work = &w
	}
	return extension.RouteInput{Event: a, Scope: scope, Work: work}
}

type routePlan struct {
	event    domain.AcceptedEvent
	selected *domain.Route
	decision extension.RouteDecision
	// refused is why the decision's display was dropped.
	refused string
	// refusals are the routes tried before one matched, or all of them
	// when none did, with each handler's reason.
	refusals []RouteRefusal
	// failure, for input of finished Work, is why a route could not be
	// evaluated (terminalPlan).
	failure string
	// addressed says no route took the Event and it is its Work's input
	// all the same (routeSnapshot.addressed); selected then names no
	// route, only the Work's binding.
	addressed bool
	// kept says no route took the Event and only a route may make it input
	// (domain.Event.RouteOnly), so it is its Work's history and nothing more,
	// as a DeliverNone match makes it; selected then names no route.
	kept bool
}

// terminalPlan is the plan for input of finished Work that opens no
// successor: it routes nowhere, and keeps why, so the record says which
// route declined it and its handler's reason (a reply to a post whose
// config has no follow_up), which one matched without asking for a
// successor, or which one failed and how.
func terminalPlan(a domain.AcceptedEvent, p routePlan, err error) routePlan {
	out := routePlan{event: a, refusals: p.refusals}
	switch {
	case err != nil:
		out.failure = extension.Clip(err.Error(), MaxRefusalReason)
	case p.selected != nil && p.selected.Name != "":
		why := "matched without opening a successor"
		if p.decision.Successor {
			why = "asked for a successor, but a match that only attaches opens none"
		}
		if p.decision.Reason != "" {
			why += " (" + p.decision.Reason + ")"
		}
		out.refusals = append(out.refusals, RouteRefusal{Route: p.selected.Name, Reason: extension.Clip(why, MaxRefusalReason)})
	}
	return out
}

// binding resolves the whole nearest Scope binding before looking up its
// registered executor implementation. Equal binding names in different Scopes
// therefore cannot accidentally share another executor's control capabilities.
func (r *Router) binding(scope domain.Scope, name string) (RouteBinding, error) {
	if name == "" {
		return RouteBinding{}, nil
	}
	for _, b := range scope.Bindings {
		if b.Name == name {
			impl, ok := r.options.Bindings[b.Executor]
			if !ok {
				return impl, extension.ErrInvalid
			}
			// Capabilities were mechanically validated and frozen by NewRouter.
			// Never invoke extension methods from a route commit transaction.
			c, required := impl.Capabilities, b.Requires
			if required.Interrupt && !c.Interrupt || required.Inject && !c.Inject || required.Resume && !c.Resume || required.Workspace && !c.Workspace || required.Toolbelt != "" && required.Toolbelt != c.Toolbelt {
				return impl, extension.ErrUnsupported
			}
			return impl, nil
		}
	}
	return RouteBinding{}, extension.ErrInvalid
}

// evaluate tries the routes in order and stops at the first match. record,
// when set, sees each route's decision as it is made (a route trace).
func (r *Router) evaluate(ctx context.Context, s routeSnapshot, record func(domain.Route, extension.RouteDecision)) (p routePlan, err error) {
	p.event = s.event
	routes := s.routes
	if toldOfLoss(s.event.Event) {
		// The host's own word that something didn't or won't reach the Work it
		// names: no route has a say in it, least of all one that failed.
		routes = nil
	}
	for _, route := range routes {
		id := s.event.Event.ID
		h := r.options.Handlers[route.Handler]
		if h == nil {
			return p, routeConfigError(id, route, RouteHandlerMissing, extension.ErrInvalid)
		}
		impl, bindingErr := r.binding(s.scope, route.Binding)
		if bindingErr != nil {
			return p, routeConfigError(id, route, RouteBindingInvalid, bindingErr)
		}
		policy := route.ActivePolicy
		if policy != "" && policy != "queue" && policy != "drop" && policy != "inject" && policy != "interrupt" {
			return p, routeConfigError(id, route, RoutePolicyInvalid, extension.ErrInvalid)
		}
		b := impl
		if policy == "inject" && !b.Capabilities.Inject || policy == "interrupt" && !b.Capabilities.Interrupt {
			if b.Fallback == "" {
				return p, routeConfigError(id, route, RoutePolicyInvalid, extension.ErrUnsupported)
			}
		}
		in := detachedInput(s)
		in.Route = route
		in.Route.Config.Data = append([]byte(nil), route.Config.Data...)
		d, e := r.match(ctx, id, route, h, in)
		if e != nil {
			return p, e
		}
		if record != nil {
			record(route, d)
		}
		if !d.Match {
			p.refusals = append(p.refusals, RouteRefusal{Route: route.Name, Reason: extension.Clip(d.Reason, MaxRefusalReason)})
		}
		if d.Match && !d.Deliver.Valid() {
			return p, &RouteError{EventID: id, Route: route.Name, Code: RouteHandlerInvalid, Err: fmt.Errorf("%w: unknown delivery %q", extension.ErrInvalid, d.Deliver)}
		}
		if d.Match && !storable(s, d) {
			// It would be refused again: fail the Event now rather than
			// each time its Work is stored.
			return p, &RouteError{EventID: id, Route: route.Name, Code: RouteHandlerInvalid, Err: fmt.Errorf("%w: a Work ID, kind, correlation key or context that can't be stored", extension.ErrInvalid)}
		}
		if d.Match && d.RequestedBy != "" && !extension.ValidPerson(d.RequestedBy) {
			return p, &RouteError{EventID: id, Route: route.Name, Code: RouteHandlerInvalid, Err: fmt.Errorf("%w: requested_by isn't a person's kind:id", extension.ErrInvalid)}
		}
		if d.Match {
			// A display is optional: one over the limits is dropped and
			// recorded, never allowed to stop the Work receiving input.
			if err := extension.ValidateDisplay(d.Display); err != nil {
				d.Display, p.refused = nil, err.Error()
			}
			selected := route
			p.selected = &selected
			if setAside(s.event) && s.work != nil && !s.work.State.Terminal() && s.work.Display != nil {
				// Later input has been routed since, and may have set it.
				d.Display = nil
			}
			d.AttachKeys = append([]domain.CorrelationKey(nil), d.AttachKeys...)
			p.decision = d
			break
		}
	}
	if p.selected == nil && s.addressed != "" {
		// A binding config has since removed leaves the Event unmatched.
		if _, err := r.binding(s.scope, s.addressed); err == nil {
			p.selected, p.addressed = &domain.Route{Binding: s.addressed}, true
		}
	}
	if p.selected == nil && s.event.Event.RouteOnly && s.work != nil && !s.work.State.Terminal() {
		// Left unmatched, it would be the Wait's to take.
		p.selected, p.decision, p.kept = &domain.Route{}, extension.RouteDecision{Match: true, Deliver: extension.DeliverNone}, true
	}
	if e := s.event.Event; p.selected != nil && e.Source == ManualSource && e.Type == extension.TypeOperatorMessage {
		// Whoever takes a person's message to the Work, the Work hears it.
		p.decision.Wake = true
	}
	return
}

// storable reports whether the Work d describes can be stored
// (storage.CheckNewWork), leaving out what is stored already: the Work the
// Event is for, that Work's keys and the Event's own.
func storable(s routeSnapshot, d extension.RouteDecision) bool {
	w := domain.Work{ID: d.CreateID, Kind: d.Kind, Context: d.Context}
	if s.work != nil && s.work.ID == d.CreateID {
		w.ID = ""
	}
	for _, k := range d.AttachKeys {
		if own := s.event.Event.CorrelationKey; own != nil && *own == k || s.work != nil && containsKey(*s.work, k) {
			continue
		}
		w.CorrelationKeys = append(w.CorrelationKeys, k)
	}
	return storage.CheckNewWork(w) == nil
}

// setDisplay replaces the Work's display with a route's, when it gave one.
func setDisplay(w *domain.Work, d *domain.WorkDisplay) {
	if w != nil && d != nil && !w.State.Terminal() {
		w.Display = d
	}
}
func containsKey(w domain.Work, key domain.CorrelationKey) bool {
	for _, k := range w.CorrelationKeys {
		if k == key {
			return true
		}
	}
	return false
}
func appendKeys(w *domain.Work, keys []domain.CorrelationKey) {
	for _, key := range keys {
		if !containsKey(*w, key) {
			w.CorrelationKeys = append(w.CorrelationKeys, key)
		}
	}
}
func eventTargets(e domain.Event, w domain.Work) bool {
	return e.WorkID == w.ID || e.CorrelationKey != nil && containsKey(w, *e.CorrelationKey)
}

var errRouteRetry = errors.New("route snapshot changed")

// potentiallyTargets avoids interpreting unrelated malformed identity records.
func potentiallyTargets(tx storage.Tx, e domain.Event, w domain.Work) (bool, error) {
	if eventTargets(e, w) {
		return true, nil
	}
	if e.ExecutionID != "" {
		x, err := tx.Execution(e.ExecutionID)
		if errors.Is(err, storage.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return x.WorkID == w.ID, nil
	}
	return false, nil
}

// Route evaluates detached handlers outside storage transactions. Optimistic
// revision validation serializes each Work without holding unrelated keys while
// a handler is blocked. An earlier accepted input is processed first.
//
// A route that fails returns a *RouteError. The failure is counted on the
// Event it was deciding, and once that Event may not be retried it is routed
// as failed (DeadLettered); an earlier input given up on this way no longer
// holds this one, which is routed in the same call. So is an Event whose
// names disagree (IdentityError), the first time it is met: no route is asked
// about it, and nothing can make it input.
//
// Input to waiting Work whose route fails is set aside until the route
// answers, and then routed as it would have been: by the state its Work is in
// by then.
//
// An Event on a key no Work owns follows the earlier ones on that key, as a
// Work's input does, and is held while one of them can't be routed. That one may
// start the Work, and the routes decide this one for it only once they can see
// it.
//
// The scheduler's own Events (SchedulerEvent) are not input to route: Route
// leaves one as it is, for Scheduler.Poll.
func (r *Router) Route(ctx context.Context, id domain.ID) error {
	for {
		err := r.route(ctx, id, true)
		var re *RouteError
		// A retry not yet due was counted when it failed.
		if !errors.As(err, &re) || re.Backoff || ctx.Err() != nil {
			return err
		}
		if e := r.fail(ctx, re); e != nil {
			return e
		}
		if re.DeadLettered && re.EventID != id {
			continue
		}
		return re
	}
}

// route decides one Event. For waiting Work, earlier says to route the
// Work's earlier unrouted input first.
func (r *Router) route(ctx context.Context, id domain.ID, earlier bool) error {
	var followed domain.ID
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// A retry not yet due is refused before anything else is read; the
		// check shares the snapshot's View rather than taking one of its
		// own (#1033).
		var s routeSnapshot
		var first domain.ID
		if err := r.view(ctx, func(tx storage.Tx) error {
			if e := r.backoffInTx(tx, id); e != nil {
				return e
			}
			var e error
			if s, e = snapshot(tx, id); e != nil || s.event.Routed || s.work != nil {
				first = ""
				return e
			}
			first, e = earlierOnKeyInTx(tx, s.event)
			return e
		}); err != nil {
			return err
		}
		if s.event.Routed || SchedulerEvent(s.event.Event) {
			return nil
		}
		if first != "" {
			// No earlier Event becomes unrouted again, so once none is left the
			// transaction that writes the decision needn't look.
			if first == followed {
				return storage.ErrConflict
			}
			if err := r.route(ctx, first, earlier); err != nil {
				return err
			}
			followed = first
			continue
		}
		if s.event.Event.Type == domain.TypeExecutionUsage {
			stop := false
			if err := r.transact(ctx, nil, func(tx storage.Tx) error {
				routable, e := usageRoutableInTx(tx, id, r.options.CausalLimits)
				if stop = e == nil && !routable; stop {
					e = tx.MarkRouted(id, "", "unmatched")
				}
				return e
			}); err != nil {
				return err
			}
			if stop {
				return nil
			}
		}
		if earlier && s.work != nil && s.work.State == domain.WorkWaiting {
			// Its own route says whether earlier input is input at all, and
			// whether it wakes the Work.
			earlier = false
			if err := r.routeEarlier(ctx, *s.work, s.event.Sequence); err != nil {
				return err
			}
			continue
		}
		var wp routePlan
		var werr error
		attachOnly := false
		if s.work != nil && s.work.State == domain.WorkWaiting {
			// The Wait decides whether the input wakes the Work. The routes
			// still say what the Work is, so its display follows the source,
			// and whether input that doesn't wake it reaches it at all: one
			// no route passes to the Work is recorded as unmatched, as it
			// would be were the Work not waiting, not kept as context.
			// A match that only attaches keys (DeliverNone) isn't input, so
			// the Wait has nothing to decide: it is routed below as for
			// Work that isn't waiting.
			// Input whose route fails is no input until the route answers, so
			// the Wait isn't judged on it (routeWaitingInTx).
			wp, werr = r.evaluate(ctx, s, nil)
			attachOnly = werr == nil && wp.selected != nil && wp.decision.Deliver == extension.DeliverNone
		}
		if s.work != nil && s.work.State == domain.WorkWaiting && !attachOnly {
			display, answer := r.waitingDecision(s, wp, werr)
			var handled bool
			err := r.transact(ctx, nil, func(tx storage.Tx) error {
				a, e := tx.Event(id)
				if handled = e == nil && a.Routed; handled || e != nil {
					return e
				}
				handled, e = routeWaitingInTx(tx, r.now(), r.options.CausalLimits, id, answer)
				if e != nil || !handled {
					return e
				}
				if werr == nil && wp.selected != nil {
					if e = markFinishingInTx(tx, s.work.ID, s.event, wp.decision); e != nil {
						return e
					}
				}
				return putDisplayInTx(tx, *s.work, display)
			})
			if err != nil {
				return err
			}
			if handled {
				return nil
			}
			continue
		}
		if s.work != nil {
			var prior domain.ID
			err := r.view(ctx, func(tx storage.Tx) error {
				prior = ""
				earlier, e := orderedInputTo(tx, *s.work, s.event.Sequence)
				if e != nil {
					return e
				}
				for _, a := range earlier {
					w, e := inputOwner(tx, a)
					if routeIdentityConflict(e) || e != nil && !errors.Is(e, storage.ErrNotFound) {
						return e
					}
					if w.ID == s.work.ID {
						prior = a.Event.ID
						break
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
			if prior != "" {
				return storage.ErrConflict
			}
		}
		finished := s.work != nil && s.work.State.Terminal()
		p, err := wp, werr
		if !attachOnly {
			p, err = r.evaluate(ctx, s, nil)
		}
		// A route that failed for a reason that may pass is asked again,
		// for finished Work too: it may have asked for a successor.
		if err != nil && (!finished || !routeFailedForGood(err)) {
			return err
		}
		// Terminal ownership is final: late input never mutates finished
		// Work or makes it runnable. Only a route asking for a successor
		// acts on it, by opening new Work; a successor's first input is
		// the Event, so a match that only attaches never opens one.
		var predecessor *domain.Work
		if finished {
			// A route that can never be evaluated asks for nothing: the
			// input is terminal, as it always was for finished Work.
			if err == nil && p.selected != nil && !p.addressed && p.decision.Successor && p.decision.Deliver != extension.DeliverNone {
				predecessor = s.work
			} else {
				p = terminalPlan(s.event, p, err)
			}
		}
		// New Work needs an active scope; input to Work that exists doesn't,
		// so a disabled scope's Work can still be cancelled and drained.
		opens := predecessor != nil || s.work == nil && p.selected != nil && p.decision.Deliver != extension.DeliverNone && (s.event.Event.CorrelationKey != nil || p.decision.CreateID != "")
		if opens {
			var state ScopeState
			if e := r.transact(ctx, nil, func(tx storage.Tx) error {
				var e error
				if state, e = ScopeStateInTx(tx, s.scope.ID); e != nil || state != ScopeRemoved {
					return e
				}
				// Nothing can come of it: record why and let it go.
				a, e := tx.Event(id)
				if e != nil || a.Routed {
					return e
				}
				if e = putJSON(tx, routeNamespace, identity(string(id)), RouteRecord{EventID: id, Generation: r.options.Generation, Policy: "unmatched", Reason: "scope_removed"}); e != nil {
					return e
				}
				return tx.MarkRouted(id, "", "unmatched")
			}); e != nil {
				return e
			}
			switch state {
			case ScopeRemoved:
				return nil
			case ScopeDisabled:
				return ErrScopeInactive
			}
		}
		var projected *domain.Work
		if predecessor != nil {
			w, e := successorWork(id, *predecessor, p.selected.Name, p.decision)
			if e != nil {
				return e
			}
			projected = &w
		} else if s.work != nil {
			w := *s.work
			w.CorrelationKeys = append([]domain.CorrelationKey(nil), w.CorrelationKeys...)
			projected = &w
		} else if p.selected != nil && p.decision.Deliver != extension.DeliverNone && (s.event.Event.CorrelationKey != nil || p.decision.CreateID != "") {
			// A match that only attaches needs Work to attach to; it
			// creates none.
			w := domain.Work{ID: p.decision.CreateID, Kind: p.decision.Kind, ScopeID: s.scope.ID, State: domain.WorkReady, Context: p.decision.Context, Grants: slices.Clone(p.decision.Grants), Route: p.selected.Name, RequestedBy: p.decision.RequestedBy}
			if w.ID == "" {
				w.ID = domain.ID("work/" + identity(string(id)))
			}
			if w.Kind == "" {
				return extension.ErrInvalid
			}
			if s.event.Event.CorrelationKey != nil {
				w.CorrelationKeys = []domain.CorrelationKey{*s.event.Event.CorrelationKey}
			}
			projected = &w
		}
		if projected != nil && p.selected != nil && !projected.State.Terminal() {
			appendKeys(projected, p.decision.AttachKeys)
			// Displays apply in evaluation order: earlier input this
			// Event's keys bring in is evaluated below, on top of it, so
			// each handler sees the display it replaces and nothing one
			// added is lost.
			setDisplay(projected, p.decision.Display)
		}
		plans := []routePlan{}
		// New attachments bring earlier unprocessed events into this atomic batch.
		// They see the projected ownership; checkpointed history is never replayed.
		// Waiting Work's input is the Wait's to decide, so an attachment to
		// it brings nothing in: earlier input on the new keys conflicts
		// below and is routed on its own first.
		if projected != nil && !projected.State.Terminal() && projected.State != domain.WorkWaiting {
			planned := map[domain.ID]bool{}
			// earlier is the input the projected Work's keys reach so far,
			// read again whenever an attachment adds keys, so input the new
			// keys bring in later in the log joins in acceptance order.
			var earlier []domain.AcceptedEvent
			read := func() error {
				return r.view(ctx, func(tx storage.Tx) error {
					var e error
					earlier, e = orderedInputTo(tx, *projected, s.event.Sequence)
					return e
				})
			}
			for {
				changed := false
				if err := read(); err != nil {
					return err
				}
				for i := 0; i < len(earlier); i++ {
					a := earlier[i]
					if a.Routed || planned[a.Event.ID] || !eventTargets(a.Event, *projected) {
						continue
					}
					// Scope metadata is immutable; a key attachment cannot grant
					// authority over input accepted into another Scope.
					var addressed string
					e := r.view(ctx, func(tx storage.Tx) error {
						if _, e := inputOwner(tx, a); routeIdentityConflict(e) {
							return e
						}
						scope, e := scopeForEvent(tx, a)
						if e != nil {
							return e
						}
						if scope != "" && scope != projected.ScopeID {
							return storage.ErrConflict
						}
						if a.Event.WorkID != "" && a.Event.WorkID != projected.ID {
							return storage.ErrInvalid
						}
						if a.Event.ExecutionID != "" {
							x, e := tx.Execution(a.Event.ExecutionID)
							if e != nil {
								return e
							}
							if x.WorkID != projected.ID {
								return storage.ErrInvalid
							}
						}
						addressed, e = addressedBindingInTx(tx, a.Event, projected)
						return e
					})
					if e != nil {
						return e
					}
					bs := s
					bs.event = a
					bs.work = projected
					bs.addressed = addressed
					bp, e := r.evaluate(ctx, bs, nil)
					if e != nil {
						return e
					}
					plans = append(plans, bp)
					planned[a.Event.ID] = true
					changed = true
					if bp.selected != nil {
						keys := len(projected.CorrelationKeys)
						appendKeys(projected, bp.decision.AttachKeys)
						setDisplay(projected, bp.decision.Display)
						if len(projected.CorrelationKeys) > keys {
							// Carry on after a with the input the new
							// keys reach as well.
							if err := read(); err != nil {
								return err
							}
							i, _ = slices.BinarySearchFunc(earlier, a.Sequence+1, func(x domain.AcceptedEvent, seq uint64) int { return cmp.Compare(x.Sequence, seq) })
							i--
						}
					}
				}
				if !changed {
					break
				}
			}
			sort.Slice(plans, func(i, j int) bool { return plans[i].event.Sequence < plans[j].event.Sequence })
		}
		plans = append(plans, p)
		err = r.transact(ctx, nil, func(tx storage.Tx) error {
			fresh, e := snapshot(tx, id)
			if e != nil {
				return e
			}
			if fresh.event.Routed {
				return nil
			}
			if !reflect.DeepEqual(fresh.scopes, s.scopes) || !reflect.DeepEqual(fresh.work, s.work) {
				return errRouteRetry
			}
			// A generation may have made the scope inactive since the check
			// above; going round again takes the path for that state.
			if opens {
				if state, e := ScopeStateInTx(tx, s.scope.ID); e != nil {
					return e
				} else if state != ScopeActive {
					return errRouteRetry
				}
			}
			if projected != nil {
				// Recheck all preexisting pending inputs, including execution-only targets.
				included := map[domain.ID]bool{}
				for _, planned := range plans {
					included[planned.event.Event.ID] = true
				}
				earlier, e := orderedInputTo(tx, *projected, s.event.Sequence)
				if e != nil {
					return e
				}
				for _, a := range earlier {
					w, e := inputOwner(tx, a)
					// Unowned newly attached keys are validated after PutWork.
					if routeIdentityConflict(e) || e != nil && !errors.Is(e, storage.ErrNotFound) {
						return e
					}
					if (w.ID == projected.ID || eventTargets(a.Event, *projected)) && !included[a.Event.ID] {
						return storage.ErrConflict
					}
				}
				if predecessor != nil {
					if e = r.openSuccessorInTx(tx, *predecessor, *projected, s.event.Event.ID); e != nil {
						return e
					}
				} else if !projected.State.Terminal() {
					if e = tx.PutWork(*projected, projected.Revision); errors.Is(e, storage.ErrConflict) && projected.State == domain.WorkWaiting {
						// Another Work owns a key the route attaches, and may
						// for good: a failure, so that the Event is set aside
						// and holds up nothing the Wait is for.
						return &RouteError{EventID: id, Route: p.selected.Name, Code: RouteHandlerFailed, Retryable: true, Err: fmt.Errorf("attach the route's keys: %w", e)}
					}
					if e != nil {
						return e
					}
				}
			}
			for _, planned := range plans {
				a, e := tx.Event(planned.event.Event.ID)
				if e != nil {
					return e
				}
				if a.Routed {
					return errRouteRetry
				}
				planned.event = a
				if projected != nil {
					scope, e := scopeForEvent(tx, a)
					if e != nil {
						return e
					}
					if scope != "" && scope != projected.ScopeID {
						return storage.ErrConflict
					}
					owner, e := routeOwner(tx, a.Event)
					if e != nil && !errors.Is(e, storage.ErrNotFound) {
						return e
					}
					if owner.ID != "" && owner.ID != projected.ID {
						return storage.ErrInvalid
					}
				}
				if e = r.apply(tx, planned, projected, s.scope); e != nil {
					return e
				}
			}
			return nil
		})
		if errors.Is(err, errRouteRetry) {
			continue
		}
		return err
	}
}

// routeEarlier routes waiting Work's unrouted input accepted before sequence
// before, each on its own and in order. One whose route fails is set aside, as
// a Wait never holds input up for a route that errs.
func (r *Router) routeEarlier(ctx context.Context, w domain.Work, before uint64) error {
	var inputs []domain.AcceptedEvent
	if err := r.view(ctx, func(tx storage.Tx) (e error) {
		inputs, e = orderedInputTo(tx, w, before)
		return e
	}); err != nil {
		return err
	}
	for _, a := range inputs {
		err := r.route(ctx, a.Event.ID, false)
		if err != nil && ctx.Err() != nil {
			return err
		}
		// A retry not yet due was counted already, and is set aside with
		// the caller's Event.
		var re *RouteError
		if errors.As(err, &re) && !re.Backoff {
			if err = r.fail(ctx, re); err != nil {
				return err
			}
		}
	}
	return nil
}

// successorWork is the Work route's Successor decision opens for the
// Event id, whose owner, predecessor, has finished: new, ready Work in the
// predecessor's scope with the decision's identity, kind and keys. The
// Event's own key stays with the predecessor, which routes it on.
func successorWork(id domain.ID, predecessor domain.Work, route string, d extension.RouteDecision) (domain.Work, error) {
	if d.Kind == "" {
		return domain.Work{}, extension.ErrInvalid
	}
	w := domain.Work{ID: d.CreateID, Kind: d.Kind, ScopeID: predecessor.ScopeID, State: domain.WorkReady, Context: d.Context, Grants: slices.Clone(d.Grants), Route: route, RequestedBy: cmp.Or(d.RequestedBy, predecessor.RequestedBy)}
	if w.ID == "" {
		w.ID = domain.ID("work/" + identity(string(id)))
	}
	// A successor owns a key of its own, its generation key (B04): its
	// Waits subscribe on it.
	if w.ID == predecessor.ID || len(d.AttachKeys) == 0 {
		return domain.Work{}, extension.ErrInvalid
	}
	for _, k := range d.AttachKeys {
		if containsKey(predecessor, k) {
			return domain.Work{}, extension.ErrInvalid
		}
	}
	appendKeys(&w, d.AttachKeys)
	setDisplay(&w, d.Display)
	return w, nil
}

// openSuccessorInTx stores w, the successor of finished Work predecessor,
// so predecessor's keys route to it from now on, and records the link as
// a core.work.created Event caused by the Event that asked for it.
func (r *Router) openSuccessorInTx(tx storage.Tx, predecessor, w domain.Work, trigger domain.ID) error {
	var existing domain.ID
	if err := getJSON(tx, successorNamespace, identity(string(predecessor.ID)), &existing); err == nil {
		return errRouteRetry
	} else if !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if _, err := tx.Work(w.ID); err == nil {
		return storage.ErrConflict
	} else if !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if err := tx.PutWork(w, 0); err != nil {
		return err
	}
	if err := putJSON(tx, successorNamespace, identity(string(predecessor.ID)), w.ID); err != nil {
		return err
	}
	if err := putJSON(tx, predecessorNamespace, identity(string(w.ID)), predecessor.ID); err != nil {
		return err
	}
	data, err := json.Marshal(struct{ WorkID, ParentID, PredecessorID domain.ID }{w.ID, "", predecessor.ID})
	if err != nil {
		return err
	}
	now := r.now()
	created := domain.Event{ID: domain.ID("work-created/" + identity(string(w.ID))), Type: "core.work.created", Source: "core.work", DeliveryID: "created/" + string(w.ID),
		OccurredAt: now, ReceivedAt: now, CausationID: trigger, WorkID: w.ID, Data: domain.Payload{Schema: "core.work.created.v1", Data: data}}
	_, _, err = AcceptDerivedInTx(tx, now, r.options.CausalLimits, w.ScopeID, trigger, created)
	return err
}

func (r *Router) apply(tx storage.Tx, p routePlan, w *domain.Work, scope domain.Scope) error {
	rec := RouteRecord{EventID: p.event.Event.ID, Generation: r.options.Generation, Policy: "unmatched", Reason: "no_match", DisplayRefused: p.refused, Unowned: w == nil}
	if p.selected != nil {
		rec.Route, rec.Binding = p.selected.Name, p.selected.Binding
		rec.HandlerReason = extension.Clip(p.decision.Reason, MaxRefusalReason)
	}
	if w != nil {
		rec.WorkID = w.ID
	}
	if w != nil && w.State.Terminal() {
		rec.Policy, rec.Reason = "terminal", "terminal_work"
		// Why no successor was opened: each route's answer, or the
		// failure that stopped them being asked.
		rec.Refusals, rec.Error = p.refusals, p.failure
	} else if p.selected != nil && p.decision.Deliver == extension.DeliverNone {
		// Only the keys were for the Work; the Event is in its history
		// but is not its input.
		rec.Policy, rec.Reason = extension.DispositionAttach, "attached"
		if p.kept {
			rec.Reason, rec.Refusals = ReasonRouteOnly, p.refusals
		}
		if w == nil {
			rec.Policy, rec.Reason = "unmatched", "nothing_to_attach"
		}
	} else if p.selected != nil && w != nil {
		var target *domain.Execution
		var err error
		route, err := r.deliveryRouteInTx(tx, p, *w, scope)
		if err != nil {
			return err
		}
		rec.Binding = route.Binding
		if rec.Policy, rec.Reason, target, err = r.policyInTx(tx, route, *w, scope); err != nil {
			// The running attempt can't be given this input (another
			// binding, or its pinned capabilities lack the control). It
			// isn't a route failure: the input waits, uncounted, until
			// the attempt ends and it queues.
			return err
		}
		if p.addressed {
			rec.Reason = ReasonAddressed
			if !addressedEvent(p.event.Event) {
				rec.Reason = ReasonAwaited
			}
		}
		if rec.Policy != "drop" {
			input := QueuedInput{EventID: p.event.Event.ID, Sequence: p.event.Sequence, Binding: route.Binding, Wake: p.decision.Wake, Late: setAside(p.event) || toldOfLoss(p.event.Event), Finishing: p.decision.Finishing, Topic: topicKey(p.event.Event.Source, p.decision.Topic)}
			if err := putJSON(tx, queueNamespace, queueKey(w.ID, p.event.Sequence), input); err != nil {
				return err
			}
			if p.renews() {
				renewed, err := renewRetryInTx(tx, w.ID, p.event)
				if err != nil {
					return err
				}
				if renewed {
					rec.Reason = ReasonRetryRenewed
				}
			}
			if rec.Policy == "inject" || rec.Policy == "interrupt" {
				intent := ControlIntent{ID: identity(string(p.event.Event.ID), string(target.ID), fmt.Sprint(target.Lease.Epoch), rec.Policy), EventID: p.event.Event.ID, WorkID: w.ID, ExecutionID: target.ID, Epoch: target.Lease.Epoch, Policy: rec.Policy, Binding: rec.Binding}
				if err := putJSON(tx, intentNamespace, intent.ID, intent); err != nil {
					return err
				}
			}
		}
	}
	if p.selected != nil && w != nil && !w.State.Terminal() {
		if err := settleTopicsInTx(tx, w.ID, p.event.Event, p.decision.Settles); err != nil {
			return err
		}
	}
	if p.selected == nil && !(w != nil && w.State.Terminal()) {
		if !setAside(p.event) {
			// One set aside is in the Work's history already, and stays.
			rec.WorkID = ""
		}
		// Nothing else reports why no route took the Event, so keep what
		// each handler said.
		rec.Refusals = p.refusals
	}
	if err := putJSON(tx, routeNamespace, identity(string(rec.EventID)), rec); err != nil {
		return err
	}
	if err := tx.Delete(routeFailureNamespace, routeFailureKey(rec.EventID)); err != nil {
		return err
	}
	return tx.MarkRouted(rec.EventID, rec.WorkID, rec.Policy)
}

// renews reports whether p's input asks for a fresh retry budget: its route
// says so, or no route took it and an operator addressed it to the Work. A
// child's news, addressed the same way, asks for none.
func (p routePlan) renews() bool {
	return p.decision.Renew || p.addressed && p.event.Event.Source == ManualSource
}

// deliveryRouteInTx is the route p's input is delivered on for Work w: the
// selected route, on the binding the Work runs on when the decision asks for
// it (DeliverCurrent) and the Work has one that is still configured.
func (r *Router) deliveryRouteInTx(tx storage.Tx, p routePlan, w domain.Work, scope domain.Scope) (domain.Route, error) {
	route := *p.selected
	if p.decision.Deliver != extension.DeliverCurrent {
		return route, nil
	}
	current, err := workBindingInTx(tx, w)
	if err == nil && current == "" {
		// A successor that hasn't run yet carries on its predecessor's
		// Work, so it runs where its predecessor did.
		current, err = predecessorBindingInTx(tx, w.ID)
	}
	if err != nil || current == "" || current == route.Binding {
		return route, err
	}
	if _, err := r.binding(scope, current); err != nil {
		// A binding config has since removed: the route's own takes it.
		return route, nil
	}
	route.Binding = current
	return route, nil
}

// policyInTx decides, without writing, what a selected route does with input
// for nonterminal Work w: the effective policy, its reason, and the running
// attempt an inject or interrupt targets. Routing records it; a route trace
// reports it.
func (r *Router) policyInTx(tx storage.Tx, route domain.Route, w domain.Work, scope domain.Scope) (policy, reason string, target *domain.Execution, err error) {
	policy, reason = route.ActivePolicy, "matched"
	if policy == "" {
		policy = "queue"
	}
	b, err := r.binding(scope, route.Binding)
	if err != nil {
		return "", "", nil, err
	}
	if policy == "inject" && !b.Capabilities.Inject || policy == "interrupt" && !b.Capabilities.Interrupt {
		policy, reason = b.Fallback, "unsupported_control"
	}
	if w.State != domain.WorkRunning {
		policy = "queue"
	}
	if policy != "inject" && policy != "interrupt" {
		return policy, reason, nil, nil
	}
	if target, err = unfinishedAttemptInTx(tx, w.ID); err != nil {
		return "", "", nil, err
	}
	if target == nil || target.State != domain.ExecutionRunning {
		return "", "", nil, storage.ErrConflict
	}
	pinned, pinErr := attemptState(tx, target.ID)
	if pinErr != nil && !errors.Is(pinErr, storage.ErrNotFound) {
		return "", "", nil, pinErr
	}
	if pinErr == nil && (policy == "inject" && !pinned.Capabilities.Inject || policy == "interrupt" && !pinned.Capabilities.Interrupt) {
		if b.Fallback == "" {
			return "", "", nil, extension.ErrUnsupported
		}
		policy, reason = b.Fallback, "target_control_unsupported"
	}
	if target.ExecutorBinding != route.Binding {
		// The old attempt retains its original binding. Config/attempt
		// generation pinning is owned by the scheduler, never inferred
		// from a new route's control-capable executor registration.
		if b.Fallback == "" {
			return "", "", nil, extension.ErrUnsupported
		}
		policy, reason = b.Fallback, "target_binding_mismatch"
	}
	return policy, reason, target, nil
}
func queueKey(work domain.ID, seq uint64) string {
	return identity(string(work)) + fmt.Sprintf("/%020d", seq)
}
func pendingInputs(tx storage.Tx, work domain.ID) (out []QueuedInput, err error) {
	entries, e := tx.List(queueNamespace, identity(string(work))+"/")
	if e != nil {
		return nil, e
	}
	// List carries each entry's value: reading it again by key would be a
	// round trip per input on a backend across the network (#1033).
	for _, entry := range entries {
		var input QueuedInput
		if e = json.Unmarshal(entry.Value, &input); e != nil {
			return nil, e
		}
		out = append(out, input)
	}
	return out, nil
}

// QueuedWork is the oldest input queued for each Work that has any and how
// many it has, keyed by the identity queueKey files the Work's input under.
type QueuedWork map[string]queuedInputs

type queuedInputs struct {
	oldest QueuedInput
	count  int
}

// QueuedWorkInTx reads what input each Work has queued in one List of the
// queue, however many Work there are, where PendingInputsInTx for each
// would be a read per Work (#1033). It never consumes input.
func QueuedWorkInTx(tx storage.Tx) (QueuedWork, error) {
	entries, err := tx.List(queueNamespace, "")
	if err != nil {
		return nil, err
	}
	out := QueuedWork{}
	for _, entry := range entries {
		i := strings.IndexByte(entry.Key, '/')
		if i <= 0 {
			continue
		}
		var input QueuedInput
		if err = json.Unmarshal(entry.Value, &input); err != nil {
			return nil, err
		}
		in, ok := out[entry.Key[:i]]
		if !ok || input.Sequence < in.oldest.Sequence {
			in.oldest = input
		}
		in.count++
		out[entry.Key[:i]] = in
	}
	return out, nil
}

// Oldest is the Work's oldest unread input, if it has any.
func (q QueuedWork) Oldest(work domain.ID) (QueuedInput, bool) {
	in, ok := q[identity(string(work))]
	return in.oldest, ok
}
func (r *Router) PendingInputs(ctx context.Context, work domain.ID) (out []QueuedInput, err error) {
	err = storage.View(ctx, r.store, r.now(), func(tx storage.Tx) error { var e error; out, e = pendingInputs(tx, work); return e })
	return
}
func (r *Router) Intents(ctx context.Context, work domain.ID) (out []ControlIntent, err error) {
	err = storage.View(ctx, r.store, r.now(), func(tx storage.Tx) error {
		out = nil
		entries, e := tx.List(intentNamespace, "")
		if e != nil {
			return e
		}
		for _, entry := range entries {
			var intent ControlIntent
			if e = json.Unmarshal(entry.Value, &intent); e != nil {
				return e
			}
			if work == "" || intent.WorkID == work {
				out = append(out, intent)
			}
		}
		return nil
	})
	return
}

// RouteDecisionInTx reads the durable routing decision recorded for an
// accepted Event (operator route explanation). ok is false while the Event
// is unrouted or matched no route.
func RouteDecisionInTx(tx storage.Tx, event domain.ID) (RouteRecord, bool, error) {
	var out RouteRecord
	err := getJSON(tx, routeNamespace, identity(string(event)), &out)
	if errors.Is(err, storage.ErrNotFound) {
		return out, false, nil
	}
	return out, err == nil, err
}

func (r *Router) Decision(ctx context.Context, event domain.ID) (out RouteRecord, err error) {
	err = storage.View(ctx, r.store, r.now(), func(tx storage.Tx) error {
		out = RouteRecord{}
		return getJSON(tx, routeNamespace, identity(string(event)), &out)
	})
	return
}

// ConsumeInputsInTx joins claiming with durable consumed-input history. The
// caller must apply its trusted scheduler/lease guard to the outer transaction.
func ConsumeInputsInTx(tx storage.Tx, work, execution domain.ID) (inputs []QueuedInput, err error) {
	x, e := tx.Execution(execution)
	if e != nil {
		return nil, e
	}
	if x.WorkID != work {
		return nil, storage.ErrInvalid
	}
	inputs, e = pendingInputs(tx, work)
	if e != nil {
		return nil, e
	}
	for _, input := range inputs {
		key := queueKey(work, input.Sequence)
		if e = putJSON(tx, consumedNamespace, key+"/"+identity(string(execution)), struct {
			Input       QueuedInput
			ExecutionID domain.ID
		}{input, execution}); e != nil {
			return nil, e
		}
		if e = tx.Delete(queueNamespace, key); e != nil {
			return nil, e
		}
	}
	return inputs, nil
}
