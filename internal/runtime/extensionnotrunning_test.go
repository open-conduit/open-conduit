package runtime_test

import (
	"context"
	"errors"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

const waitingForGit = "waiting for the git extension (its workspace), which isn't running"

// TestProductionSchedulerExtensionNotRunning: a start whose launch needs an
// extension that isn't running is refused with what it waits for, before
// anything is claimed: no attempt, no run, no retry or budget spent, and no
// person asked by a start gate. The Work stays ready and starts once the
// extension runs. Work that needs nothing missing (the control) starts.
func TestProductionSchedulerExtensionNotRunning(t *testing.T) {
	asked := 0
	down := true
	var needs domain.ID
	ctx, s, _, work, runs, read := startGateHarness(t, "needs", func(context.Context, extension.StartCall) (*extension.StartHold, error) {
		asked++
		return nil, nil
	}, func(o *runtime.SchedulerOptions) {
		// One attempt is all the budget has, so a refusal that charged it
		// would hold the start that follows.
		o.Budgets = []runtime.Budget{{Unit: "attempts", Per: runtime.BudgetPerWork, Max: 1}}
		o.NotRunning = func(_ context.Context, state runtime.AttemptState) string {
			if down && state.WorkID == needs {
				return waitingForGit
			}
			return ""
		}
	})
	needs = work
	other := seedSchedulerWork(t, lastFixture, "other")

	for range 3 {
		if _, err := s.Start(ctx, work); !errors.Is(err, runtime.ErrExtensionNotRunning) || runtime.WaitingFor(err) != waitingForGit {
			t.Fatalf("start without its extension: %v, want refused with what it waits for", err)
		}
	}
	if *runs != 0 || asked != 0 {
		t.Fatalf("%d runs, gate asked %d times, want neither", *runs, asked)
	}
	read(func(tx storage.Tx) error {
		w, err := tx.Work(work)
		if err != nil {
			return err
		}
		xs, err := tx.ListExecutions(work)
		if err != nil || w.State != domain.WorkReady || len(xs) != 0 {
			t.Fatalf("work %s with %d attempts (%v), want ready with none", w.State, len(xs), err)
		}
		return nil
	})
	if _, err := s.Start(ctx, other); err != nil || *runs != 1 {
		t.Fatalf("control: %v after %d runs, want it started", err, *runs)
	}
	down = false
	if _, err := s.Start(ctx, work); err != nil || *runs != 2 {
		t.Fatalf("with the extension running: %v after %d runs", err, *runs)
	}
}

// TestProductionSchedulerRelaunchWaitsForItsExtension: an attempt claimed by a
// host that stopped before launching it is left as it is, neither failed nor
// claimed again, while the next host isn't running an extension it needs, and
// is launched once it is. The pass says what it waits for. One already running
// (the control) is adopted whatever isn't: its process has what it needs.
func TestProductionSchedulerRelaunchWaitsForItsExtension(t *testing.T) {
	ctx := context.Background()
	for _, launched := range []bool{false, true} {
		r := newLaunchRig(t)
		r.contained = false
		work := seedSchedulerWork(t, r.f, "restart")
		first := r.scheduler(t, "host-a")
		a, err := first.Claim(ctx, work)
		if err != nil {
			t.Fatal(err)
		}
		if launched {
			if _, err = first.Launch(ctx, a); err != nil {
				t.Fatal(err)
			}
		}
		r.f.Clock.Advance(2 * r.o.LeaseDuration)
		down := true
		r.o.NotRunning = func(context.Context, runtime.AttemptState) string {
			if down {
				return waitingForGit
			}
			return ""
		}
		second := r.scheduler(t, "host-b")
		timers, err := runtime.NewTimers(r.f.Store, r.f.Clock.Now, runtime.TimerOptions{})
		if err != nil {
			t.Fatal(err)
		}
		poll, err := second.PollClaims(ctx, timers, 10)
		if err != nil {
			t.Fatal(err)
		}
		if launched {
			if len(poll.Recovered) != 1 || poll.Recovered[0].Relaunch() {
				t.Fatalf("control: recovered %+v with %+v, want the run adopted", poll.Recovered, poll.Diagnostics)
			}
			continue
		}
		want := runtime.PollDiagnostic{ID: a.Lease.ExecutionID, Code: runtime.DiagnosticExtensionNotRunning, Detail: waitingForGit}
		if len(poll.Recovered) != 0 || len(poll.Diagnostics) != 1 || poll.Diagnostics[0] != want {
			t.Fatalf("recovered %+v with %+v, want none with %+v", poll.Recovered, poll.Diagnostics, want)
		}
		state, err := second.InspectAttempt(ctx, a.Lease.ExecutionID)
		if err != nil || state.Result != nil || state.Epoch != a.Lease.Epoch {
			t.Fatalf("waiting attempt %+v at epoch %d (%v), want it untouched", state.Result, state.Epoch, err)
		}
		down = false
		if poll, err = second.PollClaims(ctx, timers, 10); err != nil || len(poll.Recovered) != 1 || !poll.Recovered[0].Relaunch() {
			t.Fatalf("with the extension running: %+v (%v), want it relaunched", poll, err)
		}
		if _, err = second.Launch(ctx, poll.Recovered[0]); err != nil {
			t.Fatal(err)
		}
		if runs, recoveries, _, _ := r.executor.Counts(); runs != 1 || recoveries != 0 {
			t.Fatalf("%d runs and %d recoveries, want the one attempt run once", runs, recoveries)
		}
	}
}
