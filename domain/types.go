// Package domain defines the five primitives. Domain-specific data is opaque.
package domain

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

type ID string
type Revision uint64

// Payload.Schema is an opaque namespaced, versioned identifier. Data is JSON.
type Payload struct {
	Schema string
	Data   json.RawMessage
}
type CorrelationKey struct{ Source, ExternalID string }
type WorkState string

const (
	WorkReady     WorkState = "ready"
	WorkRunning   WorkState = "running"
	WorkWaiting   WorkState = "waiting"
	WorkCompleted WorkState = "completed"
	WorkFailed    WorkState = "failed"
	WorkCancelled WorkState = "cancelled"
)

func (s WorkState) Terminal() bool {
	return s == WorkCompleted || s == WorkFailed || s == WorkCancelled
}
func WorkTransition(from, to WorkState) bool {
	if from.Terminal() {
		return false
	}
	switch from {
	case WorkReady:
		return to == WorkRunning || to == WorkCompleted || to == WorkCancelled || to == WorkFailed
	case WorkRunning:
		return to == WorkReady || to == WorkWaiting || to == WorkCompleted || to == WorkFailed || to == WorkCancelled
	case WorkWaiting:
		return to == WorkReady || to == WorkRunning || to == WorkFailed || to == WorkCancelled
	}
	return false
}

type Work struct {
	ID              ID
	Kind            string
	ScopeID         ID
	State           WorkState
	CorrelationKeys []CorrelationKey
	Context         Payload
	ParentID        ID
	// Display is what the Work is, in its source's words, for operator
	// views (extension.ValidateDisplay). Core stores it and never reads it.
	Display *WorkDisplay `json:",omitempty"`
	// Grants are the binding grants the Work opted into when it was
	// created (Binding.Granted); they never change after.
	Grants []string `json:",omitempty"`
	// Route is the name of the route whose match created the Work, set by
	// the runtime and never changed after. It is empty for Work no route
	// created (a child, an operator's own) and for Work created before it
	// was recorded.
	Route string `json:",omitempty"`
	// RequestedBy is the person who asked for the Work, as kind:id
	// ("github:octocat", "slack:U0123", "operator:alice"), as an Event's
	// Actor is. The runtime sets it when the Work is created, from what the
	// source vouched for or the host checked, and a child or successor has
	// that of the Work it came from. It never changes after. Core reads no
	// more into it than whether two are the same (SamePerson). It is empty
	// for Work nobody asked for (a schedule's, an alert's), and for Work
	// created before it was recorded.
	RequestedBy string `json:",omitempty"`
	// LatestExecutor is the Executor recorded on the Work's latest attempt
	// (Execution.Executor), which storage keeps as attempts are registered
	// and their executors recorded, so Work is selected by it from an
	// index. Writers' values are ignored, as for the timestamps.
	LatestExecutor string `json:",omitempty"`
	// Erased says the Work's words were erased: its Display and its Context
	// (storage.Tx.EraseWork).
	Erased               *Erasure `json:",omitempty"`
	Revision             Revision
	CreatedAt, UpdatedAt time.Time
}

// SamePerson reports whether a and b (Work.RequestedBy) name one person: they
// are the same but for the case of their letters, which no source tells people
// apart by. Nobody ("") is no person, so not the same as anybody.
func SamePerson(a, b string) bool { return a != "" && strings.EqualFold(a, b) }

// WorkDisplay is a source's short description of a Work: a title, a short
// ref ("#136"), who asked for it and links out (a ticket, a change, a thread).
type WorkDisplay struct {
	Title, Ref, Requester string `json:",omitempty"`
	Links                 []Link `json:",omitempty"`
}

// Link is a labelled http or https URL.
type Link struct{ Label, URL string }
type Event struct {
	ID                               ID
	Type, Source, DeliveryID         string
	OccurredAt, ReceivedAt           time.Time
	CorrelationKey                   *CorrelationKey
	CausationID, WorkID, ExecutionID ID
	Data                             Payload
	// Actor is who caused the Event, as kind:id ("operator:alice",
	// "github:octocat"), when the host knows: it sets it from the operator
	// credential for core.manual Events and from the caller for
	// core.action Events, never from the request. Empty otherwise.
	Actor string `json:",omitempty"`
	// Via is the client the Actor acted through, as kind:id
	// ("operator:acme-ui"), when a client credential acted for the Actor
	// (a person signed in to it), which the host checked it may. Empty
	// when the Actor acted for itself, and whenever Actor is.
	Via string `json:",omitempty"`
	// TraceParent is the W3C traceparent of the request the Event came
	// with, when it carried a valid one: a management call's, or a
	// delivery's its ingress kept. It joins the caller's trace to the run's
	// own (a span link); it grants nothing, and the host drops one that
	// isn't valid (observability.ParseTraceParent).
	TraceParent string `json:",omitempty"`
	// Revises says the Event observes an item (extension.Observation) the
	// host accepted another version of before under the same CorrelationKey,
	// so the item is not new to whoever owns that key: false is the first
	// the host heard of it there, whatever the source says of its age.
	// Versions are not ordered, so this one may be the older. The host sets
	// it when it accepts the observation, never from the source.
	Revises bool `json:",omitempty"`
	// RouteOnly says that only a route may make the Event a Work's input. One
	// that no route takes stays in the history of the Work it is for and no
	// Wait takes it, where a Wait may take any other that no route does. Its
	// source sets it when it observes the Event, on what it can already tell
	// its Work shouldn't hear unasked, such as words by someone its config
	// doesn't let in. A route that takes the Event decides as it would without
	// it. It is as the Event was first accepted with, whatever the source says
	// of it later.
	RouteOnly bool `json:",omitempty"`
}

// AcceptedEvent adds storage metadata without changing the immutable envelope.
// Sequence orders committed acceptance; routing may associate a work later.
// ScopeID is the Scope the runtime accepted the Event into, recorded once
// (storage.Tx.SetEventScope) and fixed from then on. It is empty until
// recorded: for an Event storage accepted on its own, or one accepted before
// scopes were recorded and not yet backfilled. An Event not Routed is no Work's
// input yet, though RoutedWorkID may name the Work it is set aside for until its
// route answers (storage.Tx.SetAside). Retired marks the tombstone of
// an Event moved out of the live log (storage.Tx.RetireEvent): its envelope
// and routing metadata without its payload.
type AcceptedEvent struct {
	Event        Event
	Sequence     uint64
	Routed       bool
	RoutedWorkID ID
	Disposition  string
	ScopeID      ID
	Retired      bool `json:",omitempty"`
	// Erased says the Event's words were erased (storage.Tx.EraseEvent).
	Erased *Erasure `json:",omitempty"`
}
type ExecutionState string

const (
	ExecutionPending   ExecutionState = "pending"
	ExecutionRunning   ExecutionState = "running"
	ExecutionParked    ExecutionState = "parked"
	ExecutionCompleted ExecutionState = "completed"
	ExecutionFailed    ExecutionState = "failed"
	ExecutionWaiting   ExecutionState = "waiting"
	ExecutionHandoff   ExecutionState = "handoff"
	ExecutionCancelled ExecutionState = "cancelled"
)

func (s ExecutionState) Terminal() bool {
	return s == ExecutionCompleted || s == ExecutionFailed || s == ExecutionWaiting || s == ExecutionHandoff || s == ExecutionCancelled
}
func ExecutionTransition(from, to ExecutionState) bool {
	switch from {
	case ExecutionPending:
		return to == ExecutionRunning || to == ExecutionCancelled
	case ExecutionRunning:
		return to == ExecutionParked || to.Terminal()
	case ExecutionParked:
		return to == ExecutionRunning || to == ExecutionCancelled || to == ExecutionFailed
	}
	return false
}

type OutcomeKind string

const (
	OutcomeCompleted OutcomeKind = "completed"
	OutcomeFailed    OutcomeKind = "failed"
	OutcomeWaiting   OutcomeKind = "waiting"
	OutcomeHandoff   OutcomeKind = "handoff"
)

type Outcome struct {
	Kind    OutcomeKind
	Summary string
	Data    Payload
}
type Lease struct {
	Owner     string
	Epoch     uint64
	ExpiresAt time.Time
}
type LeaseRef struct {
	ExecutionID ID
	Owner       string
	Epoch       uint64
}
type Execution struct {
	// Artifacts are the ones the attempt's outcome published: its latest
	// turn's. EarlierArtifacts are those its earlier turns published, which
	// a later turn's result replaced; they belong to the attempt as much as
	// the latest do, and are kept, backed up and released with them.
	Artifacts             []ArtifactRef
	EarlierArtifacts      []ArtifactRef `json:",omitempty"`
	StartedAt, FinishedAt *time.Time
	ID, WorkID            ID
	ExecutorBinding       string
	// Executor is the executor the attempt's binding named when it was
	// registered. Attempts registered before it was recorded have it set
	// once, from their own state (storage.Tx.SetExecutionExecutor).
	Executor  string `json:",omitempty"`
	Attempt   uint32
	State     ExecutionState
	TriggerID ID
	Lease     Lease
	Outcome   *Outcome
	// Erased says the words of the Outcome were erased
	// (storage.Tx.EraseExecution).
	Erased               *Erasure `json:",omitempty"`
	TraceID              string
	Revision             Revision
	CreatedAt, UpdatedAt time.Time
}

// AllArtifacts is every artifact the attempt published: its earlier turns',
// oldest first, then its outcome's.
func (x Execution) AllArtifacts() []ArtifactRef {
	if len(x.EarlierArtifacts) == 0 {
		return x.Artifacts
	}
	out := make([]ArtifactRef, 0, len(x.EarlierArtifacts)+len(x.Artifacts))
	return append(append(out, x.EarlierArtifacts...), x.Artifacts...)
}

// ArtifactRef points to separately published immutable content; it is not a primitive.
type ArtifactRef struct {
	ID        string
	Size      int64
	MediaType string
	// SHA256 is the content's digest, 64 lower-case hex characters, so any
	// backend, bundle or reader can verify the bytes without the backend's
	// own metadata. Every ref Commit returns carries it, and the host fills
	// it in on an executor result's refs that lack it (an extension built
	// on an SDK that predates digests drops it), so a recorded ref lacks it
	// only if it was recorded before record format 7. A store must still
	// open a ref without one, verifying it by what it stored itself: such
	// refs stay in history, and an extension may hand one back.
	SHA256 string `json:",omitempty"`
}
type Timer struct {
	ID                   ID
	FireAt               time.Time
	Event                Event
	Revision             Revision
	CreatedAt, UpdatedAt time.Time
}

// EventMatch contains no domain condition language. Keys must belong to Work.
type EventMatch struct {
	Keys  []CorrelationKey
	Types []string
}
type WaitState string

const (
	WaitActive    WaitState = "active"
	WaitWoken     WaitState = "woken"
	WaitCancelled WaitState = "cancelled"
)

// TypeWaitTimeout is the type of the Event a Wait's timeout is. A Wait for a
// time alone names it as its one type, so nothing else ends it.
const TypeWaitTimeout = "core.wait.timeout"

type Wait struct {
	State                   WaitState
	ID, WorkID, ExecutionID ID
	Match                   EventMatch
	TimeoutTimerID          ID
	AfterSequence           uint64
	WakeEventID             ID
	// Description is what the Wait is for, in the waiting operation's words
	// ("the checks on change 137"). Core stores it and never reads it.
	Description string `json:",omitempty"`
	// Owner is the extension whose operation declared the Wait (a
	// translated wait); "" for a builtin wait. Only the owner may set
	// Progress, and only while the Wait is active.
	Owner string `json:",omitempty"`
	// Progress is the owner's latest one-line note on how the wait is going
	// ("3 of 7 checks finished"). Core stores it and never reads it; it
	// freezes once the Wait is woken or cancelled.
	Progress string `json:",omitempty"`
	// Erased says the Description and Progress were erased
	// (storage.Tx.EraseWait).
	Erased               *Erasure `json:",omitempty"`
	Revision             Revision
	CreatedAt, UpdatedAt time.Time
}
type Capabilities struct {
	Interrupt, Inject, Resume bool
	Toolbelt                  string
	Workspace                 bool
	// Sandbox: the executor wraps its launch in a binding's process
	// sandbox (B09). Only a binding with a sandbox requires it.
	Sandbox bool `json:",omitempty"`
	// Container: the executor launches in a binding's container, through
	// its ContainerBroker. Only a binding with a container requires it.
	Container bool `json:",omitempty"`
	// NoProcess: the executor runs no process the agent controls. Its
	// turns run in its own package and reach the world only through the
	// toolbelt (a chat completions loop, a hold), so a scope whose
	// authorization requires isolation accepts it without a sandbox or
	// container. Only the executor declares it; a binding never requires it.
	NoProcess bool `json:",omitempty"`
	// OnDemand: the executor can start a run whose resource isn't made yet
	// (extension.Resource.Unmade), and carries its session into the resource
	// once the run has asked for it. Config check asks it of the executor for
	// a binding whose resource is made on demand. A binding never requires it
	// and nothing reads it of an attempt, so no record stores it.
	OnDemand bool `json:"-"`
}
type Binding struct {
	Name, Executor string
	Requires       Capabilities
	// TimeoutSeconds, when positive, replaces the runtime's default execution
	// deadline for attempts of this binding. Zero inherits the default.
	TimeoutSeconds int `json:",omitempty"`
	Config         Payload
	// PassEnv names variables of the host's environment the operator lets
	// the binding's runs see (a proxy, say). The host checks
	// them with the configuration and passes their values as
	// extension.ExecutionContext.HostEnv; an executor never chooses them.
	PassEnv []string `json:",omitempty"`
	// Grants are what the binding offers a Work beyond its own operations
	// and config, by name; a Work opts into some when it is created
	// (Work.Grants). The config file is still the ceiling.
	Grants []BindingGrant `json:",omitempty"`
}

// BindingGrant is one grant a binding offers: more toolbelt operations, and
// executor config whose top-level fields replace the binding's own.
type BindingGrant struct {
	Name, Label string
	Operations  []string        `json:",omitempty"`
	Config      json.RawMessage `json:",omitempty"`
}

// Granted is the binding as a Work that opted into names runs it: each
// grant it offers under one of those names, in the binding's order, has its
// config's top-level fields replace the binding config's own. It returns the
// names it applied; a name the binding does not offer is ignored.
func (b Binding) Granted(names []string) (Binding, []string) {
	var applied []string
	if len(names) == 0 || len(b.Grants) == 0 {
		return b, nil
	}
	cfg := map[string]json.RawMessage{}
	if len(b.Config.Data) > 0 && json.Unmarshal(b.Config.Data, &cfg) != nil {
		return b, nil
	}
	for _, g := range b.Grants {
		if !slices.Contains(names, g.Name) {
			continue
		}
		over := map[string]json.RawMessage{}
		if len(g.Config) > 0 && json.Unmarshal(g.Config, &over) != nil {
			continue
		}
		for k, v := range over {
			cfg[k] = v
		}
		applied = append(applied, g.Name)
	}
	if len(applied) == 0 {
		return b, nil
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return b, nil
	}
	b.Config.Data = data
	return b, applied
}

type Route struct {
	Name, Handler, Binding, ActivePolicy string
	Config                               Payload
}
type Scope struct {
	ID                   ID
	Name                 string
	ParentID             ID
	Bindings             []Binding
	Routes               []Route
	Config               Payload
	SecretRefs           map[string]string
	Revision             Revision
	CreatedAt, UpdatedAt time.Time
}

// ReservedEnv reports a variable name no binding's pass_env may pass from
// the host: the toolbelt protocol's (OS_*) and the daemon's own settings
// (OPEN_CONDUIT_*).
func ReservedEnv(name string) bool {
	upper := strings.ToUpper(name)
	return strings.HasPrefix(upper, "OS_") || strings.HasPrefix(upper, "OPEN_CONDUIT_")
}
