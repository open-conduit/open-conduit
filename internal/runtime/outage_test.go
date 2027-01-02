package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// outageRig is a limitRig whose accounts' service can stop answering.
type outageRig struct{ *limitRig }

func newOutageRig(t *testing.T) *outageRig { return &outageRig{newLimitRig(t)} }

// down has the service of every turn signed in with value stop answering, or
// answer again.
func (r *outageRig) down(value string, down bool) {
	r.e.mu.Lock()
	defer r.e.mu.Unlock()
	r.e.down[value] = down
}

// away requires work to be held for an outage, with input to start on.
func (r *outageRig) away(work domain.ID) runtime.Hold {
	r.t.Helper()
	h, held := r.hold(work)
	if !held || h.Kind != runtime.HoldKindOutage || h.Outage == nil {
		r.t.Fatalf("%s: hold %+v (%v), want one for an outage", work, h, held)
	}
	r.read(func(tx storage.Tx) error {
		w, err := tx.Work(work)
		if err != nil {
			return err
		}
		if in, err := runtime.PendingInputsInTx(tx, work); err != nil || len(in) == 0 || w.State != domain.WorkReady {
			r.t.Fatalf("%s is %s with input %v (%v), want ready with what it was sent", work, w.State, in, err)
		}
		if state, failed, err := runtime.RetryStateInTx(tx, work); err != nil || failed {
			r.t.Fatalf("%s has spent a retry: %+v (%v)", work, state, err)
		}
		return nil
	})
	return h
}

// tried is which of works is let go to try, "" for none.
func (r *outageRig) tried(works ...domain.ID) (out domain.ID) {
	r.t.Helper()
	for _, w := range works {
		if _, held := r.hold(w); !held {
			if out != "" {
				r.t.Fatalf("%s and %s both try", out, w)
			}
			out = w
		}
	}
	return out
}

func (r *outageRig) after(d time.Duration) {
	r.t.Helper()
	r.f.Clock.Advance(d)
	r.poll()
}

// noTrace requires that nothing of an outage is left behind.
func (r *outageRig) noTrace() {
	r.t.Helper()
	r.read(func(tx storage.Tx) error {
		for _, ns := range []string{"core.outage.services", "core.outage.pass"} {
			if rows, err := tx.List(ns, ""); err != nil || len(rows) != 0 {
				r.t.Fatalf("%s holds %v (%v)", ns, rows, err)
			}
		}
		timers, err := tx.ListTimers()
		for _, timer := range timers {
			if strings.HasPrefix(string(timer.ID), "outage/") {
				r.t.Fatalf("a timer is left: %+v", timer)
			}
		}
		return err
	})
}

// A service that is away for over an hour, and then answers, spends no retry
// and needs nobody: the Work is tried after 1, 5, 15 and every 30 minutes.
func TestOutageIsWaitedOut(t *testing.T) {
	r := newOutageRig(t)
	r.down("plan-token-1", true)
	work := r.work("waits", "fixture")
	r.run(work)
	for n, gap := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
		h := r.away(work)
		next := r.f.Clock.Now().Add(gap)
		if want := "Waiting for Anthropic to answer. Next try at " + next.Local().Format("15:04") + "."; !h.Outage.Until.Equal(next) || !strings.HasPrefix(h.Reason, "Waiting for Anthropic to answer. Next try at ") || next.Local().YearDay() == r.f.Clock.Now().Local().YearDay() && h.Reason != want {
			t.Fatalf("after %d tries: %q until %s, want the next at %s", n, h.Reason, h.Outage.Until, next)
		}
		r.after(gap - time.Second)
		r.away(work)
		r.after(time.Second)
		if r.tried(work) != work {
			t.Fatalf("not tried %s after try %d", gap, n)
		}
		if n == 4 {
			r.down("plan-token-1", false)
		}
		r.run(work)
	}
	r.free(work)
	if n := r.attempts(work); n != 6 {
		t.Fatalf("%d attempts, want 6", n)
	}
	r.noTrace()
	r.read(func(tx storage.Tx) error {
		if _, failed, err := runtime.RetryStateInTx(tx, work); err != nil || failed {
			t.Fatalf("a retry was spent (%v)", err)
		}
		return nil
	})
}

// One Work of an account tries at a time, whoever meets the outage and however
// many wait, while Work on another account runs. An answer frees them all.
func TestOutageIsTriedByOneWorkAtATime(t *testing.T) {
	ctx := context.Background()
	r := newOutageRig(t)
	r.down("plan-token-1", true)
	works := []domain.ID{r.work("one", "fixture"), r.work("two", "light"), r.work("three", "second")}
	r.run(works[0])
	r.away(works[0])
	for _, w := range works[1:] {
		if _, err := r.s.Start(ctx, w); !errors.Is(err, runtime.ErrOutageHeld) || !errors.Is(err, runtime.ErrWorkHeld) {
			t.Fatalf("%s started on the account: %v", w, err)
		}
		r.away(w)
	}
	other := r.work("other", "key")
	r.run(other)
	r.free(other)

	var tried []domain.ID
	for _, gap := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute} {
		r.after(gap)
		now := r.tried(works...)
		if now == "" {
			t.Fatalf("nothing tried after %s", gap)
		}
		for _, w := range works {
			if w != now {
				if h := r.away(w); h.Reason != "Waiting for Anthropic to answer. Other Work is trying it now." {
					t.Fatalf("%s: %q", w, h.Reason)
				}
			}
		}
		tried = append(tried, now)
		r.run(now)
		next := r.away(now).Outage.Until
		for _, w := range works {
			if h := r.away(w); !h.Outage.Until.Equal(next) {
				t.Fatalf("%s is tried at %s, but the outage's next try is %s", w, h.Outage.Until, next)
			}
		}
	}
	slices.Sort(tried)
	if len(slices.Compact(tried)) != 3 {
		t.Fatalf("tried %v, want each in turn", tried)
	}

	r.down("plan-token-1", false)
	r.after(30 * time.Minute)
	first := r.tried(works...)
	r.run(first)
	for _, w := range works {
		r.free(w)
		if w != first {
			r.run(w)
		}
	}
	r.noTrace()
}

// The first answer of a turn frees the rest: they don't wait for it to end.
func TestOutageEndsAtTheFirstAnswer(t *testing.T) {
	r := newOutageRig(t)
	r.down("plan-token-1", true)
	one, two := r.work("one", "fixture"), r.work("two", "second")
	r.run(one)
	if _, err := r.s.Start(context.Background(), two); !errors.Is(err, runtime.ErrOutageHeld) {
		t.Fatal(err)
	}
	r.down("plan-token-1", false)
	r.after(time.Minute)
	if r.tried(one, two) != one {
		t.Fatal("the Work held longest didn't try")
	}
	a, err := r.s.Start(context.Background(), one)
	if err != nil {
		t.Fatal(err)
	}
	r.away(two)
	a.Request.Answered()
	r.free(two)
	r.noTrace()
	r.run(two)
	if err = r.s.Observe(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

// A turn already running when the outage began, and an operator's release,
// don't put the next try off.
func TestOutageMetOutOfTurnKeepsItsNextTry(t *testing.T) {
	ctx := context.Background()
	r := newOutageRig(t)
	one, two := r.work("one", "fixture"), r.work("two", "second")
	r.down("plan-token-1", true)
	running, err := r.s.Start(ctx, two)
	if err != nil {
		t.Fatal(err)
	}
	r.run(one)
	next := r.away(one).Outage.Until
	r.f.Clock.Advance(20 * time.Second)
	if err = r.s.Observe(ctx, running); err != nil {
		t.Fatal(err)
	}
	if h := r.away(two); !h.Outage.Until.Equal(next) {
		t.Fatalf("the next try moved from %s to %s", next, h.Outage.Until)
	}
	if _, err = r.control.ReleaseWork(ctx, two, r.revision(two), "", "now"); err != nil {
		t.Fatal(err)
	}
	r.run(two)
	if h := r.away(two); !h.Outage.Until.Equal(next) || r.attempts(two) != 2 {
		t.Fatalf("released, it made %d attempts and is tried at %s, want 2 and %s", r.attempts(two), h.Outage.Until, next)
	}
	// Once the service answers, a release is all it takes.
	r.down("plan-token-1", false)
	if _, err = r.control.ReleaseWork(ctx, two, r.revision(two), "", "again"); err != nil {
		t.Fatal(err)
	}
	r.run(two)
	r.free(one)
	r.noTrace()
}

// A try that ends some other way, or that never starts, hands over to the next
// Work.
func TestOutageTryWithNoNewsPassesOn(t *testing.T) {
	r := newOutageRig(t)
	r.down("plan-token-1", true)
	works := []domain.ID{r.work("one", "fixture"), r.work("two", "second"), r.work("three", "second")}
	r.run(works[0])
	for _, w := range works[1:] {
		if _, err := r.s.Start(context.Background(), w); !errors.Is(err, runtime.ErrOutageHeld) {
			t.Fatal(err)
		}
	}
	r.after(time.Minute)
	broken := r.tried(works...)
	r.e.mu.Lock()
	r.e.down["plan-token-1"], r.e.fail = false, true
	r.e.mu.Unlock()
	r.run(broken)
	r.read(func(tx storage.Tx) error {
		if s, failed, err := runtime.RetryStateInTx(tx, broken); err != nil || !failed || s.FailureCount != 1 {
			t.Fatalf("%s: retry %+v (%v), want one spent on a failure of its own", broken, s, err)
		}
		return nil
	})
	rest := slices.DeleteFunc(slices.Clone(works), func(w domain.ID) bool { return w == broken })
	r.poll()
	idle := r.tried(rest...)
	if idle == "" {
		t.Fatal("nobody took over from a try that failed some other way")
	}
	// That one is never started, as when its scope has no slot.
	last := slices.DeleteFunc(slices.Clone(rest), func(w domain.ID) bool { return w == idle })[0]
	r.after(10*time.Minute - time.Second)
	r.away(last)
	r.after(time.Second)
	r.free(last)
}

// After a day the outage is an ordinary failure, for everything held for it,
// and stays one until the service answers.
func TestOutageOfADayIsAFailure(t *testing.T) {
	ctx := context.Background()
	r := newOutageRig(t)
	r.down("plan-token-1", true)
	one, two := r.work("one", "fixture"), r.work("two", "second")
	began := r.f.Clock.Now()
	r.run(one)
	if _, err := r.s.Start(ctx, two); !errors.Is(err, runtime.ErrOutageHeld) {
		t.Fatal(err)
	}
	var last domain.ID
	for tries := 0; ; tries++ {
		if tries > 60 {
			t.Fatal("the outage never ended")
		}
		next := began
		for _, w := range []domain.ID{one, two} {
			if h, held := r.hold(w); held {
				next = h.Outage.Until
			}
		}
		if next.After(began.Add(24 * time.Hour)) {
			t.Fatalf("a try is due at %s, past the day", next)
		}
		r.after(next.Sub(r.f.Clock.Now()))
		last = r.tried(one, two)
		r.run(last)
		if _, held := r.hold(last); !held {
			break
		}
	}
	if d := r.f.Clock.Now().Sub(began); d != 24*time.Hour {
		t.Fatalf("it became a failure after %s", d)
	}
	r.free(one)
	r.free(two)
	failures := func(w domain.ID) (n int) {
		r.read(func(tx storage.Tx) error {
			s, _, err := runtime.RetryStateInTx(tx, w)
			n = s.FailureCount
			return err
		})
		return n
	}
	other := one
	if last == one {
		other = two
	}
	r.run(other)
	if failures(last) != 1 || failures(other) != 1 {
		t.Fatalf("failures %d and %d, want one each", failures(last), failures(other))
	}
	r.after(5 * time.Minute)
	r.run(last)
	if failures(last) != 2 {
		t.Fatalf("%d failures, want the retries to be spent", failures(last))
	}
	// An answer makes the next outage a new one.
	r.down("plan-token-1", false)
	fresh := r.work("fresh", "fixture")
	r.run(fresh)
	r.noTrace()
	r.down("plan-token-1", true)
	again := r.work("again", "fixture")
	r.run(again)
	r.away(again)
}

// A daemon that restarts during the hold still holds, and tries at the time it
// had. One about to stop says that is when it next has something to do.
func TestOutageSurvivesARestart(t *testing.T) {
	r := newOutageRig(t)
	r.down("plan-token-1", true)
	work := r.work("slept", "fixture")
	r.run(work)
	r.after(time.Minute)
	r.run(work)
	next := r.f.Clock.Now().Add(5 * time.Minute)
	r.read(func(tx storage.Tx) error {
		reasons, due, err := runtime.QuiescenceInTx(tx)
		if err == nil && (len(reasons) != 0 || !due.Equal(next)) {
			t.Fatalf("in flight %v, next due %s, want nothing until %s", reasons, due, next)
		}
		return err
	})
	r.f.Clock.Advance(2 * time.Minute)
	r.restart()
	r.poll()
	if h := r.away(work); !h.Outage.Until.Equal(next) {
		t.Fatalf("tried at %s, want %s", h.Outage.Until, next)
	}
	r.down("plan-token-1", false)
	r.after(3 * time.Minute)
	r.free(work)
	r.run(work)
	r.noTrace()
}

// An outage hold ends when the Work signs in with another account, by a
// replaced credential or on another binding, and gives way to an operator's.
func TestOutageHoldFollowsTheAccount(t *testing.T) {
	ctx := context.Background()
	r := newOutageRig(t)
	r.down("plan-token-1", true)
	replaced, moved, kept := r.work("replaced", "fixture"), r.work("moved", "fixture"), r.work("kept", "fixture")
	r.run(replaced)
	for _, w := range []domain.ID{moved, kept} {
		if _, err := r.s.Start(ctx, w); !errors.Is(err, runtime.ErrOutageHeld) {
			t.Fatal(err)
		}
	}
	if ended := r.recheck(); len(ended) != 0 {
		t.Fatalf("%v ended with nothing changed", ended)
	}
	if _, err := r.control.Rebind(ctx, moved, r.revision(moved), "key", "", "move"); err != nil {
		t.Fatal(err)
	}
	r.free(moved)
	r.run(moved)
	r.away(replaced)
	if _, err := r.control.HoldWork(ctx, kept, r.revision(kept), "mine", "hold"); err != nil {
		t.Fatal(err)
	}
	r.secrets = map[string]string{"plan": "plan-token-2", "key": "api-key-1"}
	r.s.RecheckLimitsNow()
	if ended := r.recheck(); !slices.Equal(ended, []domain.ID{replaced}) {
		t.Fatalf("ended %v, want %s", ended, replaced)
	}
	r.run(replaced)
	if h, held := r.hold(kept); !held || h.Kind != "" || h.Reason != "mine" {
		t.Fatalf("the operator's hold is %+v (%v)", h, held)
	}
	r.after(time.Hour)
	if _, held := r.hold(kept); !held {
		t.Fatal("the outage's timer ended an operator's hold")
	}
}

// refusingBroker is a workspace provider whose Git host may be down.
type refusingBroker struct{ err func() error }

func (b refusingBroker) Acquire(context.Context, extension.ResourceRequest) (extension.Resource, error) {
	return extension.Resource{Ref: "ws", Dir: "/tmp"}, b.err()
}
func (refusingBroker) Lookup(context.Context, string) (extension.Resource, error) {
	return extension.Resource{}, extension.ErrResourceNotFound
}

// A launch whose workspace provider found its Git host not answering is an
// outage of that host, whatever the executor made of it. Work that hasn't met
// it still starts, since it may need nothing from the host.
func TestOutageOfAWorkspacesHost(t *testing.T) {
	for _, returned := range []bool{false, true} {
		t.Run(fmt.Sprintf("returned from Run %v", returned), func(t *testing.T) { outageOfAWorkspacesHost(t, returned) })
	}
}

// outageOfAWorkspacesHost is that with an executor that ends its run as failed,
// or that returns the provider's error from Run.
func outageOfAWorkspacesHost(t *testing.T, returned bool) {
	r := newOutageRig(t)
	refusal := error(&extension.OutageError{Service: "git.example.com", Reason: "HTTP 503"})
	r.e.OnRun = func(ctx context.Context, req extension.RunRequest) (extension.RunHandle, error) {
		if err := req.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		out := domain.Outcome{Kind: domain.OutcomeHandoff}
		if _, err := req.Context.Resources.Acquire(ctx, extension.ResourceRequest{}); err != nil {
			if returned && errors.Is(err, extension.ErrOutage) {
				return nil, fmt.Errorf("no workspace: %w", err)
			}
			out = domain.Outcome{Kind: domain.OutcomeFailed, Summary: err.Error()}
		}
		return &schedulerHandle{Result: extension.Result{Outcome: out}}, nil
	}
	r.options.Resources = func(context.Context, runtime.AttemptState) (extension.ResourceBroker, error) {
		return refusingBroker{func() error { return refusal }}, nil
	}
	r.restart()
	works := []domain.ID{r.work("one", "fixture"), r.work("two", "key"), r.work("three", "key")}
	run := func(w domain.ID) {
		t.Helper()
		if !returned || refusal == nil {
			r.run(w)
		} else if _, err := r.s.Start(context.Background(), w); !errors.Is(err, runtime.ErrExecutorCall) {
			t.Fatalf("%s: %v", w, err)
		}
	}
	for _, w := range works {
		run(w)
		if h := r.away(w); h.Outage.Service != "git.example.com" || h.Outage.AccountID != "" {
			t.Fatalf("hold %+v, want one for the host", h.Outage)
		}
	}
	refusal = nil
	ready := r.work("ready", "key")
	r.run(ready)
	r.away(works[0]) // One that never met the outage says nothing of it.
	refusal = &extension.OutageError{Service: "git.example.com", Reason: "HTTP 503"}
	r.after(time.Minute)
	first := r.tried(works...)
	run(first)
	r.away(first)
	refusal = nil
	r.after(5 * time.Minute)
	second := r.tried(works...)
	if second == "" || second == first {
		t.Fatalf("tried %q after %q", second, first)
	}
	r.run(second)
	for _, w := range works {
		r.free(w)
		if w != second {
			r.run(w)
		}
	}
	r.noTrace()

	// Any other refusal is the failure it was.
	refusal = errors.New("no such branch")
	refused := r.work("refused", "key")
	r.run(refused)
	r.free(refused)
	r.read(func(tx storage.Tx) error {
		if s, failed, err := runtime.RetryStateInTx(tx, refused); err != nil || !failed || s.FailureCount != 1 {
			t.Fatalf("retry %+v (%v), want one spent", s, err)
		}
		return nil
	})
}

// engineContainers is a container binding whose engine may not answer.
type engineContainers struct {
	pinningContainers
	err func() error
}

func (b engineContainers) Launch(ctx context.Context, n extension.SandboxNeeds, l extension.SandboxLaunch) (extension.SandboxPlan, error) {
	if err := b.err(); err != nil {
		return extension.SandboxPlan{}, err
	}
	return b.pinningContainers.Launch(ctx, n, l)
}

// A launch whose container provider found its engine not answering is an outage
// of that engine (#2072), whenever it was asked and whatever the executor made
// of it. It spends no retry, and the first launch to get its container lets the
// rest go. A workspace made meanwhile says nothing of the engine.
func TestOutageOfAContainerEngine(t *testing.T) {
	for _, met := range []string{"launch", "launch, returned from Run", "placing", "binding"} {
		t.Run(met, func(t *testing.T) { outageOfAContainerEngine(t, met) })
	}
}

func outageOfAContainerEngine(t *testing.T, met string) {
	r := newOutageRig(t)
	away := error(&extension.OutageError{Service: "Docker", Reason: "no answer within 30s", Provider: "docker"})
	refusal := away
	at := func(when string) error {
		if met == when {
			return refusal
		}
		return nil
	}
	r.e.OnRun = func(ctx context.Context, req extension.RunRequest) (extension.RunHandle, error) {
		if err := req.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		_, err := req.Context.Resources.Acquire(ctx, extension.ResourceRequest{})
		if err == nil {
			_, err = req.Context.Container.Launch(ctx, extension.SandboxNeeds{}, extension.SandboxLaunch{Argv: []string{"x"}})
		}
		out := domain.Outcome{Kind: domain.OutcomeHandoff}
		if err != nil {
			if met == "launch, returned from Run" {
				return nil, fmt.Errorf("no container: %w", err)
			}
			out = domain.Outcome{Kind: domain.OutcomeFailed, Summary: err.Error()}
		}
		return &schedulerHandle{Result: extension.Result{Outcome: out}}, nil
	}
	r.options.Resources = func(context.Context, runtime.AttemptState) (extension.ResourceBroker, error) {
		return refusingBroker{func() error { return at("placing") }}, nil
	}
	r.options.Container = func(_ context.Context, _ runtime.AttemptState, resources extension.ResourceBroker, _ map[string]string, pin func(extension.ContainerPin) error) (runtime.ContainerBinding, error) {
		if err := at("binding"); err != nil {
			return runtime.ContainerBinding{}, err
		}
		launch := func() error { return errors.Join(at("launch"), at("launch, returned from Run")) }
		return runtime.ContainerBinding{Broker: engineContainers{pinningContainers{pin}, launch}, Resources: resources, Settle: func(r extension.Result) extension.Result { return r }}, nil
	}
	r.restart()
	run := func(w domain.ID) {
		t.Helper()
		if refusal == nil || met == "launch" || met == "placing" {
			r.run(w)
		} else if _, err := r.s.Start(context.Background(), w); err == nil {
			t.Fatalf("%s started", w)
		}
	}
	works := []domain.ID{r.work("one", "fixture"), r.work("two", "key"), r.work("three", "key")}
	for _, w := range works {
		run(w)
		if h := r.away(w); h.Outage.Service != "Docker" || h.Outage.AccountID != "" || !strings.HasPrefix(h.Reason, "Waiting for Docker to answer. Next try at ") {
			t.Fatalf("hold %q %+v, want one for the engine", h.Reason, h.Outage)
		}
	}
	// One at a time tries. The first finds it still away, having made its
	// workspace, which leaves the others held.
	r.after(time.Minute)
	first := r.tried(works...)
	run(first)
	for _, w := range works {
		r.away(w)
	}
	refusal = nil
	r.after(5 * time.Minute)
	second := r.tried(works...)
	if second == "" || second == first {
		t.Fatalf("tried %q after %q", second, first)
	}
	r.run(second)
	for _, w := range works {
		r.free(w)
		if w != second {
			r.run(w)
		}
	}
	r.noTrace()

	// Any other refusal is the failure it was.
	if met == "binding" {
		return
	}
	refusal = fmt.Errorf("%w: the gateway image is missing", extension.ErrSandboxUnavailable)
	refused := r.work("refused", "key")
	run(refused)
	r.free(refused)
	r.read(func(tx storage.Tx) error {
		if s, failed, err := runtime.RetryStateInTx(tx, refused); err != nil || !failed || s.FailureCount != 1 {
			t.Fatalf("retry %+v (%v), want one spent", s, err)
		}
		return nil
	})
}

// A launch tried again within its run is judged by its last try: one that the
// engine answered, and that was refused, is a failure.
func TestOutageOfAnEngineThatAnswersTheNextLaunch(t *testing.T) {
	r := newOutageRig(t)
	answers := []error{&extension.OutageError{Service: "Docker", Provider: "docker"}, extension.ErrSandboxUnavailable}
	r.e.OnRun = func(ctx context.Context, req extension.RunRequest) (extension.RunHandle, error) {
		if err := req.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		for range 2 {
			_, _ = req.Context.Container.Launch(ctx, extension.SandboxNeeds{}, extension.SandboxLaunch{Argv: []string{"x"}})
		}
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed, Summary: "no container"}}}, nil
	}
	r.options.Container = func(_ context.Context, _ runtime.AttemptState, resources extension.ResourceBroker, _ map[string]string, pin func(extension.ContainerPin) error) (runtime.ContainerBinding, error) {
		launch := func() (err error) { err, answers = answers[0], answers[1:]; return err }
		return runtime.ContainerBinding{Broker: engineContainers{pinningContainers{pin}, launch}, Resources: resources, Settle: func(r extension.Result) extension.Result { return r }}, nil
	}
	r.restart()
	work := r.work("refused", "key")
	r.run(work)
	r.free(work)
	r.noTrace()
}

// An executor that can't tell its account has the outage kept for the Work that
// met it alone. A turn that declared how it ends ends that way.
func TestOutageWithNoAccountIsTheWorksOwn(t *testing.T) {
	r := newOutageRig(t)
	r.secrets = map[string]string{"plan": "", "key": "api-key-1"}
	r.down("", true)
	one, two := r.work("one", "fixture"), r.work("two", "fixture")
	r.run(one)
	r.away(one)
	r.down("", false)
	r.run(two)
	r.free(two)
	r.away(one)
	r.after(time.Minute)
	r.run(one)
	r.free(one)
	r.noTrace()
}

// Doctor says which Work waits for what.
func TestDoctorShowsOutages(t *testing.T) {
	r := newOutageRig(t)
	check := func() runtime.Check {
		t.Helper()
		for _, c := range runtime.Diagnose(context.Background(), r.f.Store, r.f.Clock.Now(), runtime.DoctorOptions{}) {
			if c.Name == "outages" {
				return c
			}
		}
		t.Fatal("doctor makes no outages check")
		return runtime.Check{}
	}
	if c := check(); c.Status != runtime.CheckOK {
		t.Fatalf("with none: %+v", c)
	}
	r.down("plan-token-1", true)
	work := r.work("waits", "fixture")
	r.run(work)
	if c := check(); c.Status != runtime.CheckWarn || len(c.Items) != 1 || !strings.Contains(c.Items[0], string(work)) || !strings.Contains(c.Items[0], "Waiting for Anthropic to answer. Next try at ") {
		t.Fatalf("with one: %+v", c)
	}
}

// The Work's history says what it waited for and how that ended.
func TestOutageIsInTheHistory(t *testing.T) {
	r := newOutageRig(t)
	r.down("plan-token-1", true)
	one, two := r.work("one", "fixture"), r.work("two", "second")
	r.run(one)
	if _, err := r.s.Start(context.Background(), two); !errors.Is(err, runtime.ErrOutageHeld) {
		t.Fatal(err)
	}
	r.down("plan-token-1", false)
	r.after(time.Minute)
	r.run(one)
	said := func(w domain.ID) (out []string) {
		r.read(func(tx storage.Tx) error {
			out = nil
			events, err := tx.WorkEvents(w, 0, 100)
			for _, a := range events {
				if a.Event.Type != domain.EventOutageHeld && a.Event.Type != domain.EventOutageReleased {
					continue
				}
				var n runtime.OutageNotice
				if err := json.Unmarshal(a.Event.Data.Data, &n); err != nil || n.Service != "Anthropic" {
					t.Fatalf("%s says %s (%v)", a.Event.Type, a.Event.Data.Data, err)
				}
				reason, _, _ := strings.Cut(n.Reason, " Next try at")
				out = append(out, reason)
			}
			return err
		})
		return out
	}
	if got := said(one); !slices.Equal(got, []string{"Waiting for Anthropic to answer.", "Trying Anthropic again."}) {
		t.Fatalf("%q", got)
	}
	if got := said(two); !slices.Equal(got, []string{"Waiting for Anthropic to answer.", "Anthropic answers again."}) {
		t.Fatalf("%q", got)
	}
}
