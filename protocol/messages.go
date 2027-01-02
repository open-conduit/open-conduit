package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// Params and results of the version 1 methods (07-02). Each type is named
// after its method; a method absent here takes an empty object and returns
// an empty object.

// Lifecycle.

type HostInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}
type InitializeParams struct {
	ProtocolVersions []int    `json:"protocol_versions"`
	Host             HostInfo `json:"host"`
	// StateDir is the extension's private state directory.
	StateDir string `json:"state_dir"`
	// ExecutorDirs are the state directories of the executors the manifest
	// declares, by name: the host's <state>/executors/<name>, the same for
	// an executor in process or out. An executor keeps its runs under
	// <dir>/runs, where the host roots a sandboxed or contained run's
	// directory (extension.SandboxPaths), and a run outlives a move of the
	// executor in or out of process.
	ExecutorDirs map[string]string `json:"executor_dirs,omitempty"`
	// ResourceDirs are the state directories of the resource provider types
	// the manifest declares, by type: the host's <state>/resources/<type>,
	// the same for a provider in process or out, so its leases and
	// workspaces outlive a move of the provider in or out of process.
	ResourceDirs map[string]string `json:"resource_dirs,omitempty"`
	// ContainerDirs are the state directories of the container provider
	// types the manifest declares, by type: the host's
	// <state>/containers/<type>, the same for a provider in process or out.
	ContainerDirs map[string]string `json:"container_dirs,omitempty"`
	// ContainerHost is the host's extension.ContainerLabelHost value (its
	// installation's random ID, kept in its state), given to a package
	// declaring containers: it labels the host's new containers with it,
	// and lists and names only the host's containers, so two daemons
	// sharing a container daemon never touch each other's.
	ContainerHost string `json:"container_host,omitempty"`
	// ContainerFormerHosts are labels the host made containers under before
	// (extension.ContainerHosts.Former: the hash of its state directory's
	// path that older versions used, for an installation upgraded from
	// one). A provider lists containers carrying one as the host's
	// too, and never labels a new container with one.
	ContainerFormerHosts []string `json:"container_former_hosts,omitempty"`
	// ConfigDir is the directory of the operator's config file, against
	// which a relative path in a config object resolves ("" when the
	// configuration has no file).
	ConfigDir string `json:"config_dir,omitempty"`
}
type InitializeResult struct {
	ProtocolVersion int `json:"protocol_version"`
	// Manifest must equal the manifest file the host discovered.
	Manifest json.RawMessage `json:"manifest"`
}

// ConfigEntry is one configured scope extension entry of the extension's
// own types. Config is opaque; secret values never appear here.
type ConfigEntry struct {
	ScopeID string          `json:"scope_id"`
	Type    string          `json:"type"`
	Config  json.RawMessage `json:"config,omitempty"`
	// Secrets lists the secret names the entry may resolve.
	Secrets []string `json:"secrets,omitempty"`
	// Name is the entry's name in its scope (07-03).
	Name string `json:"name,omitempty"`
	// Connection is the connection the entry names, when it names one of
	// the extension's declared connection types (07-03).
	Connection *ConnectionEntry `json:"connection,omitempty"`
	// BindingConnections are the connections the bindings in the entry's
	// scope name, when they are of one of the extension's declared
	// connection types and the scope authorization grants them. An
	// operation acts as one when its authority's connection names it.
	BindingConnections []ConnectionEntry `json:"binding_connections,omitempty"`
}

// ScopeConnections are the connections one scope's bindings name
// (ConfigureParams.BindingConnections).
type ScopeConnections struct {
	ScopeID     string            `json:"scope_id"`
	Connections []ConnectionEntry `json:"connections"`
}

// KVState tells the extension which KV layout the host has recorded for it
// (Stored) and which its manifest declares (Declared). Stored < Declared asks
// the extension to migrate its own namespaces before answering configure.
type KVState struct {
	Stored   int `json:"stored"`
	Declared int `json:"declared"`
}
type ConfigureParams struct {
	Generation string        `json:"generation"`
	Entries    []ConfigEntry `json:"entries,omitempty"`
	// Disabled are the extension's entries in scopes that are configured
	// but disabled: it starts nothing for them, but keeps what it holds for
	// them (timers, cursors) until the scope is enabled or the entry goes.
	Disabled  []ConfigEntry `json:"disabled,omitempty"`
	PublicURL string        `json:"public_url,omitempty"`
	DryRun    bool          `json:"dry_run,omitempty"`
	KV        KVState       `json:"kv"`
	// BindingConnections are, for each enabled scope whose bindings name
	// connections of the extension's declared connection types that the
	// scope authorization grants, those connections, whether or not the
	// scope has an entry of the extension's types: an operation acts as one
	// when its authority's connection names it, in a scope that takes no
	// events from the extension as much as in one that does.
	BindingConnections []ScopeConnections `json:"binding_connections,omitempty"`
	// Containers are the enabled scopes' bindings whose container provider
	// is one the extension declares (manifest containers), in config order:
	// the contexts or remotes a provider lists and reaches containers on
	// when a reference alone doesn't say.
	Containers []ContainerUse `json:"containers,omitempty"`
}

// ContainerUse is one binding's container: its scope and name, the
// provider and the binding's whole container config.
type ContainerUse struct {
	ScopeID  string          `json:"scope_id"`
	Binding  string          `json:"binding"`
	Provider string          `json:"provider"`
	Config   json.RawMessage `json:"config"`
}

// SourceDecl is an ingress source the extension registers for an entry.
// Name is the registration name the host uses in ingress.push and
// ingress.reconcile and the extension uses in ingress.deliver; it must be
// the extension name or begin with name + "/".
type SourceDecl struct {
	Name   string `json:"name"`
	Source Source `json:"source"`
	// IntervalSeconds is how often the host reconciles the source; zero
	// leaves it to the host (PollIntervalSeconds,
	// settings.reconcile_seconds). A source with no re-derivable
	// family has nothing to read back, so the host never reconciles it.
	IntervalSeconds int `json:"interval_seconds"`
	// PollIntervalSeconds is how often the source asks to be reconciled on
	// a host with no webhook listener, where reconcile is the only way in.
	// It yields to IntervalSeconds and to a settings.reconcile_seconds the
	// operator set. Zero leaves the source at the host's default.
	PollIntervalSeconds int `json:"poll_interval_seconds,omitempty"`
	// Families are the ingress families of this source (a subset of the
	// manifest's families).
	Families []EventFamily `json:"families"`
}
type ConfigureResult struct {
	Sources []SourceDecl `json:"sources,omitempty"`
	// WebhookPaths are the webhook paths the extension serves, each under
	// /<name>/; a path covers the paths beneath it (a schedule entry's
	// /schedule/<scope>/<entry> serves .../<job>/<token>). A path named for
	// a source (/<source name>), or beneath one, is for that source alone;
	// any other may be for any of them. The host scans the sources a webhook
	// it had to drop could have been for.
	WebhookPaths []string `json:"webhook_paths,omitempty"`
	// KVVersion is the KV layout the extension now holds; the host records
	// it once configure succeeds.
	KVVersion int `json:"kv_version"`
}

// Ingress.

type IngressPushParams struct {
	Name     string   `json:"name"`
	Source   Source   `json:"source"`
	Delivery Delivery `json:"delivery"`
}
type IngressReconcileParams struct {
	Name string `json:"name"`
	Scan Scan   `json:"scan"`
}
type IngressDeliverParams struct {
	Name     string   `json:"name"`
	Delivery Delivery `json:"delivery"`
}

// IngressDeliverResult is the delivery's accepted Events. Added[i]
// reports whether this delivery added Accepted[i]: false for an Event
// already accepted, such as a sender's retry of the same delivery.
type IngressDeliverResult struct {
	Accepted []AcceptedEvent `json:"accepted"`
	Added    []bool          `json:"added"`
}

// Routing and in-transaction callbacks.

type RouteMatchParams struct {
	Handler string     `json:"handler"`
	Input   RouteInput `json:"input"`
}

// RouteSamplesParams asks a handler for the sample Events it offers for a
// route of a scope, written as of Now, the host's clock.
type RouteSamplesParams struct {
	Handler string    `json:"handler"`
	Scope   Scope     `json:"scope"`
	Route   Route     `json:"route"`
	Now     time.Time `json:"now"`
}
type RouteSamplesResult struct {
	Samples []RouteSample `json:"samples"`
}
type WorkKindTriggerParams struct {
	Kind   string  `json:"kind"`
	Inputs []Event `json:"inputs"`
}
type WorkKindTriggerResult struct {
	Index int `json:"index"`
}
type RecurrenceNextParams struct {
	Kind  string          `json:"kind"`
	Spec  json.RawMessage `json:"spec"`
	Fired Timer           `json:"fired"`
	Now   time.Time       `json:"now"`
}
type RecurrenceNextResult struct {
	Occurrence *Event `json:"occurrence,omitempty"`
	Next       *Timer `json:"next,omitempty"`
}
type DependencyFilterParams struct {
	Filter Payload `json:"filter"`
	Event  Event   `json:"event"`
}
type DependencyFilterResult struct {
	Match bool `json:"match"`
}

// Operations.

// OperationParams is operation.call's request (and operation.wait's and
// operation.emit's). For an entry operation (ValidateResult.Operations)
// Entry names the entry the operation is declared by, in the caller's
// scope, with its config and the operation's name within it; it is absent
// for an operation the manifest declares.
type OperationParams struct {
	Operation string          `json:"operation"`
	Authority Authority       `json:"authority"`
	Input     Payload         `json:"input"`
	RequestID string          `json:"request_id,omitempty"`
	Entry     *OperationEntry `json:"entry,omitempty"`
}

// OperationEntry is the config entry an entry operation is called through:
// its type and name, its config in the caller's scope, and the operation's
// name within it (extension.EntryCall). The host has checked that the
// entry, as configured in that scope, declares the operation; the package
// refuses the call if what it fronts no longer offers it as declared.
type OperationEntry struct {
	Type      string          `json:"type"`
	Name      string          `json:"name"`
	Operation string          `json:"operation"`
	Config    json.RawMessage `json:"config,omitempty"`
}
type OperationResult struct {
	Output Payload `json:"output"`
}

// OperationGateParams is operation.gate's request: the call another
// extension's operation is about to serve (Operation, Owner and Input),
// with the caller's authority. Capability is the capability the call was
// made for when a client made it for the agent (extension.GateCall.
// Capability), absent for the agent's own call.
type OperationGateParams struct {
	Operation  string    `json:"operation"`
	Owner      string    `json:"owner"`
	Authority  Authority `json:"authority"`
	Input      Payload   `json:"input"`
	Capability string    `json:"capability,omitempty"`
	// Wants is the called operation's sentence for a person
	// (extension.GateCall.Wants), absent when it declares none.
	Wants string `json:"wants,omitempty"`
}

// OperationGateResult is operation.gate's answer: no Wait lets the call
// through, a Wait parks the caller instead. A refusal is an error (an
// operation error reaches the caller verbatim).
type OperationGateResult struct {
	Wait *WaitPlan `json:"wait,omitempty"`
}

// WorkAdmitParams is work.admit's request: the Work whose first attempt is
// about to start, the binding it would run on and the Event that would be
// its first input (extension.StartCall).
type WorkAdmitParams struct {
	Work    Work   `json:"work"`
	Binding string `json:"binding"`
	Event   Event  `json:"event"`
}

// WorkAdmitResult is work.admit's answer: no Hold lets the start through, a
// Hold holds the Work until the extension settles it (work.settle_hold). An
// error means the extension could not decide, and the start is refused for
// now.
type WorkAdmitResult struct {
	Hold *StartHold `json:"hold,omitempty"`
}

// StartHold is why a start gate holds Work (extension.StartHold).
type StartHold struct {
	Reason string `json:"reason,omitempty"`
}

// WorkSettleHoldParams settle the hold the extension's start gate placed on
// a Work: admit lets its next start through once, otherwise it is
// cancelled (inproc.Host.SettleHold). Key makes it idempotent.
type WorkSettleHoldParams struct {
	WorkID string `json:"work_id"`
	Admit  bool   `json:"admit"`
	Reason string `json:"reason,omitempty"`
	Key    string `json:"key"`
}

// WorkSettleHoldResult is the accepted Event that records the settlement.
type WorkSettleHoldResult struct {
	EventID string `json:"event_id"`
}

type EmitCommitParams struct {
	CommitID string  `json:"commit_id"`
	Emitted  Emitted `json:"emitted"`
}
type EventRenderParams struct {
	Event Event `json:"event"`
}
type EventRenderResult struct {
	Text string `json:"text,omitempty"`
	OK   bool   `json:"ok"`
}

// EventDescribeParams ask an extension what Events of its own families say
// to a person reading Work's history (extension.EventDescriber).
type EventDescribeParams struct {
	Work   Work    `json:"work"`
	Events []Event `json:"events"`
}

// EventDescribeResult answers by Event ID; an Event left out is shown by
// its type.
type EventDescribeResult struct {
	Descriptions []EventDescription `json:"descriptions,omitempty"`
}

// EventDescription is extension.EventDescription for the Event EventID.
type EventDescription struct {
	EventID string `json:"event_id"`
	Speaker string `json:"speaker,omitempty"`
	Author  string `json:"author,omitempty"`
	// By is the person as an Event's actor, kind:id, for the host to name.
	By      string      `json:"by,omitempty"`
	Summary string      `json:"summary"`
	Text    string      `json:"text,omitempty"`
	Links   []PanelLink `json:"links,omitempty"`
	Item    *ItemNews   `json:"item,omitempty"`
}

// ItemNews is extension.ItemNews: how the Event leaves the item Key names.
type ItemNews struct {
	Key  Key    `json:"key"`
	Word string `json:"word,omitempty"`
	Over bool   `json:"over,omitempty"`
}

// FromDescriptions carries ds, in the order of events.
func FromDescriptions(events []domain.Event, ds map[domain.ID]extension.EventDescription) []EventDescription {
	var out []EventDescription
	for _, e := range events {
		d, ok := ds[e.ID]
		if !ok {
			continue
		}
		w := EventDescription{EventID: string(e.ID), Speaker: string(d.Speaker), Author: d.Author, By: d.By, Summary: d.Summary, Text: d.Text}
		for _, l := range d.Links {
			w.Links = append(w.Links, PanelLink{Label: l.Label, URL: l.URL})
		}
		if d.Item != nil {
			w.Item = &ItemNews{Key: fromKey(d.Item.Key), Word: d.Item.Word, Over: d.Item.Over}
		}
		out = append(out, w)
	}
	return out
}

// Extension is d in the public contract.
func (d EventDescription) Extension() extension.EventDescription {
	out := extension.EventDescription{Speaker: extension.EventSpeaker(d.Speaker), Author: d.Author, By: d.By, Summary: d.Summary, Text: d.Text}
	for _, l := range d.Links {
		out.Links = append(out.Links, domain.Link{Label: l.Label, URL: l.URL})
	}
	if d.Item != nil {
		out.Item = &extension.ItemNews{Key: d.Item.Key.Domain(), Word: d.Item.Word, Over: d.Item.Over}
	}
	return out
}

// EventRenderOwnedParams ask the host to render an input Event for an
// agent's prompt through the extension that owns its family
// (extension.RunRequest.Render); OK false leaves it to the caller's own
// rendering.
type EventRenderOwnedParams struct {
	Event Event `json:"event"`
}

// TargetResolveParams name a wait target of a kind the extension resolves
// (manifest targets) in a scope: `job:<name>` is kind job, name <name>.
type TargetResolveParams struct {
	ScopeID string `json:"scope_id"`
	Kind    string `json:"kind"`
	Name    string `json:"name"`
}

// TargetResolveResult is the correlation key and Event types that end the
// target; OK false when the extension has no such target in the scope.
type TargetResolveResult struct {
	Key   Key      `json:"key"`
	Types []string `json:"types,omitempty"`
	OK    bool     `json:"ok"`
}

// WaitTargetParams ask the host to resolve a wait target through the
// extensions that resolve its kind (inproc.Host.WaitTarget), in one of the
// extension's configured scopes.
type WaitTargetParams = TargetResolveParams

// WaitTargetResult is TargetResolveResult as the host answers it.
type WaitTargetResult = TargetResolveResult

// ScopeAuthorizeParams ask whether scope from may use scope to's events
// ("read", authorization.read_scopes) or tracker ("file",
// authorization.file_scopes) under the operator's configuration
// (inproc.Host.Authorize). From must be one of the extension's configured
// scopes.
type ScopeAuthorizeParams struct {
	Kind string `json:"kind"`
	From string `json:"from"`
	To   string `json:"to"`
}

// ScopeAuthorizeResult is the answer: allowed, or the reason it isn't and
// how the operator would allow it.
type ScopeAuthorizeResult struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason,omitempty"`
}

// SegmentEndedParams name an execution whose container segment ended
// (inproc.SegmentEnder), so the extension revokes what it issued for it.
type SegmentEndedParams struct {
	ExecutionID string `json:"execution_id"`
}

// WorkErasedParams name ended Work an operator had erased
// (extension.WorkErasure), so the extension takes the words out of what it
// keeps of the Work: its correlation keys and its attempts are for records
// that name one of those.
type WorkErasedParams struct {
	WorkID       string   `json:"work_id"`
	ScopeID      string   `json:"scope_id"`
	Keys         []Key    `json:"keys,omitempty"`
	ExecutionIDs []string `json:"execution_ids,omitempty"`
}

// WorkErasedResult names the keys, which no Work owns, of the Events the
// extension accepted that are about the Work, for the host to erase what those
// carry (extension.WorkEraser).
type WorkErasedResult struct {
	EventsOn []Key `json:"events_on,omitempty"`
}

// Extension is p as the public contract has it.
func (p WorkErasedParams) Extension() extension.WorkErasure {
	out := extension.WorkErasure{Work: domain.ID(p.WorkID), Scope: domain.ID(p.ScopeID)}
	for _, k := range p.Keys {
		out.Keys = append(out.Keys, k.Domain())
	}
	for _, id := range p.ExecutionIDs {
		out.Executions = append(out.Executions, domain.ID(id))
	}
	return out
}

// FromWorkErasure is e on the wire.
func FromWorkErasure(e extension.WorkErasure) WorkErasedParams {
	out := WorkErasedParams{WorkID: string(e.Work), ScopeID: string(e.Scope)}
	for _, k := range e.Keys {
		out.Keys = append(out.Keys, FromKey(k))
	}
	for _, id := range e.Executions {
		out.ExecutionIDs = append(out.ExecutionIDs, string(id))
	}
	return out
}

// Executors.

type ExecutorRunParams struct {
	Executor string     `json:"executor"`
	RunID    string     `json:"run_id"`
	Request  RunRequest `json:"request"`
	// State is the persisted recovery metadata for executor.recover and
	// executor.resume.
	State *Payload `json:"state,omitempty"`
}
type ExecutorRunResult struct {
	Handle string `json:"handle"`
}
type ExecutorWaitParams struct {
	Executor string `json:"executor"`
	Handle   string `json:"handle"`
}
type ExecutorTargetParams struct {
	Executor    string `json:"executor"`
	ExecutionID string `json:"execution_id,omitempty"`
	WorkID      string `json:"work_id,omitempty"`
	Epoch       uint64 `json:"epoch,omitempty"`
	Event       *Event `json:"event,omitempty"`
	// Tail is executor.live's and executor.continuity's limit: at most the last Tail bytes of each
	// output (all of it when not positive).
	Tail int64 `json:"tail,omitempty"`
}
type PersistRecoveryParams struct {
	RunID string  `json:"run_id"`
	State Payload `json:"state"`
}

// ExecutionAnsweredParams says the service a run's account is with has
// answered (extension.RunRequest.Answered).
type ExecutionAnsweredParams struct {
	RunID string `json:"run_id"`
}
type ResourceAcquireParams struct {
	RunID  string  `json:"run_id"`
	Mode   string  `json:"mode,omitempty"`
	Params Payload `json:"params"`
	// Files is extension.ResourceRequest.Files.
	Files []string `json:"files,omitempty"`
}
type ResourceLookupParams struct {
	RunID string `json:"run_id"`
	Ref   string `json:"ref"`
}
type ResourceResult struct {
	Resource Resource `json:"resource"`
	// Log is the provider's human-readable progress for this acquisition.
	Log string `json:"log,omitempty"`
	// SetupFailed carries extension.ErrResourceSetup: the resource exists
	// and is returned for inspection, but its setup failed.
	SetupFailed bool `json:"setup_failed,omitempty"`
}

// Namespaced KV: precondition batches, never interactive transactions.

type KVGetParams struct {
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
}

// KVEntry carries a value and its version: a digest of the value, so a
// later kv.commit can require that nothing changed in between.
type KVEntry struct {
	Key     string `json:"key"`
	Value   []byte `json:"value"`
	Version string `json:"version"`
}
type KVGetResult struct {
	Found bool    `json:"found"`
	Entry KVEntry `json:"entry"`
}

// KVListParams lists the entries under Prefix in lexical key order. With
// Paged the host answers a page of them (MaxKVPageBytes), those after the
// key After, and Next when there are more. Without it, as a caller that
// predates pages asks, the answer is every entry, and is refused when they
// don't fit one message.
type KVListParams struct {
	Namespace string `json:"namespace"`
	Prefix    string `json:"prefix,omitempty"`
	Paged     bool   `json:"paged,omitempty"`
	After     string `json:"after,omitempty"`
}

// KVListResult is a page of entries. Next, when set, is the After of the
// next page; a host that predates pages answers every entry and no Next.
type KVListResult struct {
	Entries []KVEntry `json:"entries"`
	Next    string    `json:"next,omitempty"`
}

// Page is the answer to p from every entry under its prefix, in key order.
func (p KVListParams) Page(entries []KVEntry) KVListResult {
	if !p.Paged {
		return KVListResult{Entries: entries}
	}
	from := sort.Search(len(entries), func(i int) bool { return entries[i].Key > p.After })
	if p.After == "" {
		from = 0
	}
	entries = entries[from:]
	size := 0
	for i, e := range entries {
		// A key byte is at most six once escaped, a value is base64, and
		// the rest is the version and the field names.
		size += 6*len(e.Key) + (len(e.Value)+2)/3*4 + 128
		if i > 0 && size > MaxKVPageBytes {
			return KVListResult{Entries: entries[:i], Next: entries[i-1].Key}
		}
	}
	return KVListResult{Entries: entries}
}

// KVCheck is a precondition: the key holds Version, or is absent.
type KVCheck struct {
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
	Version   string `json:"version,omitempty"`
	Absent    bool   `json:"absent,omitempty"`
}
type KVPut struct {
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
	Value     []byte `json:"value"`
}
type KVDelete struct {
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
}

// KVCommitParams is one atomic batch: the preconditions, the KV writes and
// the Events to accept (Emissions). A failed check applies nothing; a
// refused Emission (undeclared family, foreign namespace, bad schema or
// parent) refuses the whole batch. An Emission over its chain's causal
// bounds is refused alone (Refused, recorded by the host for the operator)
// and the rest of the batch commits, as an in-process extension's
// transaction may commit after inproc.ErrCausalLimit.
//
// Lease is the attempt's lease the batch is written under
// (storage.Guard.Lease): the host checks it in the batch's transaction, and
// one no longer held applies nothing and is CodeLeaseLost. A batch with a
// lease may be otherwise empty, which only asks whether it is held; a host
// that predates the field refuses that one as invalid, so a caller that
// asks first is never silently unfenced.
type KVCommitParams struct {
	Lease     *LeaseRef  `json:"lease,omitempty"`
	Checks    []KVCheck  `json:"checks,omitempty"`
	Puts      []KVPut    `json:"puts,omitempty"`
	Deletes   []KVDelete `json:"deletes,omitempty"`
	Emissions []Emission `json:"emissions,omitempty"`
	// Opened are the items the extension's operations made for Work, recorded
	// with the writes. One whose keys are outside the extension's source
	// namespace, or that is malformed, refuses the batch as an Emission does.
	// One that names Work or a scope the extension has no standing in is
	// refused alone (OpenedResult.Refused): the item was made whatever the host
	// may say of it, and the extension's own record of it must stand. A host
	// that predates the field ignores it.
	Opened []Opened `json:"opened,omitempty"`
}

// Opened is an item an operation made for a Work (extension.Opened).
type Opened struct {
	ID          string     `json:"id"`
	WorkID      string     `json:"work_id"`
	ExecutionID string     `json:"execution_id,omitempty"`
	Keys        []Key      `json:"keys,omitempty"`
	ScopeID     string     `json:"scope_id,omitempty"`
	Display     *Display   `json:"display,omitempty"`
	At          *time.Time `json:"at,omitempty"`
}

func FromOpened(o extension.Opened) Opened {
	out := Opened{ID: o.ID, WorkID: string(o.WorkID), ExecutionID: string(o.ExecutionID), Keys: fromKeys(o.Keys), ScopeID: string(o.ScopeID), Display: FromDisplay(o.Display)}
	if !o.At.IsZero() {
		out.At = &o.At
	}
	return out
}

func (o Opened) Extension() extension.Opened {
	out := extension.Opened{ID: o.ID, WorkID: domain.ID(o.WorkID), ExecutionID: domain.ID(o.ExecutionID), Keys: toKeys(o.Keys), ScopeID: domain.ID(o.ScopeID), Display: o.Display.Domain()}
	if o.At != nil {
		out.At = *o.At
	}
	return out
}

// Emission is an Event of one of the extension's own families that a
// transaction returns for the host to accept in its own transaction, with
// the batch's KV writes: a root Event of the scope when Parent is empty,
// else one derived from Parent, an accepted Event in the scope, bounded by
// its chain's causal limits. The host assigns the Event's ID
// (EmittedEventID), causation and execution; the source must be in the
// extension's namespace and the delivery ID set, which makes it
// idempotent.
type Emission struct {
	ScopeID string `json:"scope_id"`
	Parent  string `json:"parent,omitempty"`
	Event   Event  `json:"event"`
}

// KVCommitResult answers kv.commit: each Emission's outcome, and each Opened's,
// in order.
type KVCommitResult struct {
	Emissions []EmissionResult `json:"emissions,omitempty"`
	Opened    []OpenedResult   `json:"opened,omitempty"`
}

// OpenedResult is one Opened's outcome: Refused is the error code of a refusal
// that left the rest of the batch to commit (unauthorized), "" when the host
// keeps it.
type OpenedResult struct {
	Refused string `json:"refused,omitempty"`
}

// EmissionResult is one Emission's outcome: the accepted Event and whether
// this batch added it (false for one already accepted), or Refused, the
// error code of a refusal that left the rest of the batch to commit
// (causal_limit).
type EmissionResult struct {
	Event   AcceptedEvent `json:"event"`
	Added   bool          `json:"added"`
	Refused string        `json:"refused,omitempty"`
}

// EmittedEventID is the ID the host gives an Event an extension emits
// (event.accept or an Emission): a digest of its source and delivery ID,
// so emitting it again is the same Event.
func EmittedEventID(source, deliveryID string) string {
	sum := sha256.Sum256([]byte(source + "\x00" + deliveryID))
	return "ext/" + hex.EncodeToString(sum[:16])
}

// State reads.

// StateSequenceResult is what state.sequence answers: the latest accepted
// Event's sequence in the whole log, a cursor for state.events (0 for an
// empty log). It says how far the log reaches, not what is in it.
type StateSequenceResult struct {
	Sequence uint64 `json:"sequence"`
}

// StateParams are the arguments of the state reads. ID names the record
// read: a Work (state.work, and the Work whose Executions, Waits, pending
// input, retry or Events state.executions, state.waits, state.pending,
// state.retry and state.work_events read), an Execution (state.execution), an Event
// (state.event) or a Scope (state.scopes). After and Limit page
// state.events and state.work_events by sequence; Limit also caps a page
// of state.works. Source and DeliveryID are the delivery identity
// state.delivery reads an Event by.
//
// ScopeID and the fields after it select the Work state.works lists, as
// storage.WorkQuery does (WorksParams, Query): the host reads them through
// its indexes, so a page costs the Work it selects, not every Work ever
// made. Correlation selects the one Work that owns a key, and KeyPrefix
// those owning one that begins with it. A host that predates a field ignores it and lists more, never less, so a reader keeps
// only what its query matches (storage.SelectWorks).
//
// state.events takes Correlation, Type, Source and Scopes, which narrow each
// other: the Events carrying a key, of a type, of a source (the Event's own,
// whatever its key's), and accepted into one of these scopes. A scope that
// isn't the extension's own selects nothing, and nor does an empty list: only
// nil asks for every scope it has. A host that predates one of these ignores
// it and sends more, so here too a reader keeps only what it asked for
// (storage.EventQuery.Matches).
//
// With Paged, state.events and state.work_events answer an EventsPage and
// state.works a WorksPage: at most Limit rows (zero is as many as a page
// holds), bounded by their size too, and where to go on from when there may
// be more. Without it, as a caller that predates these pages asks, the answer
// is an array that is short of its Limit only at the end, refused when it
// doesn't fit one message. A host that predates them answers that array to
// either, which both types read as a page with no Next.
//
// With Paged, state.executions answers an ExecutionsPage of the Work's
// attempts by number: at most Limit of them (zero is all) after the one
// numbered After (zero is none), in Order, a storage.ExecutionOrder by
// attempt ("" is first to last). Without it, as a caller that predates pages
// asks, the answer is an array of every attempt, refused when they don't fit
// one message. A host that predates it answers that array to either, which
// ExecutionsPage reads as every attempt.
type StateParams struct {
	ID      string `json:"id,omitempty"`
	ScopeID string `json:"scope_id,omitempty"`
	After   uint64 `json:"after,omitempty"`
	Limit   int    `json:"limit,omitempty"`

	States       []string    `json:"states,omitempty"`
	Kind         string      `json:"kind,omitempty"`
	ParentID     string      `json:"parent_id,omitempty"`
	Sources      []string    `json:"sources,omitempty"`
	Executor     string      `json:"executor,omitempty"`
	Correlation  *Key        `json:"correlation,omitempty"`
	UpdatedSince *time.Time  `json:"updated_since,omitempty"`
	Order        string      `json:"order,omitempty"`
	Cursor       *WorkCursor `json:"cursor,omitempty"`
	KeyPrefix    *Key        `json:"key_prefix,omitempty"`

	Source     string `json:"source,omitempty"`
	DeliveryID string `json:"delivery_id,omitempty"`

	Type   string   `json:"type,omitempty"`
	Scopes []string `json:"scopes,omitzero"`

	Paged bool `json:"paged,omitempty"`
}

// ExecutionsPage is what state.executions answers a caller that asks for
// pages. Next, when set, says that the page stopped short of what was asked
// for (MaxExecutionsPage, MaxExecutionsPageBytes), and is the After of the
// next.
type ExecutionsPage struct {
	Executions []Execution `json:"executions"`
	Next       uint32      `json:"next,omitempty"`
}

// UnmarshalJSON also reads the bare array of every attempt that a host from
// before pages answers, whatever it was asked for: in no order, with those
// up to After among them, and with no Next.
func (p *ExecutionsPage) UnmarshalJSON(raw []byte) error {
	*p = ExecutionsPage{}
	if bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) {
		return json.Unmarshal(raw, &p.Executions)
	}
	type page ExecutionsPage
	return json.Unmarshal(raw, (*page)(p))
}

// ExecutionsParams is the paged state.executions request for q, a query for
// one Work's attempts by number and by nothing else
// (storage.ExecutionQuery.ByAttemptAlone).
func ExecutionsParams(q storage.ExecutionQuery) StateParams {
	p := StateParams{ID: string(q.WorkID), Paged: true, Limit: max(q.Limit, 0), Order: string(q.Order)}
	if q.After != nil {
		p.After = uint64(q.After.Attempt)
	}
	return p
}

// executionsRead is the most attempts ExecutionsPage reads at a time, so a
// page of long ones doesn't read many it has no room for.
const executionsRead = 100

// ExecutionsPage is the answer to p, a paged state.executions request for
// work's attempts, from read (storage.Tx.QueryExecutions). It reads the
// attempts it answers and at most executionsRead more. An order that isn't by
// attempt, or a negative limit, is invalid.
func (p StateParams) ExecutionsPage(work domain.ID, read func(storage.ExecutionQuery) ([]domain.Execution, error)) (ExecutionsPage, error) {
	page := ExecutionsPage{Executions: []Execution{}}
	q := storage.ExecutionQuery{WorkID: work, Order: storage.ExecutionOrder(p.Order)}
	if q.Order == "" {
		q.Order = storage.ExecutionAttempt
	}
	if !q.ByAttemptAlone() || p.Limit < 0 {
		return page, storage.ErrInvalid
	}
	if p.After > 0 {
		q.After = &storage.ExecutionKey{Attempt: uint32(min(p.After, math.MaxUint32))}
	}
	most := MaxExecutionsPage
	if p.Limit > 0 && p.Limit <= most {
		most = p.Limit
	}
	size := 0
	for len(page.Executions) < most {
		q.Limit = min(executionsRead, most-len(page.Executions))
		xs, err := read(q)
		if err != nil {
			return page, err
		}
		for _, x := range xs {
			wire := FromExecution(x)
			b, err := json.Marshal(wire)
			if err != nil {
				return page, err
			}
			if size += len(b) + 1; size > MaxExecutionsPageBytes && len(page.Executions) > 0 {
				page.Next = page.Executions[len(page.Executions)-1].Attempt
				return page, nil
			}
			page.Executions = append(page.Executions, wire)
		}
		if len(xs) < q.Limit {
			return page, nil
		}
		last := storage.KeyOf(xs[len(xs)-1])
		q.After = &last
	}
	if most != p.Limit {
		page.Next = page.Executions[len(page.Executions)-1].Attempt
	}
	return page, nil
}

// EventsPage is what state.events and state.work_events answer a caller that
// asks for pages. Next, when set, is the After of the next page: there may be
// more Events, whether this page stopped at its Limit, at MaxEventsPage or at
// MaxStatePageBytes. None means that these are the last.
type EventsPage struct {
	Events []AcceptedEvent `json:"events"`
	Next   uint64          `json:"next,omitempty"`
}

// UnmarshalJSON also reads the bare array that a host from before these pages
// answers. It has no Next, so its reader goes on after a full one, as it did.
func (p *EventsPage) UnmarshalJSON(raw []byte) error {
	*p = EventsPage{}
	if isArray(raw) {
		return json.Unmarshal(raw, &p.Events)
	}
	type page EventsPage
	return json.Unmarshal(raw, (*page)(p))
}

// WorksPage is what state.works answers a caller that asks for pages. Next,
// when set, is the Cursor of the next page, as EventsPage's Next is.
type WorksPage struct {
	Works []Work      `json:"works"`
	Next  *WorkCursor `json:"next,omitempty"`
}

// UnmarshalJSON also reads the bare array that a host from before these pages
// answers, as EventsPage's does.
func (p *WorksPage) UnmarshalJSON(raw []byte) error {
	*p = WorksPage{}
	if isArray(raw) {
		return json.Unmarshal(raw, &p.Works)
	}
	type page WorksPage
	return json.Unmarshal(raw, (*page)(p))
}

func isArray(raw []byte) bool { return bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) }

// EventsPage is the answer to p, a paged state.events or state.work_events
// request, from read: the Events p selects after a sequence, at most limit of
// them, and fewer only at the end.
func (p StateParams) EventsPage(read func(after uint64, limit int) ([]AcceptedEvent, error)) (EventsPage, error) {
	page := EventsPage{Events: []AcceptedEvent{}}
	most := MaxEventsPage
	if p.Limit > 0 {
		most = min(p.Limit, most)
	}
	last, filled := p.After, pageFill{}
	for len(page.Events) < most {
		limit := filled.read(most - len(page.Events))
		events, err := read(last, limit)
		if err != nil {
			return page, err
		}
		for _, e := range events {
			fits, err := filled.add(e)
			if err != nil {
				return page, err
			}
			if !fits {
				page.Next = last
				return page, nil
			}
			page.Events, last = append(page.Events, e), e.Sequence
		}
		if len(events) < limit {
			return page, nil
		}
	}
	page.Next = last
	return page, nil
}

// WorksPage is the answer to p, a paged state.works request, from read
// (storage.Tx.QueryWorks, over the Work its caller may read). It refuses what
// Query does.
func (p StateParams) WorksPage(read func(storage.WorkQuery) ([]domain.Work, error)) (WorksPage, error) {
	page := WorksPage{Works: []Work{}}
	q, _, err := p.Query()
	if err != nil {
		return page, err
	}
	most := MaxWorksPage
	if q.Limit > 0 {
		most = q.Limit
	}
	next := func() *WorkCursor { return &WorkCursor{At: q.After.At, ID: string(q.After.ID)} }
	filled := pageFill{}
	for len(page.Works) < most {
		q.Limit = filled.read(most - len(page.Works))
		works, err := read(q)
		if err != nil {
			return page, err
		}
		for _, w := range works {
			wire := FromWork(w)
			fits, err := filled.add(wire)
			if err != nil {
				return page, err
			}
			if !fits {
				page.Next = next()
				return page, nil
			}
			key := q.Order.Key(w)
			page.Works, q.After = append(page.Works, wire), &key
		}
		if len(works) < q.Limit {
			return page, nil
		}
	}
	page.Next = next()
	return page, nil
}

// pageFill is how much of a page's MaxStatePageBytes its rows take up.
type pageFill struct{ rows, size int }

// firstRead is the most rows a page is started with, before there is any
// telling how large they are.
const firstRead = 100

// read is how many rows to read next for a page with room for at most more
// than it has: about as many as fit, going by those it holds, so a page of
// large ones doesn't read many it has no room for, and one of small ones
// takes two reads.
func (f pageFill) read(more int) int {
	if f.rows == 0 {
		return min(more, firstRead)
	}
	return min(more, max(0, MaxStatePageBytes-f.size)/(f.size/f.rows)+1)
}

// add counts row as it is sent, or says that it doesn't fit and starts the
// next page. The first always fits, so one larger than a page has it to
// itself.
func (f *pageFill) add(row any) (bool, error) {
	b, err := json.Marshal(row)
	if err != nil {
		return false, err
	}
	size := f.size + len(b) + 1
	if f.rows > 0 && size > MaxStatePageBytes {
		return false, nil
	}
	f.rows, f.size = f.rows+1, size
	return true, nil
}

// MaxEventsPage is the most Events one state.events or state.work_events
// page holds.
const MaxEventsPage = 1000

// MaxWorksPage is the most Work one state.works page holds. A Limit of
// zero asks for every Work the query selects, as hosts before pages
// answered, unless the request is Paged.
const MaxWorksPage = 1000

// WorkCursor is a Work's position in a state.works Order
// (storage.WorkKey): the next page starts strictly after it.
type WorkCursor struct {
	At time.Time `json:"at"`
	ID string    `json:"id"`
}

var workStates = []domain.WorkState{domain.WorkReady, domain.WorkRunning, domain.WorkWaiting, domain.WorkCompleted, domain.WorkFailed, domain.WorkCancelled}

// WorksParams is the state.works request for q, or for the Work owning
// correlation when it is set.
func WorksParams(q storage.WorkQuery, correlation *domain.CorrelationKey) StateParams {
	p := StateParams{ScopeID: string(q.ScopeID), Limit: q.Limit, Kind: q.Kind, ParentID: string(q.ParentID), Sources: q.Sources, Executor: q.Executor, Order: string(q.Order)}
	for _, s := range q.States {
		p.States = append(p.States, string(s))
	}
	if correlation != nil {
		k := fromKey(*correlation)
		p.Correlation = &k
	}
	if q.KeyPrefix != (domain.CorrelationKey{}) {
		k := fromKey(q.KeyPrefix)
		p.KeyPrefix = &k
	}
	if !q.UpdatedSince.IsZero() {
		since := q.UpdatedSince
		p.UpdatedSince = &since
	}
	if q.After != nil {
		p.Cursor = &WorkCursor{At: q.After.At, ID: string(q.After.ID)}
	}
	return p
}

// Query is the storage.WorkQuery a state.works request selects, and the
// correlation key it names, if any. An unknown state or order, or a
// negative limit, is invalid; a Limit above MaxWorksPage is MaxWorksPage.
// Within is left for the host to set from the reader's authority.
func (p StateParams) Query() (storage.WorkQuery, *domain.CorrelationKey, error) {
	q := storage.WorkQuery{ScopeID: domain.ID(p.ScopeID), Kind: p.Kind, ParentID: domain.ID(p.ParentID), Sources: p.Sources, Executor: p.Executor, Order: storage.WorkOrder(p.Order), Limit: min(p.Limit, MaxWorksPage)}
	if !q.Order.Valid() || p.Limit < 0 {
		return storage.WorkQuery{}, nil, storage.ErrInvalid
	}
	for _, s := range p.States {
		state := domain.WorkState(s)
		if !slices.Contains(workStates, state) {
			return storage.WorkQuery{}, nil, storage.ErrInvalid
		}
		q.States = append(q.States, state)
	}
	if p.UpdatedSince != nil {
		q.UpdatedSince = *p.UpdatedSince
	}
	if p.KeyPrefix != nil {
		q.KeyPrefix = domain.CorrelationKey{Source: p.KeyPrefix.Source, ExternalID: p.KeyPrefix.ExternalID}
	}
	if p.Cursor != nil {
		q.After = &storage.WorkKey{At: p.Cursor.At, ID: domain.ID(p.Cursor.ID)}
	}
	var k *domain.CorrelationKey
	if p.Correlation != nil {
		key := domain.CorrelationKey{Source: p.Correlation.Source, ExternalID: p.Correlation.ExternalID}
		k = &key
	}
	return q, k, nil
}

// Derived events and control.

// EventAcceptParams accepts one Event derived from Parent, an accepted Event
// of a scope the extension is configured in. The host applies the declared
// family, own source namespace, payload schema, causal depth and rate
// checks, and commits Checks/Records atomically with the Event. A subprocess
// never mints a causal root outside ingress.
type EventAcceptParams struct {
	ScopeID string     `json:"scope_id"`
	Parent  string     `json:"parent"`
	Event   Event      `json:"event"`
	Checks  []KVCheck  `json:"checks,omitempty"`
	Records []KVPut    `json:"records,omitempty"`
	Deletes []KVDelete `json:"deletes,omitempty"`
}
type EventAcceptResult struct {
	Event AcceptedEvent `json:"event"`
	Added bool          `json:"added"`
}
type TimerArmParams struct {
	ScopeID  string          `json:"scope_id"`
	Timer    Timer           `json:"timer"`
	Expected uint64          `json:"expected"`
	Kind     string          `json:"kind"`
	Spec     json.RawMessage `json:"spec"`
}
type TimerCancelParams struct {
	ID       string `json:"id"`
	Expected uint64 `json:"expected"`
}
type WorkCancelParams struct {
	WorkID   string `json:"work_id"`
	Expected uint64 `json:"expected"`
	Reason   string `json:"reason"`
	Key      string `json:"key"`
}
type WorkCancelResult struct {
	EventID string `json:"event_id"`
}

// WaitProgressParams set the progress line of a Work's active Wait, which
// one of the extension's own operations declared; "" clears it.
type WaitProgressParams struct {
	WorkID   string `json:"work_id"`
	Progress string `json:"progress"`
}

// ActionSubmitParams invoke an action for a person the extension
// identified on its own surface (extension.ActRequest). The caller is
// {kind: the extension's name, id: caller}. An empty provider is the one
// provider offering the action on the target; key makes it idempotent.
type ActionSubmitParams struct {
	ScopeID  string `json:"scope_id"`
	WorkID   string `json:"work_id,omitempty"`
	Provider string `json:"provider,omitempty"`
	Action   string `json:"action"`
	Input    string `json:"input,omitempty"`
	Caller   string `json:"caller"`
	Key      string `json:"key"`
}

// ActionListParams list the actions every provider offers now on a scope,
// or on Work in it (extension.ActionOffer), for the extension to show on its
// own surface.
type ActionListParams struct {
	ScopeID string `json:"scope_id"`
	WorkID  string `json:"work_id,omitempty"`
}

// ActionOffer is one listed action and the provider offering it.
type ActionOffer struct {
	Provider string   `json:"provider"`
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Prompt   string   `json:"prompt,omitempty"`
	Choices  []string `json:"choices,omitempty"`
	Detail   string   `json:"detail,omitempty"`
	Awaited  bool     `json:"awaited,omitempty"`
}

// RequestListParams list the requests every provider reports on Work in a
// scope (extension.RequestOffer), for the extension to show on its own
// surface.
type RequestListParams struct {
	ScopeID string `json:"scope_id"`
	WorkID  string `json:"work_id"`
}

// RequestOffer is one listed request and the provider reporting it.
type RequestOffer struct {
	Provider string `json:"provider"`
	Request
}

// RequestListResult is what request.list answers.
type RequestListResult struct {
	Requests []RequestOffer `json:"requests"`
}

// ActionListResult is what action.list answers.
type ActionListResult struct {
	Actions []ActionOffer `json:"actions"`
}

// ActionSubmitResult is the accepted action's Event and the provider's
// message for the person (extension.ActResult).
type ActionSubmitResult struct {
	Event   AcceptedEvent `json:"event"`
	Added   bool          `json:"added"`
	Message string        `json:"message,omitempty"`
}

// Artifacts and secrets.

type ArtifactCreateParams struct {
	MediaType string `json:"media_type"`
}
type ArtifactCreateResult struct {
	Writer string `json:"writer"`
}
type ArtifactWriteParams struct {
	Writer string `json:"writer"`
	Chunk  []byte `json:"chunk"`
}
type ArtifactTarget struct {
	Writer string `json:"writer"`
}

// ArtifactReadParams reads up to Length bytes (at most MaxChunkBytes) of
// committed content from Offset. The host serves content the extension may
// read and refuses any other as unauthorized: a file a toolbelt call it is
// serving names (extension.CallFiles), only while it serves that call.
// Artifact is the ref as the call gave it; one that doesn't match the
// stored content is refused as invalid.
type ArtifactReadParams struct {
	Artifact ArtifactRef `json:"artifact"`
	Offset   int64       `json:"offset"`
	Length   int         `json:"length"`
}

// ArtifactReadResult is the content read and whether it reaches the end.
// The host checks the content against its digest as it reads, so a read
// that reaches the end proves everything read before it; content that
// doesn't match is refused rather than answered.
type ArtifactReadResult struct {
	Chunk []byte `json:"chunk"`
	EOF   bool   `json:"eof"`
}

// SecretResolveParams resolves secret names bound to one of the
// extension's entries in a configured scope: the entry's selected secret
// names, or, with Connection set, the secret names of that connection when
// an entry of the extension in the scope names it (07-03), or a binding in
// the scope names it and it is of one of the extension's connection types,
// or, with Binding set, the secret names a binding in the scope selects
// when its executor is one of the extension's own (what each of that
// binding's runs is given, for the executor's doctor check of its
// credential). Connection and Binding are not both set.
type SecretResolveParams struct {
	ScopeID    string `json:"scope_id"`
	Connection string `json:"connection,omitempty"`
	Binding    string `json:"binding,omitempty"`
	// ProbeGrant is the grant probe.serve carried, for the secrets of the
	// connection that probe runs through or, with no Connection, those an
	// operator gave the run. It ends with the run.
	ProbeGrant string `json:"probe_grant,omitempty"`
	// Delivery says the values are what a webhook delivery is checked
	// against, so the host may answer with what it resolved up to a minute
	// ago (extension.WithDeliveryCheck). Without it the host resolves them
	// now. It goes with neither Binding nor ProbeGrant.
	Delivery bool     `json:"delivery,omitempty"`
	Names    []string `json:"names"`
}
type SecretResolveResult struct {
	Values map[string]string `json:"values"`
}

// SecretUnresolvedParams asks which secrets a binding in a configured scope
// selects for its runs, with the named grants it offers applied, don't
// resolve now, when one of the extension's own route handlers serves a route
// of the scope that binds it: whether a Work the extension starts on that
// binding could run. Only names and safe codes come back, never values.
type SecretUnresolvedParams struct {
	ScopeID string   `json:"scope_id"`
	Binding string   `json:"binding"`
	Grants  []string `json:"grants,omitempty"`
}
type UnresolvedSecret struct {
	Name string `json:"name"`
	Code string `json:"code"`
}
type SecretUnresolvedResult struct {
	Secrets []UnresolvedSecret `json:"secrets"`
}

// SecretKeepParams stores or replaces a secret the extension keeps for itself
// (extension.KeptSecrets), in the daemon's secret store. A name somebody else
// stored is refused as conflict.
type SecretKeepParams struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// SecretKeptParams reads or drops one the extension keeps.
type SecretKeptParams struct {
	Name string `json:"name"`
}
type SecretKeptResult struct {
	Value string `json:"value"`
}

func FromUnresolvedSecrets(in []extension.UnresolvedSecret) []UnresolvedSecret {
	out := make([]UnresolvedSecret, 0, len(in))
	for _, s := range in {
		out = append(out, UnresolvedSecret{Name: s.Name, Code: s.Code})
	}
	return out
}

func (r SecretUnresolvedResult) Extension() []extension.UnresolvedSecret {
	out := make([]extension.UnresolvedSecret, 0, len(r.Secrets))
	for _, s := range r.Secrets {
		out = append(out, extension.UnresolvedSecret{Name: s.Name, Code: s.Code})
	}
	return out
}

// Background tasks and checks.

type TaskRunParams struct {
	Task string `json:"task"`
}

// MaxTaskSleep is the longest a task may hand its waiting back for. A task
// asking for longer, or naming only what wakes it, is still run by then, so a
// bug in a package can't stop its task for ever.
const MaxTaskSleep = time.Hour

// TaskRunResult is what a task says about its next run. Empty, or absent from
// an older package, the task keeps its declared interval.
type TaskRunResult struct {
	// NextRunAt is when the task next has something to do. The host doesn't
	// call it before then, unless Wake says otherwise, and calls it by
	// MaxTaskSleep from now whatever it says.
	NextRunAt *time.Time `json:"next_run_at,omitempty"`
	// Wake is what ends the wait early. Alone, it waits up to MaxTaskSleep.
	Wake *TaskWake `json:"wake,omitempty"`
	// Idle says the task has nothing to do at any time: only the package
	// (task.wake) or the host (a configuration or secret change, a package
	// restart) runs it, and the host by MaxTaskSleep. It names no time, so a
	// stopped daemon owes it nothing.
	Idle bool `json:"idle,omitempty"`
}

// Sleeps says whether the result hands the task's waiting to the host.
func (r TaskRunResult) Sleeps() bool { return r.NextRunAt != nil || r.Wake != nil || r.Idle }

// TaskWake is what runs a sleeping task before its time. The host only
// watches what the package may read: its configured scopes and its own Work
// kinds.
type TaskWake struct {
	// Families are Event types; the task runs once after one is accepted.
	Families []string `json:"families,omitempty"`
	// Work runs the task when Work the package can read, or one of its
	// attempts, changes.
	Work bool `json:"work,omitempty"`
}

// MaxTaskWakeFamilies bounds the Event types one result may name.
const MaxTaskWakeFamilies = 32

// maxTaskWakeFamily bounds one named Event type, in bytes.
const maxTaskWakeFamily = 256

// Validate refuses a result the host can't honour.
func (r TaskRunResult) Validate() error {
	if r.NextRunAt != nil && r.NextRunAt.IsZero() {
		return errors.New("next_run_at is the zero time")
	}
	if r.Idle && r.NextRunAt != nil {
		return errors.New("idle names a next_run_at")
	}
	if r.Wake == nil {
		return nil
	}
	if len(r.Wake.Families) == 0 && !r.Wake.Work {
		return errors.New("wake names nothing")
	}
	if len(r.Wake.Families) > MaxTaskWakeFamilies {
		return fmt.Errorf("wake names more than %d families", MaxTaskWakeFamilies)
	}
	for _, f := range r.Wake.Families {
		if f == "" || len(f) > maxTaskWakeFamily {
			return fmt.Errorf("wake family %q is not an Event type", f)
		}
	}
	return nil
}

// TaskWakeParams asks the host to run one of the package's own tasks on its
// next pass: the package made work for it that no Event or Work change shows.
type TaskWakeParams struct {
	Task string `json:"task"`
}
type CheckRunParams struct {
	Check string `json:"check"`
	Deep  bool   `json:"deep,omitempty"`
	// Config is the read-only view of the configuration the check reads.
	Config CheckConfig `json:"config"`
}

// CheckRunResult is one check's outcome. Status, when set, is ok, info,
// warn or fail, with a stable Code and Items listed under the check; unset,
// OK alone decides (ok, or warn with code extension_check_failed). Data is
// what the check found for a program to read, under a schema of the
// extension's own: the host hands it to doctor's caller as it is, to
// anyone who may run doctor, so it never carries a secret.
type CheckRunResult struct {
	OK     bool     `json:"ok"`
	Detail string   `json:"detail,omitempty"`
	Status string   `json:"status,omitempty"`
	Code   string   `json:"code,omitempty"`
	Items  []string `json:"items,omitempty"`
	Data   *Payload `json:"data,omitempty"`
}

// CheckConfig is the read-only view of the current configuration a check
// reads: each enabled scope that uses the extension (an entry of its types,
// a route on its handlers, a binding granted its operations, naming its
// connections, or on its executors or resource providers), with that
// scope's routes and bindings, and the connections of the extension's own
// types they name. It carries names and non-secret config, never secret
// values or reference text. Dir is the config file's directory, against
// which relative paths in it resolve.
type CheckConfig struct {
	Dir         string            `json:"dir,omitempty"`
	Scopes      []CheckScope      `json:"scopes,omitempty"`
	Connections []CheckConnection `json:"connections,omitempty"`
	// Tunnel is the webhook tunnel, when its type is one the extension
	// declares; nil otherwise.
	Tunnel *CheckTunnel `json:"tunnel,omitempty"`
	// Webhooks says the daemon has a webhook listener: settings.webhooks, or
	// serve's flags over it. Without one nothing a service only pushes arrives.
	Webhooks bool `json:"webhooks,omitempty"`
	// Playbooks are the names of the host's playbooks: what its packages
	// declare, which an executor's binding may start its turns on.
	Playbooks []string `json:"playbooks,omitempty"`
}

// CheckScope is one scope in a CheckConfig. Entries are the scope's entries
// of the extension's own types.
type CheckScope struct {
	ID       string         `json:"id"`
	Entries  []CheckEntry   `json:"entries,omitempty"`
	Routes   []CheckRoute   `json:"routes,omitempty"`
	Bindings []CheckBinding `json:"bindings,omitempty"`
}
type CheckEntry struct {
	Name       string          `json:"name"`
	Type       string          `json:"type"`
	Connection string          `json:"connection,omitempty"`
	Config     json.RawMessage `json:"config,omitempty"`
	// SecretNames are the names the entry selects, never their values.
	SecretNames []string `json:"secret_names,omitempty"`
	// Inherited is as CheckRoute.Inherited.
	Inherited bool `json:"inherited,omitempty"`
}

// CheckRoute is one route, in the order the scope tries them. Config is its
// handler's config, given only to the extension that declares the handler.
type CheckRoute struct {
	Name    string          `json:"name"`
	Handler string          `json:"handler"`
	Binding string          `json:"binding"`
	Config  json.RawMessage `json:"config,omitempty"`
	// Inherited says the scope takes the route from an ancestor as it is, so a
	// check can report what is wrong with it once, where it is written.
	Inherited bool `json:"inherited,omitempty"`
}

// CheckBinding is one binding. Toolbelt is its executor's toolbelt
// capability (none, cli, mcp or sdk; empty when the executor is not
// registered). Resource is its workspace provider and that provider's
// config. Isolation is how its executor is confined: "sandbox" (a process
// sandbox), "container", or empty when it runs unconfined on the host.
// Config is the binding's executor config, given only to the extension
// whose executor it names.
type CheckBinding struct {
	Name       string          `json:"name"`
	Executor   string          `json:"executor"`
	Config     json.RawMessage `json:"config,omitempty"`
	Toolbelt   string          `json:"toolbelt,omitempty"`
	Operations []string        `json:"operations,omitempty"`
	// OfferedOperations are those its grants add for a Work that took one,
	// which Operations leaves out.
	OfferedOperations []string `json:"offered_operations,omitempty"`
	Connection        string   `json:"connection,omitempty"`
	// SecretNames are the secret names the binding selects, never their
	// values, given (like Config) only to the extension whose executor it
	// names, which resolves them with secret.resolve and Binding.
	SecretNames []string `json:"secret_names,omitempty"`
	// PassEnv are the names of the host variables the binding's runs see,
	// never their values, given as SecretNames are.
	PassEnv   []string       `json:"pass_env,omitempty"`
	Resource  *CheckResource `json:"resource,omitempty"`
	Isolation string         `json:"isolation,omitempty"`
	// Access is the binding's access config for the extension checked.
	Access json.RawMessage `json:"access,omitempty"`
	// Sandbox is the binding's sandbox, when its provider is one the
	// extension declares (manifest sandboxes).
	Sandbox *CheckSandbox `json:"sandbox,omitempty"`
	// Container is the binding's container, when its provider is one the
	// extension declares (manifest containers).
	Container *CheckContainer `json:"container,omitempty"`
	// Probe is the command that shows the binding's executor is installed
	// (extension.VersionProber), given with Container when the executor
	// declares version_probe and the provider declares containers[].probe,
	// so the container provider's check runs it in the binding's image.
	Probe *Probe `json:"probe,omitempty"`
	// Probed says, in every extension's view, that the binding's container
	// provider runs its executor's version probe where the binding runs
	// (containers[].probe), so the executor's own check can leave it to
	// that provider. A container binding without it is one nothing tests
	// where it runs; its program still isn't the host's.
	Probed bool `json:"probed,omitempty"`
	// Grants are the binding grants that select secrets, for an extension that
	// owns the executor: each with the config and secrets of a run that took
	// it alone.
	Grants []CheckBindingGrant `json:"grants,omitempty"`
	// Inherited is as CheckRoute.Inherited.
	Inherited bool `json:"inherited,omitempty"`
	// TimeoutSeconds is how long the host lets one turn of the binding run:
	// its own timeout_seconds, else settings.timeout_seconds.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

// CheckBindingGrant is a binding as a Work that took one grant runs it.
type CheckBindingGrant struct {
	Name        string          `json:"name"`
	Config      json.RawMessage `json:"config,omitempty"`
	SecretNames []string        `json:"secret_names,omitempty"`
}

// Probe is an executor's version probe: the argv to run and the variables
// it runs with in a container (extension.VersionProber).
type Probe struct {
	Argv []string `json:"argv"`
	Env  []string `json:"env,omitempty"`
}

// CheckContainer is a binding's container provider and its whole config.
type CheckContainer struct {
	Provider string          `json:"provider"`
	Config   json.RawMessage `json:"config,omitempty"`
}

// CheckTunnel is the tunnel the host runs (or, offline, would run) when its
// type is one the extension declares (manifest tunnels): settings.webhooks,
// or serve's flags over it, with the tunnel's config as the operator wrote
// it (settings.webhooks.tunnel.config).
type CheckTunnel struct {
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config,omitempty"`
}

// CheckSandbox is a binding's sandbox provider and its config.
type CheckSandbox struct {
	Provider string          `json:"provider"`
	Config   json.RawMessage `json:"config,omitempty"`
}

// CheckBinding.Isolation values.
const (
	IsolationSandbox   = "sandbox"
	IsolationContainer = "container"
)

type CheckResource struct {
	Provider string          `json:"provider"`
	Config   json.RawMessage `json:"config,omitempty"`
}

// CheckConnection is a connection of one of the extension's own types:
// its config, without secret references.
type CheckConnection struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config,omitempty"`
}
