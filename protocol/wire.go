package protocol

import (
	"encoding/json"
	"math"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// Wire types are the snake_case JSON shapes of protocol version 1 (07-02).
// Field names mirror the management API's wire shapes (package client) where
// those exist; revisions, sequences and epochs are JSON numbers here, since
// both sides are programs rather than browsers. Payload data is raw JSON and
// byte fields (delivery bodies, KV values, artifact chunks) are base64. The
// To/From helpers convert losslessly to the public Go contracts, so an
// adapter on either side carries exactly what an in-process call carries.

type Payload struct {
	Schema string          `json:"schema,omitempty"`
	Data   json.RawMessage `json:"data,omitempty"`
}

func FromPayload(p domain.Payload) Payload { return Payload{Schema: p.Schema, Data: p.Data} }
func (p Payload) Domain() domain.Payload   { return domain.Payload{Schema: p.Schema, Data: p.Data} }

type Key struct {
	Source     string `json:"source"`
	ExternalID string `json:"external_id"`
}

func fromKey(k domain.CorrelationKey) Key { return Key{Source: k.Source, ExternalID: k.ExternalID} }

// FromKey is a correlation key on the wire.
func FromKey(k domain.CorrelationKey) Key { return fromKey(k) }

// Domain is the wire key as a correlation key.
func (k Key) Domain() domain.CorrelationKey { return k.domain() }
func (k Key) domain() domain.CorrelationKey {
	return domain.CorrelationKey{Source: k.Source, ExternalID: k.ExternalID}
}

// optionalKey is fromKey, nil for no key.
func optionalKey(k domain.CorrelationKey) *Key {
	if k == (domain.CorrelationKey{}) {
		return nil
	}
	out := fromKey(k)
	return &out
}
func fromKeys(ks []domain.CorrelationKey) []Key {
	if ks == nil {
		return nil
	}
	out := make([]Key, len(ks))
	for i, k := range ks {
		out[i] = fromKey(k)
	}
	return out
}
func toKeys(ks []Key) []domain.CorrelationKey {
	if ks == nil {
		return nil
	}
	out := make([]domain.CorrelationKey, len(ks))
	for i, k := range ks {
		out[i] = k.domain()
	}
	return out
}

type Event struct {
	ID             string    `json:"id,omitempty"`
	Type           string    `json:"type"`
	Source         string    `json:"source,omitempty"`
	DeliveryID     string    `json:"delivery_id,omitempty"`
	OccurredAt     time.Time `json:"occurred_at"`
	ReceivedAt     time.Time `json:"received_at"`
	CorrelationKey *Key      `json:"correlation_key,omitempty"`
	CausationID    string    `json:"causation_id,omitempty"`
	WorkID         string    `json:"work_id,omitempty"`
	ExecutionID    string    `json:"execution_id,omitempty"`
	Data           Payload   `json:"data"`
	// Actor is who caused the Event, as kind:id, when the host knows. The
	// host sets it; an Event an extension submits never carries one.
	Actor string `json:"actor,omitempty"`
	// Via is the client the Actor acted through, as kind:id, when a
	// client credential acted for the Actor (a person signed in to it).
	// The host sets it, as it sets Actor.
	Via string `json:"via,omitempty"`
	// TraceParent is the W3C traceparent of the request the Event came
	// with: an ingress may keep a delivery's, so the run links to the
	// sender's trace. The host drops one that isn't valid.
	TraceParent string `json:"trace_parent,omitempty"`
	// Revises says the Event observes an item the host accepted another
	// version of before under the same correlation key; without it, this is
	// the first the host heard of the item there. The host sets it, as it
	// sets Actor.
	Revises bool `json:"revises,omitempty"`
	// RouteOnly says that only a route may make the Event a Work's input: one
	// that no route takes stays in its Work's history and ends no Wait. The
	// source sets it on what its Work shouldn't hear unless a route says so,
	// such as words by someone its config doesn't let in. The host keeps the
	// one the Event was first accepted with.
	RouteOnly bool `json:"route_only,omitempty"`
}

func FromEvent(e domain.Event) Event {
	out := Event{ID: string(e.ID), Type: e.Type, Source: e.Source, DeliveryID: e.DeliveryID, OccurredAt: e.OccurredAt, ReceivedAt: e.ReceivedAt, CausationID: string(e.CausationID), WorkID: string(e.WorkID), ExecutionID: string(e.ExecutionID), Data: FromPayload(e.Data), Actor: e.Actor, Via: e.Via, TraceParent: e.TraceParent, Revises: e.Revises, RouteOnly: e.RouteOnly}
	if e.CorrelationKey != nil {
		k := fromKey(*e.CorrelationKey)
		out.CorrelationKey = &k
	}
	return out
}
func (e Event) Domain() domain.Event {
	out := domain.Event{ID: domain.ID(e.ID), Type: e.Type, Source: e.Source, DeliveryID: e.DeliveryID, OccurredAt: e.OccurredAt, ReceivedAt: e.ReceivedAt, CausationID: domain.ID(e.CausationID), WorkID: domain.ID(e.WorkID), ExecutionID: domain.ID(e.ExecutionID), Data: e.Data.Domain(), Actor: e.Actor, Via: e.Via, TraceParent: e.TraceParent, Revises: e.Revises, RouteOnly: e.RouteOnly}
	if e.CorrelationKey != nil {
		k := e.CorrelationKey.domain()
		out.CorrelationKey = &k
	}
	return out
}
func FromEvents(es []domain.Event) []Event {
	if es == nil {
		return nil
	}
	out := make([]Event, len(es))
	for i, e := range es {
		out[i] = FromEvent(e)
	}
	return out
}
func ToEvents(es []Event) []domain.Event {
	if es == nil {
		return nil
	}
	out := make([]domain.Event, len(es))
	for i, e := range es {
		out[i] = e.Domain()
	}
	return out
}

type AcceptedEvent struct {
	Event        Event  `json:"event"`
	Sequence     uint64 `json:"sequence"`
	Routed       bool   `json:"routed"`
	RoutedWorkID string `json:"routed_work_id,omitempty"`
	Disposition  string `json:"disposition,omitempty"`
	// ScopeID is the scope the Event was accepted into
	// (domain.AcceptedEvent.ScopeID). The host always sets it on the events
	// state.event, state.events and state.work_events return.
	ScopeID string `json:"scope_id,omitempty"`
	// Retired marks a tombstone (domain.AcceptedEvent.Retired): the Event's
	// payload has left the live log, so an empty Data says nothing about
	// what it carried.
	Retired bool `json:"retired,omitempty"`
	// Erased says who erased what the Event carried, and when
	// (domain.AcceptedEvent.Erased).
	Erased *Erasure `json:"erased,omitempty"`
}

// Erasure marks a record whose words an operator erased (domain.Erasure).
type Erasure struct {
	By string    `json:"by"`
	At time.Time `json:"at"`
}

func fromErasure(e *domain.Erasure) *Erasure {
	if e == nil {
		return nil
	}
	return &Erasure{By: e.By, At: e.At}
}
func (e *Erasure) domain() *domain.Erasure {
	if e == nil {
		return nil
	}
	return &domain.Erasure{By: e.By, At: e.At}
}

func FromAccepted(a domain.AcceptedEvent) AcceptedEvent {
	return AcceptedEvent{Event: FromEvent(a.Event), Sequence: a.Sequence, Routed: a.Routed, RoutedWorkID: string(a.RoutedWorkID), Disposition: a.Disposition, ScopeID: string(a.ScopeID), Retired: a.Retired, Erased: fromErasure(a.Erased)}
}
func (a AcceptedEvent) Domain() domain.AcceptedEvent {
	return domain.AcceptedEvent{Event: a.Event.Domain(), Sequence: a.Sequence, Routed: a.Routed, RoutedWorkID: domain.ID(a.RoutedWorkID), Disposition: a.Disposition, ScopeID: domain.ID(a.ScopeID), Retired: a.Retired, Erased: a.Erased.domain()}
}
func FromAcceptedList(as []domain.AcceptedEvent) []AcceptedEvent {
	out := make([]AcceptedEvent, len(as))
	for i, a := range as {
		out[i] = FromAccepted(a)
	}
	return out
}

type Work struct {
	ID              string   `json:"id"`
	Kind            string   `json:"kind"`
	ScopeID         string   `json:"scope_id"`
	State           string   `json:"state"`
	CorrelationKeys []Key    `json:"correlation_keys"`
	Context         Payload  `json:"context"`
	ParentID        string   `json:"parent_id,omitempty"`
	Display         *Display `json:"display,omitempty"`
	Grants          []string `json:"grants,omitempty"`
	// Route is the route that created the Work (domain.Work.Route).
	Route string `json:"route,omitempty"`
	// RequestedBy is the person who asked for the Work, as kind:id
	// (domain.Work.RequestedBy).
	RequestedBy string `json:"requested_by,omitempty"`
	// LatestExecutor is the executor of the Work's latest attempt
	// (domain.Work.LatestExecutor), when recorded.
	LatestExecutor string `json:"latest_executor,omitempty"`
	// Erased says who erased the Work's words, and when
	// (domain.Work.Erased).
	Erased    *Erasure  `json:"erased,omitempty"`
	Revision  uint64    `json:"revision"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Display is what a Work is, in its source's words (domain.WorkDisplay,
// extension.ValidateDisplay).
type Display struct {
	Title     string        `json:"title,omitempty"`
	Ref       string        `json:"ref,omitempty"`
	Requester string        `json:"requester,omitempty"`
	Links     []DisplayLink `json:"links,omitempty"`
}
type DisplayLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

func FromDisplay(d *domain.WorkDisplay) *Display {
	if d == nil {
		return nil
	}
	out := &Display{Title: d.Title, Ref: d.Ref, Requester: d.Requester}
	for _, l := range d.Links {
		out.Links = append(out.Links, DisplayLink{Label: l.Label, URL: l.URL})
	}
	return out
}
func (d *Display) Domain() *domain.WorkDisplay {
	if d == nil {
		return nil
	}
	out := &domain.WorkDisplay{Title: d.Title, Ref: d.Ref, Requester: d.Requester}
	for _, l := range d.Links {
		out.Links = append(out.Links, domain.Link{Label: l.Label, URL: l.URL})
	}
	return out
}

func FromWork(w domain.Work) Work {
	return Work{ID: string(w.ID), Kind: w.Kind, ScopeID: string(w.ScopeID), State: string(w.State), CorrelationKeys: fromKeys(w.CorrelationKeys), Context: FromPayload(w.Context), ParentID: string(w.ParentID), Display: FromDisplay(w.Display), Grants: w.Grants, Route: w.Route, RequestedBy: w.RequestedBy, LatestExecutor: w.LatestExecutor, Erased: fromErasure(w.Erased), Revision: uint64(w.Revision), CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt}
}
func (w Work) Domain() domain.Work {
	return domain.Work{ID: domain.ID(w.ID), Kind: w.Kind, ScopeID: domain.ID(w.ScopeID), State: domain.WorkState(w.State), CorrelationKeys: toKeys(w.CorrelationKeys), Context: w.Context.Domain(), ParentID: domain.ID(w.ParentID), Display: w.Display.Domain(), Grants: w.Grants, Route: w.Route, RequestedBy: w.RequestedBy, LatestExecutor: w.LatestExecutor, Erased: w.Erased.domain(), Revision: domain.Revision(w.Revision), CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt}
}

type Lease struct {
	Owner     string    `json:"owner"`
	Epoch     uint64    `json:"epoch"`
	ExpiresAt time.Time `json:"expires_at"`
}
type LeaseRef struct {
	ExecutionID string `json:"execution_id"`
	Owner       string `json:"owner"`
	Epoch       uint64 `json:"epoch"`
}

func FromLeaseRef(l domain.LeaseRef) LeaseRef {
	return LeaseRef{ExecutionID: string(l.ExecutionID), Owner: l.Owner, Epoch: l.Epoch}
}
func (l LeaseRef) Domain() domain.LeaseRef {
	return domain.LeaseRef{ExecutionID: domain.ID(l.ExecutionID), Owner: l.Owner, Epoch: l.Epoch}
}

type Outcome struct {
	Kind    string  `json:"kind"`
	Summary string  `json:"summary,omitempty"`
	Data    Payload `json:"data"`
}

func FromOutcome(o domain.Outcome) Outcome {
	return Outcome{Kind: string(o.Kind), Summary: o.Summary, Data: FromPayload(o.Data)}
}
func (o Outcome) Domain() domain.Outcome {
	return domain.Outcome{Kind: domain.OutcomeKind(o.Kind), Summary: o.Summary, Data: o.Data.Domain()}
}

type ArtifactRef struct {
	ID        string `json:"id"`
	Size      int64  `json:"size"`
	MediaType string `json:"media_type,omitempty"`
	// SHA256 is the content's digest (domain.ArtifactRef.SHA256). An
	// extension returns the ref artifact.commit gave it unchanged.
	SHA256 string `json:"sha256,omitempty"`
}

// FromArtifact is r on the wire.
func FromArtifact(r domain.ArtifactRef) ArtifactRef {
	return ArtifactRef{ID: r.ID, Size: r.Size, MediaType: r.MediaType, SHA256: r.SHA256}
}

// Domain is r as the domain records it.
func (r ArtifactRef) Domain() domain.ArtifactRef {
	return domain.ArtifactRef{ID: r.ID, Size: r.Size, MediaType: r.MediaType, SHA256: r.SHA256}
}

func fromArtifacts(rs []domain.ArtifactRef) []ArtifactRef {
	if rs == nil {
		return nil
	}
	out := make([]ArtifactRef, len(rs))
	for i, r := range rs {
		out[i] = FromArtifact(r)
	}
	return out
}
func toArtifacts(rs []ArtifactRef) []domain.ArtifactRef {
	if rs == nil {
		return nil
	}
	out := make([]domain.ArtifactRef, len(rs))
	for i, r := range rs {
		out[i] = r.Domain()
	}
	return out
}

type Execution struct {
	ID              string `json:"id"`
	WorkID          string `json:"work_id"`
	ExecutorBinding string `json:"executor_binding"`
	// Executor is the executor the attempt's binding named
	// (domain.Execution.Executor), when recorded.
	Executor  string        `json:"executor,omitempty"`
	Attempt   uint32        `json:"attempt"`
	State     string        `json:"state"`
	TriggerID string        `json:"trigger_id"`
	Lease     Lease         `json:"lease"`
	Outcome   *Outcome      `json:"outcome,omitempty"`
	Artifacts []ArtifactRef `json:"artifacts,omitempty"`
	// EarlierArtifacts are those the attempt's earlier turns published
	// (domain.Execution.EarlierArtifacts).
	EarlierArtifacts []ArtifactRef `json:"earlier_artifacts,omitempty"`
	TraceID          string        `json:"trace_id,omitempty"`
	StartedAt        *time.Time    `json:"started_at,omitempty"`
	FinishedAt       *time.Time    `json:"finished_at,omitempty"`
	Erased           *Erasure      `json:"erased,omitempty"`
	Revision         uint64        `json:"revision"`
	CreatedAt        time.Time     `json:"created_at"`
	UpdatedAt        time.Time     `json:"updated_at"`
}

func FromExecution(x domain.Execution) Execution {
	out := Execution{ID: string(x.ID), WorkID: string(x.WorkID), ExecutorBinding: x.ExecutorBinding, Executor: x.Executor, Attempt: x.Attempt, State: string(x.State), TriggerID: string(x.TriggerID), Lease: Lease{Owner: x.Lease.Owner, Epoch: x.Lease.Epoch, ExpiresAt: x.Lease.ExpiresAt}, Artifacts: fromArtifacts(x.Artifacts), EarlierArtifacts: fromArtifacts(x.EarlierArtifacts), TraceID: x.TraceID, StartedAt: x.StartedAt, FinishedAt: x.FinishedAt, Erased: fromErasure(x.Erased), Revision: uint64(x.Revision), CreatedAt: x.CreatedAt, UpdatedAt: x.UpdatedAt}
	if x.Outcome != nil {
		o := FromOutcome(*x.Outcome)
		out.Outcome = &o
	}
	return out
}
func (x Execution) Domain() domain.Execution {
	out := domain.Execution{ID: domain.ID(x.ID), WorkID: domain.ID(x.WorkID), ExecutorBinding: x.ExecutorBinding, Executor: x.Executor, Attempt: x.Attempt, State: domain.ExecutionState(x.State), TriggerID: domain.ID(x.TriggerID), Lease: domain.Lease{Owner: x.Lease.Owner, Epoch: x.Lease.Epoch, ExpiresAt: x.Lease.ExpiresAt}, Artifacts: toArtifacts(x.Artifacts), EarlierArtifacts: toArtifacts(x.EarlierArtifacts), TraceID: x.TraceID, StartedAt: x.StartedAt, FinishedAt: x.FinishedAt, Erased: x.Erased.domain(), Revision: domain.Revision(x.Revision), CreatedAt: x.CreatedAt, UpdatedAt: x.UpdatedAt}
	if x.Outcome != nil {
		o := x.Outcome.Domain()
		out.Outcome = &o
	}
	return out
}

// PendingInput is one Event for a Work that no attempt of it has read yet,
// as state.pending returns it: queued for it (Binding is the binding the
// route queued it for), or accepted and not yet routed but bound for it
// (Unrouted), after the queued input.
type PendingInput struct {
	EventID  string `json:"event_id"`
	Sequence uint64 `json:"sequence"`
	Type     string `json:"type"`
	Binding  string `json:"binding,omitempty"`
	Unrouted bool   `json:"unrouted,omitempty"`
}

// RetryStatus is what the runtime will do about a Work's latest failed
// attempt, as state.retry returns it (null when its latest attempt didn't
// fail). While Blocked, no attempt starts until EligibleAt, or without one
// until something renews the Work. Exhausted: its automatic retries are
// spent, or trying again can't help.
type RetryStatus struct {
	ExecutionID string     `json:"execution_id"`
	Failures    int        `json:"failures"`
	Blocked     bool       `json:"blocked,omitempty"`
	Exhausted   bool       `json:"exhausted,omitempty"`
	EligibleAt  *time.Time `json:"eligible_at,omitempty"`
}

// HoldStatus is what keeps a Work from starting, as state.hold returns it
// (null for Work nothing holds). Kind is what placed the hold: usage_limit for
// Work whose account is at its usage limit, outage for Work that a service it
// can't run without didn't answer, secret for Work whose binding needs a secret
// that isn't stored yet, budget, gate, admission or capacity, or "" for a
// person's. With Until, the Work is tried by itself then (for an outage,
// it or other Work held for it, and past while one is trying); without,
// something else has to end the hold. ResetsAt is, for a usage
// limit, the reset the provider gave, and for capacity when the cause ends, if
// who refused the launch said.
//
// ReasonCode is, for capacity, that refusal's own word for why, and Detail its
// text, which is fit to show to the person who asked (Reason is for an
// operator). A refusal that named no code has neither. An outage's are
// provider_unavailable and which service isn't answering, and a secret's are
// secret_unavailable and which one isn't stored, by its name in the config. A
// budget's are person_budget and that limit, as "50 usd per month", when it is
// the one of the person who asked for the Work (Work.RequestedBy), whose count
// starts again at ResetsAt; any other budget's hold has neither.
type HoldStatus struct {
	Kind       string     `json:"kind,omitempty"`
	Reason     string     `json:"reason,omitempty"`
	At         time.Time  `json:"at"`
	Until      *time.Time `json:"until,omitempty"`
	ResetsAt   *time.Time `json:"resets_at,omitempty"`
	ReasonCode string     `json:"reason_code,omitempty"`
	Detail     string     `json:"detail,omitempty"`
}

// StartDelay is why ready Work that nothing holds hasn't started, as
// state.start_delay returns it (null when nothing is known to keep it back).
// Code is the host's own code for what kept its last start back, such as
// capacity_scope, finish_first or scope_inactive. Queued Work only waits its
// turn and starts by itself once there is room; otherwise something else has to
// change first.
type StartDelay struct {
	Code   string `json:"code"`
	Queued bool   `json:"queued,omitempty"`
}

// Wait is a Work's Wait, as state.waits returns it.
type Wait struct {
	ID             string    `json:"id"`
	WorkID         string    `json:"work_id"`
	ExecutionID    string    `json:"execution_id,omitempty"`
	State          string    `json:"state"`
	Keys           []Key     `json:"keys,omitempty"`
	Types          []string  `json:"types,omitempty"`
	TimeoutTimerID string    `json:"timeout_timer_id,omitempty"`
	AfterSequence  uint64    `json:"after_sequence,omitempty"`
	WakeEventID    string    `json:"wake_event_id,omitempty"`
	Description    string    `json:"description,omitempty"`
	Owner          string    `json:"owner,omitempty"`
	Progress       string    `json:"progress,omitempty"`
	Erased         *Erasure  `json:"erased,omitempty"`
	Revision       uint64    `json:"revision"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

func FromWait(w domain.Wait) Wait {
	return Wait{ID: string(w.ID), WorkID: string(w.WorkID), ExecutionID: string(w.ExecutionID), State: string(w.State), Keys: fromKeys(w.Match.Keys), Types: w.Match.Types,
		TimeoutTimerID: string(w.TimeoutTimerID), AfterSequence: w.AfterSequence, WakeEventID: string(w.WakeEventID), Description: w.Description, Owner: w.Owner, Progress: w.Progress, Erased: fromErasure(w.Erased),
		Revision: uint64(w.Revision), CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt}
}

func (w Wait) Domain() domain.Wait {
	return domain.Wait{ID: domain.ID(w.ID), WorkID: domain.ID(w.WorkID), ExecutionID: domain.ID(w.ExecutionID), State: domain.WaitState(w.State), Match: domain.EventMatch{Keys: toKeys(w.Keys), Types: w.Types},
		TimeoutTimerID: domain.ID(w.TimeoutTimerID), AfterSequence: w.AfterSequence, WakeEventID: domain.ID(w.WakeEventID), Description: w.Description, Owner: w.Owner, Progress: w.Progress, Erased: w.Erased.domain(),
		Revision: domain.Revision(w.Revision), CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt}
}

// Domain returns the bind-time capability labels (Capabilities is the
// manifest's executor capability declaration, which is also its wire shape).
// FromCapabilities is c on the wire.
func FromCapabilities(c domain.Capabilities) Capabilities {
	return Capabilities{Interrupt: c.Interrupt, Inject: c.Inject, Resume: c.Resume, Workspace: c.Workspace, Toolbelt: c.Toolbelt, Sandbox: c.Sandbox, Container: c.Container, NoProcess: c.NoProcess, OnDemand: c.OnDemand}
}

func (c Capabilities) Domain() domain.Capabilities {
	return domain.Capabilities{Interrupt: c.Interrupt, Inject: c.Inject, Resume: c.Resume, Workspace: c.Workspace, Toolbelt: c.Toolbelt, Sandbox: c.Sandbox, Container: c.Container, NoProcess: c.NoProcess, OnDemand: c.OnDemand}
}

type Binding struct {
	Name           string         `json:"name"`
	Executor       string         `json:"executor"`
	Requires       Capabilities   `json:"requires"`
	TimeoutSeconds int            `json:"timeout_seconds,omitempty"`
	Config         Payload        `json:"config"`
	PassEnv        []string       `json:"pass_env,omitempty"`
	Grants         []BindingGrant `json:"grants,omitempty"`
}
type Route struct {
	Name         string  `json:"name"`
	Handler      string  `json:"handler"`
	Binding      string  `json:"binding"`
	ActivePolicy string  `json:"active_policy,omitempty"`
	Config       Payload `json:"config"`
}

func FromRoute(r domain.Route) Route {
	return Route{Name: r.Name, Handler: r.Handler, Binding: r.Binding, ActivePolicy: r.ActivePolicy, Config: FromPayload(r.Config)}
}
func (r Route) Domain() domain.Route {
	return domain.Route{Name: r.Name, Handler: r.Handler, Binding: r.Binding, ActivePolicy: r.ActivePolicy, Config: r.Config.Domain()}
}

// Scope is a scope as an extension sees it: never its secret references.
type Scope struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	ParentID  string    `json:"parent_id,omitempty"`
	Bindings  []Binding `json:"bindings,omitempty"`
	Routes    []Route   `json:"routes,omitempty"`
	Config    Payload   `json:"config"`
	Revision  uint64    `json:"revision"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// FromScope drops SecretRefs: reference text never reaches an extension
// process through a state read (B05).
func FromScope(s domain.Scope) Scope {
	out := Scope{ID: string(s.ID), Name: s.Name, ParentID: string(s.ParentID), Config: FromPayload(s.Config), Revision: uint64(s.Revision), CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt}
	for _, b := range s.Bindings {
		out.Bindings = append(out.Bindings, Binding{Name: b.Name, Executor: b.Executor, Requires: FromCapabilities(b.Requires), TimeoutSeconds: b.TimeoutSeconds, Config: FromPayload(b.Config), PassEnv: b.PassEnv, Grants: fromGrants(b.Grants)})
	}
	for _, r := range s.Routes {
		out.Routes = append(out.Routes, FromRoute(r))
	}
	return out
}
func (s Scope) Domain() domain.Scope {
	out := domain.Scope{ID: domain.ID(s.ID), Name: s.Name, ParentID: domain.ID(s.ParentID), Config: s.Config.Domain(), Revision: domain.Revision(s.Revision), CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt}
	for _, b := range s.Bindings {
		out.Bindings = append(out.Bindings, domain.Binding{Name: b.Name, Executor: b.Executor, Requires: b.Requires.Domain(), TimeoutSeconds: b.TimeoutSeconds, Config: b.Config.Domain(), PassEnv: b.PassEnv, Grants: toGrants(b.Grants)})
	}
	for _, r := range s.Routes {
		out.Routes = append(out.Routes, r.Domain())
	}
	return out
}

type Timer struct {
	ID        string    `json:"id"`
	FireAt    time.Time `json:"fire_at"`
	Event     Event     `json:"event"`
	Revision  uint64    `json:"revision"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func FromTimer(t domain.Timer) Timer {
	return Timer{ID: string(t.ID), FireAt: t.FireAt, Event: FromEvent(t.Event), Revision: uint64(t.Revision), CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt}
}
func (t Timer) Domain() domain.Timer {
	return domain.Timer{ID: domain.ID(t.ID), FireAt: t.FireAt, Event: t.Event.Domain(), Revision: domain.Revision(t.Revision), CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt}
}

// Ingress.

type Source struct {
	Namespace string `json:"namespace"`
	ScopeID   string `json:"scope_id"`
}

func FromSource(s extension.Source) Source {
	return Source{Namespace: s.Namespace, ScopeID: string(s.ScopeID)}
}
func (s Source) Extension() extension.Source {
	return extension.Source{Namespace: s.Namespace, ScopeID: domain.ID(s.ScopeID)}
}

type Delivery struct {
	ID          string    `json:"id"`
	ReceivedAt  time.Time `json:"received_at"`
	ContentType string    `json:"content_type,omitempty"`
	Body        []byte    `json:"body,omitempty"`
}

func FromDelivery(d extension.Delivery) Delivery {
	return Delivery{ID: d.ID, ReceivedAt: d.ReceivedAt, ContentType: d.ContentType, Body: d.Body}
}
func (d Delivery) Extension() extension.Delivery {
	return extension.Delivery{ID: d.ID, ReceivedAt: d.ReceivedAt, ContentType: d.ContentType, Body: d.Body}
}

type EventFamily struct {
	Type        string `json:"type"`
	ReDerivable bool   `json:"re_derivable"`
	Loss        string `json:"loss,omitempty"`
}
type Observation struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Event   Event  `json:"event"`
}

func fromObservations(os []extension.Observation) []Observation {
	if os == nil {
		return nil
	}
	out := make([]Observation, len(os))
	for i, o := range os {
		out[i] = Observation{ID: o.ID, Version: o.Version, Event: FromEvent(o.Event)}
	}
	return out
}
func toObservations(os []Observation) []extension.Observation {
	if os == nil {
		return nil
	}
	out := make([]extension.Observation, len(os))
	for i, o := range os {
		out[i] = extension.Observation{ID: o.ID, Version: o.Version, Event: o.Event.Domain()}
	}
	return out
}

type PushResult struct {
	Observations []Observation `json:"observations,omitempty"`
	Events       []Event       `json:"events,omitempty"`
}

func FromPushResult(r extension.PushResult) PushResult {
	return PushResult{Observations: fromObservations(r.Observations), Events: FromEvents(r.Events)}
}
func (r PushResult) Extension() extension.PushResult {
	return extension.PushResult{Observations: toObservations(r.Observations), Events: ToEvents(r.Events)}
}

type Scan struct {
	Source     Source `json:"source"`
	ScanID     string `json:"scan_id,omitempty"`
	Cursor     string `json:"cursor,omitempty"`
	Checkpoint string `json:"checkpoint,omitempty"`
}

func FromScan(s extension.Scan) Scan {
	return Scan{Source: FromSource(s.Source), ScanID: s.ScanID, Cursor: s.Cursor, Checkpoint: s.Checkpoint}
}
func (s Scan) Extension() extension.Scan {
	return extension.Scan{Source: s.Source.Extension(), ScanID: s.ScanID, Cursor: s.Cursor, Checkpoint: s.Checkpoint}
}

type Snapshot struct {
	ScanID       string        `json:"scan_id"`
	Observations []Observation `json:"observations,omitempty"`
	NextCursor   string        `json:"next_cursor,omitempty"`
	Complete     bool          `json:"complete"`
	Checkpoint   string        `json:"checkpoint,omitempty"`
	// NotBefore defers this same page until then (extension.Snapshot).
	NotBefore *time.Time `json:"not_before,omitempty"`
	// Unread are the items this page could not read (extension.Snapshot).
	Unread []UnreadItem `json:"unread,omitempty"`
}

// UnreadItem is an item a reconcile page could not read, and why.
type UnreadItem struct {
	ID      string `json:"id"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

func FromSnapshot(s extension.Snapshot) Snapshot {
	out := Snapshot{ScanID: s.ScanID, Observations: fromObservations(s.Observations), NextCursor: s.NextCursor, Complete: s.Complete, Checkpoint: s.Checkpoint}
	if !s.NotBefore.IsZero() {
		at := s.NotBefore.UTC()
		out.NotBefore = &at
	}
	for _, u := range s.Unread {
		out.Unread = append(out.Unread, UnreadItem(u))
	}
	return out
}
func (s Snapshot) Extension() extension.Snapshot {
	out := extension.Snapshot{ScanID: s.ScanID, Observations: toObservations(s.Observations), NextCursor: s.NextCursor, Complete: s.Complete, Checkpoint: s.Checkpoint}
	if s.NotBefore != nil {
		out.NotBefore = *s.NotBefore
	}
	for _, u := range s.Unread {
		out.Unread = append(out.Unread, extension.UnreadItem(u))
	}
	return out
}

// Routing.

type RouteInput struct {
	Event AcceptedEvent `json:"event"`
	Scope Scope         `json:"scope"`
	Work  *Work         `json:"work,omitempty"`
	Route Route         `json:"route"`
}

func FromRouteInput(in extension.RouteInput) RouteInput {
	out := RouteInput{Event: FromAccepted(in.Event), Scope: FromScope(in.Scope), Route: FromRoute(in.Route)}
	if in.Work != nil {
		w := FromWork(*in.Work)
		out.Work = &w
	}
	return out
}
func (in RouteInput) Extension() extension.RouteInput {
	out := extension.RouteInput{Event: in.Event.Domain(), Scope: in.Scope.Domain(), Route: in.Route.Domain()}
	if in.Work != nil {
		w := in.Work.Domain()
		out.Work = &w
	}
	return out
}

type RouteDecision struct {
	Match      bool   `json:"match"`
	CreateID   string `json:"create_id,omitempty"`
	Kind       string `json:"kind,omitempty"`
	AttachKeys []Key  `json:"attach_keys,omitempty"`
	Reason     string `json:"reason,omitempty"`
	// Display, on a match, replaces the Work's display; absent keeps it.
	Display *Display `json:"display,omitempty"`
	Context *Payload `json:"context,omitempty"`
	Grants  []string `json:"grants,omitempty"`
	// RequestedBy is the person who asked for the Work a match creates
	// (extension.RouteDecision.RequestedBy).
	RequestedBy string `json:"requested_by,omitempty"`
	// Successor, on a match for input of finished Work, opens new Work to
	// succeed it (extension.RouteDecision.Successor).
	Successor bool `json:"successor,omitempty"`
	// Deliver is extension.RouteDecision.Deliver: absent queues the Event
	// on the route's binding, "none" only attaches, "current" queues it on
	// the binding the Work runs on.
	Deliver string `json:"deliver,omitempty"`
	// Renew, on a match for input of Work whose automatic retries are
	// spent, gives it a fresh retry budget (extension.RouteDecision.Renew).
	Renew bool `json:"renew,omitempty"`
	// Wake, on a match that queues the Event, wakes the Work from any Wait,
	// whatever it matches (extension.RouteDecision.Wake).
	Wake bool `json:"wake,omitempty"`
	// Finishing, on a match that queues the Event, says it asks for no more
	// work, so its turn may use a finishing slot of the scope
	// (extension.RouteDecision.Finishing).
	Finishing bool `json:"finishing,omitempty"`
	// Topic names what a queued Event is about, and Settles the topics this
	// one says need no more work, whose input then counts as finishing
	// (extension.RouteDecision.Topic and Settles).
	Topic   string   `json:"topic,omitempty"`
	Settles []string `json:"settles,omitempty"`
}

func fromGrants(gs []domain.BindingGrant) []BindingGrant {
	var out []BindingGrant
	for _, g := range gs {
		out = append(out, BindingGrant{Name: g.Name, Label: g.Label, Operations: g.Operations, Config: g.Config})
	}
	return out
}

func toGrants(gs []BindingGrant) []domain.BindingGrant {
	var out []domain.BindingGrant
	for _, g := range gs {
		out = append(out, domain.BindingGrant{Name: g.Name, Label: g.Label, Operations: g.Operations, Config: g.Config})
	}
	return out
}

func FromRouteDecision(d extension.RouteDecision) RouteDecision {
	out := RouteDecision{Match: d.Match, CreateID: string(d.CreateID), Kind: d.Kind, AttachKeys: fromKeys(d.AttachKeys), Reason: d.Reason, Display: FromDisplay(d.Display), Grants: d.Grants, RequestedBy: d.RequestedBy, Successor: d.Successor, Deliver: string(d.Deliver), Renew: d.Renew, Wake: d.Wake, Finishing: d.Finishing, Topic: d.Topic, Settles: d.Settles}
	if d.Context.Schema != "" || len(d.Context.Data) > 0 {
		c := FromPayload(d.Context)
		out.Context = &c
	}
	return out
}
func (d RouteDecision) Extension() extension.RouteDecision {
	out := extension.RouteDecision{Match: d.Match, CreateID: domain.ID(d.CreateID), Kind: d.Kind, AttachKeys: toKeys(d.AttachKeys), Reason: d.Reason, Display: d.Display.Domain(), Grants: d.Grants, RequestedBy: d.RequestedBy, Successor: d.Successor, Deliver: extension.RouteDelivery(d.Deliver), Renew: d.Renew, Wake: d.Wake, Finishing: d.Finishing, Topic: d.Topic, Settles: d.Settles}
	if d.Context != nil {
		out.Context = d.Context.Domain()
	}
	return out
}

// RouteSample mirrors extension.RouteSample.
type RouteSample struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Event Event  `json:"event"`
}

func FromRouteSample(s extension.RouteSample) RouteSample {
	return RouteSample{ID: s.ID, Title: s.Title, Event: FromEvent(s.Event)}
}
func (s RouteSample) Extension() extension.RouteSample {
	return extension.RouteSample{ID: s.ID, Title: s.Title, Event: s.Event.Domain()}
}

// Toolbelt operations.

// Authority is the validated authority an operation receives: never the
// bearer token.
type Authority struct {
	ScopeID     string    `json:"scope_id"`
	WorkID      string    `json:"work_id"`
	ExecutionID string    `json:"execution_id"`
	Lease       LeaseRef  `json:"lease"`
	ExpiresAt   time.Time `json:"expires_at"`
	Operations  []string  `json:"operations,omitempty"`
	EventTypes  []string  `json:"event_types,omitempty"`
	TriggerID   string    `json:"trigger_id,omitempty"`
	// Connection is the connection ID the Execution's binding names, or
	// empty.
	Connection string `json:"connection,omitempty"`
	// WorkKinds are the kinds of child Work the execution may ask for.
	WorkKinds []WorkKind `json:"work_kinds,omitempty"`
	// Resource is the workspace resource the Execution's binding declares,
	// or absent (extension.BindingResource).
	Resource *BindingResource `json:"resource,omitempty"`
	// Resources are what the Execution's binding grants it besides.
	Resources []extension.ResourceGrant `json:"resources,omitempty"`
	// Access is the binding's access config for the extension called, or
	// absent (extension.Authority.Access).
	Access json.RawMessage `json:"access,omitempty"`
}

// BindingResource is a binding's workspace resource: its provider and that
// provider's config, passed on unread, and in an operation's authority the
// version the Work is at and the line its changes go on
// (extension.BindingResource).
type BindingResource struct {
	Provider string          `json:"provider"`
	Config   json.RawMessage `json:"config,omitempty"`
	Snapshot string          `json:"snapshot,omitempty"`
	Line     string          `json:"line,omitempty"`
}

// FromBindingResource is r on the wire, nil for nil.
func FromBindingResource(r *extension.BindingResource) *BindingResource {
	if r == nil {
		return nil
	}
	return &BindingResource{Provider: r.Provider, Config: r.Config, Snapshot: r.Snapshot, Line: r.Line}
}

// Extension is r as the extension contract has it, nil for nil.
func (r *BindingResource) Extension() *extension.BindingResource {
	if r == nil {
		return nil
	}
	return &extension.BindingResource{Provider: r.Provider, Config: r.Config, Snapshot: r.Snapshot, Line: r.Line}
}

// WorkKind is one kind of child Work an execution may ask for, and what to
// ask it for.
type WorkKind struct {
	Kind        string `json:"kind"`
	Description string `json:"description,omitempty"`
}

func FromAuthority(a extension.Authority) Authority {
	out := Authority{ScopeID: string(a.ScopeID), WorkID: string(a.WorkID), ExecutionID: string(a.ExecutionID), Lease: FromLeaseRef(a.Lease), ExpiresAt: a.ExpiresAt, Operations: a.Operations, EventTypes: a.EventTypes, TriggerID: string(a.TriggerID), Connection: a.Connection, Resource: FromBindingResource(a.Resource), Resources: a.Resources, Access: a.Access}
	for _, k := range a.WorkKinds {
		out.WorkKinds = append(out.WorkKinds, WorkKind{Kind: k.Kind, Description: k.Description})
	}
	return out
}
func (a Authority) Extension() extension.Authority {
	out := extension.Authority{ScopeID: domain.ID(a.ScopeID), WorkID: domain.ID(a.WorkID), ExecutionID: domain.ID(a.ExecutionID), Lease: a.Lease.Domain(), ExpiresAt: a.ExpiresAt, Operations: a.Operations, EventTypes: a.EventTypes, TriggerID: domain.ID(a.TriggerID), Connection: a.Connection, Resource: a.Resource.Extension(), Resources: a.Resources, Access: a.Access}
	for _, k := range a.WorkKinds {
		out.WorkKinds = append(out.WorkKinds, extension.WorkKind{Kind: k.Kind, Description: k.Description})
	}
	return out
}

type WaitRequest struct {
	Keys          []Key      `json:"keys,omitempty"`
	Types         []string   `json:"types,omitempty"`
	Timeout       *time.Time `json:"timeout,omitempty"`
	AfterSequence uint64     `json:"after_sequence,omitempty"`
	Description   string     `json:"description,omitempty"`
}
type Dependency struct {
	ID            string `json:"id"`
	SourceScopeID string `json:"source_scope_id,omitempty"`
	SourceKey     Key    `json:"source_key"`
	// ItemKey is what the dependency is about, when SourceKey carries news of
	// more than that (extension.Dependency.ItemKey).
	ItemKey   *Key     `json:"item_key,omitempty"`
	Types     []string `json:"types,omitempty"`
	AliasType string   `json:"alias_type"`
	Filter    Payload  `json:"filter"`
	Label     string   `json:"label,omitempty"`
	FromNow   bool     `json:"from_now,omitempty"`
}
type WaitPlan struct {
	Wait         WaitRequest  `json:"wait"`
	Dependencies []Dependency `json:"dependencies,omitempty"`
	Output       Payload      `json:"output"`
	// Answered says there is nothing to wait for: Output is the answer
	// (extension.WaitPlan.Answered).
	Answered bool `json:"answered,omitempty"`
}

func FromWaitPlan(p extension.WaitPlan) WaitPlan {
	out := WaitPlan{Wait: WaitRequest{Keys: fromKeys(p.Wait.Match.Keys), Types: p.Wait.Match.Types, Timeout: p.Wait.Timeout, AfterSequence: p.Wait.AfterSequence, Description: p.Wait.Description}, Output: FromPayload(p.Output), Answered: p.Answered}
	for _, d := range p.Dependencies {
		out.Dependencies = append(out.Dependencies, Dependency{ID: d.ID, SourceScopeID: string(d.SourceScopeID), SourceKey: fromKey(d.SourceKey), ItemKey: optionalKey(d.ItemKey), Types: d.Types, AliasType: d.AliasType, Filter: FromPayload(d.Filter), Label: d.Label, FromNow: d.FromNow})
	}
	return out
}
func (p WaitPlan) Extension() extension.WaitPlan {
	out := extension.WaitPlan{Wait: extension.WaitRequest{Match: domain.EventMatch{Keys: toKeys(p.Wait.Keys), Types: p.Wait.Types}, Timeout: p.Wait.Timeout, AfterSequence: p.Wait.AfterSequence, Description: p.Wait.Description}, Output: p.Output.Domain(), Answered: p.Answered}
	for _, d := range p.Dependencies {
		dep := extension.Dependency{ID: d.ID, SourceScopeID: domain.ID(d.SourceScopeID), SourceKey: d.SourceKey.domain(), Types: d.Types, AliasType: d.AliasType, Filter: d.Filter.Domain(), Label: d.Label, FromNow: d.FromNow}
		if d.ItemKey != nil {
			dep.ItemKey = d.ItemKey.domain()
		}
		out.Dependencies = append(out.Dependencies, dep)
	}
	return out
}

// EmitPlan is a translated emission. CommitID, when set, names the
// extension-held commit function the host calls through emit.commit inside
// the emission transaction.
type EmitPlan struct {
	Event    Event  `json:"event"`
	Cause    string `json:"cause,omitempty"`
	Once     string `json:"once,omitempty"`
	CommitID string `json:"commit_id,omitempty"`
}
type Emitted struct {
	Event AcceptedEvent `json:"event"`
	Added bool          `json:"added"`
	Root  string        `json:"root"`
	Depth int           `json:"depth"`
}

func FromEmitted(e extension.Emitted) Emitted {
	return Emitted{Event: FromAccepted(e.Event), Added: e.Added, Root: string(e.Root), Depth: e.Depth}
}
func (e Emitted) Extension() extension.Emitted {
	return extension.Emitted{Event: e.Event.Domain(), Added: e.Added, Root: domain.ID(e.Root), Depth: e.Depth}
}

type Record struct {
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
	Value     []byte `json:"value"`
}
type EmitCommit struct {
	Records []Record `json:"records,omitempty"`
	Output  Payload  `json:"output"`
}

func FromEmitCommit(c extension.EmitCommit) EmitCommit {
	out := EmitCommit{Output: FromPayload(c.Output)}
	for _, r := range c.Records {
		out.Records = append(out.Records, Record{Namespace: r.Namespace, Key: r.Key, Value: r.Value})
	}
	return out
}
func (c EmitCommit) Extension() extension.EmitCommit {
	out := extension.EmitCommit{Output: c.Output.Domain()}
	for _, r := range c.Records {
		out.Records = append(out.Records, extension.Record{Namespace: r.Namespace, Key: r.Key, Value: r.Value})
	}
	return out
}

// Executors.

type ExecutionContext struct {
	Config    Payload           `json:"config"`
	Secrets   map[string]string `json:"secrets,omitempty"`
	Resources bool              `json:"resources,omitempty"`
	// Sandbox and Container say the run has a sandbox or container broker
	// (extension.ExecutionContext): the executor reaches it through
	// sandbox.* and container.* under the run's ID.
	Sandbox   bool `json:"sandbox,omitempty"`
	Container bool `json:"container,omitempty"`
	// ContainerHome is the Work's own home, set with Container
	// (extension.ExecutionContext).
	ContainerHome    string `json:"container_home,omitempty"`
	ToolbeltEndpoint string `json:"toolbelt_endpoint,omitempty"`
	ToolbeltToken    string `json:"toolbelt_token,omitempty"`
	// ToolbeltTokenFile is the host-kept token file (extension.ExecutionContext).
	ToolbeltTokenFile string `json:"toolbelt_token_file,omitempty"`
	// ToolbeltDir is the host's directory holding `os` (extension.ExecutionContext).
	ToolbeltDir string `json:"toolbelt_dir,omitempty"`
	// PlaybookDir is the host's playbook directory (extension.ExecutionContext).
	PlaybookDir string `json:"playbook_dir,omitempty"`
	// Env is the run's environment layer (extension.ExecutionContext).
	Env map[string]string `json:"env,omitempty"`
	// HostEnv are the host's values of the variables the binding's
	// pass_env names (extension.ExecutionContext.HostEnv).
	HostEnv map[string]string `json:"host_env,omitempty"`
}

// RunRequest is extension.RunRequest without its callbacks: PersistRecovery
// is execution.persist_recovery, Answered is execution.answered and the
// resource broker is resource.*, all addressed by the run ID the host assigns
// to this call. Render is event.render_owned, which is the same for every run.
type RunRequest struct {
	Work      Work             `json:"work"`
	Execution Execution        `json:"execution"`
	Trigger   Event            `json:"trigger"`
	Inputs    []Event          `json:"inputs,omitempty"`
	Context   ExecutionContext `json:"context"`
}

func FromRunRequest(r extension.RunRequest) RunRequest {
	return RunRequest{Work: FromWork(r.Work), Execution: FromExecution(r.Execution), Trigger: FromEvent(r.Trigger), Inputs: FromEvents(r.Inputs), Context: ExecutionContext{Config: FromPayload(r.Context.Config), Secrets: r.Context.Secrets, Resources: r.Context.Resources != nil, Sandbox: r.Context.Sandbox != nil, Container: r.Context.Container != nil, ContainerHome: r.Context.ContainerHome, ToolbeltEndpoint: r.Context.ToolbeltEndpoint, ToolbeltToken: r.Context.ToolbeltToken, ToolbeltTokenFile: r.Context.ToolbeltTokenFile, ToolbeltDir: r.Context.ToolbeltDir, PlaybookDir: r.Context.PlaybookDir, Env: r.Context.Env, HostEnv: r.Context.HostEnv}}
}

// Extension returns the request without callbacks; the receiving side
// installs PersistRecovery, Answered, Render and Resources.
func (r RunRequest) Extension() extension.RunRequest {
	return extension.RunRequest{Work: r.Work.Domain(), Execution: r.Execution.Domain(), Trigger: r.Trigger.Domain(), Inputs: ToEvents(r.Inputs), Context: extension.ExecutionContext{Config: r.Context.Config.Domain(), Secrets: r.Context.Secrets, ContainerHome: r.Context.ContainerHome, ToolbeltEndpoint: r.Context.ToolbeltEndpoint, ToolbeltToken: r.Context.ToolbeltToken, ToolbeltTokenFile: r.Context.ToolbeltTokenFile, ToolbeltDir: r.Context.ToolbeltDir, PlaybookDir: r.Context.PlaybookDir, Env: r.Context.Env, HostEnv: r.Context.HostEnv}}
}

// Usage is what one segment of an attempt consumed (extension.Usage).
type Usage struct {
	// InputTokens is every input token of the segment's own model calls,
	// those read from or written to a prompt cache included.
	InputTokens *uint64 `json:"input_tokens,omitempty"`
	// OutputTokens is every output token, reasoning included.
	OutputTokens *uint64 `json:"output_tokens,omitempty"`
	// CachedTokens is the part of InputTokens read from a cache.
	CachedTokens *uint64  `json:"cached_tokens,omitempty"`
	Cost         *float64 `json:"cost,omitempty"`
	Currency     string   `json:"currency,omitempty"`
	// Units are amounts in named units ("usd", "minutes", ...) that budgets
	// are charged in (extension.Usage.Units).
	Units map[string]float64 `json:"units,omitempty"`
	// Attribution is the executor's opaque description of what did the
	// work (extension.Usage.Attribution).
	Attribution map[string]string `json:"attribution,omitempty"`
}
type WorkspaceRecord struct {
	Kind    string  `json:"kind"`
	Ref     string  `json:"ref"`
	Dir     string  `json:"dir,omitempty"`
	Summary string  `json:"summary,omitempty"`
	Data    Payload `json:"data"`
}
type Result struct {
	Outcome        Outcome          `json:"outcome"`
	Usage          Usage            `json:"usage"`
	Artifacts      []ArtifactRef    `json:"artifacts,omitempty"`
	OutputError    string           `json:"output_error,omitempty"`
	RetryAfter     bool             `json:"retry_after,omitempty"`
	RetryResetAt   *time.Time       `json:"retry_reset_at,omitempty"`
	Limit          *UsageLimit      `json:"limit,omitempty"`
	Outage         *Outage          `json:"outage,omitempty"`
	Plan           *PlanUsage       `json:"plan,omitempty"`
	Permanent      bool             `json:"permanent,omitempty"`
	ConsumedInputs []string         `json:"consumed_inputs,omitempty"`
	Workspace      *WorkspaceRecord `json:"workspace,omitempty"`
}

// UsageLimit says a failed turn's account is at its usage limit
// (extension.UsageLimit).
type UsageLimit struct {
	ResetsAt *time.Time `json:"resets_at,omitempty"`
	Class    string     `json:"class,omitempty"`
}

// Outage says the service a failed turn's account is with didn't answer
// (extension.Outage).
type Outage struct {
	Service string `json:"service,omitempty"`
}

// PlanUsage is how much of its account's plan a turn was told is used
// (extension.PlanUsage).
type PlanUsage struct {
	ReadAt  time.Time    `json:"read_at"`
	Windows []PlanWindow `json:"windows,omitempty"`
}

// PlanWindow is one limit of a plan and how much of it is used
// (extension.PlanWindow).
type PlanWindow struct {
	ID            string     `json:"id"`
	Name          string     `json:"name,omitempty"`
	Class         string     `json:"class,omitempty"`
	UsedPercent   *float64   `json:"used_percent,omitempty"`
	ResetsAt      *time.Time `json:"resets_at,omitempty"`
	LengthSeconds int64      `json:"length_seconds,omitempty"`
}

func fromPlanUsage(p *extension.PlanUsage) *PlanUsage {
	if p == nil {
		return nil
	}
	out := &PlanUsage{ReadAt: p.ReadAt}
	for _, w := range p.Windows {
		out.Windows = append(out.Windows, PlanWindow{ID: w.ID, Name: w.Name, Class: w.Class, UsedPercent: w.UsedPercent, ResetsAt: w.ResetsAt, LengthSeconds: int64(w.Length / time.Second)})
	}
	return out
}

func (p *PlanUsage) extension() *extension.PlanUsage {
	if p == nil {
		return nil
	}
	out := &extension.PlanUsage{ReadAt: p.ReadAt}
	for _, w := range p.Windows {
		x := extension.PlanWindow{ID: w.ID, Name: w.Name, Class: w.Class, UsedPercent: w.UsedPercent, ResetsAt: w.ResetsAt}
		if w.LengthSeconds > 0 && w.LengthSeconds <= math.MaxInt64/int64(time.Second) {
			x.Length = time.Duration(w.LengthSeconds) * time.Second
		}
		out.Windows = append(out.Windows, x)
	}
	return out
}

func FromResult(r extension.Result) Result {
	out := Result{Outcome: FromOutcome(r.Outcome), Usage: Usage{InputTokens: r.Usage.InputTokens, OutputTokens: r.Usage.OutputTokens, CachedTokens: r.Usage.CachedTokens, Cost: r.Usage.Cost, Currency: r.Usage.Currency, Units: r.Usage.Units, Attribution: r.Usage.Attribution}, Artifacts: fromArtifacts(r.Artifacts), OutputError: r.OutputError}
	if r.RetryHint != nil {
		out.RetryAfter, out.RetryResetAt = true, r.RetryHint.ResetAt
	}
	if r.Limit != nil {
		out.Limit = &UsageLimit{ResetsAt: r.Limit.ResetsAt, Class: r.Limit.Class}
	}
	if r.Outage != nil {
		out.Outage = &Outage{Service: r.Outage.Service}
	}
	out.Plan = fromPlanUsage(r.Plan)
	out.Permanent = r.Permanent
	for _, id := range r.ConsumedInputs {
		out.ConsumedInputs = append(out.ConsumedInputs, string(id))
	}
	if r.Workspace != nil {
		out.Workspace = &WorkspaceRecord{Kind: r.Workspace.Kind, Ref: r.Workspace.Ref, Dir: r.Workspace.Dir, Summary: r.Workspace.Summary, Data: FromPayload(r.Workspace.Data)}
	}
	return out
}
func (r Result) Extension() extension.Result {
	out := extension.Result{Outcome: r.Outcome.Domain(), Usage: extension.Usage{InputTokens: r.Usage.InputTokens, OutputTokens: r.Usage.OutputTokens, CachedTokens: r.Usage.CachedTokens, Cost: r.Usage.Cost, Currency: r.Usage.Currency, Units: r.Usage.Units, Attribution: r.Usage.Attribution}, Artifacts: toArtifacts(r.Artifacts), OutputError: r.OutputError}
	if r.RetryAfter {
		out.RetryHint = &extension.RetryHint{ResetAt: r.RetryResetAt}
	}
	if r.Limit != nil {
		out.Limit = &extension.UsageLimit{ResetsAt: r.Limit.ResetsAt, Class: r.Limit.Class}
	}
	if r.Outage != nil {
		out.Outage = &extension.Outage{Service: r.Outage.Service}
	}
	out.Plan = r.Plan.extension()
	out.Permanent = r.Permanent
	for _, id := range r.ConsumedInputs {
		out.ConsumedInputs = append(out.ConsumedInputs, domain.ID(id))
	}
	if r.Workspace != nil {
		out.Workspace = &extension.WorkspaceRecord{Kind: r.Workspace.Kind, Ref: r.Workspace.Ref, Dir: r.Workspace.Dir, Summary: r.Workspace.Summary, Data: r.Workspace.Data.Domain()}
	}
	return out
}

type Resource struct {
	Kind    string            `json:"kind"`
	Ref     string            `json:"ref"`
	Dir     string            `json:"dir,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Data    Payload           `json:"data"`
	Summary string            `json:"summary,omitempty"`
	// Sandbox is what a sandbox must allow to use the resource; absent, it
	// can't be used in one (extension.Resource.Sandbox).
	Sandbox *SandboxNeeds `json:"sandbox,omitempty"`
	// Site and Files are extension.Resource.Site and Files.
	Site  string            `json:"site,omitempty"`
	Files map[string]string `json:"files,omitempty"`
	// Created is the provider's, that it made the resource just now;
	// Remade the host's, that the Work had it before and lost it.
	Created bool `json:"created,omitempty"`
	Remade  bool `json:"remade,omitempty"`
	// RemadeNote is the provider's, what goes when it is lost.
	RemadeNote string `json:"remade_note,omitempty"`
	// Snapshot is the provider's, the version the resource holds;
	// MovedFrom the host's, the one the Work's last turn started with when
	// that was another (extension.Resource.Snapshot and MovedFrom).
	Snapshot  string `json:"snapshot,omitempty"`
	MovedFrom string `json:"moved_from,omitempty"`
	// Line is the provider's, what the Work's own changes go on
	// (extension.Resource.Line).
	Line string `json:"line,omitempty"`
	// Latest is the newest version upstream, from a provider that has just
	// been there or found out by the host; LatestTold the host's, that the
	// Work's earlier turns were told of it (extension.Resource.Latest and
	// LatestTold).
	Latest     string `json:"latest,omitempty"`
	LatestTold bool   `json:"latest_told,omitempty"`
	// Unmade, Asked and Problem are the host's: the Work has no resource now,
	// its agent asked for one since a turn last ended normally, and why that
	// couldn't be made (extension.Resource.Unmade, Asked and Problem).
	Unmade  bool   `json:"unmade,omitempty"`
	Asked   bool   `json:"asked,omitempty"`
	Problem string `json:"problem,omitempty"`
	// Unread is the host's too: the files asked for couldn't be read
	// (extension.Resource.Unread).
	Unread bool `json:"unread,omitempty"`
}

func FromResource(r extension.Resource) Resource {
	out := Resource{Kind: r.Kind, Ref: r.Ref, Dir: r.Dir, Env: r.Env, Data: FromPayload(r.Data), Summary: r.Summary, Site: r.Site, Files: r.Files, Created: r.Created, Remade: r.Remade, RemadeNote: r.RemadeNote, Snapshot: r.Snapshot, Line: r.Line, MovedFrom: r.MovedFrom, Latest: r.Latest, LatestTold: r.LatestTold, Unmade: r.Unmade, Asked: r.Asked, Problem: r.Problem, Unread: r.Unread}
	if r.Sandbox != nil {
		n := FromSandboxNeeds(*r.Sandbox)
		out.Sandbox = &n
	}
	return out
}
func (r Resource) Extension() extension.Resource {
	out := extension.Resource{Kind: r.Kind, Ref: r.Ref, Dir: r.Dir, Env: r.Env, Data: r.Data.Domain(), Summary: r.Summary, Site: r.Site, Files: r.Files, Created: r.Created, Remade: r.Remade, RemadeNote: r.RemadeNote, Snapshot: r.Snapshot, Line: r.Line, MovedFrom: r.MovedFrom, Latest: r.Latest, LatestTold: r.LatestTold, Unmade: r.Unmade, Asked: r.Asked, Problem: r.Problem, Unread: r.Unread}
	if r.Sandbox != nil {
		n := r.Sandbox.Extension()
		out.Sandbox = &n
	}
	return out
}

type AttachSpec struct {
	Argv []string `json:"argv"`
	Dir  string   `json:"dir,omitempty"`
}

// ContainerAttachParams are executor.container_attach's: the Work to
// attach to, its binding's config and secrets as a launch would get them,
// and the Work's container home (extension.ContainerAttachRequest).
type ContainerAttachParams struct {
	Executor string            `json:"executor"`
	Work     Work              `json:"work"`
	Config   Payload           `json:"config"`
	Secrets  map[string]string `json:"secrets,omitempty"`
	Home     string            `json:"home"`
}

// ContainerAttachSpec is the interactive launch executor.container_attach
// returns for the host's container broker to plan
// (extension.ContainerAttachSpec).
type ContainerAttachSpec struct {
	Needs  SandboxNeeds  `json:"needs"`
	Launch SandboxLaunch `json:"launch"`
}

// InteractiveLaunchParams are executor.interactive_launch's: the executor
// and what its interactive session starts on
// (extension.InteractiveLaunchRequest). They carry no environment.
type InteractiveLaunchParams struct {
	Executor string   `json:"executor"`
	Playbook string   `json:"playbook"`
	Name     string   `json:"name"`
	Summary  string   `json:"summary,omitempty"`
	Allow    []string `json:"allow,omitempty"`
	Dir      string   `json:"dir,omitempty"`
	FilesDir string   `json:"files_dir"`
	Program  string   `json:"program,omitempty"`
}

// InteractiveLaunchSpec is the command executor.interactive_launch returns
// for the host to exec (extension.InteractiveLaunchSpec).
type InteractiveLaunchSpec struct {
	Argv   []string          `json:"argv"`
	Dir    string            `json:"dir,omitempty"`
	SetEnv map[string]string `json:"set_env,omitempty"`
}

// LiveOutput is one output of a running execution (extension.LiveOutput):
// Content holds at most the requested tail, Size the whole output's length.
type LiveOutput struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	Size      int64  `json:"size"`
	Content   []byte `json:"content,omitempty"`
}

// TakenInResult is executor.taken_in's result: the injected Events the
// running attempt has taken in (extension.IntakeExecutor).
type TakenInResult struct {
	Events []string `json:"events"`
}

// ExecutorAccountParams asks which account a binding's runs sign in with
// (executor.account, extension.AccountRequest). Key is the host's key for the
// executor's account IDs, in base64.
type ExecutorAccountParams struct {
	Executor  string            `json:"executor"`
	Work      Work              `json:"work"`
	Config    Payload           `json:"config"`
	Secrets   map[string]string `json:"secrets,omitempty"`
	HostEnv   map[string]string `json:"host_env,omitempty"`
	Container bool              `json:"container,omitempty"`
	Key       []byte            `json:"key"`
}

// AccountResult is executor.account's result (extension.Account): an ID made
// with the host's key, never a credential, part of one or a plain hash of one.
type AccountResult struct {
	ID    string `json:"id"`
	Name  string `json:"name,omitempty"`
	Agent string `json:"agent,omitempty"`
	Class string `json:"class,omitempty"`
}

// LiveResult is executor.live's and executor.continuity's result.
type LiveResult struct {
	Outputs []LiveOutput `json:"outputs"`
}
