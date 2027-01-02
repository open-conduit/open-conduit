package github

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/github/playbooks"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// The GitHub extension's own entries (#357): each enabled scope's `github`
// entry registers an ingress pair (webhook push on the listener when it
// names a webhook_secret or its connection does, and reconcile), its projector converges tracker
// labels and marked comments, a manage_webhook entry has its repository
// webhook pointed at the public URL, and the github.* tools join every
// generation's toolbelt, all through the public in-process contract.

const (
	passLimit       = 100
	projectionPace  = 5 * time.Second
	hookRetry       = time.Minute
	gitTokenPace    = 5 * time.Second
	hookCallTimeout = 30 * time.Second
	// hookCheckEvery is how often a managed hook's last delivery is read
	// back from GitHub, and hookPingWait how long after a re-point (and its
	// ping) the first read comes.
	hookCheckEvery = 5 * time.Minute
	hookPingWait   = 30 * time.Second
)

// entry is one registered `github` entry.
type entry struct {
	name       string
	scope      domain.ID
	config     json.RawMessage
	connection string
	conn       string // the connection config and secret names the client was set up from
	client     *Client
	ingress    *Ingress
	projector  *Projector
	projection string // the last projection pass's code
	// cause is why a projection is store_failed (inproc.HostAnswer).
	cause string
	// shared is whether the entry's connection names a webhook_secret, so
	// the connection's webhook route delivers its repository's deliveries.
	shared bool
	// stale is that the applied config changes the entry in a way it takes
	// only at a restart.
	stale bool
}

// unmatched records the deliveries a webhook route verified that no entry
// was for, for the github check.
type unmatched struct {
	count             int
	at                time.Time
	event, repository string
}

// sharedMemo is the read memo of a delivery being delivered to several
// entries, with how many deliveries of it are in progress.
type sharedMemo struct {
	m    *memo
	refs int
}

type hook struct {
	url, id, code string
	next          time.Time
	// written is ManagedHook.Written for the hook.
	written string
	// given is the digest of the secret the last pass over the hook used,
	// whether or not GitHub took it, "" when the secret didn't resolve.
	given string
	// checked is when the hook's last delivery was last read back from
	// GitHub; delivery says what GitHub recorded for it, and failing
	// whether that was a failure.
	checked  time.Time
	delivery string
	failing  bool
}

// grantPass is what a projection pass keeps of a grant.
type grantPass struct {
	grant     grant
	projector *Projector
	// projection and cause are an entry's.
	projection, cause string
	// lapsed is that the config no longer lets the extension act as the
	// grant's connection in its scope, so what is unfinished stays so until
	// it does again.
	lapsed bool
}

// registry is the entries the applied config names (register). A registration
// follows what of its config it can (Settings.following), and an entry changed
// in any other way reports restart_required.
type registry struct {
	mu      sync.Mutex
	entries map[string]*entry // by namespace
	failed  map[string]string // registration failure code by namespace
	hooks   map[string]*hook  // by namespace
	// recoveries make up for what GitHub couldn't deliver to the entries' own
	// hooks, by namespace; resend is when more of it may be asked for.
	recoveries map[string]*recovery
	resend     time.Time
	// grants are the repositories only a binding grants where a post may be
	// unfinished (Tools.grantsKept), as the last projection pass found them.
	grants    map[grant]*grantPass
	public    string
	codes     map[string]string
	next      int  // the entry the next projection pass starts at
	projected bool // the last projection pass wrote something
	// unmatched is by route ("github/<connection>" or an entry's name).
	unmatched map[string]*unmatched
	// memos are the deliveries a connection's webhook route is delivering,
	// by delivery ID.
	memos map[string]*sharedMemo
	// budgets are the rate-limit budgets every client here shares.
	budgets *Budgets
	// converge stands in for an entry's projector in tests.
	converge func(ctx context.Context, e *entry, limit int) (ProjectionResult, error)
}

// New returns the GitHub extension the daemon composes: it registers its
// own entries.
func New() *Extension {
	x := NewExtension(nil)
	x.own = &registry{entries: map[string]*entry{}, failed: map[string]string{}, hooks: map[string]*hook{}, recoveries: map[string]*recovery{}, grants: map[grant]*grantPass{}, codes: map[string]string{},
		unmatched: map[string]*unmatched{}, memos: map[string]*sharedMemo{}, budgets: NewBudgets()}
	x.clients.budgets = x.own.budgets
	return x
}

var (
	_ inproc.Operator      = (*Extension)(nil)
	_ inproc.Declarer      = (*Extension)(nil)
	_ inproc.Router        = (*Extension)(nil)
	_ inproc.Ingester      = (*Extension)(nil)
	_ inproc.Webhooker     = (*Extension)(nil)
	_ inproc.WebhookPather = (*Extension)(nil)
	_ inproc.Tooled        = (*Extension)(nil)
	_ inproc.Tasker        = (*Extension)(nil)
	_ inproc.Actor         = (*Extension)(nil)
	_ inproc.Annotator     = (*Extension)(nil)
	_ inproc.Renderer      = (*Extension)(nil)
	_ inproc.SegmentEnder  = (*Extension)(nil)

	_ inproc.Executing = (*Extension)(nil)

	_ extension.RunEnvironment  = (*Extension)(nil)
	_ extension.SetupProbes     = (*Extension)(nil)
	_ inproc.Playbooker         = (*Extension)(nil)
	_ extension.AddressProvider = (*Extension)(nil)
)

// Executors is the hold executor that runs held issues, a job.
func (*Extension) Executors() map[string]inproc.Executor {
	return map[string]inproc.Executor{HoldExecutor: {Executor: NewHoldExecutor(), Pool: inproc.PoolJobs}}
}

// SetupProbes are the GitHub probes a setup session may run.
func (x *Extension) SetupProbes() []extension.SetupProbe {
	return append(Probes{}.SetupProbes(), x.repositoryProbe())
}

// Playbooks are the GitHub playbooks (work-issue), which the host writes
// into the plugin agents load.
func (*Extension) Playbooks() map[string]string { return playbooks.All() }

func (*Extension) Operations() []string { return Operations() }

func (*Extension) Declarations() []extension.Operation { return Declared() }

func (x *Extension) Routes() map[string]extension.RouteHandler {
	return map[string]extension.RouteHandler{Type: Route{}, HoldHandler: HoldRoute{}}
}

// Render renders an Event for an agent, saying of a comment when its author
// isn't admitted, and of a wait that a review ended whose review it was.
func (x *Extension) Render(ctx context.Context, e domain.Event) (string, bool) {
	if text, ok := x.renderReviewed(ctx, e); ok {
		return text, true
	}
	return RenderEvent(e, func(login string) bool {
		h := x.svc()
		if h.Store == nil || e.CorrelationKey == nil {
			return false
		}
		named, err := authorsNamedFor(ctx, h.Store, x.now(), *e.CorrelationKey)
		return err == nil && namesLogin(named, login)
	})
}

// renderReviewed renders the end of a wait or a hold that a review met. The
// Event that ends one names the review's, which alone says who gave it. false
// is for any other Event, and for a review that can't be read, which
// RenderEvent words without its author.
func (x *Extension) renderReviewed(ctx context.Context, e domain.Event) (string, bool) {
	h := x.svc()
	if h.Store == nil || e.Type != TypeDependencyMet && e.Type != TypeHoldReleased {
		return "", false
	}
	var met domain.Event
	var review *CommentPayload
	if err := storage.View(ctx, h.Store, x.now(), func(tx storage.Tx) error {
		met = e
		if e.Type == TypeHoldReleased {
			// The hold's own wait ended, which caused its release.
			cause, err := tx.Event(e.CausationID)
			if err != nil {
				return err
			}
			met = cause.Event
		}
		var err error
		review, err = reviewThatMet(tx, met)
		return err
	}); err != nil || review == nil {
		return "", false
	}
	if e.Type == TypeHoldReleased {
		return renderReleased(heldWake(met, review)), true
	}
	return renderMet(met, review), true
}

// holds is the AccountsFunc of every `github` connection the config gives this
// extension: the entries', and those the bindings of any scope name.
func (x *Extension) holds(ctx context.Context, c *Client, login string) (bool, error) {
	type held struct {
		scope domain.ID
		id    string
	}
	var conns []held
	x.mu.Lock()
	add := func(scope string, cs ...protocol.ConnectionEntry) {
		for _, conn := range cs {
			if conn.Type == Type && !slices.ContainsFunc(conns, func(h held) bool { return h.id == conn.ID }) {
				conns = append(conns, held{domain.ID(scope), conn.ID})
			}
		}
	}
	for _, e := range x.entries {
		if e.Connection != nil {
			add(e.ScopeID, *e.Connection)
		}
		add(e.ScopeID, e.BindingConnections...)
	}
	for _, sc := range x.bound {
		add(sc.ScopeID, sc.Connections...)
	}
	x.mu.Unlock()
	clients := []*Client{c}
	for _, h := range conns {
		// One on another GitHub, where the login may be anyone's, has no
		// client here (Writers.Client).
		if client, err := x.clients.Client(h.scope, h.id, c); err == nil {
			clients = append(clients, client)
		}
	}
	return writesAs(ctx, clients, login)
}

// startTools builds the tools once the host services exist.
func (x *Extension) startTools(h inproc.Host) error {
	if x.own == nil || h.Store == nil {
		return nil
	}
	var jobs func(context.Context, domain.ID, string) (domain.CorrelationKey, []string, bool)
	if h.WaitTarget != nil {
		jobs = func(ctx context.Context, scope domain.ID, name string) (domain.CorrelationKey, []string, bool) {
			return h.WaitTarget(ctx, scope, "job", name)
		}
	}
	authorize := func(kind string) func(from, to domain.ID) error {
		if h.Authorize == nil {
			return nil
		}
		return func(from, to domain.ID) error { return h.Authorize(kind, from, to) }
	}
	// A PR that isn't from an issue's branch is given to the Work that opened it as a TypePullOwned
	// Event in its attempt's causal chain.
	own := func(ctx context.Context, scope, cause domain.ID, e domain.Event) error {
		return h.Store.Transact(ctx, storage.Guard{Now: x.now()}, func(tx storage.Tx) error {
			var err error
			switch {
			case cause != "" && h.AcceptDerivedInTx != nil:
				_, _, err = h.AcceptDerivedInTx(tx, scope, cause, e)
			case h.AcceptInTx != nil:
				_, _, err = h.AcceptInTx(tx, scope, e)
			default:
				err = storage.ErrInvalid
			}
			return err
		})
	}
	tools, err := NewTools(ToolsOptions{Store: h.Store, Sources: x.toolSources, DryRun: h.DryRun, Now: x.now, Jobs: jobs, WaitProgress: h.WaitProgress, Pending: h.Pending, Retry: h.Retry, Hold: h.Hold, StartDelay: h.StartDelay, Writers: x.clients, MayRead: authorize("read"), MayFile: authorize("file"), Own: own, Opened: h.OpenedInTx, Artifacts: h.Artifacts, Accounts: x.holds,
		WakeSweep: func() { x.wakeTask("git_credentials") }, WakePosts: func() { x.wakeTask("projection") }})
	if err != nil {
		return err
	}
	x.mu.Lock()
	x.tools = tools
	x.mu.Unlock()
	return nil
}

func (x *Extension) svc() inproc.Host {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.host
}

func (x *Extension) Registration() extension.Registration {
	x.mu.Lock()
	t := x.tools
	x.mu.Unlock()
	if t == nil {
		return extension.Registration{}
	}
	return t.Registration()
}

func (x *Extension) report(task, code string) {
	r := x.own
	r.mu.Lock()
	r.codes[task] = code
	var codes []string
	for _, t := range []string{"register", "projection", "webhook", "git_credentials"} {
		if c := r.codes[t]; c != "" {
			codes = append(codes, c)
		}
	}
	r.mu.Unlock()
	if h := x.svc(); h.Report != nil {
		h.Report(strings.Join(codes, ","))
	}
}

// register makes the registered entries those the config names. It lets go of
// one the config no longer names, or now names in another scope or for
// another namespace: the host refuses this extension a scope the config
// doesn't have, so every pass over an entry kept there would fail. Then it
// registers every enabled scope's entry not yet registered. One registered
// already follows its config, and its client its connection, as far as they
// can without a restart.
func (x *Extension) register(ctx context.Context, p protocol.ConfigureParams) {
	r := x.own
	type key struct{ namespace, name string }
	named, namespaces := map[key]bool{}, map[string]bool{}
	for _, e := range p.Entries {
		if e.Type != Type {
			continue
		}
		if settings, err := ParseExtension(e.Config, e.Secrets); err == nil && settings.Scope == e.ScopeID {
			named[key{settings.Namespace, Type + "/" + e.ScopeID + "/" + e.Name}] = true
			namespaces[settings.Namespace] = true
		}
	}
	r.mu.Lock()
	for ns, e := range r.entries {
		if !named[key{ns, e.name}] {
			delete(r.entries, ns)
			delete(r.recoveries, ns)
		}
	}
	for ns := range r.failed {
		if !namespaces[ns] {
			delete(r.failed, ns)
		}
	}
	r.mu.Unlock()
	stale := map[string]bool{} // by namespace
	for _, e := range p.Entries {
		if e.Type != Type {
			continue
		}
		settings, err := ParseExtension(e.Config, e.Secrets)
		if err != nil || settings.Scope != e.ScopeID {
			continue
		}
		conn := ""
		if e.Connection != nil {
			conn = e.Connection.ID
		}
		r.mu.Lock()
		prev, ok := r.entries[settings.Namespace]
		r.mu.Unlock()
		if ok {
			if registeredConfig(prev.config) != registeredConfig(e.Config) || prev.connection != conn || !x.follow(prev, e.Connection) {
				stale[settings.Namespace] = true
			}
			x.followConfig(prev, settings)
			continue
		}
		code := ""
		if err := x.add(ctx, e, settings); err != nil {
			var named codeError
			if code = CallCode(err); errors.As(err, &named) {
				code = string(named)
			}
		}
		r.mu.Lock()
		if code != "" {
			r.failed[settings.Namespace] = code
		} else {
			delete(r.failed, settings.Namespace)
		}
		r.mu.Unlock()
	}
	r.mu.Lock()
	r.public = p.PublicURL
	for ns, e := range r.entries {
		e.stale = stale[ns]
	}
	var failed []string
	for _, c := range r.failed {
		failed = append(failed, c)
	}
	r.mu.Unlock()
	code := ""
	if len(stale) > 0 {
		code = inproc.CodeRestartRequired
	} else if len(failed) > 0 {
		sort.Strings(failed)
		code = failed[0]
	}
	x.report("register", code)
}

// codeError is a fixed, secret-free registration diagnostic.
type codeError string

func (e codeError) Error() string { return string(e) }

// connectionKey identifies what a connection's client is built from: its
// config and secret names.
func connectionKey(c *protocol.ConnectionEntry) string {
	names, _ := json.Marshal(c.Secrets)
	return string(c.Config) + "\x00" + string(names)
}

func (x *Extension) secrets(scope domain.ID, conn string) SecretFunc {
	return func(ctx context.Context, name string) (string, error) {
		h := x.svc()
		if h.Secrets == nil {
			return "", ErrCredential
		}
		v, err := h.Secrets(ctx, scope, conn, []string{name})
		if err != nil || v[name] == "" {
			return "", ErrCredential
		}
		return v[name], nil
	}
}

func (x *Extension) add(ctx context.Context, e protocol.ConfigEntry, settings Settings) error {
	if e.Connection == nil {
		return codeError("github_connection_required")
	}
	cfg, err := ParseConnection(e.Connection.Config)
	if err != nil {
		return codeError("github_connection_invalid")
	}
	scope := domain.ID(e.ScopeID)
	client, err := NewClient(cfg, x.secrets(scope, e.Connection.ID), ClientOptions{Now: x.now, Budgets: x.own.budgets, Connection: e.Connection.ID})
	if err != nil {
		return err
	}
	h := x.svc()
	if h.DryRun {
		// A daemon dry run makes no GitHub writes: projections and tool
		// writes report dry_run.
		settings.Projection.DryRun = true
	}
	current := live(settings)
	projector, err := NewProjector(ProjectorOptions{Store: h.Store, Client: client, Settings: settings, live: current, Now: x.now, Writers: x.clients, Scope: scope, Act: h.Act, Retry: h.Retry, Hold: h.Hold, Opened: Opener{Declare: h.OpenedInTx, Entries: x.settings},
		Wake: func() { x.wakeTask("projection") }})
	if err != nil {
		return err
	}
	// Before approvalsSince, whose record says the entry isn't new.
	if err := projector.begin(ctx); err != nil {
		return codeError("github_state_unavailable")
	}
	since, err := approvalsSince(ctx, h.Store, x.now(), settings.Namespace)
	if err != nil {
		return codeError("github_state_unavailable")
	}
	in := NewIngress(settings, client, x.now, IngressOptions{ApprovalsSince: since, Observed: func(ctx context.Context, obs []extension.Observation) {
		x.mu.Lock()
		t := x.tools
		x.mu.Unlock()
		if t != nil {
			t.ObserveChecks(ctx, obs)
		}
	}, Going: func(ctx context.Context, checks []ChecksPayload) {
		x.mu.Lock()
		t := x.tools
		x.mu.Unlock()
		if t != nil {
			t.showChecks(ctx, checks)
		}
	}, Memo: x.sharedMemo, Store: h.Store, Accounts: x.holds, live: current})
	if err := forgetCommenters(ctx, h.Store, x.now(), settings.Namespace); err != nil {
		return codeError("github_state_unavailable")
	}
	x.own.mu.Lock()
	x.own.entries[settings.Namespace] = &entry{name: Type + "/" + e.ScopeID + "/" + e.Name, scope: scope, config: append(json.RawMessage(nil), e.Config...),
		connection: e.Connection.ID, conn: connectionKey(e.Connection), client: client, ingress: in, projector: projector,
		shared: slices.Contains(e.Connection.Secrets, SecretWebhook)}
	x.own.mu.Unlock()
	return nil
}

// followConfig gives a registered entry what it follows of its applied config.
func (x *Extension) followConfig(e *entry, applied Settings) {
	had := e.ingress.s.get()
	now := had.following(applied)
	if reflect.DeepEqual(had, now) {
		return
	}
	e.ingress.s.set(now)
	if h := x.svc(); h.Log != nil {
		h.Log.Info("github entry change applied", "name", e.name, "track_pull_requests", now.TrackPulls, "reconcile", now.Reconcile.String())
	}
}

// follow points a registered entry's client at its connection's current
// config when it changed, so an applied bot App or credential change takes
// effect without a restart. A change it can't apply in place (another
// api_url) reports false.
func (x *Extension) follow(e *entry, c *protocol.ConnectionEntry) bool {
	if c == nil {
		return true // config validation refuses an entry without its connection
	}
	key := connectionKey(c)
	x.own.mu.Lock()
	same := key == e.conn
	x.own.mu.Unlock()
	if same {
		return true
	}
	cfg, err := ParseConnection(c.Config)
	if err == nil {
		err = e.client.Reconfigure(cfg, x.secrets(e.scope, c.ID))
	}
	if err != nil {
		return false
	}
	x.own.mu.Lock()
	e.conn, e.shared = key, slices.Contains(c.Secrets, SecretWebhook)
	x.own.mu.Unlock()
	if h := x.svc(); h.Log != nil {
		h.Log.Info("github connection change applied", "name", e.name, "connection", c.ID)
	}
	return true
}

func (x *Extension) list() []*entry {
	if x.own == nil {
		return nil
	}
	x.own.mu.Lock()
	defer x.own.mu.Unlock()
	out := make([]*entry, 0, len(x.own.entries))
	for _, e := range x.own.entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// settings are every registered entry's.
func (x *Extension) settings() []Settings {
	var out []Settings
	for _, e := range x.list() {
		out = append(out, e.ingress.Settings())
	}
	return out
}

func (x *Extension) toolSources() []Source {
	var out []Source
	for _, e := range x.list() {
		out = append(out, Source{Settings: e.ingress.Settings(), Connection: e.connection, Client: e.client, Projector: e.projector})
	}
	return out
}

// pollInterval is how often an entry is read where no webhook can reach the
// daemon, so that an issue or a reply is seen within about a minute. An idle
// repository's pass is answered 304 almost throughout, which GitHub doesn't
// count (sinceStep).
const pollInterval = time.Minute

func (x *Extension) Sources() []inproc.Source {
	var out []inproc.Source
	for _, e := range x.list() {
		out = append(out, inproc.Source{Name: e.name, Source: extension.Source{Namespace: e.ingress.Settings().Namespace, ScopeID: e.scope}, Ingress: e.ingress, Interval: e.ingress.Settings().Reconcile, PollInterval: pollInterval})
	}
	return out
}

// Webhook serves an entry's webhook (POST /github/<scope>/<entry>) when it
// names a webhook_secret, and a connection's (POST /github/<connection>)
// when the connection names one: the one URL of a GitHub App's or an
// organisation's webhook, which delivers each delivery to every entry of
// the connection whose repository it is about.
func (x *Extension) Webhook(path string) http.Handler {
	if !strings.Contains(path, "/") {
		return x.connectionWebhook(path)
	}
	for _, e := range x.list() {
		if e.name == Type+"/"+path && e.ingress.Settings().WebhookSecret != "" {
			src := e
			route := func(ctx context.Context, d extension.Delivery) (Routed, error) {
				event, repo, err := Target(d)
				if err != nil {
					return Routed{}, err
				}
				if !src.ingress.For(repo) && (event != "ping" || repo != "") {
					x.recordUnmatched(src.name, event, repo)
					return Routed{}, nil
				}
				return x.deliver(ctx, []*entry{src}, d)
			}
			return RoutedHandler(x.webhookSecret(src), route, x.now)
		}
	}
	return nil
}

// DeliveryAddresses are where GitHub sends each entry's deliveries: its
// connection's webhook, when the connection names a webhook_secret, and the
// entry's own, when it does. The secret checks each delivery's signature, so
// neither URL is one.
func (x *Extension) DeliveryAddresses(context.Context) ([]extension.DeliveryAddress, error) {
	var out []extension.DeliveryAddress
	for _, e := range x.list() {
		s := e.ingress.Settings()
		x.own.mu.Lock()
		shared, st := e.shared, x.own.hooks[s.Namespace]
		x.own.mu.Unlock()
		if shared {
			out = append(out, extension.DeliveryAddress{Source: e.name, Name: "connection", Path: "/" + Type + "/" + e.connection})
		}
		if s.WebhookSecret == "" {
			continue
		}
		own := extension.DeliveryAddress{Source: e.name, Path: "/" + e.name}
		if s.ManageWebhook && !shared {
			own.Senders = []extension.AddressSender{}
			if st != nil && st.code == "ok" && st.id != "" {
				own.Senders = append(own.Senders, extension.AddressSender{ID: st.id})
			}
		}
		out = append(out, own)
	}
	return out, nil
}

// WebhookPaths are the connections' webhook routes: each connection of an
// entry that names a webhook_secret.
func (x *Extension) WebhookPaths() []string {
	var out []string
	for _, e := range x.list() {
		x.own.mu.Lock()
		shared := e.shared
		x.own.mu.Unlock()
		if shared && !slices.Contains(out, e.connection) {
			out = append(out, e.connection)
		}
	}
	return out
}

// connectionWebhook serves the webhook of connection conn, verified with
// its webhook_secret, or nil when none of its entries' connection names one.
func (x *Extension) connectionWebhook(conn string) http.Handler {
	var entries []*entry
	for _, e := range x.list() {
		if e.connection != conn {
			continue
		}
		x.own.mu.Lock()
		shared := e.shared
		x.own.mu.Unlock()
		if shared {
			entries = append(entries, e)
		}
	}
	if len(entries) == 0 {
		return nil
	}
	// Any of the entries resolves the connection's secret: each is
	// authorized for its own connection.
	first := entries[0]
	secret := func(ctx context.Context) (string, error) { return x.secrets(first.scope, conn)(ctx, SecretWebhook) }
	route := func(ctx context.Context, d extension.Delivery) (Routed, error) {
		event, repo, err := Target(d)
		if err != nil {
			return Routed{}, err
		}
		var to []*entry
		for _, e := range entries {
			if repo != "" && e.ingress.For(repo) {
				to = append(to, e)
			}
		}
		if len(to) == 0 {
			if event == "ping" && repo == "" {
				return Routed{Acknowledged: true}, nil
			}
			x.recordUnmatched(Type+"/"+conn, event, repo)
			return Routed{}, nil
		}
		return x.deliver(ctx, to, d)
	}
	return RoutedHandler(secret, route, x.now)
}

// deliver hands a verified delivery to each entry in turn, sharing one
// read memo among them. Every entry is tried even after one fails, so a
// redelivery finds the rest already accepted; any failure fails the whole.
func (x *Extension) deliver(ctx context.Context, to []*entry, d extension.Delivery) (Routed, error) {
	if x.own != nil && len(to) > 1 {
		x.own.mu.Lock()
		sm := x.own.memos[d.ID]
		if sm == nil {
			sm = &sharedMemo{m: newMemo()}
			x.own.memos[d.ID] = sm
		}
		sm.refs++
		x.own.mu.Unlock()
		defer func() {
			x.own.mu.Lock()
			if sm.refs--; sm.refs == 0 {
				delete(x.own.memos, d.ID)
			}
			x.own.mu.Unlock()
		}()
	}
	h := x.svc()
	out := Routed{Entries: len(to), Duplicate: true}
	var failed error
	for _, e := range to {
		if h.DeliverAdded == nil {
			out.Duplicate = false
			if err := h.Deliver(ctx, e.name, d); err != nil {
				failed = extension.WorstRefusal(failed, err)
			}
			continue
		}
		accepted, added, err := h.DeliverAdded(ctx, e.name, d)
		if err != nil {
			failed = extension.WorstRefusal(failed, err)
			if h.Log != nil {
				h.Log.Warn("github delivery not accepted", "name", e.name, "delivery", d.ID)
			}
			continue
		}
		if len(accepted) == 0 || slices.Contains(added, true) {
			out.Duplicate = false
		}
	}
	if failed != nil {
		return Routed{}, failed
	}
	return out, nil
}

// sharedMemo is the read memo of a delivery the connection's webhook route
// is delivering to several entries (IngressOptions.Memo), or nil.
func (x *Extension) sharedMemo(delivery string) *memo {
	if x.own == nil {
		return nil
	}
	x.own.mu.Lock()
	defer x.own.mu.Unlock()
	if sm := x.own.memos[delivery]; sm != nil {
		return sm.m
	}
	return nil
}

// recordUnmatched records a verified delivery that no entry of route was for:
// one about a repository none is configured for, or an App-level event
// (installation) the entries don't consume.
func (x *Extension) recordUnmatched(route, event, repo string) {
	if h := x.svc(); h.Log != nil {
		h.Log.Warn("github delivery for no configured entry", "route", route, "event", event, "repository", repo)
	}
	if x.own == nil {
		return
	}
	x.own.mu.Lock()
	defer x.own.mu.Unlock()
	u := x.own.unmatched[route]
	if u == nil {
		u = &unmatched{}
		x.own.unmatched[route] = u
	}
	u.count++
	u.at, u.event, u.repository = x.now(), event, repo
}

// webhookSecret resolves an entry's webhook_secret among its selected
// secrets.
func (x *Extension) webhookSecret(e *entry) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		name := e.ingress.Settings().WebhookSecret
		if name == "" {
			return "", ErrCredential
		}
		return x.secrets(e.scope, "")(ctx, name)
	}
}

// Tasks: one bounded projection pass per entry every few seconds, the
// managed webhooks pointed at the public URL, the git tokens of ended
// executions revoked, and the accounts of the logins the config names looked up.
func (x *Extension) Tasks() []inproc.Task {
	if x.own == nil {
		return nil
	}
	return []inproc.Task{
		{Name: "projection", Pace: projectionPace, Plan: x.planProjection},
		{Name: "webhooks", Pace: time.Second, Plan: x.planHooks},
		{Name: "git_credentials", Pace: gitTokenPace, Plan: x.planGitTokens},
		{Name: "hand_backs", Pace: projectionPace, Plan: x.planHandBacks},
		{Name: "named_logins", Pace: projectionPace, Plan: x.planNames},
	}
}

// wakeTask asks the host to run one of the tasks soon.
func (x *Extension) wakeTask(task string) {
	x.mu.Lock()
	wake := x.host.WakeTask
	x.mu.Unlock()
	if wake != nil {
		wake(task)
	}
}

// planProjection sleeps until Work changes, a comment arrives or a refused
// comment is due another try once every entry is quiet. A pass that did anything, or left a code, keeps the pace.
func (x *Extension) planProjection(ctx context.Context) (inproc.TaskPlan, error) {
	if err := x.project(ctx); err != nil {
		return inproc.TaskPlan{}, err
	}
	entries := x.list()
	var next time.Time
	x.own.mu.Lock()
	busy := x.own.projected
	x.own.mu.Unlock()
	if busy {
		return inproc.TaskPlan{}, nil
	}
	for _, e := range entries {
		x.own.mu.Lock()
		code := e.projection
		x.own.mu.Unlock()
		if code != "" {
			return inproc.TaskPlan{}, nil
		}
		quiet, at, err := e.projector.Quiet(ctx)
		if err != nil || !quiet {
			return inproc.TaskPlan{}, nil
		}
		if !at.IsZero() && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	x.own.mu.Lock()
	defer x.own.mu.Unlock()
	for _, g := range x.own.grants {
		if !g.lapsed {
			return inproc.TaskPlan{}, nil // a post there is still to finish
		}
	}
	return inproc.TaskPlan{Next: next, Families: []string{TypeCommentHuman}, Work: true}, nil
}

// followGrants makes the registry's grants those where a post may be
// unfinished, and returns the ones a pass can finish posts under.
func (x *Extension) followGrants(ctx context.Context) ([]*grantPass, error) {
	x.mu.Lock()
	t := x.tools
	x.mu.Unlock()
	if t == nil {
		return nil, nil
	}
	kept, err := t.grantsKept(ctx, false)
	if err != nil {
		return nil, err
	}
	var out []*grantPass
	now := map[grant]*grantPass{}
	for _, g := range kept {
		src, ok := t.grantSource(g)
		p := &grantPass{grant: g, projector: src.Projector, lapsed: !ok}
		x.own.mu.Lock()
		was := x.own.grants[g]
		if was != nil && ok {
			p.projection, p.cause = was.projection, was.cause
		}
		x.own.mu.Unlock()
		now[g] = p
		if ok {
			out = append(out, p)
		} else if h := x.svc(); h.Log != nil && (was == nil || !was.lapsed) {
			h.Log.Warn("github post left unfinished: no binding in the scope may act as its connection any more", "scope", string(g.Scope), "connection", g.Connection, "repository", g.Repo)
		}
	}
	x.own.mu.Lock()
	x.own.grants = now
	x.own.mu.Unlock()
	return out, nil
}

// planHooks sleeps until a managed hook's retry or delivery read is due, or
// a delivery GitHub couldn't make is to be looked for or sent again, and is
// idle while none is: a new public URL or entry reaches the task through
// configure, and the host wakes it when a secret changes.
func (x *Extension) planHooks(ctx context.Context) (inproc.TaskPlan, error) {
	if err := x.manageHooks(ctx); err != nil {
		return inproc.TaskPlan{}, err
	}
	r := x.own
	r.mu.Lock()
	public := r.public
	r.mu.Unlock()
	if public == "" {
		return inproc.TaskPlan{Idle: true}, nil
	}
	next, wanted := x.recoveryDue()
	if wanted && next.IsZero() {
		return inproc.TaskPlan{}, nil
	}
	for _, e := range x.list() {
		s := e.ingress.Settings()
		r.mu.Lock()
		shared, st := e.shared, r.hooks[s.Namespace]
		var due time.Time
		if st != nil {
			switch {
			case st.code != "ok" && st.code != "dry_run":
				due = st.next
			case st.code == "ok" && st.id != "":
				due = st.checked.Add(hookCheckEvery)
			}
		}
		r.mu.Unlock()
		if !s.ManageWebhook || s.WebhookSecret == "" || shared {
			continue
		}
		if st == nil {
			return inproc.TaskPlan{}, nil
		}
		if !due.IsZero() && (next.IsZero() || due.Before(next)) {
			next = due
		}
	}
	if next.IsZero() {
		return inproc.TaskPlan{Idle: true}, nil
	}
	return inproc.TaskPlan{Next: next}, nil
}

// planGitTokens is idle while no token is out; minting one wakes it.
func (x *Extension) planGitTokens(ctx context.Context) (inproc.TaskPlan, error) {
	if err := x.sweepGitTokens(ctx); err != nil {
		return inproc.TaskPlan{}, err
	}
	x.mu.Lock()
	t := x.tools
	x.mu.Unlock()
	if t != nil && t.HasGitTokens() {
		return inproc.TaskPlan{}, nil
	}
	return inproc.TaskPlan{Idle: true}, nil
}

// planHandBacks wakes the merges that wait on agents who have handed back
// (Tools.WakeRefused), then sleeps until Work changes. Its first pass after a
// start judges them by this release's rules. It names no time, so a merge
// that waits is no obligation of a stopped daemon.
func (x *Extension) planHandBacks(ctx context.Context) (inproc.TaskPlan, error) {
	x.mu.Lock()
	t := x.tools
	x.mu.Unlock()
	if t == nil {
		return inproc.TaskPlan{}, nil
	}
	if err := t.WakeRefused(ctx); err != nil {
		return inproc.TaskPlan{}, err
	}
	return inproc.TaskPlan{Work: true}, nil
}

// projecting is one thing a projection pass covers: an entry, or a
// repository only a binding grants. code and cause are its own, under the
// registry's lock.
type projecting struct {
	name        string
	code, cause *string
	converge    func(ctx context.Context, limit int) (ProjectionResult, error)
}

// project converges the entries, and finishes what agents posted where only
// a binding grants the repository, in turn: starting after the one the last
// pass reached, so a pass its deadline cuts short never starves the later
// ones; one the deadline interrupted keeps its last code.
func (x *Extension) project(ctx context.Context) error {
	ctx = spendFor(ctx, forPosts)
	var all []projecting
	for _, e := range x.list() {
		converge := e.projector.Converge
		if x.own.converge != nil {
			converge = func(ctx context.Context, limit int) (ProjectionResult, error) { return x.own.converge(ctx, e, limit) }
		}
		all = append(all, projecting{name: e.name, code: &e.projection, cause: &e.cause, converge: converge})
	}
	grants, unread := x.followGrants(ctx)
	for _, g := range grants {
		all = append(all, projecting{name: g.grant.name(), code: &g.projection, cause: &g.cause, converge: g.projector.finishGrant})
	}
	x.own.mu.Lock()
	start := x.own.next
	x.own.projected = false
	x.own.mu.Unlock()
	for i := range all {
		k := (start + i) % len(all)
		e := all[k]
		if ctx.Err() != nil {
			break
		}
		res, err := e.converge(ctx, passLimit)
		code, cause := strings.Join(res.Codes, ","), ""
		if err != nil && code == "" && ctx.Err() == nil {
			if code = projectionCode(err); code == storeFailed {
				// projectionCode calls any error it doesn't know
				// store_failed, so it may not be the store's.
				cause = cmp.Or(inproc.HostAnswer(err), inproc.InLog)
			}
			if h := x.svc(); h.Log != nil {
				h.Log.Warn("github projection failed", "name", e.name, "code", code, "error", err.Error())
			}
		}
		x.own.mu.Lock()
		if ctx.Err() == nil {
			*e.code, *e.cause = code, cause
		}
		x.own.projected = x.own.projected || res.Labeled+res.Posted+res.Recovered+res.Reacted > 0
		x.own.next = k + 1
		x.own.mu.Unlock()
	}
	// An apply during the pass may have let go of an entry it covered.
	entries := x.list()
	var codes []string
	x.own.mu.Lock()
	for _, e := range entries {
		if e.projection != "" {
			codes = append(codes, e.projection)
		}
	}
	for _, g := range grants {
		if g.projection != "" {
			codes = append(codes, g.projection)
		}
	}
	x.own.mu.Unlock()
	x.report("projection", strings.Join(codes, ","))
	return unread
}

// storeFailed is a projection pass the host's store failed or refused.
const storeFailed = "store_failed"

// projectionCode is the code of a projection pass that failed outside any
// one GitHub write: every write's failure is a code of its own (stage:code),
// so what is left is a GitHub read (CallCode's codes, http_<status> for
// another status) or the host's store (store_failed). Neither is a webhook.
func projectionCode(err error) string {
	var limit *RateLimitError
	var status *StatusError
	switch {
	case errors.Is(err, ErrCredential), errors.As(err, &limit):
		return CallCode(err)
	case errors.As(err, &status):
		return errorCode(err)
	}
	return storeFailed
}

// manageHooks keeps each manage_webhook entry's repository webhook pointed at
// the public URL, enabled, and signing with the entry's current secret, then
// has GitHub send again what it couldn't deliver to the entries' own hooks. A
// dry run (daemon or entry) only reports what it would do.
func (x *Extension) manageHooks(ctx context.Context) error {
	ctx = spendFor(ctx, forHooks)
	r := x.own
	r.mu.Lock()
	public := r.public
	r.mu.Unlock()
	if public == "" {
		return nil
	}
	code := ""
	for _, e := range x.list() {
		s := e.ingress.Settings()
		r.mu.Lock()
		shared := e.shared
		r.mu.Unlock()
		if !s.ManageWebhook || s.WebhookSecret == "" || shared {
			continue
		}
		target := public + "/" + e.name
		r.mu.Lock()
		st := r.hooks[s.Namespace]
		due := st == nil || !(st.url == target && (st.code == "ok" || st.code == "dry_run") || x.now().Before(st.next))
		var was hook
		if st != nil {
			was = *st
		}
		check := !due && st.code == "ok" && st.id != "" && !x.now().Before(st.checked.Add(hookCheckEvery))
		r.mu.Unlock()
		// Until the hook has a changed secret every delivery is refused, so
		// giving it one waits for neither the next check nor the allowance.
		if !due && x.hookSecretChanged(ctx, e, was.given) {
			due, check = true, false
		}
		if !due && !check {
			continue
		}
		if check {
			// Whether the hook still stands can wait for the allowance.
			if at := e.client.spareFrom(ctx, s.Repo); !at.IsZero() {
				r.mu.Lock()
				st.checked = at.Add(-hookCheckEvery)
				r.mu.Unlock()
				continue
			}
		}
		// A standing hook is compared too: its secret may have been
		// rotated, or the hook disabled or edited, since it was written.
		next := &hook{url: target, id: was.id, written: was.written, code: "ok"}
		if was.url == target {
			next.checked, next.delivery, next.failing = was.checked, was.delivery, was.failing
		}
		cx, cancel := context.WithTimeout(ctx, hookCallTimeout)
		secret, err := x.webhookSecret(e)(cx)
		wrote := false
		if err == nil {
			next.given = hookSecretDigest(secret)
			dry := x.svc().DryRun || s.Projection.DryRun
			var h ManagedHook
			h, wrote, err = e.client.EnsureWebhook(cx, s.Repo, target, "/"+e.name, secret, ManagedHook{ID: was.id, Written: was.written}, dry)
			next.id, next.written = h.ID, h.Written
			if dry {
				next.code = "dry_run"
			}
			if err == nil && wrote {
				// GitHub keeps the last delivery's result across a
				// write; a ping replaces it with one to the hook as it is
				// now, so the first read comes soon after one. Without the
				// ping, the read waits a full interval, for a real
				// delivery to replace the old result.
				next.checked, next.delivery, next.failing = x.now(), "", false
				if perr := e.client.PingWebhook(cx, s.Repo, next.id); perr != nil {
					if h := x.svc(); h.Log != nil {
						h.Log.Warn("github hook ping failed; its last delivery is read again later", "name", e.name, "code", CallCode(perr))
					}
				} else {
					next.checked = x.now().Add(hookPingWait - hookCheckEvery)
				}
			}
		}
		cancel()
		if err != nil {
			next.code, next.next = CallCode(err), x.now().Add(hookRetry)
		}
		r.mu.Lock()
		r.hooks[s.Namespace] = next
		r.mu.Unlock()
		if check && err == nil && !wrote {
			x.readDelivery(ctx, e, s.Namespace, next.id)
		}
	}
	entries := x.list()
	r.mu.Lock()
	for _, e := range entries {
		st := r.hooks[e.ingress.Settings().Namespace]
		switch {
		case st == nil:
		case st.code != "ok" && st.code != "dry_run":
			code = st.code
		case st.failing && code == "":
			code = "hook_delivery_failing"
		}
	}
	r.mu.Unlock()
	x.report("webhook", code)
	x.recoverDeliveries(ctx, public)
	return nil
}

// hookSecretChanged says whether an entry's webhook_secret is no longer the
// one its hook was given. It first asks for the value deliveries are checked
// with. The host holds that, and drops it when it learns of a change, so a
// pass that finds none costs no keychain lookup or command. The value held can
// also be the older one, when the change was made where the host doesn't see it
// and the hook's own check has found it, so a difference is looked up afresh.
func (x *Extension) hookSecretChanged(ctx context.Context, e *entry, given string) bool {
	ctx, cancel := context.WithTimeout(ctx, hookCallTimeout)
	defer cancel()
	for _, ctx := range []context.Context{extension.WithDeliveryCheck(ctx), ctx} {
		secret, err := x.webhookSecret(e)(ctx)
		if err != nil || hookSecretDigest(secret) == given {
			return false
		}
	}
	return true
}

// readDelivery reads back from GitHub how the hook's last delivery went, so
// doctor shows whether deliveries arrive and not only that the hook is set.
// A failed read keeps the last answer and waits for the next interval.
func (x *Extension) readDelivery(ctx context.Context, e *entry, ns, id string) {
	cx, cancel := context.WithTimeout(ctx, hookCallTimeout)
	d, err := e.client.HookDelivery(cx, e.ingress.Settings().Repo, id)
	cancel()
	r := x.own
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.hooks[ns]
	if st == nil || st.id != id {
		return
	}
	st.checked = x.now()
	if err == nil {
		st.delivery, st.failing = d.Describe(), d.Failing()
	}
}

// sweepGitTokens revokes the git tokens of every execution that isn't
// running: those whose segment ended without SegmentEnded (a stop, a lost
// lease) or whose revocation failed.
func (x *Extension) sweepGitTokens(ctx context.Context) error {
	x.mu.Lock()
	t := x.tools
	x.mu.Unlock()
	if t == nil {
		return nil
	}
	store := x.svc().Store
	err := t.SweepGitTokens(ctx, func(ids []domain.ID) (map[domain.ID]bool, error) {
		var live map[domain.ID]bool
		err := store.Transact(ctx, storage.Guard{Now: x.now()}, func(tx storage.Tx) error {
			live = map[domain.ID]bool{}
			for _, id := range ids {
				e, err := tx.Execution(id)
				if errors.Is(err, storage.ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				live[id] = e.State == domain.ExecutionRunning
			}
			return nil
		})
		return live, err
	})
	code := ""
	if err != nil && ctx.Err() == nil {
		code = "revoke_failed"
	}
	x.report("git_credentials", code)
	return nil
}

// SegmentEnded revokes the git tokens the tools minted for an execution
// (github.git.credential, for the toolbelt's git transport) once its segment has
// ended. One GitHub couldn't be told about is left for the sweep.
func (x *Extension) SegmentEnded(ctx context.Context, execution domain.ID) {
	x.mu.Lock()
	t := x.tools
	x.mu.Unlock()
	if t == nil {
		return
	}
	if err := t.RevokeGitTokens(ctx, execution); err != nil {
		x.report("git_credentials", "revoke_failed")
	}
}

// RunEnvironment is the git environment of a run whose Work a GitHub entry
// owns (the tools' git transport or credential helper, and bot identity).
func (x *Extension) RunEnvironment(ctx context.Context, r extension.RunEnvironmentRequest) (map[string]string, error) {
	x.mu.Lock()
	t := x.tools
	x.mu.Unlock()
	if t == nil {
		if readsOnly(r.Operations) {
			return nil, fmt.Errorf("github git: %s: %w", OpGitRead, extension.ErrUnsupported)
		}
		return nil, nil
	}
	return t.RunEnvironment(ctx, r)
}

// Actions is the scope's one provider, for every entry there together: a host
// that runs this as a package reaches a scope's actions through one, and only
// what a number names says which entry a claim is for.
func (x *Extension) Actions(scope domain.ID) map[string]extension.ActionProvider {
	a := Actions{Store: x.svc().Store}
	for _, e := range x.list() {
		if e.scope == scope {
			a.Entries = append(a.Entries, e.ingress)
		}
	}
	if len(a.Entries) == 0 {
		return nil
	}
	return map[string]extension.ActionProvider{Type: a}
}

// Annotate contributes the entries' context for Work they own.
func (x *Extension) Annotate(_ context.Context, w domain.Work) []inproc.Annotation {
	var out []inproc.Annotation
	for _, e := range x.list() {
		lines, ok := Annotate(e.ingress.Settings(), e.client.Web(), w)
		if !ok {
			continue
		}
		for _, l := range lines {
			out = append(out, inproc.Annotation{Source: e.name, Name: l.Name, Value: l.Value})
		}
	}
	return out
}

// ownView is the entries as the doctor checks read them. Reconcile health
// is the host's reconcile_lag check.
func (x *Extension) ownView() View {
	r := x.own
	v := View{Failed: map[string]string{}}
	r.mu.Lock()
	for ns, code := range r.failed {
		v.Failed[ns] = code
	}
	r.mu.Unlock()
	for _, e := range x.list() {
		r.mu.Lock()
		ve := ViewEntry{Name: e.name, Scope: e.scope, Connection: e.connection, Client: e.client, Settings: e.ingress.Settings(), Projection: e.projection, ProjectionCause: e.cause, Stale: e.stale}
		r.mu.Unlock()
		if until, paused := e.client.PausedUntil(); paused {
			ve.PausedUntil = until
		}
		v.Entries = append(v.Entries, ve)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for g, p := range r.grants {
		if p.lapsed || p.projection != "" {
			v.Unfinished = append(v.Unfinished, ViewUnfinished{Name: g.name(), Lapsed: p.lapsed, Projection: p.projection, ProjectionCause: p.cause})
		}
	}
	return v
}

// hookItems are the entries' webhook routes and hooks for the github
// check, warning on a failed hook update.
func (x *Extension) hookItems(raise func(status, code string)) map[string]string {
	out := map[string]string{}
	r := x.own
	for _, e := range x.list() {
		s := e.ingress.Settings()
		r.mu.Lock()
		shared := e.shared
		r.mu.Unlock()
		var items []string
		if shared {
			items = append(items, "POST /"+Type+"/"+e.connection+" (the connection's webhook)", "failed deliveries to it aren't sent again")
			if s.ManageWebhook {
				raise(inproc.CheckWarn, "manage_webhook_ignored")
				items = append(items, "manage_webhook ignored: the connection's webhook delivers this repository's deliveries; turn it off")
			}
		}
		if s.WebhookSecret == "" {
			if !shared {
				items = append(items, "no webhook_secret (not mounted; reconcile only)")
			}
			out[s.Namespace] = strings.Join(items, "; ")
			continue
		}
		item := "POST /" + e.name
		r.mu.Lock()
		st := r.hooks[s.Namespace]
		r.mu.Unlock()
		switch {
		case st != nil:
			item += "; hook " + st.code
			if st.code != "ok" && st.code != "dry_run" {
				raise(inproc.CheckWarn, st.code)
			} else if st.delivery != "" {
				item += "; " + st.delivery
				if st.failing {
					item += " (hook_delivery_failing: GitHub's deliveries are not arriving)"
					raise(inproc.CheckWarn, "hook_delivery_failing")
				}
			}
		case s.ManageWebhook && !shared:
			item += "; hook pending"
		}
		if !shared {
			r.mu.Lock()
			lost := r.recoveryItem(e)
			r.mu.Unlock()
			if lost != "" {
				item += "; " + lost
			}
		}
		out[s.Namespace] = strings.Join(append(items, item), "; ")
	}
	return out
}

// unmatchedItems are the webhook routes' deliveries that no entry was for.
func (x *Extension) unmatchedItems() []string {
	if x.own == nil {
		return nil
	}
	x.own.mu.Lock()
	defer x.own.mu.Unlock()
	var out []string
	for route, u := range x.own.unmatched {
		what := u.event
		if u.repository != "" {
			what += " for " + u.repository
		}
		out = append(out, fmt.Sprintf("POST /%s: %d deliveries for no configured entry (answered 421), the last %s at %s", route, u.count, what, u.at.UTC().Format(time.RFC3339)))
	}
	return out
}
