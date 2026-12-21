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

// Work whose attempt failed permanently starts again, on a fresh budget, for
// input whose route renews it (a person's message), and not for other input,
// for input accepted before the failure, or while an operator holds it. An
// operator's cancellation of the attempt isn't a spent budget, so it stands.
func TestSchedulerRenewingInputRestartsSpentWork(t *testing.T) {
	ctx := context.Background()
	f, _ := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if in.Event.Event.Source == runtime.ManualSource {
			return extension.Skip("not this route's"), nil
		}
		d, err := routingDecision(in)
		d.Renew = strings.HasPrefix(string(in.Event.Event.ID), "person/")
		return d, err
	}), "queue"))
	driver := f.Driver.(*schedulerDriver)
	s := driver.Scheduler
	control, err := runtime.NewControl(f.Store, f.Clock.Now, driver.Router, s, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	start := func(work domain.ID) runtime.Attempt {
		t.Helper()
		a, err := s.Start(ctx, work)
		if err != nil {
			t.Fatalf("%s did not start: %v", work, err)
		}
		return a
	}
	refused := func(work domain.ID, why string) {
		t.Helper()
		if _, err := s.Start(ctx, work); !errors.Is(err, runtime.ErrNotEligible) {
			t.Fatalf("%s: %v", why, err)
		}
	}
	fail := func(a runtime.Attempt) {
		t.Helper()
		if err := s.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed, Summary: "the model key was refused"}, Permanent: true}); err != nil {
			t.Fatal(err)
		}
	}
	send := func(id, thread string) runtime.RouteRecord {
		t.Helper()
		requireAccept(t, f, id, &domain.CorrelationKey{Source: "fixture/account", ExternalID: thread})
		requireRoute(t, f.Driver, domain.ID(id))
		rec, err := driver.Router.Decision(ctx, domain.ID(id))
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}

	revision := func(work domain.ID) (rev domain.Revision) {
		routingRead(t, f, func(tx storage.Tx) error {
			w, err := tx.Work(work)
			rev = w.Revision
			return err
		})
		return
	}

	work := seedSchedulerWork(t, f, "thread")
	a := start(work)
	// Written while the attempt was running: it is no answer to the failure.
	send("person/early", "thread")
	fail(a)
	refused(work, "input from before the failure renewed it")
	if rec := send("news/1", "thread"); rec.Reason != "matched" {
		t.Fatalf("automated news: %+v", rec)
	}
	refused(work, "automated news renewed it")
	hypothetical := routingEvent(f, "person/trace", &domain.CorrelationKey{Source: "fixture/account", ExternalID: "thread"})
	if trace, err := driver.Router.Trace(ctx, "routing-scope", hypothetical, nil); err != nil || !strings.Contains(trace.Effect.Detail, "fresh retry budget") {
		t.Fatalf("the trace does not say the message renews the budget: %+v %v", trace.Effect, err)
	}
	if rec := send("person/1", "thread"); rec.Reason != runtime.ReasonRetryRenewed || rec.Policy != "queue" {
		t.Fatalf("a person's message: %+v", rec)
	}
	if st, err := s.RetryStatus(ctx, work); err != nil || st.Exhausted || st.Blocked || st.BlockedReason != "" || st.FailureCount != 0 || st.RetryEventID != "person/1" {
		t.Fatalf("the budget is not fresh: %+v %v", st, err)
	}
	fail(start(work))

	// A hold keeps the Work back whatever renewed it, until it is released.
	if _, err := control.HoldWork(ctx, work, revision(work), "wait", "hold"); err != nil {
		t.Fatal(err)
	}
	send("person/2", "thread")
	refused(work, "a person's message lifted an operator's hold")
	if _, err := control.ReleaseWork(ctx, work, revision(work), "go", "release"); err != nil {
		t.Fatal(err)
	}
	a = start(work)

	// Cancelling the attempt blocks the Work until an operator retries it.
	var attempt domain.Execution
	routingRead(t, f, func(tx storage.Tx) (err error) {
		attempt, err = tx.Execution(a.Lease.ExecutionID)
		return err
	})
	if _, _, err := control.CancelExecution(ctx, attempt.ID, attempt.Revision, "stop", "cancel"); err != nil {
		t.Fatal(err)
	}
	if rec := send("person/3", "thread"); rec.Reason != "matched" {
		t.Fatalf("a message after an operator's cancellation: %+v", rec)
	}
	refused(work, "a person's message overrode an operator's cancellation")

	// An operator's message addressed to the Work renews it as well.
	other := seedSchedulerWork(t, f, "addressed")
	fail(start(other))
	reply, _, err := control.SubmitEvent(ctx, runtime.ManualEvent{ScopeID: "routing-scope", WorkID: other, Type: "operator.reply", DeliveryID: "reply"})
	if err != nil {
		t.Fatal(err)
	}
	if rec, err := driver.Router.Decision(ctx, reply.Event.ID); err != nil || rec.Reason != runtime.ReasonRetryRenewed {
		t.Fatalf("an operator's message: %+v %v", rec, err)
	}
	start(other)
}
