package email

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/email/playbooks"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// Options are what a test puts in place of the world.
type Options struct {
	// LookupTXT reads DNS for DKIM keys; default the machine's resolver.
	LookupTXT func(ctx context.Context, name string) ([]string, error)
	// TLS is the base of the mail connections' TLS configuration.
	TLS *tls.Config
}

// Extension is the email extension.
type Extension struct {
	o Options
	h inproc.Host

	mu      sync.Mutex
	entries map[string]*entry // by registration name
	failed  map[string]string // entries that couldn't be registered, and why
	stopped bool
	// stopping ends the watchers, which watchers counts.
	stopping context.Context
	stop     context.CancelFunc
	watchers sync.WaitGroup
}

// entry is a registered `email` entry.
type entry struct {
	x         *Extension
	name      string // email/<scope>/<name>
	scope     domain.ID
	namespace string
	book      book

	// taking is held while a message is judged and kept, and sending while
	// one is sent, so that neither happens twice at once.
	taking, sending sync.Mutex

	mu  sync.Mutex
	set Settings
	via transport
	// wiring is what via was made from, to tell when it has to be made again.
	wiring string
	// unwatch ends via's watcher.
	unwatch context.CancelFunc
	state   health
}

// health is how an entry's mail is doing, for doctor and the next pass.
type health struct {
	// due is when the mailbox is next read, and read when it last was.
	due, read time.Time
	// failures is how many passes in a row failed, and code and detail why
	// the last did.
	failures     int
	code, detail string
	// listening is that the server is telling of new mail (IDLE).
	listening bool
	// checking is how many messages wait for their sender to be checked.
	checking int
	// refused is why the host last refused a message's Event, "" when it
	// takes them.
	refused string
	// sending is why the last pass over the outbox failed.
	sending string
	pruned  time.Time
}

// New returns the email extension.
func New() *Extension { return NewWith(Options{}) }

// NewWith is New for a test.
func NewWith(o Options) *Extension {
	if o.LookupTXT == nil {
		o.LookupTXT = net.DefaultResolver.LookupTXT
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Extension{o: o, entries: map[string]*entry{}, failed: map[string]string{}, stopping: ctx, stop: cancel}
}

var (
	_ inproc.Typed       = (*Extension)(nil)
	_ inproc.Operator    = (*Extension)(nil)
	_ inproc.Declarer    = (*Extension)(nil)
	_ inproc.Router      = (*Extension)(nil)
	_ inproc.Starter     = (*Extension)(nil)
	_ inproc.Stopper     = (*Extension)(nil)
	_ inproc.Configurer  = (*Extension)(nil)
	_ inproc.Ingester    = (*Extension)(nil)
	_ inproc.Webhooker   = (*Extension)(nil)
	_ inproc.Tooled      = (*Extension)(nil)
	_ inproc.Tasker      = (*Extension)(nil)
	_ inproc.Checker     = (*Extension)(nil)
	_ inproc.Renderer    = (*Extension)(nil)
	_ inproc.Playbooker  = (*Extension)(nil)
	_ inproc.SetupFlower = (*Extension)(nil)

	_ extension.AddressProvider = (*Extension)(nil)
	_ extension.EventDescriber  = (*Extension)(nil)
)

func (*Extension) Name() string { return Type }

// SetupFlow is `open-conduit init email` (inproc.SetupFlower).
func (x *Extension) SetupFlow() extension.Setup { return Setup{tls: x.o.TLS} }

func (*Extension) Types() []inproc.ConfigType {
	return []inproc.ConfigType{
		{Kind: protocol.ValidateConnection, Type: Type, Validate: func(c json.RawMessage, _ []string) error { return ValidateConnection(c) }, Fields: connectionFields()},
		{Kind: protocol.ValidateExtension, Type: Type, Connection: Type, Ingress: true, Validate: ValidateExtension, Bindings: entryBindings, Sources: entrySources, Fields: entryFields()},
		{Kind: protocol.ValidateRoute, Type: Type, Validate: func(c json.RawMessage, _ []string) error { return ValidateRoute(c) }, Fields: routeFields()},
	}
}

// entrySources are the sources an entry registers (inproc.ConfigType.Sources).
// Configure leaves out an entry that doesn't parse or names another scope.
func entrySources(e protocol.ConfigEntry) ([]extension.Source, error) {
	s, err := ParseExtension(e.Config)
	if err != nil || s.Scope != e.ScopeID {
		return nil, err
	}
	return []extension.Source{{Namespace: s.Namespace, ScopeID: domain.ID(e.ScopeID)}}, nil
}

func (*Extension) Operations() []string { return Operations() }

func (*Extension) Declarations() []extension.Operation { return Declared() }

func (*Extension) Routes() map[string]extension.RouteHandler {
	return map[string]extension.RouteHandler{Type: Route{}}
}

func (*Extension) Playbooks() map[string]string { return playbooks.All() }

func (*Extension) Render(_ context.Context, e domain.Event) (string, bool) { return RenderEvent(e) }

func (x *Extension) Start(_ context.Context, h inproc.Host) error {
	if h.Store == nil {
		return storage.ErrInvalid
	}
	x.h = h
	return nil
}

// Stop ends the watchers and closes the connections. A message being taken in
// or sent is finished by the next daemon (book, outbox).
func (x *Extension) Stop() {
	x.mu.Lock()
	x.stopped = true
	entries := slices.Collect(maps.Values(x.entries))
	x.mu.Unlock()
	x.stop()
	x.watchers.Wait()
	for _, e := range entries {
		e.release()
	}
}

func (x *Extension) now() time.Time {
	if x.h.Now != nil {
		return x.h.Now()
	}
	return time.Now()
}

func (x *Extension) wakeTask(task string) {
	if x.h.WakeTask != nil {
		x.h.WakeTask(task)
	}
}

// dry reports whether an entry sends nothing.
func (x *Extension) dry(s Settings) bool { return x.h.DryRun || s.DryRun }

func (e *entry) settings() Settings {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.set
}

func (e *entry) mail() transport {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.via
}

func (e *entry) health() health {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state
}

func (e *entry) note(fn func(*health)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	fn(&e.state)
}

func (e *entry) transact(ctx context.Context, fn func(storage.Tx) error) error {
	return e.x.h.Store.Transact(ctx, storage.Guard{Now: e.x.now()}, fn)
}

func (e *entry) view(ctx context.Context, fn func(storage.Tx) error) error {
	return storage.View(ctx, e.x.h.Store, e.x.now(), fn)
}

// list is the registered entries, by name.
func (x *Extension) list() []*entry {
	x.mu.Lock()
	defer x.mu.Unlock()
	return slices.SortedFunc(maps.Values(x.entries), func(a, b *entry) int { return strings.Compare(a.name, b.name) })
}

// entryName is the registration name of an entry's source, and its webhook's
// path.
func entryName(e protocol.ConfigEntry) string { return Type + "/" + e.ScopeID + "/" + e.Name }

// Configure makes the registered entries those the config names. Everything an
// entry sets takes effect at once: what it says is read as each message comes,
// and a mailbox or a platform that changed is connected to anew.
func (x *Extension) Configure(ctx context.Context, p protocol.ConfigureParams) {
	named, failed := map[string]bool{}, map[string]string{}
	for _, c := range p.Entries {
		if c.Type != Type {
			continue
		}
		set, err := ParseExtension(c.Config)
		if err != nil || set.Scope != c.ScopeID {
			continue
		}
		name := entryName(c)
		if err := x.register(name, c, set); err != "" {
			failed[name] = err
			continue
		}
		named[name] = true
	}
	x.mu.Lock()
	var gone []*entry
	for name, e := range x.entries {
		if !named[name] {
			gone = append(gone, e)
			delete(x.entries, name)
		}
	}
	x.failed = failed
	codes := slices.Sorted(maps.Values(failed))
	x.mu.Unlock()
	for _, e := range gone {
		e.release()
	}
	if x.h.Report != nil {
		x.h.Report(strings.Join(slices.Compact(codes), ","))
	}
	x.wakeTask(taskReceive)
	x.wakeTask(taskSend)
	x.wakeTask(taskFailures)
}

// register makes or updates an entry, and answers a code when it can't.
func (x *Extension) register(name string, c protocol.ConfigEntry, set Settings) string {
	if c.Connection == nil {
		return "email_connection_required"
	}
	cfg, err := ParseConnection(c.Connection.Config)
	if err != nil {
		return "email_connection_invalid"
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	e := x.entries[name]
	if e != nil && e.namespace != set.Namespace {
		// Another source: the host lets the old one go too.
		go e.release()
		e = nil
	}
	if e == nil {
		for _, other := range x.entries {
			if other.namespace == set.Namespace && other.name != name {
				return "namespace_in_use"
			}
		}
		e = &entry{x: x, name: name, scope: domain.ID(c.ScopeID), namespace: set.Namespace, book: newBook(set.Namespace)}
		x.entries[name] = e
	}
	wiring := digest(c.Connection.ID, string(c.Connection.Config))
	e.mu.Lock()
	defer e.mu.Unlock()
	e.set = set
	e.state.due = time.Time{} // what was changed may be why the last pass failed
	if e.via != nil && e.wiring == wiring {
		return ""
	}
	if e.unwatch != nil {
		e.unwatch()
		go e.via.close()
	}
	e.wiring, e.unwatch, e.state = wiring, nil, health{}
	secret := func(name string) func(context.Context) (string, error) {
		return x.secret(e.scope, c.Connection.ID, name)
	}
	if cfg.Platform != nil {
		e.via = &platform{url: cfg.Platform.URL, secret: secret(SecretSigning), http: &http.Client{Timeout: sendTimeout}, now: x.now}
		return ""
	}
	m := &mailbox{cfg: cfg, password: secret(SecretPassword), tls: x.o.TLS}
	e.via = m
	if x.stopped {
		return ""
	}
	watched, unwatch := context.WithCancel(x.stopping)
	e.unwatch = unwatch
	x.watchers.Add(1)
	go func() {
		defer x.watchers.Done()
		m.watch(watched, func() {
			e.note(func(h *health) { h.due = time.Time{} })
			x.wakeTask(taskReceive)
		}, func(up bool) {
			e.note(func(h *health) { h.listening = up })
		})
	}()
	return ""
}

// release lets go of an entry the config no longer names.
func (e *entry) release() {
	e.mu.Lock()
	via, unwatch := e.via, e.unwatch
	e.mu.Unlock()
	if unwatch != nil {
		unwatch()
	}
	if via != nil {
		go via.close() // which waits for whatever is using it
	}
}

// secret resolves one of a connection's secrets as it is needed.
func (x *Extension) secret(scope domain.ID, connection, name string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if x.h.Secrets != nil {
			if values, err := x.h.Secrets(ctx, scope, connection, []string{name}); err == nil && values[name] != "" {
				return values[name], nil
			}
		}
		return "", &mailError{codeCredential, "the connection's " + name + " couldn't be read: is it in secret_refs, and does it resolve?"}
	}
}

func (x *Extension) Sources() []inproc.Source {
	var out []inproc.Source
	for _, e := range x.list() {
		out = append(out, inproc.Source{Name: e.name, Source: extension.Source{Namespace: e.namespace, ScopeID: e.scope}, Ingress: ingress{e}})
	}
	return out
}

// Webhook serves the requests a platform hands messages over in, for an entry
// on one (POST /email/<scope>/<entry>).
func (x *Extension) Webhook(path string) http.Handler {
	x.mu.Lock()
	e := x.entries[Type+"/"+path]
	x.mu.Unlock()
	if e == nil {
		return nil
	}
	p, ok := e.mail().(*platform)
	if !ok {
		return nil
	}
	return e.handler(p)
}

// DeliveryAddresses are where a platform hands messages over, for each entry
// on one. Every request is signed, so the address is no secret.
func (x *Extension) DeliveryAddresses(context.Context) ([]extension.DeliveryAddress, error) {
	var out []extension.DeliveryAddress
	for _, e := range x.list() {
		if _, ok := e.mail().(*platform); ok {
			out = append(out, extension.DeliveryAddress{Source: e.name, Name: "messages", Path: "/" + e.name})
		}
	}
	return out, nil
}

// The extension's tasks.
const (
	taskReceive  = "receive"
	taskSend     = "send"
	taskFailures = "failures"
)

// Tasks: reading mailboxes and handing the log's news to the host, sending what
// is still to send, and telling people whose message's run failed.
func (x *Extension) Tasks() []inproc.Task {
	return []inproc.Task{
		{Name: taskReceive, Pace: 5 * time.Second, Plan: x.receive},
		{Name: taskSend, Pace: 5 * time.Second, Plan: x.send},
		{Name: taskFailures, Pace: 5 * time.Second, Plan: x.tellFailures},
	}
}

const (
	// passTimeout bounds a pass, within the minute the host gives a task.
	passTimeout = 55 * time.Second
	maxBackoff  = 15 * time.Minute
)

// each runs fn for every entry at once, so that one whose server hangs holds
// back no other.
func (x *Extension) each(ctx context.Context, fn func(context.Context, *entry)) {
	limited, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, e := range x.list() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn(limited, e)
		}()
	}
	wg.Wait()
}

// receive reads each mailbox that is due, delivers what the host has yet to
// accept, and once a day forgets what the log no longer needs.
func (x *Extension) receive(ctx context.Context) (inproc.TaskPlan, error) {
	var mu sync.Mutex
	next, soon := x.now().Add(day), false
	x.each(ctx, func(ctx context.Context, e *entry) {
		if m, ok := e.mail().(*mailbox); ok {
			at := e.read(ctx, m)
			mu.Lock()
			if at.Before(next) {
				next = at
			}
			mu.Unlock()
		}
		err := e.pushWaiting(ctx)
		refused := ""
		if err != nil {
			refused = "the host didn't take a message"
			if why := inproc.HostAnswer(err); why != "" {
				refused += " (" + why + ")"
			}
			if x.h.Log != nil {
				x.h.Log.Warn("email not delivered to the host", "entry", e.name, "error", err.Error())
			}
			mu.Lock()
			soon = true
			mu.Unlock()
		}
		e.note(func(h *health) { h.refused = refused })
		if err == nil {
			e.forget(ctx)
		}
	})
	if err := ctx.Err(); err != nil {
		return inproc.TaskPlan{}, err
	}
	if soon {
		return inproc.TaskPlan{}, nil
	}
	return inproc.TaskPlan{Next: next}, nil
}

// read is an entry's pass over its mailbox when it is due, and answers when
// the next one is.
func (e *entry) read(ctx context.Context, m *mailbox) time.Time {
	now := e.x.now()
	if h := e.health(); h.due.After(now) {
		return h.due
	}
	// A pass that is told of more mail as it goes is due again at once.
	e.note(func(h *health) { h.due = now.Add(maxBackoff) })
	began := e.health().due
	more, waiting, err := m.pull(ctx, e)
	code, detail := failure(err)
	set := e.settings()
	var due time.Time
	e.note(func(h *health) {
		changed := h.code != code
		h.code, h.detail, h.checking = code, detail, waiting
		wait := set.Poll
		switch {
		case err != nil:
			h.failures++
			wait = min(checkEvery<<min(h.failures-1, 10), maxBackoff)
			if changed && e.x.h.Log != nil {
				e.x.h.Log.Warn("email mailbox not read", "entry", e.name, "code", code, "detail", detail)
			}
		default:
			h.failures, h.read = 0, now
			if wait == 0 {
				if wait = DefaultPoll; h.listening {
					wait = DefaultIdlePoll
				}
			}
			if waiting > 0 {
				wait = min(wait, checkEvery)
			}
			if more {
				wait = 0
			}
		}
		switch {
		case h.due.Equal(began):
			h.due = now.Add(wait)
		case h.due.IsZero():
			h.due = now
		}
		due = h.due
	})
	return due
}

// forget deletes, once a day, what the log keeps no longer.
func (e *entry) forget(ctx context.Context) {
	now := e.x.now()
	if h := e.health(); now.Sub(h.pruned) < day {
		return
	}
	var keys []string
	history := e.settings().History
	if err := e.view(ctx, func(tx storage.Tx) (err error) {
		keys, err = e.book.old(tx, history, now)
		return err
	}); err != nil {
		return // tomorrow's pass, or the next daemon's, does it
	}
	for len(keys) > 0 {
		n := min(len(keys), 200)
		batch := keys[:n]
		if e.transact(ctx, func(tx storage.Tx) error {
			for _, k := range batch {
				if err := tx.Delete(e.book.ns, k); err != nil {
					return err
				}
			}
			return nil
		}) != nil {
			return
		}
		keys = keys[n:]
	}
	if e.transact(ctx, func(tx storage.Tx) error { return put(tx, e.book.ns, "pruned", now.Add(-history).UTC()) }) == nil {
		e.note(func(h *health) { h.pruned = now })
	}
}

// send tries each message that is still to be sent and due.
func (x *Extension) send(ctx context.Context) (inproc.TaskPlan, error) {
	var mu sync.Mutex
	var next time.Time
	var failed error
	x.each(ctx, func(ctx context.Context, e *entry) {
		if x.dry(e.settings()) {
			return
		}
		at, err := e.drain(ctx)
		why := ""
		if err != nil {
			why = "the outbox couldn't be read"
		}
		e.note(func(h *health) { h.sending = why })
		mu.Lock()
		defer mu.Unlock()
		failed = errors.Join(failed, err)
		if !at.IsZero() && (next.IsZero() || at.Before(next)) {
			next = at
		}
	})
	if failed != nil {
		return inproc.TaskPlan{}, failed
	}
	return inproc.TaskPlan{Next: next, Idle: next.IsZero()}, nil
}
