package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

func TestProductionSchedulerSharedCases(t *testing.T) {
	selected := map[string]bool{"concurrent_correlations_and_attempts": true, "independent_work_progress": true, "first_match_replay_and_drop_audit": true, "multi_key_attachment_conflict_and_order": true, "uncorrelated_and_terminal_successor": true, "route_opened_successor": true, "unsupported_policy_explicit_fallback": true, "completion_inject_orders": true, "completion_settles_unrouted_input": true, "lease_loss_adoption_and_stale_result": true, "retry_backoff_exhaustion_and_manual_event": true, "retry_cancel_orders": true, "input_renews_spent_retries": true, "unmatched_and_contradictory_target": true}
	for _, mode := range []string{"persistent", "reopen"} {
		t.Run(mode, func(t *testing.T) {
			for _, c := range conformance.RuntimeCases() {
				if !selected[c.Name] {
					continue
				}
				t.Run(c.Name, func(t *testing.T) {
					if err := c.Check(func(o conformance.RuntimeOptions) conformance.RuntimeFixture {
						f, _ := schedulerFixture(t, mode, o)
						return f
					}); err != nil {
						t.Fatal(err)
					}
				})
			}
		})
	}
}

func seedSchedulerWork(t *testing.T, f conformance.RuntimeFixture, id string) domain.ID {
	t.Helper()
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: id}
	requireAccept(t, f, "trigger/"+id, &key)
	requireRoute(t, f.Driver, domain.ID("trigger/"+id))
	return domain.ID("work/" + id)
}
func schedulerDefaultOptions(f conformance.RuntimeFixture, executor extension.Executor) runtime.SchedulerOptions {
	return runtime.SchedulerOptions{Owner: "other-owner", LeaseDuration: time.Minute, Generation: "fixture-generation", Executors: map[string]extension.Executor{"fixture": executor}}
}

func TestProductionSchedulerBlockedRunAllowsIndependentProgress(t *testing.T) {
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	a := seedSchedulerWork(t, f, "a")
	b := seedSchedulerWork(t, f, "b")
	entered, release := make(chan struct{}), make(chan struct{})
	executor.OnRun = func(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		if r.Work.ID == a {
			close(entered)
			<-release
		}
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}}, nil
	}
	first := f.Driver.(*schedulerDriver).Scheduler
	second := newTestScheduler(t, f, schedulerDefaultOptions(f, executor))
	done := make(chan error, 1)
	go func() { _, err := first.Start(context.Background(), a); done <- err }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not enter")
	}
	progress := make(chan error, 1)
	go func() {
		attempt, err := second.Start(context.Background(), b)
		if err == nil {
			err = second.Observe(context.Background(), attempt)
		}
		progress <- err
	}()
	select {
	case err := <-progress:
		close(release)
		if firstErr := <-done; firstErr != nil {
			t.Fatal(firstErr)
		}
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		<-done
		t.Fatal("blocked Run serialized unrelated Work or held storage transaction")
	}
}

func TestProductionSchedulerCapacityAcrossInstances(t *testing.T) {
	for _, kind := range []string{"global", "scope", "ancestor"} {
		t.Run(kind, func(t *testing.T) {
			f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
			a := seedSchedulerWork(t, f, "a")
			b := seedSchedulerWork(t, f, "b")
			o := schedulerDefaultOptions(f, executor)
			switch kind {
			case "global":
				o.GlobalLimit = 1
			case "scope":
				o.ScopeLimits = map[domain.ID]int{"routing-scope": 1}
			case "ancestor":
				routingRead(t, f, func(tx storage.Tx) error {
					if err := tx.PutScope(domain.Scope{ID: "parent", Name: "parent"}, 0); err != nil {
						return err
					}
					s, err := tx.Scope("routing-scope")
					if err != nil {
						return err
					}
					s.ParentID = "parent"
					return tx.PutScope(s, s.Revision)
				})
				o.ScopeLimits = map[domain.ID]int{"parent": 1}
			}
			one := newTestScheduler(t, f, o)
			o.Owner = "third-owner"
			two := newTestScheduler(t, f, o)
			gate := make(chan struct{})
			results := make(chan error, 2)
			go func() { <-gate; _, err := one.Start(context.Background(), a); results <- err }()
			go func() { <-gate; _, err := two.Start(context.Background(), b); results <- err }()
			close(gate)
			success := 0
			for range 2 {
				if <-results == nil {
					success++
				}
			}
			if success != 1 {
				t.Fatalf("%s cap admitted %d competing attempts", kind, success)
			}
			runs, _, _, _ := executor.Counts()
			if runs != 1 {
				t.Fatalf("cap checked after %d Run calls", runs)
			}
			routingRead(t, f, func(tx storage.Tx) error {
				xs, err := tx.ListExecutions("")
				if err == nil && len(xs) != 1 {
					return fmt.Errorf("capacity rejection leaked attempt: %d", len(xs))
				}
				return err
			})
		})
	}
}

// Executor pools (#13): attempts of a pooled executor count against their
// pool's limit only, so a full global (agent) limit does not hold back a job
// and a full job pool does not hold back an agent turn.
func TestProductionSchedulerExecutorPools(t *testing.T) {
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	o := schedulerDefaultOptions(f, executor)
	o.Executors["job"] = executor
	o.GlobalLimit, o.ExecutorPools, o.PoolLimits = 1, map[string]string{"job": "jobs"}, map[string]int{"jobs": 1}
	s := newTestScheduler(t, f, o)
	bind := func(name string) {
		routingRead(t, f, func(tx storage.Tx) error {
			scope, err := tx.Scope("routing-scope")
			if err != nil {
				return err
			}
			scope.Bindings = []domain.Binding{{Name: "fixture", Executor: name}}
			return tx.PutScope(scope, scope.Revision)
		})
	}
	// The fixture router knows only the fixture executor, so route first and
	// pin the binding's executor at Start.
	start := func(id, executor string) error {
		bind("fixture")
		work := seedSchedulerWork(t, f, id)
		bind(executor)
		_, err := s.Start(context.Background(), work)
		return err
	}
	if err := start("agent-1", "fixture"); err != nil {
		t.Fatal(err)
	}
	if err := start("job-1", "job"); err != nil {
		t.Fatalf("a full agent limit held back a job: %v", err)
	}
	var capacity *runtime.CapacityError
	if err := start("job-2", "job"); !errors.As(err, &capacity) || !errors.Is(err, runtime.ErrCapacity) || capacity.Pool != "jobs" || capacity.Running != 1 || capacity.Max != 1 {
		t.Fatalf("job pool: %v", err)
	}
	if err := start("agent-2", "fixture"); !errors.As(err, &capacity) || capacity.Pool != runtime.GlobalPool || capacity.Running != 1 {
		t.Fatalf("global pool: %v", err)
	}
	usage, err := s.Capacity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []runtime.PoolUsage{{Pool: runtime.GlobalPool, Running: 1, Limit: 1}, {Pool: "jobs", Running: 1, Limit: 1}}
	if !reflect.DeepEqual(usage, want) {
		t.Fatalf("capacity = %+v, want %+v", usage, want)
	}
	for _, bad := range []runtime.SchedulerOptions{
		{ExecutorPools: map[string]string{"job": runtime.GlobalPool}},
		{ExecutorPools: map[string]string{"job": ""}},
		{PoolLimits: map[string]int{"jobs": -1}},
	} {
		bad.Owner, bad.Generation = "owner", "generation"
		if _, err := runtime.NewScheduler(f.Store, f.Clock.Now, f.Driver.(*schedulerDriver).Router, bad); !errors.Is(err, storage.ErrInvalid) {
			t.Fatalf("NewScheduler(%+v) = %v", bad, err)
		}
	}
}

func TestProductionSchedulerRecoveryFencesAndPreservesAttempt(t *testing.T) {
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "recover")
	first := f.Driver.(*schedulerDriver).Scheduler
	attempt, err := first.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	second := newTestScheduler(t, f, schedulerDefaultOptions(f, executor))
	if _, err = second.Recover(context.Background(), attempt.Lease.ExecutionID); err == nil {
		t.Fatal("live lease stolen")
	}
	f.Clock.Advance(time.Minute)
	if err = first.Renew(context.Background(), attempt.Lease); !errors.Is(err, storage.ErrLeaseLost) {
		t.Fatalf("exactexpiry renewal: %v", err)
	}
	recovered, err := second.Recover(context.Background(), attempt.Lease.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Lease.ExecutionID != attempt.Lease.ExecutionID || recovered.Lease.Epoch <= attempt.Lease.Epoch {
		t.Fatalf("bad recovered authority: %+v", recovered.Lease)
	}
	if err = first.Complete(context.Background(), attempt.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}); !errors.Is(err, storage.ErrLeaseLost) {
		t.Fatalf("stale completion committed: %v", err)
	}
	if err = attempt.Request.PersistRecovery(domain.Payload{Schema: "fixture.stale.v1", Data: []byte(`{}`)}); !errors.Is(err, storage.ErrLeaseLost) {
		t.Fatalf("stale recoverymetadata write committed: %v", err)
	}
	if err = second.Observe(context.Background(), recovered); err != nil {
		t.Fatal(err)
	}
	runs, recovers, _, _ := executor.Counts()
	if runs != 1 || recovers != 1 {
		t.Fatalf("recovery launched replacement: run%d recover%d", runs, recovers)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		xs, err := tx.ListExecutions(work)
		if err == nil && (len(xs) != 1 || xs[0].State != domain.ExecutionCompleted) {
			return fmt.Errorf("lost recovered attempt history: %+v", xs)
		}
		return err
	})
}

func TestProductionSchedulerRecoveryFailureRequiresStopEvidence(t *testing.T) {
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "uncertain")
	s := f.Driver.(*schedulerDriver).Scheduler
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	f.Clock.Advance(time.Minute)
	executor.Mu.Lock()
	executor.NotAdoptable = true
	executor.Mu.Unlock()
	second := newTestScheduler(t, f, schedulerDefaultOptions(f, executor))
	failedRecovery, recoverErr := second.Recover(context.Background(), a.Lease.ExecutionID)
	if err = recoverErr; !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("unverifiable process result: %v", err)
	}
	f.Clock.Advance(5 * time.Minute)
	if err = f.Driver.(*schedulerDriver).Retry(work, "", false); err != nil {
		t.Fatal(err)
	}
	if _, err = second.Start(context.Background(), work); err == nil {
		t.Fatal("unverifiable previous process allowed replacement")
	}
	runs, _, _, _ := executor.Counts()
	if runs != 1 {
		t.Fatal("replacement Run before exclusion proof")
	}
	if err = second.ConfirmStopped(context.Background(), a.Lease.ExecutionID, failedRecovery.Lease.Epoch); err != nil {
		t.Fatal(err)
	}
	if _, err = second.Start(context.Background(), work); err != nil {
		t.Fatal(err)
	}
	runs, _, _, _ = executor.Counts()
	if runs != 2 {
		t.Fatalf("exclusion proof did not allow replacement: %d", runs)
	}
}

func TestProductionSchedulerPinnedExecutorAfterBindingReload(t *testing.T) {
	f, old := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "pin")
	first := f.Driver.(*schedulerDriver).Scheduler
	a, err := first.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		s, err := tx.Scope("routing-scope")
		if err != nil {
			return err
		}
		s.Bindings[0].Executor = "replacement"
		s.Bindings[0].Config = domain.Payload{Schema: "fixture.config.v1", Data: []byte(`{"generation":2}`)}
		return tx.PutScope(s, s.Revision)
	})
	replacement := &schedulerExecutor{}
	o := schedulerDefaultOptions(f, old)
	o.Generation = "new-generation"
	o.HistoricalExecutors = map[string]map[string]extension.Executor{"fixture-generation": {"fixture": old}}
	o.Executors["replacement"] = replacement
	second := newTestScheduler(t, f, o)
	f.Clock.Advance(time.Minute)
	recovered, err := second.Recover(context.Background(), a.Lease.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Request.Execution.ID != a.Request.Execution.ID || !reflect.DeepEqual(recovered.Request.Context.Config, a.Request.Context.Config) {
		t.Fatal("recovery used reloaded binding/config instead of attempt snapshot")
	}
	_, oldRecovers, _, _ := old.Counts()
	newRuns, newRecovers, _, _ := replacement.Counts()
	if oldRecovers != 1 || newRuns != 0 || newRecovers != 0 {
		t.Fatalf("recovery switched executors: oldRecover%d newRun%d newRecover%d", oldRecovers, newRuns, newRecovers)
	}
}

func TestProductionSchedulerReleaseRequiresSameAttemptRecovery(t *testing.T) {
	f, e := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "release")
	s := f.Driver.(*schedulerDriver).Scheduler
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Release(context.Background(), a.Lease); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Start(context.Background(), work); err == nil {
		t.Fatal("release permitted second attempt")
	}
	second := newTestScheduler(t, f, schedulerDefaultOptions(f, e))
	recovered, err := second.Recover(context.Background(), a.Lease.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Lease.Epoch <= a.Lease.Epoch || recovered.Lease.ExecutionID != a.Lease.ExecutionID {
		t.Fatal("release reset attempt identity or epoch")
	}
	if runs, recoveries, _, _ := e.Counts(); runs != 1 || recoveries != 1 {
		t.Fatalf("release launched replacement: run%d recover%d", runs, recoveries)
	}
}

func TestProductionSchedulerCancellationAndOutcomeOrders(t *testing.T) {
	for _, cancelFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelFirst), func(t *testing.T) {
			f, _ := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
			work := seedSchedulerWork(t, f, "cancel")
			s := f.Driver.(*schedulerDriver).Scheduler
			a, err := s.Start(context.Background(), work)
			if err != nil {
				t.Fatal(err)
			}
			if cancelFirst {
				if err = s.Cancel(context.Background(), work); err != nil {
					t.Fatal(err)
				}
				if err = s.Observe(context.Background(), a); !errors.Is(err, storage.ErrLeaseLost) {
					t.Fatalf("cancelled outcome regained authority: %v", err)
				}
			} else {
				if err = s.Observe(context.Background(), a); err != nil {
					t.Fatal(err)
				}
				if err = s.Cancel(context.Background(), work); err != nil {
					t.Fatal(err)
				}
			}
			routingRead(t, f, func(tx storage.Tx) error {
				w, err := tx.Work(work)
				if err != nil {
					return err
				}
				x, err := tx.Execution(a.Lease.ExecutionID)
				if err != nil {
					return err
				}
				wantWork, wantAttempt := domain.WorkCompleted, domain.ExecutionCompleted
				if cancelFirst {
					wantWork, wantAttempt = domain.WorkCancelled, domain.ExecutionCancelled
				}
				if w.State != wantWork || x.State != wantAttempt {
					return fmt.Errorf("terminalwinner changed: work%s attempt%s", w.State, x.State)
				}
				return nil
			})
		})
	}
}

func TestProductionSchedulerScopeLimitDoesNotBecomeGlobal(t *testing.T) {
	f, e := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	a := seedSchedulerWork(t, f, "limited")
	routingRead(t, f, func(tx storage.Tx) error {
		s, err := tx.Scope("routing-scope")
		if err != nil {
			return err
		}
		s.ID = "other-scope"
		s.Name = "other"
		return tx.PutScope(s, 0)
	})
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "independent-scope"}
	event := routingEvent(f, "other-trigger", &key)
	if _, _, err := f.Driver.(*schedulerDriver).Ingress.Accept(context.Background(), "other-scope", event); err != nil {
		t.Fatal(err)
	}
	requireRoute(t, f.Driver, event.ID)
	o := schedulerDefaultOptions(f, e)
	o.ScopeLimits = map[domain.ID]int{"routing-scope": 1}
	one := newTestScheduler(t, f, o)
	o.Owner = "third-owner"
	two := newTestScheduler(t, f, o)
	if _, err := one.Start(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := two.Start(context.Background(), "work/independent-scope"); err != nil {
		t.Fatalf("scope cap blocked independent scope: %v", err)
	}
}

type schedulerHintError struct{ hint extension.RetryHint }

func (schedulerHintError) Error() string                    { return "fixture generic rate limit" }
func (e schedulerHintError) RetryHint() extension.RetryHint { return e.hint }
func TestProductionSchedulerRetryHintValidation(t *testing.T) {
	f, e := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "hint")
	s := f.Driver.(*schedulerDriver).Scheduler
	reset := f.Clock.Now().Add(10 * time.Minute)
	e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &schedulerHandle{Err: schedulerHintError{runtime.RetryHint{ResetAt: &reset}}}, nil
	}
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Observe(context.Background(), a)
	state, err := s.RetryStatus(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	if !state.EligibleAt.Equal(reset.Add(2 * time.Minute)) {
		t.Fatalf("retry hint not applied: %+v", state)
	}
	zero := time.Time{}
	tooFar := f.Clock.Now().Add(366 * 24 * time.Hour)
	for _, hint := range []runtime.RetryHint{{ResetAt: &zero}, {ResetAt: &tooFar}} {
		if delay, ok := runtime.RetryDelay(f.Clock.Now(), hint, 1); ok {
			t.Fatalf("unusable retry hint accepted: %+v %v", hint, delay)
		}
	}
	if delay, ok := runtime.RetryDelay(f.Clock.Now(), runtime.RetryHint{}, 1); !ok || delay != 30*time.Minute {
		t.Fatalf("unknown reset delay: %v %v", delay, ok)
	}
}

// TestUnusableRetryHintTakesTheOrdinaryBackoff: a hint that says nothing
// usable never refuses the failure it came with.
func TestUnusableRetryHintTakesTheOrdinaryBackoff(t *testing.T) {
	f, _ := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	s := f.Driver.(*schedulerDriver).Scheduler
	zero, tooFar := time.Time{}, f.Clock.Now().Add(366*24*time.Hour)
	for name, reset := range map[string]*time.Time{"zero": &zero, "too-far": &tooFar} {
		work := seedSchedulerWork(t, f, name)
		a, err := s.Start(context.Background(), work)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Complete(context.Background(), a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed}, RetryHint: &extension.RetryHint{ResetAt: reset}}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		state, err := s.RetryStatus(context.Background(), work)
		if err != nil {
			t.Fatal(err)
		}
		if want := f.Clock.Now().Add(5 * time.Minute); state.FailureCount != 1 || !state.EligibleAt.Equal(want) {
			t.Fatalf("%s: retry %+v, want the first ordinary delay, %v", name, state, want)
		}
	}
}

// TestRetryDelayMargin: the margin past a known reset follows the wait, from
// two seconds to two minutes, and a repeated failure gets all of it.
func TestRetryDelayMargin(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, c := range []struct {
		wait     time.Duration
		failures int
		want     time.Duration
	}{
		{-time.Second, 1, 2 * time.Second},
		{0, 1, 2 * time.Second},
		{2 * time.Second, 1, 4 * time.Second},
		{time.Minute, 1, 75 * time.Second},
		{8 * time.Minute, 1, 10 * time.Minute},
		{5 * time.Hour, 1, 5*time.Hour + 2*time.Minute},
		{2 * time.Second, 2, 2*time.Minute + 2*time.Second},
		{-time.Second, 2, 2 * time.Minute},
		{-time.Hour, 1, 2 * time.Second},
		{-time.Hour, 2, 2 * time.Minute},
		{5 * time.Hour, 2, 5*time.Hour + 2*time.Minute},
	} {
		reset := now.Add(c.wait)
		if got, ok := runtime.RetryDelay(now, runtime.RetryHint{ResetAt: &reset}, c.failures); !ok || got != c.want {
			t.Errorf("reset in %v after %d failures: %v %v, want %v", c.wait, c.failures, got, ok, c.want)
		}
	}
}

// TestProductionSchedulerObserveKeepsTheCause: an executor that fails with
// a refusal (extension.OperationError) leaves its code and message on the
// failed attempt and on Observe's error, for the web view and the log to
// say what went wrong; any other error's text stays out (it may carry
// provider output), and neither error joins Observe's, so the host never
// classifies the executor's own error as its own.
func TestProductionSchedulerObserveKeepsTheCause(t *testing.T) {
	for _, c := range []struct {
		name, want string
		err        error
	}{
		{"refusal", "executor observation failed: not_allowed: gh may not wait on ops", &extension.OperationError{Code: "not_allowed", Message: "gh may not wait on ops"}},
		{"other", "executor observation failed", fmt.Errorf("provider said token=secret: %w", storage.ErrConflict)},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, e := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
			work := seedSchedulerWork(t, f, "cause-"+c.name)
			s := f.Driver.(*schedulerDriver).Scheduler
			e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
				if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
					return nil, err
				}
				return &schedulerHandle{Err: c.err}, nil
			}
			a, err := s.Start(context.Background(), work)
			if err != nil {
				t.Fatal(err)
			}
			err = s.Observe(context.Background(), a)
			if !errors.Is(err, runtime.ErrExecutorCall) || errors.Is(err, storage.ErrConflict) {
				t.Fatalf("observe: %v", err)
			}
			if got, want := runtime.FailureCause(err), strings.TrimPrefix(strings.TrimPrefix(c.want, "executor observation failed"), ": "); got != want {
				t.Fatalf("cause: %q, want %q", got, want)
			}
			attempt, err := s.InspectAttempt(context.Background(), a.Lease.ExecutionID)
			if err != nil {
				t.Fatal(err)
			}
			if attempt.Result == nil || attempt.Result.Outcome.Summary != c.want {
				t.Fatalf("failed attempt: %+v", attempt.Result)
			}
		})
	}
}

// TestProductionSchedulerResultRetryHint: a structured failed result may carry
// the retry hint itself (a usage limit with its reset). Core applies it like a
// hinted executor error, but the observed result also proves the attempt
// finished, so no uncertain resource hold remains. A hint on any other
// outcome is invalid.
func TestProductionSchedulerResultRetryHint(t *testing.T) {
	f, e := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "result-hint")
	s := f.Driver.(*schedulerDriver).Scheduler
	reset := f.Clock.Now().Add(40 * time.Minute)
	e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed, Summary: "usage limit"}, RetryHint: &extension.RetryHint{ResetAt: &reset}}}, nil
	}
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Observe(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	state, err := s.RetryStatus(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	if !state.EligibleAt.Equal(reset.Add(2 * time.Minute)) {
		t.Fatalf("result retry hint not applied: %+v", state)
	}
	attempt, err := s.InspectAttempt(context.Background(), a.Lease.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	if !attempt.Excluded {
		t.Fatalf("an observed hinted result left an uncertain hold: %+v", attempt)
	}
	if err := extension.ValidateResult(extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff}, RetryHint: &extension.RetryHint{}}); !errors.Is(err, extension.ErrInvalid) {
		t.Fatalf("a hint on a handoff outcome was accepted: %v", err)
	}
	if err := extension.ValidateResult(extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}, Permanent: true}); !errors.Is(err, extension.ErrInvalid) {
		t.Fatalf("a permanent completed outcome was accepted: %v", err)
	}
	if err := extension.ValidateResult(extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed}, Permanent: true, RetryHint: &extension.RetryHint{}}); !errors.Is(err, extension.ErrInvalid) {
		t.Fatalf("a permanent failure with a retry hint was accepted: %v", err)
	}
	if err := extension.ValidateResult(extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed}, Permanent: true}); err != nil {
		t.Fatalf("a permanent failure was refused: %v", err)
	}
}

func TestProductionSchedulerInjectCompletionRaceRetainsInput(t *testing.T) {
	o := routingOptions(routingHandlerFunc(routingDecision), "inject")
	o.Capabilities = domain.Capabilities{Inject: true}
	f, e := schedulerFixture(t, "reopen", o)
	work := seedSchedulerWork(t, f, "inject")
	s := f.Driver.(*schedulerDriver).Scheduler
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "inject"}
	requireAccept(t, f, "incoming", &key)
	requireRoute(t, f.Driver, "incoming")
	intents, err := f.Driver.(*schedulerDriver).Router.Intents(context.Background(), work)
	if err != nil || len(intents) != 1 {
		t.Fatalf("intent: %+v %v", intents, err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	e.OnInject = func(context.Context, domain.ID, domain.Event) error { close(entered); <-release; return nil }
	done := make(chan error, 1)
	go func() { done <- s.DispatchControl(context.Background(), intents[0].ID) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Inject not invoked")
	}
	// Complete must transact while Inject is still blocked outside storage.
	completed := make(chan error, 1)
	go func() { completed <- s.Observe(context.Background(), a) }()
	select {
	case err = <-completed:
		if err != nil {
			close(release)
			<-done
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		<-done
		t.Fatal("Inject held coordination transaction")
	}
	pending, err := f.Driver.(*schedulerDriver).Router.PendingInputs(context.Background(), work)
	if err != nil {
		close(release)
		<-done
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].EventID != "incoming" {
		close(release)
		<-done
		t.Fatalf("inflight injection discarded input: %+v", pending)
	}
	next, err := s.Start(context.Background(), work)
	if err != nil {
		close(release)
		<-done
		t.Fatal(err)
	}
	close(release)
	if err = <-done; err != nil && !errors.Is(err, runtime.ErrControlDispatch) {
		t.Fatal(err)
	}
	if err = s.DispatchControl(context.Background(), intents[0].ID); err != nil {
		t.Fatal(err)
	}
	e.Mu.Lock()
	targets := append([]domain.ID(nil), e.Injects...)
	e.Mu.Unlock()
	if !reflect.DeepEqual(targets, []domain.ID{a.Lease.ExecutionID}) || next.Lease.ExecutionID == a.Lease.ExecutionID {
		t.Fatalf("old injection retargeted replacement: %v", targets)
	}
}

// TestProductionSchedulerInjectConsumptionProof: a finished result's
// ConsumedInputs consumes an input core injected into that attempt (accepted
// intent) with the turn, so the next attempt is not given it again (an
// interjected message starts no other turn). An input that was only routed (no
// accepted injection) or an unknown Event named in the proof stays pending: the
// proof grants no authority. Duplicate IDs are an invalid result.
func TestProductionSchedulerInjectConsumptionProof(t *testing.T) {
	o := routingOptions(routingHandlerFunc(routingDecision), "inject")
	o.Capabilities = domain.Capabilities{Inject: true}
	f, e := schedulerFixture(t, "reopen", o)
	work := seedSchedulerWork(t, f, "consume")
	s := f.Driver.(*schedulerDriver).Scheduler
	handle := &schedulerHandle{}
	e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return handle, nil
	}
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "consume"}
	requireAccept(t, f, "injected", &key)
	requireRoute(t, f.Driver, "injected")
	requireAccept(t, f, "undelivered", &key)
	requireRoute(t, f.Driver, "undelivered")
	intents, err := f.Driver.(*schedulerDriver).Router.Intents(context.Background(), work)
	if err != nil || len(intents) != 2 {
		t.Fatalf("intents: %+v %v", intents, err)
	}
	for _, intent := range intents {
		if intent.EventID == "injected" {
			if err := s.DispatchControl(context.Background(), intent.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := extension.ValidateResult(extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff}, ConsumedInputs: []domain.ID{"injected", "injected"}}); !errors.Is(err, extension.ErrInvalid) {
		t.Fatalf("duplicate consumption proof accepted: %v", err)
	}
	handle.Result = extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "took it in"}, ConsumedInputs: []domain.ID{"injected", "undelivered", "never-accepted"}}
	if err := s.Observe(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	pending, err := f.Driver.(*schedulerDriver).Router.PendingInputs(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].EventID != "undelivered" {
		t.Fatalf("consumption proof: pending %+v, want only the undelivered input", pending)
	}
}

// TestProductionSchedulerInterruptNeedsStopProof runs twice: once on a store
// whose unexcluded-attempts index has not been built, where capacity reads
// every attempt, and once after a Poll has built it, where capacity reads
// only the live attempts and the index. A finished attempt still under an
// uncertain hold must keep its Work from starting either way.
func TestProductionSchedulerInterruptNeedsStopProof(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		t.Run(fmt.Sprintf("indexed=%v", indexed), func(t *testing.T) { interruptNeedsStopProof(t, indexed) })
	}
}

func interruptNeedsStopProof(t *testing.T, indexed bool) {
	o := routingOptions(routingHandlerFunc(routingDecision), "interrupt")
	o.Capabilities = domain.Capabilities{Interrupt: true}
	f, e := schedulerFixture(t, "reopen", o)
	work := seedSchedulerWork(t, f, "interrupt")
	s := f.Driver.(*schedulerDriver).Scheduler
	if indexed {
		timers, err := runtime.NewTimers(f.Store, f.Clock.Now, runtime.TimerOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.Poll(context.Background(), timers, 10); err != nil {
			t.Fatal(err)
		}
	}
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "interrupt"}
	requireAccept(t, f, "incoming", &key)
	requireRoute(t, f.Driver, "incoming")
	intents, err := f.Driver.(*schedulerDriver).Router.Intents(context.Background(), work)
	if err != nil || len(intents) != 1 {
		t.Fatalf("intent: %+v %v", intents, err)
	}
	e.OnInterrupt = func(ctx context.Context, id domain.ID) error {
		// Authority must be fenced before the outside-transaction callback runs.
		return f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
			x, err := tx.Execution(id)
			if err == nil && x.State != domain.ExecutionCancelled {
				return fmt.Errorf("Interrupt before fencing: %s", x.State)
			}
			return err
		})
	}
	if err = s.DispatchControl(context.Background(), intents[0].ID); err != nil {
		t.Fatal(err)
	}
	if err = s.Complete(context.Background(), a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}); !errors.Is(err, storage.ErrLeaseLost) {
		t.Fatalf("interrupted result retained authority: %v", err)
	}
	if _, err = s.Start(context.Background(), work); !errors.Is(err, runtime.ErrResourceHeld) {
		t.Fatalf("interrupt acknowledgement treated as stopped: %v", err)
	}
	if err = s.ConfirmStopped(context.Background(), a.Lease.ExecutionID, a.Lease.Epoch); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Start(context.Background(), work); err != nil {
		t.Fatal(err)
	}
	if runs, _, _, interrupts := e.Counts(); runs != 2 || interrupts != 1 {
		t.Fatalf("wrong control/replacement counts: run%d interrupt%d", runs, interrupts)
	}
}

func TestProductionSchedulerManualRetryCannotPredateFailure(t *testing.T) {
	f, _ := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "manual")
	s := f.Driver.(*schedulerDriver).Scheduler
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	event := routingEvent(f, "early-manual", nil)
	event.Type = "core.retry.requested"
	event.WorkID = work
	if err = f.Driver.Accept(event); err != nil {
		t.Fatal(err)
	}
	if err = f.Driver.(*schedulerDriver).Fail(a.Lease); err != nil {
		t.Fatal(err)
	}
	if err = s.ProcessRetry(context.Background(), event.ID); err != nil {
		t.Fatal(err)
	}
	state, err := s.RetryStatus(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Blocked || state.FailureCount != 1 {
		t.Fatalf("old accepted retry reset newerfailure: %+v", state)
	}
	if _, err = s.Start(context.Background(), work); err == nil {
		t.Fatal("old retry bypassed current backoff")
	}
}

// A result whose data nests too deep to be stored still ends the attempt,
// as a failure that says so, rather than leaving it running.
func TestProductionSchedulerResultTooDeepFails(t *testing.T) {
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "deep")
	s := newTestScheduler(t, f, schedulerDefaultOptions(f, executor))
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	n := storage.MaxPayloadDepth + 1
	deep := domain.Payload{Schema: "fixture.deep.v1", Data: []byte(strings.Repeat("[", n) + strings.Repeat("]", n))}
	if err = s.Complete(context.Background(), a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Data: deep}}); err != nil {
		t.Fatal(err)
	}
	if err = f.Store.Transact(context.Background(), storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
		x, err := tx.Execution(a.Lease.ExecutionID)
		if err != nil {
			return err
		}
		if x.Outcome == nil || x.Outcome.Kind != domain.OutcomeFailed || x.Outcome.Summary != runtime.UnstorableResultSummary {
			t.Errorf("outcome %+v", x.Outcome)
		}
		requireOrigin(t, tx, x.ID, runtime.OutcomeOrigin{HostSaid: true})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestProductionSchedulerTimeoutAndHandoff(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
		work := seedSchedulerWork(t, f, "timeout")
		options := schedulerDefaultOptions(f, executor)
		options.Timeout = 30 * time.Second
		s := newTestScheduler(t, f, options)
		a, err := s.Start(context.Background(), work)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Timeout(context.Background(), a.Lease); !errors.Is(err, storage.ErrInvalid) {
			t.Fatalf("timeout before persisted deadline: %v", err)
		}
		f.Clock.Advance(30 * time.Second)
		if err = s.Timeout(context.Background(), a.Lease); err != nil {
			t.Fatal(err)
		}
		if err = s.Complete(context.Background(), a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}); !errors.Is(err, storage.ErrLeaseLost) {
			t.Fatalf("timeout lateoutcome: %v", err)
		}
		state, err := s.InspectAttempt(context.Background(), a.Lease.ExecutionID)
		if err != nil {
			t.Fatal(err)
		}
		if state.Excluded {
			t.Fatal("timeout claimed physicalprocess stopped")
		}
		retry, err := s.RetryStatus(context.Background(), work)
		if err != nil {
			t.Fatal(err)
		}
		if !retry.Blocked || retry.FailureCount != 1 {
			t.Fatalf("timeout did not use boundedfailurepolicy: %+v", retry)
		}
	})
	t.Run("handoff", func(t *testing.T) {
		f, _ := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
		work := seedSchedulerWork(t, f, "handoff")
		s := f.Driver.(*schedulerDriver).Scheduler
		a, err := s.Start(context.Background(), work)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Handoff(context.Background(), a.Lease, domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "fixture transition"}); err != nil {
			t.Fatal(err)
		}
		if _, err = s.Start(context.Background(), work); err == nil {
			t.Fatal("handoff invented runnableinput")
		}
		routingRead(t, f, func(tx storage.Tx) error {
			w, err := tx.Work(work)
			if err != nil {
				return err
			}
			x, err := tx.Execution(a.Lease.ExecutionID)
			if err == nil && (w.State != domain.WorkReady || x.State != domain.ExecutionHandoff) {
				return fmt.Errorf("wrong handoff lifecycle: work%s attempt%s", w.State, x.State)
			}
			return err
		})
	})
}

func TestProductionSchedulerAmbiguousRunRestartUsesRecover(t *testing.T) {
	f, e := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "ambiguous")
	s := f.Driver.(*schedulerDriver).Scheduler
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{"started":true}`)}); err != nil {
			return nil, err
		}
		e.Mu.Lock()
		e.Handles = map[domain.ID]extension.RunHandle{r.Execution.ID: &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}}}
		e.Mu.Unlock()
		cancel()
		return nil, ctx.Err()
	}
	a, err := s.Start(ctx, work)
	if err == nil {
		t.Fatal("ambiguous cancelled Run reported success")
	}
	second := newTestScheduler(t, f, schedulerDefaultOptions(f, e))
	if _, err = second.Start(context.Background(), work); err == nil {
		t.Fatal("restart repeated Run after ambiguous launch")
	}
	f.Clock.Advance(time.Minute)
	recovered, err := second.Recover(context.Background(), a.Lease.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	if err = second.Observe(context.Background(), recovered); err != nil {
		t.Fatal(err)
	}
	runs, recovers, _, _ := e.Counts()
	if runs != 1 || recovers != 1 {
		t.Fatalf("ambiguous launch duplicated Run: run%d recover%d", runs, recovers)
	}
}

func TestProductionSchedulerControlLeaseRejectsLateAcknowledgement(t *testing.T) {
	o := routingOptions(routingHandlerFunc(routingDecision), "inject")
	o.Capabilities = domain.Capabilities{Inject: true}
	f, e := schedulerFixture(t, "reopen", o)
	work := seedSchedulerWork(t, f, "control-expiry")
	s := f.Driver.(*schedulerDriver).Scheduler
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "control-expiry"}
	requireAccept(t, f, "incoming", &key)
	requireRoute(t, f.Driver, "incoming")
	intents, err := f.Driver.(*schedulerDriver).Router.Intents(context.Background(), work)
	if err != nil || len(intents) != 1 {
		t.Fatalf("intent: %+v %v", intents, err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.OnInject = func(context.Context, domain.ID, domain.Event) error {
		once.Do(func() { close(entered); <-release })
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- s.DispatchControl(context.Background(), intents[0].ID) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Inject did not enter")
	}
	f.Clock.Advance(30 * time.Second)
	if err = s.Renew(context.Background(), a.Lease); err != nil {
		close(release)
		<-done
		t.Fatal(err)
	}
	f.Clock.Advance(30 * time.Second)
	close(release)
	if err = <-done; !errors.Is(err, runtime.ErrControlBusy) {
		t.Fatalf("expired controlclaim acknowledged: %v", err)
	}
	// The target attempt still has a live renewed lease. Retry uses the exact
	// same intent, event and execution rather than redirecting to another attempt.
	if err = s.DispatchControl(context.Background(), intents[0].ID); err != nil {
		t.Fatal(err)
	}
	e.Mu.Lock()
	targets := append([]domain.ID(nil), e.Injects...)
	e.Mu.Unlock()
	if !reflect.DeepEqual(targets, []domain.ID{a.Lease.ExecutionID, a.Lease.ExecutionID}) {
		t.Fatalf("ambiguous control changed target: %v", targets)
	}
	status, err := s.ControlStatus(context.Background(), intents[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Status != "accepted" || status.Attempts != 2 {
		t.Fatalf("control retry state: %+v", status)
	}
}

// TestProductionSchedulerAppliesWorkGrants: a Work created opting into
// binding grants runs on the binding's config with the grants' config
// applied, and its attempt records the grants it took; a name the binding
// does not offer is ignored, and the Work's grants never change after.
func TestProductionSchedulerAppliesWorkGrants(t *testing.T) {
	granting := routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		d, err := routingDecision(in)
		d.Grants = []string{"shell", "unoffered"}
		return d, err
	})
	f, _ := schedulerFixture(t, "reopen", routingOptions(granting, "queue"))
	routingRead(t, f, func(tx storage.Tx) error {
		s, err := tx.Scope("routing-scope")
		if err != nil {
			return err
		}
		s.Bindings[0].Config = domain.Payload{Schema: "fixture.config.v1", Data: []byte(`{"tools":[],"model":"opus"}`)}
		s.Bindings[0].Grants = []domain.BindingGrant{{Name: "shell", Config: []byte(`{"tools":["Bash"]}`)}, {Name: "web", Config: []byte(`{"tools":["WebFetch"]}`)}}
		return tx.PutScope(s, s.Revision)
	})
	work := seedSchedulerWork(t, f, "granted")
	s := f.Driver.(*schedulerDriver).Scheduler
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err = json.Unmarshal(a.Request.Context.Config.Data, &cfg); err != nil || !reflect.DeepEqual(cfg, map[string]any{"tools": []any{"Bash"}, "model": "opus"}) {
		t.Fatalf("ran on %s (%v)", a.Request.Context.Config.Data, err)
	}
	state, err := s.InspectAttempt(context.Background(), a.Lease.ExecutionID)
	if err != nil || !reflect.DeepEqual(state.Grants, []string{"shell"}) {
		t.Fatalf("attempt grants %v (%v)", state.Grants, err)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		w, err := tx.Work(work)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(w.Grants, []string{"shell", "unoffered"}) {
			t.Fatalf("work grants %v", w.Grants)
		}
		w.Grants = nil
		if err = tx.PutWork(w, w.Revision); !errors.Is(err, storage.ErrInvalid) {
			t.Fatalf("changed a Work's grants: %v", err)
		}
		return nil
	})
}

// TestProductionSchedulerRunEnvironment: the extensions' run environment
// layer reaches the executor in its ExecutionContext, asked for the
// attempt's Work and execution. When it can't be had the attempt fails
// before the executor is called.
func TestProductionSchedulerRunEnvironment(t *testing.T) {
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	var asked []runtime.AttemptState
	o := schedulerDefaultOptions(f, executor)
	o.Environment = func(_ context.Context, state runtime.AttemptState) (map[string]string, error) {
		asked = append(asked, state)
		if state.WorkID == "work/refused" {
			return nil, errors.New("no identity")
		}
		return map[string]string{"GIT_AUTHOR_NAME": "bot"}, nil
	}
	s := newTestScheduler(t, f, o)
	work := seedSchedulerWork(t, f, "env")
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	if a.Request.Context.Env["GIT_AUTHOR_NAME"] != "bot" || len(asked) != 1 || asked[0].WorkID != work || asked[0].ExecutionID != a.Lease.ExecutionID {
		t.Fatalf("env %v, asked %+v", a.Request.Context.Env, asked)
	}
	runs := len(executor.Runs)
	refused := seedSchedulerWork(t, f, "refused")
	if _, err := s.Start(context.Background(), refused); !errors.Is(err, runtime.ErrEnvironmentUnavailable) {
		t.Fatalf("an unavailable run environment: %v", err)
	}
	if len(executor.Runs) != runs {
		t.Fatal("the executor ran without its run environment")
	}
}

// Issue #351: a clock step back, a sleep past the lease and a newer holder.
// Each control proves the scenario is the one under test.

// TestProductionSchedulerRenewSurvivesClockStepBack: a wall clock stepped
// back 30 s under a running agent renews its lease instead of failing it,
// and the attempt stays running and unrecoverable by anyone else.
func TestProductionSchedulerRenewSurvivesClockStepBack(t *testing.T) {
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "stepback")
	s := f.Driver.(*schedulerDriver).Scheduler
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	f.Clock.Advance(20 * time.Second)
	if err = s.Renew(context.Background(), a.Lease); err != nil {
		t.Fatal(err)
	}
	held := f.Clock.Now().Add(conformance.RuntimeLease)
	f.Clock.Advance(-30 * time.Second)
	// Control: the renewal's own expiry really is earlier than the stored one.
	if !f.Clock.Now().Add(conformance.RuntimeLease).Before(held) {
		t.Fatal("control: the clock did not step back past the stored expiry")
	}
	if err = s.Renew(context.Background(), a.Lease); err != nil {
		t.Fatalf("renewal after a clock step back: %v", err)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		x, err := tx.Execution(a.Lease.ExecutionID)
		if err == nil && (x.State != domain.ExecutionRunning || x.Lease.Epoch != a.Lease.Epoch || x.Lease.ExpiresAt.Before(held)) {
			return fmt.Errorf("the step back cost the attempt its lease: %+v", x)
		}
		return err
	})
	second := newTestScheduler(t, f, schedulerDefaultOptions(f, executor))
	if _, err = second.Recover(context.Background(), a.Lease.ExecutionID); err == nil {
		t.Fatal("a renewed lease was recovered by another owner")
	}
	if err = s.Observe(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

// TestProductionSchedulerLapsedLeaseIsAdoptedNotStopped: a host that slept
// past its lease finds the renewal lost, but the attempt is still running,
// so it is left to recovery, which adopts the same process. Once it is
// cancelled it is no longer adoptable and its old holder stops it.
func TestProductionSchedulerLapsedLeaseIsAdoptedNotStopped(t *testing.T) {
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "sleep")
	s := f.Driver.(*schedulerDriver).Scheduler
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	f.Clock.Advance(2 * conformance.RuntimeLease)
	if err = s.Renew(context.Background(), a.Lease); !errors.Is(err, storage.ErrLeaseLost) {
		t.Fatalf("control: the lease did not lapse: %v", err)
	}
	if !s.Adoptable(context.Background(), a.Lease) {
		t.Fatal("a lapsed but running attempt would be stopped")
	}
	recovered, err := s.Recover(context.Background(), a.Lease.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Lease.ExecutionID != a.Lease.ExecutionID || recovered.Lease.Epoch <= a.Lease.Epoch {
		t.Fatalf("bad recovered authority: %+v", recovered.Lease)
	}
	if runs, recovers, _, _ := executor.Counts(); runs != 1 || recovers != 1 {
		t.Fatalf("recovery replaced the process: run%d recover%d", runs, recovers)
	}
	// The old holder, seeing a newer epoch, still leaves it to its adopter.
	if !s.Adoptable(context.Background(), a.Lease) {
		t.Fatal("the old holder would stop a process its adopter holds")
	}
	if err = s.Cancel(context.Background(), work); err != nil {
		t.Fatal(err)
	}
	if s.Adoptable(context.Background(), recovered.Lease) {
		t.Fatal("a cancelled attempt was left running")
	}
}

// TestProductionSchedulerEndedAttemptIsStopped: once the attempt has ended
// (here it timed out, leaving the Work free for a newer attempt), its old
// holder stops its process. The control: before the timeout it would not.
func TestProductionSchedulerEndedAttemptIsStopped(t *testing.T) {
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	work := seedSchedulerWork(t, f, "ended")
	options := schedulerDefaultOptions(f, executor)
	options.Timeout = 30 * time.Second
	s := newTestScheduler(t, f, options)
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Adoptable(context.Background(), a.Lease) {
		t.Fatal("control: a running attempt is not adoptable")
	}
	f.Clock.Advance(30 * time.Second)
	if err = s.Timeout(context.Background(), a.Lease); err != nil {
		t.Fatal(err)
	}
	if s.Adoptable(context.Background(), a.Lease) {
		t.Fatal("an attempt that timed out was left running")
	}
}

// TestProductionSchedulerClaimWithinACapacityPlan: a pass of starts reads
// capacity once (#1033). A start the plan leaves no room for is refused from
// the plan, even once storage has room again, and a start the plan allows is
// still refused by the claim's own check when storage is full.
func TestProductionSchedulerClaimWithinACapacityPlan(t *testing.T) {
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	o := schedulerDefaultOptions(f, executor)
	o.GlobalLimit = 1
	s := newTestScheduler(t, f, o)
	ctx := context.Background()
	a, b, c := seedSchedulerWork(t, f, "a"), seedSchedulerWork(t, f, "b"), seedSchedulerWork(t, f, "c")
	plan, err := s.PlanCapacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stale, err := s.PlanCapacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.ClaimWithin(ctx, a, plan)
	if err != nil {
		t.Fatal(err)
	}
	var capacity *runtime.CapacityError
	if _, err = s.ClaimWithin(ctx, b, stale); !errors.As(err, &capacity) {
		t.Fatalf("a start a stale plan allowed, with storage full: %v, want the claim's own capacity refusal", err)
	}
	if err = s.Cancel(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err = s.ConfirmStopped(ctx, first.Lease.ExecutionID, first.Lease.Epoch); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ClaimWithin(ctx, b, plan); !errors.As(err, &capacity) {
		t.Fatalf("a start the plan has no room for: %v, want a capacity refusal from the plan", err)
	}
	if _, err = s.Claim(ctx, c); err != nil {
		t.Fatalf("control: storage has room once the first attempt stopped: %v", err)
	}
}
