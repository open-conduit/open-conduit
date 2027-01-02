package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/tracker/playbooks"
	"github.com/open-conduit/open-conduit/protocol"
)

// A tracker (Linear, Jira) as an in-process extension, composed by the
// host through the public contract alone (#357). Each enabled scope's entry
// registers an ingress (webhook push on the listener when it names a
// webhook_secret, and reconcile), its route handler selects input, the
// projector converges claim/status labels, workflow transitions and marked
// comments, the tools join every generation's toolbelt, and a manage_webhook
// entry has its service webhook pointed at the public URL. Labels and
// transitions stay in the kit: nothing here is a tracker branch in the core.

// Kind is what one tracker type gives the kit: its type, validators and how
// an entry opens its service.
type Kind struct {
	// Type is the extension name, entry, connection and route type, and
	// event family and operation prefix.
	Type string
	// ValidateConnection and ValidateExtension check config at load.
	ValidateConnection func(json.RawMessage) error
	ValidateExtension  func(json.RawMessage, []string) error
	// Open builds an entry's settings and service from its connection's
	// config and its own; dryRun forces a dry projection. A *CodeError
	// names a fixed diagnostic.
	Open func(conn, entry json.RawMessage, secretNames []string, secrets SecretFunc, now func() time.Time, dryRun bool) (Settings, Service, error)
	// HookPermission is the service's error for a webhook it may not
	// manage, reported as hook_permission_denied.
	HookPermission error
	// Setup is the kind's `open-conduit init <type>` flow, nil for none.
	Setup extension.Setup
	// ConnectionFields describe the kind's connection config and
	// secret_refs, and EntryFields the entry config fields it adds to the
	// kit's own (EntryFields), for the operator's catalogue.
	ConnectionFields, EntryFields []protocol.FieldDecl
	// Authors are the service's kinds of author, which admit.authors names.
	Authors AuthorKinds
	// Attributes are the service's issues' own, which a route's match names.
	Attributes Attributes
	// RefFor is how a pull request's body refers to the issue so that the
	// service links the two (and maybe closes the issue).
	RefFor func(key string) string
}

// CodeError is a fixed, secret-free registration diagnostic.
type CodeError string

func (e CodeError) Error() string { return string(e) }

// source is one registered entry.
type source struct {
	name   string
	scope  domain.ID
	config json.RawMessage
	// connection is the ID of the one the entry was registered with.
	connection string
	settings   Settings
	service    Service
	ingress    *Ingress
	projector  *Projector
	// projection is the last projection pass's code, and cause why the pass
	// failed when that wasn't the tracker's answer (inproc.HostAnswer).
	projection, cause string
	// stale is that the applied config changes the entry in a way it takes
	// only at a restart.
	stale bool
}

// Extension is one tracker type's in-process extension.
type Extension struct {
	k     Kind
	h     inproc.Host
	tools *Tools

	mu      sync.Mutex
	sources map[string]*source // by namespace, the entries the applied config names
	failed  map[string]string  // registration failure code by namespace
	public  string
	hooks   Hooks
	codes   map[string]string
	next    int // the entry the next projection pass starts at
}

// NewExtension returns the extension of one tracker kind.
func NewExtension(k Kind) *Extension {
	return &Extension{k: k, sources: map[string]*source{}, failed: map[string]string{}, codes: map[string]string{}}
}

var (
	_ inproc.Typed      = (*Extension)(nil)
	_ inproc.Operator   = (*Extension)(nil)
	_ inproc.Declarer   = (*Extension)(nil)
	_ inproc.Router     = (*Extension)(nil)
	_ inproc.Starter    = (*Extension)(nil)
	_ inproc.Configurer = (*Extension)(nil)
	_ inproc.Ingester   = (*Extension)(nil)
	_ inproc.Webhooker  = (*Extension)(nil)
	_ inproc.Tooled     = (*Extension)(nil)
	_ inproc.Tasker     = (*Extension)(nil)
	_ inproc.Checker    = (*Extension)(nil)
	_ inproc.Playbooker = (*Extension)(nil)
	_ inproc.Renderer   = (*Extension)(nil)
	_ inproc.Actor      = (*Extension)(nil)

	_ extension.AddressProvider = (*Extension)(nil)
)

func (x *Extension) Name() string { return x.k.Type }

// SetupFlow is the kind's `open-conduit init <type>` (inproc.SetupFlower),
// nil for none.
func (x *Extension) SetupFlow() extension.Setup { return x.k.Setup }

func (x *Extension) Types() []inproc.ConfigType {
	return []inproc.ConfigType{
		{Kind: protocol.ValidateConnection, Type: x.k.Type, Validate: func(c json.RawMessage, _ []string) error { return x.k.ValidateConnection(c) }, Fields: x.k.ConnectionFields},
		{Kind: protocol.ValidateExtension, Type: x.k.Type, Connection: x.k.Type, Ingress: true, Validate: x.k.ValidateExtension, Sources: x.entrySources, Fields: append(EntryFields(x.k.Authors), x.k.EntryFields...)},
		{Kind: protocol.ValidateRoute, Type: x.k.Type, Validate: func(c json.RawMessage, _ []string) error { return x.k.ValidateRoute(c) }, Fields: RouteFields(x.k.Attributes)},
	}
}

func (x *Extension) Operations() []string { return Operations(x.k.Type) }

func (x *Extension) Declarations() []extension.Operation { return Declared(x.k.Type) }

func (x *Extension) Routes() map[string]extension.RouteHandler {
	return map[string]extension.RouteHandler{x.k.Type: Route{Type: x.k.Type, Authors: x.k.Authors, Attributes: x.k.Attributes, RefFor: x.k.RefFor}}
}

// Playbooks are the tracker playbooks every tracker shares.
func (x *Extension) Playbooks() map[string]string { return playbooks.All() }

func (x *Extension) Start(_ context.Context, h inproc.Host) error {
	x.h = h
	may := func(kind string) func(from, to domain.ID) error {
		if h.Authorize == nil {
			return nil
		}
		return func(from, to domain.ID) error { return h.Authorize(kind, from, to) }
	}
	tools, err := NewTools(ToolsOptions{Type: x.k.Type, Store: h.Store, Sources: x.toolSources, Now: x.now, MayRead: may("read"), MayFile: may("file"), Opened: h.OpenedInTx})
	if err != nil {
		return err
	}
	x.tools = tools
	return nil
}

func (x *Extension) Registration() extension.Registration {
	if x.tools == nil {
		return extension.Registration{}
	}
	return x.tools.Registration()
}

func (x *Extension) now() time.Time {
	if x.h.Now != nil {
		return x.h.Now()
	}
	return time.Now()
}

func (x *Extension) report(task, code string) {
	x.mu.Lock()
	x.codes[task] = code
	var codes []string
	for _, t := range []string{"register", "projection", "webhook"} {
		if c := x.codes[t]; c != "" {
			codes = append(codes, c)
		}
	}
	x.mu.Unlock()
	if x.h.Report != nil {
		x.h.Report(strings.Join(codes, ","))
	}
}

// entrySources are the sources an entry registers: its namespace, in the scope
// it is in (inproc.ConfigType.Sources). One that names another scope has none.
func (x *Extension) entrySources(e protocol.ConfigEntry) ([]extension.Source, error) {
	if err := x.k.ValidateExtension(e.Config, e.Secrets); err != nil {
		return nil, err
	}
	var common struct {
		Namespace, Scope string
	}
	if err := json.Unmarshal(e.Config, &common); err != nil || common.Scope != e.ScopeID {
		return nil, err
	}
	return []extension.Source{{Namespace: common.Namespace, ScopeID: domain.ID(e.ScopeID)}}, nil
}

// Configure makes the registered entries those the config names. It lets go
// of one the config no longer names, or now names in another scope or for
// another namespace: the host refuses this extension a scope the config
// doesn't have, so every pass over an entry kept there would fail. Then it
// registers every enabled scope's entry not yet registered. A registration is
// immutable, so an entry changed in any other way reports restart_required.
func (x *Extension) Configure(ctx context.Context, p protocol.ConfigureParams) {
	type key struct{ namespace, name string }
	named, namespaces := map[key]bool{}, map[string]bool{}
	var entries []protocol.ConfigEntry
	var of []string // each entry's namespace
	for _, e := range p.Entries {
		if e.Type != x.k.Type {
			continue
		}
		sources, err := x.entrySources(e)
		if err != nil || len(sources) == 0 {
			continue
		}
		ns := sources[0].Namespace
		named[key{ns, x.entryName(e)}], namespaces[ns] = true, true
		entries, of = append(entries, e), append(of, ns)
	}
	x.mu.Lock()
	for ns, s := range x.sources {
		if !named[key{ns, s.name}] {
			delete(x.sources, ns)
		}
	}
	for ns := range x.failed {
		if !namespaces[ns] {
			delete(x.failed, ns)
		}
	}
	x.hooks.Keep(namespaces)
	x.mu.Unlock()
	stale := map[string]bool{} // by namespace
	for i, e := range entries {
		ns := of[i]
		x.mu.Lock()
		prev, ok := x.sources[ns]
		x.mu.Unlock()
		if ok {
			if string(prev.config) != string(e.Config) || e.Connection == nil || prev.connection != e.Connection.ID {
				stale[ns] = true
			}
			continue
		}
		code := ""
		if err := x.add(e, ns); err != nil {
			var named CodeError
			if code = ErrorCode(err); errors.As(err, &named) {
				code = string(named)
			}
		}
		x.mu.Lock()
		if code != "" {
			x.failed[ns] = code
		} else {
			delete(x.failed, ns)
		}
		x.mu.Unlock()
	}
	x.mu.Lock()
	x.public = p.PublicURL
	for ns, s := range x.sources {
		s.stale = stale[ns]
	}
	var failed []string
	for _, c := range x.failed {
		failed = append(failed, c)
	}
	x.mu.Unlock()
	code := ""
	if len(stale) > 0 {
		code = inproc.CodeRestartRequired
	} else if len(failed) > 0 {
		sort.Strings(failed)
		code = failed[0]
	}
	x.report("register", code)
	// What the webhooks task knows is this process's: it checks them afresh.
	if x.h.WakeTask != nil {
		x.h.WakeTask("webhooks")
	}
}

// entryName is the registration name of e's source, and its webhook's path.
func (x *Extension) entryName(e protocol.ConfigEntry) string {
	return x.k.Type + "/" + e.ScopeID + "/" + e.Name
}

func (x *Extension) add(e protocol.ConfigEntry, ns string) error {
	if e.Connection == nil {
		return CodeError(x.k.Type + "_connection_required")
	}
	scope, conn := domain.ID(e.ScopeID), e.Connection.ID
	secrets := func(ctx context.Context, name string) (string, error) {
		values, err := x.h.Secrets(ctx, scope, conn, []string{name})
		if err != nil {
			return "", ErrCredential
		}
		return values[name], nil
	}
	settings, service, err := x.k.Open(e.Connection.Config, e.Config, e.Secrets, secrets, x.now, x.h.DryRun)
	if err != nil {
		return err
	}
	projector, err := NewProjector(ProjectorOptions{Store: x.h.Store, Service: service, Settings: settings, Now: x.now, Retry: x.h.Retry, Hold: x.h.Hold})
	if err != nil {
		return err
	}
	src := &source{name: x.entryName(e), scope: scope, config: append(json.RawMessage(nil), e.Config...), connection: conn,
		settings: settings, service: service, ingress: NewIngress(settings, service, x.now, IngressOptions{Store: x.h.Store}), projector: projector}
	x.mu.Lock()
	x.sources[ns] = src
	x.mu.Unlock()
	return nil
}

func (x *Extension) list() []*source {
	x.mu.Lock()
	defer x.mu.Unlock()
	out := make([]*source, 0, len(x.sources))
	for _, s := range x.sources {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func (x *Extension) toolSources() []Source {
	var out []Source
	for _, s := range x.list() {
		out = append(out, Source{Settings: s.settings, Service: s.service, Projector: s.projector})
	}
	return out
}

// Actions is the scope's one provider, for every entry there together: a host
// that runs this as a package reaches a scope's actions through one, and only
// the issue's key says which entry a claim is for.
func (x *Extension) Actions(scope domain.ID) map[string]extension.ActionProvider {
	a := Actions{Store: x.h.Store}
	for _, s := range x.list() {
		if s.scope == scope {
			a.Entries = append(a.Entries, s.ingress)
		}
	}
	if len(a.Entries) == 0 {
		return nil
	}
	return map[string]extension.ActionProvider{x.k.Type: a}
}

func (x *Extension) Sources() []inproc.Source {
	var out []inproc.Source
	for _, s := range x.list() {
		out = append(out, inproc.Source{Name: s.name, Source: extension.Source{Namespace: s.settings.Namespace, ScopeID: s.scope}, Ingress: s.ingress, Interval: s.settings.Reconcile})
	}
	return out
}

// Webhook serves an entry's webhook (POST /<type>/<scope>/<entry>) when it
// names a webhook_secret.
func (x *Extension) Webhook(path string) http.Handler {
	for _, s := range x.list() {
		if s.name == x.k.Type+"/"+path && s.settings.WebhookSecret != "" {
			src := s
			push := func(ctx context.Context, d extension.Delivery) error { return x.h.Deliver(ctx, src.name, d) }
			return WebhookHandler(x.k.Type, src.service, x.secret(src), push, x.now)
		}
	}
	return nil
}

// DeliveryAddresses are the webhook URLs of the entries that name a
// webhook_secret, which checks each delivery's signature, so the URL is no
// secret.
func (x *Extension) DeliveryAddresses(context.Context) ([]extension.DeliveryAddress, error) {
	var out []extension.DeliveryAddress
	for _, s := range x.list() {
		if s.settings.WebhookSecret != "" {
			out = append(out, extension.DeliveryAddress{Source: s.name, Path: "/" + s.name, Senders: x.hooks.Senders(s.settings.Namespace, s.settings.ManageWebhook)})
		}
	}
	return out, nil
}

// secret resolves an entry's webhook_secret among its selected secrets.
func (x *Extension) secret(s *source) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		name := s.settings.WebhookSecret
		if name == "" || x.h.Secrets == nil {
			return "", ErrCredential
		}
		values, err := x.h.Secrets(ctx, s.scope, "", []string{name})
		if err != nil || values[name] == "" {
			return "", ErrCredential
		}
		return values[name], nil
	}
}

// Tasks: a bounded projection pass every few seconds, and the managed
// webhooks pointed at the public URL, a failure retried after a minute.
func (x *Extension) Tasks() []inproc.Task {
	return []inproc.Task{
		{Name: "projection", Pace: 5 * time.Second, Run: x.project},
		{Name: "webhooks", Pace: time.Second, Plan: x.planHooks},
	}
}

const passLimit = 100

// project converges the entries in turn, starting after the one the last
// pass reached, so a pass its deadline cuts short never starves the later
// entries; one the deadline interrupted keeps its last code.
func (x *Extension) project(ctx context.Context) error {
	sources := x.list()
	x.mu.Lock()
	start := x.next
	x.mu.Unlock()
	for i := range sources {
		k := (start + i) % len(sources)
		s := sources[k]
		if ctx.Err() != nil {
			break
		}
		res, err := s.projector.Converge(ctx, passLimit)
		code, cause := strings.Join(res.Codes, ","), inproc.HostAnswer(err)
		if cause == "" {
			cause = res.NoStatus
		}
		if err != nil && code == "" && ctx.Err() == nil {
			if code = ErrorCode(err); code == unknownFailure && cause == "" {
				cause = inproc.InLog
			}
			if x.h.Log != nil {
				x.h.Log.Warn(x.k.Type+" projection failed", "name", s.name, "code", code, "error", err.Error())
			}
		}
		x.mu.Lock()
		if ctx.Err() == nil {
			s.projection, s.cause = code, cause
		}
		x.next = k + 1
		x.mu.Unlock()
	}
	// An apply during the pass may have let go of an entry it covered.
	sources = x.list()
	var codes []string
	x.mu.Lock()
	for _, s := range sources {
		if s.projection != "" {
			codes = append(codes, s.projection)
		}
	}
	x.mu.Unlock()
	x.report("projection", strings.Join(codes, ","))
	return nil
}

// planHooks is Hooks.Plan over the managed webhooks, after a pass over them.
func (x *Extension) planHooks(ctx context.Context) (inproc.TaskPlan, error) {
	if err := x.manageHooks(ctx); err != nil {
		return inproc.TaskPlan{}, err
	}
	return x.hooks.Plan(x.hookTargets()), nil
}

// hookTargets is where each managed webhook should point, by entry namespace:
// none without a public URL.
func (x *Extension) hookTargets() map[string]string {
	x.mu.Lock()
	public := x.public
	x.mu.Unlock()
	targets := map[string]string{}
	for _, s := range x.list() {
		if public != "" && s.settings.ManageWebhook && s.settings.WebhookSecret != "" {
			targets[s.settings.Namespace] = public + "/" + s.name
		}
	}
	return targets
}

func (x *Extension) manageHooks(ctx context.Context) error {
	targets := x.hookTargets()
	for _, s := range x.list() {
		target, managed := targets[s.settings.Namespace]
		if !managed || !x.hooks.Due(ctx, s.settings.Namespace, target, x.secret(s), x.now()) {
			continue
		}
		cx, cancel := context.WithTimeout(ctx, 30*time.Second)
		existing := x.hooks.ID(s.settings.Namespace)
		id, c := existing, "credential_unavailable"
		secret, err := x.secret(s)(cx)
		if err == nil {
			id, c = x.ensureHook(cx, s, target, secret, existing)
		}
		cancel()
		x.mu.Lock()
		// An entry an apply moved meanwhile re-points this hook; one it
		// removed leaves none behind.
		if x.sources[s.settings.Namespace] != nil {
			x.hooks.Set(s.settings.Namespace, target, id, c, secret, x.now())
		}
		x.mu.Unlock()
	}
	// An apply during the pass may have changed which webhooks are managed.
	x.report("webhook", x.hooks.Code(x.hookTargets()))
	return nil
}

func (x *Extension) ensureHook(ctx context.Context, s *source, url, secret, existing string) (string, string) {
	if x.h.DryRun || s.settings.Projection.DryRun {
		if existing == "" {
			existing = "dry-run"
		}
		return existing, "dry_run"
	}
	id, err := s.service.EnsureWebhook(ctx, url, secret, existing)
	if err != nil {
		return existing, HookCode(err, x.k.HookPermission)
	}
	return id, "ok"
}

// HookCode is the diagnostic of a failed webhook update.
func HookCode(err, permission error) string {
	var limit *RateLimitError
	switch {
	case errors.Is(err, ErrCredential), permission != nil && errors.Is(err, permission), IsStatus(err, http.StatusForbidden):
		return "hook_permission_denied"
	case errors.As(err, &limit):
		return "rate_limited"
	}
	return "hook_update_failed"
}

type paused interface {
	PausedUntil() (time.Time, bool)
}

func (x *Extension) Checks() []inproc.Check {
	return []inproc.Check{{Run: x.check}, {Deep: true, Run: x.authCheck}, inproc.ConfigCheck(x.review)}
}

// check reports registration, rate-limit, projection and webhook state per
// entry. Reconcile health is the host's reconcile_lag check. It makes no
// service calls.
func (x *Extension) check(context.Context, protocol.CheckConfig) inproc.CheckResult {
	check := inproc.CheckResult{Name: x.k.Type, Status: inproc.CheckOK, Code: "ok"}
	x.mu.Lock()
	failed := map[string]string{}
	for ns, c := range x.failed {
		failed[ns] = c
	}
	x.mu.Unlock()
	sources := x.list()
	if len(sources) == 0 && len(failed) == 0 {
		check.Status, check.Code, check.Detail = inproc.CheckInfo, "not_configured", "no "+x.k.Type+" entries are configured"
		return check
	}
	for ns, code := range failed {
		Raise(&check, inproc.CheckFail, code)
		check.Items = append(check.Items, ns+": not registered ("+code+")")
	}
	for _, s := range sources {
		var notes []string
		x.mu.Lock()
		code, cause, stale := s.projection, s.cause, s.stale
		x.mu.Unlock()
		if stale {
			Raise(&check, inproc.CheckWarn, inproc.CodeRestartRequired)
			notes = append(notes, inproc.RestartRequired(s.name))
		}
		if p, ok := s.service.(paused); ok {
			if until, on := p.PausedUntil(); on {
				Raise(&check, inproc.CheckWarn, "rate_limited")
				notes = append(notes, "rate limited until "+until.UTC().Format(time.RFC3339))
			}
		}
		if code != "" {
			Raise(&check, inproc.CheckWarn, "projection_failing")
			note := "projection " + code
			if cause != "" {
				note += " (" + cause + ")"
			}
			notes = append(notes, note)
		}
		notes = append(notes, x.hooks.Item(&check, s.settings.Namespace, s.name, s.settings.WebhookSecret != "", s.settings.ManageWebhook))
		if x.h.DryRun || s.settings.Projection.DryRun {
			notes = append(notes, "dry run (no "+x.k.Type+" writes)")
		}
		check.Items = append(check.Items, s.settings.Namespace+": "+strings.Join(notes, "; "))
	}
	sort.Strings(check.Items)
	return check
}

// authCheck (check_secrets only) signs each entry in: the connection test.
// It reports codes, never the reference or the token. It also warns of an
// entry that hears people outside the team on a binding that runs unconfined.
func (x *Extension) authCheck(ctx context.Context, cfg protocol.CheckConfig) inproc.CheckResult {
	check := inproc.CheckResult{Name: x.k.Type + "_auth", Status: inproc.CheckOK, Code: "verified"}
	sources := x.list()
	if len(sources) == 0 {
		check.Status, check.Code = inproc.CheckInfo, "not_configured"
		return check
	}
	for _, s := range sources {
		cx, cancel := context.WithTimeout(ctx, 20*time.Second)
		who, err := s.service.Verify(cx)
		cancel()
		item := VerifyItem(&check, s.settings.Namespace, who, err)
		if kinds := s.settings.admitsOutside(x.k.Authors); len(kinds) > 0 {
			if open := inproc.Unconfined(cfg, string(s.scope), x.k.Type); len(open) > 0 {
				Raise(&check, inproc.CheckWarn, inproc.CodeOutsideUnconfined)
				item += "; " + inproc.OutsideUnconfined(kinds, open)
			}
		}
		check.Items = append(check.Items, item)
	}
	sort.Strings(check.Items)
	return check
}

// VerifyItem is a doctor line for one entry's sign-in, raising check to
// fail on an error.
func VerifyItem(check *inproc.CheckResult, ns, who string, err error) string {
	if err == nil {
		return ns + ": " + who
	}
	code := "verify_failed"
	switch ErrorCode(err) {
	case "credential":
		code = "credential_rejected"
	case "rate_limited":
		code = "rate_limited"
	case "not_found", "unreachable":
		code = "unreachable"
	}
	Raise(check, inproc.CheckFail, code)
	return ns + ": " + code
}

// Raise sets check's status and code when status is worse than its own.
func Raise(check *inproc.CheckResult, status, code string) {
	rank := map[string]int{inproc.CheckOK: 0, inproc.CheckInfo: 1, inproc.CheckWarn: 2, inproc.CheckFail: 3}
	if rank[status] > rank[check.Status] {
		check.Status, check.Code = status, code
	}
}

// Hooks is the state of an extension's managed service webhooks, by entry
// namespace.
type Hooks struct {
	mu    sync.Mutex
	hooks map[string]*hook
}

type hook struct {
	url, id, code string
	next          time.Time
	// given is the digest of the secret it was last pointed with, whether or
	// not the service took it, "" when the secret didn't resolve.
	given string
}

// settled says whether a hook stands at target.
func (h *hook) settled(target string) bool {
	return h != nil && h.url == target && (h.code == "ok" || h.code == "dry_run")
}

// Due reports whether a namespace's hook needs pointing at target now, or
// giving another secret: secret is the entry's webhook_secret.
func (h *Hooks) Due(ctx context.Context, ns, target string, secret func(context.Context) (string, error), now time.Time) bool {
	h.mu.Lock()
	st := h.hooks[ns]
	h.mu.Unlock()
	if st == nil || !st.settled(target) && !now.Before(st.next) {
		return true
	}
	// Until the hook has a changed secret every delivery is refused. The
	// first lookup is of the value deliveries are checked with. The host
	// holds that, and drops it when it learns of a change, so a pass that
	// finds none costs no keychain lookup or command. The value held can
	// also be the older one, when the change was made where the host doesn't
	// see it, so a difference is looked up afresh.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, ctx := range []context.Context{extension.WithDeliveryCheck(ctx), ctx} {
		v, err := secret(ctx)
		if err != nil || digest("hook-secret", v) == st.given {
			return false
		}
	}
	return true
}

// Plan is when the webhooks task next has something to do, given where each
// namespace's hook should be. It is idle once every hook is there: a new
// public URL or entry reaches the task through Configure, and the host wakes
// it when a secret changes. A secret changed where the host doesn't see it is
// found within the hour the host lets a task sleep. A hook that couldn't be
// set keeps the task at its pace, which a stopped daemon isn't started for.
func (h *Hooks) Plan(targets map[string]string) inproc.TaskPlan {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ns, target := range targets {
		if !h.hooks[ns].settled(target) {
			return inproc.TaskPlan{}
		}
	}
	return inproc.TaskPlan{Idle: true}
}

// Code is the failure of a hook that should be at one of targets, "" when none
// has failed: the first by namespace when several have. It reads what each
// hook's last try came to, so a pass that tries none doesn't clear a failure.
func (h *Hooks) Code(targets map[string]string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, ns := range slices.Sorted(maps.Keys(targets)) {
		if st := h.hooks[ns]; st != nil && st.code != "ok" && st.code != "dry_run" {
			return st.code
		}
	}
	return ""
}

// ID is a namespace's hook ID, "" for none.
func (h *Hooks) ID(ns string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if st := h.hooks[ns]; st != nil {
		return st.id
	}
	return ""
}

// Senders is a namespace's hook as what is connected to its entry's address:
// nil when the entry's webhook isn't managed, since nobody here can tell.
func (h *Hooks) Senders(ns string, managed bool) []extension.AddressSender {
	if !managed {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if st := h.hooks[ns]; st != nil && st.code == "ok" && st.id != "" {
		return []extension.AddressSender{{ID: st.id}}
	}
	return []extension.AddressSender{}
}

// Set records a namespace's hook and the secret it was pointed with, "" when
// that didn't resolve; a failure is retried after a minute.
func (h *Hooks) Set(ns, url, id, code, secret string, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.hooks == nil {
		h.hooks = map[string]*hook{}
	}
	st := &hook{url: url, id: id, code: code}
	if secret != "" {
		st.given = digest("hook-secret", secret)
	}
	if code != "ok" && code != "dry_run" {
		st.next = now.Add(time.Minute)
	}
	h.hooks[ns] = st
}

// Keep forgets the hook of every namespace the config no longer names. An
// entry moved under its namespace keeps its hook, which is then due at the
// entry's new URL.
func (h *Hooks) Keep(namespaces map[string]bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ns := range h.hooks {
		if !namespaces[ns] {
			delete(h.hooks, ns)
		}
	}
}

// Item is a doctor note on an entry's webhook, warning check on a failed
// hook update.
func (h *Hooks) Item(check *inproc.CheckResult, ns, name string, secret, manage bool) string {
	if !secret {
		return "no webhook_secret (not mounted; reconcile only)"
	}
	item := "POST /" + name
	h.mu.Lock()
	st := h.hooks[ns]
	h.mu.Unlock()
	switch {
	case st != nil:
		item += "; hook " + st.code
		if st.code != "ok" && st.code != "dry_run" {
			Raise(check, inproc.CheckWarn, st.code)
		}
	case manage:
		item += "; hook pending"
	}
	return item
}
