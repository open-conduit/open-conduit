package protocol

import (
	"encoding/json"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/observability"
)

// Params and results of the surfaces 07-03 adapted: validation, webhooks,
// resource providers, telemetry export, annotations and setup. Like the rest
// of version 1 they are snake_case and convert losslessly to the public Go
// contracts.

// ConnectionEntry is the connection a ConfigEntry names, of one of the
// extension's declared connection types. Secrets lists the connection's
// secret names (keys of its secret_refs); never reference text or values.
type ConnectionEntry struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Config  json.RawMessage `json:"config,omitempty"`
	Secrets []string        `json:"secrets,omitempty"`
}

// Validation.

// Validation kinds name the config.Registry validator a validate call
// stands in for.
const (
	ValidateConnection = "connection"
	ValidateExtension  = "extension"
	ValidateRoute      = "route"
	ValidateExecutor   = "executor"
	ValidateResource   = "resource"
	// ValidateBinding checks the binding a route binds, for a route
	// handler declared with binding (extension.RouteBinding). Type is the
	// handler, Binding the binding; Config is empty. Its refusal's message
	// is the reason the operator reads in the binding_refused diagnostic,
	// so it names the rule and never echoes config values.
	ValidateBinding = "binding"
	// ValidateResourceMode asks a provider declared with mode_default which
	// mode a resource config names as its default. Type is the resource
	// type, Config the resource config; the answer is a ValidateResult whose
	// Mode is the mode the config itself writes, "" for none.
	ValidateResourceMode = "resource_mode"
	// ValidateResourceSandbox asks a provider declared with sandbox whether
	// a binding that runs its executor in a sandbox may use a resource
	// config. Type is the resource type, Config the resource config and
	// Mode the mode the executor requests ("" for the config's default).
	// Its refusal's message is the reason the operator reads in the
	// sandbox_workspace diagnostic, so it names the rule and never echoes
	// config values.
	ValidateResourceSandbox = "resource_sandbox"
	// ValidateExecutorMode asks an executor declared with resource_mode
	// which resource mode a binding config makes it request. Type is the
	// executor, Config the binding's executor config; the answer is a
	// ValidateResult whose Mode is the requested mode, "" for the resource
	// config's default.
	ValidateExecutorMode = "executor_mode"
	// ValidateExecutorPlaybook asks an executor declared with playbook
	// which playbook a binding config starts its turns on. Type is the
	// executor, Config the binding's executor config; the answer is a
	// ValidateResult whose Playbook is the playbook's name, "" for none.
	ValidateExecutorPlaybook = "executor_playbook"
	// ValidateExecutorProbe asks an executor declared with version_probe
	// for the command that shows it is installed where a binding config
	// runs it (extension.VersionProber). Type is the executor, Config the
	// binding's executor config; the answer is a ValidateResult whose
	// Probe is the command, nil for none.
	ValidateExecutorProbe = "executor_probe"
	// ValidateExecutorNeeds asks an executor declared with launch_needs
	// what every confined launch of a binding config needs
	// (extension.LaunchNeeder). Type is the executor, Config the binding's
	// executor config and PassEnv the names in the binding's pass_env; the
	// answer is a ValidateResult whose Needs are the needs, nil for none.
	ValidateExecutorNeeds = "executor_needs"
	// ValidateExecutorFolder adapts a binding from an included folder's
	// config, for an executor declared with folder_config. Type is the
	// executor, Config the binding's executor config, Folder the included
	// folder and Resource whether the binding has a resource; the answer
	// is a ValidateResult whose Config is the adapted config the host
	// validates and stores. A refusal rejects the binding config.
	ValidateExecutorFolder = "executor_folder"
	// ValidateResourceSite asks a provider declared with sites whether a
	// resource config can only be made at the site a launch is placed at
	// (extension.ResourceSiteUser.NeedsSite). Type is the resource type,
	// Config the resource config; the answer is a ValidateResult whose
	// Site says it can.
	ValidateResourceSite = "resource_site"
	// ValidateSandbox checks a binding's sandbox config for a provider
	// declared in sandboxes. Type is the provider, Config its config.
	ValidateSandbox = "sandbox"
	// ValidateContainer checks a binding's container config for a provider
	// declared in containers. Type is the provider, Config the whole
	// container config (extension.ContainerConfig, provider settings
	// included).
	ValidateContainer = "container"
	// ValidateTunnel checks the webhook tunnel's config
	// (settings.webhooks.tunnel.config) for a type declared in tunnels.
	// Type is the tunnel type, Config its config as the operator wrote it,
	// which the host passes to tunnel.run unchanged.
	ValidateTunnel = "tunnel"
	// ValidateBackupDestination checks one
	// settings.backup.destinations[].config for a type declared in
	// backup_destinations.
	ValidateBackupDestination = "backup_destination"
	// ValidateVerifier checks a trusted issuer's config for a credential
	// verifier type declared in verifiers. Type is the verifier type,
	// Config the issuer's config as the admin gave it, which the host
	// passes to credential.verify unchanged.
	ValidateVerifier = "verifier"
	// ValidateSources asks an ingress type declared with sources
	// (ExtensionDecl.Sources) which sources configure would declare for an
	// entry. Type is the entry type and Entry the entry as configure would
	// send it; the answer is a ValidateResult whose Sources are the ones
	// ConfigureResult.Sources would hold for it. The entry may belong to a
	// config nobody has applied, so answering must start, store, reach and
	// change nothing.
	ValidateSources = "sources"
	// ValidateAccess checks a binding's access config for an extension that
	// declares access (Provides.Access). Type is the extension's name.
	ValidateAccess = "access"
	// ValidateSecretStore checks the operator's config for a secret scheme's
	// store (settings.secret_store.config), for a scheme declared with
	// store_config. Type is the scheme.
	ValidateSecretStore = "secret_store"
)

// ValidateParams asks the extension to check one opaque config object of
// one of its declared types. The answer is an empty object, or a refusal
// with CodeInvalid whose message the host never echoes into diagnostics. A
// refusal only by rules the extension added later is an answer with
// ValidateResult.LaterRefusals instead, so that a config applied before them
// still loads.
type ValidateParams struct {
	Kind        string          `json:"kind"`
	Type        string          `json:"type"`
	Config      json.RawMessage `json:"config,omitempty"`
	SecretNames []string        `json:"secret_names,omitempty"`
	// Binding is the binding a route binds, for kind binding only.
	Binding *RouteBinding `json:"binding,omitempty"`
	// Mode is the resource mode the binding's executor requests, for kind
	// resource_sandbox only ("" for the resource config's default).
	Mode string `json:"mode,omitempty"`
	// Folder is, for kind executor_folder only, the included folder a binding
	// comes from, and Resource, for that kind and executor, whether it has a
	// resource.
	Folder   string `json:"folder,omitempty"`
	Resource bool   `json:"resource,omitempty"`
	// Entry is, for kind sources only, the entry as configure would send it.
	Entry *ConfigEntry `json:"entry,omitempty"`
	// Warnings, for kind sandbox only, asks what should change in a valid
	// policy as well (ValidateResult.Warnings). The answer can depend on the
	// machine and take reading its disk, so without it a provider looks at the
	// policy alone: a daemon validates every policy when it loads its config,
	// and must not refuse one because a warning failed or was slow.
	Warnings bool `json:"warnings,omitempty"`
	// Needs, for kind sandbox only, asks which of them a valid policy could
	// never satisfy as well (ValidateResult.Shortfall). They are what the
	// binding's executor says its every launch needs.
	Needs *SandboxNeeds `json:"needs,omitempty"`
	// PassEnv, for kind executor_needs only, are the names in the binding's
	// pass_env. A need that the value of one could change isn't one of every
	// launch (extension.PassedEnvLaunchNeeder).
	PassEnv []string `json:"pass_env,omitempty"`
}

// ValidateResult is the answer to validate: empty for a check, the mode
// for kinds resource_mode and executor_mode, the playbook for kind
// executor_playbook, the probe for kind executor_probe, the needs for kind
// executor_needs, the adapted config for kind executor_folder, and for
// kind executor, and for kind sandbox when they are asked for
// (ValidateParams.Warnings), the
// warnings config check shows about a valid config (extension.ConfigWarner),
// which never echo config values.
// For kinds extension and route, Describe optionally says what a valid
// object sets up, for the operator's view of the config
// (inproc.ConfigType.Describe): a schedule entry's jobs and when they run,
// or which jobs a route takes. The host keeps the lines of the config it
// validated, so its view needs no call; without them it reads the entry
// type's declared describe. They must not reveal secrets.
//
// For kind route, WorkKinds are the kinds of child Work a valid route
// config binds, each with what it is for, when the handler binds child
// Work (as the bundled work handler does): a binding may be granted a kind
// (its work_kinds) only when an enabled route of its scope binds it, and an
// asking agent is shown the description. The host keeps them with the
// describe lines.
//
// For kind extension, Bindings are the names of the bindings a valid
// entry's config refers to (a human gate's bindings). config check refuses
// an entry, in each scope it applies to, that names a binding the scope
// has no enabled binding of. The host keeps them with the describe lines.
//
// For kind extension, References are the toolbelt operations and the kinds
// of Work a valid entry's config names and other extensions register (a
// human gate's operations and kinds), each with where the config names it.
// config check refuses an exact operation nothing registers, and warns about
// a prefix or a kind that matches nothing. The host keeps them with the
// describe lines.
//
// For kind extension and an entry type that declares operations
// (ExtensionDecl.Operations), Operations are the toolbelt operations a
// valid entry's config declares (extension.EntryOperationDecl), each named
// within the entry: the host registers each as
// <extension>.<entry>.<name> in the scopes the entry is in effect in, and
// config check resolves grants against them. They are read from the config
// alone, so the answer must not depend on anything the package would have
// to start or reach; the package checks them against what it fronts when it
// serves a call (OperationParams.Entry). One of kind
// extension.EntryKindWait is a translated wait, planned through
// operation.wait rather than served through operation.call. The host keeps
// them with the describe lines.
type ValidateResult struct {
	Mode     string `json:"mode,omitempty"`
	Playbook string `json:"playbook,omitempty"`
	Probe    *Probe `json:"probe,omitempty"`
	// Needs answers ValidateExecutorNeeds.
	Needs     *SandboxNeeds   `json:"needs,omitempty"`
	Config    json.RawMessage `json:"config,omitempty"`
	Warnings  []string        `json:"warnings,omitempty"`
	Describe  []DescribeLine  `json:"describe,omitempty"`
	WorkKinds []WorkKind      `json:"work_kinds,omitempty"`
	Bindings  []string        `json:"bindings,omitempty"`
	// References are the operations and Work kinds a valid entry names.
	References []extension.ConfigReference `json:"references,omitempty"`
	// Operations are the entry operations a valid entry declares.
	Operations []extension.EntryOperationDecl `json:"operations,omitempty"`
	// Shortfall answers kind sandbox when it is asked with Needs
	// (extension.SandboxShortfaller).
	Shortfall []string `json:"shortfall,omitempty"`
	// Site answers ValidateResourceSite.
	Site bool `json:"site,omitempty"`
	// Sources answers ValidateSources.
	Sources []Source `json:"sources,omitempty"`
	// LaterRefusals are what refuses the object by rules the extension added
	// after accepting configs that break them, when nothing else does
	// (extension.ConfigDiagnostic.Later). The host refuses a config being
	// applied for them and loads one that was applied before, for which it
	// needs the rest of the answer. A host that doesn't know them accepts the
	// object, as it did before the rules.
	LaterRefusals []ConfigDiagnostic `json:"later_refusals,omitempty"`
}

// DescribeLine is one thing a config object sets up: a named element of
// an entry (Name and Detail), or a route's one line (Detail alone).
type DescribeLine struct {
	Name   string `json:"name,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// RouteBinding is the binding a route binds, as its handler's binding
// check sees it (extension.RouteBinding): its executor and what the
// executor declares, the toolbelt operations it grants, its executor config
// and its grants. A host older than capabilities sends none, which reads as
// an executor that declares nothing.
type RouteBinding struct {
	Executor     string          `json:"executor"`
	Capabilities *Capabilities   `json:"capabilities,omitempty"`
	Operations   []string        `json:"operations,omitempty"`
	Config       json.RawMessage `json:"config,omitempty"`
	Grants       []BindingGrant  `json:"grants,omitempty"`
}

// BindingGrant is one grant the binding offers (domain.BindingGrant).
type BindingGrant struct {
	Name       string          `json:"name"`
	Label      string          `json:"label,omitempty"`
	Operations []string        `json:"operations,omitempty"`
	Config     json.RawMessage `json:"config,omitempty"`
}

// Contract is the binding as extension code sees it.
func (b RouteBinding) Contract() extension.RouteBinding {
	out := extension.RouteBinding{Executor: b.Executor, Operations: b.Operations, Config: b.Config}
	if b.Capabilities != nil {
		out.Capabilities = b.Capabilities.Domain()
	}
	for _, g := range b.Grants {
		out.Grants = append(out.Grants, domain.BindingGrant{Name: g.Name, Label: g.Label, Operations: g.Operations, Config: g.Config})
	}
	return out
}

// WireBinding is a binding as the validate call carries it.
func WireBinding(b extension.RouteBinding) *RouteBinding {
	out := &RouteBinding{Executor: b.Executor, Operations: b.Operations, Config: b.Config}
	if b.Capabilities != (domain.Capabilities{}) {
		c := FromCapabilities(b.Capabilities)
		out.Capabilities = &c
	}
	for _, g := range b.Grants {
		out.Grants = append(out.Grants, BindingGrant{Name: g.Name, Label: g.Label, Operations: g.Operations, Config: g.Config})
	}
	return out
}

// Webhooks.

// WebhookHandleParams carries one HTTP request the host received on a path
// the extension registered at configure. The extension verifies it and
// pushes through ingress.deliver before answering, so a 2xx means durable
// acceptance.
//
// ReceivedAt and ForwardID are the host's receipt (extension.WebhookReceipt):
// when the delivery was first received, by the listener or by the forwarder
// the operator configured in front of it, and that forwarder's delivery ID
// ("" without one). The host passes a forwarder's claims only once its MAC
// verified, and never its headers.
type WebhookHandleParams struct {
	Path       string              `json:"path"`
	Method     string              `json:"method"`
	Query      string              `json:"query,omitempty"`
	Header     map[string][]string `json:"header,omitempty"`
	Body       []byte              `json:"body,omitempty"`
	ReceivedAt time.Time           `json:"received_at"`
	ForwardID  string              `json:"forward_id,omitempty"`
}
type WebhookHandleResult struct {
	Status int                 `json:"status"`
	Header map[string][]string `json:"header,omitempty"`
	Body   []byte              `json:"body,omitempty"`
}

// AddressListResult is where outside services send what the extension's
// entries take (address.list; extension.AddressProvider).
type AddressListResult struct {
	Addresses []DeliveryAddress `json:"addresses,omitempty"`
}

// DeliveryAddress is extension.DeliveryAddress. Senders is absent when the
// extension can't tell who is connected, and empty when nobody is.
type DeliveryAddress struct {
	Source  string           `json:"source"`
	Name    string           `json:"name,omitempty"`
	Path    string           `json:"path,omitempty"`
	Secret  bool             `json:"secret,omitempty"`
	Senders *[]AddressSender `json:"senders,omitempty"`
}

// AddressSender is extension.AddressSender.
type AddressSender struct {
	ID    string     `json:"id"`
	Since *time.Time `json:"since,omitempty"`
}

// FromAddresses carries as. A secret address goes without its path whatever
// the extension put there: only address.reveal answers with it.
func FromAddresses(as []extension.DeliveryAddress) []DeliveryAddress {
	var out []DeliveryAddress
	for _, a := range as {
		w := DeliveryAddress{Source: a.Source, Name: a.Name, Path: a.Path, Secret: a.Secret}
		if a.Secret {
			w.Path = ""
		}
		if a.Senders != nil {
			senders := make([]AddressSender, 0, len(a.Senders))
			for _, s := range a.Senders {
				x := AddressSender{ID: s.ID}
				if !s.Since.IsZero() {
					since := s.Since.UTC()
					x.Since = &since
				}
				senders = append(senders, x)
			}
			w.Senders = &senders
		}
		out = append(out, w)
	}
	return out
}

// Extension is a in the public contract. A secret address loses any path a
// package not built on an SDK sent with it, so no listing carries one.
func (a DeliveryAddress) Extension() extension.DeliveryAddress {
	out := extension.DeliveryAddress{Source: a.Source, Name: a.Name, Path: a.Path, Secret: a.Secret}
	if a.Secret {
		out.Path = ""
	}
	if a.Senders != nil {
		out.Senders = make([]extension.AddressSender, 0, len(*a.Senders))
		for _, s := range *a.Senders {
			x := extension.AddressSender{ID: s.ID}
			if s.Since != nil {
				x.Since = *s.Since
			}
			out.Senders = append(out.Senders, x)
		}
	}
	return out
}

// AddressRevealParams ask for the path of an address address.list marked
// secret, for an admin who asked to see it.
type AddressRevealParams struct {
	Source string `json:"source"`
	Name   string `json:"name,omitempty"`
}

// AddressRevealResult is that path, which is a secret.
type AddressRevealResult struct {
	Path string `json:"path"`
}

// ChoiceListParams ask what a field of one entry's config can name
// (choice.list; extension.ChoiceQuery). The host asks only about an entry of
// the applied config, and a field its type declares (ExtensionDecl.Choices).
type ChoiceListParams struct {
	ScopeID string `json:"scope_id"`
	Type    string `json:"type"`
	Entry   string `json:"entry"`
	Field   string `json:"field"`
}

// Extension is p in the public contract.
func (p ChoiceListParams) Extension() extension.ChoiceQuery {
	return extension.ChoiceQuery{Scope: domain.ID(p.ScopeID), Type: p.Type, Entry: p.Entry, Field: p.Field}
}

// ChoiceListResult is what it can name now (extension.ChoiceList).
type ChoiceListResult struct {
	Choices   []Choice `json:"choices,omitempty"`
	Truncated bool     `json:"truncated,omitempty"`
}

// Choice is extension.Choice.
type Choice struct {
	Value   string `json:"value"`
	Name    string `json:"name,omitempty"`
	Private bool   `json:"private,omitempty"`
}

// FromChoices carries l.
func FromChoices(l extension.ChoiceList) ChoiceListResult {
	out := ChoiceListResult{Truncated: l.Truncated}
	for _, c := range l.Items {
		out.Choices = append(out.Choices, Choice(c))
	}
	return out
}

// Extension is r in the public contract.
func (r ChoiceListResult) Extension() extension.ChoiceList {
	out := extension.ChoiceList{Truncated: r.Truncated}
	for _, c := range r.Choices {
		out.Items = append(out.Items, extension.Choice(c))
	}
	return out
}

// Resource providers.

type ResourceOwner struct {
	ScopeID     string `json:"scope_id"`
	WorkID      string `json:"work_id"`
	ExecutionID string `json:"execution_id"`
}

func FromOwner(o extension.ResourceOwner) ResourceOwner {
	return ResourceOwner{ScopeID: string(o.ScopeID), WorkID: string(o.WorkID), ExecutionID: string(o.ExecutionID)}
}
func (o ResourceOwner) Extension() extension.ResourceOwner {
	return extension.ResourceOwner{ScopeID: domain.ID(o.ScopeID), WorkID: domain.ID(o.WorkID), ExecutionID: domain.ID(o.ExecutionID)}
}

type ProviderAcquireParams struct {
	Type   string        `json:"type"`
	Owner  ResourceOwner `json:"owner"`
	Config Payload       `json:"config"`
	Mode   string        `json:"mode,omitempty"`
	Params Payload       `json:"params"`
	// HostEnv is extension.ResourceAcquisition.HostEnv.
	HostEnv map[string]string `json:"host_env,omitempty"`
	// Files is extension.ResourceRequest.Files.
	Files []string `json:"files,omitempty"`
	// Call names this acquisition for provider.step and
	// provider.owner_status, while it runs. A host that takes neither gives
	// none.
	Call string `json:"call,omitempty"`
	// Site is extension.ResourceAcquisition.Site, given only to a provider
	// declared with sites: commands run there through site.run quoting
	// Call, which the host answers while this provider.acquire runs.
	Site *AcquireSite `json:"site,omitempty"`
	// Version is extension.ResourceRequest.Version, given only while the
	// Work has no resource and has been reading one version of it. A provider
	// that can't make it at that version answers CodeResourceVersion.
	Version string `json:"version,omitempty"`
	// ReadOnly is extension.ResourceAcquisition.ReadOnly.
	ReadOnly bool `json:"read_only,omitempty"`
}

// AcquireSite is the site of one acquisition, look (provider.refresh) or read: its
// ID (extension.Site.ID) and the call ID site.run quotes to run a command
// there. Store names the store it reaches (extension.SiteStorer.Store), which
// site.store_run runs a command in; empty when it has none.
type AcquireSite struct {
	ID    string `json:"id"`
	Call  string `json:"call"`
	Store string `json:"store,omitempty"`
}

// ProviderStepParams say what the provider.acquire that gave Call is doing
// now (provider.step; extension.ResourceRequest.Step).
type ProviderStepParams struct {
	Type string `json:"type"`
	Call string `json:"call"`
	Step string `json:"step"`
}

// SiteRunParams asks the host to run a command at a site for a provider
// declared with sites (site.run; extension.Site.Run). With Call, it runs
// at the site of the provider.acquire, provider.refresh or provider.read that gave the call,
// with the execution's toolbelt and run environment, and Site, when set, must
// be that site's. Without, it runs at Site, a site the host resolves for
// Type (extension.SiteResolver): one it gave the resource type in an
// acquisition, of a container provider a binding still pairs with it,
// with no toolbelt. A site the host can't
// run at is CodeSiteUnavailable, and one gone for good CodeSiteGone.
type SiteRunParams struct {
	Type    string      `json:"type"`
	Call    string      `json:"call,omitempty"`
	Site    string      `json:"site,omitempty"`
	Command SiteCommand `json:"command"`
}

// SiteStoreRunParams asks the host to run a command in the store of the site
// of the provider.acquire that gave Call, while that runs (site.store_run;
// extension.SiteStorer.StoreRun). It is answered as site.run is.
type SiteStoreRunParams struct {
	Type    string       `json:"type"`
	Call    string       `json:"call"`
	Command StoreCommand `json:"command"`
}
type ProviderLookupParams struct {
	Type  string        `json:"type"`
	Owner ResourceOwner `json:"owner"`
	Ref   string        `json:"ref"`
}

// ProviderRefreshParams ask a provider declared with refresh for the newest
// version of a resource (extension.ResourceRefresh): the one an owner's lease
// Ref holds, or one it has none of yet.
type ProviderRefreshParams struct {
	Type   string        `json:"type"`
	Owner  ResourceOwner `json:"owner"`
	Config Payload       `json:"config"`
	// HostEnv is the acquisition's (ProviderAcquireParams.HostEnv).
	HostEnv map[string]string `json:"host_env,omitempty"`
	Ref     string            `json:"ref,omitempty"`
	// Look is extension.ResourceRefresh.Look: a launch is waiting.
	Look bool `json:"look,omitempty"`
	// Site is that launch's, given as an acquisition's is
	// (ProviderAcquireParams.Site).
	Site *AcquireSite `json:"site,omitempty"`
}

// ResourceVersion is provider.refresh's answer (extension.ResourceVersion).
type ResourceVersion struct {
	Snapshot string `json:"snapshot,omitempty"`
	Latest   string `json:"latest,omitempty"`
	Next     string `json:"next,omitempty"`
}

// ProviderReadParams ask a provider declared with read for files of its
// resource at a version (extension.ResourceRead), with none made.
type ProviderReadParams struct {
	Type   string        `json:"type"`
	Owner  ResourceOwner `json:"owner"`
	Config Payload       `json:"config"`
	// HostEnv is the acquisition's (ProviderAcquireParams.HostEnv).
	HostEnv map[string]string `json:"host_env,omitempty"`
	Version string            `json:"version"`
	Files   []string          `json:"files,omitempty"`
	// Site is that of the launch that waits, given as an acquisition's is
	// (ProviderAcquireParams.Site).
	Site *AcquireSite `json:"site,omitempty"`
}

// ProviderReadResult is provider.read's answer: the contents of the files
// there are, by name.
type ProviderReadResult struct {
	Files map[string]string `json:"files,omitempty"`
}

// ProviderInstanceParams name an instance a provider declared with accesses is to
// make, say how to reach or remove (extension.InstanceRequest). ID is the
// host's, the same each time one instance is asked about. A provider answers an
// error of its own code only when nothing exists under it.
type ProviderInstanceParams struct {
	Type   string        `json:"type"`
	ID     string        `json:"id"`
	Kind   string        `json:"kind"`
	Ref    string        `json:"ref,omitempty"`
	Owner  ResourceOwner `json:"owner"`
	Config Payload       `json:"config"`
	// HostEnv is as an acquisition's (ProviderAcquireParams.HostEnv).
	HostEnv map[string]string `json:"host_env,omitempty"`
	// Access is the way to reach it, for provider.reach.
	Access string `json:"access,omitempty"`
}

// FromInstanceRequest is r on the wire, for the provider of type typ.
func FromInstanceRequest(typ string, r extension.InstanceRequest, access string) ProviderInstanceParams {
	return ProviderInstanceParams{Type: typ, ID: r.ID, Kind: r.Kind, Ref: r.Ref, Owner: FromOwner(r.Owner), Config: FromPayload(r.Config), HostEnv: r.HostEnv, Access: access}
}

// Extension is p as the extension contract has it.
func (p ProviderInstanceParams) Extension() extension.InstanceRequest {
	return extension.InstanceRequest{ID: p.ID, Kind: p.Kind, Ref: p.Ref, Owner: p.Owner.Extension(), Config: p.Config.Domain(), HostEnv: p.HostEnv}
}

// ProviderMakeResult is provider.make's answer (extension.Instance).
type ProviderMakeResult struct {
	Ref string `json:"ref,omitempty"`
}

// ProviderReachResult is provider.reach's answer (extension.InstanceReach).
type ProviderReachResult struct {
	Handle  map[string]string `json:"handle,omitempty"`
	Secrets map[string]string `json:"secrets,omitempty"`
	Note    string            `json:"note,omitempty"`
}

type ResourceLeaseReport struct {
	Ref         string    `json:"ref"`
	Mode        string    `json:"mode"`
	State       string    `json:"state"`
	Code        string    `json:"code,omitempty"`
	RetainUntil time.Time `json:"retain_until"`
}
type ResourceReport struct {
	Active    int                   `json:"active"`
	Released  int                   `json:"released"`
	Removed   int                   `json:"removed"`
	Retained  int                   `json:"retained"`
	Attention []ResourceLeaseReport `json:"attention,omitempty"`
	// Lost, Gone and Unsettled are extension.ResourceReport's.
	Lost      []ResourceLoss      `json:"lost,omitempty"`
	Gone      []string            `json:"gone,omitempty"`
	Unsettled []ResourceUnsettled `json:"unsettled,omitempty"`
	// Failed says the pass also failed for some leases. What it lost is
	// said only once, so the report crosses with the failure.
	Failed bool `json:"failed,omitempty"`
}

// ResourceUnsettled is a resource a pass couldn't look at before its site
// goes (extension.ResourceUnsettled).
type ResourceUnsettled struct {
	Owner ResourceOwner `json:"owner"`
	Ref   string        `json:"ref"`
	Site  string        `json:"site"`
	Cause string        `json:"cause"`
}

// ResourceLoss is work that went with a resource's site
// (extension.ResourceLoss).
type ResourceLoss struct {
	Owner   ResourceOwner `json:"owner"`
	Ref     string        `json:"ref"`
	Mode    string        `json:"mode"`
	Site    string        `json:"site"`
	Reason  string        `json:"reason"`
	Summary string        `json:"summary,omitempty"`
}

func FromReport(r extension.ResourceReport) ResourceReport {
	out := ResourceReport{Active: r.Active, Released: r.Released, Removed: r.Removed, Retained: r.Retained, Gone: r.Gone}
	for _, l := range r.Lost {
		out.Lost = append(out.Lost, ResourceLoss{Owner: FromOwner(l.Owner), Ref: l.Ref, Mode: l.Mode, Site: l.Site, Reason: l.Reason, Summary: l.Summary})
	}
	for _, u := range r.Unsettled {
		out.Unsettled = append(out.Unsettled, ResourceUnsettled{Owner: FromOwner(u.Owner), Ref: u.Ref, Site: u.Site, Cause: u.Cause})
	}
	for _, a := range r.Attention {
		out.Attention = append(out.Attention, ResourceLeaseReport{Ref: a.Ref, Mode: a.Mode, State: a.State, Code: a.Code, RetainUntil: a.RetainUntil})
	}
	return out
}
func (r ResourceReport) Extension() extension.ResourceReport {
	out := extension.ResourceReport{Active: r.Active, Released: r.Released, Removed: r.Removed, Retained: r.Retained, Gone: r.Gone}
	for _, l := range r.Lost {
		out.Lost = append(out.Lost, extension.ResourceLoss{Owner: l.Owner.Extension(), Ref: l.Ref, Mode: l.Mode, Site: l.Site, Reason: l.Reason, Summary: l.Summary})
	}
	for _, u := range r.Unsettled {
		out.Unsettled = append(out.Unsettled, extension.ResourceUnsettled{Owner: u.Owner.Extension(), Ref: u.Ref, Site: u.Site, Cause: u.Cause})
	}
	for _, a := range r.Attention {
		out.Attention = append(out.Attention, extension.ResourceLeaseReport{Ref: a.Ref, Mode: a.Mode, State: a.State, Code: a.Code, RetainUntil: a.RetainUntil})
	}
	return out
}

// OwnerStatusParams asks the host for a lease owner's durable status (the
// ResourceStatusFunc callback) while the call Reconcile names runs: the ID a
// provider.reconcile or provider.sweep gave, or a provider.acquire's Call.
type OwnerStatusParams struct {
	Reconcile string        `json:"reconcile"`
	Owner     ResourceOwner `json:"owner"`
}
type OwnerStatus struct {
	Known              bool `json:"known"`
	ExecutionDone      bool `json:"execution_done"`
	ExecutionSucceeded bool `json:"execution_succeeded"`
	WorkDone           bool `json:"work_done"`
	WorkSucceeded      bool `json:"work_succeeded"`
	// Mounts are the host paths live containers hold, so a sweep keeps a
	// resource beneath or holding one (extension.ResourceOwnerStatus).
	Mounts []string `json:"mounts,omitempty"`
	// SiteLeaving says the owner's container at a site is about to be
	// removed, and the site may go with it.
	SiteLeaving bool `json:"site_leaving,omitempty"`
}

func FromOwnerStatus(s extension.ResourceOwnerStatus) OwnerStatus {
	return OwnerStatus{Known: s.Known, ExecutionDone: s.ExecutionDone, ExecutionSucceeded: s.ExecutionSucceeded, WorkDone: s.WorkDone, WorkSucceeded: s.WorkSucceeded, Mounts: s.Mounts, SiteLeaving: s.SiteLeaving}
}
func (s OwnerStatus) Extension() extension.ResourceOwnerStatus {
	return extension.ResourceOwnerStatus{Known: s.Known, ExecutionDone: s.ExecutionDone, ExecutionSucceeded: s.ExecutionSucceeded, WorkDone: s.WorkDone, WorkSucceeded: s.WorkSucceeded, Mounts: s.Mounts, SiteLeaving: s.SiteLeaving}
}

// ProviderReconcileParams carries the reconcile ID the extension quotes in
// provider.owner_status while the pass runs.
type ProviderReconcileParams struct {
	Type      string `json:"type"`
	Reconcile string `json:"reconcile"`
}

// ResourceSpare is one spare resource a sweep found
// (extension.ResourceSpare).
type ResourceSpare struct {
	Ref   string `json:"ref"`
	Mode  string `json:"mode,omitempty"`
	Spare string `json:"spare"`
	Kept  string `json:"kept,omitempty"`
}

// ResourceSweepReport is what provider.sweep found and did
// (extension.ResourceSweepReport). provider.sweep's params are a
// ProviderReconcileParams: the sweep quotes its ID in provider.owner_status.
type ResourceSweepReport struct {
	Removed []ResourceSpare `json:"removed,omitempty"`
	Kept    []ResourceSpare `json:"kept,omitempty"`
}

func FromSweepReport(r extension.ResourceSweepReport) ResourceSweepReport {
	conv := func(in []extension.ResourceSpare) []ResourceSpare {
		var out []ResourceSpare
		for _, s := range in {
			out = append(out, ResourceSpare{Ref: s.Ref, Mode: s.Mode, Spare: s.Spare, Kept: s.Kept})
		}
		return out
	}
	return ResourceSweepReport{Removed: conv(r.Removed), Kept: conv(r.Kept)}
}
func (r ResourceSweepReport) Extension() extension.ResourceSweepReport {
	conv := func(in []ResourceSpare) []extension.ResourceSpare {
		var out []extension.ResourceSpare
		for _, s := range in {
			out = append(out, extension.ResourceSpare{Ref: s.Ref, Mode: s.Mode, Spare: s.Spare, Kept: s.Kept})
		}
		return out
	}
	return extension.ResourceSweepReport{Removed: conv(r.Removed), Kept: conv(r.Kept)}
}

// ResourceUnsaved is one resource holding work that exists only where it is
// (extension.ResourceUnsaved).
type ResourceUnsaved struct {
	Ref  string `json:"ref"`
	Mode string `json:"mode,omitempty"`
	Path string `json:"path,omitempty"`
	Site string `json:"site,omitempty"`
	Kept string `json:"kept"`
}

// ProviderUnsavedParams names the provider type provider.unsaved asks.
type ProviderUnsavedParams struct {
	Type string `json:"type"`
}

// ProviderUnsavedResult is provider.unsaved's answer.
type ProviderUnsavedResult struct {
	Resources []ResourceUnsaved `json:"resources,omitempty"`
}

func FromUnsaved(in []extension.ResourceUnsaved) ProviderUnsavedResult {
	var out ProviderUnsavedResult
	for _, r := range in {
		out.Resources = append(out.Resources, ResourceUnsaved{Ref: r.Ref, Mode: r.Mode, Path: r.Path, Site: r.Site, Kept: r.Kept})
	}
	return out
}

func (r ProviderUnsavedResult) Extension() []extension.ResourceUnsaved {
	var out []extension.ResourceUnsaved
	for _, x := range r.Resources {
		out = append(out, extension.ResourceUnsaved{Ref: x.Ref, Mode: x.Mode, Path: x.Path, Site: x.Site, Kept: x.Kept})
	}
	return out
}

// ExecutorSweepParams asks an executor to release the private state of the
// executions the host doesn't know (extension.StateSweeper). The extension
// quotes Sweep in executor.known while the call runs.
type ExecutorSweepParams struct {
	Executor string `json:"executor"`
	Sweep    string `json:"sweep"`
}

// ExecutorKnownParams asks the host which of Executions its coordination
// state holds while it serves executor.sweep (the ExecutionKnownFunc
// callback), at most extension.MaxKnownBatch of them.
type ExecutorKnownParams struct {
	Sweep      string   `json:"sweep"`
	Executions []string `json:"executions"`
}

// ExecutorKnown are those of the asked executions the host holds.
type ExecutorKnown struct {
	Known []string `json:"known,omitempty"`
}

// StateKept is state a sweep kept (extension.StateKept).
type StateKept struct {
	ExecutionID string `json:"execution_id,omitempty"`
	Ref         string `json:"ref,omitempty"`
	Kept        string `json:"kept"`
}

// StateSweepReport is what executor.sweep did
// (extension.StateSweepReport).
type StateSweepReport struct {
	Removed []string    `json:"removed,omitempty"`
	Kept    []StateKept `json:"kept,omitempty"`
}

func FromStateSweepReport(r extension.StateSweepReport) StateSweepReport {
	var out StateSweepReport
	for _, id := range r.Removed {
		out.Removed = append(out.Removed, string(id))
	}
	for _, k := range r.Kept {
		out.Kept = append(out.Kept, StateKept{ExecutionID: string(k.Execution), Ref: k.Ref, Kept: k.Kept})
	}
	return out
}
func (r StateSweepReport) Extension() extension.StateSweepReport {
	var out extension.StateSweepReport
	for _, id := range r.Removed {
		out.Removed = append(out.Removed, domain.ID(id))
	}
	for _, k := range r.Kept {
		out.Kept = append(out.Kept, extension.StateKept{Execution: domain.ID(k.ExecutionID), Ref: k.Ref, Kept: k.Kept})
	}
	return out
}

// Telemetry.

type Correlation struct {
	WorkID          string `json:"work_id,omitempty"`
	EventID         string `json:"event_id,omitempty"`
	ExecutionID     string `json:"execution_id,omitempty"`
	ScopeID         string `json:"scope_id,omitempty"`
	ExecutorBinding string `json:"executor_binding,omitempty"`
	TraceID         string `json:"trace_id,omitempty"`
	// TraceParent is the W3C traceparent of the request that caused the
	// record's causal chain, when one came with it.
	TraceParent string `json:"trace_parent,omitempty"`
}
type TelemetryRecord struct {
	Name        string            `json:"name"`
	At          time.Time         `json:"at"`
	Correlation Correlation       `json:"correlation"`
	From        string            `json:"from,omitempty"`
	To          string            `json:"to,omitempty"`
	Attributes  map[string]string `json:"attributes,omitempty"`
	Usage       *Usage            `json:"usage,omitempty"`
}

func FromRecords(rs []observability.Record) []TelemetryRecord {
	out := make([]TelemetryRecord, len(rs))
	for i, r := range rs {
		c := r.Correlation
		out[i] = TelemetryRecord{Name: r.Name, At: r.At, From: r.From, To: r.To, Attributes: r.Attributes, Correlation: Correlation{WorkID: string(c.WorkID), EventID: string(c.EventID), ExecutionID: string(c.ExecutionID), ScopeID: string(c.ScopeID), ExecutorBinding: c.ExecutorBinding, TraceID: c.TraceID, TraceParent: c.TraceParent}}
		if u := r.Usage; u != nil {
			out[i].Usage = &Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, CachedTokens: u.CachedTokens, Cost: u.Cost, Currency: u.Currency, Units: u.Units}
		}
	}
	return out
}
func ToRecords(rs []TelemetryRecord) []observability.Record {
	out := make([]observability.Record, len(rs))
	for i, r := range rs {
		c := r.Correlation
		out[i] = observability.Record{Name: r.Name, At: r.At, From: r.From, To: r.To, Attributes: r.Attributes, Correlation: observability.Correlation{WorkID: domain.ID(c.WorkID), EventID: domain.ID(c.EventID), ExecutionID: domain.ID(c.ExecutionID), ScopeID: domain.ID(c.ScopeID), ExecutorBinding: c.ExecutorBinding, TraceID: c.TraceID, TraceParent: c.TraceParent}}
		if u := r.Usage; u != nil {
			out[i].Usage = &observability.Measurement{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, CachedTokens: u.CachedTokens, Cost: u.Cost, Currency: u.Currency, Units: u.Units}
		}
	}
	return out
}

type TelemetryExportParams struct {
	Records []TelemetryRecord `json:"records"`
}

// TelemetryMetricsParams is one collection of the host's meter
// (telemetry.metrics), for a package with that permission.
type TelemetryMetricsParams struct {
	Metrics []observability.Metric `json:"metrics"`
}

// TelemetryTracesParams is one batch of the host's finished spans
// (telemetry.traces), for a package with that permission.
type TelemetryTracesParams struct {
	Spans []observability.Span `json:"spans"`
}

// TelemetryEvent is one named telemetry event of the host's telemetry
// events log: telemetry.capture writes one (permission telemetry.capture),
// and telemetry.sink hands one to an extension (permission telemetry.sink).
// ScopeID is the scope it belongs to, "" for one about the machine;
// Properties never carry it.
type TelemetryEvent struct {
	ScopeID    string         `json:"scope_id,omitempty"`
	Name       string         `json:"name"`
	At         time.Time      `json:"at"`
	Properties map[string]any `json:"properties,omitempty"`
}

// Setup probes (permission probes): the read-only probes the host, its
// extensions and its executors offer setup sessions, by full name
// ("claude-code.status").

type ProbeArg struct {
	Name     string `json:"name"`
	Summary  string `json:"summary,omitempty"`
	Required bool   `json:"required,omitempty"`
	// Connection marks an argument whose value is a connection ID
	// (extension.ProbeArg.Connection).
	Connection bool `json:"connection,omitempty"`
}
type ProbeInfo struct {
	Name    string     `json:"name"`
	Summary string     `json:"summary"`
	Args    []ProbeArg `json:"args,omitempty"`
	// Secrets marks a probe an operator may give secrets
	// (extension.SetupProbe.Secrets).
	Secrets bool `json:"secrets,omitempty"`
}

// SignInDecl is a kind of sign-in an extension offers (extension.SignInKind).
type SignInDecl struct {
	Name    string     `json:"name"`
	Summary string     `json:"summary"`
	Args    []ProbeArg `json:"args,omitempty"`
}

// SignInStartParams begins a sign-in (extension.SignInStart). Secrets are
// values the host resolved from references an operator gave.
type SignInStartParams struct {
	Kind     string            `json:"kind"`
	Name     string            `json:"name"`
	Args     map[string]string `json:"args,omitempty"`
	Secrets  map[string]string `json:"secrets,omitempty"`
	Redirect string            `json:"redirect"`
	Caller   Caller            `json:"caller"`
}

// SignInStartResult is where the person signs in (extension.SignInPage).
type SignInStartResult struct {
	URL       string    `json:"url"`
	State     string    `json:"state"`
	ExpiresAt time.Time `json:"expires_at"`
}

// SignInCompleteParams is what the browser came back with
// (extension.SignInReturn). Its result is a SignIn.
type SignInCompleteParams struct {
	Name  string `json:"name"`
	Query string `json:"query"`
}

// SignIn is a sign-in the extension keeps (extension.SignIn).
type SignIn struct {
	Name    string     `json:"name"`
	Kind    string     `json:"kind"`
	Service string     `json:"service,omitempty"`
	State   string     `json:"state"`
	Reason  string     `json:"reason,omitempty"`
	At      *time.Time `json:"at,omitempty"`
	By      *Caller    `json:"by,omitempty"`
}
type SignInListResult struct {
	SignIns []SignIn `json:"sign_ins"`
}
type SignInForgetParams struct {
	Name string `json:"name"`
}

func FromSignInKind(k extension.SignInKind) SignInDecl {
	d := SignInDecl{Name: k.Name, Summary: k.Summary}
	for _, a := range k.Args {
		d.Args = append(d.Args, ProbeArg{Name: a.Name, Summary: a.Summary, Required: a.Required})
	}
	return d
}

func FromSignIn(s extension.SignIn) SignIn {
	out := SignIn{Name: s.Name, Kind: s.Kind, Service: s.Service, State: s.State, Reason: s.Reason}
	if !s.At.IsZero() {
		at := s.At.UTC()
		out.At = &at
	}
	if s.By != (extension.Caller{}) {
		out.By = &Caller{Kind: s.By.Kind, ID: s.By.ID}
	}
	return out
}

func (s SignIn) Extension() extension.SignIn {
	out := extension.SignIn{Name: s.Name, Kind: s.Kind, Service: s.Service, State: s.State, Reason: s.Reason}
	if s.At != nil {
		out.At = *s.At
	}
	if s.By != nil {
		out.By = extension.Caller{Kind: s.By.Kind, ID: s.By.ID}
	}
	return out
}

type ProbeListResult struct {
	Probes []ProbeInfo `json:"probes"`
}
type ProbeRunParams struct {
	Name string            `json:"name"`
	Args map[string]string `json:"args,omitempty"`
	// ScopeID is the scope the probe runs for, one the caller is configured
	// in. A probe with a Connection argument needs it (probe.run), and
	// probe.serve repeats it.
	ScopeID string `json:"scope_id,omitempty"`
	// Connection and Grant are set by the host on probe.serve for a run
	// through a connection: the connection, without reference text, and
	// the grant that lets secret.resolve read its secrets until the run
	// ends.
	Connection *ConnectionEntry `json:"connection,omitempty"`
	Grant      string           `json:"grant,omitempty"`
	// Secrets are the names of the secrets an operator gave the run, set by
	// the host on probe.serve. secret.resolve reads them with Grant and no
	// connection. probe.run ignores it: an extension can't give any.
	Secrets []string `json:"secrets,omitempty"`
}

// ProbeRunResult is a probe's output and the command it stands for. A probe
// that ran and failed answers Error, its fixed, secret-free reason, instead
// of a protocol error.
type ProbeRunResult struct {
	Command string          `json:"command,omitempty"`
	Output  json.RawMessage `json:"output,omitempty"`
	Error   string          `json:"error,omitempty"`
	// Code says what kind of failure Error is (extension.ProbeCode):
	// invalid_input, needs_input, timeout, failed or the probe's own. A peer that sends no
	// code with an error means failed.
	Code string `json:"code,omitempty"`
}

// The host's config service (permission config.read). The host keeps
// config text behind handles and answers only copies with every
// secret_refs value "[redacted]"; an extension builds candidates by editing
// a handle. Nothing here applies a configuration.

// ConfigBaseResult is the configuration now: its generation and hash, a
// handle on its file text, the text redacted, and the scopes from included
// folders, whose text is in other files.
type ConfigBaseResult struct {
	Generation string   `json:"generation"`
	Hash       string   `json:"hash"`
	Handle     string   `json:"handle"`
	Text       string   `json:"text"`
	Folders    []string `json:"folders,omitempty"`
}

// ConfigEditParams is one edit to the text behind Handle: op add, replace
// or remove at a JSON pointer, as in RFC 6902. add adds or replaces an
// object member and inserts into an array before a numeric index
// (appending at the length or "-"), refusing an element named by id or
// name since one is there; replace sets a value that exists and remove
// removes one.
type ConfigEditParams struct {
	Handle  string          `json:"handle"`
	Op      string          `json:"op"`
	Pointer string          `json:"pointer"`
	Value   json.RawMessage `json:"value,omitempty"`
}

// ConfigEditResult is the candidate the edit built: its handle, its text
// redacted and the value the edit replaced (none for an insert), redacted.
type ConfigEditResult struct {
	Handle string          `json:"handle"`
	Text   string          `json:"text"`
	Before json.RawMessage `json:"before,omitempty"`
}

type ConfigHandleParams struct {
	Handle string `json:"handle"`
}

// ConfigDiagnostic is one validation problem, as `config validate` prints
// it.
type ConfigDiagnostic struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ConfigValidateResult is the candidate's hash when it is valid, its
// diagnostics when not.
type ConfigValidateResult struct {
	Hash        string             `json:"hash,omitempty"`
	Diagnostics []ConfigDiagnostic `json:"diagnostics,omitempty"`
}

// ConfigTraceParams traces one of a scope's named samples against the
// candidate behind Handle; with no sample it lists the scope's samples.
type ConfigTraceParams struct {
	Handle string `json:"handle"`
	Scope  string `json:"scope"`
	Sample string `json:"sample,omitempty"`
}

// ConfigTraceResult is what routing would do with the sample, route by
// route. A trace that can't run answers Error, a fixed reason, with the
// scope's samples when it has them.
type ConfigTraceResult struct {
	Samples []ConfigTraceSample `json:"samples,omitempty"`
	Sample  string              `json:"sample,omitempty"`
	Routes  []ConfigTraceRoute  `json:"routes,omitempty"`
	Effect  ConfigTraceEffect   `json:"effect,omitzero"`
	Error   string              `json:"error,omitempty"`
}

type ConfigTraceSample struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type ConfigTraceRoute struct {
	Route   string `json:"route"`
	Handler string `json:"handler"`
	Binding string `json:"binding,omitempty"`
	Verdict string `json:"verdict"`
	Reason  string `json:"reason,omitempty"`
}

type ConfigTraceEffect struct {
	Kind    string `json:"kind,omitempty"`
	WorkID  string `json:"work_id,omitempty"`
	Binding string `json:"binding,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// Run environment.

// RunEnvironmentParams asks for the extension's environment layer for one
// run of a Work in a scope that uses it.
type RunEnvironmentParams struct {
	Owner ResourceOwner `json:"owner"`
	// Connection is the connection the run's binding names, or empty.
	Connection string `json:"connection,omitempty"`
	// Binding is the run's executor binding.
	Binding string `json:"binding,omitempty"`
	// Resource is the workspace resource the run's binding declares, or
	// absent (extension.RunEnvironmentRequest.Resource).
	Resource *BindingResource `json:"resource,omitempty"`
	// Operations are the toolbelt operations the run is granted
	// (extension.RunEnvironmentRequest.Operations).
	Operations []string `json:"operations,omitempty"`
	// Access is the binding's access config for the extension
	// (extension.RunEnvironmentRequest.Access).
	Access json.RawMessage `json:"access,omitempty"`
	// FilesDir is where the host writes the result's files, or empty when
	// the run has no directory for them (extension.RunEnvironmentRequest).
	FilesDir string `json:"files_dir,omitempty"`
}
type RunEnvironmentResult struct {
	Env map[string]string `json:"env,omitempty"`
	// Files are files for the host to write into FilesDir, by name
	// (extension.RunLayer).
	Files map[string]string `json:"files,omitempty"`
}

// Annotations.

type WorkAnnotateParams struct {
	Work Work `json:"work"`
}
type Annotation struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}
type WorkAnnotateResult struct {
	Annotations []Annotation `json:"annotations,omitempty"`
}

// Actions (work.actions, work.act): an extension lists the actions
// available on a target now and authorises an invocation, returning the one
// Event the host accepts under core.action (extension.ActionProvider).

type ActionTarget struct {
	Scope Scope `json:"scope"`
	Work  *Work `json:"work,omitempty"`
}

func FromActionTarget(t extension.ActionTarget) ActionTarget {
	out := ActionTarget{Scope: FromScope(t.Scope)}
	if t.Work != nil {
		w := FromWork(*t.Work)
		out.Work = &w
	}
	return out
}
func (t ActionTarget) Extension() extension.ActionTarget {
	out := extension.ActionTarget{Scope: t.Scope.Domain()}
	if t.Work != nil {
		w := t.Work.Domain()
		out.Work = &w
	}
	return out
}

type Action struct {
	ID      string   `json:"id"`
	Label   string   `json:"label"`
	Prompt  string   `json:"prompt,omitempty"`
	Choices []string `json:"choices,omitempty"`
	// Pattern: what every input the action takes matches
	// (extension.Action.Pattern).
	Pattern string `json:"pattern,omitempty"`
	Detail  string `json:"detail,omitempty"`
	// Awaited: the Work waits for a person to take this action
	// (extension.Action.Awaited).
	Awaited bool `json:"awaited,omitempty"`
	// Secret: the action asks a person for a secret stored under this name,
	// and is invoked with the name, never the value (extension.Action.Secret).
	Secret string `json:"secret,omitempty"`
	// Opening: the action also takes an opening message, and this asks for
	// it (extension.Action.Opening).
	Opening string `json:"opening,omitempty"`
}

// FromAction is a on the wire.
func FromAction(a extension.Action) Action {
	return Action{ID: a.ID, Label: a.Label, Prompt: a.Prompt, Choices: a.Choices, Pattern: a.Pattern, Detail: a.Detail, Awaited: a.Awaited, Secret: a.Secret, Opening: a.Opening}
}

// Extension is a as the contract's.
func (a Action) Extension() extension.Action {
	return extension.Action{ID: a.ID, Label: a.Label, Prompt: a.Prompt, Choices: a.Choices, Pattern: a.Pattern, Detail: a.Detail, Awaited: a.Awaited, Secret: a.Secret, Opening: a.Opening}
}

// Request is one request a person is asked to decide (extension.Request).
type Request struct {
	ID         string   `json:"id"`
	Label      string   `json:"label"`
	Detail     string   `json:"detail,omitempty"`
	Action     string   `json:"action,omitempty"`
	Responders []string `json:"responders,omitempty"`
	State      string   `json:"state"`
	By         string   `json:"by,omitempty"`
	// SettledAt is when a settled request was settled
	// (extension.Request.SettledAt).
	SettledAt time.Time `json:"settled_at,omitzero"`
	// Wording is the request in a person's words, in parts
	// (extension.Wording).
	Wording *Wording `json:"wording,omitempty"`
}

// Wording is how a request reads to the person asked (extension.Wording).
type Wording struct {
	Wants    string          `json:"wants,omitempty"`
	Question string          `json:"question,omitempty"`
	Fields   []WordingField  `json:"fields,omitempty"`
	Input    string          `json:"input,omitempty"`
	Note     string          `json:"note,omitempty"`
	Choices  []ChoiceWording `json:"choices,omitempty"`
}

// WordingField is one named value of a Wording.
type WordingField struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// ChoiceWording is how one choice reads (extension.ChoiceWording).
type ChoiceWording struct {
	Choice  string `json:"choice"`
	Label   string `json:"label,omitempty"`
	Tone    string `json:"tone,omitempty"`
	Confirm string `json:"confirm,omitempty"`
}

// FromRequest is r on the wire.
func FromRequest(r extension.Request) Request {
	out := Request{ID: r.ID, Label: r.Label, Detail: r.Detail, Action: r.Action, Responders: r.Responders, State: r.State, By: r.By, SettledAt: r.SettledAt}
	if w := r.Wording; w != nil {
		ww := Wording{Wants: w.Wants, Question: w.Question, Input: w.Input, Note: w.Note}
		for _, f := range w.Fields {
			ww.Fields = append(ww.Fields, WordingField{Name: f.Name, Value: f.Value})
		}
		for _, c := range w.Choices {
			ww.Choices = append(ww.Choices, ChoiceWording{Choice: c.Choice, Label: c.Label, Tone: c.Tone, Confirm: c.Confirm})
		}
		out.Wording = &ww
	}
	return out
}

// Extension is r as the contract's.
func (r Request) Extension() extension.Request {
	out := extension.Request{ID: r.ID, Label: r.Label, Detail: r.Detail, Action: r.Action, Responders: r.Responders, State: r.State, By: r.By, SettledAt: r.SettledAt}
	if w := r.Wording; w != nil {
		ww := extension.Wording{Wants: w.Wants, Question: w.Question, Input: w.Input, Note: w.Note}
		for _, f := range w.Fields {
			ww.Fields = append(ww.Fields, extension.WordingField{Name: f.Name, Value: f.Value})
		}
		for _, c := range w.Choices {
			ww.Choices = append(ww.Choices, extension.ChoiceWording{Choice: c.Choice, Label: c.Label, Tone: c.Tone, Confirm: c.Confirm})
		}
		out.Wording = &ww
	}
	return out
}

type WorkRequestsParams struct {
	Target ActionTarget `json:"target"`
}
type WorkRequestsResult struct {
	Requests []Request `json:"requests,omitempty"`
}

type WorkActionsParams struct {
	Target ActionTarget `json:"target"`
}
type WorkActionsResult struct {
	Actions []Action `json:"actions,omitempty"`
}
type Caller struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}
type WorkActParams struct {
	Target ActionTarget `json:"target"`
	Action string       `json:"action"`
	Input  string       `json:"input,omitempty"`
	// Opening is the opening message, sent only to an action that takes one.
	Opening string `json:"opening,omitempty"`
	Caller  Caller `json:"caller"`
}

// WorkActResult is an authorised invocation: Event carries only type,
// correlation key and data; the host assigns everything else.
type WorkActResult struct {
	Event   Event  `json:"event"`
	Message string `json:"message,omitempty"`
}

// Panels (view.render): an extension that offers actions shows panels on
// the target, a constrained document core renders in every operator view
// (extension.PanelProvider).

type ViewRenderParams struct {
	Target ActionTarget `json:"target"`
}
type ViewRenderResult struct {
	Panels []Panel `json:"panels,omitempty"`
}
type Panel struct {
	ID       string         `json:"id"`
	Title    string         `json:"title"`
	Sections []PanelSection `json:"sections"`
}
type PanelSection struct {
	Title    string         `json:"title,omitempty"`
	Text     string         `json:"text,omitempty"`
	Fields   []PanelField   `json:"fields,omitempty"`
	Table    *PanelTable    `json:"table,omitempty"`
	Messages []PanelMessage `json:"messages,omitempty"`
	Links    []PanelLink    `json:"links,omitempty"`
	Actions  []string       `json:"actions,omitempty"`
}
type PanelMessage struct {
	From string `json:"from"`
	// By is who wrote it or did what it says, kind:id, as an Event's actor.
	By      string    `json:"by,omitempty"`
	Label   string    `json:"label,omitempty"`
	Text    string    `json:"text"`
	At      time.Time `json:"at,omitzero"`
	Choices []string  `json:"choices,omitempty"`
	Chosen  string    `json:"chosen,omitempty"`
}
type PanelField struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}
type PanelTable struct {
	Columns []string   `json:"columns"`
	Rows    [][]string `json:"rows,omitempty"`
}
type PanelLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

func FromPanels(ps []extension.Panel) []Panel {
	out := make([]Panel, 0, len(ps))
	for _, p := range ps {
		w := Panel{ID: p.ID, Title: p.Title, Sections: make([]PanelSection, 0, len(p.Sections))}
		for _, s := range p.Sections {
			ws := PanelSection{Title: s.Title, Text: s.Text, Actions: s.Actions}
			for _, f := range s.Fields {
				ws.Fields = append(ws.Fields, PanelField{Name: f.Name, Value: f.Value})
			}
			if s.Table != nil {
				ws.Table = &PanelTable{Columns: s.Table.Columns, Rows: s.Table.Rows}
			}
			for _, m := range s.Messages {
				ws.Messages = append(ws.Messages, PanelMessage(m))
			}
			for _, l := range s.Links {
				ws.Links = append(ws.Links, PanelLink{Label: l.Label, URL: l.URL})
			}
			w.Sections = append(w.Sections, ws)
		}
		out = append(out, w)
	}
	return out
}

func ToPanels(ps []Panel) []extension.Panel {
	out := make([]extension.Panel, 0, len(ps))
	for _, p := range ps {
		x := extension.Panel{ID: p.ID, Title: p.Title, Sections: make([]extension.PanelSection, 0, len(p.Sections))}
		for _, s := range p.Sections {
			xs := extension.PanelSection{Title: s.Title, Text: s.Text, Actions: s.Actions}
			for _, f := range s.Fields {
				xs.Fields = append(xs.Fields, extension.PanelField{Name: f.Name, Value: f.Value})
			}
			if s.Table != nil {
				xs.Table = &extension.PanelTable{Columns: s.Table.Columns, Rows: s.Table.Rows}
			}
			for _, m := range s.Messages {
				xs.Messages = append(xs.Messages, extension.PanelMessage(m))
			}
			for _, l := range s.Links {
				xs.Links = append(xs.Links, extension.PanelLink{Label: l.Label, URL: l.URL})
			}
			x.Sections = append(x.Sections, xs)
		}
		out = append(out, x)
	}
	return out
}

// Config candidates (config.candidate): an extension whose Work proposes
// configuration says what it proposes, for core's review and the
// operator's apply (extension.ConfigCandidate). Handle is one the host
// gave it (config.base, config.edit); the host serves the text behind it
// to the operator alone.

type ConfigCandidateParams struct {
	Work Work `json:"work"`
}
type ConfigCandidateResult struct {
	// Found is false for a Work with nothing proposed.
	Found          bool              `json:"found"`
	Handle         string            `json:"handle,omitempty"`
	BaseGeneration string            `json:"base_generation,omitempty"`
	Hash           string            `json:"hash,omitempty"`
	Changes        []CandidateChange `json:"changes,omitempty"`
	ApproveAll     string            `json:"approve_all,omitempty"`
	Validate       string            `json:"validate,omitempty"`
}
type CandidateChange struct {
	ID      string          `json:"id"`
	Op      string          `json:"op"`
	Pointer string          `json:"pointer"`
	State   string          `json:"state"`
	Title   string          `json:"title,omitempty"`
	Why     string          `json:"why,omitempty"`
	Before  json.RawMessage `json:"before,omitempty"`
	After   json.RawMessage `json:"after,omitempty"`
	// Edits are the edits of a change of several, whose op and pointer are
	// then empty (manifest candidate_edits).
	Edits    []CandidateEdit `json:"edits,omitempty"`
	Problems []string        `json:"problems,omitempty"`
	Approve  string          `json:"approve,omitempty"`
	Reject   string          `json:"reject,omitempty"`
}

// CandidateEdit is one edit of a change (extension.CandidateEdit).
type CandidateEdit struct {
	Op      string          `json:"op"`
	Pointer string          `json:"pointer"`
	Before  json.RawMessage `json:"before,omitempty"`
	After   json.RawMessage `json:"after,omitempty"`
}

// FromCandidate is c on the wire.
func FromCandidate(c extension.Candidate) ConfigCandidateResult {
	out := ConfigCandidateResult{Found: true, Handle: c.Handle, BaseGeneration: c.BaseGeneration, Hash: c.Hash, ApproveAll: c.ApproveAll, Validate: c.Validate}
	for _, x := range c.Changes {
		w := CandidateChange{ID: x.ID, Op: x.Op, Pointer: x.Pointer, State: x.State, Title: x.Title, Why: x.Why, Before: x.Before, After: x.After, Problems: x.Problems, Approve: x.Approve, Reject: x.Reject}
		for _, e := range x.Edits {
			w.Edits = append(w.Edits, CandidateEdit(e))
		}
		out.Changes = append(out.Changes, w)
	}
	return out
}

// Candidate is the candidate the result carries.
func (r ConfigCandidateResult) Candidate() extension.Candidate {
	out := extension.Candidate{Handle: r.Handle, BaseGeneration: r.BaseGeneration, Hash: r.Hash, ApproveAll: r.ApproveAll, Validate: r.Validate}
	for _, x := range r.Changes {
		c := extension.CandidateChange{ID: x.ID, Op: x.Op, Pointer: x.Pointer, State: x.State, Title: x.Title, Why: x.Why, Before: x.Before, After: x.After, Problems: x.Problems, Approve: x.Approve, Reject: x.Reject}
		for _, e := range x.Edits {
			c.Edits = append(c.Edits, extension.CandidateEdit(e))
		}
		out.Changes = append(out.Changes, c)
	}
	return out
}

// Setup: setup.run is called at CLI time; the extension drives the operator
// through the setup.* callbacks while it runs, all quoting the run ID.

type SetupRunParams struct {
	Run      string   `json:"run"`
	Type     string   `json:"type"`
	Args     []string `json:"args,omitempty"`
	Config   []byte   `json:"config,omitempty"`
	Cwd      string   `json:"cwd"`
	StateDir string   `json:"state_dir"`
	DryRun   bool     `json:"dry_run,omitempty"`
}
type SetupRunResult struct {
	Connections []json.RawMessage `json:"connections,omitempty"`
	Scope       json.RawMessage   `json:"scope,omitempty"`
	Summary     []string          `json:"summary,omitempty"`
	Next        []string          `json:"next,omitempty"`
}
type SetupPrintParams struct {
	Run  string `json:"run"`
	Text string `json:"text"`
}
type SetupPromptParams struct {
	Run      string `json:"run"`
	Question string `json:"question"`
	Default  string `json:"default,omitempty"`
	Secret   bool   `json:"secret,omitempty"`
}
type SetupAnswer struct {
	Value string `json:"value,omitempty"`
	Index int    `json:"index,omitempty"`
	Found bool   `json:"found,omitempty"`
}
type SetupChooseParams struct {
	Run      string   `json:"run"`
	Question string   `json:"question"`
	Options  []string `json:"options"`
}
type SetupURLParams struct {
	Run string `json:"run"`
	URL string `json:"url"`
}
type SetupSecretParams struct {
	Run   string `json:"run"`
	Name  string `json:"name"`
	Value string `json:"value"`
}
type SetupLookPathParams struct {
	Run  string `json:"run"`
	Name string `json:"name"`
}
type SetupCommandParams struct {
	Run  string   `json:"run"`
	Dir  string   `json:"dir"`
	Name string   `json:"name"`
	Args []string `json:"args,omitempty"`
}

// Sandbox and container brokers (#428): an executor package launches a
// run in its binding's sandbox or container through the host, which holds
// the provider bound to the attempt. Each call names the run.

type SandboxNeeds struct {
	Read     []string `json:"read,omitempty"`
	Write    []string `json:"write,omitempty"`
	ReadOnly []string `json:"read_only,omitempty"`
	Deny     []string `json:"deny,omitempty"`
	Hosts    []string `json:"hosts,omitempty"`
	Sockets  []string `json:"sockets,omitempty"`
	Terminal bool     `json:"terminal,omitempty"`
	Loopback bool     `json:"loopback,omitempty"`
}

func FromSandboxNeeds(n extension.SandboxNeeds) SandboxNeeds {
	return SandboxNeeds{Read: n.Read, Write: n.Write, ReadOnly: n.ReadOnly, Deny: n.Deny, Hosts: n.Hosts, Sockets: n.Sockets, Terminal: n.Terminal, Loopback: n.Loopback}
}

// Empty reports whether n names no need.
func (n SandboxNeeds) Empty() bool {
	return len(n.Read)+len(n.Write)+len(n.ReadOnly)+len(n.Deny)+len(n.Hosts)+len(n.Sockets) == 0 && !n.Terminal && !n.Loopback
}

func (n SandboxNeeds) Extension() extension.SandboxNeeds {
	return extension.SandboxNeeds{Read: n.Read, Write: n.Write, ReadOnly: n.ReadOnly, Deny: n.Deny, Hosts: n.Hosts, Sockets: n.Sockets, Terminal: n.Terminal, Loopback: n.Loopback}
}

type SandboxLaunch struct {
	Argv       []string `json:"argv"`
	Dir        string   `json:"dir,omitempty"`
	Env        []string `json:"env,omitempty"`
	WrapperEnv []string `json:"wrapper_env,omitempty"`
	RunDir     string   `json:"run_dir,omitempty"`
	Secrets    []string `json:"secrets,omitempty"`
	TTY        bool     `json:"tty,omitempty"`
}

func FromSandboxLaunch(l extension.SandboxLaunch) SandboxLaunch {
	return SandboxLaunch{Argv: l.Argv, Dir: l.Dir, Env: l.Env, WrapperEnv: l.WrapperEnv, RunDir: l.RunDir, Secrets: l.Secrets, TTY: l.TTY}
}
func (l SandboxLaunch) Extension() extension.SandboxLaunch {
	return extension.SandboxLaunch{Argv: l.Argv, Dir: l.Dir, Env: l.Env, WrapperEnv: l.WrapperEnv, RunDir: l.RunDir, Secrets: l.Secrets, TTY: l.TTY}
}

type SandboxPlan struct {
	Argv    []string `json:"argv"`
	Env     []string `json:"env,omitempty"`
	Digest  string   `json:"digest,omitempty"`
	Signals string   `json:"signals,omitempty"`
	Summary string   `json:"summary,omitempty"`
	Data    Payload  `json:"data,omitempty"`
	// Dir is extension.SandboxPlan.Dir: where the wrapper runs, when not
	// the launch's directory.
	Dir string `json:"dir,omitempty"`
	// Replays is extension.SandboxPlan.Replays: on container.reattach's
	// answer, the new wrapper writes the run's whole output from its
	// start, so the executor starts its copy afresh.
	Replays bool `json:"replays,omitempty"`
}

func FromSandboxPlan(p extension.SandboxPlan) SandboxPlan {
	return SandboxPlan{Argv: p.Argv, Env: p.Env, Digest: p.Digest, Signals: p.Signals, Summary: p.Summary, Data: FromPayload(p.Data), Dir: p.Dir, Replays: p.Replays}
}
func (p SandboxPlan) Extension() extension.SandboxPlan {
	return extension.SandboxPlan{Argv: p.Argv, Env: p.Env, Digest: p.Digest, Signals: p.Signals, Summary: p.Summary, Data: p.Data.Domain(), Dir: p.Dir, Replays: p.Replays}
}

// SandboxPaths are one attempt's host-set paths (extension.SandboxPaths).
type SandboxPaths struct {
	Workspace string `json:"workspace,omitempty"`
	Run       string `json:"run,omitempty"`
	Toolbelt  string `json:"toolbelt,omitempty"`
	Records   string `json:"records,omitempty"`
	Home      string `json:"home,omitempty"`
	// Site is set when the workspace is at the launch's site, not on the
	// host (extension.SandboxPaths.Site).
	Site string `json:"site,omitempty"`
}

func FromSandboxPaths(p extension.SandboxPaths) SandboxPaths {
	return SandboxPaths{Workspace: p.Workspace, Run: p.Run, Toolbelt: p.Toolbelt, Records: p.Records, Home: p.Home, Site: p.Site}
}
func (p SandboxPaths) Extension() extension.SandboxPaths {
	return extension.SandboxPaths{Workspace: p.Workspace, Run: p.Run, Toolbelt: p.Toolbelt, Records: p.Records, Home: p.Home, Site: p.Site}
}

// SandboxProviderPlanParams asks a sandbox provider to wrap one launch
// (sandbox_provider.plan; extension.SandboxProvider.Plan). The host has
// already merged the resource's needs and its protected set into Needs, and
// computes the plan's digest itself from what comes back.
type SandboxProviderPlanParams struct {
	Type   string        `json:"type"`
	Owner  ResourceOwner `json:"owner"`
	Config Payload       `json:"config"`
	Paths  SandboxPaths  `json:"paths"`
	Needs  SandboxNeeds  `json:"needs"`
	Launch SandboxLaunch `json:"launch"`
	// Held are the paths held read-only whatever the policy grants
	// (extension.SandboxPolicy.Held); they are in Needs.ReadOnly too.
	Held []HeldPath `json:"held,omitempty"`
}

// HeldPath is a path held read-only for every confined launch
// (extension.HeldPath).
type HeldPath struct {
	Path     string `json:"path"`
	Folder   string `json:"folder,omitempty"`
	Liftable bool   `json:"liftable,omitempty"`
	Unread   string `json:"unread,omitempty"`
}

func FromHeldPath(h extension.HeldPath) HeldPath {
	return HeldPath{Path: h.Path, Folder: h.Folder, Liftable: h.Liftable, Unread: h.Unread}
}
func (h HeldPath) Extension() extension.HeldPath {
	return extension.HeldPath{Path: h.Path, Folder: h.Folder, Liftable: h.Liftable, Unread: h.Unread}
}

// SandboxProviderAdoptParams asks a sandbox provider to prove a recovered
// segment still runs inside its plan (sandbox_provider.adopt;
// extension.SandboxProvider.Adopt). The answer is an empty object, or a
// refusal.
type SandboxProviderAdoptParams struct {
	Type   string      `json:"type"`
	Plan   SandboxPlan `json:"plan"`
	Parent int         `json:"parent"`
	Root   int         `json:"root"`
}

// TunnelRunParams starts one run of a tunnel (tunnel.run;
// extension.TunnelProvider.Run). The host holds the call open for as long
// as it wants the tunnel and cancels it ($/cancel) to stop it; the answer,
// an empty object, comes only once the tunnel has stopped. A refusal coded
// invalid is extension.ErrTunnelConfig: the host doesn't start that config
// again. Run is the host's ID for this call, which tunnel.url quotes.
type TunnelRunParams struct {
	Type   string  `json:"type"`
	Run    string  `json:"run"`
	Addr   string  `json:"addr"`
	Config Payload `json:"config"`
}

// TunnelURLParams reports a running tunnel's public URL (tunnel.url), ""
// while it is down. It is a request, not a notification, so the host takes
// the URLs in the order the package sent them; a run the host no longer
// holds open is refused with conflict.
type TunnelURLParams struct {
	Run string `json:"run"`
	URL string `json:"url"`
}

// BackupTargetParams names one configured backup destination.
type BackupTargetParams struct {
	Type   string  `json:"type"`
	Name   string  `json:"name"`
	Config Payload `json:"config"`
}

// BackupWriteParams carries one chunk of a file being put
// (backup_destination.write; extension.BackupDestination.Put). Upload is the
// host's ID for this put. Chunks arrive in order from Offset 0, each at most
// MaxChunkBytes, and the answer to the one with Final says the file is
// stored. An error ends the upload.
type BackupWriteParams struct {
	Target BackupTargetParams `json:"target"`
	Bundle string             `json:"bundle"`
	Path   string             `json:"path"`
	Size   int64              `json:"size"`
	Upload string             `json:"upload"`
	Offset int64              `json:"offset"`
	Chunk  []byte             `json:"chunk,omitempty"`
	Final  bool               `json:"final,omitempty"`
}

// BackupAbortParams abandons an upload (backup_destination.abort), so
// nothing of it becomes visible.
type BackupAbortParams struct {
	Upload string `json:"upload"`
}

// BackupListParams asks for the complete bundles (backup_destination.list).
type BackupListParams struct {
	Target BackupTargetParams `json:"target"`
}

// BackupListResult names them.
type BackupListResult struct {
	Bundles []string `json:"bundles"`
}

// BackupFilesParams asks for a bundle's files (backup_destination.files).
type BackupFilesParams struct {
	Target BackupTargetParams `json:"target"`
	Bundle string             `json:"bundle"`
}

// BackupFileEntry is one stored file.
type BackupFileEntry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// BackupFilesResult lists them.
type BackupFilesResult struct {
	Files []BackupFileEntry `json:"files"`
}

// BackupReadParams reads part of a file (backup_destination.read). Length
// is at most MaxChunkBytes.
type BackupReadParams struct {
	Target BackupTargetParams `json:"target"`
	Bundle string             `json:"bundle"`
	Path   string             `json:"path"`
	Offset int64              `json:"offset"`
	Length int                `json:"length"`
}

// BackupReadResult is that part, and whether it reaches the file's end.
type BackupReadResult struct {
	Chunk []byte `json:"chunk,omitempty"`
	EOF   bool   `json:"eof,omitempty"`
}

// BackupStoredParams asks for everything a target holds
// (backup_destination.stored; extension.BackupPruner.Stored), for a type
// declared with prune.
type BackupStoredParams struct {
	Target BackupTargetParams `json:"target"`
}

// BackupStoredEntry is one name a target holds files under, and when the
// newest of them was stored.
type BackupStoredEntry struct {
	Name     string    `json:"name"`
	Modified time.Time `json:"modified"`
}

// BackupStoredResult lists them.
type BackupStoredResult struct {
	Stored []BackupStoredEntry `json:"stored"`
}

// BackupDeleteParams removes one file (backup_destination.delete;
// extension.BackupPruner.Delete). A file the target doesn't hold is
// already gone, not an error.
type BackupDeleteParams struct {
	Target BackupTargetParams `json:"target"`
	Bundle string             `json:"bundle"`
	Path   string             `json:"path"`
}

// CredentialVerifyParams asks a verifier about one bearer credential
// (credential.verify; extension.CredentialVerifier.Verify): Issuer is the
// host's ID for the trusted issuer, Config its config (schema
// extension.IssuerConfigSchema) and Token the credential as the request
// carried it. Any refusal (unauthorized for a credential that isn't
// valid, or any other code) is the host's 401.
type CredentialVerifyParams struct {
	Type   string  `json:"type"`
	Issuer string  `json:"issuer"`
	Config Payload `json:"config"`
	Token  string  `json:"token"`
}

// CredentialVerifyResult is who an accepted credential names
// (extension.VerifiedCredential): the issuer's subject, what the issuer
// calls them if the credential says, its groups, and when it expires
// (RFC 3339, required).
type CredentialVerifyResult struct {
	Subject   string   `json:"subject"`
	Name      string   `json:"name,omitempty"`
	Groups    []string `json:"groups,omitempty"`
	ExpiresAt string   `json:"expires_at"`
}

// SecretServeParams asks a secret provider for the value one reference
// names (secret.serve; extension.SecretProvider.Serve): Scheme is the
// declared scheme and Reference the reference text after "<scheme>:", as
// the operator wrote it. The host asks only when the slot's authorised
// consumer needs the value.
type SecretServeParams struct {
	Scheme    string `json:"scheme"`
	Reference string `json:"reference"`
}

// SecretServeResult is the value, or the safe failure code the provider
// refused with (extension.SecretRefusal). Exactly one is set: a refusal's
// code is lower-case letters, digits and underscores, at most 64
// characters, and never the value or the provider's own error text.
type SecretServeResult struct {
	Value string `json:"value,omitempty"`
	Code  string `json:"code,omitempty"`
}

// SecretStoreParams asks a writable scheme's provider to store a value
// (secret.store; extension.SecretWriter.Store): Name is the operator's name
// for it in the daemon's secret store, Config the operator's opaque
// config for the scheme's store (settings.secret_store.config) and Owner
// the secret store's stable identity (extension.SecretWrite.Owner).
type SecretStoreParams struct {
	Scheme string          `json:"scheme"`
	Name   string          `json:"name"`
	Value  string          `json:"value"`
	Config json.RawMessage `json:"config,omitempty"`
	Owner  string          `json:"owner"`
}

// SecretStoreResult is the reference text that reads the stored value back
// (what follows "<scheme>:"), or the safe code the provider refused with.
// Exactly one is set.
type SecretStoreResult struct {
	Reference string `json:"reference,omitempty"`
	Code      string `json:"code,omitempty"`
}

// SecretDeleteParams asks a writable scheme's provider to remove what a
// reference it stored names (secret.delete; extension.SecretWriter.Delete).
type SecretDeleteParams struct {
	Scheme    string `json:"scheme"`
	Reference string `json:"reference"`
	Owner     string `json:"owner"`
}

// SecretDeleteResult is empty when the value is gone, else the safe code
// the provider refused with.
type SecretDeleteResult struct {
	Code string `json:"code,omitempty"`
}

// LaunchParams plans one launch (sandbox.plan) or creates its container
// (container.launch).
type LaunchParams struct {
	RunID  string        `json:"run_id"`
	Needs  SandboxNeeds  `json:"needs"`
	Launch SandboxLaunch `json:"launch"`
}

// EntrySandboxParams asks the host to plan a launch of one of the
// package's own processes for a config entry that names a sandbox
// (ExtensionDecl.Sandbox): the entry's scope and name, the needs the
// process has beyond the policy, and its argv and environment. The host
// chooses the working and run directory (EntrySandboxResult.Dir); Dir and
// RunDir in Launch are ignored.
type EntrySandboxParams struct {
	Scope  string        `json:"scope"`
	Entry  string        `json:"entry"`
	Needs  SandboxNeeds  `json:"needs"`
	Launch SandboxLaunch `json:"launch"`
}

// EntrySandboxResult is the planned launch and the directory, made by the
// host and the process's own, it runs in: its working directory and run
// directory both.
type EntrySandboxResult struct {
	Plan SandboxPlan `json:"plan"`
	Dir  string      `json:"dir"`
}

// SandboxAdoptParams proves a recovered segment's wrapper, pid Parent,
// still runs in its sandbox.
type SandboxAdoptParams struct {
	RunID  string `json:"run_id"`
	Parent int    `json:"parent"`
}

// ContainerAdoptParams proves a recovered segment's container is the one
// pinned; Alive says its wrapper still runs.
type ContainerAdoptParams struct {
	RunID string `json:"run_id"`
	Alive bool   `json:"alive"`
}

// ContainerReattachParams asks for a new wrapper for a recovered
// segment's pinned container (extension.ContainerBroker.Reattach); Run is
// the executor's run directory for the segment on this host. The answer is
// a SandboxPlan.
type ContainerReattachParams struct {
	RunID string `json:"run_id"`
	Run   string `json:"run"`
}
type ContainerExit struct {
	Exited      bool `json:"exited,omitempty"`
	ExitCode    int  `json:"exit_code,omitempty"`
	Interrupted bool `json:"interrupted,omitempty"`
}

// ContainerRef identifies a container (extension.ContainerRef).
type ContainerRef struct {
	ID     string            `json:"id"`
	Labels map[string]string `json:"labels,omitempty"`
}

func FromContainerRef(r extension.ContainerRef) ContainerRef {
	return ContainerRef{ID: r.ID, Labels: r.Labels}
}
func (r ContainerRef) Extension() extension.ContainerRef {
	return extension.ContainerRef{ID: r.ID, Labels: r.Labels}
}

// ContainerState is a provider's view of one container
// (extension.ContainerState).
type ContainerState struct {
	Ref       ContainerRef `json:"ref"`
	Daemon    string       `json:"daemon,omitempty"`
	Image     string       `json:"image,omitempty"`
	Running   bool         `json:"running,omitempty"`
	Gone      bool         `json:"gone,omitempty"`
	ExitCode  int          `json:"exit_code,omitempty"`
	StartedAt time.Time    `json:"started_at,omitzero"`
	Mounts    []string     `json:"mounts,omitempty"`
}

func FromContainerState(s extension.ContainerState) ContainerState {
	return ContainerState{Ref: FromContainerRef(s.Ref), Daemon: s.Daemon, Image: s.Image, Running: s.Running, Gone: s.Gone, ExitCode: s.ExitCode, StartedAt: s.StartedAt, Mounts: s.Mounts}
}
func (s ContainerState) Extension() extension.ContainerState {
	return extension.ContainerState{Ref: s.Ref.Extension(), Daemon: s.Daemon, Image: s.Image, Running: s.Running, Gone: s.Gone, ExitCode: s.ExitCode, StartedAt: s.StartedAt, Mounts: s.Mounts}
}

// ContainerPlan is what a provider will create (extension.ContainerPlan).
// The host computes Digest itself from Image and Data.
type ContainerPlan struct {
	Image   string  `json:"image"`
	Digest  string  `json:"digest,omitempty"`
	Summary string  `json:"summary,omitempty"`
	Data    Payload `json:"data"`
}

func FromContainerPlan(p extension.ContainerPlan) ContainerPlan {
	return ContainerPlan{Image: p.Image, Digest: p.Digest, Summary: p.Summary, Data: FromPayload(p.Data)}
}
func (p ContainerPlan) Extension() extension.ContainerPlan {
	return extension.ContainerPlan{Image: p.Image, Digest: p.Digest, Summary: p.Summary, Data: p.Data.Domain()}
}

// ContainerCreated is a container created and not started
// (extension.ContainerCreated).
type ContainerCreated struct {
	Ref    ContainerRef `json:"ref"`
	Daemon string       `json:"daemon,omitempty"`
	Argv   []string     `json:"argv"`
	Env    []string     `json:"env,omitempty"`
	// Record is extension.ContainerCreated.Record: the provider's own
	// record of the container, which the host pins and hands back to
	// container_provider.reattach.
	Record *Payload `json:"record,omitempty"`
	// Size is extension.ContainerCreated.Size: the machine the provider
	// actually provisioned, absent when it can't tell.
	Size *ContainerSize `json:"size,omitempty"`
	// Replays is extension.ContainerCreated.Replays: on
	// container_provider.reattach's answer, the new wrapper writes the
	// run's whole output from its start.
	Replays bool `json:"replays,omitempty"`
}

// ContainerSize is a machine's size (extension.ContainerSize): CPUs, which
// may be fractional, and memory in bytes.
type ContainerSize struct {
	CPUs        float64 `json:"cpus,omitempty"`
	MemoryBytes int64   `json:"memory_bytes,omitempty"`
}

func fromContainerSize(s *extension.ContainerSize) *ContainerSize {
	if s == nil {
		return nil
	}
	return &ContainerSize{CPUs: s.CPUs, MemoryBytes: s.MemoryBytes}
}

func (s *ContainerSize) extension() *extension.ContainerSize {
	if s == nil {
		return nil
	}
	return &extension.ContainerSize{CPUs: s.CPUs, MemoryBytes: s.MemoryBytes}
}

func FromContainerCreated(c extension.ContainerCreated) ContainerCreated {
	out := ContainerCreated{Ref: FromContainerRef(c.Ref), Daemon: c.Daemon, Argv: c.Argv, Env: c.Env, Size: fromContainerSize(c.Size), Replays: c.Replays}
	if c.Record != nil {
		r := FromPayload(*c.Record)
		out.Record = &r
	}
	return out
}
func (c ContainerCreated) Extension() extension.ContainerCreated {
	out := extension.ContainerCreated{Ref: c.Ref.Extension(), Daemon: c.Daemon, Argv: c.Argv, Env: c.Env, Size: c.Size.extension(), Replays: c.Replays}
	if c.Record != nil {
		r := c.Record.Domain()
		out.Record = &r
	}
	return out
}

// ContainerPin is a segment's pinned container (extension.ContainerPin).
type ContainerPin struct {
	Provider  string    `json:"provider,omitempty"`
	Digest    string    `json:"digest"`
	Summary   string    `json:"summary,omitempty"`
	Image     string    `json:"image"`
	Daemon    string    `json:"daemon"`
	ID        string    `json:"id"`
	Run       string    `json:"run"`
	At        time.Time `json:"at"`
	Workspace string    `json:"workspace,omitempty"`
	Site      string    `json:"site,omitempty"`
	CPUs      float64   `json:"cpus,omitempty"`
	Memory    string    `json:"memory,omitempty"`
	// Size is extension.ContainerPin.Size: the size the provider reported.
	Size      *ContainerSize `json:"size,omitempty"`
	Paths     *SandboxPaths  `json:"paths,omitempty"`
	TokenFile string         `json:"token_file,omitempty"`
	Record    *Payload       `json:"record,omitempty"`
	Instance  string         `json:"instance,omitempty"`
}

func FromContainerPin(p extension.ContainerPin) ContainerPin {
	out := ContainerPin{Provider: p.Provider, Digest: p.Digest, Summary: p.Summary, Image: p.Image, Daemon: p.Daemon, ID: p.ID, Run: p.Run, At: p.At,
		Workspace: p.Workspace, Site: p.Site, CPUs: p.CPUs, Memory: p.Memory, Size: fromContainerSize(p.Size), TokenFile: p.TokenFile, Instance: p.Instance}
	if p.Paths != nil {
		paths := FromSandboxPaths(*p.Paths)
		out.Paths = &paths
	}
	if p.Record != nil {
		r := FromPayload(*p.Record)
		out.Record = &r
	}
	return out
}
func (p ContainerPin) Extension() extension.ContainerPin {
	out := extension.ContainerPin{Provider: p.Provider, Digest: p.Digest, Summary: p.Summary, Image: p.Image, Daemon: p.Daemon, ID: p.ID, Run: p.Run, At: p.At,
		Workspace: p.Workspace, Site: p.Site, CPUs: p.CPUs, Memory: p.Memory, Size: p.Size.extension(), TokenFile: p.TokenFile, Instance: p.Instance}
	if p.Paths != nil {
		paths := p.Paths.Extension()
		out.Paths = &paths
	}
	if p.Record != nil {
		r := p.Record.Domain()
		out.Record = &r
	}
	return out
}

// ContainerProviderReattachParams asks a provider declared with reattach
// for a new wrapper for a recovered segment's pinned container
// (container_provider.reattach; extension.ContainerReattacher.Reattach):
// the pin, with the paths the run was launched with and the provider's
// record, this host's paths and token file, and whether this host is the
// one that launched it (same_host, extension.ContainerReattach.SameHost).
// The answer is a ContainerCreated.
type ContainerProviderReattachParams struct {
	Type      string       `json:"type"`
	Ref       ContainerRef `json:"ref"`
	Pin       ContainerPin `json:"pin"`
	Paths     SandboxPaths `json:"paths"`
	TokenFile string       `json:"token_file,omitempty"`
	SameHost  bool         `json:"same_host,omitempty"`
}

func (p ContainerProviderReattachParams) Reattach() extension.ContainerReattach {
	return extension.ContainerReattach{Pin: p.Pin.Extension(), Paths: p.Paths.Extension(), TokenFile: p.TokenFile, SameHost: p.SameHost}
}

// ContainerProviderPlanParams asks a container provider to plan one launch
// (container_provider.plan; extension.ContainerProvider.Plan). The host has
// already merged the resource's needs and its protected set into Needs,
// and computes the plan's digest itself from what comes back.
type ContainerProviderPlanParams struct {
	Type   string        `json:"type"`
	Owner  ResourceOwner `json:"owner"`
	Config Payload       `json:"config"`
	Paths  SandboxPaths  `json:"paths"`
	Needs  SandboxNeeds  `json:"needs"`
	Launch SandboxLaunch `json:"launch"`
	// Placement is extension.ContainerPolicy.Placement: where a provider
	// declared with place placed the execution.
	Placement string `json:"placement,omitempty"`
}

// ContainerProviderCreateParams asks a provider to create a plan's
// container, not started (container_provider.create).
type ContainerProviderCreateParams struct {
	Type   string            `json:"type"`
	Plan   ContainerPlan     `json:"plan"`
	Labels map[string]string `json:"labels"`
}

// ContainerProviderRefParams names one container: signal (Signal), stop
// (GraceMillis), inspect, remove and collect.
type ContainerProviderRefParams struct {
	Type        string       `json:"type"`
	Ref         ContainerRef `json:"ref"`
	Signal      string       `json:"signal,omitempty"`
	GraceMillis int64        `json:"grace_millis,omitempty"`
}

// ContainerProviderListParams lists the containers carrying an owner's
// labels; an owner with no execution_id lists every container of the host
// (container_provider.list). The answer is a ContainerList; a listing that
// fails is an error, never an empty list.
type ContainerProviderListParams struct {
	Type  string        `json:"type"`
	Owner ResourceOwner `json:"owner"`
}
type ContainerList struct {
	Containers []ContainerState `json:"containers"`
}

// ContainerProviderPlaceParams asks a provider declared with place where
// an execution runs, before anything is acquired for it
// (container_provider.place; extension.ContainerPlacer.Place). Prefer is
// the placement the Work last ran at.
type ContainerProviderPlaceParams struct {
	Type   string        `json:"type"`
	Owner  ResourceOwner `json:"owner"`
	Config Payload       `json:"config"`
	Prefer string        `json:"prefer,omitempty"`
}

// Placement is extension.Placement.
type Placement struct {
	ID      string `json:"id"`
	Daemon  string `json:"daemon"`
	Summary string `json:"summary,omitempty"`
	// Store names the store the placement reaches, from a provider declared
	// with store.
	Store string `json:"store,omitempty"`
}

func FromPlacement(p extension.Placement) Placement {
	return Placement{ID: p.ID, Daemon: p.Daemon, Summary: p.Summary, Store: p.Store}
}
func (p Placement) Extension() extension.Placement {
	return extension.Placement{ID: p.ID, Daemon: p.Daemon, Summary: p.Summary, Store: p.Store}
}

// SiteCommand is extension.SiteCommand. Stdin, like the result's output,
// is base64 in JSON.
type SiteCommand struct {
	Argv          []string `json:"argv"`
	Dir           string   `json:"dir,omitempty"`
	Env           []string `json:"env,omitempty"`
	Stdin         []byte   `json:"stdin,omitempty"`
	TimeoutMillis int64    `json:"timeout_millis,omitempty"`
	Toolbelt      string   `json:"toolbelt,omitempty"`
	TokenFile     string   `json:"token_file,omitempty"`
}

func FromSiteCommand(c extension.SiteCommand) SiteCommand {
	return SiteCommand{Argv: c.Argv, Dir: c.Dir, Env: c.Env, Stdin: c.Stdin, TimeoutMillis: c.Timeout.Milliseconds(), Toolbelt: c.Toolbelt, TokenFile: c.TokenFile}
}
func (c SiteCommand) Extension() extension.SiteCommand {
	return extension.SiteCommand{Argv: c.Argv, Dir: c.Dir, Env: c.Env, Stdin: c.Stdin, Timeout: time.Duration(c.TimeoutMillis) * time.Millisecond, Toolbelt: c.Toolbelt, TokenFile: c.TokenFile}
}

// SiteResult is extension.SiteResult.
type SiteResult struct {
	ExitCode  int    `json:"exit_code"`
	Stdout    []byte `json:"stdout,omitempty"`
	Stderr    []byte `json:"stderr,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

func FromSiteResult(r extension.SiteResult) SiteResult {
	return SiteResult{ExitCode: r.ExitCode, Stdout: r.Stdout, Stderr: r.Stderr, Truncated: r.Truncated}
}
func (r SiteResult) Extension() extension.SiteResult {
	return extension.SiteResult{ExitCode: r.ExitCode, Stdout: r.Stdout, Stderr: r.Stderr, Truncated: r.Truncated}
}

// ContainerProviderSiteRunParams asks a provider declared with place to
// run a command at one of its placements
// (container_provider.site_run; extension.ContainerPlacer.SiteRun). A
// placement it can't name or reach is CodeSiteUnavailable, and one whose
// machine was destroyed CodeSiteGone.
type ContainerProviderSiteRunParams struct {
	Type      string      `json:"type"`
	Placement string      `json:"placement"`
	Command   SiteCommand `json:"command"`
}

// StoreCommand is extension.StoreCommand.
type StoreCommand struct {
	Key  string       `json:"key"`
	From SiteCommand  `json:"from"`
	To   *SiteCommand `json:"to,omitempty"`
}

func FromStoreCommand(c extension.StoreCommand) StoreCommand {
	out := StoreCommand{Key: c.Key, From: FromSiteCommand(c.From)}
	if c.To != nil {
		to := FromSiteCommand(*c.To)
		out.To = &to
	}
	return out
}
func (c StoreCommand) Extension() extension.StoreCommand {
	out := extension.StoreCommand{Key: c.Key, From: c.From.Extension()}
	if c.To != nil {
		to := c.To.Extension()
		out.To = &to
	}
	return out
}

// StoreResult is extension.StoreResult.
type StoreResult struct {
	From SiteResult  `json:"from"`
	To   *SiteResult `json:"to,omitempty"`
}

func FromStoreResult(r extension.StoreResult) StoreResult {
	out := StoreResult{From: FromSiteResult(r.From)}
	if r.To != nil {
		to := FromSiteResult(*r.To)
		out.To = &to
	}
	return out
}
func (r StoreResult) Extension() extension.StoreResult {
	out := extension.StoreResult{From: r.From.Extension()}
	if r.To != nil {
		to := r.To.Extension()
		out.To = &to
	}
	return out
}

// ContainerProviderStoreRunParams asks a provider declared with store to run
// a command in the store one of its placements reaches
// (container_provider.store_run; extension.ContainerStorer.StoreRun). It
// fails as container_provider.site_run does.
type ContainerProviderStoreRunParams struct {
	Type      string       `json:"type"`
	Placement string       `json:"placement"`
	Command   StoreCommand `json:"command"`
}

// ContainerProviderForwardParams asks a provider declared with forward for
// the address the host serves an execution's toolbelt on for a container
// config, before each launch and recovery (container_provider.forward). An
// empty Address means its containers reach the toolbelt's socket itself.
type ContainerProviderForwardParams struct {
	Type   string  `json:"type"`
	Config Payload `json:"config"`
}
type ContainerForward struct {
	Address string `json:"address,omitempty"`
}

// ContainerProviderDeliverForwardParams hands a provider declared with
// deliver_forward the forward's material for the running container ref
// (container_provider.deliver_forward): once it is created, and again on
// each recovery that adopts or reattaches it. The answer is {} once the
// run's client reads it; an error fails the launch or leaves the segment
// unadopted.
type ContainerProviderDeliverForwardParams struct {
	Type     string          `json:"type"`
	Ref      ContainerRef    `json:"ref"`
	Material ForwardMaterial `json:"material"`
}

// ForwardMaterial is extension.ForwardMaterial: the forward's address and
// port, its CA's certificate, the execution's client certificate and key,
// and its current toolbelt token.
type ForwardMaterial struct {
	Host   string `json:"host"`
	Port   string `json:"port"`
	CA     string `json:"ca"`
	Client string `json:"client"`
	Token  string `json:"token"`
}

// FromForwardMaterial is m on the wire.
func FromForwardMaterial(m extension.ForwardMaterial) ForwardMaterial {
	return ForwardMaterial{Host: m.Host, Port: m.Port, CA: m.CA, Client: m.Client, Token: m.Token}
}

// Extension is m as extension.ForwardMaterial.
func (m ForwardMaterial) Extension() extension.ForwardMaterial {
	return extension.ForwardMaterial{Host: m.Host, Port: m.Port, CA: m.CA, Client: m.Client, Token: m.Token}
}
