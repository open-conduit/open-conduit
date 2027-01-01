package runtime_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// A deferred page keeps its generation and checkpoint, comes back at the time
// the provider named, and is neither a failure nor a used-up page.
func TestIngressDeferredPageKeepsGeneration(t *testing.T) {
	clock := &ingressClock{at: ingressTime}
	db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	src := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", src, f)
	f.pages[""] = extension.Snapshot{ScanID: "scan", Complete: true, Checkpoint: "one"}
	reconcilePage(t, r, "source_a")

	clock.Set(clock.Now().Add(time.Minute))
	at := clock.Now().Add(90 * time.Second)
	f.pages[""] = extension.Snapshot{ScanID: "scan-2", NotBefore: at}
	result := reconcilePage(t, r, "source_a")
	if !result.Deferred.Equal(at) || result.Complete || result.ErrorCode != "" {
		t.Fatalf("deferred result: %+v", result)
	}
	s := ingressStatus(t, r, "source_a")
	if s.LastError != "" || s.Failures != 0 || !s.NextDue.Equal(at) || s.ScanID != "scan-2" {
		t.Fatalf("deferred status: %+v", s)
	}
	if due, err := r.DueSources(context.Background()); err != nil || len(due) != 0 {
		t.Fatalf("due while deferred: %v %v", due, err)
	}
	var lag runtime.Check
	for _, c := range runtime.Diagnose(context.Background(), db, clock.Now(), runtime.DoctorOptions{Ingress: r}) {
		if c.Name == "reconcile_lag" {
			lag = c
		}
	}
	if lag.Code != "current" || !strings.Contains(strings.Join(lag.Items, " "), "every 1m0s") || !strings.Contains(strings.Join(lag.Items, " "), "paced by the provider") {
		t.Fatalf("doctor while paced: %+v", lag)
	}

	clock.Set(at)
	f.pages[""] = extension.Snapshot{ScanID: "scan-2", Complete: true, Checkpoint: "two"}
	if result = reconcilePage(t, r, "source_a"); !result.Complete {
		t.Fatalf("resumed page: %+v", result)
	}
	if got := f.lastScan(t); got.ScanID != "scan-2" || got.Checkpoint != "one" {
		t.Fatalf("resumed scan: %+v", got)
	}
	if s = ingressStatus(t, r, "source_a"); !s.PacedSince.IsZero() || s.Checkpoint != "two" {
		t.Fatalf("completed status: %+v", s)
	}
}

// A deferred page may not carry anything: it would otherwise be a way to
// stage observations or move the cursor without the page checks.
func TestIngressDeferredPageMustBeEmpty(t *testing.T) {
	clock := &ingressClock{at: ingressTime}
	_, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	src := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", src, f)
	at := clock.Now().Add(time.Minute)
	for name, page := range map[string]extension.Snapshot{
		"observations": {ScanID: "s", NotBefore: at, Observations: []extension.Observation{fixtureObservation(src, "a", "1")}},
		"complete":     {ScanID: "s", NotBefore: at, Complete: true},
		"moved cursor": {ScanID: "s", NotBefore: at, NextCursor: "elsewhere"},
	} {
		f.pages[""] = page
		if result, _ := r.Reconcile(context.Background(), "source_a"); result.ErrorCode != "invalid_snapshot" {
			t.Fatalf("%s: %+v", name, result)
		}
	}
}

// A provider can't push a source's next read out without bound, or spin it.
func TestIngressDeferredPageIsBounded(t *testing.T) {
	clock := &ingressClock{at: ingressTime}
	_, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}, f)
	f.pages[""] = extension.Snapshot{ScanID: "s", NotBefore: clock.Now().Add(1000 * time.Hour)}
	if got := reconcilePage(t, r, "source_a").Deferred; !got.Equal(clock.Now().Add(24 * time.Hour)) {
		t.Fatalf("far deferral: %s", got)
	}
	clock.Set(clock.Now().Add(24 * time.Hour))
	f.pages[""] = extension.Snapshot{ScanID: "s", NotBefore: clock.Now().Add(-time.Hour)}
	if got := reconcilePage(t, r, "source_a").Deferred; !got.Equal(clock.Now().Add(time.Second)) {
		t.Fatalf("past deferral: %s", got)
	}
}

// Shortening an entry's interval applies at the next registration, rather
// than after the wait the longer interval had scheduled.
func TestIngressShortenedIntervalPullsNextDueIn(t *testing.T) {
	clock := &ingressClock{at: ingressTime}
	db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	src := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	f.pages[""] = extension.Snapshot{ScanID: "s", Complete: true, Checkpoint: "c"}
	if err := r.Register(context.Background(), "source_a", src, f, 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	reconcilePage(t, r, "source_a")

	again, err := runtime.NewIngress(db, clock.Now, runtime.IngressOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := again.Register(context.Background(), "source_a", src, f, time.Hour); err != nil {
		t.Fatal(err)
	}
	if s := ingressStatus(t, again, "source_a"); !s.NextDue.Equal(clock.Now().Add(time.Hour)) || s.Interval != time.Hour {
		t.Fatalf("after shortening: %+v", s)
	}
}

// A registered source's interval changes in place, its next scan with it. Only
// a scan that the old interval scheduled is put off by a longer one.
func TestIngressSetInterval(t *testing.T) {
	ctx := context.Background()
	src := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	complete := extension.Snapshot{ScanID: "s", Complete: true, Checkpoint: "c"}
	for _, c := range []struct {
		name string
		// during is set while the scan is under way, and after once it is
		// complete and a minute has passed.
		during, after time.Duration
		page          extension.Snapshot
		want          time.Duration // the next scan, from the first
	}{
		{"shorter", 0, 10 * time.Minute, complete, 11 * time.Minute},
		{"shorter, and due sooner already", 0, 59*time.Minute + 30*time.Second, complete, time.Hour},
		{"longer", 0, 3 * time.Hour, complete, 3 * time.Hour},
		{"shorter during a scan", 10 * time.Minute, 0, complete, 10 * time.Minute},
		{"longer during a scan", 3 * time.Hour, 0, complete, 3 * time.Hour},
		{"longer while the provider paces a scan", 0, 3 * time.Hour, extension.Snapshot{ScanID: "s", NotBefore: ingressTime.Add(5 * time.Minute)}, 5 * time.Minute},
		{"longer while a failure is retried", 0, 3 * time.Hour, extension.Snapshot{ScanID: "s", Complete: true, NextCursor: "more"}, 5 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			clock := &ingressClock{at: ingressTime}
			_, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
			f := newFixtureIngress()
			f.pages[""] = c.page
			if err := r.Register(ctx, "source_a", src, f, time.Hour); err != nil {
				t.Fatal(err)
			}
			want := time.Hour
			if c.during > 0 {
				want = c.during
				f.during = func() {
					if err := r.SetInterval(ctx, "source_a", c.during); err != nil {
						t.Error(err)
					}
				}
			}
			_, _ = r.Reconcile(ctx, "source_a")
			if c.after > 0 {
				want = c.after
				clock.Set(clock.Now().Add(time.Minute))
				if err := r.SetInterval(ctx, "source_a", c.after); err != nil {
					t.Fatal(err)
				}
			}
			if s := ingressStatus(t, r, "source_a"); s.Interval != want || !s.NextDue.Equal(ingressTime.Add(c.want)) {
				t.Fatalf("every %s, next after %s; want every %s, after %s", s.Interval, s.NextDue.Sub(ingressTime), want, c.want)
			}
		})
	}

	// A first scan that is due stays due.
	clock := &ingressClock{at: ingressTime}
	_, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	if err := r.SetInterval(ctx, "source_a", time.Hour); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("an unregistered source: %v", err)
	}
	registerIngress(t, r, "source_a", src, newFixtureIngress())
	if err := r.SetInterval(ctx, "source_a", time.Hour); err != nil {
		t.Fatal(err)
	}
	if s := ingressStatus(t, r, "source_a"); !s.NextDue.Equal(ingressTime) {
		t.Fatalf("a first scan that was due now: %+v", s)
	}
	if err := r.SetInterval(ctx, "source_a", time.Millisecond); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("an interval below a second: %v", err)
	}
}
