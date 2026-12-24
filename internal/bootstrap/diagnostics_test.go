package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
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

// TestHeldWorkIsNoDiagnostic: Work held because its launch was refused for
// capacity isn't offered a start, so nothing is logged at WARN and doctor
// lists nothing while it waits, and it starts once its hold ends. The
// control: Work that failed, with input it can't start on until its retry, is
// listed.
func TestHeldWorkIsNoDiagnostic(t *testing.T) {
	d, f, executor := startFixture(t, runtimetest.Store(t, "direct"), func(o *runtime.SchedulerOptions) {
		o.Retry = runtime.RetryPolicy{Delays: []time.Duration{time.Hour}}
	})
	var log bytes.Buffer
	d.log = slog.New(slog.NewTextHandler(&log, nil))
	full, runs := true, 0
	executor.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if full {
			return nil, &extension.NoCapacityError{Reason: "one at a time", Executor: true}
		}
		runs++
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &runtimetest.Handle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed}}}, nil
	}
	pass := func() {
		d.startReady(d.ctx)
		d.wg.Wait()
	}
	work := arrive(t, f, "a")
	for range 3 {
		pass()
		if c := d.diagnosticsCheck(d.ctx); c.Status != runtime.CheckOK || len(c.Items) != 0 {
			t.Fatalf("held Work is a problem: %+v", c)
		}
	}
	if got := log.String(); strings.Contains(got, "level=WARN") || strings.Count(got, "code=executor_capacity") != 1 {
		t.Fatalf("one refusal logged:\n%s", got)
	}
	runtimetest.Read(t, f, func(tx storage.Tx) error {
		if _, held, err := runtime.HoldInTx(tx, work); err != nil || !held {
			t.Fatalf("control: the Work isn't held (%v)", err)
		}
		return nil
	})

	full = false
	f.Clock.Advance(time.Hour)
	c := d.current.Load()
	if _, err := c.scheduler.Poll(d.ctx, c.timers, 10); err != nil {
		t.Fatal(err)
	}
	pass()
	if runs != 1 {
		t.Fatalf("ran %d times once its hold ended, want once", runs)
	}
	runtimetest.RequireAccept(t, f, "reply/a", &domain.CorrelationKey{Source: "fixture/account", ExternalID: "a"})
	runtimetest.RequireRoute(t, f.Driver, "reply/a")
	pass()
	if c := d.diagnosticsCheck(d.ctx); len(c.Items) != 1 || !strings.Contains(c.Items[0], "code=not_eligible") {
		t.Fatalf("control: failed Work waiting to retry isn't listed: %+v", c)
	}
}

// TestHeldCode: a hold placed as Work is claimed (by a start gate, or an
// operator just before) is a hold too. The control: a start gate that
// couldn't decide is a fault.
func TestHeldCode(t *testing.T) {
	for err, hold := range map[error]bool{runtime.ErrWorkHeld: true, runtime.ErrGateHeld: true, runtime.ErrStartGate: false, runtime.ErrNotEligible: false} {
		if code := errorCode(err); holdCode(code) != hold {
			t.Errorf("%v is reported as %s, a hold: %v", err, code, !hold)
		}
	}
}

// stoppable is a runtimetest executor whose attempts can be stopped.
type stoppable struct {
	*runtimetest.Executor
	stops *atomic.Int32
}

func (s stoppable) Stop(context.Context, domain.ID, uint64) error {
	s.stops.Add(1)
	return nil
}

// TestCancelledAttemptIsNoDiagnostic: Work cancelled while its attempt
// launches or runs takes the attempt's authority away. The attempt is
// stopped, and neither logged at WARN nor listed by doctor. The control: a
// launch that fails by itself is listed, until its Work is cancelled.
func TestCancelledAttemptIsNoDiagnostic(t *testing.T) {
	persist := func(r extension.RunRequest) error {
		return r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)})
	}
	completed := extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}
	for name, c := range map[string]struct {
		// run is the executor's; cancelled returns once the Work has been.
		run   func(r extension.RunRequest, cancelled func()) (extension.RunHandle, error)
		stops int32
	}{
		"before its executor has it": {func(r extension.RunRequest, cancelled func()) (extension.RunHandle, error) {
			cancelled()
			return nil, persist(r)
		}, 1},
		// Nothing says the launch failed, so the runtime's follow-up stops it.
		"as its launch ends": {func(r extension.RunRequest, cancelled func()) (extension.RunHandle, error) {
			err := persist(r)
			cancelled()
			return &runtimetest.Handle{Result: completed}, err
		}, 0},
		"while it runs": {func(r extension.RunRequest, cancelled func()) (extension.RunHandle, error) {
			return &runtimetest.Handle{WaitFn: func(context.Context) (extension.Result, error) {
				cancelled()
				return completed, nil
			}}, persist(r)
		}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			d, f, executor := startFixture(t, runtimetest.Store(t, "direct"), nil)
			var log bytes.Buffer
			d.log = slog.New(slog.NewTextHandler(&log, nil))
			stops := &atomic.Int32{}
			d.external.executors = map[string]extension.Executor{"fixture": stoppable{executor, stops}}
			executor.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
				return c.run(r, func() {
					if err := d.current.Load().scheduler.Cancel(context.Background(), r.Work.ID); err != nil {
						t.Error(err)
					}
				})
			}
			arrive(t, f, "a")
			d.startReady(d.ctx)
			d.wg.Wait()
			if check := d.diagnosticsCheck(d.ctx); check.Status != runtime.CheckOK || strings.Contains(log.String(), "level=WARN") {
				t.Fatalf("a cancel is a problem: %+v\n%s", check, log.String())
			}
			if stops.Load() != c.stops {
				t.Fatalf("stopped %d times, want %d", stops.Load(), c.stops)
			}
		})
	}

	d, f, executor := startFixture(t, runtimetest.Store(t, "direct"), nil)
	d.external.executors = map[string]extension.Executor{"fixture": stoppable{executor, &atomic.Int32{}}}
	executor.OnRun = func(context.Context, extension.RunRequest) (extension.RunHandle, error) {
		return nil, errors.New("no such image")
	}
	work := arrive(t, f, "a")
	d.startReady(d.ctx)
	d.wg.Wait()
	if check := d.diagnosticsCheck(d.ctx); len(check.Items) != 1 || !strings.Contains(check.Items[0], "code=executor_failed") {
		t.Fatalf("control: a failed launch isn't listed: %+v", check)
	}
	if err := d.current.Load().scheduler.Cancel(d.ctx, work); err != nil {
		t.Fatal(err)
	}
	d.startReady(d.ctx)
	if check := d.diagnosticsCheck(d.ctx); len(check.Items) != 0 {
		t.Fatalf("cancelled Work is still listed: %+v", check)
	}
}
