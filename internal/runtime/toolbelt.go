package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/storage"
)

const (
	tokenNamespace   = "core.toolbelt.tokens"
	tokenIDNamespace = "core.toolbelt.token_ids"
	requestNamespace = "core.toolbelt.requests"
)

// ErrRequestConflict reports a reused toolbelt request ID with a different body.
var ErrRequestConflict = errors.New("toolbelt request identity reused with different input")

// AuthorityCheck is the current-ceiling question asked before every call. The
// binding and generation are pinned by the attempt; config answers whether the
// operation is still enabled and within the scope ceiling. It can only narrow.
type AuthorityCheck struct {
	ScopeID, WorkID, ExecutionID domain.ID
	Binding, Generation          string
	Operation                    string
	// WorkKind is, for create_work, the kind of child Work asked for; the
	// ceiling must still grant the binding that kind.
	WorkKind string
}

// ToolbeltGrant is the pinned operation/event allowlist for one new token,
// and the connection the attempt's binding names ("" for none), which the
// token's authority carries to operation handlers.
type ToolbeltGrant struct {
	Operations, EventTypes []string
	Connection             string
	// WorkKinds are the kinds of child Work the binding may ask for.
	WorkKinds []extension.WorkKind
	// Resource is the workspace resource the binding declares, or nil
	// (extension.Authority.Resource).
	Resource *extension.BindingResource
	// Resources are what the binding grants besides, made only when asked for.
	Resources []extension.ResourceGrant
}

// RefusalConfigDrift classifies a refused call whose operation the
// binding's own playbook declares: the grant lags what the playbook uses,
// so the operator's configuration needs the fix, not the agent.
const RefusalConfigDrift = "config_drift"

// The other toolbelt.refusal values: which authority check refused a call
// whose credential is genuine, so a refusal's record says whether the
// caller reached outside its grant or its authority lapsed under it.
const (
	// RefusalLeaseLost: the execution's lease lapsed or moved to a newer
	// epoch (a host that stalled or slept past the lease, then recovery),
	// so the segment the token was issued to no longer holds the Work.
	RefusalLeaseLost = "lease_lost"
	// RefusalTokenEnded: the token was revoked (its segment ended, or
	// recovery superseded it with a newer epoch's) or is past its expiry.
	RefusalTokenEnded = "token_ended"
	// RefusalNotRunning: the execution or its Work is no longer running.
	RefusalNotRunning = "not_running"
	// RefusalNotGranted: the token's grant, or the current ceiling, doesn't
	// cover the operation, or the call names another execution's Work.
	RefusalNotGranted = "not_granted"
)

// unauthorized is extension.ErrUnauthorized with the check that refused
// (a Refusal* reason) for the call's toolbelt.rejected record. Callers see
// only ErrUnauthorized.
type unauthorized string

func (u unauthorized) Error() string { return extension.ErrUnauthorized.Error() }
func (u unauthorized) Unwrap() error { return extension.ErrUnauthorized }

// recovering is extension.ErrAuthorityRecovering with the check that
// refused (RefusalLeaseLost or RefusalTokenEnded): a call refused before it
// ran whose execution recovery is adopting, or has adopted, with fresh
// authority.
type recovering string

func (r recovering) Error() string { return extension.ErrAuthorityRecovering.Error() }
func (r recovering) Unwrap() error { return extension.ErrAuthorityRecovering }

// refusalReason is the Refusal* reason an unauthorized refusal carries, or
// "".
func refusalReason(err error) string {
	var u unauthorized
	if errors.As(err, &u) {
		return string(u)
	}
	var r recovering
	if errors.As(err, &r) {
		return string(r)
	}
	if errors.Is(err, storage.ErrLeaseLost) {
		return RefusalLeaseLost
	}
	return ""
}

// extensionError is an error an extension answered a call with, from its
// operation's handler or plan. It is about what was asked for, so not found
// in it says nothing of the caller's authority.
type extensionError struct{ err error }

func (e extensionError) Error() string { return e.err.Error() }
func (e extensionError) Unwrap() error { return e.err }

// authorityGone reports whether err is one of the toolbelt's own reads
// finding no record of what the caller's authority rests on, rather than an
// extension (an operation's or a gate's) finding nothing.
func authorityGone(err error) bool {
	return errors.Is(err, storage.ErrNotFound) && !errors.As(err, new(extensionError)) && !errors.As(err, new(*extension.GateRefusal))
}

type ToolbeltOptions struct {
	CausalLimits CausalLimits
	// Grant selects the pinned allowlist from trusted config when the scheduler
	// issues a token. A nil Grant issues tokens with no operations.
	Grant func(context.Context, AttemptState) (ToolbeltGrant, error)
	// Authorize enforces current scope/ancestor ceiling and enabled state. It is
	// called outside storage transactions; a nil Authorize permits the pinned grant.
	Authorize func(context.Context, AuthorityCheck) error
	// Access is what current config lets the binding use of what an extension,
	// by registration name, reaches (extension.Authority.Access); nil for no
	// more than the binding's scope says. It is called outside storage
	// transactions as an operation of the extension's is called, and its
	// error refuses the call. A nil Access gives every binding none.
	Access func(check AuthorityCheck, owner string) (json.RawMessage, error)
	// Served records the secret values each execution was served by an
	// operation with a secret output (extension.Operation.SecretOutput),
	// for the scheduler to scrub from what it publishes. When nil, such an
	// operation is refused: its values could not be scrubbed.
	Served *ServedSecrets
	// Lifetime bounds a token after issue; zero uses the attempt deadline or one hour.
	Lifetime time.Duration
	// AuthorizeAlias answers whether a translated wait may depend on another
	// scope's correlations (B04 cross-scope aliases). It is called outside
	// storage transactions when the wait is declared; registration rechecks it.
	// A nil AuthorizeAlias refuses every cross-scope dependency.
	AuthorizeAlias func(context.Context, AliasAuthorization) error
	// Extensions names the extensions the host has, running or not, whose
	// source namespaces (the name, or the name + "/" and more) an execution
	// may give child Work no key in. Those registered here count without it.
	// It is called outside storage transactions.
	Extensions func() []string
	// TakenIn answers which injected input an execution has taken in so far
	// (Scheduler.TakenIn), asked as it declares a wait or an outcome and
	// outside storage transactions. Without it, or when it fails, a segment
	// that declares consumes no injected input.
	TakenIn func(ctx context.Context, execution domain.ID) ([]domain.ID, error)
	// Refusal optionally classifies a call refused as unauthorized for its
	// toolbelt.rejected record (toolbelt.refusal): RefusalConfigDrift when
	// the configuration, not the caller, is what is wrong. "" leaves it
	// unclassified. It is called outside storage transactions.
	Refusal func(context.Context, AuthorityCheck) string
	// Observer receives a toolbelt.called or toolbelt.rejected record for every
	// call whose credential resolves to an execution authority. State changes
	// made by a call are reported separately by the instrumented store.
	Observer observability.Observer
	// CutOffs notes the runs whose last call the host left unanswered, for
	// Scheduler.Complete. A host that replaces its Toolbelt while runs go on
	// shares one between them; nil notes nothing.
	CutOffs *CutOffs
	// Artifacts holds the files executions send and operations hand back
	// (extension.ToolbeltFiles). Without it a file is refused: PutFile and
	// OpenFile fail, and a call naming a file is refused as invalid.
	Artifacts storage.Artifacts
	// MaxFileBytes bounds one file an execution sends; zero is
	// DefaultMaxFileBytes.
	MaxFileBytes int64
	// Pause is called before each piece of SweepToolbelt, with no
	// transaction open, as SchedulerOptions.Pause is for the scheduler's
	// housekeeping. Its error ends the sweep. Nil doesn't pause.
	Pause func(context.Context) error
}

// Toolbelt is the production B03 authority path. Token plaintext is returned
// once to the trusted issuer and only its SHA-256 digest is persisted.
type Toolbelt struct {
	store   storage.Store
	now     func() time.Time
	router  *Router
	options ToolbeltOptions

	mu            sync.RWMutex
	registrations map[string]bool
	operations    map[string]extension.Operation
	owners        map[string]string // operation → registration name
	filters       map[string]func(domain.Payload, domain.Event) (bool, error)
	gates         map[string]extension.Gate // registration name → gate
	startGates    map[string]extension.StartGate
	events        map[string]string // emitted family → registration name
	sealed        map[string]bool   // families only their registration's Emit operations emit
	// entryScopes are the scopes each entry operation may be called from
	// (extension.EntryOperation.Scopes); a name absent here is a fixed
	// operation, callable from any scope its grant reaches.
	entryScopes map[string][]domain.ID
}

type tokenRecord struct {
	TokenID             string
	Authority           extension.Authority
	Binding, Generation string
	Revoked             bool
	RevokedAt           time.Time
}

// ToolbeltDeclaration is a toolbelt wait/outcome request recorded under the
// current fence. It releases toolbelt authority immediately, but is applied only
// when the trusted host observes the executor finishing or suspending this
// segment through Scheduler.Complete; a request alone is never exclusion proof.
type ToolbeltDeclaration struct {
	Epoch uint64
	// TakenIn is the injected input the segment was shown to have taken in
	// before this declaration (Scheduler.TakenIn). The toolbelt refuses its
	// every call from here on, so it consumes no other (consumeInjectedInTx).
	TakenIn []domain.ID `json:",omitempty"`
	Outcome *domain.Outcome
	Wait    *domain.Wait
	Timer   *domain.Timer
	// Subscriptions are a translated wait's dependency aliases, installed
	// once the Wait is registered (see Scheduler.ReconcileSubscriptions).
	Subscriptions []SubscriptionRequest `json:",omitempty"`
}

type toolbeltReplay struct {
	Hash   string
	Result extension.ToolResult
	// Execution and At let SweepToolbelt drop the record once its
	// execution has finished; records written before them are kept.
	Execution domain.ID `json:",omitempty"`
	At        time.Time `json:",omitzero"`
	// Operation, RequestID and Timed are set only on the record of the call
	// that released the authority (releasingToolCall).
	Operation string `json:",omitempty"`
	RequestID string `json:",omitempty"`
	Timed     bool   `json:",omitempty"`
}

func NewToolbelt(store storage.Store, now func() time.Time, router *Router, options ToolbeltOptions) (*Toolbelt, error) {
	if store == nil || now == nil || router == nil || options.Lifetime < 0 {
		return nil, storage.ErrInvalid
	}
	limits, err := normalizeCausalLimits(options.CausalLimits)
	if err != nil {
		return nil, err
	}
	options.CausalLimits = limits
	if options.MaxFileBytes < 0 {
		return nil, storage.ErrInvalid
	}
	if options.MaxFileBytes == 0 {
		options.MaxFileBytes = DefaultMaxFileBytes
	}
	return &Toolbelt{store: store, now: now, router: router, options: options, registrations: map[string]bool{}, operations: map[string]extension.Operation{}, owners: map[string]string{}, filters: map[string]func(domain.Payload, domain.Event) (bool, error){}, gates: map[string]extension.Gate{}, startGates: map[string]extension.StartGate{}, events: map[string]string{}, sealed: map[string]bool{}, entryScopes: map[string][]domain.ID{}}, nil
}

func builtinOperation(name string) bool { return extension.BuiltinOperation(name) }

// Register atomically declares an extension's operations and emitted families.
// Registration grants nothing; tokens must still list each operation.
func (t *Toolbelt) Register(r extension.Registration) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r.Version != extension.ContractVersion || !extension.RegistrationName(r.Name) {
		return fmt.Errorf("%w: registration name %q must be a lower-case letter then letters, digits, - or _", extension.ErrInvalid, r.Name)
	}
	if t.registrations[r.Name] {
		return fmt.Errorf("%w: extension %q is already registered", extension.ErrConflict, r.Name)
	}
	entries, scopes, err := extension.ExpandEntryOperations(r)
	if err != nil {
		return err
	}
	r.Operations = append(slices.Clone(r.Operations), entries...)
	names, events := map[string]bool{}, map[string]bool{}
	for _, op := range r.Operations {
		set := 0
		for _, ok := range []bool{op.Handler != nil, op.Wait != nil, op.Emit != nil} {
			if ok {
				set++
			}
		}
		if set != 1 || !extension.OperationName(op.Name) || len(op.Guidance) > extension.MaxGuidance {
			return extension.ErrInvalid
		}
		if err := extension.ValidateOperationDoc(op.Summary, op.Input); err != nil {
			return fmt.Errorf("operation %q: %w", op.Name, err)
		}
		if err := extension.ValidateWants(op.Wants); err != nil {
			return fmt.Errorf("operation %q: %w", op.Name, err)
		}
		if op.Serves != "" && (op.Handler == nil || !extension.OperationName(op.Serves)) {
			return fmt.Errorf("%w: operation %q: only a handler serves a capability, named like an operation", extension.ErrInvalid, op.Name)
		}
		if op.ReadOnly && op.Serves == "" {
			return fmt.Errorf("%w: operation %q: only an operation that serves a capability is read-only", extension.ErrInvalid, op.Name)
		}
		if len(op.SecretOutput) > 0 && op.Handler == nil && op.Wait == nil {
			return fmt.Errorf("%w: operation %q: only a handler or a wait has a secret output", extension.ErrInvalid, op.Name)
		}
		if err := extension.CheckSecretOutput(op.SecretOutput); err != nil {
			return fmt.Errorf("operation %q: %w", op.Name, err)
		}
		if err := extension.CheckAnswers(op.Answers); err != nil {
			return fmt.Errorf("operation %q: %w", op.Name, err)
		}
		if builtinOperation(op.Name) {
			return fmt.Errorf("%w: operation %q is a builtin", extension.ErrConflict, op.Name)
		}
		if !extension.OwnsOperation(r.Name, op.Name) {
			return fmt.Errorf("%w: extension %q may register only operations named %s.<name>, not %q", extension.ErrInvalid, r.Name, r.Name, op.Name)
		}
		if t.declaredLocked(op.Name) || names[op.Name] {
			return fmt.Errorf("%w: operation %q is already registered by %s", extension.ErrConflict, op.Name, t.ownerLocked(op.Name, r.Name, names))
		}
		names[op.Name] = true
	}
	for _, name := range r.EventTypes {
		if !validType(name) || strings.HasPrefix(name, "core.") {
			return extension.ErrInvalid
		}
		if events[name] || t.events[name] != "" {
			return extension.ErrConflict
		}
		events[name] = true
	}
	for _, name := range r.SealedEventTypes {
		if !events[name] {
			return fmt.Errorf("%w: sealed event type %q is not one of the registration's event types", extension.ErrInvalid, name)
		}
	}
	t.registrations[r.Name] = true
	for _, op := range r.Operations {
		t.operations[op.Name] = op
		t.owners[op.Name] = r.Name
	}
	for name, in := range scopes {
		t.entryScopes[name] = in
	}
	if r.DependencyFilter != nil {
		t.filters[r.Name] = r.DependencyFilter
	}
	if r.Gate != nil {
		t.gates[r.Name] = r.Gate
	}
	if r.StartGate != nil {
		t.startGates[r.Name] = r.StartGate
	}
	for name := range events {
		t.events[name] = r.Name
	}
	for _, name := range r.SealedEventTypes {
		t.sealed[name] = true
	}
	return nil
}

// entryScopeAllows reports whether op may be called from scope: any scope
// for a fixed operation, only the listed ones for an entry operation.
func (t *Toolbelt) entryScopeAllows(op string, scope domain.ID) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	in, ok := t.entryScopes[op]
	return !ok || slices.Contains(in, scope)
}

// ownerLocked is who already registered op, for a conflict's message:
// another extension, or this registration itself (a repeated name).
func (t *Toolbelt) ownerLocked(op, self string, mine map[string]bool) string {
	if owner := t.owners[op]; owner != "" {
		return "extension " + owner
	}
	if mine[op] {
		return self + " twice"
	}
	return "the host"
}

// Operations lists builtins and registered extension operations.
func (t *Toolbelt) Operations() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := []string{extension.CancelWork, extension.CreateWork, extension.DeclareOutcome, extension.Emit, extension.ReadContext, extension.Wait}
	for name := range t.operations {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Guidance is the agent guidance of the operations the token's pinned grant
// includes and current config still enables, in grant order, without
// repeats. It reveals nothing beyond what the grant already names. A token
// that is revoked, expired or issued to another execution than the asserted
// one is unauthorized.
//
// The host adds its own guidance on child Work: the kinds the grant lets the
// execution ask for, each with its description, and, when the execution's
// Work is itself child Work, that its result is what the asker receives.
func (t *Toolbelt) Guidance(ctx context.Context, token string, execution domain.ID) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	record, err := t.load(ctx, token)
	if err != nil {
		return out, err
	}
	a := record.Authority
	// Without a workspace to have made, the guidance on that is left out.
	workspace, acquires := a.Resource != nil || len(a.Resources) == 0, false
	err = t.granted(ctx, token, execution, func(op extension.Operation) {
		acquires = acquires || op.Name == extension.AcquireResource
		// An operation serving a capability is its client's, not the
		// agent's, so the agent isn't told of it.
		if op.Serves == "" && op.Guidance != "" && !seen[op.Guidance] && (op.Name != extension.AcquireResource || workspace) {
			seen[op.Guidance] = true
			out = append(out, op.Guidance)
		}
	})
	if err != nil {
		return out, err
	}
	if g := grantGuidance(a.Resources, contains(a.Operations, extension.Wait)); acquires && g != "" {
		out = append(out, g)
	}
	var kinds []extension.WorkKind
	if contains(a.Operations, extension.CreateWork) {
		for _, k := range a.WorkKinds {
			if t.options.Authorize == nil || t.options.Authorize(ctx, AuthorityCheck{ScopeID: a.ScopeID, WorkID: a.WorkID, ExecutionID: a.ExecutionID, Binding: record.Binding, Generation: record.Generation, Operation: extension.CreateWork, WorkKind: k.Kind}) == nil {
				kinds = append(kinds, k)
			}
		}
	}
	if g := askGuidance(kinds, contains(a.Operations, extension.CancelWork)); g != "" {
		out = append(out, g)
	}
	var asked bool
	err = storage.View(ctx, t.store, t.now(), func(tx storage.Tx) error {
		asked = false
		w, e := tx.Work(a.WorkID)
		if e != nil || w.ParentID == "" {
			return e
		}
		parent, e := tx.Work(w.ParentID)
		if errors.Is(e, storage.ErrNotFound) {
			return nil
		}
		asked = e == nil && slices.Contains(parent.CorrelationKeys, domain.LineageKey(parent.ID))
		return e
	})
	if asked {
		out = append(out, childGuidance)
	}
	return out, err
}

// askGuidance tells an agent which kinds of child Work it may ask for, and
// how to hand a task over and hear the answer, and, when it may cancel
// (cancel), how to stop one it no longer needs; "" when it may ask for none.
func askGuidance(kinds []extension.WorkKind, cancel bool) string {
	if len(kinds) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Ask another agent (`create_work`)\n\n")
	b.WriteString("You can hand a task to another agent. It works on it as its own Work, with its own history, and you hear its answer when it ends. You may ask for these kinds, and no others:\n")
	for _, k := range kinds {
		fmt.Fprintf(&b, "\n- `%s`", k.Kind)
		if d := strings.TrimSpace(k.Description); d != "" {
			b.WriteString(": " + d)
		}
	}
	b.WriteString("\n\nTo ask, call `create_work` with the `kind` and the task as its `context`, for example `{\"kind\": \"" + kinds[0].Kind + "\", \"context\": {\"schema\": \"" + kinds[0].Kind + ".v1\", \"data\": {\"task\": \"…\"}}}`. Put everything the other agent needs in the task: it sees nothing else of your Work.\n\n")
	b.WriteString("Don't wait in your turn for the answer. Call `wait` with `{\"match\": {\"types\": [\"" + domain.TypeChildEnded + "\", \"" + domain.TypeChildReported + "\"]}}` and end your turn. You are resumed with `" + domain.TypeChildEnded + "` when the other agent ends, with its `state` (`completed`, `failed` or `cancelled`), its `summary` and its `result`, which is its answer. A failed or cancelled agent has no result: say so rather than guess the answer. An agent that answers but keeps its Work open, because it still has follow-up to handle, sends `" + domain.TypeChildReported + "` instead, with its `result`: it is still working, and can report again or end later, so wait again if you need to hear more, or `cancel_work` it if you don't.\n\n")
	b.WriteString("If the other agent's run fails and won't be tried again by itself, the same `wait` resumes you with `" + domain.TypeChildFailed + "`, with a `summary` of what went wrong. That isn't its end: somebody can still retry it, and you then hear its answer or its end as above. Don't just wait for that. Tell whoever is waiting on you that it failed, and do the task another way if you can")
	if cancel {
		b.WriteString(", with `cancel_work` first so it isn't done twice")
	}
	b.WriteString(".\n\n")
	b.WriteString(waitOrderingRule + " Ask every agent you need, and make every reply, before you wait.")
	if cancel {
		b.WriteString("\n\nIf you no longer need an answer (you were resumed by something else and the task is moot), call `cancel_work` with the `work_id` `create_work` returned and a short `reason`. The other agent stops, and you still receive its end, in state `cancelled`. You can cancel only Work you asked for that hasn't ended.")
	}
	return b.String()
}

// grantGuidance tells an agent what it may have made without leaving its turn
// (extension.ResourceGrant), and how to; "" when there is nothing. wait says
// that it may call the wait builtin.
func grantGuidance(grants []extension.ResourceGrant, wait bool) string {
	if len(grants) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Get a resource (`" + extension.AcquireResource + "`)\n\n")
	b.WriteString("You may use these resources, each in the ways listed and no others. One is made for you when you first ask, and your turn goes on:\n")
	several := false
	for _, g := range grants {
		several = several || g.Limit > 1
		for _, access := range g.Access {
			fmt.Fprintf(&b, "\n- `{\"resource\": %q, \"access\": %q}`", g.Name, access.Name)
			if access.Summary != "" {
				b.WriteString(": " + access.Summary)
			}
			switch g.BelongsTo {
			case extension.BelongsToExecution:
				b.WriteString(" (yours for this attempt)")
			case extension.BelongsToFamily:
				b.WriteString(" (shared with the agents you ask for help that may use it too)")
			}
			if g.Limit > 1 {
				fmt.Fprintf(&b, " (up to %d)", g.Limit)
			}
		}
	}
	b.WriteString("\n\nThe answer's `handle` and `secrets` say how to reach it. Never write a secret down: call again when you need it. Asking again always gives you the same one, and making it twice is never a danger.")
	if several {
		b.WriteString(" For a second one where more are allowed, add a `name` of your choice, and use that name whenever you mean that one.")
	}
	b.WriteString("\n\nIf the answer's `state` is `making`, it is taking longer. Carry on with what doesn't need it. You are told with `" + domain.TypeResourceSettled + "` when it is ready or couldn't be made; then call again to be told how to reach it.")
	if wait {
		b.WriteString(" With nothing else to do, call `wait` with `{\"match\": {\"types\": [\"" + domain.TypeResourceSettled + "\"]}}` and end your turn.")
	}
	b.WriteString(" It is removed once the work it was made for has ended, so keep nothing in it that has to last.")
	return b.String()
}

// waitOrderingRule is what an agent must know before it calls `wait`: the
// call releases the execution's authority, so it is the turn's last. The
// toolbelt says it in the `wait` tool's description and in the hand-off
// guidance, where the agent reads it before it acts.
const waitOrderingRule = "`wait` is the last call of a turn: after it, every other call is refused. To hand a task over, call `create_work` first, then `wait`."

// childGuidance tells the agent of child Work how its answer reaches the
// Work that asked for it.
const childGuidance = "## You are answering another agent\n\nAnother agent asked for this Work, and is waiting for your answer. Give it as your turn's `result` (the `result` field of your status, or of `core.turn.v1` data when you declare the outcome): that, not your summary or your final text, is what the agent that asked receives. Put the whole answer in it. It receives the result of every turn that has one: a turn that ends your Work gives it your answer and your end, and a turn that keeps your Work open (any status that hands back without ending, while you still have follow-up to handle) reports the result to it and you carry on. If you complete without a result, your attempt fails and is tried again."

// Described is each operation the token's pinned grant includes and current
// config still enables that declares a Summary, Input or Answers, in grant
// order, with only its Name and those. Like Guidance, it reveals nothing
// beyond what the grant already names.
func (t *Toolbelt) Described(ctx context.Context, token string, execution domain.ID) ([]extension.Operation, error) {
	var out []extension.Operation
	err := t.granted(ctx, token, execution, func(op extension.Operation) {
		if op.Serves == "" && (op.Summary != "" || len(op.Input) > 0 || len(op.Answers) > 0) {
			out = append(out, extension.Operation{Name: op.Name, Summary: op.Summary, Input: op.Input, Answers: slices.Clone(op.Answers)})
		}
	})
	return out, err
}

// Granted names every operation the token's pinned grant includes and
// current config still enables, builtins (read_context, emit, wait, …)
// included, in grant order, so an executor that gives its model one tool
// per operation offers exactly those it may call, described or not. An
// operation serving a capability is its client's, not the agent's, so it is
// left out, as from Guidance. Like Guidance, it reveals nothing beyond what
// the grant already names, and each call to one is authorized as usual.
func (t *Toolbelt) Granted(ctx context.Context, token string, execution domain.ID) ([]string, error) {
	var out []string
	err := t.grantedNames(ctx, token, execution, func(name string) {
		t.mu.RLock()
		op := t.operations[name]
		t.mu.RUnlock()
		if op.Serves == "" {
			out = append(out, name)
		}
	})
	return out, err
}

// Serving names the operations the token's pinned grant includes and
// current config still enables that serve capability (Operation.Serves), in
// grant order. Like Guidance, it reveals nothing beyond what the grant
// already names, and each call to one is authorized as usual.
func (t *Toolbelt) Serving(ctx context.Context, token string, execution domain.ID, capability string) ([]string, error) {
	var out []string
	err := t.granted(ctx, token, execution, func(op extension.Operation) {
		if capability != "" && op.Serves == capability {
			out = append(out, op.Name)
		}
	})
	return out, err
}

// ReadOnly reports whether a run granted operations is signed in only to read:
// some of them serve a capability, and each that does is
// extension.Operation.ReadOnly.
func (t *Toolbelt) ReadOnly(operations []string) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	reads := false
	for _, name := range operations {
		op := t.operations[name]
		if op.Serves == "" {
			continue
		}
		if !op.ReadOnly {
			return false
		}
		reads = true
	}
	return reads
}

// granted visits each registered operation the token's grant includes and
// current config still enables, once, in grant order.
func (t *Toolbelt) granted(ctx context.Context, token string, execution domain.ID, visit func(extension.Operation)) error {
	return t.grantedNames(ctx, token, execution, func(name string) {
		t.mu.RLock()
		op, ok := t.operations[name]
		t.mu.RUnlock()
		if ok {
			visit(op)
		}
	})
}

// grantedNames visits each operation name the token's grant includes and
// current config still enables, builtin or registered, once, in grant
// order.
func (t *Toolbelt) grantedNames(ctx context.Context, token string, execution domain.ID, visit func(string)) (err error) {
	began := t.now()
	record, err := t.load(ctx, token)
	if err != nil {
		return err
	}
	a := record.Authority
	defer func() { t.options.CutOffs.answered(ctx, a.ExecutionID, "a git command", began, t.now(), err) }()
	if execution != "" && execution != a.ExecutionID {
		return extension.ErrUnauthorized
	}
	if record.Revoked || !t.now().Before(a.ExpiresAt) {
		// A token recovery superseded while it adopts the process is
		// refused as recovering, as a call with it is.
		return t.recoveringRefusal(ctx, record, unauthorized(RefusalTokenEnded))
	}
	seen := map[string]bool{}
	for _, name := range a.Operations {
		t.mu.RLock()
		_, registered := t.operations[name]
		t.mu.RUnlock()
		if seen[name] || !registered && !builtinOperation(name) || !t.entryScopeAllows(name, a.ScopeID) {
			continue
		}
		seen[name] = true
		if t.options.Authorize != nil && t.options.Authorize(ctx, AuthorityCheck{ScopeID: a.ScopeID, WorkID: a.WorkID, ExecutionID: a.ExecutionID, Binding: record.Binding, Generation: record.Generation, Operation: name}) != nil {
			continue
		}
		visit(name)
	}
	return nil
}

// EventTypes lists registered emitted event families.
func (t *Toolbelt) EventTypes() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]string, 0, len(t.events))
	for name := range t.events {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (t *Toolbelt) declared(op string) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return builtinOperation(op) || t.declaredLocked(op)
}
func (t *Toolbelt) declaredLocked(op string) bool {
	o := t.operations[op]
	return o.Handler != nil || o.Wait != nil || o.Emit != nil
}

// DependencyFilter evaluates a translated dependency's opaque filter with the
// filter its registering extension declared. Composition passes it to the
// scheduler (SchedulerOptions.AliasFilter); an unknown namespace never
// matches. An error is the extension's filter failing to answer, not a
// non-match (extension.Registration.DependencyFilter).
func (t *Toolbelt) DependencyFilter(namespace string, filter domain.Payload, e domain.Event) (bool, error) {
	t.mu.RLock()
	f := t.filters[namespace]
	t.mu.RUnlock()
	if f == nil {
		return false, nil
	}
	return f(filter, e)
}

// sealedEvent reports whether only its registration's Emit operations may
// emit name (extension.Registration.SealedEventTypes).
func (t *Toolbelt) sealedEvent(name string) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.sealed[name]
}

func (t *Toolbelt) declaredEvent(name string) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.events[name] != ""
}

// TokenDigest is the persisted lookup key for a bearer credential.
func TokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// NewBearer returns an unpadded base64url encoding of 32 random bytes.
func NewBearer() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// issueInTx validates the current lease and stores a fresh digest. Older-epoch
// tokens for the same execution are revoked in the same transaction.
func (t *Toolbelt) issueInTx(tx storage.Tx, a extension.Authority) (string, string, error) {
	now := t.now()
	if a.ScopeID == "" || a.WorkID == "" || a.ExecutionID == "" || a.Lease.ExecutionID != a.ExecutionID || !now.Before(a.ExpiresAt) {
		return "", "", extension.ErrUnauthorized
	}
	for _, op := range a.Operations {
		if !t.declared(op) {
			return "", "", extension.ErrUndeclared
		}
	}
	for _, name := range a.EventTypes {
		if !t.declaredEvent(name) {
			return "", "", extension.ErrUndeclared
		}
	}
	x, err := tx.Execution(a.ExecutionID)
	if err != nil {
		return "", "", err
	}
	w, err := tx.Work(x.WorkID)
	if err != nil {
		return "", "", err
	}
	state, err := attemptState(tx, x.ID)
	if err != nil {
		return "", "", err
	}
	if x.State != domain.ExecutionRunning || x.WorkID != a.WorkID || w.ScopeID != a.ScopeID || x.Lease.Epoch != a.Lease.Epoch || x.Lease.Owner != a.Lease.Owner || state.Epoch != a.Lease.Epoch {
		return "", "", extension.ErrUnauthorized
	}
	// A token never outlives the attempt's deadline, which ends the authority
	// it carries.
	if !state.Deadline.IsZero() && state.Deadline.Before(a.ExpiresAt) {
		a.ExpiresAt = state.Deadline
	}
	if a.TriggerID == "" {
		if a.TriggerID, err = executionTriggerInTx(tx, x); err != nil {
			return "", "", err
		}
	}
	if err = t.revokeExecutionInTx(tx, x.ID, a.Lease.Epoch); err != nil {
		return "", "", err
	}
	token, err := NewBearer()
	if err != nil {
		return "", "", err
	}
	id, err := NewBearer()
	if err != nil {
		return "", "", err
	}
	id = "xtok_" + id[:22]
	a.Operations = append([]string(nil), a.Operations...)
	a.EventTypes = append([]string(nil), a.EventTypes...)
	record := tokenRecord{TokenID: id, Authority: a, Binding: state.Binding.Name, Generation: state.Generation}
	digest := TokenDigest(token)
	if err = putJSON(tx, tokenNamespace, digest, record); err != nil {
		return "", "", err
	}
	if err = putJSON(tx, tokenIDNamespace, id, digest); err != nil {
		return "", "", err
	}
	if err = putJSON(tx, tokenNamespace+".execution", identity(string(x.ID))+"/"+id, digest); err != nil {
		return "", "", err
	}
	return token, id, nil
}

func (t *Toolbelt) revokeExecutionInTx(tx storage.Tx, execution domain.ID, below uint64) error {
	rows, err := tx.List(tokenNamespace+".execution", identity(string(execution))+"/")
	if err != nil {
		return err
	}
	for _, row := range rows {
		var digest string
		if err = json.Unmarshal(row.Value, &digest); err != nil {
			return err
		}
		var record tokenRecord
		if err = getJSON(tx, tokenNamespace, digest, &record); err != nil {
			return err
		}
		if record.Revoked || record.Authority.Lease.Epoch >= below {
			continue
		}
		record.Revoked, record.RevokedAt = true, t.now()
		if err = putJSON(tx, tokenNamespace, digest, record); err != nil {
			return err
		}
	}
	return nil
}

// Issue is trusted runtime authority. It requires the named lease to be the
// execution's current running lease and returns plaintext exactly once.
func (t *Toolbelt) Issue(ctx context.Context, a extension.Authority) (token string, err error) {
	_, token, err = t.IssueWithID(ctx, a)
	return
}

// IssueWithID returns the revocation ID alongside the token.
func (t *Toolbelt) IssueWithID(ctx context.Context, a extension.Authority) (id, token string, err error) {
	err = t.store.Transact(ctx, storage.Guard{Now: t.now(), Lease: &a.Lease}, func(tx storage.Tx) error {
		var e error
		token, id, e = t.issueInTx(tx, a)
		return e
	})
	if errors.Is(err, storage.ErrLeaseLost) {
		err = extension.ErrUnauthorized
	}
	return
}

// issueForAttempt is called by the scheduler after claim/recovery/resume and
// before the executor sees its request.
func (t *Toolbelt) issueForAttempt(ctx context.Context, ref domain.LeaseRef, state AttemptState) (string, error) {
	grant := ToolbeltGrant{}
	if t.options.Grant != nil {
		var err error
		if grant, err = t.options.Grant(ctx, state); err != nil {
			return "", err
		}
	}
	expires := state.Deadline
	if t.options.Lifetime > 0 || expires.IsZero() {
		lifetime := t.options.Lifetime
		if lifetime == 0 {
			lifetime = time.Hour
		}
		if candidate := t.now().Add(lifetime); expires.IsZero() || candidate.Before(expires) {
			expires = candidate
		}
	}
	return t.Issue(ctx, extension.Authority{ScopeID: state.ScopeID, WorkID: state.WorkID, ExecutionID: state.ExecutionID, Lease: ref, ExpiresAt: expires, Operations: grant.Operations, EventTypes: grant.EventTypes, Connection: grant.Connection, WorkKinds: grant.WorkKinds, Resource: grant.Resource, Resources: grant.Resources})
}

// Revoke is idempotent; unknown tokens are already unusable.
func (t *Toolbelt) Revoke(ctx context.Context, token string) error {
	return t.revokeDigest(ctx, TokenDigest(token))
}

// RevokeID revokes a known execution token by its opaque ID. It reports
// storage.ErrNotFound for unknown IDs and returns the revocation time.
func (t *Toolbelt) RevokeID(ctx context.Context, id string) (revokedAt time.Time, err error) {
	err = t.store.Transact(ctx, storage.Guard{Now: t.now()}, func(tx storage.Tx) error {
		var digest string
		if e := getJSON(tx, tokenIDNamespace, id, &digest); e != nil {
			return e
		}
		var e error
		revokedAt, e = t.revokeInTx(tx, digest)
		return e
	})
	return
}
func (t *Toolbelt) revokeDigest(ctx context.Context, digest string) error {
	return t.store.Transact(ctx, storage.Guard{Now: t.now()}, func(tx storage.Tx) error {
		_, err := t.revokeInTx(tx, digest)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		return err
	})
}
func (t *Toolbelt) revokeInTx(tx storage.Tx, digest string) (time.Time, error) {
	var record tokenRecord
	if err := getJSON(tx, tokenNamespace, digest, &record); err != nil {
		return time.Time{}, err
	}
	if record.Revoked {
		return record.RevokedAt, nil
	}
	record.Revoked, record.RevokedAt = true, t.now()
	return record.RevokedAt, putJSON(tx, tokenNamespace, digest, record)
}

// Known reports whether a bearer belongs to the execution credential class,
// without validating it. Management uses it only for class separation.
func (t *Toolbelt) Known(ctx context.Context, token string) (known bool, err error) {
	err = storage.View(ctx, t.store, t.now(), func(tx storage.Tx) error {
		known = false
		_, e := tx.Get(tokenNamespace, TokenDigest(token))
		if errors.Is(e, storage.ErrNotFound) {
			return nil
		}
		known = e == nil
		return e
	})
	return
}

func (t *Toolbelt) load(ctx context.Context, token string) (record tokenRecord, err error) {
	err = storage.View(ctx, t.store, t.now(), func(tx storage.Tx) error {
		record = tokenRecord{}
		return getJSON(tx, tokenNamespace, TokenDigest(token), &record)
	})
	if errors.Is(err, storage.ErrNotFound) {
		err = extension.ErrUnauthorized
	}
	return
}

// authorizedInTx revalidates the token, lease and execution segment under the
// lease guard. Every call, including reads, passes through it.
func (t *Toolbelt) authorizedInTx(tx storage.Tx, digest string) (tokenRecord, domain.Execution, domain.Work, AttemptState, error) {
	var record tokenRecord
	var x domain.Execution
	var w domain.Work
	var state AttemptState
	if err := getJSON(tx, tokenNamespace, digest, &record); err != nil {
		return record, x, w, state, extension.ErrUnauthorized
	}
	a := record.Authority
	if record.Revoked || !t.now().Before(a.ExpiresAt) {
		return record, x, w, state, unauthorized(RefusalTokenEnded)
	}
	var err error
	if x, err = tx.Execution(a.ExecutionID); err != nil {
		return record, x, w, state, err
	}
	if w, err = tx.Work(x.WorkID); err != nil {
		return record, x, w, state, err
	}
	if state, err = attemptState(tx, x.ID); err != nil {
		return record, x, w, state, err
	}
	if x.WorkID != a.WorkID || w.ScopeID != a.ScopeID {
		return record, x, w, state, extension.ErrUnauthorized
	}
	if x.Lease.Epoch != a.Lease.Epoch || x.Lease.Owner != a.Lease.Owner || !t.now().Before(x.Lease.ExpiresAt) || state.Epoch != a.Lease.Epoch {
		return record, x, w, state, unauthorized(RefusalLeaseLost)
	}
	if x.State != domain.ExecutionRunning || w.State != domain.WorkRunning {
		return record, x, w, state, unauthorized(RefusalNotRunning)
	}
	if state.Declaration != nil {
		// The token is genuine and its segment still holds the lease, but it
		// declared a wait or outcome: say so, rather than the bare refusal a
		// forged or stale token gets.
		return record, x, w, state, extension.ErrAuthorityReleased
	}
	return record, x, w, state, nil
}

// recoveringRefusal is err, a refusal of a call that did not run, as
// recovering when the check that refused it was the lease or the token's
// end and the token's execution is still running with its Work open: its
// lease lapsed at the token's epoch (recovery will adopt the process) or
// recovery has already adopted it at a newer epoch, which superseded the
// token. Either way the process holds, or is about to hold, fresh
// authority, so the same call made again with its current credential is
// accepted. A token that ended for any other reason (expiry, its segment
// ending) and every other refusal are returned unchanged.
func (t *Toolbelt) recoveringRefusal(ctx context.Context, record tokenRecord, err error) error {
	reason := refusalReason(err)
	if reason != RefusalLeaseLost && reason != RefusalTokenEnded {
		return err
	}
	a := record.Authority
	adoptable := false
	_ = storage.View(context.WithoutCancel(ctx), t.store, t.now(), func(tx storage.Tx) error {
		adoptable = false
		x, e := tx.Execution(a.ExecutionID)
		if e != nil {
			return e
		}
		w, e := tx.Work(x.WorkID)
		if e != nil {
			return e
		}
		if x.WorkID != a.WorkID || x.State != domain.ExecutionRunning || w.State.Terminal() {
			return nil
		}
		switch reason {
		case RefusalLeaseLost:
			adoptable = x.Lease.Epoch >= a.Lease.Epoch
		case RefusalTokenEnded:
			adoptable = record.Revoked && x.Lease.Epoch > a.Lease.Epoch
		}
		return nil
	})
	if !adoptable {
		return err
	}
	return recovering(reason)
}

// callCode classifies a call result without provider or request text.
// "failed" is only what nothing here expects, which the caller hears as a
// bare 503: a refusal an extension or the host authored in words for its
// caller (extension.OperationError) is "refused".
func callCode(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.As(err, new(*extension.GateRefusal)):
		return "gate_refused"
	case errors.As(err, new(*extension.OperationError)):
		return "refused"
	case errors.Is(err, extension.ErrAuthorityReleased):
		return "authority_released"
	case errors.Is(err, extension.ErrAuthorityRecovering):
		return "authority_recovering"
	case errors.Is(err, extension.ErrUnauthorized), errors.Is(err, storage.ErrLeaseLost), authorityGone(err):
		return "unauthorized"
	case errors.Is(err, storage.ErrNotFound):
		return "not_found"
	case errors.Is(err, extension.ErrUndeclared):
		return "undeclared"
	case errors.Is(err, ErrCausalRejected):
		return "causal_limit"
	case errors.Is(err, ErrRequestConflict):
		return "request_conflict"
	case errors.Is(err, storage.ErrConflict):
		return "conflict"
	case errors.Is(err, storage.ErrInvalid), errors.Is(err, extension.ErrInvalid), errors.Is(err, extension.ErrUnsupported):
		return "invalid"
	}
	return "failed"
}

func (t *Toolbelt) observeCall(ctx context.Context, record tokenRecord, operation, requestID, gate string, callErr error) {
	a := record.Authority
	name := "toolbelt.called"
	if callErr != nil {
		name = "toolbelt.rejected"
	}
	rec := observability.Record{Name: name, At: t.now(), Correlation: observability.Correlation{ScopeID: a.ScopeID, WorkID: a.WorkID, ExecutionID: a.ExecutionID, ExecutorBinding: record.Binding}, Attributes: map[string]string{"toolbelt.operation": operation, "toolbelt.result": callCode(callErr), "lease.epoch": strconv.FormatUint(a.Lease.Epoch, 10)}}
	if rec.Attributes["toolbelt.result"] == "authority_recovering" {
		rec.Attributes["toolbelt.refusal"] = refusalReason(callErr)
	}
	if rec.Attributes["toolbelt.result"] == "unauthorized" {
		// Only a refusal of the grant can be the configuration lagging the
		// playbook; a lapsed lease or an ended token is not drift.
		kind := refusalReason(callErr)
		if t.options.Refusal != nil && (kind == "" || kind == RefusalNotGranted) {
			if drift := t.options.Refusal(ctx, AuthorityCheck{ScopeID: a.ScopeID, WorkID: a.WorkID, ExecutionID: a.ExecutionID, Binding: record.Binding, Generation: record.Generation, Operation: operation}); drift != "" {
				kind = drift
			}
		}
		if kind != "" {
			rec.Attributes["toolbelt.refusal"] = kind
		}
	}
	if gate != "" {
		// A gate parked the call (result ok, the caller now waits) or
		// refused it (result gate_refused).
		rec.Attributes["toolbelt.gate"] = gate
	}
	// A call has no durable revision; a per-call nonce keeps the identity of
	// this one record stable across exporter retries without colliding.
	nonce, _ := randomToken()
	rec.Attributes["record_id"] = identity(name, string(a.ExecutionID), strconv.FormatUint(a.Lease.Epoch, 10), operation, requestID, nonce)
	if err := storage.View(context.WithoutCancel(ctx), t.store, t.now(), func(tx storage.Tx) error {
		x, e := tx.Execution(a.ExecutionID)
		if e != nil {
			return e
		}
		rec.Correlation.TraceID = x.TraceID
		trigger, e := executionTriggerInTx(tx, x)
		if e != nil {
			return e
		}
		rec.Correlation.EventID = trigger
		return nil
	}); err != nil {
		return
	}
	observeDirect(ctx, t.options.Observer, rec)
}

func requestHash(c extension.ToolCall) string {
	c.ScopeID, c.WorkID, c.ExecutionID = "", "", ""
	b, _ := json.Marshal(c)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Call is the one execution-facing surface. requestID optionally gives the
// call an idempotency identity within the same execution; see CallRequest.
func (t *Toolbelt) Call(ctx context.Context, token string, c extension.ToolCall) (extension.ToolResult, error) {
	return t.CallRequest(ctx, token, "", c)
}

// serveSecrets records what is secret in an operation's output before its caller
// has it, so that whatever the caller prints of it is scrubbed. Without a record,
// or with output whose secrets can't be read, nothing is handed over.
func (t *Toolbelt) serveSecrets(a extension.Authority, operation string, fields []string, output domain.Payload) error {
	if len(fields) == 0 {
		return nil
	}
	values, err := extension.SecretValues(fields, output)
	if err != nil || t.options.Served == nil {
		return &extension.OperationError{Code: "secret_output_unscrubbable", Message: operation + " answered with a secret the host cannot scrub from the run, so it was not handed over"}
	}
	t.options.Served.Add(a.WorkID, a.ExecutionID, values)
	return nil
}

// hasData reports whether an output says anything: a wait that parks its caller
// needn't.
func hasData(output domain.Payload) bool {
	data := bytes.TrimSpace(output.Data)
	return len(data) > 0 && string(data) != "null"
}

// CallRequest replays a committed result for the same execution, operation and
// request ID while authority is still valid. Reuse with a different body is
// ErrRequestConflict. A wait or outcome releases the authority, and only that
// same call made again is answered after it (repeatInTx).
func (t *Toolbelt) CallRequest(ctx context.Context, token, requestID string, c extension.ToolCall) (out extension.ToolResult, err error) {
	defer func() {
		if errors.Is(err, storage.ErrLeaseLost) {
			err = unauthorized(RefusalLeaseLost)
		} else if authorityGone(err) {
			err = extension.ErrUnauthorized
		}
	}()
	if len(requestID) > 128 {
		return out, extension.ErrInvalid
	}
	record, err := t.load(ctx, token)
	if err != nil {
		return out, err
	}
	// Deferred first, so it hears the answer as the caller does.
	began := t.now()
	defer func() {
		t.options.CutOffs.answered(ctx, record.Authority.ExecutionID, c.Operation, began, t.now(), err)
	}()
	// gatedBy is the gate that parked or refused the call, if one did.
	var gatedBy string
	if t.options.Observer != nil {
		defer func() { t.observeCall(ctx, record, c.Operation, requestID, gatedBy, err) }()
	}
	// ran is set once an extension handler is called: from then on its
	// effect may have happened, so a refusal can no longer say the call
	// did not run. Every other path commits under one fenced transaction
	// or not at all. Deferred after observeCall, so its record carries the
	// classification.
	var ran bool
	defer func() {
		if !ran {
			err = t.recoveringRefusal(ctx, record, err)
		}
	}()
	a := record.Authority
	if record.Revoked || !t.now().Before(a.ExpiresAt) {
		return out, unauthorized(RefusalTokenEnded)
	}
	if t.options.Served != nil {
		// Whatever the run sends back of a secret it was served (in a
		// declared outcome, an Event, a child Work, a wait or an
		// operation's input) is scrubbed before anything checks, stores
		// or passes it on.
		c = ScrubCall(c, t.options.Served.Values(a.ExecutionID))
	}
	if c.ScopeID != "" && c.ScopeID != a.ScopeID || c.WorkID != "" && c.WorkID != a.WorkID || c.ExecutionID != "" && c.ExecutionID != a.ExecutionID {
		return out, unauthorized(RefusalNotGranted)
	}
	if !t.declared(c.Operation) {
		return out, extension.ErrUndeclared
	}
	// An entry operation exists only where the entry that declares it is
	// in effect: from any other scope it is as undeclared as a name no
	// entry declares, whatever the caller's grant says.
	if !t.entryScopeAllows(c.Operation, a.ScopeID) {
		return out, extension.ErrUndeclared
	}
	if !contains(a.Operations, c.Operation) {
		return out, unauthorized(RefusalNotGranted)
	}
	// An operation that serves a capability answers only a call the host
	// makes for it (its git transport's, for git.credential), never the
	// agent's own toolbelt call: its result is often a secret, which the
	// host uses for the execution without handing it over. Only the host
	// sets c.Capability (the toolbelt's HTTP surface refuses a request
	// naming one), so nothing in the run can make the host's call. With or
	// without a gate, the agent is told what to do instead.
	t.mu.RLock()
	serves := t.operations[c.Operation].Serves
	secret := t.operations[c.Operation].SecretOutput
	t.mu.RUnlock()
	if c.Capability != serves {
		capability := serves
		if capability == "" {
			capability = c.Capability
		}
		message := extension.DescribeCapabilityCall(capability, c.Input).Direct
		if serves == "" {
			message = c.Operation + " serves no capability; call it without one"
		}
		return out, &extension.OperationError{Code: extension.CodeCapabilityOnly, Message: message}
	}
	kind := ""
	if c.Operation == extension.CreateWork && c.Child != nil {
		// Child Work of a kind the binding isn't granted is refused here,
		// whatever the agent was told (fail closed: no kinds, no children).
		if kind = c.Child.Kind; !a.GrantsWorkKind(kind) {
			return out, unauthorized(RefusalNotGranted)
		}
	}
	if t.options.Authorize != nil {
		if e := t.options.Authorize(ctx, AuthorityCheck{ScopeID: a.ScopeID, WorkID: a.WorkID, ExecutionID: a.ExecutionID, Binding: record.Binding, Generation: record.Generation, Operation: c.Operation, WorkKind: kind}); e != nil {
			return out, unauthorized(RefusalNotGranted)
		}
	}
	digest := TokenDigest(token)
	hash := requestHash(c)
	replayKey := ""
	// A capability's answer, or a secret output, is never kept for replay
	// (it is often a credential): a retry asks afresh.
	if requestID != "" && serves == "" && len(secret) == 0 {
		replayKey = identity(string(a.ExecutionID), c.Operation, requestID)
	}
	// Taken before the input is changed for the handler (an inlined file).
	releasing := releasingCall(a.ExecutionID, requestID, c)
	releasing.keep = serves == "" && len(secret) == 0
	ref := a.Lease
	now := t.now()
	if !builtinOperation(c.Operation) {
		// A file the input names must be one this execution holds: one
		// it sent (PutFile) or an operation it called handed back.
		named, hasFile, e := extension.NamedFile(c.Input.Data)
		if e != nil {
			return out, e
		}
		if hasFile && t.options.Artifacts == nil {
			return out, fmt.Errorf("%w: this host keeps no files", extension.ErrUnsupported)
		}
		var held extension.File
		// Extension handlers run outside storage after a fenced authority check
		// and replay lookup; their committed result is recorded under the fence.
		// It only reads, and authorizedInTx checks the lease itself, so a
		// call never waits for the writer to be allowed (#1191).
		var replay *toolbeltReplay
		var resource WorkResource
		// since is where "from now" starts for a wait this call declares
		// (Dependency.FromNow). It is read before the gate and the handler,
		// which look at the outside world to plan the wait: what they find
		// hasn't happened yet may happen, and its Event be accepted, before
		// the plan is declared (#1355).
		var since uint64
		err = storage.View(ctx, t.store, now, func(tx storage.Tx) error {
			replay = nil
			_, _, _, state, e := t.authorizedInTx(tx, digest)
			if errors.Is(e, extension.ErrAuthorityReleased) {
				replay, e = releasing.repeatInTx(tx, state, e)
				return e
			}
			if e != nil {
				return e
			}
			if a.Resource != nil {
				if resource, e = WorkResourceInTx(tx, a.WorkID, *a.Resource); e != nil {
					return e
				}
			}
			if replay, e = t.replayInTx(tx, replayKey, hash); e != nil || replay != nil {
				return e
			}
			if since, e = tx.LatestSequence(); e != nil {
				return e
			}
			if hasFile {
				if held, e = heldFileInTx(tx, a.ExecutionID, named.ID); errors.Is(e, storage.ErrNotFound) {
					return unauthorized(RefusalNotGranted)
				}
			}
			return e
		})
		if err != nil || replay != nil {
			if replay != nil {
				out = replay.Result
			}
			return out, err
		}
		t.mu.RLock()
		op := t.operations[c.Operation]
		owner := t.owners[c.Operation]
		t.mu.RUnlock()
		if c.Retry && requestID == "" && op.Wait == nil && len(secret) == 0 {
			// The try before may have run the handler, and nothing says. A
			// wait would have released the authority, and a secret is asked
			// for afresh each time.
			return out, interrupted(c.Operation)
		}
		handlerAuthority := a
		handlerAuthority.Operations = append([]string(nil), a.Operations...)
		handlerAuthority.EventTypes = append([]string(nil), a.EventTypes...)
		if a.Resource != nil {
			// The version and line are the Work's now, not when the token was issued,
			// which is before the run has a workspace.
			at := *a.Resource
			at.Snapshot, at.Line = resource.Snapshot, resource.Line
			handlerAuthority.Resource = &at
		}
		hctx := extension.WithCallRequestID(ctx, requestID)
		if hasFile {
			// The handler sees the file as the host holds it (its size,
			// type and digest are the host's, never the caller's), under
			// the name the caller gave it, and may read it while it serves
			// this call.
			if named.Name != "" {
				held.Name = fileName(named.Name)
			}
			data := c.Input.Data
			if inlinesFile(op.Input) {
				data, e = t.inputFileInline(ctx, data, held)
			} else {
				data, e = extension.WithFile(data, held)
				hctx = extension.WithCallFiles(hctx, []extension.File{held})
			}
			if e != nil {
				return out, e
			}
			c.Input.Data = data
		}
		plan, gate, e := t.gate(hctx, owner, extension.GateCall{Operation: c.Operation, Owner: owner, Input: c.Input, Capability: c.Capability, Wants: op.Wants}, handlerAuthority)
		gatedBy = gate
		if e != nil {
			return out, e
		}
		if plan != nil {
			// The gate parks the caller in place of the call: the operation
			// does not run, and the gate's registration owns the Wait.
			releasing.keep = true // the gate's answer, not the operation's
			return t.declarePlan(hctx, record, digest, gate, handlerAuthority, *plan, since, false, releasing)
		}
		// After the gate, which is another extension's.
		if t.options.Access != nil {
			access, e := t.options.Access(AuthorityCheck{ScopeID: a.ScopeID, WorkID: a.WorkID, ExecutionID: a.ExecutionID, Binding: record.Binding, Generation: record.Generation, Operation: c.Operation}, owner)
			if e != nil {
				return out, unauthorized(RefusalNotGranted)
			}
			handlerAuthority.Access = access
		}
		if op.Emit != nil {
			return t.translatedEmit(hctx, digest, owner, op, handlerAuthority, c.Input, replayKey, hash)
		}
		var output domain.Payload
		if op.Wait != nil {
			plan, e := op.Wait(hctx, handlerAuthority, c.Input)
			if e != nil {
				return out, extensionError{e}
			}
			if !plan.Answered {
				if hasData(plan.Output) {
					if e := t.serveSecrets(a, c.Operation, secret, plan.Output); e != nil {
						return out, e
					}
				}
				return t.declarePlan(hctx, record, digest, owner, handlerAuthority, plan, since, op.Name == extension.AcquireResource, releasing)
			}
			ran, output = true, plan.Output
		} else {
			ran = true
			if output, e = op.Handler(hctx, handlerAuthority, c.Input); e != nil {
				return out, extensionError{e}
			}
		}
		if e := t.serveSecrets(a, c.Operation, secret, output); e != nil {
			return out, e
		}
		out.Output = output
		// A file the operation hands back becomes one the execution holds,
		// so it can read it (OpenFile).
		handed, hands, e := extension.OutputFile(output)
		if e != nil {
			return out, e
		}
		if replayKey == "" && !hands {
			return out, nil
		}
		err = t.store.Transact(ctx, storage.Guard{Now: t.now(), Lease: &ref}, func(tx storage.Tx) error {
			if _, _, _, _, e := t.authorizedInTx(tx, digest); e != nil {
				return e
			}
			if hands {
				if e := t.holdFileInTx(tx, a.ExecutionID, handed); e != nil {
					return e
				}
			}
			if replayKey == "" {
				return nil
			}
			return putJSON(tx, requestNamespace, replayKey, toolbeltReplay{Hash: hash, Result: out, Execution: a.ExecutionID, At: t.now()})
		})
		return out, err
	}
	if c.Retry && requestID == "" && c.Operation == extension.CreateWork && c.Child != nil && c.Child.ID == "" {
		// Any other builtin made again finds what it did: the Event's
		// delivery, the ended child, the declaration.
		return out, interrupted(c.Operation)
	}
	var takenIn []domain.ID
	if c.Operation == extension.Wait || c.Operation == extension.DeclareOutcome {
		takenIn = t.takenIn(ctx, a.ExecutionID)
	}
	var owners []string
	if c.Operation == extension.CreateWork && c.Child != nil && len(c.Child.CorrelationKeys) > 0 {
		owners = t.keyOwners()
	}
	var refusal error
	transact := func(fn func(storage.Tx) error) error {
		return t.store.Transact(ctx, storage.Guard{Now: now, Lease: &ref}, fn)
	}
	if c.Operation == extension.ReadContext {
		// Reading the context changes nothing, so it needs neither the
		// writer nor a record to replay: made again, it reads again.
		replayKey = ""
		transact = func(fn func(storage.Tx) error) error { return storage.View(ctx, t.store, now, fn) }
	}
	err = transact(func(tx storage.Tx) error {
		out, refusal = extension.ToolResult{}, nil
		_, x, w, state, e := t.authorizedInTx(tx, digest)
		if errors.Is(e, extension.ErrAuthorityReleased) {
			again, e := releasing.repeatInTx(tx, state, e)
			if again != nil {
				out = again.Result
			}
			return e
		}
		if e != nil {
			return e
		}
		replay, e := t.replayInTx(tx, replayKey, hash)
		if e != nil || replay != nil {
			if replay != nil {
				out = replay.Result
			}
			return e
		}
		trigger, e := executionTriggerInTx(tx, x)
		if e != nil {
			return e
		}
		switch c.Operation {
		case extension.ReadContext:
			out.Context = w.Context
		case extension.Emit:
			if c.Event == nil {
				return extension.ErrInvalid
			}
			ev := *c.Event
			if !t.declaredEvent(ev.Type) || !contains(a.EventTypes, ev.Type) {
				return extension.ErrUndeclared
			}
			if t.sealedEvent(ev.Type) {
				// Only the declaring registration's operations emit it.
				return extension.ErrUnauthorized
			}
			if ev.CausationID != "" && ev.CausationID != trigger || ev.WorkID != "" && ev.WorkID != w.ID || ev.ExecutionID != "" && ev.ExecutionID != x.ID || ev.Source != "" && ev.Source != "execution/"+string(x.ID) {
				return extension.ErrUnauthorized
			}
			if ev.DeliveryID == "" || strings.HasPrefix(ev.Type, "core.") {
				return extension.ErrInvalid
			}
			if er := checkPayload("data", taskSchema, ev.Data); er != nil {
				return er
			}
			if ev.CorrelationKey != nil && !containsKey(w, *ev.CorrelationKey) {
				return extension.ErrUnauthorized
			}
			ev.WorkID, ev.ExecutionID, ev.Source = w.ID, x.ID, "execution/"+string(x.ID)
			ev.ID = domain.ID("emit/" + identity(string(x.ID), ev.DeliveryID))
			ev.ReceivedAt = now
			if ev.OccurredAt.IsZero() {
				ev.OccurredAt = now
			}
			accepted, _, er := AcceptDerivedInTx(tx, now, t.options.CausalLimits, w.ScopeID, trigger, ev)
			if errors.Is(er, ErrCausalRejected) {
				refusal = er
				return nil
			}
			if er != nil {
				return er
			}
			out.Event = &accepted
		case extension.CreateWork:
			if c.Child == nil {
				return extension.ErrInvalid
			}
			child := *c.Child
			if child.ScopeID != "" && child.ScopeID != w.ScopeID || child.ParentID != "" && child.ParentID != w.ID || child.State != "" && child.State != domain.WorkReady || child.Revision != 0 {
				return extension.ErrUnauthorized
			}
			if er := checkPayload("context", taskSchema, child.Context); er != nil {
				return er
			}
			if er := checkChildKeysInTx(tx, owners, child.CorrelationKeys); er != nil {
				return er
			}
			if child.ID == "" {
				seed := requestID
				if seed == "" {
					if seed, e = NewBearer(); e != nil {
						return e
					}
				}
				child.ID = domain.ID("child/" + identity(string(x.ID), seed))
			}
			var rejected error
			saved, er := t.router.createLinked(tx, w.ScopeID, w.ID, "", trigger, ChildRequest{ID: child.ID, Kind: child.Kind, Keys: child.CorrelationKeys, Context: child.Context}, &rejected)
			if er != nil {
				return er
			}
			if rejected != nil {
				refusal = rejected
				return nil
			}
			// The parent hears when the child ends on its lineage key.
			if _, er = claimLineageInTx(tx, w); er != nil {
				return er
			}
			created, er := tx.Event(domain.ID("work-created/" + identity(string(child.ID))))
			if er != nil {
				return er
			}
			out.Work, out.Event = &saved, &created
		case extension.CancelWork:
			if c.Cancel == nil || c.Cancel.Work == "" || len(c.Cancel.Reason) > extension.MaxCancelReason {
				return extension.ErrInvalid
			}
			child, er := cancelChildInTx(tx, now, t.options.CausalLimits, w, x, trigger, *c.Cancel)
			if er != nil {
				return er
			}
			out.Work, out.Event = &child.Work, &child.Event
		case extension.DeclareOutcome:
			if c.Outcome == nil {
				return extension.ErrInvalid
			}
			outcome := *c.Outcome
			// Refused here, the agent still has its turn to put it right.
			if outcome.Data, e = outcomeData(outcome.Data); e != nil {
				return e
			}
			if e = extension.ValidateResult(extension.Result{Outcome: outcome}); e != nil {
				return e
			}
			if outcome.Kind == domain.OutcomeWaiting {
				return extension.ErrInvalid
			}
			state.Declaration = &ToolbeltDeclaration{Epoch: ref.Epoch, TakenIn: takenIn, Outcome: &outcome}
			if e = putAttemptState(tx, state); e != nil {
				return e
			}
		case extension.Wait:
			if c.Wait == nil {
				return extension.ErrInvalid
			}
			if e = checkWait(*c.Wait, now); e != nil {
				return e
			}
			decl, er := t.declareWaitInTx(tx, x, w, state, trigger, *c.Wait, now)
			if er != nil {
				return er
			}
			decl.TakenIn = takenIn
			state.Declaration = decl
			if e = putAttemptState(tx, state); e != nil {
				return e
			}
			planned := *decl.Wait
			out.Wait = &planned
		}
		if c.Operation == extension.Wait || c.Operation == extension.DeclareOutcome {
			return releasing.putInTx(tx, out, t.now())
		}
		if replayKey != "" {
			return putJSON(tx, requestNamespace, replayKey, toolbeltReplay{Hash: hash, Result: out, Execution: a.ExecutionID, At: t.now()})
		}
		return nil
	})
	if err == nil && refusal != nil {
		// The refusal diagnostic committed without any associated effects.
		return extension.ToolResult{}, refusal
	}
	return out, err
}

// takenInTimeout bounds asking an executor what an attempt has taken in: the
// attempt's declaring call waits for the answer.
const takenInTimeout = 5 * time.Second

// takenIn is the injected input the execution has taken in by now. The caller
// records it with the declaration, in a transaction that starts after the
// answer: so whatever is named came before the declaration, by the order the
// host did things in and no clock of the executor's. An error names nothing,
// which keeps the input.
func (t *Toolbelt) takenIn(ctx context.Context, execution domain.ID) []domain.ID {
	if t.options.TakenIn == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, takenInTimeout)
	defer cancel()
	ids, err := t.options.TakenIn(ctx, execution)
	if err != nil {
		return nil
	}
	return ids
}

func (t *Toolbelt) replayInTx(tx storage.Tx, key, hash string) (*toolbeltReplay, error) {
	if key == "" {
		return nil, nil
	}
	var replay toolbeltReplay
	err := getJSON(tx, requestNamespace, key, &replay)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if replay.Hash != hash {
		return nil, ErrRequestConflict
	}
	return &replay, nil
}

// declareWaitInTx validates the predicate under the fence and allocates the
// wait/timer identities. The exclusive watermark defaults to the attempt's
// acknowledged input, so final registration backscans everything after it.
func (t *Toolbelt) declareWaitInTx(tx storage.Tx, x domain.Execution, w domain.Work, state AttemptState, trigger domain.ID, request extension.WaitRequest, now time.Time) (*ToolbeltDeclaration, error) {
	if len(request.Match.Keys) == 0 && len(request.Match.Types) == 0 {
		if request.Timeout == nil {
			return nil, extension.ErrInvalid
		}
		// A wait for a time alone. With no types it would end with any
		// Event on the Work's keys, so it names its own timeout's.
		request.Match.Types = []string{waitTimeoutType}
	}
	// A Wait is a subscription on its Work's keys (B04). A type-only request
	// subscribes on every key the Work owns. Work that owns none (made by an
	// operator or another Work without keys) is given its own key here, its
	// ID under core.work (domain.LineageKey), so any Work can wait and
	// whatever answers it (an alias, a child's end) has a key to arrive on.
	if len(request.Match.Keys) == 0 {
		if len(w.CorrelationKeys) == 0 {
			var err error
			if w, err = claimLineageInTx(tx, w); err != nil {
				return nil, err
			}
		}
		request.Match.Keys = append([]domain.CorrelationKey(nil), w.CorrelationKeys...)
	}
	for _, key := range request.Match.Keys {
		if !containsKey(w, key) {
			return nil, extension.ErrUnauthorized
		}
	}
	for _, name := range request.Match.Types {
		if !validType(name) {
			return nil, extension.ErrInvalid
		}
	}
	// A description is for operator views: an agent's or an extension's
	// that does not fit is cut to one line within the limit, never refused.
	request.Description = extension.Clip(request.Description, extension.MaxWaitDescription)
	if request.Description == "" && request.Timeout != nil {
		request.Description = extension.DueDescription(*request.Timeout)
	}
	after := request.AfterSequence
	if after == 0 {
		after = state.ObservedSequence
	}
	max, err := tx.LatestSequence()
	if err != nil {
		return nil, err
	}
	if after > max || after < state.ObservedSequence {
		return nil, extension.ErrInvalid
	}
	if err = childEndReachableInTx(tx, w, request.Match, after); err != nil {
		return nil, err
	}
	suffix := identity(string(x.ID), fmt.Sprint(state.Epoch))
	wait := domain.Wait{ID: domain.ID("wait/" + suffix), WorkID: w.ID, ExecutionID: x.ID, State: domain.WaitActive, Match: domain.EventMatch{Keys: append([]domain.CorrelationKey(nil), request.Match.Keys...), Types: append([]string(nil), request.Match.Types...)}, AfterSequence: after, Description: request.Description}
	decl := &ToolbeltDeclaration{Epoch: state.Epoch, Wait: &wait}
	if request.Timeout != nil {
		if !request.Timeout.After(now) || request.Timeout.Sub(now) > maxWaitTimeout {
			return nil, extension.ErrInvalid
		}
		timerID := domain.ID("wait-timeout/" + suffix)
		wait.TimeoutTimerID = timerID
		event := domain.Event{ID: timerID, Type: waitTimeoutType, Source: "core.timer", DeliveryID: string(timerID), CausationID: trigger, WorkID: w.ID, ExecutionID: x.ID, OccurredAt: *request.Timeout}
		decl.Timer = &domain.Timer{ID: timerID, FireAt: *request.Timeout, Event: event}
	}
	return decl, nil
}

// declarationInTx returns the current segment's toolbelt declaration, if any.
func declarationInTx(tx storage.Tx, ref domain.LeaseRef) (*ToolbeltDeclaration, error) {
	state, err := attemptState(tx, ref.ExecutionID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil || state.Declaration == nil || state.Declaration.Epoch != ref.Epoch {
		return nil, err
	}
	return state.Declaration, nil
}

// armDeclaredTimerInTx stores a declared wait timeout in the registration
// transaction so a failed registration cannot leave a stray timeout behind.
func armDeclaredTimerInTx(tx storage.Tx, now time.Time, scope domain.ID, timer domain.Timer) error {
	timer.Event.ReceivedAt = now
	if timer.Event.Data.Schema == "" {
		// A timer kept in a record comes back with its absent payload as a
		// JSON null, which storage refuses.
		timer.Event.Data = domain.Payload{}
	}
	if err := tx.PutTimer(timer, 0); err != nil {
		return err
	}
	return putJSON(tx, timerNamespace, timerKey(timer.ID), timerMetadata{ScopeID: scope})
}

var _ extension.Toolbelt = (*Toolbelt)(nil)
var _ extension.TokenIssuer = (*Toolbelt)(nil)
var _ extension.Registrar = (*Toolbelt)(nil)
