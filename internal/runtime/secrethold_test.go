package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// secretRig is a limitRig whose bindings each need the secret their config
// names. One with no value isn't stored; one in fails doesn't resolve for that
// reason instead.
type secretRig struct {
	*limitRig
	stored map[string]string
	fails  map[string]error
	// asked counts the resolutions.
	asked int
}

func newSecretRig(t *testing.T) *secretRig {
	r := &secretRig{limitRig: newLimitRig(t), stored: map[string]string{}, fails: map[string]error{}}
	r.options.Secrets = func(_ context.Context, state runtime.AttemptState) (map[string]string, error) {
		r.asked++
		var c limitedConfig
		_ = json.Unmarshal(state.Binding.Config.Data, &c)
		out := map[string]string{}
		for _, name := range strings.Split(c.Secret, ",") {
			if err := r.fails[name]; err != nil {
				return nil, err
			}
			if r.stored[name] == "" {
				return nil, &runtime.MissingSecretError{Name: name}
			}
			out[name] = r.stored[name]
		}
		return out, nil
	}
	r.restart()
	return r
}

// store is what PUT /v1/secrets/{name} does.
func (r *secretRig) store(name string) []domain.ID {
	r.t.Helper()
	r.stored[name] = "value-of-" + name
	r.s.RecheckLimitsNow()
	return r.recheck()
}

// waits requires work to be held for the secret name with all it was sent, and
// no run of it to have failed.
func (r *secretRig) waits(work domain.ID, name string) runtime.Hold {
	r.t.Helper()
	h, held := r.hold(work)
	if !held || h.Kind != runtime.HoldKindSecret || h.Secret == nil || h.Secret.Name != name || h.Reason != "Waiting for the secret `"+name+"` to be stored." {
		r.t.Fatalf("%s: hold %+v (%v), want one for the secret %s", work, h, held, name)
	}
	r.read(func(tx storage.Tx) error {
		w, err := tx.Work(work)
		if err != nil {
			return err
		}
		if in, err := runtime.PendingInputsInTx(tx, work); err != nil || len(in) == 0 || w.State != domain.WorkReady {
			r.t.Fatalf("%s is %s with input %v (%v), want ready with what it was sent", work, w.State, in, err)
		}
		if _, failed, err := runtime.RetryStateInTx(tx, work); err != nil || failed {
			r.t.Fatalf("%s spent a retry (%v)", work, err)
		}
		xs, err := tx.ListExecutions(work)
		for _, x := range xs {
			if x.State == domain.ExecutionFailed {
				r.t.Fatalf("%s has a failed attempt: %+v", work, x)
			}
		}
		return err
	})
	if _, err := r.s.Claim(context.Background(), work); !errors.Is(err, runtime.ErrWorkHeld) {
		r.t.Fatalf("held %s was claimed: %v", work, err)
	}
	return h
}

func (r *secretRig) refused(work domain.ID) {
	r.t.Helper()
	if _, err := r.s.Start(context.Background(), work); !errors.Is(err, runtime.ErrSecretHeld) || !errors.Is(err, runtime.ErrWorkHeld) {
		r.t.Fatalf("%s started with no secret: %v", work, err)
	}
}

func (r *secretRig) read1(work domain.ID) {
	r.t.Helper()
	r.run(work)
	if got, want := r.e.inputs[work], domain.ID("trigger/"+strings.TrimPrefix(string(work), "work/")); !slices.Equal(got, []domain.ID{want}) {
		r.t.Fatalf("%s read %v, want what it was created with, %s, once", work, got, want)
	}
}

// Work whose binding needs a secret that isn't stored waits for that one, and
// storing it starts that Work and no other. Work that needs neither runs.
func TestMissingSecretHoldsItsWork(t *testing.T) {
	r := newSecretRig(t)
	r.bindings(map[string]string{"fixture": `{"secret":"plan"}`, "second": `{"secret":"plan"}`, "light": `{"secret":"other"}`, "key": `{"secret":"key"}`})
	r.stored["other"] = "there"
	one, same, two, free := r.work("one", "fixture"), r.work("same", "second"), r.work("two", "key"), r.work("free", "light")
	r.refused(one)
	r.refused(same)
	r.refused(two)
	r.run(free)
	r.waits(one, "plan")
	r.waits(two, "key")
	if ended := r.store("plan"); len(ended) != 2 || !slices.Contains(ended, one) || !slices.Contains(ended, same) {
		t.Fatalf("storing plan started %v, want %s and %s", ended, one, same)
	}
	r.read1(one)
	r.read1(same)
	r.waits(two, "key")
	if ended := r.store("key"); !slices.Equal(ended, []domain.ID{two}) {
		t.Fatalf("storing key started %v, want %s", ended, two)
	}
	r.read1(two)
}

// Any other failure to resolve one fails the attempt, which is retried, as
// before: the provider refused it, or didn't answer.
func TestAnotherSecretFailureIsAFailure(t *testing.T) {
	for _, why := range []string{"denied", "timeout"} {
		t.Run(why, func(t *testing.T) {
			r := newSecretRig(t)
			r.fails["plan"] = errors.New("secret unavailable: " + why)
			work := r.work("one", "fixture")
			if _, err := r.s.Start(context.Background(), work); !errors.Is(err, runtime.ErrSecretUnavailable) || errors.Is(err, runtime.ErrWorkHeld) {
				t.Fatalf("started: %v", err)
			}
			r.free(work)
			r.read(func(tx storage.Tx) error {
				state, failed, err := runtime.RetryStateInTx(tx, work)
				if err == nil && (!failed || state.FailureCount != 1 || state.EligibleAt.IsZero()) {
					t.Fatalf("retry %+v (%v), want one due", state, failed)
				}
				xs, _ := tx.ListExecutions(work)
				if len(xs) != 1 || domain.FailureReason(xs[0].Outcome) != domain.FailureSecret {
					t.Fatalf("attempts %+v, want one failed on the secret", xs)
				}
				return err
			})
		})
	}
}

// A value put there some other way is found within a minute, with one look for
// all the Work that needs it. A provider that can't be asked meanwhile, as just
// after a restart, ends nothing; nor does the next secret missing in its place,
// which the hold then names.
func TestSecretHoldIsCheckedAgain(t *testing.T) {
	r := newSecretRig(t)
	r.bindings(map[string]string{"fixture": `{"secret":"plan,key"}`, "second": `{"secret":"plan,key"}`, "light": `{"secret":"plan,key"}`, "key": `{"secret":"key"}`})
	one, more := r.work("one", "fixture"), r.work("more", "fixture")
	r.refused(one)
	r.refused(more)
	r.recheck()
	if r.s.LimitsDue() {
		t.Fatal("looked for again at once")
	}
	r.f.Clock.Advance(time.Minute)
	if !r.s.LimitsDue() {
		t.Fatal("not looked for again after a minute")
	}
	r.asked = 0
	first := r.waits(one, "plan")
	if ended := r.recheck(); len(ended) != 0 || r.asked != 1 {
		t.Fatalf("a look with nothing stored started %v and asked %d times, want once for both", ended, r.asked)
	}
	if h := r.waits(one, "plan"); h.EventID != first.EventID {
		t.Fatalf("held anew with nothing changed: %+v", h)
	}

	r.restart()
	if !r.s.LimitsDue() {
		t.Fatal("a new daemon doesn't look at once")
	}
	r.fails["plan"] = errors.New("secret unavailable: provider_unavailable")
	if ended := r.recheck(); len(ended) != 0 {
		t.Fatalf("a provider that can't be asked started %v", ended)
	}
	r.waits(one, "plan")
	delete(r.fails, "plan")

	r.stored["plan"] = "put there by hand"
	r.f.Clock.Advance(time.Minute)
	if ended := r.recheck(); len(ended) != 0 {
		t.Fatalf("started %v with key still missing", ended)
	}
	r.waits(one, "key")
	r.stored["key"] = "and this"
	r.f.Clock.Advance(time.Minute)
	if ended := r.recheck(); len(ended) != 2 {
		t.Fatalf("started %v, want both", ended)
	}
	r.read1(one)
	r.read1(more)
	if r.recheck(); r.s.LimitsDue() {
		t.Fatal("still looking with nothing held")
	}
}

// A secret stored while the holds are being read is looked for at once, not
// forgotten by the pass that read them: no Timer would end the hold.
func TestASecretStoredDuringALookIsNotMissed(t *testing.T) {
	r := newSecretRig(t)
	var during func()
	s, err := runtime.NewScheduler(r.f.Store, func() time.Time {
		if f := during; f != nil {
			during = nil
			f()
		}
		return r.f.Clock.Now()
	}, r.f.Driver.(*schedulerDriver).Router, r.options)
	if err != nil {
		t.Fatal(err)
	}
	during = s.RecheckLimitsNow
	if _, err := s.RecheckLimits(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !s.LimitsDue() {
		t.Fatal("the look asked for during a pass was dropped")
	}
	if _, err := s.RecheckLimits(context.Background()); err != nil || s.LimitsDue() {
		t.Fatalf("control: due again with nothing held (%v)", err)
	}
}

// An operator's release tries the Work at once, and it is held again. Their own
// hold takes the place of this one and outlives the secret, moving the Work
// starts it where nothing is missing, and cancelling ends it.
func TestSecretHoldUnderAnOperator(t *testing.T) {
	ctx := context.Background()
	r := newSecretRig(t)
	r.stored["key"] = "there"
	tried, mine, moved, gone := r.work("tried", "fixture"), r.work("mine", "fixture"), r.work("moved", "fixture"), r.work("gone", "fixture")
	for _, w := range []domain.ID{tried, mine, moved, gone} {
		r.refused(w)
	}
	first := r.waits(tried, "plan")
	if _, err := r.control.ReleaseWork(ctx, tried, r.revision(tried), "now", "release"); err != nil {
		t.Fatal(err)
	}
	r.free(tried)
	r.refused(tried)
	if h := r.waits(tried, "plan"); h.EventID == first.EventID {
		t.Fatal("the hold wasn't placed again")
	}
	if _, err := r.control.HoldWork(ctx, mine, r.revision(mine), "mine", "hold"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.control.Rebind(ctx, moved, r.revision(moved), "key", "", "move"); err != nil {
		t.Fatal(err)
	}
	r.free(moved)
	r.read1(moved)
	if err := r.s.Cancel(ctx, gone); err != nil {
		t.Fatal(err)
	}
	if ended := r.store("plan"); !slices.Equal(ended, []domain.ID{tried}) {
		t.Fatalf("started %v, want only %s", ended, tried)
	}
	r.read1(tried)
	if h, held := r.hold(mine); !held || h.Kind != "" || h.Reason != "mine" {
		t.Fatalf("the operator's hold is %+v (%v)", h, held)
	}
}

// Work woken from a wait with its secret gone is parked again, and resumes in
// the same attempt on what woke it once the secret is stored.
func TestMissingSecretParksAResumeAgain(t *testing.T) {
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
	resumed, err := d.Scheduler.Start(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	if err = runtime.HoldForSecret(ctx, d.Scheduler, resumed.Lease, "plan"); err != nil {
		t.Fatal(err)
	}
	routingRead(t, f, func(tx storage.Tx) error {
		x, e := tx.Execution(attempt.Lease.ExecutionID)
		if e != nil {
			return e
		}
		h, held, e := runtime.HoldInTx(tx, work)
		if x.State != domain.ExecutionParked || !held || h.Kind != runtime.HoldKindSecret {
			t.Fatalf("the attempt is %s, held %+v", x.State, h)
		}
		return e
	})
	d.Scheduler.RecheckLimitsNow()
	if ended, err := d.Scheduler.RecheckLimits(ctx); err != nil || len(ended) != 1 {
		t.Fatalf("started %v (%v)", ended, err)
	}
	again, err := d.Scheduler.Start(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	if again.Lease.ExecutionID != attempt.Lease.ExecutionID || again.Request.Trigger.ID != "woken-wake" {
		t.Fatalf("started %s on %s, want %s resumed on what woke it", again.Lease.ExecutionID, again.Request.Trigger.ID, attempt.Lease.ExecutionID)
	}
}

// A run that was going when the daemon restarted isn't held for a secret gone
// since: it is left to be adopted, as for any other lookup.
func TestMissingSecretLeavesARunningAttempt(t *testing.T) {
	f := newAdoptionFixture(t, domain.FailureSecret)
	f.options.Secrets = func(context.Context, runtime.AttemptState) (map[string]string, error) {
		if f.down {
			return nil, &runtime.MissingSecretError{Name: "plan"}
		}
		return map[string]string{}, nil
	}
	work := seedSchedulerWork(t, f.RuntimeFixture, "going")
	first, err := newTestScheduler(t, f.RuntimeFixture, f.options).Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	f.Clock.Advance(time.Minute)
	f.down = true
	var pending *runtime.AdoptionPendingError
	if _, _, errs := f.recover(t, newTestScheduler(t, f.RuntimeFixture, f.options)); len(errs) != 1 || !errors.As(errs[0], &pending) || pending.Missing != domain.FailureSecret {
		t.Fatalf("the recovery: %v, want the adoption pending on the secret", errs)
	}
	routingRead(t, f.RuntimeFixture, func(tx storage.Tx) error {
		x, err := tx.Execution(first.Lease.ExecutionID)
		if err != nil {
			return err
		}
		if _, held, err := runtime.HoldInTx(tx, work); err != nil || held || x.State != domain.ExecutionRunning {
			t.Fatalf("the run is %s, its Work held %v (%v)", x.State, held, err)
		}
		return nil
	})
}

// Its history says what held it and what ended that, and doctor lists it, all by
// the secret's name.
func TestSecretHoldIsOnRecord(t *testing.T) {
	r := newSecretRig(t)
	check := func() runtime.Check {
		for _, c := range runtime.Diagnose(context.Background(), r.f.Store, r.f.Clock.Now(), runtime.DoctorOptions{}) {
			if c.Name == "missing_secrets" {
				return c
			}
		}
		t.Fatal("doctor makes no missing_secrets check")
		return runtime.Check{}
	}
	if c := check(); c.Status != runtime.CheckOK {
		t.Fatalf("doctor with nothing held: %+v", c)
	}
	work := r.work("one", "fixture")
	r.refused(work)
	if c := check(); c.Status != runtime.CheckWarn || !slices.Equal(c.Items, []string{"work/one: Waiting for the secret `plan` to be stored."}) {
		t.Fatalf("doctor on the hold: %+v", c)
	}
	r.store("plan")
	var got []string
	r.read(func(tx storage.Tx) error {
		got = nil
		events, err := tx.WorkEvents(work, 0, 0)
		for _, a := range events {
			if !strings.HasPrefix(a.Event.Type, "core.secret.") {
				continue
			}
			var n runtime.SecretNotice
			if err := json.Unmarshal(a.Event.Data.Data, &n); err != nil || n.Secret != "plan" || n.Reason == "" || !a.Routed {
				t.Fatalf("%s: %s (%v)", a.Event.Type, a.Event.Data.Data, err)
			}
			got = append(got, a.Event.Type)
		}
		return err
	})
	if !slices.Equal(got, []string{domain.EventSecretHeld, domain.EventSecretReleased}) {
		t.Fatalf("history %v", got)
	}
}
