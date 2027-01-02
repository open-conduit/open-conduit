package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/open-conduit/open-conduit/extension"
)

// ManifestFile is the manifest's file name inside an extension's directory.
const ManifestFile = "open-conduit-extension.json"

// HostCommand and HostRun name the host's own multicall entry point: a
// manifest whose command is exactly [HostCommand, HostRun, <its name>]
// runs as `open-conduit extension-run <name>` from the host's own
// executable rather than a file in the package (#428). The release bundles
// first-party extensions this way, so it stays one binary while each
// extension is still its own supervised process.
const (
	HostCommand = "open-conduit"
	HostRun     = "extension-run"
)

// HostRunCommand is the command of a package served by the host's own
// executable: `open-conduit extension-run <name>`.
func HostRunCommand(name string) []string { return []string{HostCommand, HostRun, name} }

// RunsOnHost reports whether the manifest's command is the host's own
// executable (HostRunCommand) rather than a file in its package.
func (m Manifest) RunsOnHost() bool { return len(m.Command) > 0 && m.Command[0] == HostCommand }

// MaxTitle is the longest display name a manifest may give (Title).
const MaxTitle = 64

// Webhook body limits (Provides.WebhookMaxBytes): the host reads at most
// DefaultWebhookBodyBytes of a webhook request for a package that declares
// no limit, and no package may declare more than MaxWebhookBodyBytes. The
// body crosses webhook.handle, and usually ingress.deliver after it, as
// base64 in one framed message, so the bound is what fits MaxMessageBytes
// once encoded, less 2 MiB for the headers and the envelope.
const (
	DefaultWebhookBodyBytes = 1 << 20
	MaxWebhookBodyBytes     = MaxMessageBytes/4*3 - 2<<20
)

// Manifest declares what an extension process provides, before it runs. The
// host reads it at discovery, validates it offline (config validation does
// not need the process), and checks at the handshake that the process
// returns the same manifest. Everything is mechanical: names, event
// families, operation kinds and capability labels. There is no storage
// capability: every extension gets the namespaced KV under its name, and a
// store larger than coordination state is an explicit connection.
type Manifest struct {
	// Protocol lists the protocol versions the extension speaks.
	Protocol []int `json:"protocol"`
	// Name is the registration name: the root of every name the extension
	// owns (KV namespaces, event families, operations, kinds, source
	// namespaces, executor and type names, webhook paths).
	Name string `json:"name"`
	// Version is the extension's own version, informational for
	// diagnostics and compatibility reports.
	Version string `json:"version"`
	// Title is the extension's display name, as operators read it where
	// its Work and sources are listed ("Acme Tickets"); its Name when unset.
	// One line of at most MaxTitle characters.
	Title   string `json:"title,omitempty"`
	Summary string `json:"summary,omitempty"`
	// Command is the argv that starts the process; a relative argv[0] is
	// resolved against the manifest's directory. It receives the protocol
	// on stdin/stdout; stderr is its diagnostic log.
	Command []string `json:"command"`
	// KVVersion is the layout version of the extension's own KV namespaces
	// (07-02). The host records the version an extension last migrated to
	// and refuses to start a manifest declaring an older one (kv_downgrade).
	KVVersion int `json:"kv_version,omitempty"`
	// Permissions are the host services beyond the extension's own surfaces
	// it asks to use: the operator sees them at install and in `extension
	// list`, and the host refuses a call one of them gates unless it is
	// declared here. Packages are not sandboxed, so a permission is consent
	// and a guard against accidental leaks, but it is enforced as though it
	// were the boundary.
	Permissions []string `json:"permissions,omitempty"`
	Provides    Provides `json:"provides"`
}

// Permissions an extension may declare.
const (
	// PermissionTelemetrySink receives every named telemetry event the host
	// writes to its telemetry events log (telemetry.sink), from every
	// scope: it sees the whole machine's activity.
	PermissionTelemetrySink = "telemetry.sink"
	// PermissionTelemetryMetrics receives each collection of the host's
	// meter (telemetry.metrics), whose numbers cover every scope.
	PermissionTelemetryMetrics = "telemetry.metrics"
	// PermissionTelemetryTraces receives the host's finished spans
	// (telemetry.traces): one for each lifecycle record, from every scope,
	// carrying the record's identifiers.
	PermissionTelemetryTraces = "telemetry.traces"
	// PermissionTelemetryCapture writes named telemetry events to the
	// host's telemetry events log, which every sink receives
	// (telemetry.capture).
	PermissionTelemetryCapture = "telemetry.capture"
	// PermissionProbes lists and runs the setup probes the host, its
	// extensions and its executors offer (probe.list, probe.run): read-only
	// checks of the machine, such as whether Claude Code is signed in.
	PermissionProbes = "probes"
	// PermissionConfigRead reads the configuration with every reference
	// redacted, and builds, validates and traces candidates of it that the
	// host holds (config.base, config.edit, config.validate, config.trace).
	// Nothing on the wire applies a configuration: only the operator does.
	PermissionConfigRead = "config.read"
	// PermissionOperationGate is asked, through operation.gate, about every
	// call of another extension's toolbelt operation in a scope the
	// extension is configured in: it sees each call's input and may hold
	// or refuse the call (extension.Gate).
	PermissionOperationGate = "operation.gate"
	// PermissionActionSubmit lists and invokes actions for people the
	// extension identifies on its own surface (action.list, action.submit), such as answering a
	// person's approval request from a button they pressed. The caller is
	// always of the extension's own kind ("<name>:<id>"): the provider
	// decides whether that caller may act.
	PermissionActionSubmit = "action.submit"
	// PermissionStartGate is asked, through work.admit, before the first
	// attempt of any Work starts in a scope the extension is configured
	// in, and may hold it until the extension settles the hold
	// (work.settle_hold), which starts it or cancels it
	// (extension.StartGate).
	PermissionStartGate = "work.start_gate"
)

// PermissionInfo says what a permission lets an extension do, in words the
// operator reads at install.
type PermissionInfo struct {
	Name, Summary string
}

// KnownPermissions are the permissions this host understands, in the order
// they are shown.
var KnownPermissions = []PermissionInfo{
	{PermissionTelemetrySink, "receives every telemetry event the host records, from every scope"},
	{PermissionTelemetryMetrics, "receives the host's operational metrics, which cover every scope"},
	{PermissionTelemetryTraces, "receives the host's trace spans, one for each lifecycle transition in every scope, with its identifiers"},
	{PermissionTelemetryCapture, "records telemetry events, which every telemetry sink receives"},
	{PermissionProbes, "runs the read-only setup probes of the host, its extensions and executors"},
	{PermissionConfigRead, "reads the whole configuration, references redacted, and proposes edits it never applies"},
	{PermissionOperationGate, "sees every toolbelt call to other extensions in its scopes, with its input, and may hold or refuse it"},
	{PermissionActionSubmit, "lists and invokes actions, such as answering a person's approval request, for people it identifies on its own surface"},
	{PermissionStartGate, "sees every Work in its scopes before it first starts, and may hold it until it lets it start or cancels it"},
}

// PermissionSummary is the summary of a known permission ("" otherwise).
func PermissionSummary(name string) string {
	for _, p := range KnownPermissions {
		if p.Name == name {
			return p.Summary
		}
	}
	return ""
}

// Allows reports whether the manifest declares permission.
func (m Manifest) Allows(permission string) bool {
	for _, p := range m.Permissions {
		if p == permission {
			return true
		}
	}
	return false
}

// Provides lists the surfaces an extension implements. Each enables the
// catalogue methods whose Method.Provides names it; the host never calls,
// and refuses callbacks from, a surface the manifest does not declare.
type Provides struct {
	// Connections are config connection types the extension validates.
	Connections []TypeDecl `json:"connections,omitempty"`
	// Extensions are scope extension entry types; Ingress marks an entry
	// that registers ingress sources at configure time.
	Extensions []ExtensionDecl `json:"extensions,omitempty"`
	// Families are every event family the extension produces through
	// ingress, event.accept or toolbelt emission, with recoverability.
	Families []Family `json:"families,omitempty"`
	// Schemas are the payload schemas the extension writes and reads, each
	// with the versions it can read; the highest is the one it writes
	// (07-02, schema evolution).
	Schemas []SchemaDecl `json:"schemas,omitempty"`
	// Routes are route handler names; Config marks a handler that
	// validates its routes' opaque config.
	Routes []RouteDecl `json:"routes,omitempty"`
	// WorkKinds are the Work kinds the extension's routes create, with
	// their lifecycle policy.
	WorkKinds []WorkKindDecl `json:"work_kinds,omitempty"`
	// Recurrences are calendar recurrence kinds for timer.arm.
	Recurrences []string `json:"recurrences,omitempty"`
	// Operations are toolbelt operations the extension serves.
	Operations []OperationDecl `json:"operations,omitempty"`
	// Toolsets are named sets of the extension's operations (and builtins)
	// for the roles its agents play, which config grants as "@<name>"
	// (extension.Toolset).
	Toolsets []ToolsetDecl `json:"toolsets,omitempty"`
	// Access marks an extension that holds a binding's runs to what the
	// operator lists for it in the binding's access, under the extension's
	// name: its operations and run layers go by it (extension.Authority.Access).
	// The host refuses a config with access for an extension that doesn't
	// declare it, since nothing would hold the binding to it.
	Access *AccessDecl `json:"access,omitempty"`
	// EntryGated marks an extension whose operations join a generation's
	// toolbelt only when an enabled scope has one of its entries: removing
	// the last entry removes them, and a binding still granting them keeps
	// running with its calls undeclared (inproc.EntryGated).
	EntryGated bool `json:"entry_gated,omitempty"`
	// DependencyFilter marks an extension whose wait dependencies carry an
	// opaque filter the host evaluates through dependency.filter.
	DependencyFilter bool `json:"dependency_filter,omitempty"`
	// OperationGate marks an extension the host asks, through
	// operation.gate, before every call of another extension's operation
	// (extension.Gate).
	OperationGate bool `json:"operation_gate,omitempty"`
	// StartGate marks an extension the host asks, through work.admit,
	// before the first attempt of any Work starts (extension.StartGate).
	StartGate bool `json:"start_gate,omitempty"`
	// Executors are executor registrations with their mechanical
	// capabilities and optional controls.
	Executors []ExecutorDecl `json:"executors,omitempty"`
	// Resources are resource provider types.
	Resources []ResourceDecl `json:"resources,omitempty"`
	// Sandboxes are process sandbox provider types (extension.SandboxProvider):
	// the host plans a binding's launches through sandbox_provider.plan and
	// proves a recovered one through sandbox_provider.adopt, and checks a
	// binding's sandbox config through validate with kind sandbox.
	Sandboxes []SandboxDecl `json:"sandboxes,omitempty"`
	// Containers are container provider types (extension.ContainerProvider):
	// the host plans, creates, signals, stops, inspects, lists and removes a
	// binding's containers through container_provider.*, and checks a
	// binding's container config through validate with kind container.
	Containers []ContainerDecl `json:"containers,omitempty"`
	// Tunnels are tunnel provider types (extension.TunnelProvider) that
	// expose the host's webhook listener: settings.webhooks.tunnel names
	// one, the package checks its config through validate with kind
	// tunnel, the host holds tunnel.run open with that config for the
	// daemon's life, and the package reports each public URL back through
	// tunnel.url.
	Tunnels []TunnelDecl `json:"tunnels,omitempty"`
	// BackupDestinations are backup destination types
	// (extension.BackupDestination): settings.backup.destinations names
	// one, and the host ships each published bundle to it and can list and
	// fetch bundles from it.
	BackupDestinations []BackupDestinationDecl `json:"backup_destinations,omitempty"`
	// Verifiers are credential verifier types (extension.CredentialVerifier)
	// that check bearer credentials an identity provider issued: an admin
	// trusts an issuer of one of these types (PUT /v1/auth/issuers/{id}),
	// the package checks the issuer's config through validate with kind
	// verifier, and the host asks it through credential.verify about each
	// credential it didn't issue itself.
	Verifiers []VerifierDecl `json:"verifiers,omitempty"`
	// SecretSchemes are secret reference schemes the package resolves
	// (extension.SecretProvider): a secret slot may then hold
	// "<scheme>:<reference>", which config validation accepts only while a
	// package declares the scheme, and the host asks the package for the
	// value through secret.serve when the slot's authorised consumer needs
	// it. Each scheme is the package's name or begins with it and "-", and
	// none is a built-in form (BuiltinSecretSchemes).
	SecretSchemes []SecretSchemeDecl `json:"secret_schemes,omitempty"`
	// Tasks are host-paced background passes (projection, timer ensure,
	// executor housekeeping, webhook management).
	Tasks []TaskDecl `json:"tasks,omitempty"`
	// Webhooks marks an extension that receives webhook.handle for the
	// paths its configure result registers under /<name>/.
	Webhooks bool `json:"webhooks,omitempty"`
	// WebhookMaxBytes is the largest webhook request body, in bytes, the
	// extension accepts: the host reads no more before webhook.handle and
	// answers a larger request 413. Zero is DefaultWebhookBodyBytes; it
	// needs webhooks and is at most MaxWebhookBodyBytes, the host's own
	// bound, so a package can't ask for an unbounded read.
	WebhookMaxBytes int64 `json:"webhook_max_bytes,omitempty"`
	// Addresses marks an extension that says where outside services send
	// what its entries take, and who is connected (address.list,
	// address.reveal; extension.AddressProvider). It needs webhooks.
	Addresses bool `json:"addresses,omitempty"`
	// Exporters marks a telemetry exporter (telemetry.export).
	Exporters bool `json:"exporters,omitempty"`
	// Checks are doctor checks; Deep checks run only with secrets.
	Checks []CheckDecl `json:"checks,omitempty"`
	// Setup is the `open-conduit init <type>` flow.
	Setup *SetupDecl `json:"setup,omitempty"`
	// Annotate marks an extension that contributes Work annotations.
	Annotate bool `json:"annotate,omitempty"`
	// RunEnvironment marks an extension that contributes an environment
	// layer to the runs of Work in the scopes that use it (run.environment).
	RunEnvironment bool `json:"run_environment,omitempty"`
	// Actions marks an extension that offers actions on scopes and Work
	// (work.actions, work.act).
	Actions bool `json:"actions,omitempty"`
	// SecretActions declares that some of those actions ask a person for a
	// secret (extension.Action.Secret). A host too old to take the value
	// privately doesn't know this field and refuses the package, so it can
	// never draw such a prompt as an ordinary text box. It needs actions.
	SecretActions bool `json:"secret_actions,omitempty"`
	// Panels marks an extension that shows panels on scope and Work pages
	// (view.render). Their buttons invoke its actions.
	Panels bool `json:"panels,omitempty"`
	// EntryNamed marks an extension that goes, on a scope, by the name of
	// the first of its entries there rather than by its own: its action
	// provider (so an action's delivery is "<entry>/<action>/...") and the
	// source of its annotations. It needs an extension type.
	EntryNamed bool `json:"entry_named,omitempty"`
	// Pages are pages the extension contributes to the operator's web view
	// (extension.Page). Each names one of its extension types, work kinds
	// and, optionally, route handlers, and its actions: it needs actions.
	Pages []PageDecl `json:"pages,omitempty"`
	// ConfigCandidate marks an extension whose Work proposes configuration
	// for the operator to review and apply (config.candidate). Without
	// permission config.read it has no handles to propose, and the host
	// never calls it.
	ConfigCandidate bool `json:"config_candidate,omitempty"`
	// CandidateEdits declares that some of those changes hold several edits
	// (extension.CandidateChange.Edits). A host too old to draw them all
	// refuses the package, rather than offer Approve on edits it hides; the
	// host refuses a candidate with such a change from a package without it.
	CandidateEdits bool `json:"candidate_edits,omitempty"`
	// Render marks an extension that renders its own families for agent
	// prompts (event.render).
	Render bool `json:"render,omitempty"`
	// DescribeEvents marks an extension that says what its own families'
	// Events are to a person reading a Work's history (event.describe).
	DescribeEvents bool `json:"describe_events,omitempty"`
	// Targets are the wait target kinds the extension resolves
	// (target.resolve; inproc.Targeter), such as "job" for a `job:<name>`
	// wait another extension's wait operation names.
	Targets []string `json:"targets,omitempty"`
	// SegmentEnd marks an extension told when an execution segment run in
	// a container ends (segment.ended; inproc.SegmentEnder), so it revokes
	// what it issued for it.
	SegmentEnd bool `json:"segment_end,omitempty"`
	// WorkErased marks an extension told when an operator has a piece of
	// Work erased (work.erased; extension.WorkEraser), so it takes the words
	// out of what it keeps of the Work itself. One that keeps none declares
	// it too: the host names each running package that doesn't.
	WorkErased bool `json:"work_erased,omitempty"`
	// Playbooks is a directory, relative to the manifest, of prompt
	// material the host offers agent executors (a first-party convention).
	Playbooks string `json:"playbooks,omitempty"`
	// Probes are the read-only setup probes the extension offers setup
	// sessions (extension.SetupProbes), by their own names: the host lists
	// each under "<name>.<probe>" and runs it through probe.serve.
	Probes []ProbeInfo `json:"probes,omitempty"`
	// SignIns are the kinds of sign-in the extension offers a person
	// (extension.SignInProvider), by their own names: the host lists each
	// under "<name>.<sign-in>", runs both halves through signin.start and
	// signin.complete, and keeps what each gave the extension in the daemon's
	// secret store, through secret.keep. The package runs while it keeps any.
	SignIns []SignInDecl `json:"sign_ins,omitempty"`
	// ExternalStores declare stores larger than coordination state (search
	// indexes, big tables). Each is reached through a connection of the
	// named type, so it is visible in config and never hidden in KV.
	ExternalStores []ExternalStore `json:"external_stores,omitempty"`
}

// TypeDecl declares a connection type and, optionally, the fields its
// config and secret_refs take (Fields, those marked Secret being
// secret_refs).
type TypeDecl struct {
	Type   string      `json:"type"`
	Fields []FieldDecl `json:"fields,omitempty"`
}

// AccessDecl declares that the extension takes a binding's access config,
// which it checks through validate with kind access.
type AccessDecl struct {
	Fields []FieldDecl `json:"fields,omitempty"`
}

// PageDecl is a page the extension contributes (extension.Page).
type PageDecl struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Summary  string   `json:"summary,omitempty"`
	Entry    string   `json:"entry"`
	WorkKind string   `json:"work_kind"`
	Start    string   `json:"start"`
	Compose  []string `json:"compose,omitempty"`
	Route    string   `json:"route,omitempty"`
}

// Page is the declared page.
func (d PageDecl) Page() extension.Page {
	return extension.Page{ID: d.ID, Title: d.Title, Summary: d.Summary, Entry: d.Entry, WorkKind: d.WorkKind, Start: d.Start, Compose: d.Compose, Route: d.Route}
}

type ExtensionDecl struct {
	Type    string `json:"type"`
	Ingress bool   `json:"ingress,omitempty"`
	// IngressScope says which scope an ingress type's entry takes ingress
	// into. Absent (IngressScopeConfig), it is the one the entry is in,
	// whose ID its config has (scope: the host adds it when the operator
	// left it out), and no descendant inherits the entry, so one upstream
	// isn't ingested twice. IngressScopeInEffect makes the entry's sources its own in
	// each scope it is in effect in, as configure lists it there, for a
	// type whose sources carry only what that scope asked for (the MCP
	// bridge's event subscriptions); its config names no scope.
	IngressScope string `json:"ingress_scope,omitempty"`
	// Sources marks an ingress type that says which sources an entry
	// declares before it is configured (validate kind sources,
	// ValidateSources), so the host can tell what a config would change
	// before it is applied. Certification requires it of an ingress type
	// whose config names its scope.
	Sources bool `json:"sources,omitempty"`
	// Connection is the connection type every entry of the type needs
	// (connection), when it can do nothing without one. Config check refuses
	// an entry that names none, or one of another type.
	Connection string `json:"connection,omitempty"`
	// Settings are the entry config fields that are safe to show the
	// operator, with their value types. The host reads them from an entry's
	// config itself, so the operator's view of the config (and `config
	// check`) needs no process; every other field is shown by name alone.
	Settings []SettingDecl `json:"settings,omitempty"`
	// Describe lists what an entry sets up (a schedule's jobs), read by the
	// host from the entry's config.
	Describe *DescribeDecl `json:"describe,omitempty"`
	// Fields describe the entry config's fields for the operator's
	// catalogue (`open-conduit adapters`, the config editor).
	Fields []FieldDecl `json:"fields,omitempty"`
	// Choices names the entry config's fields whose values the extension
	// can list, by name, as the outside service has them now (choice.list;
	// extension.ChoiceProvider).
	Choices []string `json:"choices,omitempty"`
	// Operations marks an entry type whose config declares toolbelt
	// operations (extension.EntryOperationDecl): validate returns an
	// entry's (ValidateResult.Operations), the host registers each as
	// <extension>.<entry>.<name> where the entry is in effect, and serves
	// a call of one through operation.call with the entry
	// (OperationParams.Entry).
	Operations bool `json:"operations,omitempty"`
	// Sandbox says whether an entry of the type names a process sandbox
	// (the entry's sandbox, provider and config, as a binding's): one of
	// EntrySandboxRequired or EntrySandboxOptional. Absent, config check
	// refuses an entry that names one, since nothing would confine. The
	// package's own processes for an entry then launch through
	// sandbox.entry_plan, which plans them with the entry's provider and
	// policy and never the package's.
	Sandbox string `json:"sandbox,omitempty"`
}

// Ingress scopes (ExtensionDecl.IngressScope).
const (
	IngressScopeConfig   = ""
	IngressScopeInEffect = "in_effect"
)

// Entry sandbox modes (ExtensionDecl.Sandbox).
const (
	// EntrySandboxRequired: config check refuses an entry with no sandbox.
	EntrySandboxRequired = "required"
	// EntrySandboxOptional: an entry may name a sandbox or not.
	EntrySandboxOptional = "optional"
)

// Setting value types.
const (
	SettingString  = "string"
	SettingBoolean = "boolean"
	SettingNumber  = "number"
	SettingStrings = "strings"
)

// SettingDecl is one top-level entry config field safe to show the operator
// (extension.Setting). A field missing from the config shows Default when
// one is declared, and is left out otherwise; a value of another type is
// left out. It must never name a field that can carry a credential.
type SettingDecl struct {
	Field   string          `json:"field"`
	Type    string          `json:"type"`
	Default json.RawMessage `json:"default,omitempty"`
}

// FieldDecl describes one field of a type's config object for the
// operator's catalogue (`open-conduit adapters`, the config editor and the
// configuration reference): its name, what it means, the default it takes
// when absent, whether it is required and, for a fixed set of values, its
// options. On a connection type, Secret marks a key of the connection's
// secret_refs rather than a config field. It is descriptive only: the
// type's own validate checks the config. The exception is Playbooks, on an
// executor: it marks the field naming the directory its playbooks are read
// from, which the host holds read-only for confined runs when a binding of an
// included folder names one (extension.HeldPath).
type FieldDecl struct {
	Name      string   `json:"name"`
	Help      string   `json:"help,omitempty"`
	Default   string   `json:"default,omitempty"`
	Required  bool     `json:"required,omitempty"`
	Options   []string `json:"options,omitempty"`
	Secret    bool     `json:"secret,omitempty"`
	Playbooks bool     `json:"playbooks,omitempty"`
	// Verbatim marks a field of an extension type's entries whose value holds
	// JSON taken from elsewhere as it is, such as another program's JSON
	// Schema. The host refuses a null anywhere in a config, since a field with
	// none is left out, but within such a value it is data: the extension's
	// validate judges it.
	Verbatim bool `json:"verbatim,omitempty"`
}

// DefaultText is the setting's default as a catalogue field shows it: a
// string unquoted, any other value as its JSON; "" when it has none.
func (d SettingDecl) DefaultText() string {
	if len(d.Default) == 0 {
		return ""
	}
	if d.Type == SettingString {
		var s string
		if json.Unmarshal(d.Default, &s) == nil {
			return s
		}
	}
	var b bytes.Buffer
	if json.Compact(&b, d.Default) != nil {
		return string(d.Default)
	}
	return b.String()
}

// WithSettingDefaults is fields with each one that gives no default taking
// its setting's, so a type that declares both states a default once.
func WithSettingDefaults(fields []FieldDecl, settings []SettingDecl) []FieldDecl {
	out := slices.Clone(fields)
	for i, f := range out {
		if f.Default != "" || f.Secret {
			continue
		}
		for _, s := range settings {
			if s.Field == f.Name {
				out[i].Default = s.DefaultText()
			}
		}
	}
	return out
}

// settingDisagreements are the fields whose default differs from their
// setting's, which would show the operator two defaults for one field.
func settingDisagreements(fields []FieldDecl, settings []SettingDecl) []error {
	var errs []error
	for _, f := range fields {
		for _, s := range settings {
			if s.Field == f.Name && f.Default != "" && s.DefaultText() != f.Default {
				errs = append(errs, fmt.Errorf("field %q default %q is not its setting's %q; declare it once", f.Name, f.Default, s.DefaultText()))
			}
		}
	}
	return errs
}

// MaxFieldHelp is the longest help a FieldDecl may give.
const MaxFieldHelp = 400

// validateFields checks a type's field declarations: each a field name
// declared once (a secret_refs key apart from the config's), help of one
// line, a required field without a default, distinct non-empty options
// that include the default, and Secret only where secrets is set (a
// connection type).
func validateFields(decls []FieldDecl, secrets bool) []error {
	var errs []error
	seen := map[string]bool{}
	for _, f := range decls {
		fail := func(format string, args ...any) {
			errs = append(errs, fmt.Errorf("field %q: "+format, append([]any{f.Name}, args...)...))
		}
		key := f.Name
		if f.Secret {
			key = "secret_refs." + key
		}
		if !fieldPattern.MatchString(f.Name) || seen[key] {
			fail("must be a distinct field name")
		}
		seen[key] = true
		if len(f.Help) > MaxFieldHelp || strings.ContainsAny(f.Help, "\r\n") || f.Help != strings.TrimSpace(f.Help) {
			fail("help must be one line of at most %d bytes, without surrounding spaces", MaxFieldHelp)
		}
		if strings.ContainsAny(f.Default, "\r\n") {
			fail("default must be one line")
		}
		if f.Required && f.Default != "" {
			fail("is required, so it has no default")
		}
		if f.Secret && !secrets {
			fail("only a connection type's fields are secret_refs")
		}
		for i, o := range f.Options {
			if o == "" || strings.ContainsAny(o, "\r\n") || slices.Contains(f.Options[:i], o) {
				fail("options must be distinct, non-empty and one line")
				break
			}
		}
		if len(f.Options) > 0 && f.Default != "" && !slices.Contains(f.Options, f.Default) {
			fail("default %q is not one of its options", f.Default)
		}
	}
	return errs
}

// DescribeDecl says what an entry sets up: one line per element of the
// top-level array field List, named by the element's Name field and
// detailed by its Detail field (a string, number or boolean; "" when
// absent). Elements without a string Name are skipped.
type DescribeDecl struct {
	List   string `json:"list"`
	Name   string `json:"name"`
	Detail string `json:"detail,omitempty"`
}

// probeName is a probe's own name, which the host prefixes with the
// extension's.
var probeName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

var fieldPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,62}$`)

// Value is the setting's value in an entry config object: the field's
// value when it has the declared type, else Default when the field is
// absent; false when there is none.
func (d SettingDecl) Value(config map[string]json.RawMessage) (any, bool) {
	raw, ok := config[d.Field]
	if !ok || string(raw) == "null" {
		if len(d.Default) == 0 {
			return nil, false
		}
		raw = d.Default
	}
	return settingValue(d.Type, raw)
}

func settingValue(typ string, raw json.RawMessage) (any, bool) {
	var ok bool
	switch typ {
	case SettingString:
		var v string
		ok = json.Unmarshal(raw, &v) == nil
		return v, ok
	case SettingBoolean:
		var v bool
		ok = json.Unmarshal(raw, &v) == nil
		return v, ok
	case SettingNumber:
		var v float64
		ok = json.Unmarshal(raw, &v) == nil
		if ok && v == float64(int64(v)) {
			return int64(v), true
		}
		return v, ok
	case SettingStrings:
		var v []string
		ok = json.Unmarshal(raw, &v) == nil
		if v == nil {
			v = []string{}
		}
		return v, ok
	}
	return nil, false
}

// DescribeEntry is one line DescribeDecl yields.
type DescribeEntry struct{ Name, Detail string }

// Entries are the lines an entry config yields.
func (d DescribeDecl) Entries(config map[string]json.RawMessage) []DescribeEntry {
	var items []map[string]json.RawMessage
	if json.Unmarshal(config[d.List], &items) != nil {
		return nil
	}
	var out []DescribeEntry
	for _, item := range items {
		var name string
		if json.Unmarshal(item[d.Name], &name) != nil || name == "" {
			continue
		}
		e := DescribeEntry{Name: name}
		if raw, ok := item[d.Detail]; ok && d.Detail != "" {
			var v any
			if json.Unmarshal(raw, &v) == nil {
				switch x := v.(type) {
				case string:
					e.Detail = x
				case float64, bool:
					e.Detail = strings.TrimSpace(string(raw))
				}
			}
		}
		out = append(out, e)
	}
	return out
}

// Family mirrors extension.EventFamily: a family is re-derivable through
// reconcile, or states what is lost without push.
type Family struct {
	Type        string `json:"type"`
	ReDerivable bool   `json:"re_derivable"`
	Loss        string `json:"loss,omitempty"`
	// Sealed marks a family only the extension's own emit operations may
	// emit: the builtin emit refuses it (extension.Registration.SealedEventTypes).
	Sealed bool `json:"sealed,omitempty"`
}
type RouteDecl struct {
	Handler string `json:"handler"`
	Config  bool   `json:"config,omitempty"`
	// Binding marks a handler that checks the binding each of its routes
	// binds, through validate with kind binding (inproc.ConfigType.Binding).
	Binding bool `json:"binding,omitempty"`
	// Samples marks a handler that offers sample Events for a route trace
	// through route.samples (extension.RouteSampler).
	Samples bool `json:"samples,omitempty"`
	// Fields describe the route config's fields (FieldDecl).
	Fields []FieldDecl `json:"fields,omitempty"`
}

// WorkKindDecl mirrors the host's WorkKindPolicy; Trigger marks a kind whose
// trigger selection the host asks for through work_kind.trigger.
type WorkKindDecl struct {
	Kind     string `json:"kind"`
	Standing bool   `json:"standing,omitempty"`
	Trigger  bool   `json:"trigger,omitempty"`
	// Timed marks Work that runs on a clock (inproc.WorkKind.Timed): a dry
	// run starts none of it.
	Timed bool `json:"timed,omitempty"`
	// RunOnce marks Work that does all its work in one attempt
	// (inproc.WorkKind.RunOnce): a handoff completes it rather than
	// leaving it waiting for input.
	RunOnce bool `json:"run_once,omitempty"`
}

// Operation kinds mirror extension.Operation's three mutually exclusive
// handler fields.
const (
	OperationHandler = "handler"
	OperationWait    = "wait"
	OperationEmit    = "emit"
)

// targetKind is the form of a wait target kind an extension resolves: the
// prefix of a `<kind>:<name>` wait condition.
var targetKind = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// capabilityName is the form of a capability an operation serves, the same
// as an operation's name.
var capabilityName = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,127}$`)

// OperationDecl declares one toolbelt operation. Commit marks an emit whose
// plan writes records through emit.commit. Summary says in one line what it
// does (extension.Operation.Summary). Guidance is the operation's agent
// guidance (extension.Operation.Guidance), served to executions whose grant
// includes it. Input is the JSON Schema of the input's data, an object;
// sdk.Handler, sdk.Wait and sdk.Emit derive it from the handler's input
// struct. The host carries it and does not yet check calls against it.
type OperationDecl struct {
	Name     string          `json:"name"`
	Kind     string          `json:"kind"`
	Commit   bool            `json:"commit,omitempty"`
	Summary  string          `json:"summary,omitempty"`
	Guidance string          `json:"guidance,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`
	// Wants says what a call does in a person's words, for whoever is
	// asked to approve it (extension.Operation.Wants): a verb phrase after
	// "wants to", with {field} for a top-level input value.
	Wants string `json:"wants,omitempty"`
	// Serves, on a handler, names a capability the operation answers
	// (extension.Operation.Serves), such as git.credential.
	Serves string `json:"serves,omitempty"`
	// ReadOnly, on an operation that serves a capability, says that what it
	// answers lets a run read and change nothing (extension.Operation.ReadOnly).
	ReadOnly bool `json:"read_only,omitempty"`
	// SecretOutput, on a handler or a wait, names the top-level fields of its output
	// whose string values are secrets (extension.Operation.SecretOutput):
	// the host keeps no replay of its result and scrubs the values from
	// what the calling execution publishes.
	SecretOutput []string `json:"secret_output,omitempty"`
	// Answers names the Event types a call answers, sending what the agent
	// says to whoever wrote one (extension.Operation.Answers).
	Answers []string `json:"answers,omitempty"`
}

// ToolsetDecl declares a toolset (extension.Toolset): its name, in the
// extension's namespace, and its operations, each with the toolset version
// it joined in. Each operation is one the manifest declares or a builtin.
type ToolsetDecl struct {
	Name       string                       `json:"name"`
	Summary    string                       `json:"summary,omitempty"`
	Operations []extension.ToolsetOperation `json:"operations"`
}

// PoolJobs is the capacity pool of job executors: settings.job_concurrency
// bounds them, and settings.concurrency every other executor (agent turns),
// so neither starves the other.
const PoolJobs = "jobs"

// ExecutorDecl declares an executor. Capabilities are exactly the bind-time
// labels of domain.Capabilities; Controls are optional host-driven methods.
type ExecutorDecl struct {
	Name         string       `json:"name"`
	Capabilities Capabilities `json:"capabilities"`
	Controls     Controls     `json:"controls,omitempty"`
	// ResourceMode marks an executor that says which resource mode a
	// binding config makes it request, through validate with kind
	// executor_mode, so config check can tell when a resource config's own
	// mode never applies and pass the requested mode to a provider's sandbox
	// check (config.ResourceModer).
	ResourceMode bool `json:"resource_mode,omitempty"`
	// Playbook marks an executor that says which playbook a binding config
	// starts its turns on, through validate with kind executor_playbook, so
	// config check can tell when a binding doesn't grant the operations
	// the playbook declares (extension.PlaybookNamer).
	Playbook bool `json:"playbook,omitempty"`
	// VersionProbe marks an executor that names, through validate with
	// kind executor_probe, the command that shows it is installed where a
	// binding config runs it, so a container provider's doctor check can
	// run it in the binding's image (extension.VersionProber).
	VersionProbe bool `json:"version_probe,omitempty"`
	// LaunchNeeds marks an executor that says, through validate with kind
	// executor_needs, what every confined launch of a binding config needs
	// (hosts, and paths beneath {workspace} or {run}, or absolute), so config check
	// can refuse a container grant that could never satisfy it
	// (extension.LaunchNeeder).
	LaunchNeeds bool `json:"launch_needs,omitempty"`
	// SessionPaths are the files and directories under a Work's container
	// home that hold the executor's session, relative to it, which the
	// host keeps in the artifact store (extension.SessionKeeper).
	SessionPaths []string `json:"session_paths,omitempty"`
	// FolderConfig marks an executor whose binding config names folders,
	// so a binding from an included folder is adapted to that folder
	// through validate with kind executor_folder before it is validated
	// and stored (extension.FolderConfigurer).
	FolderConfig bool `json:"folder_config,omitempty"`
	// Pool is the capacity pool the executor's runs count against: "" for
	// agent turns (settings.concurrency), PoolJobs for jobs
	// (settings.job_concurrency).
	Pool string `json:"pool,omitempty"`
	// LaunchNames are other names an operator may give the executor where
	// it picks one to launch interactively (`init --with`); they need the
	// interactive_launch control (extension.InteractiveLauncher.LaunchNames).
	LaunchNames []string `json:"launch_names,omitempty"`
	// Fields describe the binding config's fields (FieldDecl).
	Fields []FieldDecl `json:"fields,omitempty"`
}

// Capabilities are the PRD's mechanical labels, checked at bind time. No
// semantic suitability claim is expressible.
type Capabilities struct {
	Interrupt bool   `json:"interrupt,omitempty"`
	Inject    bool   `json:"inject,omitempty"`
	Resume    bool   `json:"resume,omitempty"`
	Workspace bool   `json:"workspace,omitempty"`
	Toolbelt  string `json:"toolbelt"`
	// Sandbox and Container mark an executor that runs a binding's launch
	// in its process sandbox or its container (domain.Capabilities), through
	// the run's brokers: sandbox.plan and sandbox.adopt, container.launch
	// and container.adopt.
	Sandbox   bool `json:"sandbox,omitempty"`
	Container bool `json:"container,omitempty"`
	// NoProcess marks an executor that runs no process the agent controls
	// (domain.Capabilities.NoProcess): a scope that requires isolation
	// accepts its bindings without a sandbox or container.
	NoProcess bool `json:"no_process,omitempty"`
	// OnDemand marks an executor that starts a run whose resource isn't made
	// yet and carries its session into it later
	// (domain.Capabilities.OnDemand). It needs resume, workspace and a
	// toolbelt.
	OnDemand bool `json:"on_demand,omitempty"`
}

// Controls are optional executor methods that are not capabilities: stop
// (physical-stop evidence), forget (retention cleanup), sweep (releasing
// the private state of executions the host doesn't know), attach and
// container_attach (operator takeover, on the host or in the binding's
// container), live (a running attempt's output so far),
// interactive_launch (a session of the executor's CLI on a playbook in the
// operator's terminal, outside any Work), continuity (show and clear what
// the executor keeps for a Work between attempts), taken_in (which injected
// Events a running attempt has taken in) and account (which account a
// binding's runs sign in with).
type Controls struct {
	Stop              bool `json:"stop,omitempty"`
	Forget            bool `json:"forget,omitempty"`
	Sweep             bool `json:"sweep,omitempty"`
	Attach            bool `json:"attach,omitempty"`
	ContainerAttach   bool `json:"container_attach,omitempty"`
	Live              bool `json:"live,omitempty"`
	InteractiveLaunch bool `json:"interactive_launch,omitempty"`
	Continuity        bool `json:"continuity,omitempty"`
	TakenIn           bool `json:"taken_in,omitempty"`
	Account           bool `json:"account,omitempty"`
}

// ResourceDecl declares a resource provider and the modes it supports. One that
// makes no workspace has none, and declares Accesses.
type ResourceDecl struct {
	Type  string   `json:"type"`
	Modes []string `json:"modes"`
	// Accesses are the ways a run may reach what the provider makes while the
	// run keeps going, through provider.make, provider.reach and
	// provider.remove (extension.InstanceProvider).
	Accesses []extension.ResourceAccess `json:"accesses,omitempty"`
	// ModeDefault marks a provider that names the mode a resource config
	// sets as its default, through validate with kind resource_mode
	// (config.Registry.ResourceModeDefault).
	ModeDefault bool `json:"mode_default,omitempty"`
	// Sandbox marks a provider that refuses a resource config whose
	// workspace a sandboxed executor could only use by writing outside it,
	// through validate with kind resource_sandbox
	// (config.Registry.ResourceSandbox).
	Sandbox bool `json:"sandbox,omitempty"`
	// Sweep marks a provider the host asks, on a slow cadence, to remove
	// the spare resources no lease release covers, through provider.sweep
	// (extension.ResourceSweeper).
	Sweep bool `json:"sweep,omitempty"`
	// Unsaved marks a provider the host asks, before a move, which of its
	// resources hold work that exists only there, through provider.unsaved
	// (extension.ResourceUnsavedReporter).
	Unsaved bool `json:"unsaved,omitempty"`
	// Refresh marks a provider whose resources have versions and that finds
	// out the newest one when a run asks, through provider.refresh
	// (extension.ResourceRefresher).
	Refresh bool `json:"refresh,omitempty"`
	// Read marks a provider that can read files of its resource without
	// making one, through provider.read (extension.ResourceReader).
	Read bool `json:"read,omitempty"`
	// Sites marks a provider that makes resources at the site a launch is
	// placed at (extension.ResourceSiteUser): provider.acquire hands it the
	// site, it runs commands there and later at the sites its resources
	// are at through site.run, and config check asks it, through validate
	// with kind resource_site, whether a resource config can only be made
	// at a site.
	Sites bool `json:"sites,omitempty"`
	// Settings are the resource config fields safe to show the operator
	// (config.Registry.ResourceSettings), as an extension type's are.
	Settings []SettingDecl `json:"settings,omitempty"`
	// Fields describe the resource config's fields (FieldDecl).
	Fields []FieldDecl `json:"fields,omitempty"`
}

// SandboxDecl declares a process sandbox provider type.
type SandboxDecl struct {
	Type string `json:"type"`
}

// ContainerDecl declares a container provider type. Forward marks one whose
// containers may reach the execution's toolbelt through a TCP address the
// host serves rather than its socket (extension.ContainerForwarder): the
// host asks container_provider.forward before each launch and recovery.
type ContainerDecl struct {
	Type    string `json:"type"`
	Forward bool   `json:"forward,omitempty"`
	// Probe marks a provider whose doctor check runs each of its bindings'
	// version probes (CheckBinding.Probe) in the binding's container, so
	// the executor's own check can leave those bindings to it
	// (CheckBinding.Probed).
	Probe bool `json:"probe,omitempty"`
	// Place marks a provider that chooses the machine a launch runs on and
	// runs commands there (extension.ContainerPlacer): the host asks
	// container_provider.place before anything is acquired for an
	// execution, and runs a resource provider's commands at the placement
	// through container_provider.site_run.
	Place bool `json:"place,omitempty"`
	// Store marks a provider declared with place that keeps storage out of
	// every run's reach (extension.ContainerStorer): its placements name the
	// store they reach, and the host runs a resource provider's commands in
	// one through container_provider.store_run.
	Store bool `json:"store,omitempty"`
	// Collect marks a provider that brings back what an exited container
	// wrote when its wrapper didn't (extension.ContainerCollector): the
	// host calls container_provider.collect before it adopts an exited
	// container's exit and before it removes one, and keeps a container
	// whose collect fails.
	Collect bool `json:"collect,omitempty"`
	// Reattach marks a provider whose containers outlive the wrapper that
	// started them (extension.ContainerReattacher): for a recovered
	// segment whose wrapper is gone, the host calls
	// container_provider.reattach for a new wrapper instead of stopping
	// the container and retrying the attempt.
	Reattach bool `json:"reattach,omitempty"`
	// DeliverForward marks a provider declared with forward whose runs
	// share no filesystem with the host (extension.ContainerForwardDeliverer):
	// the host calls container_provider.deliver_forward with the forward's
	// material once a launch's container is created, and again each time a
	// recovery adopts or reattaches a running one, since a daemon restart
	// or takeover serves the forward under a new CA, port and address.
	DeliverForward bool `json:"deliver_forward,omitempty"`
}

// TunnelDecl declares a tunnel provider type (settings.webhooks.tunnel).
type TunnelDecl struct {
	Type string `json:"type"`
	// Fields describe the tunnel config's fields
	// (settings.webhooks.tunnel.config, FieldDecl).
	Fields []FieldDecl `json:"fields,omitempty"`
}

// BackupDestinationDecl declares a backup destination type
// (settings.backup.destinations). Fields describe its config's fields
// (FieldDecl). Prune says the package also lists everything a target holds
// and deletes files (extension.BackupPruner), through
// backup_destination.stored and backup_destination.delete, so the host can
// prune a destination to the bundles an operator keeps.
type BackupDestinationDecl struct {
	Type   string      `json:"type"`
	Fields []FieldDecl `json:"fields,omitempty"`
	Prune  bool        `json:"prune,omitempty"`
}

// VerifierDecl declares a credential verifier type (a trusted issuer's
// type). Fields describe the issuer config's fields (FieldDecl).
type VerifierDecl struct {
	Type   string      `json:"type"`
	Fields []FieldDecl `json:"fields,omitempty"`
}

// SecretSchemeDecl declares a secret reference scheme the package
// resolves through secret.serve. Summary says in a line what a reference
// of the scheme names ("a Vault KV path and field"), for the operator.
// Writable says the package also stores values of the scheme
// (extension.SecretWriter), through secret.store and secret.delete, so
// the daemon's secret store can write to it (settings.secret_store).
type SecretSchemeDecl struct {
	Scheme   string `json:"scheme"`
	Summary  string `json:"summary,omitempty"`
	Writable bool   `json:"writable,omitempty"`
	// StoreConfig says the package checks the operator's config for the store
	// (settings.secret_store.config) through validate with kind secret_store,
	// for a writable scheme. Without it a config the store refuses is found
	// only when a value is stored.
	StoreConfig bool `json:"store_config,omitempty"`
}

// BuiltinSecretSchemes are the reference forms the host resolves itself. A
// package can't declare one.
var BuiltinSecretSchemes = []string{"stored", "keyring", "file", "env", "cmd"}

type TaskDecl struct {
	Name            string `json:"name"`
	IntervalSeconds int    `json:"interval_seconds"`
}
type CheckDecl struct {
	Name string `json:"name"`
	Deep bool   `json:"deep,omitempty"`
	// Offline marks a check that reads nothing but the configuration it is
	// given and the machine (inproc.Check.Offline), so doctor also runs it
	// with no daemon, through a package started for that alone.
	Offline bool `json:"offline,omitempty"`
	// Config marks a check that reads nothing but the configuration it is
	// given (inproc.Check.Config): what the validator accepts and can't do
	// what it says. `config check` runs it as well as doctor and shows each
	// item of a result that warns as a warning of its own, so every item of
	// such a result is one. A host that doesn't know it runs the check as
	// Offline says.
	Config bool `json:"config,omitempty"`
}
type SetupDecl struct {
	Type    string `json:"type"`
	Summary string `json:"summary"`
	Usage   string `json:"usage,omitempty"`
	// Flags say what each flag does, for `init <type> --help`
	// (extension.SetupInfo.Flags).
	Flags []SetupFlag `json:"flags,omitempty"`
	// FirstRun marks the setup whose result, with no flags, is the
	// configuration a daemon runs on when it has no config file and no
	// stored generation (extension.SetupInfo.FirstRun).
	FirstRun bool `json:"first_run,omitempty"`
	// Trial marks a setup that needs no service, which `open-conduit try`
	// runs (extension.SetupInfo.Trial).
	Trial bool `json:"trial,omitempty"`
}

// SetupFlag is one flag a setup takes (extension.SetupFlag): its name
// without dashes, what stands for its value when it takes one, and what it
// does.
type SetupFlag struct {
	Name    string `json:"name"`
	Value   string `json:"value,omitempty"`
	Summary string `json:"summary"`
}

// DeclareSetup is the manifest's declaration of a setup.
func DeclareSetup(info extension.SetupInfo) *SetupDecl {
	d := &SetupDecl{Type: info.Type, Summary: info.Summary, Usage: info.Usage, FirstRun: info.FirstRun, Trial: info.Trial}
	for _, f := range info.Flags {
		d.Flags = append(d.Flags, SetupFlag(f))
	}
	return d
}

// Info is the setup the manifest declares, as the host lists it.
func (d SetupDecl) Info() extension.SetupInfo {
	info := extension.SetupInfo{Type: d.Type, Summary: d.Summary, Usage: d.Usage, FirstRun: d.FirstRun, Trial: d.Trial}
	for _, f := range d.Flags {
		info.Flags = append(info.Flags, extension.SetupFlag(f))
	}
	return info
}

type ExternalStore struct {
	Connection  string `json:"connection"`
	Description string `json:"description"`
}

// ErrManifest wraps every manifest validation failure.
var ErrManifest = errors.New("protocol: invalid manifest")

// ErrNewerManifest refuses a manifest that uses a field this module does not
// know. Additive surfaces arrive in a release without a protocol version
// bump, so an unknown field means the package was built for a newer Open
// Conduit, not that it is broken.
var ErrNewerManifest = errors.New("protocol: manifest field from a newer Open Conduit")

var (
	namePattern  = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	identPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	dottedPart   = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	// setupFlagName is a setup flag as declared, without its dashes.
	setupFlagName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
)

// reserved names belong to core: its event families and sources (core.*,
// execution/<id>), the toolbelt protocol identifiers and the product.
var reserved = map[string]bool{"core": true, "execution": true, "os": true, "open-conduit": true, "manual": true, "operator": true}

// ParseManifest decodes a manifest strictly (unknown fields, including any
// attempt to negotiate storage, are rejected with ErrNewerManifest) and
// validates it.
func ParseManifest(data []byte) (Manifest, error) {
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		if field, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
			return Manifest{}, fmt.Errorf("%w: %s", ErrNewerManifest, field)
		}
		return Manifest{}, fmt.Errorf("%w: %v", ErrManifest, err)
	}
	if dec.More() {
		return Manifest{}, fmt.Errorf("%w: trailing data", ErrManifest)
	}
	return m, m.Validate()
}

// Validate checks the manifest offline: a supported protocol version, the
// namespacing of every owned name, operation and family consistency,
// capability labels and duplicate declarations.
func (m Manifest) Validate() error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if _, err := Negotiate(m.Protocol, Versions); err != nil {
		fail("protocol %v: %v", m.Protocol, err)
	}
	if !namePattern.MatchString(m.Name) || reserved[m.Name] {
		fail("name %q must match %s and not be reserved", m.Name, namePattern)
	}
	if m.Version == "" {
		fail("version is required")
	}
	if len([]rune(m.Title)) > MaxTitle || strings.ContainsAny(m.Title, "\r\n") || m.Title != strings.TrimSpace(m.Title) {
		fail("title must be one line of at most %d characters, without surrounding spaces", MaxTitle)
	}
	if len(m.Command) == 0 || m.Command[0] == "" {
		fail("command is required")
	} else if m.RunsOnHost() {
		if !slices.Equal(m.Command, HostRunCommand(m.Name)) {
			fail("a command run by the host must be exactly %q", strings.Join(HostRunCommand(m.Name), " "))
		}
	} else if !filepath.IsAbs(m.Command[0]) && strings.HasPrefix(filepath.Clean(m.Command[0]), "..") {
		fail("command %q leaves the extension directory", m.Command[0])
	}
	granted := map[string]bool{}
	for _, perm := range m.Permissions {
		if PermissionSummary(perm) == "" {
			// A permission this host does not know is from a newer release,
			// as an unknown field is.
			return fmt.Errorf("%w: permission %q", ErrNewerManifest, perm)
		}
		if granted[perm] {
			fail("duplicate permission %q", perm)
		}
		granted[perm] = true
	}
	p := m.Provides
	seen := map[string]bool{}
	unique := func(kind, name string) {
		if seen[kind+"\x00"+name] {
			fail("duplicate %s %q", kind, name)
		}
		seen[kind+"\x00"+name] = true
	}
	// Identifier-shaped names (config types, handlers, executors,
	// providers, tasks, checks) are the name itself or name-<suffix>.
	ident := func(kind, v string) {
		unique(kind, v)
		if !identPattern.MatchString(v) || (v != m.Name && !strings.HasPrefix(v, m.Name+"-")) {
			fail("%s %q must be %q or begin with %q", kind, v, m.Name, m.Name+"-")
		}
	}
	// Dotted names (families, operations, kinds, recurrences) begin with
	// name + ".".
	dotted := func(kind, v string) {
		unique(kind, v)
		rest, ok := strings.CutPrefix(v, m.Name+".")
		if !ok || rest == "" {
			fail("%s %q must begin with %q", kind, v, m.Name+".")
			return
		}
		for _, part := range strings.Split(rest, ".") {
			if !dottedPart.MatchString(part) {
				fail("%s %q has an invalid segment %q", kind, v, part)
				return
			}
		}
	}
	fieldDecls := func(kind, typ string, decls []FieldDecl, secrets bool) {
		for _, f := range decls {
			if f.Playbooks && kind != "executor" {
				fail("%s %q field %q: only an executor's field names its playbooks", kind, typ, f.Name)
			}
			if f.Verbatim && kind != "extension type" {
				fail("%s %q field %q: only an extension type's field is verbatim", kind, typ, f.Name)
			}
		}
		for _, err := range validateFields(decls, secrets) {
			fail("%s %q %v", kind, typ, err)
		}
	}
	for _, c := range p.Connections {
		ident("connection type", c.Type)
		fieldDecls("connection type", c.Type, c.Fields, true)
	}
	settings := func(kind, typ string, decls []SettingDecl) {
		fields := map[string]bool{}
		for _, st := range decls {
			if !fieldPattern.MatchString(st.Field) || fields[st.Field] {
				fail("%s %q setting %q must be a distinct field name", kind, typ, st.Field)
			}
			fields[st.Field] = true
			switch st.Type {
			case SettingString, SettingBoolean, SettingNumber, SettingStrings:
				if len(st.Default) > 0 {
					if _, ok := settingValue(st.Type, st.Default); !ok {
						fail("%s %q setting %q default is not a %s", kind, typ, st.Field, st.Type)
					}
				}
			default:
				fail("%s %q setting %q type %q must be string, boolean, number or strings", kind, typ, st.Field, st.Type)
			}
		}
	}
	ingress := false
	for _, x := range p.Extensions {
		ident("extension type", x.Type)
		ingress = ingress || x.Ingress
		settings("extension type", x.Type, x.Settings)
		fieldDecls("extension type", x.Type, x.Fields, false)
		if x.IngressScope != IngressScopeConfig && (x.IngressScope != IngressScopeInEffect || !x.Ingress) {
			fail("extension type %q ingress_scope must be %q on an ingress type, or absent", x.Type, IngressScopeInEffect)
		}
		if x.Connection != "" && !slices.ContainsFunc(p.Connections, func(c TypeDecl) bool { return c.Type == x.Connection }) {
			fail("extension type %q needs connection type %q, which the extension doesn't declare", x.Type, x.Connection)
		}
		if x.Sources && !x.Ingress {
			fail("extension type %q declares sources but isn't an ingress type", x.Type)
		}
		if x.Sandbox != "" && x.Sandbox != EntrySandboxRequired && x.Sandbox != EntrySandboxOptional {
			fail("extension type %q sandbox must be %q, %q or absent", x.Type, EntrySandboxRequired, EntrySandboxOptional)
		}
		for _, err := range settingDisagreements(x.Fields, x.Settings) {
			fail("extension type %q %v", x.Type, err)
		}
		for i, f := range x.Choices {
			if !fieldPattern.MatchString(f) || slices.Contains(x.Choices[:i], f) {
				fail("extension type %q choices %q must be a distinct field name", x.Type, f)
			}
		}
		if d := x.Describe; d != nil {
			if !fieldPattern.MatchString(d.List) || !fieldPattern.MatchString(d.Name) || d.Detail != "" && !fieldPattern.MatchString(d.Detail) {
				fail("extension type %q describe must name its list, name and detail fields", x.Type)
			}
		}
	}
	families := map[string]bool{}
	for _, f := range p.Families {
		dotted("family", f.Type)
		families[f.Type] = true
		if !f.ReDerivable && strings.TrimSpace(f.Loss) == "" {
			fail("family %q is not re-derivable and must state its loss", f.Type)
		}
		if f.ReDerivable && f.Loss != "" {
			fail("family %q is re-derivable and cannot declare a loss", f.Type)
		}
	}
	for _, sc := range p.Schemas {
		dotted("schema", sc.Name)
		if len(sc.Versions) == 0 {
			fail("schema %q must list its readable versions", sc.Name)
		}
		for i, v := range sc.Versions {
			if v < 1 || i > 0 && v <= sc.Versions[i-1] {
				fail("schema %q versions must be positive and strictly increasing", sc.Name)
				break
			}
		}
		if versionSegment.MatchString(sc.Name[strings.LastIndex(sc.Name, ".")+1:]) {
			fail("schema %q must name a base without a version suffix", sc.Name)
		}
	}
	if m.KVVersion < 0 {
		fail("kv_version must not be negative")
	}
	if ingress && len(p.Families) == 0 {
		fail("an ingress extension type must declare its event families")
	}
	if p.Webhooks && !ingress {
		fail("webhooks require an ingress extension type")
	}
	switch {
	case p.WebhookMaxBytes < 0:
		fail("webhook_max_bytes must not be negative")
	case p.WebhookMaxBytes > MaxWebhookBodyBytes:
		fail("webhook_max_bytes %d is over the host's bound of %d bytes", p.WebhookMaxBytes, int64(MaxWebhookBodyBytes))
	case p.WebhookMaxBytes > 0 && !p.Webhooks:
		fail("webhook_max_bytes requires webhooks")
	}
	if p.Addresses && !p.Webhooks {
		fail("addresses requires webhooks")
	}
	for _, r := range p.Routes {
		ident("route handler", r.Handler)
		fieldDecls("route handler", r.Handler, r.Fields, false)
	}
	for _, k := range p.WorkKinds {
		dotted("work kind", k.Kind)
	}
	if len(p.WorkKinds) > 0 && len(p.Routes) == 0 {
		fail("work kinds are created by routes; declare a route handler")
	}
	for _, r := range p.Recurrences {
		dotted("recurrence", r)
	}
	for i, k := range p.Targets {
		if !targetKind.MatchString(k) || slices.Contains(p.Targets[:i], k) {
			fail("target kind %q must be lower-case letters, digits, - or _, and declared once", k)
		}
	}
	for _, o := range p.Operations {
		dotted("operation", o.Name)
		if len(o.Guidance) > extension.MaxGuidance {
			fail("operation %q: guidance is longer than %d bytes", o.Name, extension.MaxGuidance)
		}
		if err := extension.ValidateOperationDoc(o.Summary, o.Input); err != nil {
			fail("operation %q: %s", o.Name, strings.TrimPrefix(err.Error(), extension.ErrInvalid.Error()+": "))
		}
		if err := extension.ValidateWants(o.Wants); err != nil {
			fail("operation %q: %s", o.Name, strings.TrimPrefix(err.Error(), extension.ErrInvalid.Error()+": "))
		}
		if o.Serves != "" {
			if !capabilityName.MatchString(o.Serves) {
				fail("operation %q: serves %q is not a capability name", o.Name, o.Serves)
			}
			if o.Kind != OperationHandler {
				fail("operation %q: only a handler serves a capability", o.Name)
			}
		} else if o.ReadOnly {
			fail("operation %q: only an operation that serves a capability is read_only", o.Name)
		}
		if len(o.SecretOutput) > 0 && o.Kind != OperationHandler && o.Kind != OperationWait {
			fail("operation %q: only a handler or a wait has a secret output", o.Name)
		}
		if err := extension.CheckSecretOutput(o.SecretOutput); err != nil {
			fail("operation %q: %s", o.Name, strings.TrimPrefix(err.Error(), extension.ErrInvalid.Error()+": "))
		}
		if err := extension.CheckAnswers(o.Answers); err != nil {
			fail("operation %q: %s", o.Name, strings.TrimPrefix(err.Error(), extension.ErrInvalid.Error()+": "))
		}
		if len(o.Input) > 0 {
			var schema map[string]any
			if json.Unmarshal(o.Input, &schema) != nil {
				fail("operation %q: input must be a JSON Schema object", o.Name)
			}
		}
		switch o.Kind {
		case OperationHandler, OperationWait:
			if o.Commit {
				fail("operation %q: only emit operations commit records", o.Name)
			}
		case OperationEmit:
			if len(p.Families) == 0 {
				fail("emit operation %q needs a declared family", o.Name)
			}
		default:
			fail("operation %q kind %q must be handler, wait or emit", o.Name, o.Kind)
		}
	}
	for i, t := range p.Toolsets {
		if err := extension.CheckToolset(m.Name, extension.Toolset{Name: t.Name, Operations: t.Operations}); err != nil {
			fail("%s", err)
		}
		if slices.ContainsFunc(p.Toolsets[:i], func(o ToolsetDecl) bool { return o.Name == t.Name }) {
			fail("toolset %q is declared twice", t.Name)
		}
		for _, op := range t.Operations {
			if !extension.BuiltinOperation(op.Name) && !slices.ContainsFunc(p.Operations, func(o OperationDecl) bool { return o.Name == op.Name }) {
				fail("toolset %q grants %q, which the manifest doesn't declare", t.Name, op.Name)
			}
		}
	}
	if p.Access != nil {
		if len(p.Operations) == 0 {
			fail("access needs operations, which are what hold a binding to it")
		}
		fieldDecls("access", m.Name, p.Access.Fields, false)
	}
	if p.EntryGated && (len(p.Operations) == 0 || len(p.Extensions) == 0) {
		fail("entry_gated needs operations and an extension type")
	}
	if p.DependencyFilter && !hasKind(p.Operations, OperationWait) {
		fail("dependency_filter needs a wait operation")
	}
	for _, x := range p.Executors {
		ident("executor", x.Name)
		switch x.Capabilities.Toolbelt {
		case extension.ToolbeltNone, extension.ToolbeltCLI, extension.ToolbeltMCP, extension.ToolbeltSDK:
		default:
			fail("executor %q toolbelt %q must be none, cli, mcp or sdk", x.Name, x.Capabilities.Toolbelt)
		}
		if c := x.Capabilities; c.OnDemand && (!c.Resume || !c.Workspace || c.Toolbelt == extension.ToolbeltNone) {
			fail("executor %q on_demand needs resume, workspace and a toolbelt", x.Name)
		}
		if x.Pool != "" && x.Pool != PoolJobs {
			fail("executor %q pool %q must be empty (agent turns) or jobs", x.Name, x.Pool)
		}
		if len(x.LaunchNames) > 0 && !x.Controls.InteractiveLaunch {
			fail("executor %q launch_names need the interactive_launch control", x.Name)
		}
		if len(x.SessionPaths) > 0 && !x.Capabilities.Container {
			fail("executor %q session_paths need the container capability", x.Name)
		}
		for i, p := range x.SessionPaths {
			if !extension.ValidSessionPath(p) || slices.Contains(x.SessionPaths[:i], p) {
				fail("executor %q session path %q must be a distinct relative path beneath the home", x.Name, p)
			}
		}
		for i, n := range x.LaunchNames {
			// A launch name is what an operator types, not a namespaced
			// registration: any identifier, resolved after the
			// executors' own names and refused where two packages claim it.
			if !identPattern.MatchString(n) {
				fail("executor %q launch name %q is not a name", x.Name, n)
			}
			if slices.Contains(x.LaunchNames[:i], n) || slices.ContainsFunc(p.Executors, func(o ExecutorDecl) bool { return o.Name == n }) {
				fail("executor %q launch name %q repeats an executor name or launch name", x.Name, n)
			}
		}
		fieldDecls("executor", x.Name, x.Fields, false)
	}
	for _, r := range p.Resources {
		ident("resource provider", r.Type)
		if len(r.Modes) == 0 && len(r.Accesses) == 0 {
			fail("resource provider %q must list its modes, or the accesses to what it makes", r.Type)
		}
		if len(r.Accesses) > 0 {
			if err := extension.CheckAccesses(r.Accesses); err != nil {
				fail("resource provider %q: %v", r.Type, err)
			}
		}
		modes := map[string]bool{}
		for _, mode := range r.Modes {
			if mode != extension.ResourceShared && mode != extension.ResourceWork && mode != extension.ResourceFresh || modes[mode] {
				fail("resource provider %q mode %q must be a distinct shared, work or fresh", r.Type, mode)
			}
			modes[mode] = true
		}
		settings("resource provider", r.Type, r.Settings)
		fieldDecls("resource provider", r.Type, r.Fields, false)
		for _, err := range settingDisagreements(r.Fields, r.Settings) {
			fail("resource provider %q %v", r.Type, err)
		}
	}
	sandboxes := map[string]bool{}
	for _, x := range p.Sandboxes {
		ident("sandbox provider", x.Type)
		if sandboxes[x.Type] {
			fail("sandbox provider %q is declared twice", x.Type)
		}
		sandboxes[x.Type] = true
	}
	containers := map[string]bool{}
	for _, x := range p.Containers {
		ident("container provider", x.Type)
		if containers[x.Type] {
			fail("container provider %q is declared twice", x.Type)
		}
		containers[x.Type] = true
		if x.DeliverForward && !x.Forward {
			fail("container provider %q delivers a forward but isn't declared with forward", x.Type)
		}
		if x.Store && !x.Place {
			fail("container provider %q keeps a store but isn't declared with place", x.Type)
		}
	}
	tunnels := map[string]bool{}
	for _, x := range p.Tunnels {
		ident("tunnel provider", x.Type)
		fieldDecls("tunnel provider", x.Type, x.Fields, false)
		if tunnels[x.Type] {
			fail("tunnel provider %q is declared twice", x.Type)
		}
		tunnels[x.Type] = true
	}
	destinations := map[string]bool{}
	for _, x := range p.BackupDestinations {
		ident("backup destination", x.Type)
		fieldDecls("backup destination", x.Type, x.Fields, false)
		if destinations[x.Type] {
			fail("backup destination %q is declared twice", x.Type)
		}
		destinations[x.Type] = true
	}
	verifiers := map[string]bool{}
	for _, x := range p.Verifiers {
		ident("credential verifier", x.Type)
		fieldDecls("credential verifier", x.Type, x.Fields, false)
		if verifiers[x.Type] {
			fail("credential verifier %q is declared twice", x.Type)
		}
		verifiers[x.Type] = true
	}
	for _, x := range p.SecretSchemes {
		ident("secret scheme", x.Scheme)
		if slices.Contains(BuiltinSecretSchemes, x.Scheme) {
			fail("secret scheme %q is one the host resolves itself", x.Scheme)
		}
		if len([]rune(x.Summary)) > MaxTitle*2 || strings.ContainsAny(x.Summary, "\r\n") {
			fail("secret scheme %q summary must be one line of at most %d characters", x.Scheme, MaxTitle*2)
		}
	}
	for _, t := range p.Tasks {
		ident("task", t.Name)
		if t.IntervalSeconds < 1 {
			fail("task %q interval must be at least one second", t.Name)
		}
	}
	for _, c := range p.Checks {
		ident("check", c.Name)
	}
	if p.Setup != nil {
		ident("setup type", p.Setup.Type)
		if p.Setup.Summary == "" {
			fail("setup %q needs a summary", p.Setup.Type)
		}
		for _, f := range p.Setup.Flags {
			unique("setup flag", f.Name)
			if !setupFlagName.MatchString(f.Name) {
				fail("setup flag %q must be lowercase letters, digits and dashes, without its leading dashes", f.Name)
			}
			// The help prints both to the operator's terminal.
			if f.Summary == "" || strings.ContainsFunc(f.Value+f.Summary, unicode.IsControl) {
				fail("setup flag %q needs a summary, and it and the value must each be one line", f.Name)
			}
		}
	}
	if len(p.Pages) > extension.MaxPages {
		fail("more than %d pages", extension.MaxPages)
	}
	declared := func(kind, v string) bool { return seen[kind+"\x00"+v] }
	for _, pg := range p.Pages {
		ident("page", pg.ID)
		if err := pg.Page().Validate(); err != nil {
			fail("page %q: %v", pg.ID, err)
		}
		if !declared("extension type", pg.Entry) || !declared("work kind", pg.WorkKind) || pg.Route != "" && !declared("route handler", pg.Route) {
			fail("page %q must name a declared extension type, work kind and route handler", pg.ID)
		}
		if !p.Actions {
			fail("page %q needs actions", pg.ID)
		}
	}
	if p.SecretActions && !p.Actions {
		fail("secret_actions needs actions")
	}
	if p.CandidateEdits && !p.ConfigCandidate {
		fail("candidate_edits needs config_candidate")
	}
	if p.EntryNamed && len(p.Extensions) == 0 {
		fail("entry_named needs an extension type")
	}
	if p.ConfigCandidate && len(p.WorkKinds) == 0 {
		fail("config_candidate needs a work kind")
	}
	if p.Playbooks != "" && (filepath.IsAbs(p.Playbooks) || strings.HasPrefix(filepath.Clean(p.Playbooks), "..")) {
		fail("playbooks %q must stay inside the extension directory", p.Playbooks)
	}
	probes := map[string]bool{}
	for _, pr := range p.Probes {
		if !probeName.MatchString(pr.Name) || probes[pr.Name] {
			fail("probe %q must be a unique lower-case name of letters, digits and dashes", pr.Name)
		}
		probes[pr.Name] = true
	}
	signIns := map[string]bool{}
	for _, d := range p.SignIns {
		if !probeName.MatchString(d.Name) || signIns[d.Name] {
			fail("sign-in %q must be a unique lower-case name of letters, digits and dashes", d.Name)
		}
		signIns[d.Name] = true
		args := map[string]bool{}
		for _, a := range d.Args {
			if a.Name == "" || args[a.Name] || a.Connection {
				fail("sign-in %q must name each argument once, and takes no connection", d.Name)
			}
			args[a.Name] = true
		}
	}
	connections := map[string]bool{}
	for _, c := range p.Connections {
		connections[c.Type] = true
	}
	for _, s := range p.ExternalStores {
		if !connections[s.Connection] {
			fail("external store %q must name a declared connection type", s.Connection)
		}
		if s.Description == "" {
			fail("external store %q needs a description", s.Connection)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w: %w", ErrManifest, errors.Join(errs...))
	}
	return nil
}

func hasKind(ops []OperationDecl, kind string) bool {
	for _, o := range ops {
		if o.Kind == kind {
			return true
		}
	}
	return false
}

// Namespace reports whether ns is a KV namespace the named extension owns:
// the name itself or name + "." + suffix (the extension.Record rule).
func Namespace(name, ns string) bool {
	return ns == name || strings.HasPrefix(ns, name+".") && len(ns) > len(name)+1
}

// SourceNamespace reports whether a source namespace belongs to the named
// extension: the name itself or name + "/" + suffix (the EmitPlan rule).
func SourceNamespace(name, ns string) bool {
	return ns == name || strings.HasPrefix(ns, name+"/") && len(ns) > len(name)+1
}

// Enabled reports the catalogue methods a manifest enables, sorted: the
// lifecycle and always-available methods plus those of each declared
// surface, less those whose permission it does not declare. The host serves
// and calls nothing else for this extension.
func (m Manifest) Enabled() []string {
	p := m.Provides
	on := map[string]bool{"": true}
	set := func(key string, v bool) {
		if v {
			on[key] = true
		}
	}
	ingress := false
	for _, x := range p.Extensions {
		ingress = ingress || x.Ingress
	}
	set("extensions.ingress", ingress)
	set("extensions.sandbox", slices.ContainsFunc(p.Extensions, func(x ExtensionDecl) bool { return x.Sandbox != "" }))
	set("extensions.choices", slices.ContainsFunc(p.Extensions, func(x ExtensionDecl) bool { return len(x.Choices) > 0 }))
	set("webhooks", p.Webhooks)
	set("addresses", p.Addresses)
	set("families", len(p.Families) > 0)
	set("routes", len(p.Routes) > 0)
	for _, r := range p.Routes {
		set("routes.samples", r.Samples)
	}
	set("work_kinds", len(p.WorkKinds) > 0)
	set("recurrences", len(p.Recurrences) > 0)
	entryOps := slices.ContainsFunc(p.Extensions, func(x ExtensionDecl) bool { return x.Operations })
	set("operations", len(p.Operations) > 0 || entryOps)
	// An entry's config may declare a wait (extension.EntryKindWait),
	// which the manifest can't show.
	set("operations.wait", entryOps)
	for _, o := range p.Operations {
		set("operations.wait", o.Kind == OperationWait)
		set("operations.emit", o.Kind == OperationEmit)
		set("operations.commit", o.Commit)
	}
	set("dependency_filter", p.DependencyFilter)
	set("operation_gate", p.OperationGate)
	set("start_gate", p.StartGate)
	set("executors", len(p.Executors) > 0)
	for _, x := range p.Executors {
		set("executors.resume", x.Capabilities.Resume)
		set("executors.interrupt", x.Capabilities.Interrupt)
		set("executors.inject", x.Capabilities.Inject)
		set("executors.workspace", x.Capabilities.Workspace)
		set("executors.sandbox", x.Capabilities.Sandbox)
		set("executors.container", x.Capabilities.Container)
		set("executors.stop", x.Controls.Stop)
		set("executors.forget", x.Controls.Forget)
		set("executors.sweep", x.Controls.Sweep)
		set("executors.attach", x.Controls.Attach)
		set("executors.container_attach", x.Controls.ContainerAttach)
		set("executors.live", x.Controls.Live)
		set("executors.continuity", x.Controls.Continuity)
		set("executors.taken_in", x.Controls.TakenIn)
		set("executors.account", x.Controls.Account)
		set("executors.interactive_launch", x.Controls.InteractiveLaunch)
	}
	set("resources", len(p.Resources) > 0)
	for _, r := range p.Resources {
		set("resources.sweep", r.Sweep)
		set("resources.unsaved", r.Unsaved)
		set("resources.refresh", r.Refresh)
		set("resources.read", r.Read)
		set("resources.accesses", len(r.Accesses) > 0)
		set("resources.sites", r.Sites)
	}
	set("sandboxes", len(p.Sandboxes) > 0)
	set("containers", len(p.Containers) > 0)
	for _, c := range p.Containers {
		set("containers.forward", c.Forward)
		set("containers.place", c.Place)
		set("containers.store", c.Store)
		set("containers.collect", c.Collect)
		set("containers.reattach", c.Reattach)
		set("containers.deliver_forward", c.DeliverForward)
	}
	set("tunnels", len(p.Tunnels) > 0)
	set("backup_destinations", len(p.BackupDestinations) > 0)
	for _, x := range p.BackupDestinations {
		set("backup_destinations.prune", x.Prune)
	}
	set("verifiers", len(p.Verifiers) > 0)
	set("secret_schemes", len(p.SecretSchemes) > 0)
	for _, x := range p.SecretSchemes {
		set("secret_schemes.store", x.Writable)
	}
	set("tasks", len(p.Tasks) > 0)
	set("exporters", p.Exporters)
	set("checks", len(p.Checks) > 0)
	set("setup", p.Setup != nil)
	set("annotate", p.Annotate)
	set("run_environment", p.RunEnvironment)
	set("actions", p.Actions)
	set("panels", p.Panels)
	set("config_candidate", p.ConfigCandidate)
	set("render", p.Render)
	set("describe_events", p.DescribeEvents)
	set("targets", len(p.Targets) > 0)
	set("segment_end", p.SegmentEnd)
	set("work_erased", p.WorkErased)
	set("probes", len(p.Probes) > 0)
	set("sign_ins", len(p.SignIns) > 0)
	var out []string
	for _, method := range Methods {
		if on[method.Provides] && (method.Permission == "" || m.Allows(method.Permission)) {
			out = append(out, method.Name)
		}
	}
	sort.Strings(out)
	return out
}
