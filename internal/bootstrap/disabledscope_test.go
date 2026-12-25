package bootstrap

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

// enableScope records the fixture's scope as a generation that enables it, or
// disables it, does.
func enableScope(t *testing.T, f conformance.RuntimeFixture, on bool) {
	t.Helper()
	if err := f.Store.Transact(context.Background(), storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
		return runtime.SyncScopeStatesInTx(tx, map[domain.ID]bool{"routing-scope": on})
	}); err != nil {
		t.Fatal(err)
	}
}

// disabledScopes is doctor's disabled_scopes check.
func disabledScopes(t *testing.T, f conformance.RuntimeFixture) runtime.Check {
	t.Helper()
	for _, c := range runtime.Diagnose(context.Background(), f.Store, f.Clock.Now(), runtime.DoctorOptions{}) {
		if c.Name == "disabled_scopes" {
			return c
		}
	}
	t.Fatal("doctor makes no disabled_scopes check")
	return runtime.Check{}
}

// TestDisabledScopeKeepsItsRetries: a retry that comes due while the scope is
// disabled starts nothing and spends nothing, and the Work and doctor say why.
// Enabled again, the scope's Work starts in its usual order, on the retries it
// had.
func TestDisabledScopeKeepsItsRetries(t *testing.T) {
	const said = "its scope is disabled, so it waits until the scope is enabled"
	x := newFinishFixture(t, false)
	ctx := x.d.ctx
	failing := arrive(t, x.f, "failing")
	x.fails[failing] = true
	x.wantPass(failing)
	queued := arrive(t, x.f, "queued")
	retry := func() (state runtime.RetryState, attempts, inputs int) {
		t.Helper()
		runtimetest.Read(t, x.f, func(tx storage.Tx) error {
			var err error
			if state, _, err = runtime.RetryStateInTx(tx, failing); err != nil {
				return err
			}
			xs, err := tx.ListExecutions(failing)
			if err != nil {
				return err
			}
			in, err := runtime.PendingInputsInTx(tx, failing)
			attempts, inputs = len(xs), len(in)
			return err
		})
		return state, attempts, inputs
	}
	says := func(when string) {
		t.Helper()
		for _, id := range []domain.ID{failing, queued} {
			if notes := x.d.annotate(ctx, x.work(id)); len(notes) != 1 || notes[0].Name != "waiting" || notes[0].Value != said {
				t.Fatalf("%s: %s says %+v", when, id, notes)
			}
		}
		c := disabledScopes(t, x.f)
		if c.Status != runtime.CheckInfo || !strings.HasPrefix(c.Detail, "2 Work ") || !slices.Equal(c.Items, []string{string(failing) + " in routing-scope: " + said, string(queued) + " in routing-scope: " + said}) {
			t.Fatalf("%s: doctor says %+v", when, c)
		}
	}
	if notes := x.d.annotate(ctx, x.work(failing)); len(notes) != 0 {
		t.Fatalf("control: in an active scope it says %+v", notes)
	}
	if c := disabledScopes(t, x.f); c.Status != runtime.CheckOK || len(c.Items) != 0 {
		t.Fatalf("control: with the scope active doctor says %+v", c)
	}

	enableScope(t, x.f, false)
	says("in back-off")
	x.f.Clock.Advance(time.Hour)
	x.d.pollPass(ctx, x.d.current.Load())
	// What the failed attempt left, and the retry.
	if _, _, inputs := retry(); inputs != 2 {
		t.Fatal("control: the retry never came due")
	}
	for range 3 {
		x.wantPass()
	}
	if state, attempts, _ := retry(); attempts != 1 || state.FailureCount != 1 || state.Exhausted || state.Blocked {
		t.Fatalf("a retry due in a disabled scope left %d attempts and %+v", attempts, state)
	}
	says("with the retry due")
	if active, waiting := x.d.activeDiagnostics(), x.d.heldBack(); len(active) != 0 || len(waiting) != 0 {
		t.Fatalf("reported as a fault %+v, or as waiting for a slot %v", active, waiting)
	}

	enableScope(t, x.f, true)
	x.fails[failing] = false
	if notes := x.d.annotate(ctx, x.work(failing)); len(notes) == 1 && notes[0].Value == said {
		t.Fatalf("once enabled it still says %+v", notes)
	}
	if state, _, _ := retry(); state.FailureCount != 1 {
		t.Fatalf("enabling the scope changed its retries: %+v", state)
	}
	// What it failed on has waited longest, so its retry goes first.
	x.wantPass(failing)
	if _, attempts, _ := retry(); attempts != 2 {
		t.Fatalf("%d attempts, want 2", attempts)
	}
	x.wantPass(queued)
}

// TestDisabledScopeKeepsAWake: a Wait that ends while its scope is disabled
// leaves the Work ready with the wake, resuming nothing and keeping no daemon
// up. The parked attempt resumes once the scope is enabled.
func TestDisabledScopeKeepsAWake(t *testing.T) {
	ctx := context.Background()
	f := quietFixture(t)
	parkWork(t, f, time.Hour)
	driver := f.Driver.(*runtimetest.WaitDriver)
	d := quietDaemon(f)
	unread := func() bool {
		t.Helper()
		q, err := d.quiescence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(q.Reasons, func(r runtime.QuiescenceReason) bool { return r.Code == runtime.QuiescentUnreadInput })
	}
	parked := func() (w domain.Work, x domain.Execution) {
		t.Helper()
		runtimetest.Read(t, f, func(tx storage.Tx) (err error) {
			if w, err = tx.Work(quietWork); err != nil {
				return err
			}
			x, err = tx.Execution(quietWork + "/attempt/1")
			return err
		})
		return w, x
	}

	enableScope(t, f, false)
	f.Clock.Advance(time.Hour)
	for range 2 {
		if _, err := driver.Scheduler.PollClaims(ctx, driver.Timers, passLimit); err != nil {
			t.Fatal(err)
		}
	}
	if w, _ := parked(); w.State != domain.WorkReady {
		t.Fatalf("control: the wake left the Work %s", w.State)
	}
	if _, err := driver.Scheduler.Start(ctx, quietWork); !errors.Is(err, runtime.ErrScopeInactive) {
		t.Fatalf("resuming in a disabled scope: %v", err)
	}
	if _, x := parked(); x.State != domain.ExecutionParked || len(driver.ExecutorWithResume.Resumes) != 0 {
		t.Fatalf("the parked attempt is %s, resumed %d times", x.State, len(driver.ExecutorWithResume.Resumes))
	}
	if unread() {
		t.Fatal("a wake nothing will act on keeps the daemon from being quiescent")
	}
	if c := disabledScopes(t, f); len(c.Items) != 1 {
		t.Fatalf("doctor says %+v", c)
	}

	enableScope(t, f, true)
	if !unread() {
		t.Fatal("control: the wake was lost")
	}
	if _, err := driver.Scheduler.Start(ctx, quietWork); err != nil {
		t.Fatalf("resuming once enabled: %v", err)
	}
	if got := driver.ExecutorWithResume.Resumes; len(got) != 1 {
		t.Fatalf("resumed %v, want the parked attempt once", got)
	}
}
