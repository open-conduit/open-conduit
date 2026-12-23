package runtime_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// reconcileHost is the production ingress under the shared reconcile suite.
type reconcileHost struct {
	t     *testing.T
	db    storage.Store
	r     *runtime.Ingress
	clock *ingressClock
}

func (h reconcileHost) Step() error {
	if due := ingressStatus(h.t, h.r, "source").NextDue; due.After(h.clock.Now()) {
		h.clock.Set(due)
	}
	_, err := h.r.ReconcileSource(context.Background(), "source")
	return err
}

func (h reconcileHost) Accepted() ([]domain.Event, error) {
	var out []domain.Event
	for _, e := range ingressEvents(h.t, h.db) {
		out = append(out, e.Event)
	}
	return out, nil
}

func TestIngressReconcileConformance(t *testing.T) {
	conformance.RunReconcile(t, func(source extension.Source, adapter extension.Ingress) conformance.ReconcileHost {
		clock := &ingressClock{at: ingressTime}
		db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
		source.ScopeID = "scope_a"
		if err := r.Register(context.Background(), "source", source, adapter, time.Minute); err != nil {
			t.Fatal(err)
		}
		return reconcileHost{t, db, r, clock}
	})
}

// A scan an item changed under accepts the later version, keeps the
// checkpoint and what it didn't see, and says why it isn't complete.
func TestIngressOverlappedScanIsPartial(t *testing.T) {
	clock := &ingressClock{at: ingressTime}
	db, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", source, f)
	f.pages[""] = extension.Snapshot{ScanID: "baseline", Complete: true, Checkpoint: "baseline", Observations: []extension.Observation{fixtureObservation(source, "a", "v1"), fixtureObservation(source, "b", "v1")}}
	reconcilePage(t, r, "source_a")

	for n := 1; n <= 2; n++ {
		f.pages[""] = extension.Snapshot{ScanID: "moved", NextCursor: "second", Checkpoint: "page", Observations: []extension.Observation{fixtureObservation(source, "a", "v2")}}
		f.pages["second"] = extension.Snapshot{ScanID: "moved", Complete: true, Checkpoint: "moved", Observations: []extension.Observation{fixtureObservation(source, "a", "v3")}}
		reconcilePage(t, r, "source_a")
		result := reconcilePage(t, r, "source_a")
		if !result.Partial || result.Complete {
			t.Fatalf("overlapped scan %d: %+v", n, result)
		}
		if n == 1 && (len(result.Accepted) != 1 || result.Accepted[0].Event.DeliveryID != "a/v3") {
			t.Fatalf("accepted %+v; want the later version only", result.Accepted)
		}
		s := ingressStatus(t, r, "source_a")
		// The backoff grows until a scan completes.
		if s.Checkpoint != "baseline" || s.LastError != "partial_snapshot" || s.Failure == nil || s.Failure.Code != "item_changed" || s.NextDue.Sub(clock.Now()) != time.Duration(n)*5*time.Second {
			t.Fatalf("overlapped status %d: %+v %+v", n, s, s.Failure)
		}
	}
	f.pages[""] = extension.Snapshot{ScanID: "clean", Complete: true, Checkpoint: "clean", Observations: []extension.Observation{fixtureObservation(source, "a", "v3")}}
	if result := reconcilePage(t, r, "source_a"); !result.Complete || len(result.Accepted) != 1 || result.Accepted[0].Event.Type != "core.ingress.absent" {
		t.Fatalf("clean scan: %+v", result)
	}
	if s := ingressStatus(t, r, "source_a"); s.LastError != "" || s.Failure != nil || s.Checkpoint != "clean" || len(ingressEvents(t, db)) != 4 {
		t.Fatalf("clean status: %+v", s)
	}
}

// A provider that is down for a while pauses its scan; one that doesn't
// answer a page for an hour costs it.
func TestIngressProviderOutageKeepsItsScan(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	_, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", source, f)
	f.pages[""] = extension.Snapshot{ScanID: "long", NextCursor: "second", Observations: []extension.Observation{fixtureObservation(source, "a", "v1")}}
	f.pages["second"] = extension.Snapshot{ScanID: "long", NextCursor: "third"}
	// down fails every page call until the source has been failing for d.
	down := func(d time.Duration) {
		t.Helper()
		f.failure = errIngressFailure
		for start := clock.Now(); ; clock.Set(ingressStatus(t, r, "source_a").NextDue) {
			if _, err := r.Reconcile(ctx, "source_a"); !errors.Is(err, runtime.ErrIngressProvider) {
				t.Fatal(err)
			}
			if failing := clock.Now().Sub(start); failing >= d {
				break
			} else if s := ingressStatus(t, r, "source_a"); s.ScanID != "long" {
				t.Fatalf("scan given up after %s", failing)
			}
		}
		f.failure = nil
	}
	reconcilePage(t, r, "source_a")
	// Two outages an answer apart don't add up.
	down(50 * time.Minute)
	reconcilePage(t, r, "source_a")
	if scan := f.lastScan(t); scan.ScanID != "long" || scan.Cursor != "second" {
		t.Fatalf("resumed with %+v", scan)
	}
	down(50 * time.Minute)
	if s := ingressStatus(t, r, "source_a"); s.ScanID != "long" || s.Cursor != "third" {
		t.Fatalf("after a second outage: %+v", s)
	}
	f.pages["third"] = extension.Snapshot{ScanID: "long", NextCursor: "fourth"}
	reconcilePage(t, r, "source_a")
	down(time.Hour)
	if s := ingressStatus(t, r, "source_a"); s.ScanID != "" {
		t.Fatalf("scan kept after an hour without an answer: %+v", s)
	}
}

// A page the host keeps refusing costs its scan after a few tries, not before,
// and the new scan starts from the last complete checkpoint.
func TestIngressRefusedPageRestartsItsScan(t *testing.T) {
	ctx := context.Background()
	clock := &ingressClock{at: ingressTime}
	_, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", source, f)
	f.pages[""] = extension.Snapshot{ScanID: "baseline", Complete: true, Checkpoint: "baseline"}
	reconcilePage(t, r, "source_a")
	f.pages[""] = extension.Snapshot{ScanID: "stuck", NextCursor: "second", Checkpoint: "page", Observations: []extension.Observation{fixtureObservation(source, "a", "v1")}}
	reconcilePage(t, r, "source_a")
	f.pages["second"] = extension.Snapshot{ScanID: "stuck", NextCursor: "second"}
	for n := 1; n <= 5; n++ {
		if _, err := r.Reconcile(ctx, "source_a"); !errors.Is(err, extension.ErrInvalid) {
			t.Fatalf("failure %d: %v", n, err)
		}
		if kept := ingressStatus(t, r, "source_a").ScanID == "stuck"; kept != (n < 5) {
			t.Fatalf("after %d failures the scan was kept: %v", n, kept)
		}
	}
	f.pages[""] = extension.Snapshot{ScanID: "fresh", Complete: true, Checkpoint: "fresh"}
	// Nothing the abandoned scan staged survives into the next one.
	if result := reconcilePage(t, r, "source_a"); !result.Complete || len(result.Accepted) != 0 {
		t.Fatalf("fresh scan: %+v", result)
	}
	if scan := f.lastScan(t); scan.ScanID != "" || scan.Cursor != "" || scan.Checkpoint != "baseline" {
		t.Fatalf("fresh scan was asked for %+v", scan)
	}
}

// A scan over a limit says so, with the limit and what to do, until a scan
// fits, and is read again once an interval rather than page by page.
func TestIngressScanOverLimitSaysSo(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		code    string
		options runtime.IngressOptions
	}{
		{"scan_item_limit", runtime.IngressOptions{MaxPageItems: 1, MaxScanItems: 1}},
		{"scan_page_limit", runtime.IngressOptions{MaxScanPages: 1}},
		{"scan_byte_limit", runtime.IngressOptions{MaxPageBytes: 700, MaxScanBytes: 700}},
	} {
		t.Run(tc.code, func(t *testing.T) {
			clock := &ingressClock{at: ingressTime}
			db, _ := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
			r, err := runtime.NewIngress(db, clock.Now, tc.options)
			if err != nil {
				t.Fatal(err)
			}
			source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
			f := newFixtureIngress()
			registerIngress(t, r, "source_a", source, f)
			f.pages[""] = extension.Snapshot{ScanID: "big", NextCursor: "second", Observations: []extension.Observation{fixtureObservation(source, "a", "v1")}}
			f.pages["second"] = extension.Snapshot{ScanID: "big", Complete: true, Observations: []extension.Observation{fixtureObservation(source, "b", "v1")}}
			check := func(when string) {
				t.Helper()
				s := ingressStatus(t, r, "source_a")
				if s.LastError != "scan_over_limit" || s.Failure == nil || s.Failure.Code != tc.code || !strings.Contains(s.Failure.Message, "narrow what this source's config entry watches") {
					t.Fatalf("%s: %+v %+v", when, s, s.Failure)
				}
				for _, c := range runtime.Diagnose(ctx, db, clock.Now(), runtime.DoctorOptions{Ingress: r}) {
					if c.Name == "reconcile_lag" && (c.Code != "scan_failing" || !strings.Contains(strings.Join(c.Items, " "), tc.code)) {
						t.Fatalf("%s: doctor %+v", when, c)
					}
				}
			}
			reconcilePage(t, r, "source_a")
			result, err := r.Reconcile(ctx, "source_a")
			if !errors.Is(err, extension.ErrInvalid) || result.ErrorCode != "scan_over_limit" || result.Failure == nil {
				t.Fatalf("over the limit: %+v %v", result, err)
			}
			check("refused")
			if s := ingressStatus(t, r, "source_a"); s.ScanID != "" || !s.NextDue.Equal(clock.Now().Add(time.Minute)) {
				t.Fatalf("scan over the limit goes on: %+v", s)
			}
			reconcilePage(t, r, "source_a")
			check("while the next scan reads")
			if _, err := r.Reconcile(ctx, "source_a"); err == nil {
				t.Fatal("second scan fits")
			}
			// The operator narrows the entry.
			f.pages[""] = extension.Snapshot{ScanID: "small", Complete: true, Observations: []extension.Observation{fixtureObservation(source, "a", "v1")}}
			if result := reconcilePage(t, r, "source_a"); !result.Complete || len(result.Accepted) != 1 {
				t.Fatalf("narrowed scan: %+v", result)
			}
			if s := ingressStatus(t, r, "source_a"); s.LastError != "" || s.Failure != nil {
				t.Fatalf("narrowed source still says it is over: %+v", s)
			}
		})
	}
}

// Items a scan could not read are named on the source, wherever in the scan
// they came, and cost it neither the rest nor its last complete checkpoint.
func TestIngressUnreadItemsAreNamedOnTheSource(t *testing.T) {
	clock := &ingressClock{at: ingressTime}
	_, r := openIngress(t, filepath.Join(t.TempDir(), "conduit.db"), clock)
	source := extension.Source{Namespace: "fixture/account-a", ScopeID: "scope_a"}
	f := newFixtureIngress()
	registerIngress(t, r, "source_a", source, f)
	f.pages[""] = extension.Snapshot{ScanID: "baseline", Complete: true, Checkpoint: "baseline", Observations: []extension.Observation{fixtureObservation(source, "a", "v1"), fixtureObservation(source, "b", "v1")}}
	reconcilePage(t, r, "source_a")

	f.pages[""] = extension.Snapshot{ScanID: "holes", NextCursor: "second", Checkpoint: "page", Unread: []extension.UnreadItem{{ID: "a", Code: "http_502", Message: "bad\ngateway"}, {ID: "c"}}}
	f.pages["second"] = extension.Snapshot{ScanID: "holes", Complete: true, Checkpoint: "holes", Observations: []extension.Observation{fixtureObservation(source, "b", "v2")}}
	reconcilePage(t, r, "source_a")
	result := reconcilePage(t, r, "source_a")
	if !result.Partial || result.Complete || len(result.Accepted) != 1 || result.Accepted[0].Event.DeliveryID != "b/v2" {
		t.Fatalf("scan with unread items: %+v", result)
	}
	s := ingressStatus(t, r, "source_a")
	if s.Checkpoint != "baseline" || s.LastError != "partial_snapshot" || s.Failure == nil || s.Failure.Code != "items_unread" || s.Failure.Message != "2 item(s) could not be read, the rest were accepted; first a: bad gateway" {
		t.Fatalf("status: %+v %+v", s, s.Failure)
	}
	f.pages[""] = extension.Snapshot{ScanID: "clean", Complete: true, Checkpoint: "clean", Observations: []extension.Observation{fixtureObservation(source, "a", "v1"), fixtureObservation(source, "b", "v2")}}
	if result := reconcilePage(t, r, "source_a"); !result.Complete || len(result.Accepted) != 0 {
		t.Fatalf("clean scan: %+v", result)
	}
	if s := ingressStatus(t, r, "source_a"); s.LastError != "" || s.Checkpoint != "clean" {
		t.Fatalf("clean status: %+v", s)
	}
	for _, bad := range []extension.Snapshot{
		{ScanID: "bad", Complete: true, Unread: []extension.UnreadItem{{}}},
		{ScanID: "bad", NotBefore: clock.Now(), Unread: []extension.UnreadItem{{ID: "a"}}},
	} {
		f.pages[""] = bad
		if _, err := r.Reconcile(context.Background(), "source_a"); !errors.Is(err, extension.ErrInvalid) {
			t.Fatalf("page %+v: %v", bad, err)
		}
	}
}
