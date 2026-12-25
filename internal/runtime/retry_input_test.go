package runtime_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// retryRig is a scheduler with one Work, started by the Event first, whose
// launches fail on a secret while locked, and whose runs end as result says.
type retryRig struct {
	t       *testing.T
	f       conformance.RuntimeFixture
	s       *runtime.Scheduler
	control *runtime.Control
	timers  *runtime.Timers
	options runtime.SchedulerOptions
	work    domain.ID
	first   domain.ID
	locked  bool
	result  func(extension.RunRequest) extension.Result
	// runs are the requests the executor was given.
	runs []extension.RunRequest
}

func newRetryRig(t *testing.T, change func(*runtime.SchedulerOptions)) *retryRig {
	t.Helper()
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	r := &retryRig{t: t, f: f, work: seedSchedulerWork(t, f, "retried"), first: "trigger/retried"}
	r.result = func(extension.RunRequest) extension.Result {
		return extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}
	}
	executor.OnRun = func(_ context.Context, req extension.RunRequest) (extension.RunHandle, error) {
		if err := req.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		r.runs = append(r.runs, req)
		return &schedulerHandle{Result: r.result(req)}, nil
	}
	r.options = schedulerDefaultOptions(f, executor)
	r.options.Secrets = func(context.Context, runtime.AttemptState) (map[string]string, error) {
		if r.locked {
			return nil, errors.New("the secret store is locked")
		}
		return nil, nil
	}
	if change != nil {
		change(&r.options)
	}
	r.restart()
	return r
}

// restart is a new daemon's scheduler on the same state.
func (r *retryRig) restart() {
	r.t.Helper()
	r.s = newTestScheduler(r.t, r.f, r.options)
	var err error
	if r.control, err = runtime.NewControl(r.f.Store, r.f.Clock.Now, r.f.Driver.(*schedulerDriver).Router, r.s, runtime.CausalLimits{}); err != nil {
		r.t.Fatal(err)
	}
	r.timers = newTimerDriver(r.t, r.f.Store, r.f.Clock.Now, runtime.CausalLimits{})
}

func (r *retryRig) message(id string) {
	r.t.Helper()
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "retried"}
	requireAccept(r.t, r.f, id, &key)
	requireRoute(r.t, r.f.Driver, domain.ID(id))
}

// run starts the Work's next attempt and applies its result.
func (r *retryRig) run() {
	r.t.Helper()
	a, err := r.s.Start(context.Background(), r.work)
	if r.locked {
		if !errors.Is(err, runtime.ErrSecretUnavailable) {
			r.t.Fatalf("a launch without its secret: %v", err)
		}
		return
	}
	if err != nil {
		r.t.Fatal(err)
	}
	if err = r.s.Observe(context.Background(), a); err != nil {
		r.t.Fatal(err)
	}
}

// due passes the longest backoff and lets the host's pass deliver the retry.
func (r *retryRig) due() {
	r.t.Helper()
	r.f.Clock.Advance(10 * time.Minute)
	poll, err := r.s.Poll(context.Background(), r.timers, 20)
	if err != nil || len(poll.Diagnostics) > 0 {
		r.t.Fatalf("poll: %+v %v", poll.Diagnostics, err)
	}
}

// again is an operator asking for another run.
func (r *retryRig) again() {
	r.t.Helper()
	var w domain.Work
	routingRead(r.t, r.f, func(tx storage.Tx) (err error) { w, err = tx.Work(r.work); return err })
	if _, err := r.control.RetryWork(context.Background(), r.work, w.Revision, "fixed", "again"); err != nil {
		r.t.Fatal(err)
	}
}

func (r *retryRig) waiting(want ...domain.ID) {
	r.t.Helper()
	var got []domain.ID
	routingRead(r.t, r.f, func(tx storage.Tx) error {
		got = nil
		in, err := runtime.PendingInputsInTx(tx, r.work)
		for _, i := range in {
			got = append(got, i.EventID)
		}
		return err
	})
	if !slices.Equal(got, want) {
		r.t.Fatalf("waiting input %v, want %v", got, want)
	}
}

func (r *retryRig) state() runtime.RetryState {
	r.t.Helper()
	state, err := r.s.RetryStatus(context.Background(), r.work)
	if err != nil {
		r.t.Fatal(err)
	}
	return state
}

// given checks what the executor's latest run was given. The retry that
// started it, if one did, is "retry" in want.
func (r *retryRig) given(runs int, trigger domain.ID, want ...string) {
	r.t.Helper()
	if len(r.runs) != runs {
		r.t.Fatalf("the executor ran %d times, want %d", len(r.runs), runs)
	}
	last := r.runs[runs-1]
	var got []string
	for _, in := range last.Inputs {
		id := string(in.ID)
		if in.Type == "core.retry.due" || in.Type == "core.manual.retry" {
			id = "retry"
		}
		got = append(got, id)
	}
	if !slices.Equal(got, want) || last.Trigger.ID != trigger {
		r.t.Fatalf("attempt %d was given %v for %s, want %v for %s", last.Execution.Attempt, got, last.Trigger.ID, want, trigger)
	}
}

func failing(consumed ...domain.ID) func(extension.RunRequest) extension.Result {
	return func(extension.RunRequest) extension.Result {
		return extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed, Summary: "broken"}, ConsumedInputs: consumed}
	}
}

// TestRetryIsGivenWhatTheFailedLaunchNeverRead (#1409): a launch that fails
// on a secret leaves its input waiting, in its place. It starts nothing
// before the retry is due, which is given it with what came since, by
// whichever daemon runs then.
func TestRetryIsGivenWhatTheFailedLaunchNeverRead(t *testing.T) {
	ctx := context.Background()
	r := newRetryRig(t, nil)
	r.message("second")
	r.locked = true
	r.run()
	r.waiting(r.first, "second")

	// Nothing starts it early: neither a claim, nor the host's pass, nor a
	// host that stops while nothing needs it.
	if _, err := r.s.Start(ctx, r.work); !errors.Is(err, runtime.ErrNotEligible) {
		t.Fatalf("start during the backoff: %v, want not eligible", err)
	}
	due := r.state().EligibleAt
	routingRead(t, r.f, func(tx storage.Tx) error {
		works, err := tx.LiveWorks()
		if err != nil {
			return err
		}
		order, err := r.s.StartOrderInTx(tx, works)
		if err != nil {
			return err
		}
		if len(order.Ready) != 0 || !slices.Equal(order.Failed, []domain.ID{r.work}) {
			t.Fatalf("start order during the backoff: ready %v, failed %v", order.Ready, order.Failed)
		}
		reasons, next, err := runtime.QuiescenceInTx(tx)
		if err != nil {
			return err
		}
		if len(reasons) != 0 || !next.Equal(due) {
			t.Fatalf("a daemon waiting for a retry is kept by %+v until %s", reasons, next)
		}
		return nil
	})

	r.message("later")
	r.waiting(r.first, "second", "later")
	r.restart()
	r.locked = false
	r.due()
	r.run()
	r.given(1, r.first, string(r.first), "second", "later", "retry")
	// The attempt's own trigger is still what started it.
	if x := r.runs[0].Execution; x.Attempt != 2 || x.TriggerID == r.first {
		t.Fatalf("attempt %d triggered by %s, want the retry", x.Attempt, x.TriggerID)
	}
	r.waiting()
}

// TestInputTheExecutorTookInIsNotGivenAgain is the negative control: an
// executor that names what the turn was given has it for the next one, and
// only what it leaves out comes back.
func TestInputTheExecutorTookInIsNotGivenAgain(t *testing.T) {
	r := newRetryRig(t, nil)
	r.message("second")
	r.result = failing(r.first, "second")
	r.run()
	r.waiting()
	r.due()
	r.result = failing()
	r.run()
	retry := r.runs[1].Trigger.ID
	r.given(2, retry, "retry")
	r.waiting()
	if n := r.state().FailureCount; n != 2 {
		t.Fatalf("%d failures counted, want 2", n)
	}

	r = newRetryRig(t, nil)
	r.message("second")
	r.result = failing(r.first)
	r.run()
	r.waiting("second")
	r.due()
	r.run()
	r.given(2, r.runs[1].Execution.TriggerID, "second", "retry")
}

// TestReturnedInputSpendsNoMoreRetries: input put back each time neither
// adds an attempt to the budget nor piles up the retries that failed, and
// still waits for the person who starts the Work again.
func TestReturnedInputSpendsNoMoreRetries(t *testing.T) {
	r := newRetryRig(t, nil)
	r.result = failing()
	for n := 1; n <= 3; n++ {
		r.run()
		r.waiting(r.first)
		want := []string{string(r.first)}
		if n > 1 {
			want = append(want, "retry")
		}
		r.given(n, r.first, want...)
		if s := r.state(); s.FailureCount != n || s.Exhausted != (n == 3) {
			t.Fatalf("after failure %d: %+v", n, s)
		}
		r.due()
	}
	if _, err := r.s.Start(context.Background(), r.work); !errors.Is(err, runtime.ErrNotEligible) {
		t.Fatalf("a fourth attempt: %v, want not eligible", err)
	}
	r.result = func(extension.RunRequest) extension.Result {
		return extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}
	}
	r.again()
	r.run()
	r.given(4, r.first, string(r.first), "retry")
	r.waiting()
}

// TestStandingWorkKeepsAFailedAttemptsInputForAnOperatorsRetry: standing Work
// arms no retry, and queued input would be one. Its next input starts an
// attempt for itself alone; only the retry an operator asks for repeats the
// failed one.
func TestStandingWorkKeepsAFailedAttemptsInputForAnOperatorsRetry(t *testing.T) {
	r := newRetryRig(t, func(o *runtime.SchedulerOptions) {
		o.WorkKinds = map[string]runtime.WorkKindPolicy{"fixture.work": {Standing: true}}
	})
	r.result = failing()
	r.run()
	r.waiting()
	if _, err := r.s.Start(context.Background(), r.work); err == nil {
		t.Fatal("standing Work started again with no new input")
	}
	r.message("second")
	r.run()
	r.given(2, "second", "second")
	r.waiting()
	r.again()
	r.run()
	r.given(3, "second", "second", "retry")
}

// TestTurnLimitDuringTheLaunchReturnsItsInput: a turn whose time all went on
// its launch was given nothing, so the next attempt has its input before the
// deadline's Event. One that ran has it already.
func TestTurnLimitDuringTheLaunchReturnsItsInput(t *testing.T) {
	for _, launched := range []bool{false, true} {
		o := routingOptions(routingHandlerFunc(routingDecision), "queue")
		o.Capabilities = domain.Capabilities{Interrupt: true, Resume: true}
		f, e := schedulerFixture(t, "reopen", o)
		work := seedSchedulerWork(t, f, "slow-launch")
		options := schedulerDefaultOptions(f, e)
		options.Timeout = 30 * time.Second
		s := newTestScheduler(t, f, options)
		a, err := s.Claim(context.Background(), work)
		if err != nil {
			t.Fatal(err)
		}
		if launched {
			if a, err = s.Launch(context.Background(), a); err != nil {
				t.Fatal(err)
			}
		}
		r := &retryRig{t: t, f: f, s: s, work: work, timers: newTimerDriver(t, f.Store, f.Clock.Now, runtime.CausalLimits{})}
		f.Clock.Advance(30 * time.Second)
		if _, err = s.Poll(context.Background(), r.timers, 10); err != nil {
			t.Fatal(err)
		}
		if err = s.ConfirmStopped(context.Background(), a.Lease.ExecutionID, a.Lease.Epoch); err != nil {
			t.Fatal(err)
		}
		next, err := s.Start(context.Background(), work)
		if err != nil {
			t.Fatal(err)
		}
		var types []string
		for _, in := range next.Request.Inputs {
			types = append(types, in.Type)
		}
		want := "fixture.changed " + domain.TypeExecutionTimeout
		if launched {
			want = domain.TypeExecutionTimeout
		}
		if got := strings.Join(types, " "); got != want {
			t.Fatalf("launched %t: the next attempt was given %q, want %q", launched, got, want)
		}
	}
}

// cancel is an operator stopping the attempt.
func (r *retryRig) cancel(id domain.ID) {
	r.t.Helper()
	var x domain.Execution
	routingRead(r.t, r.f, func(tx storage.Tx) (err error) { x, err = tx.Execution(id); return err })
	if _, _, err := r.control.CancelExecution(context.Background(), id, x.Revision, "stop", "cancel"); err != nil {
		r.t.Fatal(err)
	}
	if err := r.s.ConfirmStopped(context.Background(), id, x.Lease.Epoch); err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.s.Start(context.Background(), r.work); err == nil {
		r.t.Fatal("the Work started again before an operator retried it")
	}
}

// TestARefusedDeadlineReturnsItsInput: an attempt whose launch hung until its
// deadline fails even when the causal limits refuse the deadline's Event. Only
// an operator's retry starts the Work then, and it has the input.
func TestARefusedDeadlineReturnsItsInput(t *testing.T) {
	ctx := context.Background()
	r := newRetryRig(t, func(o *runtime.SchedulerOptions) { o.Timeout = 30 * time.Second })
	r.message("second")
	a, err := r.s.Claim(ctx, r.work)
	if err != nil {
		t.Fatal(err)
	}
	limits := runtime.CausalLimits{PerMinute: 1}
	causal, err := runtime.NewCausal(r.f.Store, r.f.Clock.Now, limits)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = causal.Derive(ctx, "routing-scope", r.first, timerEvent("budget-spent")); err != nil {
		t.Fatal(err)
	}
	r.f.Clock.Advance(30 * time.Second)
	poll, err := r.s.Poll(ctx, newTimerDriver(t, r.f.Store, r.f.Clock.Now, limits), 10)
	if err != nil || len(poll.Timers) != 1 || !poll.Timers[0].Rejected {
		t.Fatalf("deadline fire: %+v %v", poll, err)
	}
	if err = r.s.ConfirmStopped(ctx, a.Lease.ExecutionID, a.Lease.Epoch); err != nil {
		t.Fatal(err)
	}
	r.waiting(r.first, "second")
	if _, err = r.s.Start(ctx, r.work); !errors.Is(err, runtime.ErrNotEligible) {
		t.Fatalf("start after a causal refusal: %v, want not eligible", err)
	}
	r.again()
	r.run()
	r.given(1, r.first, string(r.first), "second", "retry")
}

// TestRetryAfterACancelHasTheCancelledAttemptsInput: an operator's retry is of
// the Work's latest attempt, whether that failed or they cancelled it, so it
// has that one's input and no earlier one's.
func TestRetryAfterACancelHasTheCancelledAttemptsInput(t *testing.T) {
	ctx := context.Background()

	// Standing Work, whose earlier failure kept its input off the queue.
	r := newRetryRig(t, func(o *runtime.SchedulerOptions) {
		o.WorkKinds = map[string]runtime.WorkKindPolicy{"fixture.work": {Standing: true}}
	})
	r.result = failing()
	r.run()
	r.message("second")
	a, err := r.s.Start(ctx, r.work)
	if err != nil {
		t.Fatal(err)
	}
	r.cancel(a.Lease.ExecutionID)
	r.waiting("second")
	r.again()
	r.run()
	r.given(3, "second", "second", "retry")
	r.waiting()

	// A retry cancelled while it launched, whose input nothing has read yet.
	r = newRetryRig(t, nil)
	r.locked = true
	r.run()
	r.locked = false
	r.due()
	if a, err = r.s.Claim(ctx, r.work); err != nil {
		t.Fatal(err)
	}
	r.waiting()
	r.cancel(a.Lease.ExecutionID)
	r.message("later")
	r.waiting(r.first, "later")
	r.again()
	r.run()
	r.given(1, r.first, string(r.first), "later", "retry")
	r.waiting()
}

// TestRetryAfterCancellingAParkedAttemptRepeatsNothing is the negative
// control: a turn that ended waiting has dealt with its input, so cancelling
// the wait leaves none of it for the retry.
func TestRetryAfterCancellingAParkedAttemptRepeatsNothing(t *testing.T) {
	f := waitFixture(t, "reopen", waitOptions(true))
	d := f.Driver.(*waitDriver)
	r := &retryRig{t: t, f: f, s: d.Scheduler, work: seedSchedulerWork(t, f, "parked")}
	var err error
	if r.control, err = runtime.NewControl(f.Store, f.Clock.Now, d.Router, d.Scheduler, runtime.CausalLimits{}); err != nil {
		t.Fatal(err)
	}
	a, err := r.s.Start(context.Background(), r.work)
	if err != nil {
		t.Fatal(err)
	}
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "parked"}
	registerWait(t, f, a.Lease, "parked-wait", key, true, 1)
	r.cancel(a.Lease.ExecutionID)
	r.waiting()
	r.again()
	next, err := r.s.Start(context.Background(), r.work)
	if err != nil {
		t.Fatal(err)
	}
	if in := next.Request.Inputs; len(in) != 1 || in[0].Type != "core.manual.retry" {
		t.Fatalf("the retry was given %+v, want only the operator's request", in)
	}
}
