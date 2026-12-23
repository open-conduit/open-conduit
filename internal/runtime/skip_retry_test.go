package runtime_test

import (
	"context"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// A failure whose retry is armed is blocked until the retry is due. An
// operator who skips the due Event leaves it blocked with no time to be tried
// at, so nothing reads the Work as about to run again by itself.
func TestSkippingADueRetryLeavesNoRetryTime(t *testing.T) {
	ctx := context.Background()
	f, _ := schedulerFixture(t, "skip-retry", routingOptions(routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		return routingDecision(in)
	}), "queue"))
	driver := f.Driver.(*schedulerDriver)
	s := driver.Scheduler
	control, err := runtime.NewControl(f.Store, f.Clock.Now, driver.Router, s, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	timers, err := runtime.NewTimers(f.Store, f.Clock.Now, runtime.TimerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	work := seedSchedulerWork(t, f, "thread")
	a, err := s.Start(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed, Summary: "timed out"}}); err != nil {
		t.Fatal(err)
	}
	armed, err := s.RetryStatus(ctx, work)
	if err != nil || !armed.Blocked || armed.Exhausted || armed.EligibleAt.IsZero() {
		t.Fatalf("no retry armed: %+v %v", armed, err)
	}
	f.Clock.Advance(armed.EligibleAt.Sub(f.Clock.Now()) + time.Second)
	if _, err = timers.Due(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if _, err = control.SkipEvent(ctx, armed.RetryEventID, "not now", "skip"); err != nil {
		t.Fatal(err)
	}
	if st, err := s.RetryStatus(ctx, work); err != nil || !st.Blocked || !st.EligibleAt.IsZero() {
		t.Fatalf("after the skip: %+v %v", st, err)
	}

	// The operator can still run it again.
	var revision domain.Revision
	routingRead(t, f, func(tx storage.Tx) error {
		w, err := tx.Work(work)
		revision = w.Revision
		return err
	})
	if _, err = control.RetryWork(ctx, work, revision, "", "again"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Start(ctx, work); err != nil {
		t.Fatalf("did not start after the operator's retry: %v", err)
	}
}
