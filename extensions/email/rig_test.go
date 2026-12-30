package email

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/email/emailtest"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// kv is the host's store as the extension sees it: its own records, and the
// Work, Executions and Events a test puts there. It runs every transaction
// twice, the first time for nothing, as a real store may.
type kv struct {
	mu     sync.Mutex
	data   map[string][]byte
	works  map[domain.ID]domain.Work
	execs  map[domain.ID]domain.Execution
	events map[domain.ID]domain.AcceptedEvent
	waits  []domain.Wait
	fail   error
}

type kvTx struct {
	storage.Tx
	s    *kv
	data map[string][]byte
}

func (s *kv) Transact(ctx context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.fail != nil {
		return s.fail
	}
	if err := fn(kvTx{s: s, data: maps.Clone(s.data)}); err != nil {
		return err
	}
	tx := kvTx{s: s, data: maps.Clone(s.data)}
	if err := fn(tx); err != nil {
		return err
	}
	s.data = tx.data
	return nil
}

func (t kvTx) Get(ns, key string) ([]byte, error) {
	if v, ok := t.data[ns+"|"+key]; ok {
		return v, nil
	}
	return nil, storage.ErrNotFound
}
func (t kvTx) Put(ns, key string, v []byte) error { t.data[ns+"|"+key] = v; return nil }
func (t kvTx) Delete(ns, key string) error        { delete(t.data, ns+"|"+key); return nil }
func (t kvTx) List(ns, prefix string) (out []storage.Entry, err error) {
	for _, k := range slices.Sorted(maps.Keys(t.data)) {
		if key, ok := strings.CutPrefix(k, ns+"|"); ok && strings.HasPrefix(key, prefix) {
			out = append(out, storage.Entry{Key: key, Value: t.data[k]})
		}
	}
	return out, nil
}
func found[T any](m map[domain.ID]T, id domain.ID) (T, error) {
	v, ok := m[id]
	if !ok {
		return v, storage.ErrNotFound
	}
	return v, nil
}
func (t kvTx) Work(id domain.ID) (domain.Work, error)           { return found(t.s.works, id) }
func (t kvTx) Execution(id domain.ID) (domain.Execution, error) { return found(t.s.execs, id) }
func (t kvTx) Event(id domain.ID) (domain.AcceptedEvent, error) { return found(t.s.events, id) }
func (t kvTx) EventByDelivery(source, delivery string) (domain.AcceptedEvent, error) {
	for _, a := range t.s.events {
		if a.Event.Source == source && a.Event.DeliveryID == delivery {
			return a, nil
		}
	}
	return domain.AcceptedEvent{}, storage.ErrNotFound
}
func (t kvTx) QueryWorks(q storage.WorkQuery) ([]domain.Work, error) {
	works, _ := storage.SelectWorks(slices.Collect(maps.Values(t.s.works)), q)
	return works, nil
}

// QueryExecutions answers only what storage.LatestAttempt asks.
func (t kvTx) QueryExecutions(q storage.ExecutionQuery) (out []domain.Execution, err error) {
	for _, x := range t.s.execs {
		if x.WorkID == q.WorkID && (len(out) == 0 || x.Attempt > out[0].Attempt) {
			out = []domain.Execution{x}
		}
	}
	return out, nil
}
func (t kvTx) ListWaits(work domain.ID) ([]domain.Wait, error) {
	return slices.DeleteFunc(slices.Clone(t.s.waits), func(w domain.Wait) bool { return w.WorkID != work }), nil
}

const (
	support  = "support@acme.example"
	ana      = "ana@customer.example"
	bob      = "bob@customer.example"
	password = "test-password"
	scopeID  = "desk"
)

// rig is the extension on a host of the test's own, over a mail provider that
// speaks IMAP and SMTP.
type rig struct {
	t     *testing.T
	x     *Extension
	mail  *emailtest.Server
	store *kv
	entry map[string]any
	conn  protocol.ConnectionEntry

	mu     sync.Mutex
	ahead  time.Duration
	events []domain.AcceptedEvent // in the order they were accepted
	refuse error                  // what the host answers a delivery
	woken  map[string]int
	secret map[string]string
	// retry, hold and unread are what the host says of any Work: what follows
	// its failed run, what holds it, and the Events no run of it has read.
	retry  *inproc.RetryStatus
	hold   *inproc.HoldStatus
	unread []domain.ID
	// opened is what the extension said its Work opened.
	opened []extension.Opened
}

// newRig starts the extension with one entry for support@acme.example that hears
// customer.example, changed by set.
func newRig(t *testing.T, o emailtest.Options, set map[string]any) *rig {
	t.Helper()
	if o.Security == "" {
		o.Security = "tls"
	}
	mail, err := emailtest.Start(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mail.Close)
	for _, a := range []string{support, ana, bob} {
		mail.AddUser(a, password)
	}
	return startRig(t, mail, connectionTo(mail), set)
}

func startRig(t *testing.T, mail *emailtest.Server, conn protocol.ConnectionEntry, set map[string]any) *rig {
	t.Helper()
	r := &rig{t: t, mail: mail, conn: conn, woken: map[string]int{}, secret: map[string]string{SecretPassword: password, SecretSigning: "test-signing-secret"},
		store: &kv{data: map[string][]byte{}, works: map[domain.ID]domain.Work{}, execs: map[domain.ID]domain.Execution{}, events: map[domain.ID]domain.AcceptedEvent{}},
		entry: map[string]any{"namespace": "email/support", "scope": scopeID, "addresses": []string{support}, "admit": map[string]any{"authors": []string{"customer.example"}}}}
	maps.Copy(r.entry, set)
	r.start()
	return r
}

// start starts the extension, as a daemon does over whatever state there is.
func (r *rig) start() {
	r.t.Helper()
	x := NewWith(Options{LookupTXT: r.mail.LookupTXT, TLS: r.mail.TLS()})
	r.x = x
	r.t.Cleanup(x.Stop)
	if err := x.Start(context.Background(), inproc.Host{Store: r.store, Now: r.now,
		OpenedInTx: func(_ storage.Tx, o extension.Opened) error { r.opened = append(r.opened, o); return o.Validate() },
		Secrets: func(_ context.Context, scope domain.ID, connection string, names []string) (map[string]string, error) {
			if scope != scopeID || connection != r.conn.ID {
				return nil, extension.ErrUnauthorized
			}
			out := map[string]string{}
			for _, n := range names {
				out[n] = r.secret[n]
			}
			return out, nil
		},
		WakeTask: func(task string) { r.mu.Lock(); r.woken[task]++; r.mu.Unlock() },
		Deliver: func(ctx context.Context, name string, d extension.Delivery) error {
			_, _, err := r.accept(ctx, name, d)
			return err
		},
		DeliverAdded: r.accept,
		Retry: func(context.Context, domain.ID) (s inproc.RetryStatus, failed bool, err error) {
			if r.retry != nil {
				s, failed = *r.retry, true
			}
			return s, failed, nil
		},
		Hold: func(context.Context, domain.ID) (s inproc.HoldStatus, held bool, err error) {
			if r.hold != nil {
				s, held = *r.hold, true
			}
			return s, held, nil
		},
		Pending: func(context.Context, domain.ID) (out []inproc.PendingInput, err error) {
			for _, id := range r.unread {
				out = append(out, inproc.PendingInput{EventID: id, Type: TypeMessageHuman})
			}
			return out, nil
		},
	}); err != nil {
		r.t.Fatal(err)
	}
	r.configure()
	r.receive() // the first pass only notes where the mailbox ends
}

func (r *rig) configure() {
	r.t.Helper()
	config, err := json.Marshal(r.entry)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := ValidateExtension(config, nil); err != nil {
		r.t.Fatal(err)
	}
	r.x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: scopeID, Type: Type, Name: "support", Config: config, Connection: &r.conn}}})
	if len(r.x.list()) != 1 {
		r.t.Fatalf("the entry isn't registered: %v", r.x.failed)
	}
}

func (r *rig) now() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Now().Add(r.ahead)
}

func (r *rig) advance(d time.Duration) { r.mu.Lock(); r.ahead += d; r.mu.Unlock() }

// accept is the host taking a delivery: the source's Push, and each Event kept
// once.
func (r *rig) accept(ctx context.Context, name string, d extension.Delivery) ([]domain.AcceptedEvent, []bool, error) {
	r.mu.Lock()
	refuse := r.refuse
	r.mu.Unlock()
	if refuse != nil {
		return nil, nil, refuse
	}
	for _, s := range r.x.Sources() {
		if s.Name != name {
			continue
		}
		res, err := s.Ingress.Push(ctx, s.Source, d)
		if err != nil {
			return nil, nil, err
		}
		var out []domain.AcceptedEvent
		var added []bool
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, e := range res.Events {
			i := slices.IndexFunc(r.events, func(a domain.AcceptedEvent) bool { return a.Event.DeliveryID == e.DeliveryID })
			if added = append(added, i < 0); i < 0 {
				i = len(r.events)
				r.events = append(r.events, domain.AcceptedEvent{Event: e, Sequence: uint64(i + 1)})
				r.store.mu.Lock()
				r.store.events[e.ID] = r.events[i]
				r.store.mu.Unlock()
			}
			out = append(out, r.events[i])
		}
		return out, added, nil
	}
	return nil, nil, extension.ErrInvalid
}

func (r *rig) task(name string) {
	r.t.Helper()
	for _, task := range r.x.Tasks() {
		if task.Name == name {
			if _, err := task.Plan(context.Background()); err != nil {
				r.t.Fatalf("%s: %v", name, err)
			}
		}
	}
}

// receive reads the mailbox now and hands its news to the host.
func (r *rig) receive() {
	r.t.Helper()
	for _, e := range r.x.list() {
		e.note(func(h *health) { h.due = time.Time{} })
	}
	r.task(taskReceive)
	for _, e := range r.x.list() {
		if h := e.health(); h.code != "" {
			r.t.Fatalf("the mailbox wasn't read: %s: %s", h.code, h.detail)
		}
	}
}

// message is an accepted Event as its payload.
func (r *rig) message(a domain.AcceptedEvent) MessagePayload {
	r.t.Helper()
	p, ok := payloadOf(a.Event)
	if !ok {
		r.t.Fatalf("not a message: %+v", a.Event)
	}
	return p
}

func (r *rig) accepted() []domain.AcceptedEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

// last is the latest Event, of n there must be.
func (r *rig) last(n int) (domain.AcceptedEvent, MessagePayload) {
	r.t.Helper()
	got := r.accepted()
	if len(got) != n {
		var all []string
		for _, a := range got {
			p := r.message(a)
			all = append(all, fmt.Sprintf("%s %q heard %v %s %s", a.Event.Type, p.Subject, p.Heard, p.Reason, p.Detail))
		}
		r.t.Fatalf("%d events, want %d:\n%s", len(got), n, strings.Join(all, "\n"))
	}
	return got[n-1], r.message(got[n-1])
}

// from is the latest message from an address.
func (r *rig) from(address string) (domain.AcceptedEvent, MessagePayload) {
	r.t.Helper()
	for _, a := range slices.Backward(r.accepted()) {
		if p := r.message(a); p.From.Address == address {
			return a, p
		}
	}
	r.t.Fatalf("nothing came from %s", address)
	return domain.AcceptedEvent{}, MessagePayload{}
}

// scope is the scope as a route reads it.
func (r *rig) scope() domain.Scope {
	config, _ := json.Marshal(r.entry)
	meta, _ := json.Marshal(map[string]any{"extensions": []any{map[string]any{"type": Type, "config": json.RawMessage(config)}}})
	return domain.Scope{ID: scopeID, Config: domain.Payload{Schema: "core.config.scope.v1", Data: meta}}
}

// route is what the route makes of an Event.
func (r *rig) route(a domain.AcceptedEvent, w *domain.Work) extension.RouteDecision {
	r.t.Helper()
	d, err := Route{}.Match(context.Background(), extension.RouteInput{Event: a, Scope: r.scope(), Route: domain.Route{Name: "mail", Handler: Type}, Work: w})
	if err != nil {
		r.t.Fatal(err)
	}
	return d
}

// work is a turn of the Work an Event started, with every operation granted. It
// holds the Event's key, or those a test has given it.
func (r *rig) work(a domain.AcceptedEvent) (domain.Work, extension.Authority) {
	id := "work-" + a.Event.ID
	w := domain.Work{ID: id, ScopeID: scopeID, Kind: WorkKind, CorrelationKeys: []domain.CorrelationKey{*a.Event.CorrelationKey}}
	x := domain.Execution{ID: "run-" + a.Event.ID, WorkID: id, TriggerID: a.Event.ID}
	r.store.mu.Lock()
	if was, ok := r.store.works[id]; ok {
		w.CorrelationKeys = was.CorrelationKeys
	}
	r.store.works[id], r.store.execs[x.ID] = w, x
	r.store.mu.Unlock()
	return w, extension.Authority{ScopeID: scopeID, WorkID: id, ExecutionID: x.ID, TriggerID: a.Event.ID, Operations: Operations()}
}

// call calls an operation, once its declared input takes the input.
func (r *rig) call(a extension.Authority, op, requestID string, in any) (map[string]any, error) {
	r.t.Helper()
	data, err := json.Marshal(in)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, o := range r.x.Registration().Operations {
		if o.Name != op {
			continue
		}
		out, err := o.Handler(extension.WithCallRequestID(context.Background(), requestID), a, domain.Payload{Schema: "email.tool.v1", Data: data})
		if err != nil {
			return nil, err
		}
		var v map[string]any
		if err := json.Unmarshal(out.Data, &v); err != nil {
			r.t.Fatal(err)
		}
		return v, nil
	}
	r.t.Fatalf("no operation %s", op)
	return nil, nil
}

func (r *rig) must(a extension.Authority, op, requestID string, in any) map[string]any {
	r.t.Helper()
	out, err := r.call(a, op, requestID, in)
	if err != nil {
		r.t.Fatalf("%s: %v", op, err)
	}
	return out
}

// refused is an operation's authored refusal, which it must give.
func (r *rig) refused(a extension.Authority, op string, in any, code string) string {
	r.t.Helper()
	_, err := r.call(a, op, "", in)
	var refusal *extension.OperationError
	if !errors.As(err, &refusal) || refusal.Code != code {
		r.t.Fatalf("%s %v: %v, want a refusal %s", op, in, err, code)
	}
	return refusal.Message
}

// client is a person's mail client.
func (r *rig) client(address string) *emailtest.Client {
	r.t.Helper()
	c, err := r.mail.Dial(address)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(c.Close)
	return c
}

func (r *rig) send(from string, m emailtest.Message) {
	r.t.Helper()
	if m.From == "" {
		m.From = from
	}
	if err := r.client(from).Send(m); err != nil {
		r.t.Fatal(err)
	}
}

// check is doctor's check of the entry.
func (r *rig) check() (inproc.CheckResult, string) {
	c := r.x.Checks()[0].Run(context.Background(), protocol.CheckConfig{})
	return c, strings.Join(c.Items, "\n")
}

// deepCheck is doctor's check of the entry with secrets checked.
func (r *rig) deepCheck() (inproc.CheckResult, string) {
	c := r.x.Checks()[1].Run(context.Background(), protocol.CheckConfig{})
	return c, strings.Join(c.Items, "\n")
}

func contains(t *testing.T, what, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("%s has no %q:\n%s", what, w, text)
		}
	}
}

// connectionTo is an email connection to support's mailbox.
func connectionTo(mail *emailtest.Server) protocol.ConnectionEntry {
	return protocol.ConnectionEntry{ID: "mail", Type: Type, Config: mail.Connection(support), Secrets: []string{SecretPassword}}
}
