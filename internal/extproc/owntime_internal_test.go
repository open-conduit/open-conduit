package extproc

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// stepClock is a clock the test moves, with the timers set on it.
type stepClock struct {
	mu     sync.Mutex
	at     time.Time
	timers map[*stepTimer]struct{}
}

type stepTimer struct {
	at time.Time
	fn func()
}

func newStepClock() *stepClock {
	return &stepClock{at: time.Date(2026, 12, 25, 6, 35, 0, 0, time.UTC), timers: map[*stepTimer]struct{}{}}
}

func (c *stepClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.at }

func (c *stepClock) after(d time.Duration, fn func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &stepTimer{at: c.at.Add(d), fn: fn}
	c.timers[t] = struct{}{}
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, on := c.timers[t]
		delete(c.timers, t)
		return on
	}
}

func (c *stepClock) step(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	var due []func()
	for t := range c.timers {
		if !t.at.After(c.at) {
			due = append(due, t.fn)
			delete(c.timers, t)
		}
	}
	c.mu.Unlock()
	for _, fn := range due {
		fn()
	}
}

func (c *stepClock) deps(d *Deps) { d.Now, d.AfterFunc = c.now, c.after }

// syncBuffer is a log read while it is written.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func TestOwnTimeStandsStillWhileTheStoreIsWaitedFor(t *testing.T) {
	c := newStepClock()
	o := &ownTime{now: c.now, after: c.after}
	ctx, release := o.limit(context.Background(), 2*time.Minute)
	defer release()
	c.step(90 * time.Second)
	first, second := o.wait(), o.wait()
	c.step(time.Hour)
	first()
	c.step(time.Hour) // the second still waits
	late, releaseLate := o.limit(context.Background(), time.Minute)
	defer releaseLate()
	c.step(time.Hour)
	// A call the host makes back to the extension is its own time.
	done := o.asked(delivering(context.Background()))
	c.step(10 * time.Second)
	done()
	c.step(time.Hour)
	second()
	c.step(19 * time.Second)
	if ctx.Err() != nil || late.Err() != nil {
		t.Fatalf("ended after 1m59s of 2m: %v; after 29s of 1m: %v", context.Cause(ctx), context.Cause(late))
	}
	c.step(time.Second)
	if err := outOfTime(ctx, ctx.Err()); !errors.Is(err, errOutOfTime) || late.Err() != nil {
		t.Fatalf("at 2m: %v; the other, at 30s of 1m: %v", err, late.Err())
	}
	// The caller's own end isn't the limit's.
	parent, cancel := context.WithCancel(context.Background())
	gone, releaseGone := o.limit(parent, time.Minute)
	cancel()
	<-gone.Done()
	if err := outOfTime(gone, gone.Err()); !errors.Is(err, context.Canceled) {
		t.Fatalf("a caller that gave up: %v", err)
	}
	releaseGone()
	releaseLate()
	release()
	if len(o.limits) != 0 || len(c.timers) != 0 {
		t.Fatalf("left behind: %d limits, %d timers", len(o.limits), len(c.timers))
	}
}

// heldStore's write transactions wait until it is let go of.
type heldStore struct {
	storage.Store
	asked chan struct{}
	free  chan struct{}
}

func (s *heldStore) Transact(ctx context.Context, _ storage.Guard, _ func(storage.Tx) error) error {
	s.asked <- struct{}{}
	select {
	case <-s.free:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestAPushThatWaitsForTheStoreIsNotCutOff: reading a delivery may itself
// write to the host's store. While that was held for longer than the push may
// take, the push was cut off and its delivery dropped (#1428).
func TestAPushThatWaitsForTheStoreIsNotCutOff(t *testing.T) {
	c := newStepClock()
	store := &heldStore{asked: make(chan struct{}, 1), free: make(chan struct{})}
	f := newHookFixture(t, nil, c.deps, func(d *Deps) { d.Store = store })
	f.writes = true
	code := make(chan int, 1)
	go func() { code <- f.send(context.Background(), "slow") }()
	until(t, "the push waiting for the store", func() bool { return len(store.asked) == 1 })
	c.step(time.Hour)
	close(store.free)
	if got := <-code; got != http.StatusAccepted || !slices.Equal(f.accepted, []string{"slow"}) {
		t.Fatalf("answered %d, accepted %v\n%s", got, f.accepted, f.log.String())
	}
}

// TestAnExtensionThatHangsLosesItsTurns: the control. With no database to wait
// for, a webhook the extension never answers is dropped once it has had its
// time, and those that waited their turn behind it have theirs.
func TestAnExtensionThatHangsLosesItsTurns(t *testing.T) {
	c := newStepClock()
	gate := make(chan struct{})
	f := newHookFixture(t, gate, c.deps)
	codes := make(chan int, maxWebhooks)
	for i := range maxWebhooks {
		go func() { codes <- f.send(context.Background(), strconv.Itoa(i)) }()
	}
	until(t, "every turn taken", func() bool { handled, _ := f.counts(); return handled == maxWebhooks })
	behind := make(chan int, 1)
	go func() { behind <- f.send(context.Background(), "behind") }()
	until(t, "one waiting", func() bool { _, waiting := f.counts(); return waiting == 1 })
	c.step(webhookPatience - time.Second)
	if len(codes) != 0 {
		t.Fatal("a webhook was dropped early")
	}
	c.step(time.Second)
	for range maxWebhooks {
		if code := <-codes; code != http.StatusServiceUnavailable {
			t.Fatalf("answered %d", code)
		}
	}
	close(gate)
	if code := <-behind; code != http.StatusAccepted {
		t.Fatalf("the one behind: answered %d", code)
	}
	if log := f.log.String(); strings.Count(log, "a scan of its sources will make up for it") != maxWebhooks || !strings.Contains(log, "2m0s of its own") {
		t.Fatalf("logged:\n%s", log)
	}
}

// TestADroppedWebhookIsScannedFor: one dropped before it reached the extension,
// because too many were waiting or the extension was stopped. The host is told
// of the sources it could have been for, and the log names it, whether a scan
// makes up for it, and not the rest of a path that may hold a secret.
func TestADroppedWebhookIsScannedFor(t *testing.T) {
	send := func(f *hookFixture, path string) int {
		w := httptest.NewRecorder()
		f.r.Webhook(path, nil).ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader("lost")))
		return w.Code
	}
	for _, x := range []struct {
		name, path, mount string
		sources           []string
	}{
		{"a source's own path", "/tracker/one", "/tracker/one", []string{"tracker/one"}},
		{"beneath it", "/tracker/one/job/t0ken", "/tracker/one", []string{"tracker/one"}},
		{"a shared path", "/tracker/shared", "/tracker/shared", []string{"tracker/one", "tracker/two"}},
	} {
		t.Run(x.name, func(t *testing.T) {
			f := newHookFixture(t, nil)
			f.r.hooks.serving, f.r.hooks.held = maxWebhooks, maxHeldWebhooks
			if code := send(f, x.path); code != http.StatusServiceUnavailable {
				t.Fatalf("answered %d", code)
			}
			if len(f.handled) != 0 || len(f.missed) != 1 || !slices.Equal(f.missed[0], x.sources) {
				t.Fatalf("handled %v, scans asked for %v, want %v", f.handled, f.missed, x.sources)
			}
			log := f.log.String()
			for _, want := range []string{"a scan of its sources will make up for it", "path=" + x.mount + " ", "received=", "bytes=4", "scans=" + strconv.Itoa(len(x.sources)), errWebhooksFull.Error()} {
				if !strings.Contains(log, want) {
					t.Errorf("the log lacks %q:\n%s", want, log)
				}
			}
			if strings.Contains(log, "t0ken") {
				t.Errorf("the log has the path's token:\n%s", log)
			}
		})
	}
	t.Run("stopped, with nothing a scan can read", func(t *testing.T) {
		f := newHookFixture(t, nil, func(d *Deps) { d.Missed = func([]string) []string { return nil } })
		f.r.hooks.serving = maxWebhooks
		close(f.r.p.stop)
		if code := send(f, "/tracker/one"); code != http.StatusServiceUnavailable || len(f.handled) != 0 {
			t.Fatalf("answered %d, handled %v", code, f.handled)
		}
		if log := f.log.String(); !strings.Contains(log, "no scan can make up for it") || !strings.Contains(log, ErrStopped.Error()) {
			t.Fatalf("logged:\n%s", log)
		}
	})
}
