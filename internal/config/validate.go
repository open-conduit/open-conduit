package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// ErrDenied is returned when current configuration does not authorize a call.
var ErrDenied = errors.New("configuration authority denied")

// Builtins are the operations the host itself always serves: the toolbelt's
// builtins, and those named in extension (extension.RefreshResource and the
// others beside it).
var Builtins = []string{"emit", "create_work", "cancel_work", "wait", "declare_outcome", "read_context", extension.RefreshResource, extension.AcquireResource, extension.ReadPlanUsage, extension.ReadUsageReport, extension.ReadWorkUsage}

// Registry is supplied in-process by first-party registration.
type Registry struct {
	Executors   map[string]extension.Executor
	Handlers    map[string]bool
	Extensions  map[string]ExtensionType
	Connections map[string]func(config json.RawMessage) error // nil func accepts any object
	Operations  []string
	// WorkKinds are the kinds of Work the registered extensions declare
	// (protocol.Provides.WorkKinds) and the host itself makes.
	WorkKinds map[string]bool
	// Toolsets are the registered extensions' toolsets by name
	// (extension.Toolset), which operations lists grant as "@<name>".
	Toolsets map[string]extension.Toolset
	// Playbooks are the operations each registered playbook declares it
	// relies on (extension.PlaybookOperations), by playbook name.
	Playbooks map[string][]string
	Resources map[string]bool
	// ResourceAccess are the accesses a registered provider declares, for one
	// that makes instances (extension.InstanceProvider), and InstancesOnly
	// those that make no workspace.
	ResourceAccess map[string][]extension.ResourceAccess
	InstancesOnly  map[string]bool
	// Packages are the installed and bundled extension packages by name,
	// which settings.extensions grants (PackageWarnings).
	Packages map[string]bool
	// Policy is the operator's policy above the config (--policy), which
	// every config must fit inside; nil is none.
	Policy *Policy
	// Access are the extensions that hold a binding to its access config for
	// them (protocol.Provides.Access), by name, each with its check of one.
	Access map[string]func(json.RawMessage) error
	// ResourceConfig optionally validates a registered provider's binding
	// resource config at load/apply time. Its error text is never echoed.
	ResourceConfig map[string]func(json.RawMessage) error
	// ResourceSandbox optionally refuses a provider's resource config for a
	// binding whose executor runs in a sandbox (B09), given the mode the
	// executor requests ("" for the config's default): a workspace the
	// sandbox could only use by writing outside it. Its error is a fixed,
	// secret-free reason, shown in the diagnostic.
	ResourceSandbox map[string]func(config json.RawMessage, mode string) error
	// ResourceSite optionally says a provider's resource config can only be
	// made at the site its binding's launch is placed at
	// (extension.ResourceSiteUser.NeedsSite), so the binding needs a
	// container provider in Placers.
	ResourceSite map[string]func(config json.RawMessage) bool
	// Placers are the registered container providers that place launches
	// (extension.ContainerPlacer).
	Placers map[string]bool
	// ResourceModeDefault optionally names the mode a provider's resource
	// config sets as its default, "" for none. An executor that requests a
	// mode of its own (ResourceModer) overrides it, and config check warns
	// when the two differ (ModeWarnings).
	ResourceModeDefault map[string]func(config json.RawMessage) string
	// Sandboxes are the registered process sandbox providers (B09), each
	// with an optional strict check of a binding's sandbox config. Its
	// error is a fixed, secret-free reason, shown in the diagnostic.
	Sandboxes map[string]func(json.RawMessage) error
	// SandboxShortfall optionally asks a provider which of the needs of a
	// binding's executor a policy could never satisfy
	// (extension.SandboxShortfaller).
	SandboxShortfall map[string]func(json.RawMessage, extension.SandboxNeeds) []string
	// SandboxWarnings optionally ask a provider what should change in a
	// policy it accepts (SandboxWarnings). An error is a provider that gave
	// no answer (UnaskedError) or failed.
	SandboxWarnings map[string]func(json.RawMessage) ([]string, error)
	// Containers are the registered container providers, each with a
	// check of its own part of a binding's container config. The config's
	// shared shape (an image pinned by digest, the grant) is checked by the
	// host whatever the provider.
	Containers map[string]func(json.RawMessage) error
	// Tunnels are the webhook tunnel types packages declare (manifest
	// tunnels), each with its package's check of a tunnel config
	// (settings.webhooks.tunnel). Its error is a fixed, secret-free
	// reason, shown in the diagnostic.
	Tunnels map[string]func(json.RawMessage) error
	// BackupDestinations are the backup destination types packages declare
	// (manifest backup_destinations), each with its package's check of a
	// destination's config.
	BackupDestinations map[string]func(json.RawMessage) error
	// SecretSchemes are the secret reference schemes packages declare
	// (manifest secret_schemes), each with the name of the package that
	// resolves it. A reference of any other scheme but the built-in forms
	// is refused.
	SecretSchemes map[string]string
	// WritableSecretSchemes are the provider schemes whose package also
	// stores values (manifest secret_schemes[].writable), which
	// settings.secret_store may name.
	WritableSecretSchemes map[string]bool
	// SecretStoreConfig optionally checks the config a writable scheme's store
	// is given (settings.secret_store.config).
	SecretStoreConfig map[string]func(json.RawMessage) error
	// ConnectionOwners are the registration names of the packages that own
	// connection types, by type, so validation can see which package
	// resolves a connection's secrets (a provider's own credentials).
	ConnectionOwners map[string]string
	// ContainerOwners are the registration names of the packages that
	// provide container types, by type, so a binding's container may name
	// only a connection of a type its provider's package declares.
	ContainerOwners map[string]string
	// HandlerConfig optionally validates a registered route handler's opaque
	// route config at load/apply time (05-01). Its error text is never echoed.
	HandlerConfig map[string]func(json.RawMessage) error
	// HandlerWorkKinds optionally names, for a route handler that binds
	// child Work, the kinds a route's config binds, each with what it is
	// for. A binding's work_kinds must each be bound by an enabled route of
	// its scope, so a kind an agent may ask for always has a binding to run
	// it; the description is what an asking agent is shown.
	HandlerWorkKinds map[string]func(json.RawMessage) []extension.WorkKind
	// HandlerWorkKindsUnasked are the route handlers whose extension can't be
	// asked which kinds a route's config binds, in a check made from
	// manifests alone. Such a route may bind any kind, so a binding's
	// work_kinds aren't refused for want of one that does.
	HandlerWorkKindsUnasked map[string]bool
	// HandlerBinding optionally checks the binding a route with this handler
	// binds (extension.RouteBinding). Its error is a fixed, secret-free
	// reason, shown in the diagnostic.
	HandlerBinding map[string]func(extension.RouteBinding) error
	// HandlerDescribe optionally says in words which events a route with
	// this handler and config takes, for the operator's view of the config.
	HandlerDescribe map[string]func(json.RawMessage) string
	// ResourceSettings optionally lists a resource provider's config fields
	// that are safe to show the operator (extension.Setting). Executors
	// declare theirs by implementing extension.SettingsDescriber.
	ResourceSettings map[string]func(json.RawMessage) []extension.Setting
}

// ExtensionType Ingress entries target their containing scope, and no
// descendant inherits them (an ingress type whose manifest declares
// ingress_scope in_effect isn't marked: its entries are each scope's own).
type ExtensionType struct {
	Ingress  bool
	Validate func(config json.RawMessage, secretNames []string) error
	// Describe optionally lists what an entry's config sets up (a schedule's
	// jobs and when they run), for the operator's view of the config. It
	// must not reveal secrets.
	Describe func(config json.RawMessage) []Entry
	// Settings optionally lists the entry's config fields that are safe to
	// show the operator, with typed values. Fields it leaves out are shown
	// by name alone.
	Settings func(config json.RawMessage) []extension.Setting
	// Bindings optionally lists the binding names a valid entry's config
	// refers to (a human gate's bindings). Each must name an enabled
	// binding of every scope the entry applies to.
	Bindings func(config json.RawMessage) []string
	// References optionally lists the operations and Work kinds a valid
	// entry's config names (a human gate's). One that nothing registers is
	// refused or warned about (references, ReferenceWarnings).
	References func(config json.RawMessage) []extension.ConfigReference
	// Operations, for an entry type whose config declares toolbelt
	// operations, lists the ones a valid entry's config declares
	// (extension.EntryOperationDecl), asked after Validate accepts it.
	// Each is the operation <Owner>.<entry>.<name>, grantable in config
	// and registered where the entry is in effect (EntryOperations).
	Operations func(config json.RawMessage) []extension.EntryOperationDecl
	// OperationsUnasked says the type's entries declare operations but its
	// extension can't be asked which, in a check made from manifests alone.
	// A grant of one of an entry's operations or toolsets then grants nothing
	// and isn't refused: only the extension's answer could settle it.
	OperationsUnasked bool
	// Sources, for an ingress type that says which sources an entry
	// declares before it is configured (protocol.ExtensionDecl.Sources),
	// asks it for those of x in scope of s (Snapshot.EntrySources).
	Sources func(s *Snapshot, scope domain.ID, x Extension) ([]extension.Source, error)
	// Connection is the connection type an entry must name one of, or "" when
	// it may go without (protocol.ExtensionDecl.Connection).
	Connection string
	// Owner is the registration name of the extension that owns the type,
	// the root of its entry operations' names.
	Owner string
	// Sandbox says whether an entry of the type names a process sandbox
	// for the processes its owner runs for it (protocol.ExtensionDecl.
	// Sandbox): "required", "optional", or "" when it may not, since
	// nothing would confine them.
	Sandbox string
	// Verbatim are the fields at the top of an entry's config whose value is
	// JSON from elsewhere (protocol.FieldDecl.Verbatim), where a null is
	// data. The type's Validate judges it. A null anywhere else is refused.
	Verbatim []string
}

// Entry is one thing an extension entry sets up, named and described.
type Entry struct{ Name, Detail string }

type EffectiveScope struct {
	ID, ParentID                domain.ID
	Name                        string
	Enabled                     bool
	Concurrency, AdmissionLimit int
	// FinishingSlots is how many more turns than Concurrency the scope lets
	// run to finish started Work: its own or, when it sets no concurrency,
	// its parent's.
	FinishingSlots int
	// FinishFirst is the scope's own finish_first or an ancestor's.
	FinishFirst   bool
	Authorization Authorization
	// IsolationScope is the scope that set Authorization.Isolation: this
	// one or the ancestor it is inherited from ("" when none requires it).
	IsolationScope domain.ID
	Bindings       []Binding
	Routes         []Route
	Extensions     []Extension
	SecretRefs     map[string]string
	// Source is the included folder the scope came from, or "".
	Source string
	// EntryOperations are the entry operations in effect in the scope:
	// those its effective extension entries declare, by name.
	EntryOperations []string
	// inherited are the entries it takes from an ancestor as they are.
	inherited map[scopeEntry]bool
}

// EntryKind is one of a scope's named lists.
type EntryKind string

const (
	KindBinding   EntryKind = "bindings"
	KindRoute     EntryKind = "routes"
	KindExtension EntryKind = "extensions"
)

type scopeEntry struct {
	kind EntryKind
	name string
}

// Inherited reports whether the scope takes the entry of that kind and name
// from an ancestor as it is, rather than declaring it.
func (e *EffectiveScope) Inherited(kind EntryKind, name string) bool {
	return e.inherited[scopeEntry{kind, name}]
}

// Snapshot is one immutable validated generation candidate. Normalized
// contains secret reference text: never log or return it.
type Snapshot struct {
	// PolicyClamps says which limits the daemon's policy holds below what
	// this generation states (doctor reports them).
	PolicyClamps []string
	Hash         string
	// FileHash is the hash of the generation without its submitted
	// includes' scopes: the part a config file sets, which a config file
	// apply checks its candidate against, so a team's fragment apply never
	// stales it. It is Hash when there are none.
	FileHash   string
	Normalized json.RawMessage
	Settings   Settings
	Order      []domain.ID
	Scopes     map[domain.ID]*EffectiveScope
	// Connections contain secret reference text: never log or return them.
	Connections []Connection
	// EntryOperations are the operations the enabled scopes' extension
	// entries declare, by the registration name of the extension that owns
	// each entry's type, each with the enabled scopes it is in effect in,
	// sorted by name. The host registers them for the generation
	// (extension.Registration.EntryOperations).
	EntryOperations map[string][]extension.EntryOperation
	// Includes are the submitted includes, each a fragment an operator
	// granted configure on its parent may apply (ApplyFragment).
	Includes []Include
	redacted json.RawMessage
}

// Include returns the submitted include name.
func (s *Snapshot) Include(name string) (Include, bool) {
	for _, in := range s.Includes {
		if in.Name == name {
			return in, true
		}
	}
	return Include{}, false
}

// slots implement B04 stable slots: replacement keeps the ancestor position.
type slot[T any] struct {
	value        T
	disabled     bool
	scope, index int
}
type slots[T any] struct {
	names  []string
	byName map[string]slot[T]
}

func (s slots[T]) clone() slots[T] {
	return slots[T]{slices.Clone(s.names), maps.Clone(s.byName)}
}
func (s *slots[T]) put(name string, v slot[T]) {
	if s.byName == nil {
		s.byName = map[string]slot[T]{}
	}
	if _, ok := s.byName[name]; !ok {
		s.names = append(s.names, name)
	}
	s.byName[name] = v
}
func (s slots[T]) active() []T {
	var out []T
	for _, n := range s.names {
		if v := s.byName[n]; !v.disabled {
			out = append(out, v.value)
		}
	}
	return out
}

type effective struct {
	enabled     bool
	concurrency int
	// finishing is the finishing slots that go with concurrency.
	finishing   int
	admission   int
	finishFirst bool
	auth        Authorization
	// isolationScope is the scope that set auth.Isolation, or "".
	isolationScope string
	refs           map[string]string
	bindings       slots[Binding]
	routes         slots[Route]
	extensions     slots[Extension]
	// resolved are the scope's bindings with their operations lists
	// resolved against its authorization, by name.
	resolved map[string]Binding
	// entryOps are the entry operations the scope's effective entries
	// declare, sorted.
	entryOps []string
}

type validator struct {
	doc         *Document
	reg         Registry
	mode        policyMode
	diags       []Diagnostic
	connections map[string]bool
	index       map[string]int
	state       map[string]*effective
	visiting    map[string]bool
	broken      map[string]bool
	// playbooks caches BindingPlaybook by executor and config, so an
	// executor in a package is asked once per binding config.
	playbooks map[string]playbookAnswer
	// entryChecked are the owners' answers to the extension entries
	// validated early, for their operations (declareEntryOperations), by
	// path, so check doesn't ask again.
	entryChecked map[string]error
	// entryOps are the entry operations config declares, by name, and
	// slotOps the names each entry declares, by its declaring slot.
	entryOps map[string]entryOperation
	slotOps  map[[2]int][]string
	// unaskedEntries are the entries whose operations nobody could be asked
	// for (ExtensionType.OperationsUnasked), each as <owner>.<entry>.
	unaskedEntries map[string]bool
	// unasked are the extensions that couldn't be asked about an object.
	unasked unasked
}

// entryOperation is an operation an extension entry declares, with the
// owner of its type, the entry's name and where it was first declared.
type entryOperation struct {
	owner, entry, path string
	decl               extension.EntryOperationDecl
}

type playbookAnswer struct {
	name string
	ops  []string
}

// playbook is BindingPlaybook for b, asked once per executor and config.
func (v *validator) playbook(b Binding) (string, []string) {
	key := b.Executor + "\x00" + string(b.Config)
	if a, ok := v.playbooks[key]; ok {
		return a.name, a.ops
	}
	name, ops := BindingPlaybook(v.reg, b)
	if v.playbooks == nil {
		v.playbooks = map[string]playbookAnswer{}
	}
	v.playbooks[key] = playbookAnswer{name, ops}
	return name, ops
}

func (v *validator) fail(path, code, msg string) {
	v.diags = append(v.diags, Diagnostic{path, code, msg})
}

// spares reports whether a rule added later leaves alone what is at path,
// because whoever is applying this config can't be asked to change it: a stored
// generation, which worked before the rule, and in an apply the part that is
// someone else's (policyMode.refusesScopeLimits).
func (v *validator) spares(path string) bool {
	var i int
	if n, _ := fmt.Sscanf(path, "scopes/%d/", &i); n == 1 && i < len(v.doc.Scopes) {
		return !v.mode.refusesScopeLimits(v.doc.Scopes[i].Source)
	}
	return !v.mode.refusesSettings()
}

// refusal is an owner's refusal of the config object at path as it holds for
// this config: without the rules its owner added later where they are spared.
func (v *validator) refusal(path string, err error) error {
	if err == nil || !v.spares(path) {
		return err
	}
	return extension.WithoutLater(err)
}

// owned records an owner's refusal (err, nil for none) of the config
// object at path (Owned).
func (v *validator) owned(path string, err error, fallback string) {
	if err = v.refusal(path, err); err != nil {
		v.unasked.note(err)
		v.diags = append(v.diags, Owned(path, err, fallback)...)
	}
}

// refused records an owner's refusal (err, nil for none) whose text is a
// fixed, secret-free reason, shown as code at path, or that the owner couldn't
// be asked.
func (v *validator) refused(path, code string, err error) {
	if err == nil {
		return
	}
	if e := v.unasked.note(err); e != nil {
		code, err = ExtensionUnavailable, e
	}
	v.fail(path, code, err.Error())
}

// Owned are the diagnostics of an owner's refusal of the config object at
// path: each diagnostic the owner authored (extension.ConfigError), at its
// field's full path and with its own code and message, or invalid_config
// at the object with fallback when it authored none. The owner's error
// text is never echoed: it could quote configured values. An owner that
// couldn't be asked (UnaskedError) is extension_unavailable at the object.
func Owned(path string, err error, fallback string) []Diagnostic {
	var down *UnaskedError
	if errors.As(err, &down) {
		return []Diagnostic{{path, ExtensionUnavailable, down.Error()}}
	}
	ds := extension.ConfigDiagnostics(err)
	if len(ds) == 0 {
		return []Diagnostic{{path, "invalid_config", fallback}}
	}
	out := make([]Diagnostic, len(ds))
	for i, d := range ds {
		out[i] = Diagnostic{path + d.Path, d.Code, d.Message}
	}
	return out
}

// withGrant are Owned's diagnostics for the config of binding p refused
// with its grant k applied. The grant replaces only the top-level fields
// it sets, so a diagnostic about one of those is at the grant's config,
// and any other at the binding's own config, where the field is. Each
// message names the grant.
func withGrant(p string, k int, g Grant, err error, fallback string) []Diagnostic {
	grantPath := fmt.Sprintf("%s/grants/%d/config", p, k)
	ds := extension.ConfigDiagnostics(err)
	if len(ds) == 0 || errors.As(err, new(*UnaskedError)) {
		return Owned(grantPath, err, fallback)
	}
	var set map[string]json.RawMessage
	_ = json.Unmarshal(g.Config, &set)
	out := make([]Diagnostic, len(ds))
	for i, d := range ds {
		path := grantPath + d.Path
		if first, _, _ := strings.Cut(strings.TrimPrefix(d.Path, "/"), "/"); d.Path != "" {
			if _, ok := set[strings.NewReplacer("~1", "/", "~0", "~").Replace(first)]; !ok {
				path = p + "/config" + d.Path
			}
		}
		out[i] = Diagnostic{path, d.Code, fmt.Sprintf("with grant %s applied: %s", g.Name, d.Message)}
	}
	return out
}

// Validate runs parse → defaults → scope graph → inheritance → registration
// and owner checks → references/authorization → capabilities, returning every
// independent diagnostic as *ValidationError.
func Validate(data []byte, reg Registry) (*Snapshot, error) {
	doc, err := Parse(data)
	if err != nil {
		return nil, err
	}
	return ValidateDocument(doc, reg)
}
func ValidateDocument(doc *Document, reg Registry) (*Snapshot, error) {
	return validateDocument(doc, reg, policyMode{})
}

func validateDocument(doc *Document, reg Registry, mode policyMode) (*Snapshot, error) {
	v := &validator{doc: doc, reg: reg, mode: mode, connections: map[string]bool{}, index: map[string]int{},
		state: map[string]*effective{}, visiting: map[string]bool{}, broken: map[string]bool{}}
	for i, c := range doc.Connections {
		p := ptr("connections", i)
		if v.connections[c.ID] {
			v.fail(p+"/id", "duplicate_id", "connection id is already defined; use a unique id")
		}
		v.connections[c.ID] = true
		check, ok := reg.Connections[c.Type]
		if !ok {
			v.fail(p+"/type", "unknown_registration", "connection type is not registered; use a registered type"+registeredNames(reg.Connections, c.Type))
		} else if check != nil {
			v.owned(p+"/config", check(c.Config), "connection config rejected by its registered owner; fix it against the owner schema")
		}
	}
	for i, s := range doc.Scopes {
		if _, ok := v.index[s.ID]; ok {
			v.fail(ptr("scopes", i)+"/id", "duplicate_id", "scope id is already defined; use a unique id")
			continue
		}
		v.index[s.ID] = i
	}
	for i, s := range doc.Scopes {
		for j, x := range s.Extensions {
			for _, at := range x.nulls {
				if field, _, inside := strings.Cut(at, "/"); !inside || !slices.Contains(reg.Extensions[x.Type].Verbatim, field) {
					v.diags = append(v.diags, nullValue(fmt.Sprintf("scopes/%d/extensions/%d/config/%s", i, j, at)))
				}
			}
		}
	}
	v.containEntries()
	v.declareEntryOperations()
	for _, s := range doc.Scopes {
		v.resolve(s.ID)
	}
	for i, b := range doc.Settings.Budgets {
		if _, ok := v.index[b.Scope]; b.Scope != "" && !ok {
			v.fail(ptr("settings/budgets", i)+"/scope", "unknown_scope", "budget names a scope that is not defined; use a scope id")
		}
		v.settingBinding(ptr("settings/budgets", i), b.Binding, b.Scope, b.Scope == "" || b.IncludeChildren)
	}
	for i, f := range doc.Settings.StartFirst {
		if _, ok := v.index[f.Scope]; f.Scope != "" && !ok {
			v.fail(ptr("settings/start_first", i)+"/scope", "unknown_scope", "start_first names a scope that is not defined; use a scope id")
		}
		v.settingBinding(ptr("settings/start_first", i), f.Binding, f.Scope, true)
	}
	v.submittedIncludes()
	v.tunnel(doc.Settings.Webhooks.Tunnel)
	v.backupDestinations(doc.Settings.Backup.Destinations)
	v.secretSchemes()
	v.secretStore(doc.Settings.SecretStore)
	for _, name := range slices.Sorted(maps.Keys(doc.Settings.Extensions)) {
		v.checkPassEnv(ptr("settings/extensions", name)+"/pass_env", doc.Settings.Extensions[name].PassEnv)
	}
	v.policy()
	if len(v.diags) > 0 {
		return nil, invalid(v.diags, v.unasked...)
	}
	s := v.snapshot()
	reg.Policy.clamp(s)
	return s, nil
}

// settingBinding refuses a setting at path that is for the turns of a binding
// no scope it covers has: it would do nothing. It covers scope and, with below,
// the scopes below it; every scope when that is "".
func (v *validator) settingBinding(path, binding, scope string, below bool) {
	if binding == "" || v.spares(path) {
		return
	}
	if _, ok := v.index[scope]; scope != "" && !ok {
		return // unknown_scope says what is wrong
	}
	for id, e := range v.state {
		if _, ok := e.bindings.byName[binding]; ok && (scope == "" || id == scope || below && v.within(id, scope)) {
			return
		}
	}
	where := "no scope has"
	if scope != "" {
		where = "scope " + scope + " doesn't have"
		if below {
			where = "neither scope " + scope + " nor one below it has"
		}
	}
	v.fail(path+"/binding", "unknown_binding", where+" a binding of this name; use a binding's name")
}

// within reports whether scope id is below scope above.
func (v *validator) within(id, above string) bool {
	for seen := 0; id != "" && seen <= len(v.doc.Scopes); seen++ {
		i, ok := v.index[id]
		if !ok {
			return false
		}
		if id = v.doc.Scopes[i].Parent; id == above {
			return true
		}
	}
	return false
}

// containEntries gives each ingress entry that names no scope in its config the
// one it is in, the only one it may name, so what its extension checks, and
// what is stored, always has it.
func (v *validator) containEntries() {
	for i := range v.doc.Scopes {
		sc := &v.doc.Scopes[i]
		for j := range sc.Extensions {
			x := &sc.Extensions[j]
			if x.Disabled || !v.reg.Extensions[x.Type].Ingress {
				continue
			}
			var c map[string]json.RawMessage
			if json.Unmarshal(x.Config, &c) != nil || c == nil {
				continue
			}
			if _, ok := c["scope"]; ok {
				continue
			}
			c["scope"], _ = json.Marshal(sc.ID)
			x.Config = canonical(c)
		}
	}
}

// inheritable are a parent's extension entries as its child takes them. An
// ingress entry brings its source's events to the scope it is in, and would
// bring them twice if a child had it too, so it stays with its scope. A child
// can still name it, to disable it or to put its own in its place.
func (v *validator) inheritable(entries slots[Extension]) slots[Extension] {
	out := entries.clone()
	for name, s := range out.byName {
		if v.reg.Extensions[s.value.Type].Ingress {
			s.disabled = true
			out.byName[name] = s
		}
	}
	return out
}

// resolve returns nil for cyclic scopes or descendants of a cycle.
func (v *validator) resolve(id string) *effective {
	if e, ok := v.state[id]; ok || v.broken[id] {
		return e
	}
	i := v.index[id]
	sc, path := v.doc.Scopes[i], ptr("scopes", i)
	if v.visiting[id] {
		v.fail(path+"/parent", "scope_cycle", "scope parents form a cycle; choose an acyclic parent")
		v.broken[id] = true
		return nil
	}
	var parent *effective
	if sc.Parent != "" {
		if _, ok := v.index[sc.Parent]; !ok {
			v.fail(path+"/parent", "unknown_scope", "parent scope is not defined; define it or remove the parent")
		} else {
			v.visiting[id] = true
			parent = v.resolve(sc.Parent)
			delete(v.visiting, id)
			if parent == nil {
				v.broken[id] = true
				return nil
			}
		}
	}
	e := &effective{enabled: true, concurrency: v.doc.Settings.Concurrency, admission: v.doc.Settings.AdmissionLimit,
		auth: Authorization{Connections: []string{}, Operations: []string{}, ReadScopes: []string{}, FileScopes: []string{}}, refs: map[string]string{}}
	if v.reg.Policy.RequiresIsolation() {
		e.auth.Isolation = IsolationRequired
	}
	if parent != nil {
		e = &effective{parent.enabled, parent.concurrency, parent.finishing, parent.admission, parent.finishFirst, parent.auth, parent.isolationScope, maps.Clone(parent.refs),
			parent.bindings.clone(), parent.routes.clone(), v.inheritable(parent.extensions), nil, nil}
	}
	e.enabled = e.enabled && sc.Enabled
	e.finishFirst = e.finishFirst || sc.FinishFirst
	if a := sc.Authorization; a != nil {
		categories := []struct {
			key                string
			requested, current []string
			known              func(string) bool
		}{
			{"connections", a.Connections, e.auth.Connections, func(s string) bool { return v.connections[s] }},
			{"read_scopes", a.ReadScopes, e.auth.ReadScopes, func(s string) bool { _, ok := v.index[s]; return ok }},
			{"file_scopes", a.FileScopes, e.auth.FileScopes, func(s string) bool { _, ok := v.index[s]; return ok }},
			{"work_kinds", a.WorkKinds, e.auth.WorkKinds, func(string) bool { return true }},
		}
		for _, c := range categories {
			p := path + "/authorization/" + c.key
			if parent != nil && !subset(c.requested, c.current) {
				v.fail(p, "authority_widening", "child authorization must be a subset of the parent's effective "+c.key)
			}
			if unknown := missing(c.requested, c.known); len(unknown) > 0 {
				v.fail(p, "unknown_reference", "authorization names an undefined or unregistered "+c.key+" entry: "+strings.Join(unknown, ", "))
			}
		}
		var ceiling []string
		if parent != nil {
			ceiling = e.auth.Operations
		}
		ops := v.resolveOperations(a.Operations, ceiling, path+"/authorization/operations", "authority_widening",
			"child authorization must be a subset of the parent's effective operations")
		inherited := e.auth.Isolation
		e.auth = *a
		e.auth.Operations = ops
		// The requirement is a restriction, not a grant: an authorization
		// that doesn't restate it still has it, so no descendant drops it.
		if inherited != "" {
			e.auth.Isolation = inherited
		}
	}
	if e.isolationScope == "" && e.auth.Isolation != "" {
		e.isolationScope = id
	}
	if l := sc.Limits.Concurrency; l > 0 {
		if l > e.concurrency {
			v.fail(path+"/limits/concurrency", "limit_widening", "scope limits may only narrow ancestors")
		} else if most := e.concurrency + e.finishing; l+sc.Limits.FinishingSlots > most {
			v.fail(path+"/limits/finishing_slots", "limit_widening", fmt.Sprintf("concurrency and finishing_slots together may be at most %d, what the parent (or settings.concurrency) allows", most))
		}
		e.concurrency, e.finishing = min(l, e.concurrency), sc.Limits.FinishingSlots
	} else if sc.Limits.FinishingSlots > 0 {
		v.fail(path+"/limits/finishing_slots", "missing_field", "finishing_slots adds to the scope's own concurrency; set limits.concurrency beside it")
	}
	// admission_limit has no default: unset (zero) is no cap, and a scope
	// may set one where no ancestor does.
	if l := sc.Limits.AdmissionLimit; l > 0 {
		if e.admission > 0 && l > e.admission {
			v.fail(path+"/limits/admission_limit", "limit_widening", "scope limits may only narrow ancestors")
		}
		if e.admission == 0 || l < e.admission {
			e.admission = l
		}
	}
	for k, ref := range sc.SecretRefs {
		if ref == "" {
			delete(e.refs, k)
		} else {
			e.refs[k] = ref
		}
	}
	names := map[string]bool{}
	entry := func(category string, j int, name string, disabled bool, exists bool) {
		p := fmt.Sprintf("%s/%s/%d", path, category, j)
		if names[category+"\x00"+name] {
			v.fail(p+"/name", "duplicate_name", "entry name is repeated in this scope; keep one")
		}
		names[category+"\x00"+name] = true
		if disabled && !exists {
			v.fail(p, "unknown_disabled_entry", "tombstone names no inherited entry; remove it")
		}
	}
	for j, b := range sc.Bindings {
		_, exists := e.bindings.byName[b.Name]
		entry("bindings", j, b.Name, b.Disabled, exists)
		e.bindings.put(b.Name, slot[Binding]{b.Binding, b.Disabled, i, j})
	}
	for j, r := range sc.Routes {
		_, exists := e.routes.byName[r.Name]
		entry("routes", j, r.Name, r.Disabled, exists)
		e.routes.put(r.Name, slot[Route]{r.Route, r.Disabled, i, j})
	}
	for j, x := range sc.Extensions {
		_, exists := e.extensions.byName[x.Name]
		entry("extensions", j, x.Name, x.Disabled, exists)
		e.extensions.put(x.Name, slot[Extension]{x.Extension, x.Disabled, i, j})
	}
	v.check(i, sc.ID, e)
	v.state[id] = e
	return e
}

// routedKind reports whether an enabled route of e binds child Work of kind
// (Registry.HandlerWorkKinds), or may: its handler couldn't be asked.
func (v *validator) routedKind(e *effective, kind string) bool {
	for _, name := range e.routes.names {
		if s := e.routes.byName[name]; !s.disabled {
			if _, ok := RoutedWorkKind(v.reg, s.value, kind); ok || v.reg.HandlerWorkKindsUnasked[s.value.Handler] {
				return true
			}
		}
	}
	return false
}

// RoutedWorkKind is kind as route binds it, with its description, when the
// route's handler binds child Work of that kind (Registry.HandlerWorkKinds).
func RoutedWorkKind(reg Registry, route Route, kind string) (extension.WorkKind, bool) {
	kinds := reg.HandlerWorkKinds[route.Handler]
	if kinds == nil {
		return extension.WorkKind{}, false
	}
	for _, k := range kinds(route.Config) {
		if k.Kind == kind {
			return k, true
		}
	}
	return extension.WorkKind{}, false
}

// check revalidates every effective entry. Context-free registration checks run
// only where an entry is declared; inherited entries resolve against this
// scope's ceiling, secrets and bindings.
func (v *validator) check(i int, scopeID string, e *effective) {
	at := func(category, name string, s int, j int) (string, bool) {
		if s == i {
			return fmt.Sprintf("scopes/%d/%s/%d", i, category, j), true
		}
		return ptr(fmt.Sprintf("scopes/%d/%s", i, category), name), false
	}
	secrets := func(names []string) bool {
		return all(names, func(n string) bool { return e.refs[n] != "" })
	}
	e.entryOps = nil
	for _, name := range e.extensions.names {
		if s := e.extensions.byName[name]; !s.disabled {
			e.entryOps = append(e.entryOps, v.slotOps[[2]int{s.scope, s.index}]...)
		}
	}
	slices.Sort(e.entryOps)
	e.entryOps = slices.Compact(e.entryOps)
	for _, name := range e.bindings.names {
		s := e.bindings.byName[name]
		if s.disabled {
			continue
		}
		b := s.value
		p, own := at("bindings", name, s.scope, s.index)
		if own {
			v.registration(p, b)
		}
		v.isolated(p, scopeID, e, b)
		resolved := b
		resolved.Playbook, resolved.PlaybookOperations = v.playbook(b)
		resolved.Operations = v.resolveOperations(b.Operations, e.auth.Operations, p+"/operations", "operation_denied",
			"binding operations must be registered and within the scope authorization")
		resolved.Operations = v.inEffect(e, b.Operations, resolved.Operations, p+"/operations")
		resolved.Grants = slices.Clone(b.Grants)
		for k, g := range b.Grants {
			gp := fmt.Sprintf("%s/grants/%d/operations", p, k)
			resolved.Grants[k].Operations = v.resolveOperations(g.Operations, e.auth.Operations, gp, "operation_denied",
				"grant operations must be registered and within the scope authorization")
			resolved.Grants[k].Operations = v.inEffect(e, g.Operations, resolved.Grants[k].Operations, gp)
		}
		if e.resolved == nil {
			e.resolved = map[string]Binding{}
		}
		e.resolved[name] = resolved
		if !secrets(b.SecretNames) {
			v.fail(p+"/secret_names", "unknown_secret", "selected secret name has no effective reference in this scope")
		}
		for k, g := range b.Grants {
			if !secrets(g.SecretNames) {
				v.fail(fmt.Sprintf("%s/grants/%d/secret_names", p, k), "unknown_secret", "selected secret name has no effective reference in this scope")
			}
		}
		if b.Connection != "" && !slices.Contains(e.auth.Connections, b.Connection) {
			v.fail(p+"/connection", "connection_denied", "connection is not granted by the scope authorization")
		}
		if id := b.Container.ConnectionID(); id != "" && !slices.Contains(e.auth.Connections, id) {
			v.fail(p+"/container/config/connection", "connection_denied", "connection is not granted by the scope authorization")
		}
		for k, kind := range b.WorkKinds {
			if !slices.Contains(e.auth.WorkKinds, kind) {
				v.fail(fmt.Sprintf("%s/work_kinds/%d", p, k), "work_kind_denied", "kind is not in the scope authorization's work_kinds; add it there or remove it here")
			}
		}
		if len(b.WorkKinds) > 0 && !resolved.Operation("create_work") {
			v.fail(p+"/work_kinds", "work_kinds_unused", "the binding names work_kinds but isn't granted create_work; add create_work to its operations")
		}
	}
	for _, name := range e.routes.names {
		s := e.routes.byName[name]
		if s.disabled {
			continue
		}
		r := s.value
		p, own := at("routes", name, s.scope, s.index)
		if own && !v.reg.Handlers[r.Handler] {
			v.fail(p+"/handler", "unknown_registration", "route handler is not registered; use a registered handler"+registeredNames(v.reg.Handlers, r.Handler))
		} else if check := v.reg.HandlerConfig[r.Handler]; own && check != nil {
			v.owned(p+"/config", check(r.Config), "route config rejected by its registered handler; fix it against the handler's documented config")
		}
		b, ok := e.bindings.byName[r.Binding]
		if !ok || b.disabled {
			v.fail(p+"/binding", "missing_binding", "route binding is missing or disabled in this scope; bind an enabled binding")
			continue
		}
		if check := v.reg.HandlerBinding[r.Handler]; check != nil {
			// The handler judges what the binding asks for, toolsets
			// expanded but not narrowed to the scope's grant, so a binding
			// is refused for what it names even where the ceiling would
			// take it away.
			rb := b.value
			rb.Operations = ResolveOperations(rb.Operations, v.reg, nil)
			rb.Grants = slices.Clone(rb.Grants)
			for k := range rb.Grants {
				rb.Grants[k].Operations = ResolveOperations(rb.Grants[k].Operations, v.reg, nil)
			}
			var caps domain.Capabilities
			if exec, ok := v.reg.Executors[rb.Executor]; ok {
				caps = exec.Capabilities()
			}
			if err := check(extension.RouteBinding{Executor: rb.Executor, Capabilities: caps, Operations: rb.Operations, Config: rb.Config, Grants: rb.domainGrants()}); err != nil {
				v.refused(p+"/binding", "binding_refused", fmt.Errorf("route handler %s refuses this binding: %w. Change the binding (its executor, operations, grants or config) to meet that, or route to a handler that accepts it", r.Handler, err))
			}
		}
		exec, ok := v.reg.Executors[b.value.Executor]
		if !ok {
			continue
		}
		c, req := exec.Capabilities(), b.value.Requires
		// An explicit binding requirement already fails at the binding.
		if r.ActivePolicy == "inject" && !c.Inject && !req.Inject || r.ActivePolicy == "interrupt" && !c.Interrupt && !req.Interrupt {
			if r.UnsupportedFallback == "" {
				v.fail(p+"/active_policy", "unsupported_policy", fmt.Sprintf("executor %s has no %s; set unsupported_fallback to queue or drop, or bind a capable executor", b.value.Executor, r.ActivePolicy))
			}
		}
	}
	// After the routes, whose validation tells the host what an installed
	// handler's route binds (Registry.HandlerWorkKinds).
	for _, name := range e.bindings.names {
		s := e.bindings.byName[name]
		if s.disabled {
			continue
		}
		p, _ := at("bindings", name, s.scope, s.index)
		for k, kind := range s.value.WorkKinds {
			if !v.routedKind(e, kind) {
				v.fail(fmt.Sprintf("%s/work_kinds/%d", p, k), "work_kind_unrouted", "no enabled route in this scope binds child Work of this kind, so it would never run; add a work route that lists it or remove it here")
			}
		}
	}
	for _, name := range e.extensions.names {
		s := e.extensions.byName[name]
		if s.disabled {
			continue
		}
		x := s.value
		p, own := at("extensions", name, s.scope, s.index)
		t, registered := v.reg.Extensions[x.Type]
		if own && !registered {
			v.fail(p+"/type", "unknown_registration", "extension type is not registered; use a registered type"+registeredNames(v.reg.Extensions, x.Type))
		} else if err, early := v.entryChecked[p]; own && early {
			v.owned(p+"/config", err, "extension config rejected by its registered owner; fix it against the owner schema")
		} else if own && t.Validate != nil {
			v.owned(p+"/config", t.Validate(x.Config, x.SecretNames), "extension config rejected by its registered owner; fix it against the owner schema")
		}
		if x.Connection != "" && !slices.Contains(e.auth.Connections, x.Connection) {
			v.fail(p+"/connection", "connection_denied", "connection is not granted by the scope authorization")
		}
		if own && registered {
			v.entrySandbox(p, x, t)
			v.references(p, v.doc.Scopes[i].Source, x, t)
			v.entryConnection(p, x, t)
		}
		// For most types the check is newer than their configs. The scope that
		// lacks the binding answers for it, which may inherit the entry.
		if registered && t.Bindings != nil && !v.spares(ptr("scopes", i)+"/") {
			var missing []string
			for _, name := range t.Bindings(x.Config) {
				if b, ok := e.bindings.byName[name]; (!ok || b.disabled) && !slices.Contains(missing, name) {
					missing = append(missing, name)
				}
			}
			if len(missing) > 0 {
				v.fail(p+"/config", "missing_binding", "config names a binding this scope has no enabled binding of: "+strings.Join(missing, ", ")+"; name a binding of the scope, or enable it")
			}
		}
		if !secrets(x.SecretNames) {
			v.fail(p+"/secret_names", "unknown_secret", "selected secret name has no effective reference in this scope")
		}
		if own && registered && t.Ingress {
			var target struct {
				Scope string `json:"scope"`
			}
			if json.Unmarshal(x.Config, &target) != nil || target.Scope != scopeID {
				v.fail(p+"/config/scope", "ingress_target_mismatch", "an entry that brings events in brings them to the scope it is in: name that scope, or leave scope out")
			}
		}
	}
}

// isolated refuses a binding that would run unconfined in a scope whose
// authorization requires isolation: one with neither a sandbox nor a
// container, whose executor doesn't declare that it runs no process the
// agent controls. An unregistered executor declares nothing, so it is
// refused too. The binding's grants run under the binding's own sandbox or
// container, so checking it covers them.
func (v *validator) isolated(p, scopeID string, e *effective, b Binding) {
	if e.auth.Isolation == "" || b.Sandbox != nil || b.Container != nil {
		return
	}
	if exec, ok := v.reg.Executors[b.Executor]; ok && exec.Capabilities().NoProcess {
		return
	}
	if v.reg.Policy.RequiresIsolation() {
		v.fail(p, PolicyDenied, fmt.Sprintf("the daemon's policy requires every binding to run in a sandbox or container, and executor %s runs processes; add a sandbox or container to the binding, or disable it in scope %s", b.Executor, scopeID))
		return
	}
	inherited := ""
	if e.isolationScope != scopeID {
		inherited = ", which scope " + scopeID + " inherits,"
	}
	v.fail(p, "isolation_required", fmt.Sprintf("scope %s requires every binding to run in a sandbox or container (its authorization.isolation)%s and executor %s runs processes; add a sandbox or container to the binding, or disable it in scope %s", e.isolationScope, inherited, b.Executor, scopeID))
}

// registration performs context-free executor, capability and resource checks.
func (v *validator) registration(p string, b Binding) {
	v.passEnv(p, b)
	if r := b.Requires; r.Workspace && b.Resource == nil {
		v.fail(p+"/resource", "resource_required", "workspace requires a bound resource provider; add resource or remove requires.workspace")
	}
	if b.Resource != nil && !v.reg.Resources[b.Resource.Provider] {
		v.fail(p+"/resource/provider", "unknown_registration", "resource provider is not registered; use a registered provider"+registeredNames(v.reg.Resources, b.Resource.Provider))
	} else if b.Resource != nil {
		if check := v.reg.ResourceConfig[b.Resource.Provider]; check != nil {
			v.owned(p+"/resource/config", check(b.Resource.Config), fmt.Sprintf("resource provider %s rejected this config; correct it against the provider's documented config", b.Resource.Provider))
		}
		if v.reg.InstancesOnly[b.Resource.Provider] {
			v.fail(p+"/resource/provider", "no_workspace", fmt.Sprintf("resource provider %s makes no workspace; grant it in resources instead", b.Resource.Provider))
		}
	}
	v.resourceGrants(p, b)
	for _, name := range slices.Sorted(maps.Keys(b.Access)) {
		at := ptr(p+"/access", name)
		if check, ok := v.reg.Access[name]; !ok {
			v.fail(at, "unknown_registration", "no extension of this name holds a binding to its access, so nothing would enforce this; use the name of one that does"+registeredNames(v.reg.Access, name))
		} else {
			v.owned(at, check(b.Access[name]), fmt.Sprintf("extension %s rejected this access; correct it against the extension's documented config", name))
		}
	}
	exec, ok := v.reg.Executors[b.Executor]
	if !ok {
		v.fail(p+"/executor", "unknown_registration", "executor is not registered; use a registered executor"+registeredNames(v.reg.Executors, b.Executor))
		return
	}
	c, r := exec.Capabilities(), b.Requires
	for _, f := range []struct {
		key           string
		want, have    bool
		article, tail string
	}{
		{"interrupt", r.Interrupt, c.Interrupt, "an", " and set route unsupported_fallback=queue"},
		{"inject", r.Inject, c.Inject, "an", " and set route unsupported_fallback=queue"},
		{"resume", r.Resume, c.Resume, "a", ""},
		{"workspace", r.Workspace, c.Workspace, "a", ""},
	} {
		if f.want && !f.have {
			v.fail(p+"/requires/"+f.key, "unsupported_capability", fmt.Sprintf("executor %s has no %s; select %s %s executor or remove the requirement%s", b.Executor, f.key, f.article, f.key, f.tail))
		}
	}
	if b.Resource != nil && b.Resource.OnDemand {
		if !c.OnDemand {
			v.fail(p+"/resource/on_demand", "unsupported_capability", fmt.Sprintf("executor %s can't start a run before its workspace is made; select an executor that can (claude-code, codex, antigravity) or remove on_demand", b.Executor))
		}
		if !b.asks() {
			v.fail(p+"/operations", "on_demand_operation", "this binding's workspace is made only when a run asks for it with "+extension.AcquireResource+", which no run of it may call; add that to operations, or remove resource.on_demand")
		}
	}
	if len(b.Resources) > 0 && (c.Toolbelt == "" || c.Toolbelt == "none") {
		v.fail(p+"/resources", "unsupported_capability", fmt.Sprintf("executor %s has no toolbelt to ask for a resource with; select an executor that has one or remove resources", b.Executor))
	}
	if b.Sandbox != nil {
		if !c.Sandbox {
			v.fail(p+"/sandbox", "unsupported_capability", fmt.Sprintf("executor %s can't run in a sandbox; select an executor that can (shell, claude-code, codex, antigravity) or remove sandbox", b.Executor))
		}
		v.sandboxed(p, b)
	}
	if b.Container != nil {
		if b.Sandbox != nil {
			v.fail(p+"/container", "sandbox_conflict", "a binding declares sandbox or container, not both; remove one")
		}
		if !c.Container {
			v.fail(p+"/container", "unsupported_capability", fmt.Sprintf("executor %s can't run in a container; select an executor that can or remove container", b.Executor))
		}
		v.contained(p, b)
	}
	v.placed(p, b)
	if r.Toolbelt != "" && r.Toolbelt != c.Toolbelt {
		v.fail(p+"/requires/toolbelt", "unsupported_capability", fmt.Sprintf("executor %s uses toolbelt %s; select a matching executor or change requires.toolbelt", b.Executor, c.Toolbelt))
	}
	if err := extension.ValidateBinding(domain.Binding{Name: b.Name, Executor: b.Executor, Requires: r}, exec); errors.Is(err, extension.ErrInvalid) {
		v.fail(p+"/executor", "invalid_registration", "executor registration does not implement its advertised capabilities")
	}
	// Executor config is opaque to core and strictly checked by its owner.
	// Only the owner's diagnostics are echoed (owned), never its error text.
	if owner, ok := exec.(ConfigValidator); ok {
		if err := v.refusal(p, validateExecutorConfig(owner, b, b.Config, b.SecretNames)); err != nil {
			v.owned(p+"/config", err, fmt.Sprintf("executor %s rejected this binding config; correct it against the executor's documented config", b.Executor))
			return // a grant's config would fail the same way
		}
		// Each grant's config is checked as the binding a Work that takes
		// it alone runs.
		base := domain.Binding{Config: domain.Payload{Data: b.Config}, Grants: b.domainGrants()}
		for k, g := range b.Grants {
			granted, _ := base.Granted([]string{g.Name})
			if err := v.refusal(p, validateExecutorConfig(owner, b, granted.Config.Data, b.SecretNamesWith([]string{g.Name}))); err != nil {
				v.unasked.note(err)
				v.diags = append(v.diags, withGrant(p, k, g, err, fmt.Sprintf("executor %s rejected this binding config with the grant applied; correct it against the executor's documented config", b.Executor))...)
			}
		}
	}
}

// asks reports whether a run of the binding may ask for a resource to be made.
func (b Binding) asks() bool {
	return slices.Contains(b.Operations, extension.AcquireResource) || slices.ContainsFunc(b.Grants, func(g Grant) bool { return slices.Contains(g.Operations, extension.AcquireResource) })
}

// resourceGrants refuses a grant that lists no access, or one its provider
// doesn't declare: nothing is granted by default, and none implies another.
func (v *validator) resourceGrants(p string, b Binding) {
	for i, g := range b.Resources {
		p := ptr(p+"/resources", i)
		if !v.reg.Resources[g.Provider] {
			v.fail(p+"/provider", "unknown_registration", "resource provider is not registered; use a registered provider"+registeredNames(v.reg.Resources, g.Provider))
			continue
		}
		declared := v.reg.ResourceAccess[g.Provider]
		if len(declared) == 0 {
			v.fail(p+"/provider", "no_access", fmt.Sprintf("resource provider %s makes nothing a run can ask for while it keeps going; make it the binding's resource", g.Provider))
			continue
		}
		if check := v.reg.ResourceConfig[g.Provider]; check != nil {
			v.owned(p+"/config", check(g.Config), fmt.Sprintf("resource provider %s rejected this config; correct it against the provider's documented config", g.Provider))
		}
		names := make([]string, 0, len(declared))
		for _, a := range declared {
			names = append(names, a.Name)
		}
		if len(g.Access) == 0 {
			v.fail(p+"/access", "no_access", "the grant lists no access, so it grants nothing; list one or more of: "+strings.Join(names, ", "))
		}
		for k, name := range g.Access {
			if !slices.Contains(names, name) {
				v.fail(ptr(p+"/access", k), "unknown_access", fmt.Sprintf("resource provider %s has no access %s; use one of: %s", g.Provider, name, strings.Join(names, ", ")))
			}
		}
	}
	if len(b.Resources) > 0 && !b.asks() {
		v.fail(p+"/operations", "resources_operation", "a run has its resources made with "+extension.AcquireResource+", which no run of this binding may call; add that to operations, or remove resources")
	}
}

// passEnv fails closed on a pass_env name the host must never pass: a
// reserved one (domain.ReservedEnv), or one an env: secret reference in the
// document names, which only a binding's selected secrets may carry.
// The binding's resource's own pass_env follows the same rules.
func (v *validator) passEnv(p string, b Binding) {
	v.checkPassEnv(p+"/pass_env", b.PassEnv)
	if b.Resource != nil {
		v.checkPassEnv(p+"/resource/pass_env", b.Resource.PassEnv)
	}
	for i, g := range b.Resources {
		v.checkPassEnv(ptr(p+"/resources", i)+"/pass_env", g.PassEnv)
	}
}

// checkPassEnv applies the pass_env rules to one list of names at path, a
// binding's, its resource's or a package's (settings.extensions).
func (v *validator) checkPassEnv(path string, names []string) {
	refs := envSecretNames(v.doc)
	for i, name := range names {
		switch {
		case domain.ReservedEnv(name):
			v.fail(ptr(path, i), "pass_env_reserved", "OS_* and OPEN_CONDUIT_* variables are Open Conduit's own; remove it")
		case refs[name]:
			v.fail(ptr(path, i), "pass_env_secret", "an env: secret reference in this config names this variable; remove it from pass_env (a run gets a scope's secret through secret_names)")
		case !v.reg.Policy.AllowsPassEnv(name):
			v.fail(ptr(path, i), PolicyDenied, "the daemon's policy does not allow pass_env to name "+name+"; use one of: "+listed(v.reg.Policy.PassEnv))
		}
	}
}

// envSecretNames are the variables the document's env: secret references
// name, wherever it takes one.
func envSecretNames(doc *Document) map[string]bool {
	out := map[string]bool{}
	doc.eachSecretRef(func(_, ref string) {
		if name, ok := strings.CutPrefix(ref, "env:"); ok {
			out[name] = true
		}
	})
	return out
}

// eachSecretRef calls visit with every secret reference the document holds
// and the pointer it is at. A new setting that takes one is added here, so
// that no rule about references (the daemon's policy, pass_env) misses it.
func (d *Document) eachSecretRef(visit func(path, ref string)) {
	set := func(path string, refs map[string]string) {
		for name, ref := range refs {
			visit(ptr(path, name), ref)
		}
	}
	if ref := d.Settings.Backup.SigningKey; ref != "" {
		visit("settings/backup/signing_key", ref)
	}
	if f := d.Settings.Webhooks.Forwarder; f != nil {
		visit("settings/webhooks/forwarder/secret", f.Secret)
	}
	for i, c := range d.Connections {
		set(ptr("connections", i)+"/secret_refs", c.SecretRefs)
	}
	for i, s := range d.Scopes {
		set(ptr("scopes", i)+"/secret_refs", s.SecretRefs)
	}
}

// tunnel checks settings.webhooks.tunnel against the packages: its type is
// one a package declares, and that package accepts its config.
func (v *validator) tunnel(t *Tunnel) {
	if t == nil {
		return
	}
	const p = "settings/webhooks/tunnel"
	check, ok := v.reg.Tunnels[t.Provider]
	if !ok {
		v.fail(p+"/provider", "unknown_registration", "no installed or bundled package provides this tunnel type; install one, or use public_url for a static URL"+registeredNames(v.reg.Tunnels, t.Provider))
	} else if check != nil {
		v.owned(p+"/config", check(t.Config), fmt.Sprintf("tunnel %s rejected this config; correct it against the tunnel's documented config", t.Provider))
	}
}

// backupDestinations checks settings.backup.destinations against the
// packages: each type is one a package declares, which checks its config.
func (v *validator) backupDestinations(list []BackupDestination) {
	for i, d := range list {
		p := ptr("settings/backup/destinations", i)
		check, ok := v.reg.BackupDestinations[d.Type]
		if !ok {
			v.fail(p+"/type", "unknown_registration", "no installed or bundled package provides this backup destination type"+registeredNames(v.reg.BackupDestinations, d.Type))
		} else if check != nil {
			v.owned(p+"/config", check(d.Config), fmt.Sprintf("backup destination %s rejected this config; correct it against the destination's documented config", d.Type))
		}
	}
}

// secretStore checks settings.secret_store names a store the daemon can
// write to: the keyring, the file, or a writable scheme a package provides.
func (v *validator) secretStore(st SecretStoreSettings) {
	switch {
	case st.Scheme == "", st.Scheme == StoreKeyring, st.Scheme == StoreFile:
	case v.reg.WritableSecretSchemes[st.Scheme]:
		if check := v.reg.SecretStoreConfig[st.Scheme]; check != nil && !v.spares("settings/secret_store") {
			v.owned("settings/secret_store/config", check(st.Config), "the store of this scheme refuses this config; correct it against the store's documented config")
		}
	case v.reg.SecretSchemes[st.Scheme] != "":
		v.fail("settings/secret_store/scheme", "invalid_value", "the package that provides this scheme only reads it; name keyring, file or a scheme a package stores")
	default:
		v.fail("settings/secret_store/scheme", "unknown_registration", "name keyring, file or a scheme an installed or bundled package stores"+registeredNames(v.reg.WritableSecretSchemes, st.Scheme))
	}
}

// sandboxed checks a binding that declares a sandbox: a registered provider
// that accepts its config, an executor config (alone and with each grant)
// the executor can run in a sandbox (not for a container, whose executor
// keeps its config in the Work's own home), and a resource that wouldn't give the sandboxed
// executor a workspace that writes through to the operator's own files (a
// git worktree, whose commits go through the main checkout's .git) or runs
// setup outside the sandbox.
func (v *validator) sandboxed(p string, b Binding) {
	if b.Sandbox != nil {
		check, ok := v.reg.Sandboxes[b.Sandbox.Provider]
		if !ok {
			v.fail(p+"/sandbox/provider", "unknown_registration", "sandbox provider is not registered; use a registered provider"+registeredNames(v.reg.Sandboxes, b.Sandbox.Provider))
		} else {
			var err error
			if check != nil {
				err = check(b.Sandbox.Config)
			}
			v.owned(p+"/sandbox/config", err, fmt.Sprintf("sandbox provider %s rejected this config; correct it against the provider's documented config", b.Sandbox.Provider))
			if short := v.reg.SandboxShortfall[b.Sandbox.Provider]; short != nil && err == nil && !v.spares(p) {
				v.launchNeeds(b, func(needs extension.SandboxNeeds) []string { return short(b.Sandbox.Config, needs) }, func(need, with string) {
					v.fail(p+"/sandbox/config", "sandbox_grant", fmt.Sprintf("this binding's sandbox doesn't allow %q, which executor %s needs at every launch%s, so every run would fail with sandbox_denied; add it to the policy", need, b.Executor, with))
				})
			}
		}
	}
	if owner, ok := v.reg.Executors[b.Executor].(SandboxChecker); ok && b.Container == nil {
		err := owner.SandboxConfig(b.Config)
		if err != nil {
			v.fail(p+"/config", "sandbox_config", err.Error())
		}
		base := domain.Binding{Config: domain.Payload{Data: b.Config}, Grants: b.domainGrants()}
		for k, g := range b.Grants {
			if err != nil {
				break
			}
			granted, _ := base.Granted([]string{g.Name})
			if err := owner.SandboxConfig(granted.Config.Data); err != nil {
				v.fail(fmt.Sprintf("%s/grants/%d/config", p, k), "sandbox_config", err.Error())
			}
		}
	}
	if b.Resource == nil {
		return
	}
	check := v.reg.ResourceSandbox[b.Resource.Provider]
	if check == nil {
		return
	}
	var mode string
	if m, ok := v.reg.Executors[b.Executor].(ResourceModer); ok {
		mode = m.ResourceMode(b.Config)
	}
	v.refused(p+"/resource/config", "sandbox_workspace", check(b.Resource.Config, mode))
}

// placed refuses a binding whose resource can only be made where its
// launch is placed when its container provider doesn't place launches.
func (v *validator) placed(p string, b Binding) {
	if b.Resource == nil {
		return
	}
	needs := v.reg.ResourceSite[b.Resource.Provider]
	if needs == nil || !needs(b.Resource.Config) {
		return
	}
	if b.Container != nil && v.reg.Placers[b.Container.Provider] {
		return
	}
	v.fail(p+"/resource/config", "site_required", "this workspace is made on the machine the run executes on, not on the host; give the binding a container whose provider places launches, or a resource config made on the host")
}

// contained checks a binding that declares a container: the shared config
// (an image pinned by digest, the grant), a registered provider that
// accepts its part, and the executor and workspace checks a sandbox gets.
func (v *validator) contained(p string, b Binding) {
	cfg, err := extension.ParseContainerConfig(b.Container.Config)
	if err != nil {
		v.owned(p+"/container/config", err, "container config rejected; fix it against the documented container config")
	} else {
		v.containerGrant(p, b, cfg)
	}
	check, ok := v.reg.Containers[b.Container.Provider]
	if !ok {
		v.fail(p+"/container/provider", "unknown_registration", "container provider is not registered; use a registered provider"+registeredNames(v.reg.Containers, b.Container.Provider))
	} else if check != nil && err == nil {
		// The provider reads its part out of the shared config, so of one
		// refused above it could only say the same again.
		v.owned(p+"/container/config", check(b.Container.Config), fmt.Sprintf("container provider %s rejected this config; correct it against the provider's documented config", b.Container.Provider))
	}
	v.containerConnection(p, b)
	if b.Sandbox == nil {
		v.sandboxed(p, b)
	}
}

// containerGrant refuses a container grant that could never satisfy what
// the binding's executor says every launch needs (extension.LaunchNeeder),
// with its config alone and with each grant applied: such a binding would
// fail every run with sandbox_denied before its executor started.
func (v *validator) containerGrant(p string, b Binding, cfg extension.ContainerConfig) {
	v.launchNeeds(b, func(needs extension.SandboxNeeds) []string { return extension.ContainerShortfall(cfg, needs) }, func(need, with string) {
		kind, what, _ := strings.Cut(need, " ")
		switch kind {
		case "host":
			v.fail(p+"/container/config/network/allow", "container_grant", fmt.Sprintf("this binding's container doesn't allow %s, which executor %s reaches at every launch%s, so every run would fail with sandbox_denied; add it to network.allow", what, b.Executor, with))
		case "write":
			v.fail(p+"/container/config/write", "container_grant", fmt.Sprintf("this binding's container doesn't grant write to %s, which executor %s writes at every launch%s, so every run would fail with sandbox_denied; add it to write", what, b.Executor, with))
		default:
			v.fail(p+"/container/config/read", "container_grant", fmt.Sprintf("this binding's container doesn't grant read of %s, which executor %s reads at every launch%s, so every run would fail with sandbox_denied; add it to read or write", what, b.Executor, with))
		}
	})
}

// launchNeeds reports, once each, what a confinement falls short of what the
// binding's executor says every launch needs (extension.LaunchNeeder), with
// its config alone and with each grant applied.
func (v *validator) launchNeeds(b Binding, short func(extension.SandboxNeeds) []string, fail func(need, with string)) {
	owner, ok := v.reg.Executors[b.Executor].(extension.LaunchNeeder)
	if !ok {
		return
	}
	seen := map[string]bool{}
	report := func(config json.RawMessage, grant string) {
		with := ""
		if grant != "" {
			with = " with grant " + grant + " applied"
		}
		for _, need := range short(extension.LaunchNeedsOf(owner, config, b.PassEnv)) {
			if !seen[need] {
				seen[need] = true
				fail(need, with)
			}
		}
	}
	report(b.Config, "")
	base := domain.Binding{Config: domain.Payload{Data: b.Config}, Grants: b.domainGrants()}
	for _, g := range b.Grants {
		granted, _ := base.Granted([]string{g.Name})
		report(granted.Config.Data, g.Name)
	}
}

// containerConnection refuses a container that names a connection its
// provider's package can't resolve: one of a type another package, or
// none, declares. Whether the scope grants it is checked with the scope.
func (v *validator) containerConnection(p string, b Binding) {
	id := b.Container.ConnectionID()
	if id == "" {
		return
	}
	for _, c := range v.doc.Connections {
		if c.ID != id {
			continue
		}
		owner := v.reg.ContainerOwners[b.Container.Provider]
		if owner == "" || v.reg.ConnectionOwners[c.Type] != owner {
			v.fail(p+"/container/config/connection", "connection_type", fmt.Sprintf("connection %s is of type %s, which container provider %s doesn't declare; name a connection of a type its package declares, or remove connection", id, c.Type, b.Container.Provider))
		}
		return
	}
	v.fail(p+"/container/config/connection", "unknown_connection", "no connection has this id; define it under connections or remove connection")
}

// entryConnection refuses an entry without a connection of the type its own
// needs: its extension could do nothing with it, and some would refuse the
// whole configuration for it, other scopes' entries included.
func (v *validator) entryConnection(p string, x Extension, t ExtensionType) {
	if t.Connection == "" || v.spares(p) {
		return
	}
	if x.Connection == "" {
		v.fail(p, "connection_required", "an entry of type "+x.Type+" needs a connection of type "+t.Connection+"; name one in its connection")
		return
	}
	for _, c := range v.doc.Connections {
		if c.ID == x.Connection && c.Type != t.Connection {
			v.fail(p+"/connection", "connection_type", "an entry of type "+x.Type+" needs a connection of type "+t.Connection+", and this one is of type "+c.Type)
		}
	}
}

// entrySandbox checks an extension entry's sandbox: only a type that
// declares one may have it, one that requires it must, and its provider
// must be registered and accept the policy.
func (v *validator) entrySandbox(p string, x Extension, t ExtensionType) {
	switch {
	case x.Sandbox == nil && t.Sandbox == "required":
		v.fail(p, "sandbox_required", "extension type "+x.Type+" runs processes for its entries that must be confined; add a sandbox with a registered provider")
	case x.Sandbox != nil && t.Sandbox == "":
		v.fail(p+"/sandbox", "unsupported_sandbox", "extension type "+x.Type+" runs nothing a sandbox would confine; remove sandbox")
	case x.Sandbox != nil:
		check, ok := v.reg.Sandboxes[x.Sandbox.Provider]
		if !ok {
			v.fail(p+"/sandbox/provider", "unknown_registration", "sandbox provider is not registered; use a registered provider"+registeredNames(v.reg.Sandboxes, x.Sandbox.Provider))
		} else if check != nil {
			v.owned(p+"/sandbox/config", check(x.Sandbox.Config), fmt.Sprintf("sandbox provider %s rejected this config; correct it against the provider's documented config", x.Sandbox.Provider))
		}
	}
}

// SandboxChecker is optionally implemented by an executor registration to
// refuse a binding config it can't run safely in a sandbox (B09). Its error
// is a fixed, secret-free reason, shown in the diagnostic.
type SandboxChecker interface {
	SandboxConfig(config json.RawMessage) error
}

// ResourceModer is optionally implemented by an executor registration to say
// which resource mode a binding config makes it request, "" for the
// resource config's default (extension.ResourceModer).
type ResourceModer = extension.ResourceModer

// ConfigValidator is optionally implemented by an executor registration to
// reject its binding config at load/apply time instead of at launch.
type ConfigValidator interface {
	ValidateConfig(config json.RawMessage, secretNames []string) error
}

// validateExecutorConfig has b's executor check config, one b runs with,
// knowing whether b has a resource when it asks to.
func validateExecutorConfig(owner ConfigValidator, b Binding, config json.RawMessage, secretNames []string) error {
	if r, ok := owner.(extension.ResourceConfigValidator); ok {
		return r.ValidateConfigWithResource(config, secretNames, b.Resource != nil)
	}
	return owner.ValidateConfig(config, secretNames)
}

func (v *validator) operation(op string) bool {
	return slices.Contains(Builtins, op) || slices.Contains(v.reg.Operations, op)
}

// unaskedOperation reports whether name could be an operation or toolset of an
// entry whose extension couldn't be asked what it declares.
func (v *validator) unaskedOperation(name string) bool {
	i := strings.LastIndexByte(name, '.')
	return i > 0 && v.unaskedEntries[name[:i]] && extension.EntryOperationSegment(name[i+1:])
}

// resolveOperations resolves an operations list as written (ResolveOperations)
// and reports what in it is wrong at path: an entry naming no registered
// operation or toolset (unknown_reference, so a typo never grants or fails
// to deny; one only an unasked extension could settle isn't reported), and
// an operation named outside ceiling (code, with message).
// A nil ceiling is the root's: every registered operation. A toolset is
// narrowed to the ceiling rather than refused, so a release that adds an
// operation to it never stops a config that grants the toolset from
// loading; doctor reports what that leaves out (GrantWarnings).
func (v *validator) resolveOperations(list, ceiling []string, path, code, message string) []string {
	var ops, toolsets []string
	for _, entry := range list {
		name, toolset, _ := grantEntry(entry)
		if v.unaskedOperation(name) {
			continue
		}
		if _, ok := v.reg.Toolsets[name]; toolset && !ok {
			toolsets = append(toolsets, entry)
		} else if !toolset && !v.operation(name) {
			ops = append(ops, entry)
		}
	}
	if len(ops) > 0 {
		v.fail(path, "unknown_reference", "operations name an unregistered operation: "+strings.Join(ops, ", ")+"; use a registered operation")
	}
	if len(toolsets) > 0 {
		name, _, _ := grantEntry(toolsets[0])
		v.fail(path, "unknown_reference", "operations name an unregistered toolset: "+strings.Join(toolsets, ", ")+
			"; name a registered toolset as @<name>"+registeredNames(v.reg.Toolsets, name))
	}
	if ceiling != nil {
		for _, entry := range list {
			if name, toolset, denied := grantEntry(entry); !toolset && !denied && v.operation(name) && !slices.Contains(ceiling, name) {
				v.fail(path, code, message)
				break
			}
		}
	}
	return ResolveOperations(list, v.reg, ceiling)
}

// declareEntryOperations asks the owner of each extension entry whose type
// declares operations which ones its config declares, before any operations
// list is resolved, and registers each for this validation as
// <owner>.<entry>.<name>, with the toolsets they join (an entry's name
// already has the form of a name segment, extension.EntryOperationSegment).
// It refuses a declaration the toolbelt couldn't register, and a name another operation, or another entry's different
// declaration, already has. Every declared entry counts, in any scope, so
// an authorization can grant what a descendant's entry declares; a
// binding is held to what its own scope has in effect (inEffect).
func (v *validator) declareEntryOperations() {
	var names []string
	toolsets := maps.Clone(v.reg.Toolsets)
	for i, sc := range v.doc.Scopes {
		for j, x := range sc.Extensions {
			t, ok := v.reg.Extensions[x.Type]
			if x.Disabled || !ok {
				continue
			}
			if t.OperationsUnasked {
				if v.unaskedEntries == nil {
					v.unaskedEntries = map[string]bool{}
				}
				v.unaskedEntries[t.Owner+"."+x.Name] = true
				continue
			}
			if t.Operations == nil {
				continue
			}
			p := fmt.Sprintf("scopes/%d/extensions/%d", i, j)
			var err error
			if t.Validate != nil {
				err = v.refusal(p, t.Validate(x.Config, x.SecretNames))
			}
			if v.entryChecked == nil {
				v.entryChecked, v.entryOps, v.slotOps = map[string]error{}, map[string]entryOperation{}, map[[2]int][]string{}
			}
			v.entryChecked[p] = err
			decls := t.Operations(x.Config)
			if err != nil || len(decls) == 0 {
				continue
			}
			for _, d := range decls {
				if extension.CheckEntryOperationDecl(d) != nil {
					v.fail(p+"/config", "invalid_operation", "the entry declares an operation whose name, toolset, summary, guidance or input schema the toolbelt can't register; fix it against the owner's documented config")
					continue
				}
				name := extension.EntryOperationName(t.Owner, x.Name, d.Name)
				if !extension.OperationName(name) {
					v.fail(p+"/config", "invalid_operation", "the entry declares an operation whose full name, <extension>.<entry>.<operation>, is longer than the toolbelt's 128 bytes; shorten the entry's name or the operation's")
					continue
				}
				if prev, ok := v.entryOps[name]; ok && !sameEntryOperation(prev.decl, d) {
					v.fail(p+"/config", "operation_conflict", "the entry declares "+name+" differently from the entry at "+prev.path+"; declare it the same in both, or give the entries different names")
					continue
				} else if !ok && v.operation(name) {
					v.fail(p+"/config", "operation_conflict", "the entry declares "+name+", which another operation already has; give the entry a different name")
					continue
				} else if !ok {
					v.entryOps[name] = entryOperation{owner: t.Owner, entry: x.Name, path: p, decl: d}
					names = append(names, name)
				}
				v.slotOps[[2]int{i, j}] = append(v.slotOps[[2]int{i, j}], name)
				if d.Toolset == "" {
					continue
				}
				ts := extension.EntryOperationName(t.Owner, x.Name, d.Toolset)
				if _, fixed := v.reg.Toolsets[ts]; fixed {
					v.fail(p+"/config", "operation_conflict", "the entry's operations join toolset "+ts+", which the extension already declares; give the entry a different name")
					continue
				}
				if toolsets == nil {
					toolsets = map[string]extension.Toolset{}
				}
				set := toolsets[ts]
				set.Name = ts
				if !slices.ContainsFunc(set.Operations, func(o extension.ToolsetOperation) bool { return o.Name == name }) {
					set.Operations = append(set.Operations, extension.ToolsetOperation{Name: name, Since: 1})
				}
				toolsets[ts] = set
			}
		}
	}
	if len(names) > 0 {
		v.reg.Operations = append(slices.Clone(v.reg.Operations), names...)
		v.reg.Toolsets = toolsets
	}
}

// sameEntryOperation reports whether two entries declare an operation the
// same way, so one registration serves both.
func sameEntryOperation(a, b extension.EntryOperationDecl) bool {
	return a.Name == b.Name && a.Kind == b.Kind && a.Summary == b.Summary && a.Guidance == b.Guidance && a.Toolset == b.Toolset && jsonEqual(a.Input, b.Input)
}

func jsonEqual(a, b json.RawMessage) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == len(b)
	}
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return string(a) == string(b)
	}
	ja, _ := json.Marshal(x)
	jb, _ := json.Marshal(y)
	return string(ja) == string(jb)
}

// inEffect is a binding's or grant's resolved operations less the entry
// operations no entry in effect in scope e declares, and refuses (at path)
// the list as written when it names one of those itself: an entry
// operation is granted only where its entry is. One a toolset brings is
// dropped instead, as a toolset is narrowed to the ceiling.
func (v *validator) inEffect(e *effective, list, resolved []string, path string) []string {
	if len(v.entryOps) == 0 {
		return resolved
	}
	missing := func(op string) bool {
		_, entry := v.entryOps[op]
		return entry && !slices.Contains(e.entryOps, op)
	}
	var named []string
	for _, item := range list {
		if name, toolset, denied := grantEntry(item); !toolset && !denied && missing(name) {
			named = append(named, name)
		}
	}
	if len(named) > 0 {
		v.fail(path, "operation_not_in_effect", "operations name entry operations no extension entry in effect in this scope declares: "+strings.Join(named, ", ")+"; add the entry to this scope or an ancestor, or remove them")
	}
	return slices.DeleteFunc(slices.Clone(resolved), missing)
}

// grantEntry splits an operations list entry into the name it grants or
// denies, whether that names a toolset and whether it is denied.
func grantEntry(entry string) (name string, toolset, denied bool) {
	entry, denied = strings.CutPrefix(entry, "!")
	name, toolset = strings.CutPrefix(entry, "@")
	return name, toolset, denied
}

// ResolveOperations resolves an operations list as written into operation
// names: the operations it names and those of the toolsets it names, less
// the ones it denies ("!op", or "!@toolset" for all of a toolset's). Only
// registered operations and builtins are granted, and only those in
// ceiling when it isn't nil: a toolset is narrowed to it. An unregistered
// toolset grants nothing. The result keeps the list's order, toolsets
// expanded in place, each operation once.
func ResolveOperations(list []string, reg Registry, ceiling []string) []string {
	known := func(op string) bool {
		return (slices.Contains(Builtins, op) || slices.Contains(reg.Operations, op)) && (ceiling == nil || slices.Contains(ceiling, op))
	}
	denied := map[string]bool{}
	for _, entry := range list {
		name, toolset, deny := grantEntry(entry)
		switch {
		case deny && toolset:
			for _, op := range reg.Toolsets[name].Names() {
				denied[op] = true
			}
		case deny:
			denied[name] = true
		}
	}
	out := []string{}
	add := func(op string) {
		if known(op) && !denied[op] && !slices.Contains(out, op) {
			out = append(out, op)
		}
	}
	for _, entry := range list {
		name, toolset, deny := grantEntry(entry)
		switch {
		case deny:
		case toolset:
			for _, op := range reg.Toolsets[name].Names() {
				add(op)
			}
		default:
			add(name)
		}
	}
	return out
}
func subset(a, b []string) bool { return all(a, func(s string) bool { return slices.Contains(b, s) }) }

// missing returns the entries of a that f does not know, in order.
func missing(a []string, f func(string) bool) []string {
	var out []string
	for _, s := range a {
		if !f(s) {
			out = append(out, s)
		}
	}
	return out
}

func all(a []string, f func(string) bool) bool {
	for _, s := range a {
		if !f(s) {
			return false
		}
	}
	return true
}

func (v *validator) snapshot() *Snapshot {
	normalized, hash := v.doc.Normalize()
	s := &Snapshot{Hash: hash, Normalized: normalized, Settings: v.doc.Settings, Scopes: map[domain.ID]*EffectiveScope{},
		redacted: canonical(v.doc.normalized(true))}
	s.Settings.RetryDelaysSeconds = slices.Clone(s.Settings.RetryDelaysSeconds)
	s.Settings.Budgets = slices.Clone(s.Settings.Budgets)
	s.Settings.StartFirst = slices.Clone(s.Settings.StartFirst)
	s.Settings.Backup.TrustKeys = slices.Clone(s.Settings.Backup.TrustKeys)
	s.Settings.Backup.Destinations = slices.Clone(s.Settings.Backup.Destinations)
	s.Settings.SecretStore.Config = slices.Clone(s.Settings.SecretStore.Config)
	s.Settings.Extensions = maps.Clone(s.Settings.Extensions)
	for _, c := range v.doc.Connections {
		refs := make(map[string]string, len(c.SecretRefs))
		for k, ref := range c.SecretRefs {
			refs[k] = ref
		}
		s.Connections = append(s.Connections, Connection{ID: c.ID, Type: c.Type, Config: slices.Clone(c.Config), SecretRefs: refs})
	}
	for _, sc := range v.doc.Scopes {
		e := v.state[sc.ID]
		id := domain.ID(sc.ID)
		s.Order = append(s.Order, id)
		s.Scopes[id] = &EffectiveScope{ID: id, ParentID: domain.ID(sc.Parent), Name: sc.Name, Enabled: e.enabled,
			Concurrency: e.concurrency, FinishingSlots: e.finishing, AdmissionLimit: e.admission, FinishFirst: e.finishFirst, Authorization: e.auth, IsolationScope: domain.ID(e.isolationScope),
			Bindings: e.activeBindings(), Routes: e.routes.active(), Extensions: e.extensions.active(), SecretRefs: e.refs, Source: sc.Source,
			EntryOperations: slices.Clone(e.entryOps), inherited: e.inherited(v.index[sc.ID])}
	}
	s.EntryOperations = v.registeredEntryOperations(s)
	s.Includes = v.doc.Submitted()
	s.FileHash = hash
	if file := *v.doc; len(s.Includes) > 0 {
		file.Scopes = nil
		for _, sc := range v.doc.Scopes {
			if !strings.HasPrefix(sc.Source, "submitted:") {
				file.Scopes = append(file.Scopes, sc)
			}
		}
		_, s.FileHash = file.Normalize()
	}
	return s
}

// submittedIncludes checks a document's submitted includes: unique names,
// each under a scope of the config file itself, and every submitted
// scope's include still declared.
func (v *validator) submittedIncludes() {
	names := map[string]bool{}
	for i, in := range v.doc.Includes {
		p := ptr("includes", i)
		if in.Name == "" {
			continue
		}
		if names[in.Name] {
			v.fail(p+"/name", "duplicate_value", "this include is already declared; name each include once")
		}
		names[in.Name] = true
		if k, ok := v.index[in.Parent]; !ok || v.doc.Scopes[k].Source != "" {
			v.fail(p+"/parent", "unknown_scope", "parent must be a scope defined in the config file itself")
		}
	}
	allows := map[string]IncludeAllow{}
	for _, in := range v.doc.Includes {
		if in.Name != "" {
			allows[in.Name] = in.Allow
		}
	}
	for i, sc := range v.doc.Scopes {
		name, ok := strings.CutPrefix(sc.Source, "submitted:")
		if !ok {
			continue
		}
		if !names[name] {
			v.fail(ptr("scopes", i)+"/source", "unknown_include", "this scope's submitted include is not declared")
			continue
		}
		v.submittedScope(ptr("scopes", i), sc, allows[name])
	}
}

// submittedScope holds a submitted scope to what its include allows: a
// binding it defines runs an allowed executor, an extension entry it
// declares is of an allowed type, and either selects only allowed secret
// names. Disabling an inherited one only narrows, so is always allowed.
func (v *validator) submittedScope(path string, sc ScopeConfig, allow IncludeAllow) {
	secrets := func(p string, names []string) {
		for m, n := range names {
			if !slices.Contains(allow.SecretNames, n) {
				v.fail(ptr(p+"/secret_names", m), "not_allowed", "the include doesn't let its fragments select this secret; ask the config file's owner to add it to the include's secret_names")
			}
		}
	}
	for k, b := range sc.Bindings {
		p := ptr(path+"/bindings", k)
		if b.Disabled {
			continue
		}
		if !slices.Contains(allow.Executors, b.Executor) {
			v.fail(p+"/executor", "not_allowed", "the include doesn't let its fragments define bindings for this executor; route to a binding the parent scope provides, or ask the config file's owner to add the executor to the include's executors")
		}
		secrets(p, b.SecretNames)
		for j, g := range b.Grants {
			secrets(fmt.Sprintf("%s/grants/%d", p, j), g.SecretNames)
		}
	}
	for k, x := range sc.Extensions {
		p := ptr(path+"/extensions", k)
		if x.Disabled {
			continue
		}
		if !slices.Contains(allow.ExtensionTypes, x.Type) {
			v.fail(p+"/type", "not_allowed", "the include doesn't let its fragments declare extension entries of this type; ask the config file's owner to add it to the include's extension_types")
		}
		secrets(p, x.SecretNames)
	}
}

// registeredEntryOperations are the entry operations in effect in the
// snapshot's enabled scopes, by owner, each with those scopes, sorted by
// name.
func (v *validator) registeredEntryOperations(s *Snapshot) map[string][]extension.EntryOperation {
	scopes := map[string][]domain.ID{}
	for _, id := range s.Order {
		if sc := s.Scopes[id]; sc.Enabled {
			for _, op := range sc.EntryOperations {
				scopes[op] = append(scopes[op], id)
			}
		}
	}
	var out map[string][]extension.EntryOperation
	for _, name := range slices.Sorted(maps.Keys(scopes)) {
		d := v.entryOps[name]
		if out == nil {
			out = map[string][]extension.EntryOperation{}
		}
		out[d.owner] = append(out[d.owner], extension.EntryOperation{Entry: d.entry, EntryOperationDecl: d.decl, Scopes: scopes[name]})
	}
	return out
}

// inherited are the scope's enabled entries that another scope than the one at
// index i declares.
func (e *effective) inherited(i int) map[scopeEntry]bool {
	out := map[scopeEntry]bool{}
	from := func(kind EntryKind, name string, disabled bool, scope int) {
		if !disabled && scope != i {
			out[scopeEntry{kind, name}] = true
		}
	}
	for name, s := range e.bindings.byName {
		from(KindBinding, name, s.disabled, s.scope)
	}
	for name, s := range e.routes.byName {
		from(KindRoute, name, s.disabled, s.scope)
	}
	for name, s := range e.extensions.byName {
		from(KindExtension, name, s.disabled, s.scope)
	}
	return out
}

// activeBindings are the scope's enabled bindings, in slot order, with their
// operations resolved.
func (e *effective) activeBindings() []Binding {
	var out []Binding
	for _, b := range e.bindings.active() {
		if r, ok := e.resolved[b.Name]; ok {
			b = r
		}
		out = append(out, b)
	}
	return out
}

func (s *Snapshot) Scope(id domain.ID) (*EffectiveScope, bool) {
	e, ok := s.Scopes[id]
	return e, ok
}

// Redacted is the normalized config with reference text replaced by
// "[redacted]"; names and false overlays are kept.
func (s *Snapshot) Redacted() json.RawMessage { return slices.Clone(s.redacted) }

// Binding returns an effective, non-tombstoned binding by name.
func (e *EffectiveScope) Binding(name string) (Binding, bool) {
	for _, b := range e.Bindings {
		if b.Name == name {
			return b, true
		}
	}
	return Binding{}, false
}

// BindingConnections are the connections of connTypes that the scope's
// bindings name and its authorization grants, in document order, each once.
// They are what a binding's connection makes available to the extension
// that owns its type.
func (s *Snapshot) BindingConnections(scope domain.ID, connTypes map[string]bool) []Connection {
	e, ok := s.Scopes[scope]
	if !ok {
		return nil
	}
	var out []Connection
	for _, c := range s.Connections {
		if !connTypes[c.Type] || !slices.Contains(e.Authorization.Connections, c.ID) {
			continue
		}
		if slices.ContainsFunc(e.Bindings, func(b Binding) bool { return b.Connection == c.ID }) {
			out = append(out, c)
		}
	}
	return out
}

// EntrySources are the sources the enabled scopes' entries would declare if s
// were applied, as the extensions that own them say (ExtensionType.Sources).
// An entry whose type doesn't say is left out. An extension that can't be
// asked is a *ValidationError, extension_unavailable, as it is when one can't
// be asked whether its entry is valid.
func (s *Snapshot) EntrySources(reg Registry) ([]extension.Source, error) {
	var out []extension.Source
	for _, id := range s.Order {
		scope := s.Scopes[id]
		if scope == nil || !scope.Enabled {
			continue
		}
		for _, x := range scope.Extensions {
			ask := reg.Extensions[x.Type].Sources
			if ask == nil {
				continue
			}
			sources, err := ask(s, id, x)
			var down *UnaskedError
			if errors.As(err, &down) {
				return nil, invalid([]Diagnostic{{"scopes", ExtensionUnavailable, down.Error()}}, down.Extension)
			}
			if err != nil {
				return nil, err
			}
			out = append(out, sources...)
		}
	}
	return out, nil
}

// ExtensionConnection returns connection id when an extension whose entry
// types are entryTypes, connection types connTypes and container provider
// types containerTypes may act as it in scope (B05): the connection is of
// one of connTypes and granted by the scope authorization, and one of the
// scope's entries of entryTypes names it; or one of its bindings names it
// and the extension has an entry in the scope or serves toolbelt
// operations (operations), which act as the binding's connection wherever
// its Work came from; or one of its bindings runs in a container of one of
// containerTypes whose config names it (extension.ContainerConfig.
// Connection). A package that only provides containers so resolves only
// what its containers name.
func (s *Snapshot) ExtensionConnection(scope domain.ID, id string, entryTypes, connTypes, containerTypes map[string]bool, operations bool) (Connection, bool) {
	e, ok := s.Scopes[scope]
	if !ok || id == "" || !slices.Contains(e.Authorization.Connections, id) {
		return Connection{}, false
	}
	entry := slices.ContainsFunc(e.Extensions, func(x Extension) bool { return entryTypes[x.Type] })
	named := slices.ContainsFunc(e.Extensions, func(x Extension) bool { return entryTypes[x.Type] && x.Connection == id })
	named = named || (entry || operations) && slices.ContainsFunc(e.Bindings, func(b Binding) bool { return b.Connection == id })
	contained := slices.ContainsFunc(e.Bindings, func(b Binding) bool {
		return b.Container != nil && containerTypes[b.Container.Provider] && b.Container.ConnectionID() == id
	})
	if !named && !contained {
		return Connection{}, false
	}
	for _, c := range s.Connections {
		if c.ID == id && connTypes[c.Type] {
			return c, true
		}
	}
	return Connection{}, false
}

// GrantedConnection returns connection id of connTypes when scope is
// enabled and its authorization grants it, whether or not an entry or a
// binding there uses it yet: the authority a setup probe reads through.
func (s *Snapshot) GrantedConnection(scope domain.ID, id string, connTypes map[string]bool) (Connection, bool) {
	e, ok := s.Scopes[scope]
	if !ok || !e.Enabled || id == "" || !slices.Contains(e.Authorization.Connections, id) {
		return Connection{}, false
	}
	for _, c := range s.Connections {
		if c.ID == id && connTypes[c.Type] {
			return c, true
		}
	}
	return Connection{}, false
}

// AuthorizeOperation is the current-ceiling check on every toolbelt call:
// authority only narrows from the pinned grant.
func (s *Snapshot) AuthorizeOperation(scope domain.ID, binding, operation string) error {
	e, ok := s.Scopes[scope]
	if !ok || !e.Enabled {
		return ErrDenied
	}
	b, ok := e.Binding(binding)
	if !ok || !b.Operation(operation) || !slices.Contains(e.Authorization.Operations, operation) {
		return ErrDenied
	}
	return nil
}

// AuthorizeWorkKind allows a binding to ask for child Work of kind: the
// binding names it in work_kinds and the scope authorization's work_kinds
// still has it.
func (s *Snapshot) AuthorizeWorkKind(scope domain.ID, binding, kind string) error {
	e, ok := s.Scopes[scope]
	if !ok || !e.Enabled {
		return ErrDenied
	}
	b, ok := e.Binding(binding)
	if !ok || !slices.Contains(e.Authorization.WorkKinds, kind) || !slices.Contains(b.WorkKinds, kind) {
		return ErrDenied
	}
	return nil
}

// AuthorizeRead allows the source scope itself or an enabled read_scopes grant.
func (s *Snapshot) AuthorizeRead(source, target domain.ID) error {
	src, ok := s.Scopes[source]
	if !ok || !src.Enabled {
		return ErrDenied
	}
	if source == target {
		return nil
	}
	dst, ok := s.Scopes[target]
	if !ok || !dst.Enabled || !slices.Contains(src.Authorization.ReadScopes, string(target)) {
		return ErrDenied
	}
	return nil
}

// AuthorizeFile allows the source scope itself or an enabled file_scopes
// grant: filing an issue in, or commenting on, another scope's tracker.
func (s *Snapshot) AuthorizeFile(source, target domain.ID) error {
	src, ok := s.Scopes[source]
	if !ok || !src.Enabled {
		return ErrDenied
	}
	if source == target {
		return nil
	}
	dst, ok := s.Scopes[target]
	if !ok || !dst.Enabled || !slices.Contains(src.Authorization.FileScopes, string(target)) {
		return ErrDenied
	}
	return nil
}

const (
	BindingSchema = "core.config.binding.v1"
	RouteSchema   = "core.config.route.v1"
	ScopeSchema   = "core.config.scope.v1"
)

type bindingMeta struct {
	Connection  string     `json:"connection,omitempty"`
	Operations  []string   `json:"operations"`
	SecretNames []string   `json:"secret_names"`
	Resource    *Resource  `json:"resource,omitempty"`
	Sandbox     *Sandbox   `json:"sandbox,omitempty"`
	Container   *Container `json:"container,omitempty"`

	Resources []ResourceGrant `json:"resources,omitempty"`
}
type routeMeta struct {
	UnsupportedFallback string `json:"unsupported_fallback,omitempty"`
	ErrorFallback       string `json:"error_fallback,omitempty"`
}

// ScopeMetadata is the opaque domain.Scope Config payload (ScopeSchema). It
// contains no secret reference text.
type ScopeMetadata struct {
	Enabled bool `json:"enabled"`
	Limits  struct {
		Concurrency    int `json:"concurrency"`
		FinishingSlots int `json:"finishing_slots,omitempty"`
		AdmissionLimit int `json:"admission_limit"`
	} `json:"limits"`
	FinishFirst   bool                   `json:"finish_first,omitempty"`
	Authorization Authorization          `json:"authorization"`
	Bindings      map[string]bindingMeta `json:"bindings"`
	Routes        map[string]routeMeta   `json:"routes"`
	Extensions    []Extension            `json:"extensions"`
}

// DomainScopes maps effective scopes onto domain.Scope in document order.
func (s *Snapshot) DomainScopes() []domain.Scope {
	out := make([]domain.Scope, 0, len(s.Order))
	for _, id := range s.Order {
		e := s.Scopes[id]
		meta := ScopeMetadata{Enabled: e.Enabled, FinishFirst: e.FinishFirst, Authorization: e.Authorization,
			Bindings: map[string]bindingMeta{}, Routes: map[string]routeMeta{}, Extensions: slices.Clone(e.Extensions)}
		meta.Limits.Concurrency, meta.Limits.FinishingSlots, meta.Limits.AdmissionLimit = e.Concurrency, e.FinishingSlots, e.AdmissionLimit
		if meta.Extensions == nil {
			meta.Extensions = []Extension{}
		}
		d := domain.Scope{ID: e.ID, Name: e.Name, ParentID: e.ParentID, SecretRefs: maps.Clone(e.SecretRefs)}
		for _, b := range e.Bindings {
			d.Bindings = append(d.Bindings, domain.Binding{Name: b.Name, Executor: b.Executor, Requires: b.Requires, TimeoutSeconds: b.TimeoutSeconds,
				Config: domain.Payload{Schema: BindingSchema, Data: slices.Clone(b.Config)}, PassEnv: slices.Clone(b.PassEnv), Grants: b.domainGrants()})
			meta.Bindings[b.Name] = bindingMeta{b.Connection, b.Operations, b.SecretNames, b.Resource, b.Sandbox, b.Container, b.Resources}
		}
		for _, r := range e.Routes {
			d.Routes = append(d.Routes, domain.Route{Name: r.Name, Handler: r.Handler, Binding: r.Binding,
				ActivePolicy: r.ActivePolicy, Config: domain.Payload{Schema: RouteSchema, Data: slices.Clone(r.Config)}})
			meta.Routes[r.Name] = routeMeta{r.UnsupportedFallback, r.ErrorFallback}
		}
		d.Config = domain.Payload{Schema: ScopeSchema, Data: canonical(meta)}
		out = append(out, d)
	}
	return out
}
