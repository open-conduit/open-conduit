package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/examples/notes"
	"github.com/open-conduit/open-conduit/storage"
)

// timerClock is the fake clock with timers: Advance runs those that are due.
type timerClock struct {
	*conformance.Clock
	mu     sync.Mutex
	timers map[*fakeTimer]struct{}
}

type fakeTimer struct {
	at time.Time
	fn func()
}

func (c *timerClock) AfterFunc(d time.Duration, fn func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{at: c.Now().Add(d), fn: fn}
	c.timers[t] = struct{}{}
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, on := c.timers[t]
		delete(c.timers, t)
		return on
	}
}

func (c *timerClock) Advance(d time.Duration) {
	c.Clock.Advance(d)
	c.mu.Lock()
	var due []func()
	for t := range c.timers {
		if !t.at.After(c.Now()) {
			due = append(due, t.fn)
			delete(c.timers, t)
		}
	}
	c.mu.Unlock()
	for _, fn := range due {
		fn()
	}
}

// writerCount counts the write transactions asked for and not yet ended.
type writerCount struct {
	storage.Store
	waiting atomic.Int64
}

func (s *writerCount) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	s.waiting.Add(1)
	defer s.waiting.Add(-1)
	return s.Store.Transact(ctx, g, fn)
}

func (s *writerCount) View(ctx context.Context, fn func(storage.Tx) error) error {
	return s.Store.(storage.Viewer).View(ctx, fn)
}

// webhookTurns is how many webhooks a host gives an extension at once.
const webhookTurns = protocol.MaxInflight / 4

// busyHost is the notes example behind a real runtime and SQLite database,
// with a source for each of two scopes, both just scanned.
type busyHost struct {
	*extEnv
	clock   *timerClock
	writers *writerCount
	ingress *runtime.Ingress
	r       *extproc.Remote
	log     bytes.Buffer
}

const otherScope = domain.ID("other-scope")

func newBusyHost(t *testing.T) *busyHost {
	t.Helper()
	notesPath, _ := extensionBinaries(t)
	h := &busyHost{extEnv: newExtEnv(t)}
	h.clock = &timerClock{Clock: h.extEnv.clock, timers: map[*fakeTimer]struct{}{}}
	h.writers = &writerCount{Store: h.store}
	var err error
	if h.ingress, err = runtime.NewIngress(h.writers, h.clock.Now, runtime.IngressOptions{}); err != nil {
		t.Fatal(err)
	}
	deps := h.deps()
	deps.AfterFunc = h.clock.AfterFunc
	deps.Scopes = func() []domain.ID { return []domain.ID{extensionScope, otherScope} }
	deps.Deliver = h.ingress.Deliver
	deps.Missed = func(sources []string) []string { return h.ingress.Missed(sources...) }
	o := h.options(notes.Name)
	o.Log = slog.New(slog.NewTextHandler(&h.log, nil))
	o.Configure = func() protocol.ConfigureParams {
		p := h.configure()
		other := p.Entries[0]
		other.ScopeID = string(otherScope)
		other.Config, _ = json.Marshal(map[string]string{"service": filepath.Join(filepath.Dir(h.service), "other.json")})
		p.Entries = append(p.Entries, other)
		return p
	}
	h.writeOther()
	h.r = h.load(h.install(notes.Manifest(notes.Options{Release: 2, StableIdentity: true}), notesPath), deps, o)
	for _, s := range h.r.Process().Configured().Sources {
		if err := h.ingress.Register(context.Background(), s.Name, s.Source.Extension(), h.r.Ingress(s), 15*time.Minute); err != nil {
			t.Fatal(err)
		}
		for complete := false; !complete; {
			res, err := h.ingress.Reconcile(context.Background(), s.Name)
			if err != nil {
				t.Fatal(err)
			}
			complete = res.Complete
		}
	}
	return h
}

// writeOther writes the other scope's note service.
func (h *busyHost) writeOther(ns ...notes.Note) {
	mine := h.service
	h.service = filepath.Join(filepath.Dir(mine), "other.json")
	h.writeService(ns...)
	h.service = mine
}

func newNote(id string) notes.Note {
	return notes.Note{ID: id, Rev: "r1", Text: "pushed", At: extensionNoteTime}
}

// send serves one webhook for the scope's source and returns its status.
func (h *busyHost) send(scope domain.ID, id string) int {
	body, _ := json.Marshal(map[string]any{"note": newNote(id)})
	path := "/notes/" + string(scope)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("X-Notes-Token", notes.WebhookToken)
	req.Header.Set("X-Notes-Delivery", id)
	w := httptest.NewRecorder()
	h.r.Webhook(path, nil).ServeHTTP(w, req)
	return w.Code
}

// holdWriter keeps the database's one writer until the returned func is
// called.
func (h *busyHost) holdWriter() (release func()) {
	held, free, ended := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	holding := sync.OnceFunc(func() { close(held) }) // a store may run it again
	go func() {
		ended <- h.store.Transact(context.Background(), storage.Guard{Now: h.clock.Now()}, func(storage.Tx) error {
			holding()
			<-free
			return nil
		})
	}()
	<-held
	var once sync.Once
	release = func() {
		once.Do(func() {
			close(free)
			if err := <-ended; err != nil {
				h.t.Errorf("holding the writer: %v", err)
			}
		})
	}
	h.t.Cleanup(release)
	return release
}

func (h *busyHost) awaitWriters(n int64) {
	h.t.Helper()
	if !eventually(20*time.Second, func() bool { return h.writers.waiting.Load() == n }) {
		h.t.Fatalf("%d deliveries wait for the writer, want %d", h.writers.waiting.Load(), n)
	}
}

func (h *busyHost) dueIn(source string) time.Duration {
	h.t.Helper()
	all, err := h.ingress.Inspect(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	for _, s := range all {
		if s.Name == source {
			return s.NextDue.Sub(h.clock.Now())
		}
	}
	h.t.Fatalf("no source %s", source)
	return 0
}

// TestWebhooksOutlastABusyDatabase: something holds the database's writer for
// ten minutes while three times as many webhooks arrive as the extension is
// given at once. Each used to have two minutes, its wait included, and was
// then dropped: 113 were, on one busy morning (#1428). Every one's Event is
// stored once the writer is free.
func TestWebhooksOutlastABusyDatabase(t *testing.T) {
	h := newBusyHost(t)
	release := h.holdWriter()
	const burst = 3 * webhookTurns
	codes := make(chan int, burst)
	for i := range burst {
		go func() { codes <- h.send(extensionScope, fmt.Sprintf("burst-%d", i)) }()
	}
	h.awaitWriters(webhookTurns)
	for range 10 {
		h.clock.Advance(time.Minute)
	}
	if len(codes) != 0 {
		t.Fatalf("%d webhooks were answered while the database was held\n%s", len(codes), h.log.String())
	}
	release()
	for range burst {
		if code := <-codes; code != http.StatusAccepted {
			t.Errorf("a webhook was answered %d", code)
		}
	}
	for i := range burst {
		if _, ok := eventByDelivery(t, h.store, h.clock.Now(), fmt.Sprintf("burst-%d/r1", i)); !ok {
			t.Errorf("no Event for burst-%d", i)
		}
	}
	if n := h.ingress.ScansOwed(); n != 0 || strings.Contains(h.log.String(), "dropped") {
		t.Errorf("%d scans owed, logged:\n%s", n, h.log.String())
	}
}

// TestAWebhookDroppedAtAStopIsScannedFor: the extension is stopped while the
// database is held. A webhook for the other scope's source is still waiting
// its turn, so it never reached the extension and nobody else knows of it. Its
// source's scan is brought forward once the database can take that, and brings
// the news.
func TestAWebhookDroppedAtAStopIsScannedFor(t *testing.T) {
	ctx := context.Background()
	h := newBusyHost(t)
	other := "notes/" + string(otherScope)
	h.clock.Advance(5 * time.Minute)
	release := h.holdWriter()
	served := make(chan int, webhookTurns)
	for i := range webhookTurns {
		go func() { served <- h.send(extensionScope, fmt.Sprintf("served-%d", i)) }()
	}
	h.awaitWriters(webhookTurns)
	h.writeOther(newNote("unheard"))
	waiting := make(chan int, 1)
	go func() { waiting <- h.send(otherScope, "unheard") }()
	if err := h.r.Process().Close(); err != nil {
		t.Fatal(err)
	}
	if code := <-waiting; code != http.StatusServiceUnavailable {
		t.Fatalf("answered %d", code)
	}
	for range webhookTurns {
		<-served
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := h.ingress.SettleMissed(short); err == nil || h.ingress.ScansOwed() != 2 || h.dueIn(other) != 10*time.Minute {
		t.Fatalf("while the database is held: %v, %d scans owed, next in %s", err, h.ingress.ScansOwed(), h.dueIn(other))
	}
	release()
	if _, err := h.ingress.SettleMissed(ctx); err != nil || h.ingress.ScansOwed() != 0 || h.dueIn(other) != 5*time.Second {
		t.Fatalf("once it is free: %v, %d scans owed, next in %s, want it just after the other source's", err, h.ingress.ScansOwed(), h.dueIn(other))
	}
	if log := h.log.String(); !strings.Contains(log, "webhook dropped and answered 503; a scan of its sources will make up for it") || !strings.Contains(log, "path=/"+other+" ") {
		t.Errorf("logged:\n%s", log)
	}

	// The next start, on the same database, scans it then.
	h.clock.Advance(5 * time.Second)
	next, err := runtime.NewIngress(h.store, h.clock.Now, runtime.IngressOptions{})
	if err != nil {
		t.Fatal(err)
	}
	service := filepath.Join(filepath.Dir(h.service), "other.json")
	source := protocol.Source{Namespace: other, ScopeID: string(otherScope)}
	if err = next.Register(ctx, other, source.Extension(), &notes.Ingress{Service: service, Scope: string(otherScope), Release: 2, StableIdentity: true}, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err = next.ReconcileDue(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if _, ok := eventByDelivery(t, h.store, h.clock.Now(), "unheard/r1"); !ok {
		t.Error("the scan didn't bring the news of the webhook that was dropped")
	}
}
