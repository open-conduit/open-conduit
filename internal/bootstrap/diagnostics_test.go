package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

func diagnosticsDaemon(clock *conformance.Clock, log *bytes.Buffer) *daemon {
	return &daemon{log: slog.New(slog.NewTextHandler(log, nil)), now: clock.Now, reported: map[string]string{}, reportedAt: map[string]time.Time{}}
}

// TestIngressConflictIsReportedOnceInExtensions: an extension ingress
// refused because its namespace belongs to another scope fails doctor's
// extensions check, naming the entry, code, its scope, the owning scope and
// the fix, and stays out of runtime_diagnostics so it is reported once. It
// is logged at WARN, and the error's own text stays in the log. A capacity
// hold (the negative control) leaves runtime_diagnostics ok and is logged
// at INFO.
func TestIngressConflictIsReportedOnceInExtensions(t *testing.T) {
	clock := conformance.NewClock()
	var log bytes.Buffer
	d := diagnosticsDaemon(clock, &log)
	ctx := context.Background()

	d.report("start", "work-held", "capacity_concurrency")
	if c := d.diagnosticsCheck(ctx); c.Status != runtime.CheckOK || c.Code != "none" || len(c.Items) != 0 {
		t.Fatalf("a capacity hold should leave the check ok: %+v", c)
	}
	if !strings.Contains(log.String(), "level=INFO msg=\"runtime diagnostic\"") {
		t.Fatalf("a hold should log at INFO: %s", log.String())
	}

	err := fmt.Errorf("register: %w", &runtime.IngressConflictError{Err: runtime.ErrIngressNamespaceOwned, Namespace: "github/acme", Name: "github/scope_b/github", ScopeID: "scope_b"})
	d.reportIn("extension_ingress", "github/scope_a/github", diagnosis{scope: "scope_a", detail: ingressConflict(err)}, errorCode(err), "secret-looking cause "+err.Error())

	if c := d.diagnosticsCheck(ctx); c.Status != runtime.CheckOK || len(c.Items) != 0 {
		t.Fatalf("an ingress refusal is listed in runtime_diagnostics too: %+v", c)
	}
	refusals := d.ingressRefusals()
	want := "github/scope_a/github: ingress not registered (ingress_namespace_owned) in scope scope_a; namespace github/acme belongs to scope scope_b (as github/scope_b/github): " + ingressFix("ingress_namespace_owned")
	if len(refusals) != 1 || refusals[0].code != "ingress_namespace_owned" || refusals[0].text != want {
		t.Fatalf("refusals:\n got %+v\nwant %s", refusals, want)
	}
	if strings.Contains(refusals[0].text, "secret-looking") {
		t.Fatalf("the cause reached the check: %s", refusals[0].text)
	}
	if !strings.Contains(log.String(), "level=WARN msg=\"runtime diagnostic\" kind=extension_ingress") || !strings.Contains(log.String(), "scope=scope_a") {
		t.Fatalf("a failure should log at WARN with its scope: %s", log.String())
	}
	d.clear("extension_ingress", "github/scope_a/github")
	if refusals := d.ingressRefusals(); len(refusals) != 0 {
		t.Fatalf("a cleared refusal should leave the check: %+v", refusals)
	}
}

// TestDiagnosticsCheckResolvesScopes: a per-record diagnostic's scope comes
// from storage (a Work's own, an execution's Work's, an Event's), and a
// daemon-wide one has none. Oldest is listed first, and the list is bounded.
func TestDiagnosticsCheckResolvesScopes(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	clock := conformance.NewClock()
	at := clock.Now()
	if err := store.Transact(ctx, storage.Guard{Now: at}, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "eng", Name: "eng"}, 0); err != nil {
			return err
		}
		event := domain.Event{ID: "e", Type: "fixture.changed", Source: "fixture", DeliveryID: "e", OccurredAt: at, ReceivedAt: at}
		if _, _, err := tx.AcceptEvent(event); err != nil {
			return err
		}
		if err := tx.SetEventScope("e", "eng"); err != nil {
			return err
		}
		if err := tx.PutWork(domain.Work{ID: "w", ScopeID: "eng", Kind: "fixture.work", State: domain.WorkReady}, 0); err != nil {
			return err
		}
		return tx.PutExecution(domain.Execution{ID: "x", WorkID: "w", ExecutorBinding: "run", Executor: "fixture", Attempt: 1, State: domain.ExecutionPending, TriggerID: event.ID}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	d := diagnosticsDaemon(clock, &log)
	d.coord = store
	d.report("start", "w", "not_eligible")
	clock.Advance(time.Second)
	d.report("observe", "x", "executor_failed")
	clock.Advance(time.Second)
	d.report("route", "e", "route_failed")
	clock.Advance(time.Second)
	d.report("retention", "", "internal")
	clock.Advance(time.Second)
	d.report("route", "gone", "route_failed")
	c := d.diagnosticsCheck(ctx)
	scopes := []string{"scope=eng", "scope=eng", "scope=eng", "", ""}
	kinds := []string{"kind=start id=w", "kind=observe id=x", "kind=route id=e", "kind=retention id=-", "kind=route id=gone"}
	if len(c.Items) != len(kinds) {
		t.Fatalf("items: %v", c.Items)
	}
	for i, item := range c.Items {
		if !strings.HasPrefix(item, kinds[i]) || strings.Contains(item, "scope=") != (scopes[i] != "") || !strings.Contains(item, scopes[i]) {
			t.Fatalf("item %d: %s (want %s, %q)", i, item, kinds[i], scopes[i])
		}
	}

	for i := range diagnosticsLimit + 5 {
		clock.Advance(time.Second)
		d.report("route", domain.ID(fmt.Sprintf("more-%02d", i)), "route_failed")
	}
	c = d.diagnosticsCheck(ctx)
	if len(c.Items) != diagnosticsLimit || !strings.HasPrefix(c.Items[0], "kind=start id=w") || !strings.Contains(c.Detail, "30 runtime diagnostic(s) active") {
		t.Fatalf("bounded list: %s %v", c.Detail, c.Items)
	}
}

// TestIngressConflictErrorMatches: the typed conflict still matches its
// sentinel and extension.ErrConflict, as callers test for.
func TestIngressConflictErrorMatches(t *testing.T) {
	err := error(&runtime.IngressConflictError{Err: runtime.ErrIngressNameTaken, Namespace: "n", Name: "x", ScopeID: "s"})
	if errorCode(err) != "ingress_name_taken" || ingressConflict(err) != "the name x is stored for namespace n in scope s" {
		t.Fatalf("code %q detail %q", errorCode(err), ingressConflict(err))
	}
	if !errors.Is(err, extension.ErrConflict) {
		t.Fatal("should match extension.ErrConflict")
	}
}

// flakyStore fails every transaction while fail is set.
type flakyStore struct {
	storage.Store
	fail bool
}

func (s *flakyStore) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	if s.fail {
		return storage.ErrConflict
	}
	return s.Store.Transact(ctx, g, fn)
}

// TestDiagnosticsCheckClearsOnRecovery: a daemon-wide diagnostic (the start
// pass couldn't read storage) leaves runtime_diagnostics once the pass
// succeeds, so the check shows what is still failing, not what once did.
// The control: while storage still fails, it stays. A telemetry diagnostic,
// which nothing clears, is never listed.
func TestDiagnosticsCheckClearsOnRecovery(t *testing.T) {
	ctx := context.Background()
	inner, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer inner.Close()
	clock := conformance.NewClock()
	var log bytes.Buffer
	d := diagnosticsDaemon(clock, &log)
	store := &flakyStore{Store: inner, fail: true}
	d.coord = store
	d.report("telemetry", "", "record_failed")
	d.current.Store(&components{scheduler: &runtime.Scheduler{}})
	d.startReady(ctx)
	if c := d.diagnosticsCheck(ctx); len(c.Items) != 1 || !strings.HasPrefix(c.Items[0], "kind=start id=- code=conflict") {
		t.Fatalf("a failing start pass should show: %+v", c)
	}
	d.startReady(ctx)
	if c := d.diagnosticsCheck(ctx); c.Status != runtime.CheckWarn {
		t.Fatalf("control: still failing, still shown: %+v", c)
	}
	store.fail = false
	d.startReady(ctx)
	if c := d.diagnosticsCheck(ctx); c.Status != runtime.CheckOK || len(c.Items) != 0 {
		t.Fatalf("a recovered start pass should leave the check: %+v", c)
	}
}
