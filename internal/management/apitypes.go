package management

// The management API's response bodies that aren't records of their own:
// what a handler answers with, by its signature (respond, accept), and so
// what the published description says. Records (wireWork, wireRun and
// the like) are in wire.go.

func ptr[T any](v T) *T { return &v }

// wireHealth is GET /health: the daemon's state and each component's.
type wireHealth struct {
	State            string            `json:"state"`
	Version          string            `json:"version"`
	InstanceID       string            `json:"instance_id"`
	ConfigGeneration string            `json:"config_generation"`
	Components       map[string]string `json:"components"`
}

// wireCapacity is GET /capacity: each pool's slots.
type wireCapacity struct {
	Pools []Pool `json:"pools"`
}

// wireSchema is GET /schema: the API's and extension contract's versions,
// and the toolbelt's operations and Event types.
type wireSchema struct {
	APIVersion      string   `json:"api_version"`
	ContractVersion string   `json:"contract_version"`
	Operations      []string `json:"operations"`
	EventTypes      []string `json:"event_types"`
}

// wireRouteSamples is a scope's sample Events for a route trace.
type wireRouteSamples struct {
	Items []wireRouteSample `json:"items"`
}

// wireCreatedWork is POST /work: the Work made and its core.work.created
// Event.
type wireCreatedWork struct {
	Work    wireWork `json:"work"`
	EventID string   `json:"event_id"`
}

// wireControlRequest is the body of a control on Work or an execution.
type wireControlRequest struct {
	ExpectedRevision string `json:"expected_revision"`
	Reason           string `json:"reason"`
}

// wireReasonRequest is the body of a control on an Event.
type wireReasonRequest struct {
	Reason string `json:"reason"`
}

// wireWorkControl is a control on Work accepted: the Event that carries it.
type wireWorkControl struct {
	EventID string `json:"event_id"`
	WorkID  string `json:"work_id"`
}

// wireRelease is a release of Work accepted. AheadOf is how much started Work
// waiting for a slot new Work released past finish_first now comes ahead of.
type wireRelease struct {
	EventID string `json:"event_id"`
	WorkID  string `json:"work_id"`
	AheadOf int    `json:"ahead_of,omitempty"`
}

// wireExecutionControl is a control on an attempt accepted.
type wireExecutionControl struct {
	EventID     string `json:"event_id"`
	WorkID      string `json:"work_id"`
	ExecutionID string `json:"execution_id"`
}

// wireRebound is POST /work/{id}/rebind accepted.
type wireRebound struct {
	EventID string `json:"event_id"`
	WorkID  string `json:"work_id"`
	Binding string `json:"binding"`
}

// wireEventControl is a control on an Event accepted: the control's own
// Event and the Event it routed.
type wireEventControl struct {
	EventID       string `json:"event_id"`
	RoutedEventID string `json:"routed_event_id"`
}

// wireWake is POST /work/{id}/wake: the Event accepted and whether a Wait
// matched it.
type wireWake struct {
	Event   wireEvent `json:"event"`
	Matched bool      `json:"matched"`
}

// wireReconcile is POST /scopes/{id}/reconcile accepted, with the sources
// asked to reconcile.
type wireReconcile struct {
	EventID string   `json:"event_id"`
	ScopeID string   `json:"scope_id"`
	Sources []string `json:"sources"`
}

// wireAttachCommand is the command that attaches to held Work's session.
type wireAttachCommand struct {
	WorkID   string   `json:"work_id"`
	Executor string   `json:"executor"`
	Argv     []string `json:"argv"`
	Dir      string   `json:"dir"`
}

// wireDetached is an attach container removed.
type wireDetached struct {
	WorkID  string `json:"work_id"`
	Ref     string `json:"ref"`
	Removed bool   `json:"removed"`
}

// wireValidatedConfig is a candidate config that validated, redacted.
type wireValidatedConfig struct {
	Valid         bool   `json:"valid"`
	CandidateHash string `json:"candidate_hash"`
	Config        any    `json:"config"`
	// EndsWork is the unfinished Work applying the config would end.
	EndsWork []wireEndedWork `json:"ends_work,omitempty" doc:"The unfinished Work that applying the config ends, because it moves the entry each came from to another scope. Only Work in scopes the caller may read."`
	// UnheardWork is the unfinished Work applying it would leave without news.
	UnheardWork []wireUnheardWork `json:"unheard_work,omitempty" doc:"The unfinished Work that goes on but no longer hears about something it follows, such as a pull request its agent opened, because applying the config moves the entry that reads it to another scope. Each is told. Only Work in scopes the caller may read."`
}

// wireValidatedInclude is a submitted include's fragment that validated.
type wireValidatedInclude struct {
	Valid bool `json:"valid"`
	// EndsWork is the unfinished Work applying the fragment would end.
	EndsWork []wireEndedWork `json:"ends_work,omitempty" doc:"The unfinished Work that applying the fragment ends, because it moves the entry each came from to another scope. Only Work in scopes the caller may read."`
	// UnheardWork is the unfinished Work applying it would leave without news.
	UnheardWork []wireUnheardWork `json:"unheard_work,omitempty" doc:"The unfinished Work that goes on but no longer hears about something it follows, such as a pull request its agent opened, because applying the fragment moves the entry that reads it to another scope. Each is told. Only Work in scopes the caller may read."`
}

// wireEndedWork is one Work an apply would end.
type wireEndedWork struct {
	WorkID  string `json:"work_id"`
	ScopeID string `json:"scope_id"`
	Source  string `json:"source" doc:"The namespace of the source the Work came from."`
}

// wireUnheardWork is one Work an apply would leave without news it follows.
type wireUnheardWork struct {
	WorkID  string `json:"work_id"`
	ScopeID string `json:"scope_id"`
	Source  string `json:"source" doc:"The namespace of the source whose news stops."`
}

// wireExportedConfig is the active generation as config file text.
type wireExportedConfig struct {
	Generation string `json:"generation"`
	Hash       string `json:"hash"`
	Path       string `json:"path"`
	ConfigText string `json:"config_text"`
}

// wireAppliedConfig is the generation a config or include apply published.
type wireAppliedConfig struct {
	Generation string `json:"generation"`
	Hash       string `json:"hash"`
}

// wireInclude is a submitted include's fragment.
type wireInclude struct {
	Name         string `json:"name"`
	Parent       string `json:"parent"`
	Generation   string `json:"generation"`
	Hash         string `json:"hash"`
	FragmentText string `json:"fragment_text"`
}

// wireConfigCandidate is the configuration a Work proposes: its changes
// and, once those approved make one to apply (Ready), its file text and
// hash, for an admin alone.
type wireConfigCandidate struct {
	BaseGeneration string       `json:"base_generation"`
	Changes        []wireChange `json:"changes"`
	Ready          bool         `json:"ready" doc:"Whether the approved changes make a config that can be applied, which needs admin."`
	ConfigText     string       `json:"config_text,omitempty" doc:"The config to apply, as POST /v1/config/apply takes it. Only for a caller with the admin role, and only while ready."`
	CandidateHash  string       `json:"candidate_hash,omitempty" doc:"The hash POST /v1/config/apply takes with it. Only for a caller with the admin role, and only while ready."`
	// EndsWork is the unfinished Work applying the config would end.
	EndsWork []wireEndedWork `json:"ends_work,omitempty" doc:"The unfinished Work that applying the config ends, because it moves the entry each came from to another scope. Only for a caller with the admin role, and only while ready."`
	// UnheardWork is the unfinished Work applying it would leave without news.
	UnheardWork []wireUnheardWork `json:"unheard_work,omitempty" doc:"The unfinished Work that goes on but no longer hears about something it follows, such as a pull request its agent opened, because applying the config moves the entry that reads it to another scope. Each is told. Only for a caller with the admin role, and only while ready."`
	ApproveAll  string            `json:"approve_all,omitempty"`
	Validate    string            `json:"validate,omitempty"`
}

// wirePages is the pages extensions contribute to the web view.
type wirePages struct {
	Pages []wirePage `json:"pages"`
}

type wirePage struct {
	Extension string   `json:"extension"`
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Summary   string   `json:"summary,omitempty"`
	Entry     string   `json:"entry"`
	WorkKind  string   `json:"work_kind"`
	Start     string   `json:"start"`
	Compose   []string `json:"compose,omitempty"`
	Route     string   `json:"route,omitempty"`
	// ProposesConfig is that sessions on the page can propose configuration
	// for an operator to review and apply.
	ProposesConfig bool `json:"proposes_config"`
}

// wireExtensions is the installed extension packages.
type wireExtensions struct {
	Extensions []wireExtension `json:"extensions"`
}

type wireExtension struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Version string `json:"version,omitempty"`
	Running bool   `json:"running"`
}

// wireRotated is a rotated credential's replacement.
type wireRotated struct {
	TokenID string `json:"token_id"`
	Token   string `json:"token"`
}

// wireRevoked is a revoked credential.
type wireRevoked struct {
	TokenID   string `json:"token_id"`
	RevokedAt string `json:"revoked_at"`
}

// wireOperators is every operator credential.
type wireOperators struct {
	Operators []wireOperator `json:"operators"`
}

// wireIssuedOperator is a credential issued for an operator, with its
// token, shown this once.
type wireIssuedOperator struct {
	Name      string  `json:"name"`
	Role      string  `json:"role"`
	Grants    []Grant `json:"grants"`
	TokenID   string  `json:"token_id"`
	Token     string  `json:"token"`
	ActFor    string  `json:"act_for,omitempty"`
	ExpiresAt string  `json:"expires_at,omitempty"`
}

// wireIssuers is every trusted identity provider issuer.
type wireIssuers struct {
	Issuers []wireIssuer `json:"issuers"`
}

// wireRemovedIssuer is an issuer no longer trusted.
type wireRemovedIssuer struct {
	ID string `json:"id"`
}

// wireSecrets is the secrets the daemon knows of, and its default store.
type wireSecrets struct {
	Secrets      []wireSecret `json:"secrets"`
	DefaultStore string       `json:"default_store"`
}

// wireStoredSecret is where a secret was stored, and the reference a config
// reads it with.
type wireStoredSecret struct {
	Name      string `json:"name"`
	Store     string `json:"store"`
	Reference string `json:"reference"`
	FellBack  bool   `json:"fell_back"`
}

// wireRemovedSecret is a secret removed from every store.
type wireRemovedSecret struct {
	Name    string `json:"name"`
	Removed bool   `json:"removed"`
}

// wireRefreshedSecret is a secret the daemon reads afresh at its next use.
type wireRefreshedSecret struct {
	Name      string `json:"name"`
	Refreshed bool   `json:"refreshed"`
}

// wireInstalledRelease is the release installed.
type wireInstalledRelease struct {
	Version string `json:"version"`
}

// wireAuditPage is a page of the audit ledger, and where to ask from next.
type wireAuditPage struct {
	Records   []wireAudit `json:"records"`
	NextAfter string      `json:"next_after"`
}

// wireActions is a target's actions.
type wireActions struct {
	Actions []wireAction `json:"actions"`
}

// wireActionRequest is the body of an action's invocation.
type wireActionRequest struct {
	Input string `json:"input"`
	// Opening is the opening message, for an action that takes one.
	Opening string `json:"opening,omitempty" doc:"An opening message, for an action that takes one (its opening is set): at most 8192 characters (Unicode code points)."`
}

// wireActed is an action invoked: the Event it made and the provider's
// message.
type wireActed struct {
	Event   wireEvent `json:"event"`
	Message string    `json:"message"`
}

// wirePanels is a target's panels.
type wirePanels struct {
	Panels []wirePanel `json:"panels"`
}

// APIVersion is the management API's version: GET /v1/schema's
// api_version and the published description's.
const APIVersion = "1"
