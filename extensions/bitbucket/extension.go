package bitbucket

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/protocol"
)

// Bitbucket Cloud as an in-process extension, composed by the host through
// the public contract alone (#357): each enabled scope's entry registers an
// ingress pair (webhook push when it names a webhook_secret, and
// reconcile), its route handler selects input, its tools join every
// generation's toolbelt, and a manage_webhook entry has its repository
// webhook pointed at the public URL. Pull requests of a reopened issue key
// the issue's generation from the Work the tracker entry the entry names
// keeps in the scope (StoreGenerations).

type source struct {
	name   string
	scope  domain.ID
	config json.RawMessage
	// connection is the ID of the one the entry was registered with.
	connection string
	src        Source
	ingress    *Ingress
	// stale is that the applied config changes the entry in a way it takes
	// only at a restart.
	stale bool
}

// Extension is the Bitbucket extension.
type Extension struct {
	h     inproc.Host
	tools *Tools

	mu      sync.Mutex
	sources map[string]*source // by namespace, the entries the applied config names
	failed  map[string]string
	public  string
	hooks   tracker.Hooks
	codes   map[string]string
}

// New returns the Bitbucket extension.
func New() *Extension {
	return &Extension{sources: map[string]*source{}, failed: map[string]string{}, codes: map[string]string{}}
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
	_ inproc.Renderer   = (*Extension)(nil)

	_ extension.AddressProvider = (*Extension)(nil)
)

func (*Extension) Name() string { return Type }

func (*Extension) Types() []inproc.ConfigType {
	return []inproc.ConfigType{
		{Kind: protocol.ValidateConnection, Type: Type, Validate: func(c json.RawMessage, _ []string) error { return ValidateConnection(c) }, Fields: connectionFields()},
		{Kind: protocol.ValidateExtension, Type: Type, Connection: Type, Ingress: true, Validate: ValidateExtension, Sources: entrySources, Fields: entryFields()},
		{Kind: protocol.ValidateRoute, Type: Type, Validate: func(c json.RawMessage, _ []string) error { return ValidateRoute(c) }},
	}
}

func (*Extension) Operations() []string { return Operations() }

func (*Extension) Declarations() []extension.Operation { return Declared() }

func (*Extension) Routes() map[string]extension.RouteHandler {
	return map[string]extension.RouteHandler{Type: Route{}}
}

func (x *Extension) Start(_ context.Context, h inproc.Host) error {
	x.h = h
	tools, err := NewTools(ToolsOptions{Store: h.Store, Sources: x.toolSources, Now: x.now, Opened: h.OpenedInTx})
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
	for _, t := range []string{"register", "webhook"} {
		if c := x.codes[t]; c != "" {
			codes = append(codes, c)
		}
	}
	x.mu.Unlock()
	if x.h.Report != nil {
		x.h.Report(strings.Join(codes, ","))
	}
}

// Configure makes the registered entries those the config names. It lets go
// of one the config no longer names, or now names in another scope or for
// another namespace, since the host refuses this extension a scope the config
// doesn't have. Then it registers every enabled scope's entry not yet
// registered. An entry changed in any other way reports restart_required.
func (x *Extension) Configure(_ context.Context, p protocol.ConfigureParams) {
	type key struct{ namespace, name string }
	named, namespaces := map[key]bool{}, map[string]bool{}
	var entries []protocol.ConfigEntry
	var settings []Settings // each entry's
	for _, e := range p.Entries {
		if e.Type != Type {
			continue
		}
		st, err := ParseExtension(e.Config, e.Secrets)
		if err != nil || st.Scope != e.ScopeID {
			continue
		}
		named[key{st.Namespace, entryName(e)}], namespaces[st.Namespace] = true, true
		entries, settings = append(entries, e), append(settings, st)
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
		st := settings[i]
		x.mu.Lock()
		prev, ok := x.sources[st.Namespace]
		x.mu.Unlock()
		if ok {
			if string(prev.config) != string(e.Config) || e.Connection == nil || prev.connection != e.Connection.ID {
				stale[st.Namespace] = true
			}
			continue
		}
		code := ""
		if err := x.add(e, st); err != nil {
			var named tracker.CodeError
			if code = tracker.ErrorCode(err); errors.As(err, &named) {
				code = string(named)
			}
		}
		x.mu.Lock()
		if code != "" {
			x.failed[st.Namespace] = code
		} else {
			delete(x.failed, st.Namespace)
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
func entryName(e protocol.ConfigEntry) string { return Type + "/" + e.ScopeID + "/" + e.Name }

func (x *Extension) add(e protocol.ConfigEntry, st Settings) error {
	if e.Connection == nil {
		return tracker.CodeError(Type + "_connection_required")
	}
	cfg, err := ParseConnection(e.Connection.Config)
	if err != nil {
		return tracker.CodeError("bitbucket_connection_invalid")
	}
	if x.h.DryRun {
		st.DryRun = true
	}
	scope, conn := domain.ID(e.ScopeID), e.Connection.ID
	secrets := func(ctx context.Context, name string) (string, error) {
		values, err := x.h.Secrets(ctx, scope, conn, []string{name})
		if err != nil {
			return "", tracker.ErrCredential
		}
		return values[name], nil
	}
	client := NewClient(cfg, secrets, ClientOptions{Now: x.now, Store: x.h.Store, Connection: conn})
	var gens Generations
	if ns := st.TrackerNS; ns != "" {
		gens = StoreGenerations(x.h.Store, scope, ns, x.now)
	}
	s := &source{name: entryName(e), scope: scope, config: append(json.RawMessage(nil), e.Config...), connection: conn,
		src:     Source{Settings: st, Client: client, Outbox: NewOutbox(x.h.Store, st, x.now)},
		ingress: NewIngress(st, client, x.now, IngressOptions{Generations: gens, Store: x.h.Store})}
	x.mu.Lock()
	x.sources[st.Namespace] = s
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
		out = append(out, s.src)
	}
	return out
}

func (x *Extension) Sources() []inproc.Source {
	var out []inproc.Source
	for _, s := range x.list() {
		out = append(out, inproc.Source{Name: s.name, Source: extension.Source{Namespace: s.src.Settings.Namespace, ScopeID: s.scope}, Ingress: s.ingress, Interval: s.src.Settings.Reconcile})
	}
	return out
}

// Webhook serves an entry's webhook (POST /bitbucket/<scope>/<entry>) when
// it names a webhook_secret.
func (x *Extension) Webhook(path string) http.Handler {
	for _, s := range x.list() {
		if s.name == Type+"/"+path && s.src.Settings.WebhookSecret != "" {
			src := s
			push := func(ctx context.Context, d extension.Delivery) error { return x.h.Deliver(ctx, src.name, d) }
			return WebhookHandler(src.src.Settings, x.secret(src), push, x.now)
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
		if st := s.src.Settings; st.WebhookSecret != "" {
			out = append(out, extension.DeliveryAddress{Source: s.name, Path: "/" + s.name, Senders: x.hooks.Senders(st.Namespace, st.ManageWebhook)})
		}
	}
	return out, nil
}

func (x *Extension) secret(s *source) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		name := s.src.Settings.WebhookSecret
		if name == "" || x.h.Secrets == nil {
			return "", tracker.ErrCredential
		}
		values, err := x.h.Secrets(ctx, s.scope, "", []string{name})
		if err != nil || values[name] == "" {
			return "", tracker.ErrCredential
		}
		return values[name], nil
	}
}

// Tasks: the managed webhooks pointed at the public URL, a failure retried
// after a minute.
func (x *Extension) Tasks() []inproc.Task {
	return []inproc.Task{{Name: "webhooks", Pace: time.Second, Plan: x.planHooks}}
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
		if st := s.src.Settings; public != "" && st.ManageWebhook && st.WebhookSecret != "" {
			targets[st.Namespace] = public + "/" + s.name
		}
	}
	return targets
}

func (x *Extension) manageHooks(ctx context.Context) error {
	targets := x.hookTargets()
	for _, s := range x.list() {
		st := s.src.Settings
		target, managed := targets[st.Namespace]
		if !managed || !x.hooks.Due(ctx, st.Namespace, target, x.secret(s), x.now()) {
			continue
		}
		cx, cancel := context.WithTimeout(ctx, 30*time.Second)
		existing := x.hooks.ID(st.Namespace)
		id, c := existing, "credential_unavailable"
		secret, err := x.secret(s)(cx)
		if err == nil {
			dry := x.h.DryRun || st.DryRun
			if id, err = s.src.Client.EnsureWebhook(cx, st, target, secret, existing, dry); err != nil {
				id, c = existing, tracker.HookCode(err, nil)
			} else if dry {
				c = "dry_run"
			} else {
				c = "ok"
			}
		}
		cancel()
		x.mu.Lock()
		// An entry an apply moved meanwhile re-points this hook; one it
		// removed leaves none behind.
		if x.sources[st.Namespace] != nil {
			x.hooks.Set(st.Namespace, target, id, c, secret, x.now())
		}
		x.mu.Unlock()
	}
	// An apply during the pass may have changed which webhooks are managed.
	x.report("webhook", x.hooks.Code(x.hookTargets()))
	return nil
}

func (x *Extension) Checks() []inproc.Check {
	return []inproc.Check{{Run: x.check}, {Deep: true, Run: x.authCheck}, inproc.ConfigCheck(reviewConfig)}
}

// codeMembersUnreadable is an entry whose connection may not read who the
// workspace's members are, so that it hears none of them.
const codeMembersUnreadable = "members_unreadable"

const membersUnreadable = codeMembersUnreadable + ": the token may not read the workspace's members, so nobody's comments are heard and only the agents' own pull requests join an issue; give the connection an API token with the scopes read:user:bitbucket and read:workspace:bitbucket, or a workspace access token that can read the account"

// check reports registration, rate-limit, membership, tracker link and webhook
// state per entry. Reconcile health is the host's reconcile_lag check.
func (x *Extension) check(context.Context, protocol.CheckConfig) inproc.CheckResult {
	check := inproc.CheckResult{Name: Type, Status: inproc.CheckOK, Code: "ok"}
	x.mu.Lock()
	failed := map[string]string{}
	for ns, c := range x.failed {
		failed[ns] = c
	}
	x.mu.Unlock()
	sources := x.list()
	if len(sources) == 0 && len(failed) == 0 {
		check.Status, check.Code, check.Detail = inproc.CheckInfo, "not_configured", "no bitbucket entries are configured"
		return check
	}
	for ns, code := range failed {
		tracker.Raise(&check, inproc.CheckFail, code)
		check.Items = append(check.Items, ns+": not registered ("+code+")")
	}
	for _, s := range sources {
		st := s.src.Settings
		var notes []string
		x.mu.Lock()
		stale := s.stale
		x.mu.Unlock()
		if stale {
			tracker.Raise(&check, inproc.CheckWarn, inproc.CodeRestartRequired)
			notes = append(notes, inproc.RestartRequired(s.name))
		}
		if until, on := s.src.Client.PausedUntil(); on {
			tracker.Raise(&check, inproc.CheckWarn, "rate_limited")
			notes = append(notes, "rate limited until "+until.UTC().Format(time.RFC3339))
		}
		if s.src.Client.MembersUnread() && !st.Admits(KindExternal) {
			tracker.Raise(&check, inproc.CheckWarn, codeMembersUnreadable)
			notes = append(notes, membersUnreadable)
		}
		notes = append(notes, x.hooks.Item(&check, st.Namespace, s.name, st.WebhookSecret != "", st.ManageWebhook))
		if x.h.DryRun || st.DryRun {
			notes = append(notes, "dry run (no bitbucket writes)")
		}
		check.Items = append(check.Items, st.Namespace+": "+strings.Join(notes, "; "))
	}
	sort.Strings(check.Items)
	return check
}

// authCheck (check_secrets only) signs each entry in, and proves that it can
// read who the workspace's members are when it needs to. It also warns of an
// entry that hears people outside the team on a binding that runs unconfined.
func (x *Extension) authCheck(ctx context.Context, cfg protocol.CheckConfig) inproc.CheckResult {
	check := inproc.CheckResult{Name: Type + "_auth", Status: inproc.CheckOK, Code: "verified"}
	sources := x.list()
	if len(sources) == 0 {
		check.Status, check.Code = inproc.CheckInfo, "not_configured"
		return check
	}
	for _, s := range sources {
		cx, cancel := context.WithTimeout(ctx, 20*time.Second)
		st := s.src.Settings
		who, err := s.src.Client.Verify(cx)
		item := tracker.VerifyItem(&check, st.Namespace, who, err)
		if err == nil && !st.Admits(KindExternal) && errors.Is(s.src.Client.ReadsMembers(cx, st), errUnknownAuthor) {
			tracker.Raise(&check, inproc.CheckWarn, codeMembersUnreadable)
			item += "; " + membersUnreadable
		}
		cancel()
		if kinds := authorKinds().Admitted(st.Authors); len(kinds) > 0 {
			if open := inproc.Unconfined(cfg, string(s.scope), Type); len(open) > 0 {
				tracker.Raise(&check, inproc.CheckWarn, inproc.CodeOutsideUnconfined)
				item += "; " + inproc.OutsideUnconfined(kinds, open)
			}
		}
		check.Items = append(check.Items, item)
	}
	sort.Strings(check.Items)
	return check
}

// entrySources are the sources an entry registers: its namespace, in the scope
// it is in (inproc.ConfigType.Sources). Configure leaves out an entry that
// doesn't parse or names another scope.
func entrySources(e protocol.ConfigEntry) ([]extension.Source, error) {
	s, err := ParseExtension(e.Config, e.Secrets)
	if err != nil || s.Scope != e.ScopeID {
		return nil, err
	}
	return []extension.Source{{Namespace: s.Namespace, ScopeID: domain.ID(e.ScopeID)}}, nil
}
