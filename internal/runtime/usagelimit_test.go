package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

// limitedExecutor signs in with the secret its binding's config names, and
// answers a turn with whatever answer gives for that secret's value.
type limitedExecutor struct {
	*runtimetest.Executor
	mu     sync.Mutex
	limits map[string]*extension.UsageLimit
	// down are the values whose service isn't answering (outage_test.go).
	down   map[string]bool
	inputs map[domain.ID][]domain.ID
	fail   bool
}

type limitedConfig struct {
	Secret string `json:"secret"`
	Class  string `json:"class"`
}

func (e *limitedExecutor) Account(_ context.Context, r extension.AccountRequest) (extension.Account, error) {
	var c limitedConfig
	if json.Unmarshal(r.Config.Data, &c) != nil || r.Secrets[c.Secret] == "" {
		return extension.Account{}, extension.ErrNoAccount
	}
	return extension.Account{ID: r.ID(r.Secrets[c.Secret]), Name: c.Secret, Agent: "Fixture", Class: c.Class}, nil
}

// limit has every turn signed in with value stop at u; nil lifts it.
func (e *limitedExecutor) limit(value string, u *extension.UsageLimit) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.limits[value] = u
}

func (e *limitedExecutor) run(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
	if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
		return nil, err
	}
	var c limitedConfig
	_ = json.Unmarshal(r.Context.Config.Data, &c)
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, in := range r.Inputs {
		e.inputs[r.Work.ID] = append(e.inputs[r.Work.ID], in.ID)
	}
	if u := e.limits[r.Context.Secrets[c.Secret]]; u != nil && (u.Class == "" || u.Class == c.Class) {
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed, Summary: "limit"}, Limit: u, RetryHint: &extension.RetryHint{}}}, nil
	}
	if e.down[r.Context.Secrets[c.Secret]] {
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed, Summary: "no answer"}, Outage: &extension.Outage{Service: "Anthropic"}}}, nil
	}
	if e.fail {
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed, Summary: "broken"}}}, nil
	}
	return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff}}}, nil
}

type limitRig struct {
	t       *testing.T
	f       conformance.RuntimeFixture
	e       *limitedExecutor
	s       *runtime.Scheduler
	control *runtime.Control
	timers  *runtime.Timers
	options runtime.SchedulerOptions
	secrets map[string]string
}

// newLimitRig is a scope with four bindings: fixture and second sign in with
// the secret plan, light with it on another model, and key with its own.
func newLimitRig(t *testing.T) *limitRig {
	t.Helper()
	f, base := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	r := &limitRig{t: t, f: f, secrets: map[string]string{"plan": "plan-token-1", "key": "api-key-1"}}
	r.e = &limitedExecutor{Executor: base, limits: map[string]*extension.UsageLimit{}, down: map[string]bool{}, inputs: map[domain.ID][]domain.ID{}}
	base.OnRun = r.e.run
	r.bindings(map[string]string{"fixture": `{"secret":"plan","class":"opus"}`, "second": `{"secret":"plan","class":"opus"}`, "light": `{"secret":"plan","class":"sonnet"}`, "key": `{"secret":"key","class":"opus"}`})
	r.options = schedulerDefaultOptions(f, r.e)
	r.options.AccountKey = []byte("the host's own key")
	r.options.Secrets = func(context.Context, runtime.AttemptState) (map[string]string, error) { return r.secrets, nil }
	r.restart()
	return r
}

func (r *limitRig) bindings(configs map[string]string) {
	r.t.Helper()
	r.read(func(tx storage.Tx) error {
		scope, err := tx.Scope("routing-scope")
		if err != nil {
			return err
		}
		scope.Bindings = nil
		for _, name := range []string{"fixture", "second", "light", "key"} {
			scope.Bindings = append(scope.Bindings, domain.Binding{Name: name, Executor: "fixture", Config: domain.Payload{Schema: "fixture.config.v1", Data: []byte(configs[name])}})
		}
		return tx.PutScope(scope, scope.Revision)
	})
}

// restart is a new daemon's scheduler on the same state.
func (r *limitRig) restart() {
	r.t.Helper()
	r.s = newTestScheduler(r.t, r.f, r.options)
	var err error
	if r.control, err = runtime.NewControl(r.f.Store, r.f.Clock.Now, r.f.Driver.(*schedulerDriver).Router, r.s, runtime.CausalLimits{}); err != nil {
		r.t.Fatal(err)
	}
	if r.timers, err = runtime.NewTimers(r.f.Store, r.f.Clock.Now, runtime.TimerOptions{}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *limitRig) read(fn func(storage.Tx) error) {
	r.t.Helper()
	if err := r.f.Store.Transact(context.Background(), storage.Guard{Now: r.f.Clock.Now()}, fn); err != nil {
		r.t.Fatal(err)
	}
}

// work seeds ready Work on binding.
func (r *limitRig) work(id, binding string) domain.ID {
	r.t.Helper()
	work := seedSchedulerWork(r.t, r.f, id)
	if binding != "fixture" {
		if _, err := r.control.Rebind(context.Background(), work, r.revision(work), binding, "", "seed-"+id); err != nil {
			r.t.Fatal(err)
		}
	}
	return work
}

func (r *limitRig) revision(work domain.ID) (rev domain.Revision) {
	r.t.Helper()
	r.read(func(tx storage.Tx) error { w, err := tx.Work(work); rev = w.Revision; return err })
	return rev
}

// run starts work and applies its turn's result.
func (r *limitRig) run(work domain.ID) {
	r.t.Helper()
	a, err := r.s.Start(context.Background(), work)
	if err != nil {
		r.t.Fatalf("%s didn't start: %v", work, err)
	}
	if err = r.s.Observe(context.Background(), a); err != nil {
		r.t.Fatal(err)
	}
}

func (r *limitRig) hold(work domain.ID) (h runtime.Hold, held bool) {
	r.t.Helper()
	r.read(func(tx storage.Tx) (err error) { h, held, err = runtime.HoldInTx(tx, work); return err })
	return h, held
}

// limited requires work to be held at a usage limit, with input to start on.
func (r *limitRig) limited(work domain.ID) runtime.Hold {
	r.t.Helper()
	h, held := r.hold(work)
	if !held || h.Kind != runtime.HoldKindUsageLimit || h.Limit == nil {
		r.t.Fatalf("%s: hold %+v (%v), want one for a usage limit", work, h, held)
	}
	r.read(func(tx storage.Tx) error {
		w, err := tx.Work(work)
		if err != nil {
			return err
		}
		if in, err := runtime.PendingInputsInTx(tx, work); err != nil || len(in) == 0 || w.State != domain.WorkReady {
			r.t.Fatalf("%s is %s with input %v (%v), want ready with what it was sent", work, w.State, in, err)
		}
		return nil
	})
	if _, err := r.s.Claim(context.Background(), work); !errors.Is(err, runtime.ErrWorkHeld) {
		r.t.Fatalf("held %s was claimed: %v", work, err)
	}
	return h
}

func (r *limitRig) free(work domain.ID) {
	r.t.Helper()
	if h, held := r.hold(work); held {
		r.t.Fatalf("%s is still held: %+v", work, h)
	}
}

func (r *limitRig) poll() {
	r.t.Helper()
	if _, err := r.s.Poll(context.Background(), r.timers, 10); err != nil {
		r.t.Fatal(err)
	}
}

func (r *limitRig) recheck() []domain.ID {
	r.t.Helper()
	ended, err := r.s.RecheckLimits(context.Background())
	if err != nil {
		r.t.Fatal(err)
	}
	return ended
}

func (r *limitRig) attempts(work domain.ID) (n int) {
	r.t.Helper()
	r.read(func(tx storage.Tx) error { xs, err := tx.ListExecutions(work); n = len(xs); return err })
	return n
}

// A turn at its account's limit holds its Work, not every Work: what shares
// the account waits before it starts, and what signs in with another runs.
func TestUsageLimitHoldsOnlyItsAccount(t *testing.T) {
	r := newLimitRig(t)
	resets := r.f.Clock.Now().Add(3 * time.Hour).UTC()
	r.e.limit("plan-token-1", &extension.UsageLimit{ResetsAt: &resets})
	met, same, other := r.work("met", "fixture"), r.work("same", "second"), r.work("other", "key")
	r.run(met)
	h := r.limited(met)
	if h.Limit.Account != "plan" || h.Limit.ResetsAt == nil || !h.Limit.ResetsAt.Equal(resets) || !h.Limit.Until.Equal(resets.Add(2*time.Minute)) {
		t.Fatalf("hold %+v, want the plan's until its reset", h.Limit)
	}
	if want := "Fixture is at its usage limit until "; !strings.HasPrefix(h.Reason, want) || !strings.HasSuffix(h.Reason, ". It carries on by itself then.") {
		t.Fatalf("reason %q", h.Reason)
	}
	if _, err := r.s.RetryStatus(context.Background(), met); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("a retry was spent: %v", err)
	}

	if _, err := r.s.Start(context.Background(), same); !errors.Is(err, runtime.ErrUsageLimitHeld) {
		t.Fatalf("work on the same account: %v", err)
	}
	if got := r.limited(same); !got.Limit.Until.Equal(h.Limit.Until) || r.attempts(same) != 0 {
		t.Fatalf("held %+v after %d attempts, want the same limit and none", got.Limit, r.attempts(same))
	}
	r.run(other)
	r.free(other)

	// A person's own hold of Work elsewhere is none of this one's business.
	mine := r.work("mine", "key")
	if _, err := r.control.HoldWork(context.Background(), mine, r.revision(mine), "mine", "mine"); err != nil {
		t.Fatal(err)
	}
	r.f.Clock.Advance(3*time.Hour + 3*time.Minute)
	r.e.limit("plan-token-1", nil)
	r.poll()
	r.free(met)
	r.free(same)
	r.run(met)
	r.run(same)
	if h, held := r.hold(mine); !held || h.Kind != "" {
		t.Fatalf("the operator's hold is %+v (%v)", h, held)
	}
	if got := r.e.inputs[met]; !slices.Equal(got, []domain.ID{"trigger/met", "trigger/met"}) {
		t.Fatalf("the turns were given %v, want the message again after the limit", got)
	}
}

// A limit on one model holds the Work on that model, and a turn on another
// answers for itself only.
func TestUsageLimitOfOneModel(t *testing.T) {
	r := newLimitRig(t)
	r.e.limit("plan-token-1", &extension.UsageLimit{Class: "opus"})
	met, same, light := r.work("met", "fixture"), r.work("same", "second"), r.work("light", "light")
	r.run(met)
	r.run(light)
	r.free(light)
	if _, err := r.s.Start(context.Background(), same); !errors.Is(err, runtime.ErrUsageLimitHeld) {
		t.Fatalf("work on the same model: %v", err)
	}
	r.limited(met)
}

// A limit with no known reset is tried every 30 minutes for as long as it
// takes, past any retry budget; an ordinary failure still spends that.
func TestUsageLimitOutlastsTheRetryBudget(t *testing.T) {
	r := newLimitRig(t)
	r.options.Budgets = []runtime.Budget{{Unit: "turns", Per: runtime.BudgetPerWork, Max: 1}}
	r.restart()
	r.e.limit("plan-token-1", &extension.UsageLimit{})
	work := r.work("long", "fixture")
	for round := 1; round <= 8; round++ {
		r.run(work)
		h := r.limited(work)
		if h.Limit.ResetsAt != nil || h.Limit.Until.Sub(r.f.Clock.Now()) != 30*time.Minute || h.Reason != "Fixture is at its usage limit. It's tried again every 30 minutes." {
			t.Fatalf("round %d: %+v %q", round, h.Limit, h.Reason)
		}
		r.f.Clock.Advance(29 * time.Minute)
		r.poll()
		r.limited(work)
		r.f.Clock.Advance(2 * time.Minute)
		r.poll()
		r.free(work)
	}
	r.e.limit("plan-token-1", nil)
	r.e.fail = true
	r.run(work)
	st, err := r.s.RetryStatus(context.Background(), work)
	if err != nil || st.FailureCount != 1 || !st.Blocked || st.Exhausted {
		t.Fatalf("an ordinary failure: %+v %v, want the first of its budget", st, err)
	}
	r.free(work)
}

// Ordinary failures still give up, whatever limits came between them.
func TestOrdinaryFailuresStillGiveUpAroundALimit(t *testing.T) {
	r := newLimitRig(t)
	work := r.work("broken", "fixture")
	r.e.fail = true
	for n := 1; n <= 3; n++ {
		r.run(work)
		if st, err := r.s.RetryStatus(context.Background(), work); err != nil || st.FailureCount != n || st.Exhausted != (n == 3) {
			t.Fatalf("failure %d: %+v %v", n, st, err)
		}
		if n == 3 {
			break
		}
		r.f.Clock.Advance(time.Hour)
		r.poll()
		r.e.limit("plan-token-1", &extension.UsageLimit{})
		r.run(work)
		r.limited(work)
		r.e.limit("plan-token-1", nil)
		r.f.Clock.Advance(time.Hour)
		r.poll()
	}
}

// A replaced credential ends the hold, and nothing kept shows the credential.
func TestUsageLimitEndsWhenTheCredentialIsReplaced(t *testing.T) {
	r := newLimitRig(t)
	resets := r.f.Clock.Now().Add(100 * time.Hour)
	r.e.limit("plan-token-1", &extension.UsageLimit{ResetsAt: &resets})
	work := r.work("replaced", "fixture")
	if !r.s.LimitsDue() {
		t.Fatal("a new scheduler doesn't look at the holds it finds")
	}
	if ended := r.recheck(); len(ended) != 0 || r.s.LimitsDue() {
		t.Fatalf("ended %v with nothing held, or it looks again", ended)
	}
	r.run(work)
	if ended := r.recheck(); len(ended) != 0 {
		t.Fatalf("ended %v on the same credential", ended)
	}
	// The same credential after a restart is still the same.
	r.restart()
	if ended := r.recheck(); len(ended) != 0 {
		t.Fatalf("ended %v after a restart", ended)
	}
	r.limited(work)
	if r.s.LimitsDue() {
		t.Fatal("looked at again at once")
	}
	r.f.Clock.Advance(61 * time.Second)
	if !r.s.LimitsDue() {
		t.Fatal("not looked at again after a minute")
	}
	r.read(func(tx storage.Tx) error {
		for _, ns := range []string{"core.limit.accounts", "core.manual.hold", "core.scheduler.attempts"} {
			rows, err := tx.List(ns, "")
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				t.Fatalf("nothing in %s", ns)
			}
			for _, row := range rows {
				if s := string(row.Value) + row.Key; strings.Contains(s, "plan-token") {
					t.Fatalf("%s keeps the credential: %s", ns, s)
				}
			}
		}
		return nil
	})
	r.secrets = map[string]string{"plan": "plan-token-2", "key": "api-key-1"}
	if ended := r.recheck(); !slices.Equal(ended, []domain.ID{work}) {
		t.Fatalf("ended %v, want the held work", ended)
	}
	r.run(work)
	r.free(work)
}

// A binding changed to sign in with another account ends the hold; one
// changed to another that is at a limit too is held for that.
func TestUsageLimitEndsWhenTheBindingMoves(t *testing.T) {
	r := newLimitRig(t)
	resets := r.f.Clock.Now().Add(100 * time.Hour)
	r.e.limit("plan-token-1", &extension.UsageLimit{ResetsAt: &resets})
	work := r.work("moved", "fixture")
	r.run(work)
	configs := map[string]string{"fixture": `{"secret":"key","class":"opus"}`, "second": `{"secret":"plan","class":"opus"}`, "light": `{"secret":"plan","class":"sonnet"}`, "key": `{"secret":"key","class":"opus"}`}
	r.bindings(configs)
	if ended := r.recheck(); !slices.Equal(ended, []domain.ID{work}) {
		t.Fatalf("ended %v, want the held work", ended)
	}
	r.e.limit("api-key-1", &extension.UsageLimit{})
	r.run(work)
	if h := r.limited(work); h.Limit.Account != "key" {
		t.Fatalf("held for %q, want key", h.Limit.Account)
	}
}

// An operator's release tries the Work though the limit is on record, and
// holds it again while it stands. Once it has lifted, the answer frees the
// rest of the account's Work with it.
func TestReleasingAUsageLimitTriesTheWork(t *testing.T) {
	ctx := context.Background()
	r := newLimitRig(t)
	resets := r.f.Clock.Now().Add(100 * time.Hour)
	r.e.limit("plan-token-1", &extension.UsageLimit{ResetsAt: &resets})
	work, same := r.work("released", "fixture"), r.work("same", "second")
	r.run(work)
	if _, err := r.s.Start(ctx, same); !errors.Is(err, runtime.ErrUsageLimitHeld) {
		t.Fatal(err)
	}
	release := func(key string) {
		t.Helper()
		if _, err := r.control.ReleaseWork(ctx, work, r.revision(work), "", key); err != nil {
			t.Fatal(err)
		}
	}
	release("one")
	r.run(work)
	if r.limited(work); r.attempts(work) != 2 {
		t.Fatalf("%d attempts, want the release to have tried it", r.attempts(work))
	}
	r.limited(same)
	r.e.limit("plan-token-1", nil)
	release("two")
	r.run(work)
	r.free(work)
	r.free(same)
	r.run(same)
	// Neither the release's pass nor the limit is left behind.
	r.read(func(tx storage.Tx) error {
		for _, ns := range []string{"core.limit.accounts", "core.limit.pass"} {
			if rows, err := tx.List(ns, ""); err != nil || len(rows) != 0 {
				t.Fatalf("%s holds %v (%v)", ns, rows, err)
			}
		}
		timers, err := tx.ListTimers()
		for _, timer := range timers {
			if strings.HasPrefix(string(timer.ID), "limit/") {
				t.Fatalf("a timer is left: %+v", timer)
			}
		}
		return err
	})
}

// A daemon that was stopped over the reset carries on when it starts, and one
// about to stop says the hold's end is when it next has something to do.
func TestUsageLimitSurvivesARestartAcrossTheReset(t *testing.T) {
	r := newLimitRig(t)
	resets := r.f.Clock.Now().Add(5 * time.Hour).UTC()
	r.e.limit("plan-token-1", &extension.UsageLimit{ResetsAt: &resets})
	work := r.work("slept", "fixture")
	r.run(work)
	r.read(func(tx storage.Tx) error {
		reasons, next, err := runtime.QuiescenceInTx(tx)
		if err == nil && (len(reasons) != 0 || !next.Equal(resets.Add(2*time.Minute))) {
			t.Fatalf("in flight %v, next due %s, want nothing until the limit lifts", reasons, next)
		}
		return err
	})
	r.e.limit("plan-token-1", nil)
	r.f.Clock.Advance(48 * time.Hour)
	r.restart()
	r.poll()
	r.free(work)
	r.run(work)
}

// Held Work moved to another binding starts there, with what it was sent,
// and only bindings on another account that isn't at a limit are offered.
func TestCarryingOnWithAnotherBinding(t *testing.T) {
	ctx := context.Background()
	r := newLimitRig(t)
	r.e.limit("plan-token-1", &extension.UsageLimit{})
	work := r.work("carried", "fixture")
	if got, err := r.s.CarryOnBindings(ctx, work); err != nil || got != nil {
		t.Fatalf("offered %v (%v) with nothing held", got, err)
	}
	r.run(work)
	if got, err := r.s.CarryOnBindings(ctx, work); err != nil || !slices.Equal(got, []string{"key"}) {
		t.Fatalf("offered %v (%v), want key", got, err)
	}
	if _, err := r.control.Rebind(ctx, work, r.revision(work), "key", "carry on", "move"); err != nil {
		t.Fatal(err)
	}
	r.free(work)
	r.run(work)
	r.free(work)
	r.read(func(tx storage.Tx) error {
		xs, err := tx.ListExecutions(work)
		if err != nil {
			return err
		}
		if last := xs[len(xs)-1]; last.ExecutorBinding != "key" || last.State != domain.ExecutionHandoff {
			t.Fatalf("the last attempt is %+v", last)
		}
		return nil
	})
	// Moved to one on the same account, it is held again before it starts.
	stuck := r.work("stuck", "fixture")
	if _, err := r.s.Start(ctx, stuck); !errors.Is(err, runtime.ErrUsageLimitHeld) {
		t.Fatal(err)
	}
	if _, err := r.control.Rebind(ctx, stuck, r.revision(stuck), "second", "", "stuck"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.Start(ctx, stuck); !errors.Is(err, runtime.ErrUsageLimitHeld) {
		t.Fatalf("moved within the account: %v", err)
	}
}

// Work woken from a wait while its account is at the limit stays parked, and
// moving it ends that attempt: what woke it starts one on the new binding.
func TestUsageLimitHoldsAWokenAttempt(t *testing.T) {
	ctx := context.Background()
	f := waitFixture(t, "reopen", waitOptions(true))
	d := f.Driver.(*waitDriver)
	work := seedSchedulerWork(t, f, "woken")
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "woken"}
	attempt, err := d.Scheduler.Start(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	registerWait(t, f, attempt.Lease, "woken-wait", key, true, 1)
	requireAccept(t, f, "woken-wake", &key)
	requireRoute(t, d, "woken-wake")
	if err = d.Wake("woken-wait"); err != nil {
		t.Fatal(err)
	}
	resets := f.Clock.Now().Add(time.Hour)
	if err = runtime.LimitWork(d.Scheduler, work, &resets); err != nil {
		t.Fatal(err)
	}
	control, err := runtime.NewControl(f.Store, f.Clock.Now, d.Router, d.Scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	var w domain.Work
	routingRead(t, f, func(tx storage.Tx) (err error) {
		scope, err := tx.Scope("routing-scope")
		if err != nil {
			return err
		}
		other := scope.Bindings[0]
		other.Name = "other"
		scope.Bindings = append(scope.Bindings, other)
		if err = tx.PutScope(scope, scope.Revision); err != nil {
			return err
		}
		w, err = tx.Work(work)
		return err
	})
	if _, err = control.Rebind(ctx, work, w.Revision, "other", "", "woken-move"); err != nil {
		t.Fatal(err)
	}
	next, err := d.Scheduler.Start(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	if next.Lease.ExecutionID == attempt.Lease.ExecutionID || next.Request.Trigger.ID != "woken-wake" || next.Request.Execution.ExecutorBinding != "other" {
		t.Fatalf("started %+v on %s, want a new attempt on what woke it", next.Request.Execution, next.Request.Trigger.ID)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		x, err := tx.Execution(attempt.Lease.ExecutionID)
		if err == nil && x.State != domain.ExecutionCancelled {
			t.Fatalf("the parked attempt is %s", x.State)
		}
		return err
	})
}

// A reset the provider gives again once it has passed says nothing, so the
// Work isn't tried every two minutes for it.
func TestAStaleResetIsNotBelievedTwice(t *testing.T) {
	r := newLimitRig(t)
	past := r.f.Clock.Now().Add(-time.Minute).UTC()
	r.e.limit("plan-token-1", &extension.UsageLimit{ResetsAt: &past})
	work := r.work("stale", "fixture")
	r.run(work)
	if h := r.limited(work); h.Limit.Until.Sub(r.f.Clock.Now()) != 2*time.Minute {
		t.Fatalf("tried again at %s, want soon after a reset just gone", h.Limit.Until)
	}
	r.f.Clock.Advance(3 * time.Minute)
	r.poll()
	r.run(work)
	if h := r.limited(work); h.Limit.ResetsAt != nil || h.Limit.Until.Sub(r.f.Clock.Now()) != 30*time.Minute {
		t.Fatalf("believed the same reset again: %+v", h.Limit)
	}
}

// A reset further off than any provider's window is a misreading, so the Work
// is tried every half hour rather than held until then, and one within a
// window is believed. Doctor shows each hold and when it is next tried.
func TestAResetTooFarOffIsNotBelieved(t *testing.T) {
	for _, c := range []struct {
		name     string
		off      time.Duration
		believed bool
	}{
		{"three hours", 3 * time.Hour, true},
		{"a week", 7 * 24 * time.Hour, true},
		{"nine days", 9 * 24 * time.Hour, false},
		{"a year", 365 * 24 * time.Hour, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLimitRig(t)
			now := r.f.Clock.Now()
			resets := now.Add(c.off).UTC()
			r.e.limit("plan-token-1", &extension.UsageLimit{ResetsAt: &resets})
			met, same := r.work("met", "fixture"), r.work("same", "second")
			if check := usageLimits(t, r); check.Status != runtime.CheckOK || len(check.Items) != 0 {
				t.Fatalf("doctor before the limit: %+v", check)
			}
			r.run(met)
			if _, err := r.s.Start(context.Background(), same); !errors.Is(err, runtime.ErrUsageLimitHeld) {
				t.Fatalf("work on the same account: %v", err)
			}
			until := now.Add(30 * time.Minute)
			if c.believed {
				until = resets.Add(2 * time.Minute)
			}
			for _, id := range []domain.ID{met, same} {
				h := r.limited(id)
				if !h.Limit.Until.Equal(until) || (h.Limit.ResetsAt != nil) != c.believed {
					t.Fatalf("%s is held %+v, want it tried at %s", id, h.Limit, until)
				}
			}
			check := usageLimits(t, r)
			if check.Status != runtime.CheckWarn || check.Code != "held" || len(check.Items) != 2 {
				t.Fatalf("doctor on the hold: %+v", check)
			}
			for i, id := range []domain.ID{met, same} {
				if item := check.Items[i]; !strings.HasPrefix(item, string(id)+": Fixture is at its usage limit") || !strings.HasSuffix(item, " Next tried "+until.UTC().Format(time.RFC3339)+".") {
					t.Fatalf("doctor says %q of %s, want why it is held and when it is next tried", item, id)
				}
			}
		})
	}
}

// usageLimits is doctor's usage_limits check.
func usageLimits(t *testing.T, r *limitRig) runtime.Check {
	t.Helper()
	for _, c := range runtime.Diagnose(context.Background(), r.f.Store, r.f.Clock.Now(), runtime.DoctorOptions{}) {
		if c.Name == "usage_limits" {
			return c
		}
	}
	t.Fatal("doctor makes no usage_limits check")
	return runtime.Check{}
}
