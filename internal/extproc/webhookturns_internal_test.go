package extproc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
)

// hookFixture is an extension that pushes each webhook request's body as a
// delivery, as a package does: webhook.handle calls ingress.deliver, whose
// ingress.push the host sends back to it. Both sides keep the protocol's
// request limits.
type hookFixture struct {
	h http.Handler
	r *Remote
	// gate, when set, holds every webhook.handle until it is closed.
	gate chan struct{}
	// writes has each ingress.push write to the host's store.
	writes bool
	// log is what the host logged, and missed the sources it was told a
	// webhook dropped may have been for.
	log    syncBuffer
	missed [][]string
	// refusals is how many ingress.push calls are refused as overloaded.
	refusals atomic.Int32

	mu       sync.Mutex
	handled  []string // bodies, as webhook.handle came
	accepted []string // bodies, as their deliveries were accepted
}

func newHookFixture(t *testing.T, gate chan struct{}, with ...func(*Deps)) *hookFixture {
	t.Helper()
	const source = "tracker/one"
	f := &hookFixture{gate: gate}
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "tracker", Version: "1.0.0", Command: []string{"./tracker"},
		Provides: protocol.Provides{Webhooks: true, Families: []protocol.Family{{Type: "tracker.opened", ReDerivable: true}},
			Extensions: []protocol.ExtensionDecl{{Type: "tracker", Ingress: true}}}}
	deps := Deps{Now: time.Now, Missed: func(sources []string) []string {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.missed = append(f.missed, sources)
		return sources
	}, Deliver: func(ctx context.Context, name string, d extension.Delivery) ([]domain.AcceptedEvent, []bool, error) {
		if _, err := f.r.Ingress(protocol.SourceDecl{Name: name}).(runtime.TimedPusher).PushWithin(ctx, 30*time.Second, extension.Source{Namespace: name}, d); err != nil {
			return nil, nil, err
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.accepted = append(f.accepted, string(d.Body))
		return []domain.AcceptedEvent{}, []bool{}, nil
	}}
	for _, set := range with {
		set(&deps)
	}
	s, err := NewService(m, deps)
	if err != nil {
		t.Fatal(err)
	}
	s.SetSources([]string{source})
	hr, ew := io.Pipe()
	er, hw := io.Pipe()
	host := jsonrpc.NewConn(hr, hw, s.Handle, jsonrpc.Options{})
	var ext *jsonrpc.Conn
	started := make(chan struct{})
	ext = jsonrpc.NewConn(er, ew, func(ctx context.Context, method string, raw json.RawMessage) (any, error) {
		<-started
		switch method {
		case "ingress.push":
			if f.refusals.Add(-1) >= 0 {
				return nil, protocol.Errorf(protocol.CodeOverloaded, "too many requests in flight")
			}
			if f.writes {
				if err := ext.Call(ctx, "kv.commit", protocol.KVCommitParams{Puts: []protocol.KVPut{{Namespace: "tracker", Key: "seen", Value: []byte(`1`)}}}, nil); err != nil {
					return nil, err
				}
			}
			return protocol.PushResult{}, nil
		case "webhook.handle":
			var p protocol.WebhookHandleParams
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			f.mu.Lock()
			f.handled = append(f.handled, string(p.Body))
			f.mu.Unlock()
			if f.gate != nil {
				select {
				case <-f.gate:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			status := http.StatusAccepted
			if err := ext.Call(ctx, "ingress.deliver", protocol.IngressDeliverParams{Name: source, Delivery: protocol.Delivery{ID: string(p.Body), Body: p.Body}}, nil); err != nil {
				status = http.StatusServiceUnavailable
			}
			return protocol.WebhookHandleResult{Status: status}, nil
		}
		return nil, protocol.Errorf(protocol.CodeMethodNotFound, method)
	}, jsonrpc.Options{Lane: protocol.LaneOf})
	close(started)
	t.Cleanup(func() { _ = host.Close(); _ = ext.Close() })
	f.r = &Remote{m: m, s: s, p: &Process{enabled: s.enabled, conn: host}}
	f.r.p.o.MinBackoff = time.Microsecond
	f.r.p.o.Log = slog.New(slog.NewTextHandler(&f.log, nil))
	f.r.p.stop = make(chan struct{})
	f.r.p.config = protocol.ConfigureResult{Sources: []protocol.SourceDecl{{Name: source}, {Name: "tracker/two"}}, WebhookPaths: []string{"/" + source, "/tracker/shared"}}
	f.h = f.r.Webhook("/tracker/one", nil)
	return f
}

// send serves one request from a sender that hangs up when ctx ends.
func (f *hookFixture) send(ctx context.Context, body string) int {
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/tracker/one", strings.NewReader(body)).WithContext(ctx))
	return w.Code
}

func (f *hookFixture) counts() (handled, waiting int) {
	f.mu.Lock()
	handled = len(f.handled)
	f.mu.Unlock()
	f.r.hooks.mu.Lock()
	defer f.r.hooks.mu.Unlock()
	return handled, len(f.r.hooks.waiting)
}

// until waits for the fixture's goroutines to get somewhere.
func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

// TestABurstOfWebhooksIsDeliveredInOrder: more webhooks than the extension
// has request slots arrive at once. Each holds a slot while the delivery it
// pushes needs another, so with all of them held every delivery was refused
// as overloaded and none of the burst arrived (#1361). Every one is accepted,
// and each is begun in the order it came, though its sender has hung up.
func TestABurstOfWebhooksIsDeliveredInOrder(t *testing.T) {
	const burst = 3 * protocol.MaxInflight
	gate := make(chan struct{})
	f := newHookFixture(t, gate)
	ctx, hangUp := context.WithCancel(context.Background())
	codes := make(chan int, burst)
	var want []string
	for i := range burst {
		body := strconv.Itoa(i)
		want = append(want, body)
		go func() { codes <- f.send(ctx, body) }()
		until(t, "request "+body+" served or waiting", func() bool {
			handled, waiting := f.counts()
			return handled+waiting == i+1
		})
	}
	hangUp()
	close(gate)
	for range burst {
		if code := <-codes; code != http.StatusAccepted {
			t.Errorf("a webhook was answered %d", code)
		}
	}
	got := slices.Clone(f.accepted)
	slices.SortFunc(got, func(a, b string) int { return slices.Index(want, a) - slices.Index(want, b) })
	if !slices.Equal(got, want) {
		t.Errorf("%d of %d deliveries were accepted", len(got), burst)
	}
	// Those served together may reach the extension in any order, and one
	// whose goroutine is slow to run may be passed by many. But each was given
	// its turn after every earlier one, so the only earlier ones still to
	// reach the extension are among those served with it.
	came := map[string]bool{}
	for _, body := range f.handled {
		came[body] = true
		passed := 0
		for _, earlier := range want[:slices.Index(want, body)] {
			if !came[earlier] {
				passed++
			}
		}
		if passed >= maxWebhooks {
			t.Errorf("request %s was served before %d that came earlier", body, passed)
		}
	}
	if handled, waiting := f.counts(); handled != burst || waiting != 0 || f.r.hooks.serving != 0 || f.r.hooks.held != 0 {
		t.Errorf("left behind: handled %d, %+v", handled, &f.r.hooks)
	}
}

// TestADeliveryRefusedAsOverloadedArrives: the extension is at its request
// limit when the host asks it to read a delivery, so nothing was served and
// the host asks again. It used to fail the delivery, which GitHub never
// sends again.
func TestADeliveryRefusedAsOverloadedArrives(t *testing.T) {
	f := newHookFixture(t, nil)
	f.refusals.Store(3)
	if code := f.send(context.Background(), "refused"); code != http.StatusAccepted || !slices.Equal(f.accepted, []string{"refused"}) {
		t.Fatalf("answered %d, accepted %v", code, f.accepted)
	}
	if n := f.refusals.Load(); n != -1 {
		t.Fatalf("%d refusals left, want each of the 3 asked again once", n)
	}
}

func TestWebhookTurnsAreInOrderAndBounded(t *testing.T) {
	var q webhookTurns
	for range maxWebhooks {
		if _, err := q.take(nil, 1); err != nil {
			t.Fatal(err)
		}
	}
	waiting := func(n int) {
		t.Helper()
		until(t, strconv.Itoa(n)+" waiting", func() bool { q.mu.Lock(); defer q.mu.Unlock(); return len(q.waiting) == n })
	}
	turns := make(chan int, 3)
	quit := make(chan struct{})
	gone := make(chan error, 1)
	for i := range 3 {
		var mine chan struct{}
		if i == 1 {
			mine = quit
		}
		go func() {
			if _, err := q.take(mine, 1); err != nil {
				gone <- err
				return
			}
			turns <- i
		}()
		waiting(i + 1)
	}
	close(quit)
	if err := <-gone; !errors.Is(err, ErrStopped) {
		t.Fatalf("gave up with %v", err)
	}
	for _, want := range []int{0, 2} {
		q.end()
		if got := <-turns; got != want {
			t.Fatalf("turn went to %d, want %d", got, want)
		}
	}
	// A body too many is refused at once, and an extension that stops lets
	// go of those waiting.
	stop := make(chan struct{})
	go func() { _, err := q.take(stop, maxHeldWebhooks); gone <- err }()
	waiting(1)
	if _, err := q.take(stop, 1); !errors.Is(err, errWebhooksFull) {
		t.Fatalf("over the bound: %v", err)
	}
	close(stop)
	if err := <-gone; !errors.Is(err, ErrStopped) {
		t.Fatalf("stopped with %v", err)
	}
	if q.held != 0 || q.serving != maxWebhooks {
		t.Fatalf("held %d, serving %d", q.held, q.serving)
	}
}
