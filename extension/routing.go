package extension

import (
	"context"
	"encoding/json"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// RouteInput is a detached, read-only snapshot. A handler may be evaluated again
// after a revision conflict; it must be deterministic and perform no side effects.
// Only what a decision's Display says may also draw on what the extension
// already holds (RouteDecision.Display).
type RouteInput struct {
	Event domain.AcceptedEvent
	// Scope is the Event's Scope with its effective routes and bindings:
	// those it inherits as well as its own (InheritRoutes), so a handler
	// can find the route that created Work (domain.Work.Route) whichever
	// Scope declares it.
	Scope domain.Scope
	Work  *domain.Work
	// Route is the effective route being evaluated, including its opaque
	// handler Config, so one handler can serve several routes (for example
	// one per binding) and select only the input its own route declares.
	Route domain.Route
}

// RouteDecision describes a first match. CreateID/Kind are used only when no
// owner exists; AttachKeys are appended atomically or the entire route fails.
// A successor must use a distinct key; terminal ownership is never transferred.
// Reason says in a short phrase why the handler matched or skipped ("a new
// issue the labels admit", "not an issue this entry watches"). It explains a
// route trace and never changes the decision.
// Display, when set on a match, replaces the Work's display (ValidateDisplay);
// nil keeps what it has, so a handler sets it only when it has something to
// say (the handler sees the current one on RouteInput.Work).
// Display describes the Work and decides nothing, so unlike the rest of the
// decision it may draw on what the extension already holds, such as a
// person's name its ingress read. That may be missing (a restart forgets
// what is in memory), so the handler falls back to what the Event says, and
// keeps a better display the Work already has. While what the extension
// holds is unchanged, the same input gives the same Display.
// Context, like CreateID and Kind, applies only to Work the match creates:
// it is the new Work's context (what read_context returns, and what an
// executor reads per Work, such as a chosen model or the item the Work is on,
// ItemContext). It never changes an existing Work's context.
type RouteDecision struct {
	Match      bool
	CreateID   domain.ID
	Kind       string
	AttachKeys []domain.CorrelationKey
	Reason     string
	Display    *domain.WorkDisplay
	Context    domain.Payload
	// Grants are the bound binding's grants a created Work opts into
	// (domain.Work.Grants), by name. Only a decision that creates Work sets
	// them; a name the binding does not offer is ignored when it runs.
	Grants []string
	// RequestedBy is the person who asked for the Work a match creates
	// (domain.Work.RequestedBy), as kind:id, which a budget on each person
	// counts its use against. An extension vouches only for its own people,
	// whose kind is its name (Person), and may otherwise name only the
	// Event's Actor, whom the host checked: the host refuses a decision that
	// names anybody else. Leave it empty when nobody asked, as for a schedule,
	// an alert or what a bot opened. A successor without one is its
	// predecessor's person's.
	RequestedBy string
	// Successor, on a match for an Event whose Work has finished
	// (RouteInput.Work terminal), opens new Work that succeeds it: CreateID,
	// Kind, Display, Context and Grants describe it as for any created
	// Work, and AttachKeys are its own keys, at least one: the first is its
	// generation key, distinct from every key of the finished Work. The
	// Event is its first input, a core.work.created Event names its
	// predecessor, and the finished Work's keys route to it from then on;
	// its Waits see input arriving that way as carrying its generation key.
	// The finished Work keeps its keys and stays as it was. Without
	// Successor, input for finished Work is checkpointed as terminal; on
	// Work that hasn't finished it means nothing.
	Successor bool
	// Deliver says what a match does with the Event once its keys are
	// attached: DeliverRoute (the zero value) queues it as input on the
	// route's binding, DeliverNone only correlates it with the Work, and
	// DeliverCurrent queues it on the binding the Work already runs on.
	Deliver RouteDelivery
	// Renew, on a match that queues the Event for Work whose automatic
	// retries are spent (they ran out, or an attempt failed permanently),
	// gives the Work a fresh retry budget, so the Event starts an attempt
	// instead of waiting for a manual retry. A handler sets it for input
	// that is a reason to try again from someone it lets start the Work,
	// such as an admitted person's message, and not for automated news, which would restart Work that fails every time.
	// It never shortens a retry's backoff or lifts a hold, a cancellation
	// or a causal refusal, and an Event accepted before the failure renews
	// nothing. On any other Work it means nothing.
	Renew bool
	// Wake, on a match that queues the Event, makes it wake the Work from
	// any Wait, whatever the Wait matches, and also when the Event was
	// queued during the turn that went on to wait. Without it, input a Wait
	// doesn't match is kept as context until something else wakes the Work.
	// A handler sets it for input the Work must always hear, such as an
	// admitted person's message, so an agent's choice of what to wait for
	// can't leave them unanswered. It lifts no hold and no causal refusal.
	// With DeliverNone, or on Work that isn't waiting, it means nothing.
	Wake bool
	// Finishing, on a match that queues the Event, says it asks for no more
	// work: all the Work has to do is take it in and finish what it handed
	// back, such as news that what it made was accepted. A turn of started
	// Work whose every unread input says so may use one of its scope's
	// finishing slots (limits.finishing_slots) while longer turns fill the
	// scope. It is a forecast, made before the turn: a handler sets it only
	// where the Event itself says so, and never for input that may ask for
	// changes, because a turn that proves long keeps the slot until it ends.
	// With DeliverNone it means nothing.
	Finishing bool
	// Topic, on a match that queues the Event, names what it is about, in
	// the handler's own words, so that a decision about another Event can
	// settle it (Settles).
	Topic string
	// Settles, on a match, are topics the Event says need no more work, as
	// an approval says of the points its reviewer had closed. The Work's
	// input on one of them is then Finishing too, whichever of the two
	// Events is routed first. It holds with DeliverNone as well. A topic is
	// only ever settled by an Event of the source its own input came from.
	Settles []string
}

// RouteDelivery is what a matching route does with the Event (RouteDecision.Deliver).
type RouteDelivery string

const (
	// DeliverRoute queues the Event as input on the route's binding, with
	// the route's active policy.
	DeliverRoute RouteDelivery = ""
	// DeliverNone attaches the decision's keys and records the Event in the
	// Work's history (disposition "attach") without making it input, so it
	// starts no turn. It needs Work that already exists: a match with no
	// owner creates nothing and is recorded as unmatched.
	DeliverNone RouteDelivery = "none"
	// DeliverCurrent queues the Event as input on the binding the Work runs
	// on next (its queued input's, its retry's, or its last rebind's or
	// attempt's), with the route's active policy. A successor that has not
	// run yet takes it on the binding its predecessor ran on; other Work
	// that has not run yet takes it on the route's binding, as with
	// DeliverRoute.
	DeliverCurrent RouteDelivery = "current"
)

// Valid reports whether d is one of the deliveries above.
func (d RouteDelivery) Valid() bool {
	return d == DeliverRoute || d == DeliverNone || d == DeliverCurrent
}

// DispositionAttach is how an Event that is in its Work's history without being
// its input is recorded: one a DeliverNone match correlated with the Work, or one
// that only a route may make input (domain.Event.RouteOnly) and none took.
const DispositionAttach = "attach"

// DispositionUnmatched is how an Event no route took is recorded. It is no
// Work's input, though RoutedWorkID may name the Work whose history keeps it.
const DispositionUnmatched = "unmatched"

// RouteHandler decides whether its route takes an Event. Match must be free
// of side effects: routing may evaluate it again after a revision conflict,
// and a route trace calls it for hypothetical Events that never happen, so it
// decides from its input alone (Display aside: RouteDecision.Display) and
// records, sends or counts nothing.
// RouteBinding is the binding a route binds, as a route handler's binding
// check sees it (inproc.ConfigType.Binding): its executor, the toolbelt
// operations it grants and its executor config.
type RouteBinding struct {
	Executor string
	// Capabilities are what the binding's executor declares
	// (Executor.Capabilities), so a handler can judge the binding by what
	// it runs (NoProcess: no process the agent controls) rather than by
	// the executor's name. An executor the host has not registered
	// declares nothing, so they are all false.
	Capabilities domain.Capabilities
	Operations   []string
	Config       json.RawMessage
	// Grants are what the binding offers a Work beyond Operations and
	// Config (domain.Binding.Grants).
	Grants []domain.BindingGrant
}

type RouteHandler interface {
	Match(context.Context, RouteInput) (RouteDecision, error)
}

// Skip is a non-matching decision with its reason. It says only that this
// route doesn't take the Event, so a later route may, and so may the Wait of
// Work that is parked: an Event no route takes is often just what a Wait is
// for (a dependency met, an answer). For an Event that is the Work's own but
// not news to it (an edit of a comment it has read), match with DeliverNone
// instead, which keeps it in the Work's history and wakes nothing. What must not
// reach the Work even while no route is asked about it, because config has none
// that would be, the source marks with domain.Event.RouteOnly.
//
// So it is, too, when a route failed on the Event first: the failure delays what
// happens to it until every route has answered, and changes none of it.
func Skip(reason string) RouteDecision { return RouteDecision{Reason: reason} }

// RouteSample is a named hypothetical Event a view offers for a route trace
// ("Suppose a new issue is opened"). Event carries the type, source,
// correlation key and data; the host assigns identity and times.
type RouteSample struct {
	ID    string
	Title string
	Event domain.Event
}

// SampleInput is what a RouteSampler builds its samples from: the scope and
// route they are for, and the host's clock, for samples whose data carries a
// time the handler compares with the host's (a message written just now).
type SampleInput struct {
	Scope domain.Scope
	Route domain.Route
	Now   time.Time
}

// RouteSampler is optional on a RouteHandler: the samples it offers for a
// route in a scope, built from the route's and scope's configuration (the
// entry's source namespace, its labels) so they trace as written. IDs are
// stable and unique within the handler. Like Match it must perform no side
// effects.
type RouteSampler interface {
	Samples(context.Context, SampleInput) []RouteSample
}

// InheritRoutes resolves root-to-leaf routes. A same-name override keeps the
// ancestor's slot; new names append in declaration order. Configuration validation
// must reject duplicate names within one scope and missing handlers/bindings.
func InheritRoutes(levels ...[]domain.Route) []domain.Route {
	var result []domain.Route
	slots := map[string]int{}
	for _, level := range levels {
		for _, route := range level {
			if i, ok := slots[route.Name]; ok {
				result[i] = route
			} else {
				slots[route.Name] = len(result)
				result = append(result, route)
			}
		}
	}
	return result
}
