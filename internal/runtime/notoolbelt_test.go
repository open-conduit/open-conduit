package runtime_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

const noToolbeltHere = "there is no os binary in /opt/oc"

// TestProductionSchedulerNoToolbelt: a start the host has no toolbelt for is
// refused with the host's reason before anything is claimed: no attempt, no
// run, no retry spent, and no person asked by a start gate to let it in. The
// Work stays ready, and starts once a host has a toolbelt. A binding the host
// finds nothing missing for (the control) starts on the first.
func TestProductionSchedulerNoToolbelt(t *testing.T) {
	asked := 0
	missing := true
	var needs domain.ID
	ctx, s, _, work, runs, read := startGateHarness(t, "needs", func(context.Context, extension.StartCall) (*extension.StartHold, error) {
		asked++
		return nil, nil
	}, func(o *runtime.SchedulerOptions) {
		o.NoToolbelt = func(state runtime.AttemptState) string {
			if missing && state.WorkID == needs {
				return noToolbeltHere
			}
			return ""
		}
	})
	needs = work
	other := seedSchedulerWork(t, lastFixture, "other")

	for range 3 {
		if _, err := s.Start(ctx, work); !errors.Is(err, runtime.ErrNoToolbelt) || !strings.Contains(err.Error(), noToolbeltHere) {
			t.Fatalf("start without a toolbelt: %v, want refused with the host's reason", err)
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
	missing = false
	if _, err := s.Start(ctx, work); err != nil || *runs != 2 || asked != 2 {
		t.Fatalf("with a toolbelt: %v, %d runs, gate asked %d times", err, *runs, asked)
	}
}

// TestProductionSchedulerNoToolbeltAfterARestart: on a host that has lost its
// toolbelt, a launch the last host claimed but never made is not made either:
// the attempt fails saying why, with nothing run. One already running (the
// control) is adopted, since its process has what it was started with.
func TestProductionSchedulerNoToolbeltAfterARestart(t *testing.T) {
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
		r.o.NoToolbelt = func(runtime.AttemptState) string { return noToolbeltHere }
		second := r.scheduler(t, "host-b")
		claimed, err := second.ClaimRecovery(ctx, a.Lease.ExecutionID)
		if err != nil || claimed.Relaunch() == launched {
			t.Fatalf("launched %v: recovery relaunches %v (%v)", launched, claimed.Relaunch(), err)
		}
		_, err = second.Launch(ctx, claimed)
		runs, recoveries, _, _ := r.executor.Counts()
		if launched {
			if err != nil || runs != 1 || recoveries != 1 {
				t.Fatalf("control: %v with %d runs and %d recoveries, want the run adopted", err, runs, recoveries)
			}
			continue
		}
		if !errors.Is(err, runtime.ErrNoToolbelt) || runs != 0 || recoveries != 0 {
			t.Fatalf("relaunch without a toolbelt: %v with %d runs and %d recoveries", err, runs, recoveries)
		}
		state, err := second.InspectAttempt(ctx, a.Lease.ExecutionID)
		if err != nil || state.Result == nil || !state.Excluded || !strings.Contains(state.Result.Outcome.Summary, noToolbeltHere) {
			t.Fatalf("refused attempt %+v (%v), want it failed with the reason and nothing left to stop", state.Result, err)
		}
	}
}

// TestProductionSchedulerNoToolbeltForAResume: Work woken on a host with no
// toolbelt keeps its parked attempt, whose own pinned binding is what is asked
// about, and is resumed once there is one.
func TestProductionSchedulerNoToolbeltForAResume(t *testing.T) {
	ctx := context.Background()
	f := waitFixture(t, "direct", waitOptions(true))
	d := f.Driver.(*waitDriver)
	o := d.Options
	missing := false
	var asked []domain.ID
	o.NoToolbelt = func(state runtime.AttemptState) string {
		if !missing {
			return ""
		}
		asked = append(asked, state.ExecutionID)
		return noToolbeltHere
	}
	s, err := runtime.NewScheduler(f.Store, f.Clock.Now, d.Router, o)
	if err != nil {
		t.Fatal(err)
	}
	work := seedSchedulerWork(t, f, "resume")
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "resume"}
	a, err := s.Start(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	registerWait(t, f, a.Lease, "resume-wait", key, true, 1)
	requireAccept(t, f, "resume-wake", &key)
	requireRoute(t, d, "resume-wake")
	if err = d.Wake("resume-wait"); err != nil {
		t.Fatal(err)
	}
	missing = true
	if _, err = s.Start(ctx, work); !errors.Is(err, runtime.ErrNoToolbelt) || len(asked) != 1 || asked[0] != a.Lease.ExecutionID {
		t.Fatalf("resume without a toolbelt: %v, asked about %v", err, asked)
	}
	missing = false
	resumed, err := s.Start(ctx, work)
	if err != nil || resumed.Lease.ExecutionID != a.Lease.ExecutionID {
		t.Fatalf("with a toolbelt: %s (%v), want %s resumed", resumed.Lease.ExecutionID, err, a.Lease.ExecutionID)
	}
}
