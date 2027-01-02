// Package management serves the local authenticated management and toolbelt
// API (B05) over an owner-only Unix socket, calling generic runtime operations.
package management

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

const (
	idempotencyNamespace = "core.management.idempotency"
	maxBody              = 1 << 20
	idempotencyRetention = 30 * 24 * time.Hour
)

type Options struct {
	Store     storage.Store
	Artifacts storage.Artifacts
	// History reads Events across the live log and an archive; its zero
	// value reads the live log.
	History  storage.EventHistory
	Now      func() time.Time
	Control  *runtime.Control
	Toolbelt *runtime.Toolbelt
	// Git is the toolbelt's git transport (NewGitTransport when nil).
	Git        *GitTransport
	Config     *ConfigService
	Version    string
	InstanceID string
	// Components supplies safe readiness diagnostics, each component's
	// state ("ready" or a short code such as "stalled"); nil adds none
	// beyond the database. Phase is the daemon's phase (PhaseStarting,
	// PhaseRunning, PhaseStopping); nil is running.
	Components func(context.Context) map[string]string
	Phase      func() string
	// Quiescence answers GET /quiescence: what is in flight and when the
	// daemon is next due (optional: without it the route is unavailable).
	// RequestServed is told of each request served, other than the reads a
	// waker polls (health and quiescence).
	Quiescence func(context.Context) (Quiescence, error)
	// StopIfQuiescent answers POST /quiescence/stop: it stops the daemon
	// only if it is quiescent, running inTx in the transaction that records
	// the stop (optional: without it the route is unavailable).
	StopIfQuiescent func(ctx context.Context, inTx func(storage.Tx) error) (QuiescenceStop, error)
	// Drain reads, begins and ends the daemon's drain (optional: without it
	// the routes are unavailable).
	Drain DrainControl
	// Backups takes a backup bundle on request and says what became of one
	// (optional: without it the routes are unavailable).
	Backups BackupControl
	// Portability answers GET /portability: what is tied to this machine
	// (optional: without it the route is unavailable).
	Portability   func(context.Context) (Portability, error)
	RequestServed func()
	CursorKey     []byte
	// Doctor inputs, all optional: ingress state for reconcile lag and loss
	// declarations, the scheduler for pinned-executor checks, a resolver for
	// explicit check_secrets runs and extension-contributed checks (telemetry
	// exporters, host watches, connection reachability).
	Ingress   *runtime.Ingress
	Scheduler *runtime.Scheduler
	Resolver  *config.Resolver
	Checks    []func(context.Context) runtime.Check
	// DeepChecks run only for check_secrets=true: they resolve credentials
	// and may call external services (connection authentication).
	DeepChecks []func(context.Context) runtime.Check
	// Capacity reports each capacity pool's slots for GET /capacity
	// (optional: without it the endpoint lists no pools).
	Capacity func(context.Context) ([]Pool, error)
	// Annotate contributes the host's own context to GET /work/{id} (a
	// capacity wait, say). It reads host state only and is not bounded.
	Annotate func(context.Context, domain.Work) []Annotation
	// Annotators are the extensions that annotate Work, by name. GET
	// /work/{id} asks them concurrently, each like an action provider's
	// call: within the provider timeout and the view deadline, and skipped
	// while it is known to be timing out (providerHealth). Optional.
	Annotators func() []Annotator
	// Describers are the extensions that say what their own Events are to a
	// person reading a Work's history, by the name their Event families are
	// prefixed by. GET /events?with=description asks them within the
	// provider timeout and the view deadline, as Annotators. Optional.
	Describers func() map[string]extension.EventDescriber
	// Addresses are the extensions that say where outside services send
	// what their entries take, by name, which their sources are prefixed
	// by. GET /addresses asks them as Annotators. Optional.
	Addresses func() map[string]AddressProvider
	// Choices is what a field of a configured entry can name in the outside
	// service (extension.ChoiceProvider). storage.ErrNotFound or
	// extension.ErrUnsupported means there is no such entry, or its type
	// declares no choices for the field. Optional.
	Choices func(ctx context.Context, q extension.ChoiceQuery) (extension.ChoiceList, error)
	// Probe runs one of the read-only probes the host and its extensions
	// offer (extension.SetupProbe), for an admin. A probe that failed is an
	// extension.ProbeError, and one nobody offers storage.ErrNotFound.
	// Optional.
	Probe func(ctx context.Context, r ProbeRun) (extension.ProbeResult, error)
	// SignIns runs the extensions' sign-ins (extension.SignInProvider), for
	// an admin. Optional.
	SignIns SignIns
	// Actions returns the extension action providers of a scope by
	// provider name (an extension entry or package). Optional.
	Actions func(ctx context.Context, scope domain.ID) map[string]extension.ActionProvider
	// Attach returns the attach command of the Work's latest attempt's
	// executor registration (ErrAttachUnsupported, ErrNothingToAttach).
	Attach func(ctx context.Context, executor string, work domain.Work) (AttachSpec, error)
	// ContainerAttach makes an attach container for Work whose session ran
	// in a container: under the binding's current policy, with the Work's
	// home and workspace, pinned and recorded in the execution's history.
	// ContainerDetach removes one of the Work's attach containers.
	ContainerAttach func(ctx context.Context, executor string, work domain.Work, execution domain.ID) (ContainerAttachment, error)
	ContainerDetach func(ctx context.Context, work domain.Work, ref string) error
	// StartTerminal runs an attach process on the host under a
	// pseudo-terminal, for GET /work/{id}/terminal (optional: without it
	// the route answers attach_unsupported).
	StartTerminal func(ctx context.Context, spec TerminalSpec) (TerminalProcess, error)
	// Live returns a running attempt's output so far from its executor
	// registration (ErrLiveUnsupported, ErrNotLive).
	Live func(ctx context.Context, executor string, execution domain.ID, tail int64) ([]extension.LiveOutput, error)
	// Continuity shows and clears what a Work's executor registration keeps
	// for it between attempts (ErrContinuityUnsupported, ErrNoContinuity).
	Continuity Continuity
	// Eraser erases what ended Work holds (optional: without it the route
	// answers erase_unavailable).
	Eraser WorkEraser
	// AdmitTrace refuses a route trace's Event that acceptance would refuse
	// from its source: a type the source never sends, or a payload its
	// extension may not write (optional: without it only the envelope is
	// checked, by runtime.CheckTraceEvent).
	AdmitTrace func(scope domain.ID, e domain.Event) error
	// ConfigCandidate is the configuration a Work proposes, from the
	// extension that owns its kind (extension.ConfigCandidate), with the
	// text the host holds behind its handle (optional: without it, no Work
	// has one).
	ConfigCandidate func(ctx context.Context, w domain.Work) (ConfigCandidate, error)
	// Pages are the pages extensions contribute to the web view (GET
	// /pages; optional: without it there are none).
	Pages func() []Page
	// Extensions are the installed extension packages (GET /extensions;
	// optional: without it there are none, and each source shows as its
	// name): each one's display name, version and whether it is running.
	Extensions func() []Extension
	// Nudge asks the host loop for an immediate pass (optional).
	Nudge func()
	// SecretChanged is told that a stored secret was changed, once whatever
	// reads it next gets the new value (optional).
	SecretChanged func()
	// ProviderTimeout and ViewDeadline time the action providers' calls for
	// actions and panels: one call to the named provider (default
	// DefaultProviderTimeout) and all of one request's calls (default
	// DefaultViewDeadline). Tests inject them; nil uses the defaults.
	ProviderTimeout func(provider string) <-chan time.Time
	ViewDeadline    func() <-chan time.Time
	// Secrets is the daemon's secret store, which /secrets writes to
	// (optional: without it those routes answer secrets_unavailable).
	Secrets *config.SecretStore
	// Observer receives the host-observed provider.* records, an action
	// provider's call starting or stopping to time out, and the operator.*
	// records of administrative calls (optional).
	Observer observability.Observer
	// Verifiers finds the credential verifier of a type, which the
	// trusted issuers (/auth/issuers) name: the packages' declared
	// verifiers (optional: without it no issuer can be trusted, and only
	// the credentials the host issued authenticate).
	Verifiers func(typ string) (Verifier, bool)
	// StartVerifier starts the package that provides a verifier type when
	// none running does (optional). Only an admin storing an issuer of
	// that type calls it (PUT /auth/issuers/{id}); a credential check
	// never does, so an unauthenticated request can't start a process.
	StartVerifier func(ctx context.Context, typ string)
	// ExtensionKind reports whether an installed package acts for people
	// of kind itself (Host.Act's caller kind is the package's name), so
	// no client credential may be let act for that kind (optional: without
	// it no kind is a package's).
	ExtensionKind func(kind string) bool
	// Releases installs releases of the daemon's own binary (POST
	// /releases/install; optional: without it, as for a daemon whose
	// binary a package manager, an image or a fleet manages, that route
	// answers updates_off).
	Releases Releases
	// Refusals budgets the audit records of refused credentials. A daemon
	// gives every generation's server the same one, so an apply starts no
	// new budget, and has it record what was left out
	// (RefusalAudit.Record). Optional: the server keeps its own.
	Refusals *RefusalAudit
	// Diagnostic receives safe codes for what the server could not do
	// beside answering a request (audit_unrecorded: an audit record it
	// could not write after the call it describes was settled). Optional;
	// it must not block.
	Diagnostic func(code string)
	// Unexplained receives each error a request failed with that the server
	// has no wording for: its caller is told only 503 unavailable, so this
	// is the one place the reason is kept. Optional; it must not block.
	Unexplained func(Unexplained)
}

// Unexplained is a request that failed with an error the server has no
// wording for. Err may hold internal detail, so it is for the operator's
// log, never the caller.
type Unexplained struct {
	// RequestID is the request_id the caller was answered with.
	RequestID string
	// Route is the route as the audit ledger names it, "POST
	// /v1/toolbelt/call", or "unknown" when none matched.
	Route string
	// Operation is the toolbelt operation called, and Execution the run
	// whose socket the request came in on. Empty for any other request.
	Operation string
	Execution domain.ID
	Err       error
}

type Server struct {
	o        Options
	failing  *providerHealth
	verified verifiedCache
}

func NewServer(o Options) (*Server, error) {
	if o.Store == nil || o.Now == nil || o.Control == nil || o.Toolbelt == nil || o.Config == nil {
		return nil, storage.ErrInvalid
	}
	if len(o.CursorKey) == 0 {
		o.CursorKey = make([]byte, 32)
		if _, err := rand.Read(o.CursorKey); err != nil {
			return nil, err
		}
	}
	if o.Git == nil {
		o.Git = NewGitTransport(nil, o.Now)
	}
	if o.Refusals == nil {
		o.Refusals = NewRefusalAudit(o.Now)
	}
	return &Server{o: o, failing: newProviderHealth()}, nil
}

type apiError struct {
	status  int
	code    string
	message string
	details []config.Diagnostic
	// unexplained is the error behind an answer that says nothing of it,
	// for Options.Unexplained; nil when the answer explains itself.
	unexplained error
}

func (e *apiError) Error() string { return e.code }
func fail(status int, code, message string) *apiError {
	return &apiError{status: status, code: code, message: message}
}

// mapError never discloses backend/provider error text.
var refusalCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func mapError(err error) *apiError {
	var api *apiError
	var invalid *config.ValidationError
	var refusal *extension.OperationError
	var inUse *ScopeInUseError
	var identity *runtime.IdentityError
	var input *runtime.InputError
	switch {
	case errors.As(err, &api):
		return api
	case errors.As(err, &refusal):
		code := refusal.Code
		if !refusalCode.MatchString(code) {
			code = "operation_refused"
		}
		msg := strings.ToValidUTF8(refusal.Message, "")
		if len(msg) > 500 {
			msg = strings.ToValidUTF8(msg[:500], "")
		}
		if strings.TrimSpace(msg) == "" {
			msg = "the operation refused the request"
		}
		return fail(422, code, msg)
	case errors.As(err, &invalid):
		return &apiError{status: http.StatusUnprocessableEntity, code: "invalid_config", message: "configuration is invalid", details: invalid.Diagnostics}
	case errors.Is(err, storage.ErrNotFound):
		return fail(404, "not_found", "target not found")
	case errors.Is(err, runtime.ErrRevision):
		return fail(409, "revision_conflict", "expected revision is stale")
	case errors.Is(err, runtime.ErrRequestConflict):
		return fail(409, "idempotency_conflict", "request identity reused with a different request")
	case errors.Is(err, ErrGenerationConflict):
		return fail(409, "generation_conflict", "expected generation is stale")
	case errors.As(err, &inUse):
		return fail(409, "scope_in_use", inUse.Detail())
	case errors.Is(err, runtime.ErrScopeInactive):
		return fail(409, "scope_inactive", "the scope is disabled or no longer in the configuration")
	case errors.Is(err, runtime.ErrBudgetPinned):
		return fail(409, config.PolicyDenied, "the daemon's policy sets a budget this Work is over, and a release doesn't pass it; only the person running the daemon can raise it")
	case errors.Is(err, runtime.ErrGateHold):
		return fail(409, "gate_hold", "a start gate holds this Work until its approval request is answered; answer it, or cancel the Work")
	case errors.Is(err, runtime.ErrInterruptUnsupported):
		return fail(422, "interrupt_unsupported", "the running attempt's executor does not support interrupt; cancel the turn instead")
	case errors.Is(err, runtime.ErrHeld):
		return fail(409, "hold_conflict", "the Work is already held, or not held")
	case errors.Is(err, runtime.ErrTerminalOpen):
		return fail(409, "terminal_open", "a terminal is open on this Work; it releases the Work when it ends")
	case errors.Is(err, ErrNothingToAttach):
		return fail(409, "nothing_to_attach", "the Work's executor has nothing to attach to yet")
	case errors.Is(err, ErrAttachUnsupported):
		return fail(422, "attach_unsupported", "the Work's executor does not support attach")
	case errors.Is(err, ErrAttachSandboxed):
		return fail(422, "attach_sandboxed", "the Work ran in a sandbox; attach would run its session on the host, outside it, where hooks and MCP servers the agent wrote into the workspace would run as you")
	case errors.Is(err, ErrNotLive):
		return fail(409, "not_live", "the run is not running; its output is in its artifacts")
	case errors.Is(err, ErrLiveUnsupported):
		return fail(422, "live_unsupported", "the run's executor does not show output while it runs")
	case errors.Is(err, ErrNoContinuity):
		return fail(409, "no_continuity", "the Work's executor keeps nothing for it")
	case errors.Is(err, ErrContinuityUnsupported):
		return fail(422, "continuity_unsupported", "the Work's executor does not show or clear what it keeps for the Work")
	case errors.Is(err, config.ErrUnknownInclude):
		return fail(404, "not_found", "no submitted include of that name; the config file declares it as an include with a name and parent")
	case errors.Is(err, ErrFragmentConflict):
		return fail(409, "fragment_conflict", "expected_hash is no longer the include's fragment: read it again and apply over the current one")
	case errors.Is(err, ErrIncludeMoved):
		return fail(403, "forbidden_scope", "the config file has moved this include under a scope no grant of configure covers")
	case errors.Is(err, ErrHashMismatch):
		return fail(422, "candidate_hash_mismatch", "candidate hash does not match the submitted config")
	case errors.As(err, &identity):
		return fail(409, "identity_conflict", "what an event names must agree: "+identity.Reason)
	case errors.Is(err, storage.ErrConflict), errors.Is(err, runtime.ErrNotEligible), errors.Is(err, storage.ErrClaimed):
		return fail(409, "state_conflict", "target state does not allow this operation")
	case errors.Is(err, runtime.ErrCausalRejected):
		return fail(429, "causal_limit", "causal depth or rate bound reached")
	case errors.Is(err, extension.ErrAuthorityReleased):
		return fail(403, "authority_released", "this execution already declared a wait or its outcome, which released its authority: no further calls are accepted in this run (a wait resumes the Work in a new run with fresh authority). Nothing more can be done in this turn: end it now, and say in your status what this call would have done and that it was not done (a hand-off not made, a reply not sent)")
	case errors.Is(err, extension.ErrAuthorityRecovering):
		return fail(503, "authority_recovering", "this run's lease lapsed (the host slept or stalled) and recovery is restoring its authority; the call did not run: make it again with the run's current credential in a few seconds")
	case errors.Is(err, extension.ErrUnauthorized), errors.Is(err, storage.ErrLeaseLost):
		return fail(403, "forbidden", "execution authority rejected")
	case errors.Is(err, extension.ErrFileTooLarge):
		return fail(413, "file_too_large", strings.ToValidUTF8(err.Error(), ""))
	case errors.Is(err, extension.ErrUndeclared):
		return fail(403, "undeclared", "operation or event family is not declared or allowed")
	case errors.As(err, &input):
		return fail(422, "invalid_request", input.Reason)
	case errors.Is(err, storage.ErrInvalid), errors.Is(err, extension.ErrInvalid), errors.Is(err, extension.ErrUnsupported):
		return fail(422, "invalid_request", "request is semantically invalid")
	}
	api = fail(503, "unavailable", "storage or runtime unavailable; retry")
	api.unexplained = err
	return api
}

type principal struct {
	operator bool
	tokenID  string
	token    string
	// name is the operator's name (LocalOperatorName for the owner's own
	// credential); empty for an execution token.
	name string
	// role is the operator's role (RoleAdmin for the owner). An operator
	// a trusted issuer names has the role its groups map to, "" (which may
	// nothing) when none does.
	role string
	// issuer is the trusted issuer that verified the credential, "" for
	// one the host issued. The operator's name is then issuer:subject.
	issuer string
	// grants are the operator's roles at scopes, each covering its
	// scope's subtree, beside its daemon-wide role (see Grant).
	grants []Grant
	// actFor is the kind of subject the credential may act for ("" for
	// none; see subject.go).
	actFor string
	// kind is a subject's caller kind when it is not an operator (an
	// acme-ui:alice the client vouches for); "" is an operator.
	kind string
	// subject is who the request acts for, when the client names one:
	// what it does is recorded as the subject's, through the client, and
	// is authorised as both. nil acts as the client itself.
	subject *principal
}

// may reports whether the operator's daemon-wide role is at least role:
// the client's own and, acting for an operator, that operator's too.
func (p principal) may(role string) bool {
	return p.ownMay(role) && (p.subject == nil || !p.subject.operator || p.subject.ownMay(role))
}

// ownMay reports whether p's own daemon-wide role, never a subject's, is
// at least role.
func (p principal) ownMay(role string) bool { return roleRank[p.role] >= roleRank[role] }

func forbiddenRole(p principal, role string) error {
	through := ""
	if sub := p.subject; sub != nil && sub.operator && (!sub.ownMay(role) && p.ownMay(role) || !sub.ownMayAnywhere(role)) {
		// The subject is what lacks the role: name it, and the client it
		// came through.
		p, through = *sub, " (acting through "+p.caller().String()+")"
	}
	return withThrough(forbiddenOwnRole(p, role), through)
}

// withThrough adds to a refusal's message the client a subject's request
// came through.
func withThrough(err error, through string) error {
	if api, ok := err.(*apiError); ok && through != "" {
		api.message += through
	}
	return err
}

func forbiddenOwnRole(p principal, role string) error {
	if p.role == "" && len(p.grants) > 0 {
		return fail(403, "forbidden_role", "operator "+p.name+" holds "+role+" only at the scopes it is granted, and this needs "+role+" daemon-wide or a grant of it")
	}
	if p.role == "" {
		return fail(403, "forbidden_role", "operator "+p.name+" has no role: none of its groups maps to one in issuer "+p.issuer+"'s group table; this needs "+role)
	}
	return fail(403, "forbidden_role", "operator "+p.name+" has role "+p.role+"; this needs "+role)
}

// actor is who the request acts as, kind:id, as recorded on what it does:
// the subject the client names, else the operator itself.
func (p principal) actor() string { return p.acting().caller().String() }

// via is the client a subject's request came through, kind:id, recorded
// beside the actor; "" when the operator acts as itself.
func (p principal) via() string {
	if p.subject == nil {
		return ""
	}
	return p.caller().String()
}

// acting is the subject the request acts for, else p.
func (p principal) acting() principal {
	if p.subject != nil {
		return *p.subject
	}
	return p
}

// caller is p itself as an action caller (never its subject's: see
// acting).
func (p principal) caller() extension.Caller {
	kind := p.kind
	if kind == "" {
		kind = extension.CallerOperator
	}
	return extension.Caller{Kind: kind, ID: p.name}
}

// keyPrefix namespaces the operator's Idempotency-Keys, which handlers
// turn into durable delivery identities. A named operator's is its actor,
// whose name holds no "/". An issuer's operator's subject may hold any
// printable character and be 256 long, so its prefix carries the
// subject's digest instead: fixed-length hex, so no subject and key can
// make another's prefixed key, and the prefixed key stays within a
// delivery ID's 256 characters.
//
// Acting for a subject, the prefix adds the subject's digest, so the same
// key from two people through one client is two requests.
func (p principal) keyPrefix() string {
	prefix := p.caller().String()
	if p.issuer != "" {
		sum := sha256.Sum256([]byte(strings.TrimPrefix(p.name, p.issuer+":")))
		prefix = extension.CallerOperator + ":" + p.issuer + ":" + hex.EncodeToString(sum[:])
	}
	if p.subject != nil {
		sum := sha256.Sum256([]byte(p.subject.caller().String()))
		prefix += "/for:" + hex.EncodeToString(sum[:16])
	}
	return prefix
}

// local is the owner's own credential, which keeps the request keys and
// idempotency slots it always had.
func (p principal) local() bool { return p.name == LocalOperatorName }

func requestID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "req_" + hex.EncodeToString(b)
}

type executionKey struct{}

// ExecutionHandler serves one execution's toolbelt socket: it answers only
// toolbelt calls, and only for that execution. Operator endpoints are not
// found on it, operator credentials are refused, and an execution token
// issued to any other execution fails the call's execution assertion.
func (s *Server) ExecutionHandler(id domain.ID) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), executionKey{}, id)))
	})
}

// scopedExecution is the execution whose socket a request arrived on, or ""
// on the management socket.
func scopedExecution(ctx context.Context) domain.ID {
	id, _ := ctx.Value(executionKey{}).(domain.ID)
	return id
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rid := requestID()
	w.Header().Set("X-Request-Id", rid)
	c := &call{ctx: r.Context(), r: r, w: w}
	if err := s.serve(c); err != nil {
		api := mapError(err)
		s.unexplained(c, rid, api.unexplained)
		body := map[string]any{"code": api.code, "message": api.message, "request_id": rid}
		if len(api.details) > 0 {
			details := make([]map[string]string, 0, len(api.details))
			for _, d := range api.details {
				details = append(details, map[string]string{"path": d.Path, "code": d.Code, "message": d.Message})
			}
			body["details"] = details
		}
		writeJSON(w, api.status, map[string]any{"error": body})
		return
	}
	if s.o.RequestServed != nil {
		if p := strings.TrimSuffix(r.URL.Path, "/"); !strings.HasSuffix(p, "/health") && !strings.HasSuffix(p, "/quiescence") {
			s.o.RequestServed()
		}
	}
}

// unexplained reports the error behind c's answer when the answer says
// nothing of it (err is nil when it does). A request whose caller hung up
// fails for that reason alone, and nobody is left holding its request ID.
func (s *Server) unexplained(c *call, rid string, err error) {
	if err == nil || s.o.Unexplained == nil || errors.Is(err, context.Canceled) && c.r.Context().Err() != nil {
		return
	}
	s.o.Unexplained(Unexplained{RequestID: rid, Route: auditAction(c.rt), Operation: c.operation, Execution: scopedExecution(c.r.Context()), Err: err})
}

// CodeStarting is the error code of every answer from a daemon that holds its
// state but doesn't serve yet.
const CodeStarting = "starting"

// StartingHandler answers every request for a daemon that is still starting
// with what it is doing. It reads no credential, since there is no state open
// to check one against, so it is only for the owner-only socket.
func StartingHandler(message func() string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rid := requestID()
		w.Header().Set("X-Request-Id", rid)
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"code": CodeStarting, "message": message(), "request_id": rid}})
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) authenticate(ctx context.Context, r *http.Request) (principal, error) {
	header := r.Header.Get("Authorization")
	token, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || token == "" || len(token) > maxBearer {
		return principal{}, fail(401, "unauthenticated", "missing or invalid bearer token")
	}
	p, found, err := s.issuedOperator(ctx, token)
	if err != nil || found {
		return p, err
	}
	known, err := s.o.Toolbelt.Known(ctx, token)
	if err != nil {
		return principal{}, err
	}
	if known {
		return principal{token: token}, nil
	}
	// Not a credential the host issued: a trusted issuer's, or none.
	return s.verifyIssued(ctx, token)
}

// issuedOperator is the operator credential the host issued with token,
// if it issued one: refused once it is revoked or expired.
func (s *Server) issuedOperator(ctx context.Context, token string) (principal, bool, error) {
	digest := runtime.TokenDigest(token)
	var record operatorRecord
	found := false
	err := s.read(ctx, func(tx storage.Tx) error {
		record, found = operatorRecord{}, false
		b, err := tx.Get(authNamespace, "operator/"+digest)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return json.Unmarshal(b, &record)
	})
	if err != nil || !found {
		return principal{}, false, err
	}
	// A refused credential authenticates no one, but the audit ledger
	// names it (by its ID, never its token) beside the refusal.
	refused := principal{tokenID: record.TokenID, name: record.name()}
	if record.Revoked {
		return refused, true, fail(401, "unauthenticated", "credential revoked")
	}
	if record.expired(s.o.Now()) {
		return refused, true, fail(401, "unauthenticated", "credential expired")
	}
	return principal{operator: true, tokenID: record.TokenID, token: token, name: record.name(), role: record.role(), grants: record.Grants, actFor: record.ActFor}, true, nil
}

// maxBearer is the longest bearer credential the host reads: room for an
// identity provider's signed token, which is far longer than the host's
// own.
const maxBearer = 16 << 10

// bodyLimit is the most a mutation route reads of a request body: maxBody,
// except a toolbelt operation call, whose input may carry a file inline
// (protocol.MaxOperationFileBytes, as base64) and is bounded by what one
// extension protocol message carries to the operation. A built-in
// operation's call is held to maxBody once decoded (toolbeltCall).
func bodyLimit(rt *route) int {
	if rt.method == "POST" && slices.Equal(rt.pattern, []string{"toolbelt", "call"}) {
		return protocol.MaxOperationInputBytes
	}
	return maxBody
}

type route struct {
	method  string
	pattern []string // "*" captures one segment
	// target is what the route acts on, whose scope a scoped grant must
	// cover (see target).
	target   target
	mutation bool
	idem     bool
	handler  handlerSpec
}

type call struct {
	ctx     context.Context
	r       *http.Request
	w       http.ResponseWriter
	who     principal
	params  []string
	body    []byte
	key     string
	written bool
	// reach is the scopes the operator's grants cover for this route's
	// role, when it doesn't hold the role daemon-wide; nil means every
	// scope. Lists keep only what it covers (sees, scopes).
	reach map[domain.ID]bool
	// rt is the route matched, nil before one is. target and detail are
	// what the handler noted for the call's audit record (note), and
	// recorded that it recorded its success in its own transaction
	// (auditInTx).
	rt *route
	// in is the request the route's handler decodes its body into.
	in       any
	target   string
	detail   map[string]string
	recorded bool
	// operation is the toolbelt operation the call names.
	operation string
}

var routes = []route{
	{"GET", []string{"health"}, targetAny, false, false, respond((*Server).health)},
	{"GET", []string{"capacity"}, targetDaemon, false, false, respond((*Server).capacity)},
	{"GET", []string{"plan-usage"}, targetList, false, false, respond((*Server).planUsage)},
	{"GET", []string{"usage"}, targetList, false, false, respond((*Server).usage)},
	{"GET", []string{"quiescence"}, targetDaemon, false, false, respond((*Server).quiescence)},
	{"POST", []string{"quiescence", "stop"}, targetDaemon, true, false, accept((*Server).stopIfQuiescent)},
	{"GET", []string{"drain"}, targetDaemon, false, false, respond((*Server).drainStatus)},
	{"GET", []string{"portability"}, targetDaemon, false, false, respond((*Server).portability)},
	{"POST", []string{"drain"}, targetDaemon, true, false, accept((*Server).drainBegin)},
	{"DELETE", []string{"drain"}, targetDaemon, true, false, respond((*Server).drainEnd)},
	{"POST", []string{"backups"}, targetDaemon, true, false, accept((*Server).requestBackup, 202)},
	{"GET", []string{"backups", "*"}, targetDaemon, false, false, respond((*Server).getBackup)},
	{"GET", []string{"schema"}, targetAny, false, false, respond((*Server).schema)},
	{"GET", []string{"scopes"}, targetList, false, false, respond((*Server).listScopes)},
	{"GET", []string{"scopes", "*"}, targetScope, false, false, respond((*Server).getScope)},
	{"GET", []string{"work"}, targetList, false, false, respond((*Server).listWork)},
	{"GET", []string{"work", "facets"}, targetList, false, false, respond((*Server).workFacets)},
	{"GET", []string{"work", "*"}, targetWork, false, false, respond((*Server).getWork)},
	{"GET", []string{"work", "*", "actions"}, targetWork, false, false, respond((*Server).listWorkActions)},
	{"GET", []string{"scopes", "*", "actions"}, targetScope, false, false, respond((*Server).listScopeActions)},
	{"GET", []string{"work", "*", "panels"}, targetWork, false, false, respond((*Server).listWorkPanels)},
	{"GET", []string{"work", "*", "flow"}, targetWork, false, false, respond((*Server).workFlow)},
	{"GET", []string{"work", "*", "continuity"}, targetWork, false, false, respond((*Server).workContinuity)},
	// A WebSocket opens with a GET, but this acts on the Work: requiredRole
	// and audited treat it as the control it is.
	{"GET", []string{"work", "*", "terminal"}, targetWork, false, false, raw((*Server).openTerminal, 101)},
	// A candidate's text is the whole daemon's config, so it is read
	// daemon-wide, as GET /config is.
	{"GET", []string{"work", "*", "config-candidate"}, targetDaemon, false, false, respond((*Server).configCandidate)},
	{"GET", []string{"pages"}, targetDaemon, false, false, respond((*Server).listPages)},
	{"GET", []string{"extensions"}, targetAny, false, false, respond((*Server).listExtensions)},
	{"GET", []string{"addresses"}, targetList, false, false, respond((*Server).listAddresses)},
	{"POST", []string{"addresses", "*", "reveal"}, targetDaemon, true, false, accept((*Server).revealAddress)},
	{"POST", []string{"probes", "*"}, targetDaemon, true, false, accept((*Server).runProbe)},
	{"GET", []string{"sign-ins"}, targetDaemon, false, false, respond((*Server).listSignIns)},
	{"POST", []string{"sign-ins", "*"}, targetDaemon, true, false, accept((*Server).startSignIn)},
	{"POST", []string{"sign-ins", "*", "complete"}, targetDaemon, true, false, accept((*Server).completeSignIn)},
	{"DELETE", []string{"sign-ins", "*"}, targetDaemon, true, false, accept((*Server).forgetSignIn)},
	{"GET", []string{"scopes", "*", "panels"}, targetScope, false, false, respond((*Server).listScopePanels)},
	{"GET", []string{"scopes", "*", "extensions", "*", "*", "choices", "*"}, targetScope, false, false, respond((*Server).listChoices)},
	{"GET", []string{"scopes", "*", "route", "samples"}, targetScope, false, false, respond((*Server).routeSamples)},
	{"GET", []string{"events"}, targetList, false, false, respond((*Server).listEvents)},
	{"GET", []string{"events", "*"}, targetEvent, false, false, respond((*Server).getEvent)},
	{"GET", []string{"events", "*", "route"}, targetEvent, false, false, respond((*Server).eventRoute)},
	{"GET", []string{"executions"}, targetList, false, false, respond((*Server).listExecutions)},
	{"GET", []string{"executions", "*"}, targetExecution, false, false, respond((*Server).getExecution)},
	{"GET", []string{"waits"}, targetList, false, false, respond((*Server).listWaits)},
	{"GET", []string{"waits", "*"}, targetWait, false, false, respond((*Server).getWait)},
	{"GET", []string{"runs"}, targetList, false, false, respond((*Server).listRuns)},
	{"GET", []string{"runs", "*"}, targetExecution, false, false, respond((*Server).getRun)},
	{"GET", []string{"runs", "*", "live"}, targetExecution, false, false, respond((*Server).liveRun)},
	{"GET", []string{"doctor"}, targetDaemon, false, false, respond((*Server).doctor)},
	{"GET", []string{"config"}, targetDaemon, false, false, respond((*Server).config)},
	{"GET", []string{"config", "export"}, targetDaemon, false, false, respond((*Server).exportConfig)},
	{"GET", []string{"artifacts"}, targetList, false, false, respond((*Server).listArtifacts)},
	{"GET", []string{"artifacts", "*", "content"}, targetArtifact, false, false, raw((*Server).artifactContent, 200, 206)},
	{"POST", []string{"events"}, targetBodyScope, true, true, accept((*Server).postEvent, 200, 201)},
	{"POST", []string{"work"}, targetBodyScope, true, true, accept((*Server).postWork, 201)},
	{"POST", []string{"work", "*", "cancel"}, targetWork, true, true, accept((*Server).cancelWork, 202)},
	{"POST", []string{"work", "*", "retry"}, targetWork, true, true, accept((*Server).retryWork, 202)},
	{"POST", []string{"work", "*", "wake"}, targetWork, true, true, accept((*Server).wakeWork, 202)},
	{"POST", []string{"work", "*", "rebind"}, targetWork, true, true, accept((*Server).rebindWork, 202)},
	{"POST", []string{"work", "*", "hold"}, targetWork, true, true, accept((*Server).holdWork, 202)},
	{"POST", []string{"work", "*", "interrupt"}, targetWork, true, true, accept((*Server).interruptWork, 202)},
	{"POST", []string{"work", "*", "release"}, targetWork, true, true, accept((*Server).releaseWork, 202)},
	{"POST", []string{"work", "*", "attach"}, targetWork, true, true, accept((*Server).attachWork)},
	{"POST", []string{"work", "*", "clear-continuity"}, targetWork, true, true, accept((*Server).clearContinuity, 202)},
	{"POST", []string{"work", "*", "erase"}, targetWork, true, false, accept((*Server).eraseWork, 200, 202)},
	{"POST", []string{"work", "*", "container-attach"}, targetWork, true, true, accept((*Server).containerAttach)},
	{"POST", []string{"work", "*", "container-detach"}, targetWork, true, true, accept((*Server).containerDetach)},
	{"POST", []string{"work", "*", "actions", "*", "*"}, targetWork, true, true, accept((*Server).invokeWorkAction, 200, 201)},
	{"POST", []string{"scopes", "*", "reconcile"}, targetScope, true, true, accept((*Server).reconcileScope, 202)},
	{"POST", []string{"scopes", "*", "route", "trace"}, targetScope, true, false, accept((*Server).traceRoute)},
	{"POST", []string{"scopes", "*", "actions", "*", "*"}, targetScope, true, true, accept((*Server).invokeScopeAction, 200, 201)},
	{"POST", []string{"executions", "*", "cancel"}, targetExecution, true, true, accept((*Server).cancelExecution, 202)},
	{"POST", []string{"events", "*", "skip"}, targetEvent, true, true, accept((*Server).skipEvent, 202)},
	{"POST", []string{"events", "*", "reroute"}, targetEvent, true, true, accept((*Server).rerouteEvent, 202)},
	{"POST", []string{"config", "validate"}, targetDaemon, true, false, accept((*Server).validateConfig)},
	{"POST", []string{"config", "apply"}, targetDaemon, true, true, accept((*Server).applyConfig)},
	{"GET", []string{"config", "includes", "*"}, targetInclude, false, false, respond((*Server).getInclude)},
	{"POST", []string{"config", "includes", "*", "validate"}, targetInclude, true, false, accept((*Server).validateInclude)},
	{"POST", []string{"config", "includes", "*", "apply"}, targetInclude, true, true, accept((*Server).applyInclude)},
	{"GET", []string{"audit"}, targetDaemon, false, false, respond((*Server).audit)},
	{"GET", []string{"secrets"}, targetDaemon, false, false, respond((*Server).listSecrets)},
	{"PUT", []string{"secrets", "*"}, targetDaemon, true, false, accept((*Server).putSecret)},
	{"DELETE", []string{"secrets", "*"}, targetDaemon, true, false, accept((*Server).deleteSecret)},
	{"POST", []string{"secrets", "*", "refresh"}, targetDaemon, true, false, accept((*Server).refreshSecret)},
	{"POST", []string{"releases", "install"}, targetDaemon, true, false, accept((*Server).installRelease)},
	{"POST", []string{"auth", "rotate"}, targetAny, true, false, accept((*Server).rotate)},
	{"GET", []string{"auth", "operators"}, targetDaemon, false, false, respond((*Server).listOperators)},
	{"POST", []string{"auth", "operators"}, targetDaemon, true, false, accept((*Server).addOperator, 201)},
	{"POST", []string{"auth", "revoke"}, targetAny, true, true, accept((*Server).revoke)},
	{"GET", []string{"auth", "issuers"}, targetDaemon, false, false, respond((*Server).listIssuersRoute)},
	{"PUT", []string{"auth", "issuers", "*"}, targetDaemon, true, false, accept((*Server).putIssuer)},
	{"DELETE", []string{"auth", "issuers", "*"}, targetDaemon, true, false, respond((*Server).deleteIssuer)},
	{"POST", []string{"toolbelt", "call"}, targetToolbelt, true, false, raw((*Server).toolbeltCall)},
	{"GET", []string{"toolbelt", "guidance"}, targetToolbelt, false, false, raw((*Server).toolbeltGuidance)},
	{"GET", []string{"toolbelt", "serving"}, targetToolbelt, false, false, raw((*Server).toolbeltServing)},
	// A file's content is streamed, never read whole as a mutation's body.
	{"POST", []string{"toolbelt", "files"}, targetToolbelt, false, false, raw((*Server).toolbeltFilePut, 201)},
	{"GET", []string{"toolbelt", "files", "*"}, targetToolbelt, false, false, raw((*Server).toolbeltFileGet)},
	{"POST", []string{"toolbelt", "git"}, targetToolbelt, true, false, raw((*Server).gitSessionOpen)},
	{"DELETE", []string{"toolbelt", "git", "*"}, targetToolbelt, true, false, raw((*Server).gitSessionEnd)},
	// A git exchange streams git's own body, not JSON, so it is not read
	// as a mutation's.
	{"GET", []string{"toolbelt", "git", "*", "*"}, targetToolbelt, false, false, raw((*Server).gitRelay)},
	{"POST", []string{"toolbelt", "git", "*", "*"}, targetToolbelt, false, false, raw((*Server).gitRelay)},
}

// listFilters are each list endpoint's query filters, by path; every list
// also takes limit and cursor. APIRoutes reports them.
var listFilters = map[string][]string{
	"scopes":      {"parent_id", "enabled", "may"},
	"work":        {"scope_id", "state", "kind", "parent_id", "key", "source", "executor", "updated_after", "q", "sort", "with"},
	"work/facets": {"scope_id", "state", "kind"},
	"events":      {"scope_id", "work_id", "key", "type", "after_sequence", "sort", "with"},
	"executions":  {"scope_id", "work_id", "state"},
	"waits":       {"scope_id", "work_id", "execution_id", "state"},
	"artifacts":   {"work_id", "execution_id", "kind"},
	"runs":        {"scope_id", "work_id", "state", "executor_binding", "executor", "work_kind", "outcome", "sort"},
	"audit":       {"after"},
	"addresses":   {"scope_id"},
}

// APIRoute is one management API route as the HTTP API reference lists it:
// its method and path under /v1 ({id} and the like for a percent-encoded
// segment), the least operator role it needs ("execution" for the toolbelt,
// which only an execution's own token reaches), whether it takes an
// Idempotency-Key ("required", "optional" or ""), and a list's filters.
// Target is what the route acts on, whose scope a scoped grant must cover:
// "daemon" (a daemon-wide role only), "any" (the role anywhere), "list"
// (the role anywhere, listing only what grants cover), the record its
// path names ("scope", "work", "execution", "event", "wait",
// "artifact"), "body scope_id", or "execution token" for the toolbelt.
// A route that declares none has an empty Target, which the HTTP API
// reference's test refuses.
type APIRoute struct {
	Method, Path, Role, Target, IdempotencyKey string
	Filters                                    []string
}

// APIRoutes lists the management API's routes in the order the server
// matches them.
func APIRoutes() []APIRoute {
	out := make([]APIRoute, 0, len(routes))
	for i := range routes {
		rt := &routes[i]
		e := APIRoute{Method: rt.method, Path: routePath(rt), Role: requiredRole(rt, rt.pattern, nil), Target: targetNames[rt.target]}
		if rt.pattern[0] == "toolbelt" {
			// Served only to an execution's token, on its own socket.
			e.Role = "execution"
		}
		switch {
		case rt.idem:
			e.IdempotencyKey = "required"
		case rt.pattern[0] == "secrets", rt.pattern[0] == "addresses", rt.pattern[0] == "sign-ins":
			// Storing, removing or revealing a secret is idempotent by
			// itself, and nothing about the request is kept for replay. Nor
			// is a sign-in's, which carries the code its tokens come from.
		case rt.mutation:
			e.IdempotencyKey = "optional"
		}
		if rt.method == "GET" {
			e.Filters = listFilters[strings.Join(rt.pattern, "/")]
		}
		out = append(out, e)
	}
	return out
}

// routePath is a route's path under /v1 as the HTTP API reference lists it,
// {id} and the like for each segment it captures.
func routePath(rt *route) string {
	parts := make([]string, len(rt.pattern))
	names := []string{"{id}"}
	for j, p := range rt.pattern {
		if p == "*" {
			if j > 0 && rt.pattern[j-1] == "actions" {
				names = []string{"{provider}", "{action}"}
			}
			if j > 0 && rt.pattern[j-1] == "extensions" {
				names = []string{"{type}", "{name}", "{field}"}
			}
			if j > 0 && rt.pattern[j-1] == "probes" {
				names = []string{"{probe}"}
			}
			p, names = names[0], append(names[1:], "{id}")
		}
		parts[j] = p
	}
	return "/v1/" + strings.Join(parts, "/")
}

// requiredRole is the least operator role a route needs. Reads, and the
// POSTs that change nothing (route trace, config validate), need view;
// checking or applying a submitted include's fragment needs configure; applying the
// whole config, exporting it (it carries secret reference text), reading
// the audit ledger,
// listing or issuing operators' credentials, listing or trusting issuers or changing a group
// table, installing a release of the daemon's binary, asking for a backup
// bundle, being shown a delivery address that may be secret, running a probe,
// which may be given any secret to send where the caller says, erasing what a
// Work holds, which can't be undone, and every secrets and sign-ins route,
// listing included, need admin; every other control needs operate. Revoking another
// operator's credential needs admin too, which revoke checks itself.
//
// query is the request's, nil for the route's own least role (the
// schema): doctor with check_secrets=true resolves every secret reference,
// running cmd: and keyring: ones, so like the secrets routes it needs
// admin.
func requiredRole(rt *route, parts []string, query url.Values) string {
	path := strings.Join(rt.pattern, "/")
	if path == "config/export" || path == "portability" || path == "audit" || path == "auth/operators" || path == "auth/issuers" || rt.pattern[0] == "secrets" || rt.pattern[0] == "sign-ins" {
		return RoleAdmin
	}
	if path == "doctor" && slices.Contains(query["check_secrets"], "true") {
		return RoleAdmin
	}
	if path == "work/*/terminal" {
		return RoleOperate
	}
	if !rt.mutation {
		return RoleView
	}
	switch path {
	case "scopes/*/route/trace", "config/validate":
		return RoleView
	case "config/apply", "auth/issuers/*", "releases/install", "backups", "addresses/*/reveal", "probes/*", "work/*/erase":
		return RoleAdmin
	case "config/includes/*/validate", "config/includes/*/apply":
		return RoleConfigure
	}
	return RoleOperate
}

// split matches routes on escaped segments so opaque IDs may contain "/".
func split(escaped string) ([]string, bool) {
	rest, ok := strings.CutPrefix(escaped, "/v1/")
	if !ok || rest == "" {
		return nil, false
	}
	parts := strings.Split(rest, "/")
	for i, p := range parts {
		value, err := url.PathUnescape(p)
		if err != nil || value == "" || value == "." || value == ".." || strings.ContainsAny(value, "\x00") {
			return nil, false
		}
		parts[i] = value
	}
	return parts, true
}

// toolbeltPath reports whether parts name a toolbelt route, the only ones
// an execution's socket serves.
func toolbeltPath(parts []string) bool {
	if len(parts) < 2 || parts[0] != "toolbelt" {
		return false
	}
	switch parts[1] {
	case "call", "guidance", "serving":
		return len(parts) == 2
	case "git":
		return len(parts) <= 4
	case "files":
		return len(parts) <= 3
	}
	return false
}

// serve answers c's request, or returns the error to answer it with. It
// fills c in as it learns what the request is.
func (s *Server) serve(c *call) (err error) {
	w, r, ctx := c.w, c.r, c.ctx
	parts, ok := split(r.URL.EscapedPath())
	if !ok {
		return fail(404, "not_found", "unknown endpoint")
	}
	// An execution's own socket serves the toolbelt and nothing else.
	if scopedExecution(ctx) != "" && !toolbeltPath(parts) {
		return fail(404, "not_found", "this socket serves only toolbelt calls")
	}
	// The management listener serves operators on other machines: never
	// the toolbelt. A client that keeps failing authentication is refused
	// for a while, but only its failures: a credential that authenticates
	// is served, so an attacker sharing its address can't hold it out.
	rc := remote(ctx)
	if rc != nil && toolbeltPath(parts) {
		return fail(404, "not_found", "the management listener serves no toolbelt calls; an execution reaches its toolbelt on its own socket")
	}
	// The call as the audit ledger sees it, filled in as it is learned: a
	// request refused from here on is recorded (auditRefusal).
	// The route is matched first so a refusal names it, but an
	// unauthenticated request is refused before it learns whether the
	// route exists.
	matched, params, methodSeen := matchRoute(parts, r.Method)
	c.rt, c.params = matched, params
	defer func() { s.auditRefusal(c, err) }()
	who, err := s.authenticate(ctx, r)
	c.who = who
	if err != nil {
		var api *apiError
		if rc != nil && errors.As(err, &api) && api.status == 401 {
			wait, first := rc.network.limiter.fail(rc.client)
			if first && rc.network.OnThrottle != nil {
				rc.network.OnThrottle(rc.client)
			}
			if wait > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
				return fail(429, codeThrottled, "too many failed authentications from this client; check the credential, then retry later")
			}
		}
		return err
	}
	if matched == nil {
		if methodSeen {
			return fail(405, "method_not_allowed", "method not allowed")
		}
		return fail(404, "not_found", "unknown endpoint")
	}
	// Credential classes never cross: the management socket is operator-only,
	// and an execution's token reaches only the toolbelt on its own socket.
	if who.operator == (scopedExecution(ctx) != "") {
		return fail(403, "wrong_credential_class", "credential class not permitted for this endpoint")
	}
	// A client acting for a subject is checked for the right to, and the
	// route for being one a subject may take, before anything else: a
	// subject's request never falls back to the client's own authority.
	if who, err = s.actFor(ctx, r, who, matched); err != nil {
		return err
	}
	c.who = who
	// An operator's role is checked where the route is served, before
	// anything is read or written: fail closed. One who holds it only at
	// some scopes is checked against the route's target below, once the
	// body is read.
	need := requiredRole(matched, parts, r.URL.Query())
	scoped := who.operator && !who.may(need)
	if scoped && (matched.target == targetDaemon || matched.target == targetUnset || !who.mayAnywhere(need)) {
		return forbiddenRole(who, need)
	}
	// Attach runs a command on the daemon's machine; over the network it
	// is refused with the command to run there.
	if rc != nil && localOnly(matched) {
		return errLocalOnly(matched, params)
	}
	// Everything an operator does is recorded as theirs: the host stamps the
	// credential's principal, never anything the request says. Acting for a
	// subject, it is the subject's, through the client: both checked above.
	// A request in a caller's trace says so with a W3C traceparent: every
	// Event it makes keeps it, so the run it starts links to that trace.
	// It grants nothing, so any authenticated caller's is kept.
	if tp, ok := observability.ParseTraceParent(r.Header.Get("traceparent")); ok {
		ctx = runtime.WithTraceParent(ctx, tp)
	}
	if who.operator {
		ctx = runtime.WithActor(ctx, who.actor())
		if via := who.via(); via != "" {
			ctx = runtime.WithVia(ctx, via)
		}
	}
	c.ctx = ctx
	if matched.mutation {
		if r.URL.RawQuery != "" {
			return fail(400, "query_not_allowed", "mutation routes accept no query")
		}
		limit := bodyLimit(matched)
		body, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
		if err != nil {
			return fail(400, "malformed", "request body unreadable")
		}
		if len(body) > limit {
			return fail(413, "body_too_large", fmt.Sprintf("request body exceeds %d MiB", limit>>20))
		}
		// A DELETE may come without a body; any other body is JSON.
		if mt := strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]); mt != "application/json" && (len(body) > 0 || r.Method != "DELETE") {
			return fail(415, "unsupported_media_type", "Content-Type must be application/json")
		}
		c.body = body
	}
	// The target's scope is resolved and checked before the handler reads
	// or writes anything, and before an idempotent replay answers.
	if scoped {
		if err := s.authorizeScoped(c, matched, need); err != nil {
			return err
		}
	}
	if matched.mutation {
		c.key = r.Header.Get("Idempotency-Key")
		if c.key != "" && !validKey(c.key) {
			return fail(400, "invalid_idempotency_key", "Idempotency-Key must be 1-128 printable ASCII characters")
		}
		// A named operator's keys are their own: the same key from two
		// operators is two requests, never one replayed to the other. So
		// are a subject's, through the owner's credential too.
		if c.key != "" && who.operator && (!who.local() || who.subject != nil) {
			c.key = who.keyPrefix() + "/" + c.key
		}
		if matched.idem {
			if c.key == "" {
				return fail(400, "idempotency_key_required", "Idempotency-Key header is required")
			}
			return s.idempotent(c, matched)
		}
	}
	status, data, err := s.handle(c)
	if err != nil {
		return err
	}
	if !c.written {
		writeJSON(w, status, map[string]any{"data": data})
	}
	return nil
}

// handle runs the call's handler and records its success in the audit
// ledger when nothing else did: a call that changed something storage
// couldn't join (a secret, a release) is recorded once it returns.
func (s *Server) handle(c *call) (int, any, error) {
	status, data, err := c.rt.handler.fn(s, c)
	if err == nil && !c.written && !c.rt.handler.declares(status) && s.o.Diagnostic != nil {
		// The published description lists each route's successes; one it
		// doesn't is the route's declaration to correct. A handler that
		// wrote its own response (a WebSocket, an artifact's bytes) has
		// answered already.
		s.o.Diagnostic("undeclared_status")
	}
	if err == nil && audited(c.rt) {
		if !c.recorded && !eventAudited[strings.Join(c.rt.pattern, "/")] {
			s.auditAfter(c.ctx, c.auditRecord(domain.AuditOK))
		}
		c.recorded = true
	}
	return status, data, err
}

// matchRoute finds the route for parts and method, with the segments it
// captures; methodSeen reports a route for parts under another method.
func matchRoute(parts []string, method string) (matched *route, params []string, methodSeen bool) {
	for i := range routes {
		rt := &routes[i]
		if len(rt.pattern) != len(parts) {
			continue
		}
		var captured []string
		ok := true
		for j, p := range rt.pattern {
			if p == "*" {
				captured = append(captured, parts[j])
			} else if p != parts[j] {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		methodSeen = true
		if rt.method == method {
			return rt, captured, true
		}
	}
	return nil, nil, methodSeen
}

func validKey(k string) bool {
	if len(k) < 1 || len(k) > 128 {
		return false
	}
	for _, ch := range k {
		if ch < 0x21 || ch > 0x7e {
			return false
		}
	}
	return true
}

type idemRecord struct {
	// Work is the Work the request acted on, when its path names one, so that
	// erasing it finds an answer that doesn't.
	Work      domain.ID `json:",omitempty"`
	Hash      string
	Status    int
	Body      json.RawMessage
	ExpiresAt time.Time
}

// idempotent binds the key to principal class, method, path and canonical
// request hash. Handlers derive durable identities from the key, so replaying
// an interrupted request completes the same operation rather than repeating it.
func (s *Server) idempotent(c *call, rt *route) error {
	canonical, err := canonicalJSON(c.body)
	if err != nil {
		return fail(400, "malformed", "request body is not valid JSON")
	}
	sum := sha256.Sum256(canonical)
	hash := hex.EncodeToString(sum[:])
	// The slot is the client's and, acting for a subject, the subject's:
	// one person's key never replays another's answer.
	principalID := "operator"
	if !c.who.local() || c.who.subject != nil {
		principalID = c.who.caller().String()
	}
	if c.who.subject != nil {
		principalID += "\x00for\x00" + c.who.subject.caller().String()
	}
	slot := hex.EncodeToString(func() []byte {
		h := sha256.Sum256([]byte(principalID + "\x00" + c.r.Method + "\x00" + c.r.URL.Path + "\x00" + c.key))
		return h[:]
	}())
	var prior *idemRecord
	if err = storage.View(c.ctx, s.o.Store, s.o.Now(), func(tx storage.Tx) error {
		prior = nil
		b, e := tx.Get(idempotencyNamespace, slot)
		if errors.Is(e, storage.ErrNotFound) {
			return nil
		}
		if e != nil {
			return e
		}
		prior = &idemRecord{}
		return json.Unmarshal(b, prior)
	}); err != nil {
		return err
	}
	if prior != nil && s.o.Now().Before(prior.ExpiresAt) {
		if prior.Hash != hash {
			return fail(409, "idempotency_conflict", "Idempotency-Key reused with a different request")
		}
		c.w.Header().Set("Idempotency-Expires-At", ts(prior.ExpiresAt))
		c.w.Header().Set("Content-Type", "application/json")
		c.w.WriteHeader(prior.Status)
		_, _ = c.w.Write(prior.Body)
		return nil
	}
	status, data, err := s.handle(c)
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		return err
	}
	body = append(body, '\n')
	record := idemRecord{Hash: hash, Status: status, Body: body, ExpiresAt: s.o.Now().Add(idempotencyRetention)}
	if rt.target == targetWork {
		record.Work = domain.ID(c.params[0])
	}
	b, _ := json.Marshal(record)
	if err = s.o.Store.Transact(c.ctx, storage.Guard{Now: s.o.Now()}, func(tx storage.Tx) error { return tx.Put(idempotencyNamespace, slot, b) }); err != nil {
		return err
	}
	c.w.Header().Set("Idempotency-Expires-At", ts(record.ExpiresAt))
	c.w.Header().Set("Content-Type", "application/json")
	c.w.WriteHeader(status)
	_, _ = c.w.Write(body)
	return nil
}

// SweepIdempotency deletes the idempotency records that have expired, which
// idempotent already ignores, and reports how many. It reads a sixteenth of
// the records at a time without the writer, deletes at most limit in one
// transaction, and calls pause between the pieces, whose error ends it.
func (s *Server) SweepIdempotency(ctx context.Context, limit int, pause func(context.Context) error) (int, error) {
	if limit <= 0 {
		return 0, storage.ErrInvalid
	}
	return s.deleteReplays(ctx, limit, pause, s.idemExpired)
}

// deleteReplays deletes the idempotency records picked says to, as
// SweepIdempotency says.
func (s *Server) deleteReplays(ctx context.Context, limit int, pause func(context.Context) error, picked func([]byte) (bool, error)) (int, error) {
	deleted := 0
	for i, prefix := range "0123456789abcdef" { // a slot is a hex digest
		if i > 0 {
			if err := pause(ctx); err != nil {
				return deleted, err
			}
		}
		var expired []string
		if err := s.read(ctx, func(tx storage.Tx) error {
			expired = nil
			rows, err := tx.List(idempotencyNamespace, string(prefix))
			if err != nil {
				return err
			}
			for _, row := range rows {
				gone, err := picked(row.Value)
				if err != nil {
					return err
				}
				if gone {
					expired = append(expired, row.Key)
				}
			}
			return nil
		}); err != nil {
			return deleted, err
		}
		for slots := range slices.Chunk(expired, limit) {
			if err := pause(ctx); err != nil {
				return deleted, err
			}
			n := 0
			if err := s.o.Store.Transact(ctx, storage.Guard{Now: s.o.Now()}, func(tx storage.Tx) error {
				n = 0
				for _, slot := range slots {
					// A request may have reused the key since the read.
					b, err := tx.Get(idempotencyNamespace, slot)
					if errors.Is(err, storage.ErrNotFound) {
						continue
					}
					if err != nil {
						return err
					}
					gone, err := picked(b)
					if err != nil {
						return err
					}
					if !gone {
						continue
					}
					if err = tx.Delete(idempotencyNamespace, slot); err != nil {
						return err
					}
					n++
				}
				return nil
			}); err != nil {
				return deleted, err
			}
			deleted += n
		}
	}
	return deleted, nil
}

func (s *Server) idemExpired(b []byte) (bool, error) {
	var r struct{ ExpiresAt time.Time }
	if err := json.Unmarshal(b, &r); err != nil {
		return false, err
	}
	return !s.o.Now().Before(r.ExpiresAt), nil
}

func canonicalJSON(b []byte) ([]byte, error) {
	var v any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

// checkDuplicates rejects duplicate object keys at any depth.
func checkDuplicates(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var walk func() error
	walk = func() error {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		switch tok {
		case json.Delim('{'):
			seen := map[string]bool{}
			for d.More() {
				k, err := d.Token()
				if err != nil {
					return err
				}
				key := k.(string)
				if seen[key] {
					return fmt.Errorf("duplicate key")
				}
				seen[key] = true
				if err = walk(); err != nil {
					return err
				}
			}
			_, err = d.Token()
			return err
		case json.Delim('['):
			for d.More() {
				if err = walk(); err != nil {
					return err
				}
			}
			_, err = d.Token()
			return err
		}
		return nil
	}
	if err := walk(); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return fmt.Errorf("trailing data")
	}
	return nil
}

// decodeStrict rejects unknown fields, duplicate keys, explicit nulls at the
// top level and trailing data.
func decodeStrict(b []byte, v any) error {
	if err := checkDuplicates(b); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	for _, value := range raw {
		if string(value) == "null" {
			return fmt.Errorf("null value")
		}
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

// decode reads the call's body into the request its route declares
// (accept), refusing unknown, duplicate and null fields.
func (c *call) decode() error {
	if c.in == nil {
		return fmt.Errorf("management: route %s declares no request body", c.rt.method+" "+strings.Join(c.rt.pattern, "/"))
	}
	return c.decodeInto(c.in)
}

// decodeInto is decode into v, for the routes the published description
// leaves out (the toolbelt).
func (c *call) decodeInto(v any) error {
	if err := decodeStrict(c.body, v); err != nil {
		return fail(400, "malformed", "request body is malformed or has unknown, duplicate or null fields")
	}
	return nil
}

// parseRevision reads a control's expected_revision: an unsigned decimal
// string to act only on that revision, or omitted (empty) to act on the
// current one (runtime.CurrentRevision), as the CLI does without --revision.
func parseRevision(s string) (domain.Revision, error) {
	if s == "" {
		return runtime.CurrentRevision, nil
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || domain.Revision(n) == runtime.CurrentRevision {
		return 0, fail(400, "malformed", "expected_revision is an unsigned decimal string, or omitted to act on the current revision")
	}
	return domain.Revision(n), nil
}

// ---- list helpers ----

type cursor struct {
	Endpoint string `json:"e"`
	Filters  string `json:"f"`
	Bound    string `json:"b"`
	Last     string `json:"l"`
	Expires  int64  `json:"x"`
}

func (s *Server) sign(c cursor) string {
	b, _ := json.Marshal(c)
	mac := hmac.New(sha256.New, s.o.CursorKey)
	mac.Write(b)
	return base64.RawURLEncoding.EncodeToString(b) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
func (s *Server) open(token string) (cursor, error) {
	var c cursor
	body, sig, ok := strings.Cut(token, ".")
	b, err1 := base64.RawURLEncoding.DecodeString(body)
	m, err2 := base64.RawURLEncoding.DecodeString(sig)
	if !ok || err1 != nil || err2 != nil {
		return c, fail(400, "invalid_cursor", "cursor is invalid")
	}
	mac := hmac.New(sha256.New, s.o.CursorKey)
	mac.Write(b)
	if !hmac.Equal(m, mac.Sum(nil)) || json.Unmarshal(b, &c) != nil {
		return c, fail(400, "invalid_cursor", "cursor is invalid")
	}
	if s.o.Now().Unix() > c.Expires {
		return c, fail(410, "cursor_expired", "cursor expired; restart traversal")
	}
	return c, nil
}

type listQuery struct {
	limit   int
	filters map[string]string
	cursor  *cursor
	norm    string
}

func (s *Server) query(c *call, endpoint string, allowed ...string) (listQuery, error) {
	q := listQuery{limit: 50, filters: map[string]string{}}
	values := c.r.URL.Query()
	permitted := map[string]bool{"limit": true, "cursor": true}
	for _, a := range allowed {
		permitted[a] = true
	}
	var names []string
	for k, v := range values {
		if !permitted[k] || len(v) != 1 {
			return q, fail(400, "invalid_filter", "unknown or repeated query parameter")
		}
		if k != "limit" && k != "cursor" {
			q.filters[k] = v[0]
			names = append(names, k+"="+v[0])
		}
	}
	sort.Strings(names)
	q.norm = strings.Join(names, "&")
	if l := values.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > 200 {
			return q, fail(400, "invalid_filter", "limit must be 1-200")
		}
		q.limit = n
	}
	if token := values.Get("cursor"); token != "" {
		cur, err := s.open(token)
		if err != nil {
			return q, err
		}
		if cur.Endpoint != endpoint || cur.Filters != q.norm {
			return q, fail(400, "invalid_cursor", "cursor does not match this traversal")
		}
		q.cursor = &cur
	}
	return q, nil
}

type keyed[T any] struct {
	key  string
	item T
}

// wireList is a page of a list: its items and the cursor for the next
// page, empty on the last.
type wireList[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor"`
}

// page applies keyset pagination over (created_at,id)-ordered keys with a
// captured upper bound for the traversal.
func page[T any](s *Server, endpoint string, q listQuery, bound string, items []keyed[T]) *wireList[T] {
	lazy := make([]lazyKeyed[T], len(items))
	for i, it := range items {
		lazy[i] = lazyKeyed[T]{key: it.key, build: func() (T, bool, error) { return it.item, true, nil }}
	}
	out, _ := lazyPage(s, endpoint, q, bound, inKeyOrder(lazy))
	return out
}

// lazyKeyed is a list item built only once the page reaches it; build
// reports whether the item belongs in the list after all.
type lazyKeyed[T any] struct {
	key   string
	build func() (item T, ok bool, err error)
}

// inKeyOrder is a list already read, in whatever order, as lazyPage takes it.
func inKeyOrder[T any](items []lazyKeyed[T]) iter.Seq2[lazyKeyed[T], error] {
	sort.Slice(items, func(i, j int) bool { return items[i].key < items[j].key })
	return func(yield func(lazyKeyed[T], error) bool) {
		for _, it := range items {
			if !yield(it, nil) {
				return
			}
		}
	}
}

// lazyPage is page over items read and built on demand, in key order, so a
// page costs the items it returns (and those build drops), not every item in
// the list.
func lazyPage[T any](s *Server, endpoint string, q listQuery, bound string, items iter.Seq2[lazyKeyed[T], error]) (*wireList[T], error) {
	if q.cursor != nil {
		bound = q.cursor.Bound
	}
	out := []T{}
	next, last := "", ""
	for it, err := range items {
		if err != nil {
			return nil, err
		}
		if it.key > bound {
			break
		}
		if q.cursor != nil && it.key <= q.cursor.Last {
			continue
		}
		item, ok, err := it.build()
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if len(out) == q.limit {
			next = s.sign(cursor{Endpoint: endpoint, Filters: q.norm, Bound: bound, Last: last, Expires: s.o.Now().Add(15 * time.Minute).Unix()})
			break
		}
		out = append(out, item)
		last = it.key
	}
	return &wireList[T]{Items: out, NextCursor: next}, nil
}

func createdKey(t time.Time, id domain.ID) string {
	return fmt.Sprintf("%020d/%s", t.UnixNano(), id)
}
func (s *Server) nowBound() string { return fmt.Sprintf("%020d/\xff", s.o.Now().UnixNano()) }

// read runs a read-only view: an operator's read never waits for the
// runtime's writes, or for another read, to finish.
func (s *Server) read(ctx context.Context, fn func(storage.Tx) error) error {
	return storage.View(ctx, s.o.Store, s.o.Now(), fn)
}

func etag(c *call, revision domain.Revision) bool {
	tag := fmt.Sprintf("\"%d\"", revision)
	c.w.Header().Set("ETag", tag)
	if c.r.Header.Get("If-None-Match") == tag {
		c.w.WriteHeader(http.StatusNotModified)
		c.written = true
		return true
	}
	return false
}

func noQuery(c *call) error {
	if c.r.URL.RawQuery != "" {
		return fail(400, "invalid_filter", "this endpoint accepts no query")
	}
	return nil
}
