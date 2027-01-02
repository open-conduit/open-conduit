package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	"github.com/open-conduit/open-conduit/extensions/slack/playbooks"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// Slack as an in-process extension, composed by the host through the
// public contract alone (#357). Each enabled scope's `slack` entry
// registers an ingress pair (push over Socket Mode by default, or the
// Events API on the webhook listener; and reconcile), the `slack` route
// starts `slack.conversation` Work per thread, the projector posts marked
// replies from outcomes and tool intents, and the slack.* operations join
// every generation's toolbelt. extensions/slack/pkg serves the same pieces out of
// process.

type source struct {
	name  string
	scope domain.ID
	// settings are shared with ingress and projector.
	settings  *liveSettings
	client    *Client
	ingress   *Ingress
	projector *Projector
	socket    *Socket // receiver socket only
	// stop ends the socket's receiver, nil until it is started.
	stop context.CancelFunc
	// replies is the last projection pass's code, and cause why the pass
	// failed when that wasn't Slack's answer (inproc.HostAnswer).
	replies, cause string
	// deliver is the code of the last failed delivery to the host ("" once
	// one succeeds): an unregistered source refuses every push.
	deliver string
	// connection is the entry's connection, and shared whether it names a
	// signing_secret, so its Events API Request URL delivers to the entry
	// (receiver http).
	connection string
	shared     bool
	// stale is that the applied config changes the entry in a way it takes
	// only at a restart.
	stale bool
}

// unmatched records the callbacks a webhook route verified that no entry
// was for, for the slack check.
type unmatched struct {
	count         int
	at            time.Time
	team, channel string
}

// Extension is the Slack extension.
type Extension struct {
	// projected says the last projection pass wrote something.
	projected bool
	h         inproc.Host
	tools     *Tools
	// book holds the entries' start points and marked threads (claims.go),
	// which the route reads.
	book *Book

	mu      sync.Mutex
	sources map[string]*source // by namespace, the entries the applied config names
	failed  map[string]string
	next    int // the entry the next projection pass starts at
	codes   map[string]string
	// unmatched is by route ("slack/<connection>" or an entry's name).
	unmatched map[string]*unmatched
	// refused are the messages refused lately because no entry watched
	// their channel (refusedStarts), oldest first. changing keeps a callback
	// from being refused while follow adds its channel.
	refused  []turnedAway
	changing sync.RWMutex
	sockets  sync.WaitGroup
	// presses are the button presses taken over HTTP, each acted on
	// detached from its request (pressing counts them, up to maxPresses).
	presses  sync.WaitGroup
	pressing int
	stop     context.CancelFunc
	stopped  bool
	stopping context.Context
}

// New returns the Slack extension.
func New() *Extension {
	ctx, cancel := context.WithCancel(context.Background())
	return &Extension{book: NewBook(), sources: map[string]*source{}, failed: map[string]string{}, codes: map[string]string{}, unmatched: map[string]*unmatched{}, stopping: ctx, stop: cancel}
}

var (
	_ inproc.Typed         = (*Extension)(nil)
	_ inproc.Operator      = (*Extension)(nil)
	_ inproc.Declarer      = (*Extension)(nil)
	_ inproc.Router        = (*Extension)(nil)
	_ inproc.Starter       = (*Extension)(nil)
	_ inproc.Stopper       = (*Extension)(nil)
	_ inproc.Configurer    = (*Extension)(nil)
	_ inproc.Ingester      = (*Extension)(nil)
	_ inproc.Webhooker     = (*Extension)(nil)
	_ inproc.WebhookPather = (*Extension)(nil)
	_ inproc.Tooled        = (*Extension)(nil)
	_ inproc.Tasker        = (*Extension)(nil)
	_ inproc.Checker       = (*Extension)(nil)
	_ inproc.Renderer      = (*Extension)(nil)
	_ inproc.Playbooker    = (*Extension)(nil)

	_ extension.AddressProvider = (*Extension)(nil)
)

func (*Extension) Name() string { return Type }

// SetupFlow is `open-conduit init slack` (inproc.SetupFlower).
func (*Extension) SetupFlow() extension.Setup { return Setup{} }

func (*Extension) Types() []inproc.ConfigType {
	return []inproc.ConfigType{
		{Kind: protocol.ValidateConnection, Type: Type, Validate: func(c json.RawMessage, _ []string) error { return ValidateConnection(c) }, Fields: connectionFields()},
		{Kind: protocol.ValidateExtension, Type: Type, Connection: Type, Ingress: true, Validate: ValidateExtension, Bindings: entryBindings, Sources: entrySources, Fields: entryFields(), Choices: []string{fieldChannels}},
		{Kind: protocol.ValidateRoute, Type: Type, Validate: func(c json.RawMessage, _ []string) error { return ValidateRoute(c) }, Fields: routeFields()},
	}
}

func (*Extension) Operations() []string { return Operations() }

func (*Extension) Declarations() []extension.Operation { return Declared() }

func (x *Extension) Routes() map[string]extension.RouteHandler {
	return map[string]extension.RouteHandler{Type: Route{Book: x.book, Names: x.knownName}}
}

// knownName is the name ingress last read for a person who writes in an
// entry's workspace, "" for none.
func (x *Extension) knownName(namespace, user string) string {
	x.mu.Lock()
	s := x.sources[namespace]
	x.mu.Unlock()
	if s == nil {
		return ""
	}
	return s.client.KnownName(user)
}

func (*Extension) Playbooks() map[string]string { return playbooks.All() }

// renderLimit bounds asking Slack what the app may read while an Event is
// rendered, which the host itself gives five seconds.
const renderLimit = 2 * time.Second

func (x *Extension) Render(ctx context.Context, e domain.Event) (string, bool) {
	return renderEvent(e, func() string {
		x.mu.Lock()
		s := x.sources[e.Source]
		x.mu.Unlock()
		if s == nil {
			return ""
		}
		ctx, cancel := context.WithTimeout(ctx, renderLimit)
		defer cancel()
		if s.client.lacksFiles(ctx, deniedTTL) {
			return noFilesScope
		}
		return ""
	})
}

func (x *Extension) Start(_ context.Context, h inproc.Host) error {
	x.h = h
	tools, err := NewTools(ToolsOptions{Store: h.Store, Sources: x.toolSources, Now: x.now, Artifacts: h.Artifacts})
	if err != nil {
		return err
	}
	x.tools = tools
	return nil
}

// Stop ends the Socket Mode receivers. Their unacknowledged envelopes are
// redelivered by Slack, and reconcile recovers the rest.
func (x *Extension) Stop() {
	// startSockets starts no receiver once stopped is set, and setting it
	// under mu waits out one in progress, so Wait sees every Add.
	x.mu.Lock()
	x.stopped = true
	x.mu.Unlock()
	x.stop()
	x.sockets.Wait()
	x.presses.Wait()
}

func (x *Extension) Registration() extension.Registration {
	if x.tools == nil {
		return extension.Registration{}
	}
	return x.tools.Registration()
}

// accept accepts an Event of a sealed family (a posted thread's
// TypeThreadOpened, a reply's TypeFeedback, a refused message's TypeRefused)
// through the host, derived from its cause when it has one (ProjectorOptions.Accept).
func (x *Extension) accept(tx storage.Tx, scope, parent domain.ID, e domain.Event) error {
	var err error
	switch {
	case parent != "" && x.h.AcceptDerivedInTx != nil:
		_, _, err = x.h.AcceptDerivedInTx(tx, scope, parent, e)
	case x.h.AcceptInTx != nil:
		_, _, err = x.h.AcceptInTx(tx, scope, e)
	default:
		err = storage.ErrInvalid
	}
	return err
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
	for _, t := range []string{"register", "projection"} {
		if c := x.codes[t]; c != "" {
			codes = append(codes, c)
		}
	}
	x.mu.Unlock()
	if x.h.Report != nil {
		x.h.Report(strings.Join(codes, ","))
	}
}

// codeError is a fixed, secret-free registration diagnostic.
type codeError string

func (e codeError) Error() string { return string(e) }

// Configure makes the registered entries those the config names. It lets go
// of one the config no longer names, or now names in another scope or for
// another namespace: the host refuses this extension a scope the config
// doesn't have, so every pass over an entry kept there would fail. Then it
// registers every enabled scope's entry not yet registered, and gives each
// registered one what an entry takes without a restart (follow). The rest of a
// registration is immutable, so an entry changed in any other way keeps its
// own until restart and reports restart_required.
func (x *Extension) Configure(ctx context.Context, p protocol.ConfigureParams) {
	type key struct{ namespace, name string }
	named, namespaces := map[key]bool{}, map[string]bool{}
	var entries []protocol.ConfigEntry
	var parsed []Settings // each entry's
	for _, e := range p.Entries {
		if e.Type != Type {
			continue
		}
		settings, err := ParseExtension(e.Config, e.Secrets)
		if err != nil || settings.Scope != e.ScopeID {
			continue
		}
		if x.h.DryRun {
			settings.Projection.DryRun = true
		}
		named[key{settings.Namespace, entryName(e)}], namespaces[settings.Namespace] = true, true
		entries, parsed = append(entries, e), append(parsed, settings)
	}
	x.mu.Lock()
	for ns, s := range x.sources {
		if !named[key{ns, s.name}] {
			delete(x.sources, ns)
			// Slack redelivers what the socket hadn't acknowledged to
			// another of the app's, such as the moved entry's new one.
			if s.stop != nil {
				s.stop()
			}
		}
	}
	for ns := range x.failed {
		if !namespaces[ns] {
			delete(x.failed, ns)
		}
	}
	x.mu.Unlock()
	stale := map[string]bool{} // by namespace
	for i, e := range entries {
		settings := parsed[i]
		x.mu.Lock()
		prev, ok := x.sources[settings.Namespace]
		x.mu.Unlock()
		if ok && prev.name != entryName(e) {
			stale[settings.Namespace] = true // another entry holds the namespace
			continue
		}
		var err error
		if ok {
			now := prev.settings.get().following(settings)
			same := e.Connection != nil && prev.connection == e.Connection.ID
			if !same || !reflect.DeepEqual(now, settings) {
				stale[settings.Namespace] = true
			}
			if e.Connection != nil {
				x.mu.Lock()
				prev.shared = same && slices.Contains(e.Connection.Secrets, SecretSigning)
				x.mu.Unlock()
			}
			err = x.follow(ctx, prev, now)
		} else {
			err = x.add(ctx, e, settings)
		}
		code := ""
		if err != nil {
			var named codeError
			if code = ErrorCode(err); errors.As(err, &named) {
				code = string(named)
			}
		}
		x.mu.Lock()
		if code != "" {
			x.failed[settings.Namespace] = code
		} else {
			delete(x.failed, settings.Namespace)
		}
		x.mu.Unlock()
	}
	x.mu.Lock()
	x.dropUnmatchedLocked()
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
	x.wakeTask("sockets") // a socket of this process's may not be started yet
}

// entryName is the registration name of e's source, and its webhook's path.
func entryName(e protocol.ConfigEntry) string { return Type + "/" + e.ScopeID + "/" + e.Name }

func (x *Extension) add(ctx context.Context, e protocol.ConfigEntry, settings Settings) error {
	if e.Connection == nil {
		return codeError("slack_connection_required")
	}
	cfg, err := ParseConnection(e.Connection.Config)
	if err != nil {
		return codeError("slack_connection_invalid")
	}
	scope, conn := domain.ID(e.ScopeID), e.Connection.ID
	secrets := func(ctx context.Context, name string) (string, error) {
		values, err := x.h.Secrets(ctx, scope, conn, []string{name})
		if err != nil {
			return "", ErrCredential
		}
		return values[name], nil
	}
	client, err := NewClient(cfg, secrets, ClientOptions{Now: x.now})
	if err != nil {
		return err
	}
	projector, err := NewProjector(ProjectorOptions{Store: x.h.Store, Client: client, Settings: settings, Now: x.now, Log: x.h.Log,
		Actions: x.h.Actions, Act: x.h.Act, Requests: x.h.Requests, Opened: x.h.OpenedInTx, Accept: x.accept, Cancel: x.h.CancelWork, Retry: x.h.Retry, Hold: x.h.Hold, Pending: x.h.Pending,
		Wake: func() { x.wakeTask("projection") }})
	if err != nil {
		return err
	}
	if err := x.recordStarts(ctx, settings, entryName(e), conn); err != nil {
		return err
	}
	s := &source{name: entryName(e), scope: scope, settings: projector.settings, client: client, projector: projector,
		connection: conn, shared: slices.Contains(e.Connection.Secrets, SecretSigning)}
	s.ingress = NewIngress(settings, client, x.now, IngressOptions{ActiveThreads: x.activeThreads(settings),
		StartPoint: func(channel string) (time.Time, bool) { return settings.StartPoint(x.book, channel) },
		Unowned:    x.unowned(settings), Foreign: x.foreign(s.settings), Posted: x.posted, Log: x.h.Log,
		Recorded: func(channel, thread string) (ForeignReplies, bool) {
			return x.book.Foreign(settings.Namespace, channel, thread)
		}})
	s.ingress.settings = s.settings
	if settings.Receiver == ReceiverSocket {
		name := s.name
		s.socket = NewSocket(client, SocketOptions{Now: x.now, Interact: func(ctx context.Context, payload []byte) {
			if err := projector.Interact(ctx, payload); err != nil && x.h.Log != nil {
				x.h.Log.Warn("slack button press not taken", "name", name, "code", ErrorCode(err))
			}
		}})
	}
	x.mu.Lock()
	x.sources[settings.Namespace] = s
	x.mu.Unlock()
	return nil
}

// recordStarts records the start point of each of the entry's channels the
// first time this daemon registers it, before its source ingests anything
// there, so the route reads it for every Event of the channel. name and conn
// are the entry's registration name and its connection.
func (x *Extension) recordStarts(ctx context.Context, settings Settings, name, conn string) error {
	if x.h.Store == nil {
		return codeError("slack_state_unavailable")
	}
	refused := x.refusedStarts(settings, name, conn)
	var reg Registration
	if err := x.h.Store.Transact(ctx, storage.Guard{Now: x.now()}, func(tx storage.Tx) error {
		var err error
		reg, err = Register(tx, settings.Namespace, settings.StartChannels(), refused, x.now())
		return err
	}); err != nil {
		return codeError("slack_state_unavailable")
	}
	x.book.Load(reg)
	return nil
}

// push hands a delivery to the host, which answers after durable
// acceptance; the receiver acknowledges Slack only after it returns. A
// refusal is kept for the entry's doctor line.
func (x *Extension) push(s *source) func(context.Context, extension.Delivery) error {
	return func(ctx context.Context, d extension.Delivery) error {
		err := x.h.Deliver(ctx, s.name, d)
		code := ""
		if err != nil {
			code = "deliver_failed"
		}
		x.mu.Lock()
		s.deliver = code
		x.mu.Unlock()
		return err
	}
}

// startSockets starts the Socket Mode receiver of every registered entry
// that has none running yet. It runs as a task, so after configure has
// registered the entries' sources. A receiver stops when its entry is let go
// (Configure) or with the daemon; its unacknowledged envelopes are redelivered
// by Slack and reconcile recovers the rest.
func (x *Extension) startSockets(context.Context) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, s := range x.sources {
		if s.socket == nil || s.stop != nil || x.stopped {
			continue
		}
		ctx, stop := context.WithCancel(x.stopping)
		s.stop = stop
		x.sockets.Add(1)
		go func(s *source) {
			defer x.sockets.Done()
			s.socket.Run(ctx, x.push(s))
		}(s)
	}
	return nil
}

// activeThreads lists the threads live Work owns in an entry's namespace,
// so reconcile keeps reading their replies after the parent leaves the
// history window. It only reads durable state.
func (x *Extension) activeThreads(s Settings) func(context.Context) (map[string][]string, error) {
	return func(ctx context.Context) (map[string][]string, error) {
		var out map[string][]string
		err := x.h.Store.Transact(ctx, storage.Guard{Now: x.now()}, func(tx storage.Tx) error {
			out = map[string][]string{}
			works, err := tx.QueryWorks(storage.WorkQuery{ScopeID: domain.ID(s.Scope), States: storage.LiveWorkStates})
			for _, w := range works {
				for _, h := range heldThreads(w, s.Namespace) {
					out[h.channel] = append(out[h.channel], h.thread)
				}
			}
			return err
		})
		return out, err
	}
}

// unowned reports which of a channel's threads no Work in the entry's
// namespace holds the thread's key for, finished or not. It only reads
// durable state.
func (x *Extension) unowned(s Settings) func(context.Context, string, []string) (map[string]bool, error) {
	return func(ctx context.Context, channel string, threads []string) (map[string]bool, error) {
		var out map[string]bool
		err := storage.View(ctx, x.h.Store, x.now(), func(tx storage.Tx) error {
			out = map[string]bool{}
			for _, t := range threads {
				_, err := tx.WorkByCorrelation(domain.CorrelationKey{Source: s.Namespace, ExternalID: ThreadKey(channel, t)})
				switch {
				case errors.Is(err, storage.ErrNotFound):
					out[t] = true
				case err != nil:
					return err
				}
			}
			return nil
		})
		return out, err
	}
}

// foreign records the threads no Work here owns whose markers name Work
// this daemon has no record of (in any namespace), with when the latest such
// replies were posted, so the route can refuse the messages they count against
// (Settings.against), and returns what is now recorded of each. A marker naming
// Work that exists here (another entry's reply in a shared channel) records
// nothing.
func (x *Extension) foreign(entry *liveSettings) func(context.Context, string, map[string]Marks) (map[string]ForeignReplies, error) {
	return func(ctx context.Context, channel string, marked map[string]Marks) (map[string]ForeignReplies, error) {
		s := entry.get()
		var recorded, found map[string]ForeignReplies // found are those to record
		fresh := 0                                    // kept from being claimed, and weren't before
		err := x.h.Store.Transact(ctx, storage.Guard{Now: x.now()}, func(tx storage.Tx) error {
			recorded, found, fresh = map[string]ForeignReplies{}, map[string]ForeignReplies{}, 0
			for t, marks := range marked {
				was, known := x.book.Foreign(s.Namespace, channel, t)
				next := ForeignReplies{App: s.BotUser}
				for id, r := range marks {
					if known && s.tellsOwn(was) && was.latest(r) == was.Replies {
						continue
					}
					if _, err := tx.Work(domain.ID(id)); errors.Is(err, storage.ErrNotFound) {
						next.Replies = next.latest(r)
					} else if err != nil {
						return err
					}
				}
				now := next
				if known {
					now = was.merge(next)
				}
				if !next.Last.IsZero() && !now.equal(was) {
					found[t] = next
				} else if !known {
					continue
				} else {
					now = was
				}
				recorded[t] = now
				if s.keeps(now) && !(known && s.keeps(was)) {
					fresh++
				}
			}
			return MarkForeign(tx, s.Namespace, channel, found, x.now())
		})
		if err != nil {
			return nil, err
		}
		x.book.Remember(s.Namespace, channel, found)
		if fresh > 0 && x.h.Log != nil {
			x.h.Log.Warn("slack threads with replies marked by Work this daemon has no record of are not claimed", "namespace", s.Namespace, "channel", channel, "threads", fresh)
		}
		return recorded, nil
	}
}

// unclaimable are how many of a channel's threads no Work here owns stay
// unclaimed for replies by Work this daemon has no record of: refused as
// things stand, and undated when earlier_daemon_stopped_at is set
// but the record doesn't say when they were posted (Ingress.learnForeign).
func (x *Extension) unclaimable(ctx context.Context, s Settings, channel string) (refused, undated int) {
	threads := x.book.ForeignThreads(s.Namespace, channel)
	maps.DeleteFunc(threads, func(_ string, r ForeignReplies) bool { return !s.keeps(r) })
	if len(threads) == 0 {
		return 0, 0
	}
	// One claimed while the setting covered it has Work here, whatever the
	// setting says now.
	unowned, err := x.unowned(s)(ctx, channel, slices.Collect(maps.Keys(threads)))
	for t, r := range threads {
		switch {
		case err == nil && !unowned[t]:
		case r.Last.IsZero() && !s.EarlierStopped.IsZero():
			undated++
		default:
			refused++
		}
	}
	return refused, undated
}

// unclaimableNotes say what unclaimable counted in a channel.
func unclaimableNotes(s Settings, channel string, refused, undated int) []string {
	marked := func(n int) string {
		return fmt.Sprintf("%s in %s %s replies marked by Work this daemon has no record of", threads(n), channel, map[bool]string{true: "has", false: "have"}[n == 1])
	}
	var notes []string
	stopped := s.EarlierStopped.Format(time.RFC3339Nano)
	switch {
	case refused > 0 && s.EarlierStopped.IsZero():
		notes = append(notes, marked(refused)+": state was not moved here, and none is claimed (restore a backup bundle to continue them, or, if the daemon that posted them has stopped for good, set the entry's earlier_daemon_stopped_at to when it did)")
	case refused > 0:
		notes = append(notes, marked(refused)+", posted since earlier_daemon_stopped_at ("+stopped+"): another daemon may still run, and none is claimed (once it has stopped for good, set earlier_daemon_stopped_at to when it did)")
	}
	if undated > 0 {
		notes = append(notes, marked(undated)+", and when they were posted isn't recorded: Slack is asked at the next message there that asks for a conversation")
	}
	return notes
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
		out = append(out, Source{Settings: s.settings.get(), Client: s.client, Projector: s.projector, Posted: x.posted})
	}
	return out
}

func (x *Extension) Sources() []inproc.Source {
	var out []inproc.Source
	for _, s := range x.list() {
		out = append(out, inproc.Source{Name: s.name, Source: extension.Source{Namespace: s.settings.get().Namespace, ScopeID: s.scope}, Ingress: s.ingress, Interval: s.settings.get().Reconcile})
	}
	return out
}

// Webhook serves the Events API of an entry with receiver http and a
// signing_secret (POST /slack/<scope>/<entry>), and of a connection that
// names a signing_secret (POST /slack/<connection>): the one Request URL of
// a Slack app, which delivers each callback to every receiver http entry of
// the connection that watches its workspace and channel.
//
// Below each, /interactivity serves the app's interactivity Request URL
// (POST /slack/<scope>/<entry>/interactivity, POST
// /slack/<connection>/interactivity): its button presses, for the entry or
// for whichever of the connection's entries the press is in.
func (x *Extension) Webhook(path string) http.Handler {
	if h := x.eventsWebhook(path); h != nil {
		return h
	}
	if base, ok := strings.CutSuffix(path, "/"+InteractivityPath); ok {
		return x.interactivityWebhook(base)
	}
	return nil
}

func (x *Extension) eventsWebhook(path string) http.Handler {
	if !strings.Contains(path, "/") {
		return x.connectionWebhook(path)
	}
	for _, s := range x.list() {
		if s.name == Type+"/"+path && s.settings.get().Receiver == ReceiverHTTP && s.settings.get().SigningSecret != "" {
			src := s
			route := func(ctx context.Context, d extension.Delivery) (Routed, error) {
				to, err := x.entriesFor(src.name, []*source{src}, d)
				if err != nil || len(to) == 0 {
					return Routed{}, err
				}
				return x.deliver(ctx, to, d)
			}
			return RoutedHandler(x.signingSecret(src), route, x.now)
		}
	}
	return nil
}

// DeliveryAddresses are the app's two Request URLs for each receiver http
// entry: the connection's when it names a signing_secret, since an app has
// one of each and that one serves all its entries, and otherwise the entry's
// own. The secret checks each callback's signature, so no URL is one.
func (x *Extension) DeliveryAddresses(context.Context) ([]extension.DeliveryAddress, error) {
	var out []extension.DeliveryAddress
	for _, s := range x.list() {
		x.mu.Lock()
		shared := s.shared
		x.mu.Unlock()
		if s.settings.get().Receiver != ReceiverHTTP || !shared && s.settings.get().SigningSecret == "" {
			continue
		}
		path := "/" + s.name
		if shared {
			path = "/" + Type + "/" + s.connection
		}
		out = append(out, extension.DeliveryAddress{Source: s.name, Name: "events", Path: path},
			extension.DeliveryAddress{Source: s.name, Name: InteractivityPath, Path: path + "/" + InteractivityPath})
	}
	return out, nil
}

// WebhookPaths are the connections' Request URLs: each connection of a
// receiver http entry that names a signing_secret.
func (x *Extension) WebhookPaths() []string {
	var out []string
	for _, s := range x.list() {
		x.mu.Lock()
		shared := s.shared
		x.mu.Unlock()
		if shared && s.settings.get().Receiver == ReceiverHTTP && !slices.Contains(out, s.connection) {
			out = append(out, s.connection)
		}
	}
	return out
}

// connectionWebhook serves the Events API of connection conn, verified with
// its signing_secret, or nil when it names none or has no receiver http
// entry.
func (x *Extension) connectionWebhook(conn string) http.Handler {
	var sources []*source
	for _, s := range x.list() {
		x.mu.Lock()
		shared := s.shared
		x.mu.Unlock()
		if s.connection == conn && shared && s.settings.get().Receiver == ReceiverHTTP {
			sources = append(sources, s)
		}
	}
	if len(sources) == 0 {
		return nil
	}
	// Any of the entries resolves the connection's secret: each is
	// authorized for its own connection.
	first := sources[0]
	secret := func(ctx context.Context) (string, error) {
		if x.h.Secrets == nil {
			return "", ErrCredential
		}
		values, err := x.h.Secrets(ctx, first.scope, conn, []string{SecretSigning})
		if err != nil || values[SecretSigning] == "" {
			return "", ErrCredential
		}
		return values[SecretSigning], nil
	}
	route := func(ctx context.Context, d extension.Delivery) (Routed, error) {
		to, err := x.entriesFor(Type+"/"+conn, sources, d)
		if err != nil || len(to) == 0 {
			return Routed{}, err
		}
		return x.deliver(ctx, to, d)
	}
	return RoutedHandler(secret, route, x.now)
}

// entriesFor are those of sources, the entries route serves, that a verified
// callback is for. One for none is refused, and recorded.
func (x *Extension) entriesFor(route string, sources []*source, d extension.Delivery) ([]*source, error) {
	teams, channel, err := Target(d)
	if err != nil {
		return nil, err
	}
	x.changing.RLock()
	defer x.changing.RUnlock()
	var to []*source
	for _, s := range sources {
		if s.ingress.For(teams, channel) {
			to = append(to, s)
		}
	}
	if len(to) == 0 {
		x.recordUnmatched(route, teams[0], channel)
		x.recordRefused(route, teams[0], channel, d)
	}
	return to, nil
}

// maxPresses bounds the presses taken over HTTP being acted on at once; a
// press beyond it is answered 503, so its presser can press again.
const maxPresses = 32

// pressTimeout bounds acting on one press taken over HTTP.
const pressTimeout = time.Minute

// interactivityWebhook serves the interactivity Request URL below the Events
// API route base (an entry's "<scope>/<entry>" or a connection's ID), with
// the same secret and the same receiver http entries, or nil when base
// serves none.
func (x *Extension) interactivityWebhook(base string) http.Handler {
	var sources []*source
	var secret func(context.Context) (string, error)
	route := Type + "/" + base + "/" + InteractivityPath
	if !strings.Contains(base, "/") {
		for _, s := range x.list() {
			x.mu.Lock()
			shared := s.shared
			x.mu.Unlock()
			if s.connection == base && shared && s.settings.get().Receiver == ReceiverHTTP {
				sources = append(sources, s)
			}
		}
		if len(sources) == 0 {
			return nil
		}
		first := sources[0]
		secret = func(ctx context.Context) (string, error) {
			if x.h.Secrets == nil {
				return "", ErrCredential
			}
			values, err := x.h.Secrets(ctx, first.scope, base, []string{SecretSigning})
			if err != nil || values[SecretSigning] == "" {
				return "", ErrCredential
			}
			return values[SecretSigning], nil
		}
	} else {
		for _, s := range x.list() {
			if s.name == Type+"/"+base && s.settings.get().Receiver == ReceiverHTTP && s.settings.get().SigningSecret != "" {
				sources, secret = []*source{s}, x.signingSecret(s)
				break
			}
		}
		if len(sources) == 0 {
			return nil
		}
	}
	return InteractivityHandler(secret, func(payload []byte) bool { return x.takePress(route, sources, payload) }, x.now)
}

// takePress acts on a press taken over HTTP, detached from its request and
// bounded by pressTimeout, in the first of sources whose workspace and
// channel it is in. A press for none of them (another workspace, a channel
// no entry observes) is recorded for the slack check and ignored. It is
// false only when it couldn't start: too many presses are in hand, or the
// daemon is stopping.
func (x *Extension) takePress(route string, sources []*source, payload []byte) bool {
	var in interaction
	_ = json.Unmarshal(payload, &in)
	var to *source
	for _, s := range sources {
		if s.settings.get().TakesPress(in.Team.ID, in.Container.ChannelID) {
			to = s
			break
		}
	}
	if to == nil {
		if in.Type == "block_actions" {
			x.recordUnmatched(route, in.Team.ID, in.Container.ChannelID)
		}
		return true
	}
	x.mu.Lock()
	if x.stopped || x.pressing >= maxPresses {
		x.mu.Unlock()
		return false
	}
	x.pressing++
	x.presses.Add(1)
	x.mu.Unlock()
	go func() {
		defer func() {
			x.mu.Lock()
			x.pressing--
			x.mu.Unlock()
			x.presses.Done()
		}()
		ctx, cancel := context.WithTimeout(x.stopping, pressTimeout)
		defer cancel()
		if err := to.projector.Interact(ctx, payload); err != nil && x.h.Log != nil {
			x.h.Log.Warn("slack button press not taken", "name", to.name, "code", ErrorCode(err))
		}
	}()
	return true
}

// deliver hands a verified callback to each entry in turn. Every entry is
// tried even after one fails, so Slack's retry finds the rest already
// accepted; any failure fails the whole. A refusal is kept for the entry's
// doctor line.
func (x *Extension) deliver(ctx context.Context, to []*source, d extension.Delivery) (Routed, error) {
	out := Routed{Entries: len(to), Duplicate: true}
	var failed error
	for _, s := range to {
		var err error
		if x.h.DeliverAdded != nil {
			var accepted []domain.AcceptedEvent
			var added []bool
			accepted, added, err = x.h.DeliverAdded(ctx, s.name, d)
			if err == nil && (len(accepted) == 0 || slices.Contains(added, true)) {
				out.Duplicate = false
			}
		} else {
			out.Duplicate = false
			err = x.push(s)(ctx, d)
		}
		code := ""
		if err != nil {
			failed, code = extension.WorstRefusal(failed, err), "deliver_failed"
		}
		x.mu.Lock()
		s.deliver = code
		x.mu.Unlock()
	}
	if failed != nil {
		return Routed{}, failed
	}
	return out, nil
}

// recordUnmatched records a verified callback that no entry of route was
// for: another workspace, a channel no entry watches, or an event in no
// channel.
func (x *Extension) recordUnmatched(route, team, channel string) {
	if x.h.Log != nil {
		x.h.Log.Warn("slack callback for no configured entry", "route", route, "team", team, "channel", channel)
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	u := x.unmatched[route]
	if u == nil {
		u = &unmatched{}
		x.unmatched[route] = u
	}
	u.count++
	u.at, u.team, u.channel = x.now(), team, channel
}

// dropUnmatchedLocked forgets the callbacks of routes no registered entry
// serves any more, and of those whose last callback an entry would now take.
func (x *Extension) dropUnmatchedLocked() {
	served, taken := map[string]bool{}, map[string]bool{}
	for _, s := range x.sources {
		for _, route := range []string{s.name, Type + "/" + s.connection} {
			for _, r := range []string{route, route + "/" + InteractivityPath} {
				u := x.unmatched[r]
				served[r], taken[r] = true, taken[r] || u != nil && s.settings.get().TakesPress(u.team, u.channel)
			}
		}
	}
	for route := range x.unmatched {
		if !served[route] || taken[route] {
			delete(x.unmatched, route)
		}
	}
}

// unmatchedItems are the webhook routes' callbacks that no entry was for.
func (x *Extension) unmatchedItems() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	var out []string
	for route, u := range x.unmatched {
		what := "team " + u.team
		if u.channel != "" {
			what += " channel " + u.channel
		} else {
			what += " in no channel"
		}
		if strings.HasSuffix(route, "/"+InteractivityPath) {
			out = append(out, fmt.Sprintf("POST /%s: %d button presses for no configured entry (acknowledged and ignored), the last from %s at %s", route, u.count, what, u.at.UTC().Format(time.RFC3339)))
			continue
		}
		out = append(out, fmt.Sprintf("POST /%s: %d callbacks for no configured entry (answered 421), the last from %s at %s", route, u.count, what, u.at.UTC().Format(time.RFC3339)))
	}
	return out
}

// signingSecret resolves an entry's signing_secret among its selected
// secrets.
func (x *Extension) signingSecret(s *source) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		name := s.settings.get().SigningSecret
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

// Tasks: the Socket Mode receivers started once their sources are
// registered, and one bounded reply pass every few seconds.
func (x *Extension) Tasks() []inproc.Task {
	return []inproc.Task{
		{Name: "sockets", Pace: time.Second, Plan: x.planSockets},
		{Name: "projection", Pace: 5 * time.Second, Plan: x.planProjection},
	}
}

// planSockets is idle once each socket is started: each keeps itself
// connected, and configure wakes the task for a new one.
func (x *Extension) planSockets(ctx context.Context) (inproc.TaskPlan, error) {
	if err := x.startSockets(ctx); err != nil {
		return inproc.TaskPlan{}, err
	}
	return inproc.TaskPlan{Idle: true}, nil
}

// planProjection sleeps until Work changes once every entry is quiet. A pass
// that did anything or left a code keeps the pace, since a bounded pass may
// have left more.
func (x *Extension) planProjection(ctx context.Context) (inproc.TaskPlan, error) {
	if err := x.project(ctx); err != nil {
		return inproc.TaskPlan{}, err
	}
	x.mu.Lock()
	busy := x.projected
	x.mu.Unlock()
	if busy {
		return inproc.TaskPlan{}, nil
	}
	for _, s := range x.list() {
		x.mu.Lock()
		code := s.replies
		x.mu.Unlock()
		if code != "" {
			return inproc.TaskPlan{}, nil
		}
		if quiet, err := s.projector.Quiet(ctx); err != nil || !quiet {
			return inproc.TaskPlan{}, nil
		}
	}
	return inproc.TaskPlan{Work: true}, nil
}

func (x *Extension) wakeTask(task string) {
	if x.h.WakeTask != nil {
		x.h.WakeTask(task)
	}
}

// project converges the entries in turn, starting after the one the last
// pass reached, so a pass its deadline cuts short never starves the later
// entries; one the deadline interrupted keeps its last code.
func (x *Extension) project(ctx context.Context) error {
	sources := x.list()
	x.mu.Lock()
	start := x.next
	x.projected = false
	x.mu.Unlock()
	for i := range sources {
		k := (start + i) % len(sources)
		s := sources[k]
		if ctx.Err() != nil {
			break
		}
		res, err := s.projector.Converge(ctx, 100)
		code, cause := strings.Join(res.Codes, ","), inproc.HostAnswer(err)
		if err != nil && code == "" && ctx.Err() == nil {
			if code = ErrorCode(err); code == unknownFailure && cause == "" {
				cause = inproc.InLog
			}
			if x.h.Log != nil {
				x.h.Log.Warn("slack projection failed", "name", s.name, "code", code, "error", err.Error())
			}
		}
		x.mu.Lock()
		if ctx.Err() == nil {
			s.replies, s.cause = code, cause
		}
		x.projected = x.projected || res.Posted+res.Recovered+res.Failed+res.Progress > 0
		x.next = k + 1
		x.mu.Unlock()
	}
	// An apply during the pass may have let go of an entry it covered.
	sources = x.list()
	var codes []string
	x.mu.Lock()
	for _, s := range sources {
		if s.replies != "" {
			codes = append(codes, s.replies)
		}
	}
	x.mu.Unlock()
	x.report("projection", strings.Join(codes, ","))
	return nil
}

func (x *Extension) Checks() []inproc.Check {
	return []inproc.Check{{Run: x.check}, {Deep: true, Run: x.authCheck}, inproc.ConfigCheck(reviewConfig)}
}

var rank = map[string]int{inproc.CheckOK: 0, inproc.CheckInfo: 1, inproc.CheckWarn: 2, inproc.CheckFail: 3}

// maxUnreadNotes bounds the channels and threads check names for one entry.
const maxUnreadNotes = 10

// check reports registration, rate-limit, reply, receiver and socket state
// per entry. Reconcile health is the host's reconcile_lag check, which names
// only the first channel or thread a scan couldn't read; this one names the
// others. It makes no service calls; slack_auth tests credentials.
func (x *Extension) check(ctx context.Context, _ protocol.CheckConfig) inproc.CheckResult {
	check := inproc.CheckResult{Name: "slack", Status: inproc.CheckOK, Code: "ok"}
	raise := func(status, code string) {
		if rank[status] > rank[check.Status] {
			check.Status, check.Code = status, code
		}
	}
	x.mu.Lock()
	failed := map[string]string{}
	for ns, c := range x.failed {
		failed[ns] = c
	}
	x.mu.Unlock()
	sources := x.list()
	if len(sources) == 0 && len(failed) == 0 {
		check.Status, check.Code, check.Detail = inproc.CheckInfo, "not_configured", "no Slack entries are configured"
		return check
	}
	for ns, code := range failed {
		raise(inproc.CheckFail, code)
		what := "not registered"
		if slices.ContainsFunc(sources, func(s *source) bool { return s.settings.get().Namespace == ns }) {
			what = "added channels not watched yet" // follow
		}
		check.Items = append(check.Items, ns+": "+what+" ("+code+")")
	}
	for _, s := range sources {
		set := s.settings.get()
		var notes []string
		x.mu.Lock()
		deliver, replies, cause, stale := s.deliver, s.replies, s.cause, s.stale
		x.mu.Unlock()
		if stale {
			raise(inproc.CheckWarn, inproc.CodeRestartRequired)
			notes = append(notes, inproc.RestartRequired(s.name))
		}
		if until, paused := s.client.PausedUntil(); paused {
			raise(inproc.CheckWarn, "rate_limited")
			notes = append(notes, "rate limited until "+until.UTC().Format(time.RFC3339))
		}
		if deliver != "" {
			raise(inproc.CheckFail, deliver)
			notes = append(notes, "deliveries refused by the host (is the source registered? see extension_ingress)")
		}
		if replies != "" {
			raise(inproc.CheckWarn, "replies_failing")
			note := "replies " + replies
			if cause != "" {
				note += " (" + cause + ")"
			}
			notes = append(notes, note)
		}
		refused, err := s.projector.refusals(ctx)
		if err != nil {
			raise(inproc.CheckWarn, "state_unreadable")
			notes = append(notes, "whether Slack refused messages couldn't be read ("+ErrorCode(err)+")")
		}
		if refused.others.n > 0 {
			raise(inproc.CheckWarn, "messages_refused")
			notes = append(notes, refused.othersNote())
		}
		if set.Progress && refused.progress.n > 0 {
			raise(inproc.CheckWarn, "progress_refused")
			notes = append(notes, refused.progressNote())
		}
		notes = append(notes, fmt.Sprintf("%d channels, start %s, receiver %s", len(set.Channels), set.Start, set.Receiver))
		if set.DirectMessages {
			notes = append(notes, "direct messages on")
		}
		notes = append(notes, x.startNote(set))
		if unread := s.ingress.Unread(); len(unread) > 0 {
			raise(inproc.CheckWarn, "channels_unread")
			for _, u := range unread[:min(len(unread), maxUnreadNotes)] {
				notes = append(notes, u.Message)
			}
			if n := len(unread) - maxUnreadNotes; n > 0 {
				notes = append(notes, fmt.Sprintf("%d more channels or threads that couldn't be read", n))
			}
		}
		unclaimed := s.ingress.Unclaimed()
		chans := append([]string{}, set.Channels...)
		for ch := range unclaimed {
			if IsDirect(ch) {
				chans = append(chans, ch)
			}
		}
		for _, ch := range x.book.ForeignChannels(set.Namespace) {
			if IsDirect(ch) && !slices.Contains(chans, ch) {
				chans = append(chans, ch)
			}
		}
		for _, ch := range chans {
			refused, undated := x.unclaimable(ctx, set, ch)
			if refused > 0 {
				raise(inproc.CheckWarn, "state_not_moved")
			}
			notes = append(notes, unclaimableNotes(set, ch, refused, undated)...)
			if n := unclaimed[ch].BeforeStart; n > 0 {
				notes = append(notes, fmt.Sprintf("%s in %s began before its start point and %s not claimed (claim_from %s)", threads(n), ch, map[bool]string{true: "is", false: "are"}[n == 1], set.claimFrom()))
			}
		}
		switch set.Receiver {
		case ReceiverHTTP:
			x.mu.Lock()
			shared := s.shared
			x.mu.Unlock()
			switch {
			case shared:
				notes = append(notes, "POST /"+Type+"/"+s.connection+" (the connection's; set it as the app's Events API Request URL)",
					"POST /"+Type+"/"+s.connection+"/"+InteractivityPath+" (set it as the app's Interactivity Request URL)")
			case set.SigningSecret == "":
				raise(inproc.CheckWarn, "receiver_unmounted")
				notes = append(notes, "receiver http has no route: name a signing_secret on the entry or the connection")
			}
			if set.SigningSecret != "" {
				notes = append(notes, "POST /"+s.name+" (the entry's own)", "POST /"+s.name+"/"+InteractivityPath+" (the entry's own Interactivity Request URL)")
			}
		case ReceiverSocket:
			st := s.socket.Status()
			switch {
			case st.Connected:
				notes = append(notes, fmt.Sprintf("socket connected (%d acknowledged)", st.Acked))
			case st.LastError != "":
				raise(inproc.CheckWarn, "socket_"+st.LastError)
				notes = append(notes, "socket down ("+st.LastError+"), retrying at "+st.RetryUntil.UTC().Format(time.RFC3339))
			default:
				notes = append(notes, "socket connecting")
			}
			if st.Unacked > 0 {
				notes = append(notes, fmt.Sprintf("%d envelopes left unacknowledged for redelivery", st.Unacked))
			}
		default:
			notes = append(notes, "reconcile only")
			if left := unpressable(set); len(left) > 0 {
				raise(inproc.CheckWarn, "presses_unreceived")
				notes = append(notes, "receiver none takes no button presses, so "+strings.Join(left, ", ")+" "+map[bool]string{true: "is", false: "are"}[len(left) == 1]+" left out (prompts ask for a reply in the thread instead; use receiver socket or http for buttons)")
			}
		}
		if x.h.DryRun || set.Projection.DryRun {
			notes = append(notes, "dry run (no Slack writes)")
		}
		check.Items = append(check.Items, set.Namespace+": "+strings.Join(notes, "; "))
	}
	check.Items = append(check.Items, x.unmatchedItems()...)
	sort.Strings(check.Items)
	return check
}

// unpressable are the buttons set turns on that an entry without presses
// (Settings.Presses) leaves out.
func unpressable(set Settings) []string {
	var out []string
	if set.Progress && len(set.StopUsers) > 0 {
		out = append(out, "the progress message's Stop")
	}
	if set.Feedback {
		out = append(out, "the feedback buttons")
	}
	if set.RequestMessages {
		out = append(out, "request messages")
	}
	return out
}

func threads(n int) string {
	if n == 1 {
		return "1 thread"
	}
	return fmt.Sprintf("%d threads", n)
}

// startNote says from when the entry claims threads no Work owns.
func (x *Extension) startNote(set Settings) string {
	if set.Claim == ClaimAll {
		return "claims threads of any age (claim_from all)"
	}
	var first, last time.Time
	missing, chans := 0, set.StartChannels()
	for _, ch := range chans {
		t, ok := set.StartPoint(x.book, ch)
		if !ok {
			missing++
			continue
		}
		if first.IsZero() || t.Before(first) {
			first = t
		}
		if t.After(last) {
			last = t
		}
	}
	switch {
	case missing == len(chans):
		return "no start point recorded yet"
	case first.Equal(last):
		return "claims threads begun from " + first.UTC().Format(time.RFC3339) + " (claim_from " + set.claimFrom() + ")"
	}
	return "claims threads begun from each channel's start point, " + first.UTC().Format(time.RFC3339) + " to " + last.UTC().Format(time.RFC3339) + " (claim_from " + set.claimFrom() + ")"
}

// authCheck (check_secrets only) runs the connection test per entry
// (CheckAuth: team, bot user and the granted scopes compared with the
// manifest). It reports codes, never the reference or the token. It also warns
// of an entry that hears people of other workspaces on a binding that runs
// unconfined.
func (x *Extension) authCheck(ctx context.Context, cfg protocol.CheckConfig) inproc.CheckResult {
	check := inproc.CheckResult{Name: "slack_auth", Status: inproc.CheckOK, Code: "verified"}
	sources := x.list()
	if len(sources) == 0 {
		check.Status, check.Code = inproc.CheckInfo, "not_configured"
		return check
	}
	for _, s := range sources {
		cx, cancel := context.WithTimeout(ctx, 20*time.Second)
		r := CheckAuth(cx, s.client, s.settings.get())
		cancel()
		status := inproc.CheckOK
		switch r.Severity {
		case DoctorFail:
			status = inproc.CheckFail
		case DoctorWarn:
			status = inproc.CheckWarn
		}
		if set := s.settings.get(); set.AdmitExternal {
			// Work that posts is answered on its own binding, not a route's.
			if open := inproc.Unconfined(cfg, string(s.scope), Type, slices.Sorted(maps.Keys(set.Post))...); len(open) > 0 {
				r.Item += "; " + inproc.OutsideUnconfined([]string{KindExternal}, open)
				if status == inproc.CheckOK {
					status, r.Code = inproc.CheckWarn, inproc.CodeOutsideUnconfined
				}
			}
		}
		if rank[status] > rank[check.Status] {
			check.Status, check.Code = status, r.Code
		}
		check.Items = append(check.Items, s.settings.get().Namespace+": "+r.Item)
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
