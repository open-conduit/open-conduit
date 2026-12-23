package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// Work the causal limits refuse something is never left parked with nothing to
// wake it (#1166).

// parkUntil parks ref's attempt on key and a timeout a minute away.
func parkUntil(t *testing.T, f conformance.RuntimeFixture, work domain.ID, ref domain.LeaseRef, key domain.CorrelationKey, name string, resume bool) domain.Wait {
	t.Helper()
	d := f.Driver.(*waitDriver)
	state, err := d.Scheduler.InspectAttempt(context.Background(), ref.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	trigger := state.CausalTriggerID
	if trigger == "" {
		trigger = state.CurrentTriggerID
	}
	now := f.Clock.Now()
	w := domain.Wait{ID: domain.ID("wait-" + name), TimeoutTimerID: domain.ID("timeout-" + name), Match: domain.EventMatch{Keys: []domain.CorrelationKey{key}, Types: []string{"fixture.changed"}}}
	routingRead(t, f, func(tx storage.Tx) error {
		var e error
		if trigger == "" {
			x, e := tx.Execution(ref.ExecutionID)
			if e != nil {
				return e
			}
			trigger = x.TriggerID
		}
		if w.AfterSequence, e = tx.LatestSequence(); e != nil {
			return e
		}
		return tx.PutTimer(domain.Timer{ID: w.TimeoutTimerID, FireAt: now.Add(time.Minute), Event: domain.Event{
			ID: domain.ID("timeout-event-" + name), Type: "core.wait.timeout", Source: "core.timer", DeliveryID: "timeout-" + name,
			OccurredAt: now, ReceivedAt: now, WorkID: work, CausationID: trigger}}, 0)
	})
	if err = d.Wait(ref, w, resume); err != nil {
		t.Fatal(err)
	}
	return w
}

func pollOnce(t *testing.T, f conformance.RuntimeFixture) runtime.SchedulerPoll {
	t.Helper()
	d := f.Driver.(*waitDriver)
	p, err := d.Scheduler.Poll(context.Background(), d.Timers, 50)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func holdOf(t *testing.T, f conformance.RuntimeFixture, work domain.ID) (h runtime.Hold, held bool) {
	t.Helper()
	routingRead(t, f, func(tx storage.Tx) (e error) { h, held, e = runtime.HoldInTx(tx, work); return e })
	return h, held
}

func waitOf(t *testing.T, f conformance.RuntimeFixture, id domain.ID) (w domain.Wait) {
	t.Helper()
	routingRead(t, f, func(tx storage.Tx) (e error) { w, e = tx.Wait(id); return e })
	return w
}

func releaseHeld(t *testing.T, f conformance.RuntimeFixture, work domain.ID, key string) {
	t.Helper()
	d := f.Driver.(*waitDriver)
	control, err := runtime.NewControl(f.Store, f.Clock.Now, d.Router, d.Scheduler, d.Options.CausalLimits)
	if err != nil {
		t.Fatal(err)
	}
	var w domain.Work
	routingRead(t, f, func(tx storage.Tx) (e error) { w, e = tx.Work(work); return e })
	if _, err = control.ReleaseWork(context.Background(), work, w.Revision, "go on", key); err != nil {
		t.Fatal(err)
	}
}

// spend uses up what is left of root's per-minute budget but leave.
func spend(t *testing.T, f conformance.RuntimeFixture, root domain.ID, n int) {
	t.Helper()
	for i := range n {
		e := routingEvent(f, fmt.Sprintf("spend-%s-%d-%d", root, f.Clock.Now().Unix(), i), nil)
		if _, _, err := f.Driver.(*waitDriver).Causal.Derive(context.Background(), "routing-scope", root, e); err != nil {
			t.Fatal(err)
		}
	}
}

func waitsCheckOf(t *testing.T, f conformance.RuntimeFixture) runtime.Check {
	t.Helper()
	for _, c := range runtime.Diagnose(context.Background(), f.Store, f.Clock.Now(), runtime.DoctorOptions{}) {
		if c.Name == "waits" {
			return c
		}
	}
	t.Fatal("no waits check")
	return runtime.Check{}
}

func TestWorkPollsFarPastTheDepthLimit(t *testing.T) {
	for _, resume := range []bool{true, false} {
		t.Run(fmt.Sprintf("resume=%v", resume), func(t *testing.T) {
			f := waitFixture(t, "persistent", waitOptions(resume))
			work, ref, key := waitForWork(t, f, "poller", resume)
			for n := 1; n <= 100; n++ {
				w := parkUntil(t, f, work, ref, key, fmt.Sprintf("poll-%d", n), resume)
				f.Clock.Advance(time.Minute)
				pollOnce(t, f)
				if got := waitOf(t, f, w.ID); got.State != domain.WaitWoken {
					t.Fatalf("round %d: the timeout did not wake the Work: %+v", n, got)
				}
				var err error
				if ref, err = f.Driver.Start(work); err != nil {
					t.Fatalf("round %d: %v", n, err)
				}
			}
			if audits, err := f.Driver.(*waitDriver).Causal.Rejections(context.Background()); err != nil || len(audits) != 0 {
				t.Fatalf("polling was refused: %+v %v", audits, err)
			}
		})
	}
}

// A timeout adds no depth, but takes none away: what the woken attempt causes
// is as deep as it was.
func TestTimeoutKeepsTheChainsDepth(t *testing.T) {
	o := waitOptions(true)
	o.MaxDepth = 1
	f := waitFixture(t, "persistent", o)
	work, ref, key := waitForWork(t, f, "depth-kept", true)
	d := f.Driver.(*waitDriver)
	first, _, err := d.Causal.Emit(context.Background(), ref, routingEvent(f, "within", nil))
	if err != nil {
		t.Fatal(err)
	}
	requireRoute(t, d, first.Event.ID)
	parkUntil(t, f, work, ref, key, "kept", true)
	f.Clock.Advance(time.Minute)
	pollOnce(t, f)
	if ref, err = f.Driver.Start(work); err != nil {
		t.Fatal(err)
	}
	emitted, _, err := d.Causal.Emit(context.Background(), ref, routingEvent(f, "still-within", nil))
	if err != nil {
		t.Fatal(err)
	}
	for _, parent := range []domain.ID{first.Event.ID, emitted.Event.ID} {
		if _, _, err = d.Causal.Derive(context.Background(), "routing-scope", parent, routingEvent(f, "past/"+string(parent), nil)); !errors.Is(err, runtime.ErrCausalRejected) {
			t.Fatalf("an Event past the limit was accepted from %s: %v", parent, err)
		}
	}
}

func TestTimeoutPastTheRateWaitsForTheNextMinute(t *testing.T) {
	// left is what remains of the minute's budget: none refuses the timeout
	// itself, one refuses the bridge that wakes the parked attempt.
	for left := range 2 {
		t.Run(fmt.Sprintf("left=%d", left), func(t *testing.T) {
			o := waitOptions(true)
			o.PerMinute = 3
			f := waitFixture(t, "reopen", o)
			work, ref, key := waitForWork(t, f, "bursty", true)
			w := parkUntil(t, f, work, ref, key, "bursty", true)
			f.Clock.Advance(time.Minute)
			spend(t, f, "trigger/bursty", o.PerMinute-left)
			pollOnce(t, f)
			if got := waitOf(t, f, w.ID); got.State != domain.WaitActive {
				t.Fatalf("the budget did not hold the wake back: %+v", got)
			}
			if _, held := holdOf(t, f, work); held {
				t.Fatal("a limit that lifts within the minute held the Work")
			}
			if c := waitsCheckOf(t, f); c.Status != runtime.CheckOK {
				t.Fatalf("doctor calls a wake put off a minute stranded: %+v", c)
			}
			f.Driver = f.Restart()
			f.Clock.Advance(time.Minute)
			pollOnce(t, f)
			if got := waitOf(t, f, w.ID); got.State != domain.WaitWoken {
				t.Fatalf("the wake was not tried again: %+v", got)
			}
			if _, err := f.Driver.Start(work); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Work an earlier release left waiting on a timeout it had deleted goes on.
func TestTimeoutRefusedByAnEarlierReleaseIsArmedAgain(t *testing.T) {
	f := waitFixture(t, "reopen", waitOptions(true))
	work, ref, key := waitForWork(t, f, "left-waiting", true)
	w := parkUntil(t, f, work, ref, key, "left-waiting", true)
	f.Clock.Advance(time.Minute)
	routingRead(t, f, func(tx storage.Tx) error { return runtime.RefuseTimerAsBefore(tx, w.TimeoutTimerID) })
	if c := waitsCheckOf(t, f); c.Status != runtime.CheckWarn || !strings.Contains(strings.Join(c.Items, "\n"), "lost its timeout") {
		t.Fatalf("doctor missed the lost timeout: %+v", c)
	}
	pollOnce(t, f)
	pollOnce(t, f)
	if got := waitOf(t, f, w.ID); got.State != domain.WaitWoken {
		t.Fatalf("still parked: %+v", got)
	}
}

func TestRetriesAreNotStoppedByTheCausalLimits(t *testing.T) {
	fail := func(t *testing.T, f conformance.RuntimeFixture, work domain.ID) runtime.RetryState {
		t.Helper()
		d := f.Driver.(*waitDriver)
		ref, err := d.Start(work)
		if err != nil {
			t.Fatal(err)
		}
		if err = d.Fail(ref); err != nil {
			t.Fatal(err)
		}
		state, err := d.Scheduler.RetryStatus(context.Background(), work)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	t.Run("depth", func(t *testing.T) {
		o := waitOptions(false)
		o.MaxDepth, o.MaxAttempts = 1, 6
		f := waitFixture(t, "persistent", o)
		work := seedSchedulerWork(t, f, "retried")
		for range 5 {
			state := fail(t, f, work)
			f.Clock.Advance(state.EligibleAt.Sub(f.Clock.Now()))
			pollOnce(t, f)
		}
		if _, err := f.Driver.Start(work); err != nil {
			t.Fatalf("the last retry never came: %v", err)
		}
	})
	t.Run("rate", func(t *testing.T) {
		o := waitOptions(false)
		o.PerMinute = 2
		f := waitFixture(t, "reopen", o)
		work := seedSchedulerWork(t, f, "put-off")
		state := fail(t, f, work)
		f.Clock.Advance(state.EligibleAt.Sub(f.Clock.Now()))
		spend(t, f, "trigger/put-off", 2)
		p := pollOnce(t, f)
		if len(p.Timers) != 1 || !p.Timers[0].Deferred || p.Timers[0].Rejected {
			t.Fatalf("the retry was not put off: %+v", p.Timers)
		}
		again, err := f.Driver.(*waitDriver).Scheduler.RetryStatus(context.Background(), work)
		if err != nil || !again.EligibleAt.After(f.Clock.Now()) {
			t.Fatalf("the Work shows a retry time in the past: %+v %v", again, err)
		}
		f.Driver = f.Restart()
		f.Clock.Advance(again.EligibleAt.Sub(f.Clock.Now()))
		pollOnce(t, f)
		if _, err = f.Driver.Start(work); err != nil {
			t.Fatalf("the retry never came: %v", err)
		}
	})
}

// dependent parks Work on another's Event, subscribed before it happens.
func dependent(t *testing.T, o conformance.RuntimeOptions) (conformance.RuntimeFixture, domain.ID, domain.Wait, domain.CorrelationKey) {
	t.Helper()
	f := waitFixture(t, "reopen", o)
	work, ref, target := waitForWork(t, f, "dependent", true)
	seedSchedulerWork(t, f, "prerequisite")
	source := domain.CorrelationKey{Source: "fixture/account", ExternalID: "prerequisite"}
	w := domain.Wait{ID: "dependency", AfterSequence: 2, Match: domain.EventMatch{Keys: []domain.CorrelationKey{target}, Types: []string{"fixture.alias"}}}
	if err := f.Driver.Wait(ref, w, true); err != nil {
		t.Fatal(err)
	}
	if err := f.Driver.(*waitDriver).Scheduler.Subscribe(context.Background(), dependencyOn(w, source, target)); err != nil {
		t.Fatal(err)
	}
	return f, work, w, source
}

func dependencyOn(w domain.Wait, source, target domain.CorrelationKey) runtime.SubscriptionRequest {
	return runtime.SubscriptionRequest{ID: "sub-" + string(w.ID), WaitID: w.ID, SourceScopeID: "routing-scope", SourceKey: source, Types: []string{"fixture.ready"}, TargetKey: target, AliasType: "fixture.alias", Label: "pr:12:merged"}
}

func reconcileOnce(t *testing.T, f conformance.RuntimeFixture) {
	t.Helper()
	if err := f.Driver.(*waitDriver).Scheduler.ReconcileSubscriptions(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
}

func TestDependencyPastTheRateIsDeliveredTheNextMinute(t *testing.T) {
	o := waitOptions(true)
	o.PerMinute = 3
	f, work, w, source := dependent(t, o)
	merged := routingEvent(f, "merged", &source)
	merged.Type = "fixture.ready"
	if err := f.Driver.Accept(merged); err != nil {
		t.Fatal(err)
	}
	spend(t, f, merged.ID, o.PerMinute)
	for range 3 {
		reconcileOnce(t, f)
	}
	if got := waitOf(t, f, w.ID); got.State != domain.WaitActive {
		t.Fatalf("the budget did not hold the dependency back: %+v", got)
	}
	f.Driver = f.Restart()
	f.Clock.Advance(time.Minute)
	reconcileOnce(t, f)
	if got := waitOf(t, f, w.ID); got.State != domain.WaitWoken {
		t.Fatalf("the merge was dropped: %+v", got)
	}
	if _, err := f.Driver.Start(work); err != nil {
		t.Fatal(err)
	}
}

func TestDependencyPastTheDepthHoldsTheWork(t *testing.T) {
	o := waitOptions(true)
	o.MaxDepth = 1
	f, work, w, source := dependent(t, o)
	merged := routingEvent(f, "merged", &source)
	merged.Type, merged.CausationID = "fixture.ready", "trigger/prerequisite"
	if _, _, err := f.Driver.(*waitDriver).Causal.Derive(context.Background(), "routing-scope", merged.CausationID, merged); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, f)
	if h, held := holdOf(t, f, work); !held || !strings.Contains(h.Reason, "depth_limit") || !strings.Contains(h.Reason, "release") {
		t.Fatalf("held %v: %+v", held, h)
	}
	reconcileOnce(t, f)
	f.Driver = f.Restart()
	releaseHeld(t, f, work, "past-depth")
	reconcileOnce(t, f)
	if got := waitOf(t, f, w.ID); got.State != domain.WaitWoken {
		t.Fatalf("the release did not deliver the merge: %+v", got)
	}
	if _, err := f.Driver.Start(work); err != nil {
		t.Fatal(err)
	}
}

func TestHandoffContinuationSurvivesTheCausalLimits(t *testing.T) {
	for _, limit := range []string{"rate", "depth"} {
		t.Run(limit, func(t *testing.T) {
			ctx := context.Background()
			o := waitOptions(false)
			o.MaxDepth, o.PerMinute = 1, 2
			f := waitFixture(t, "reopen", o)
			work := seedSchedulerWork(t, f, "handed")
			d := f.Driver.(*waitDriver)
			options := d.Options
			options.AutoContinueHandoff = true
			s, err := runtime.NewScheduler(f.Store, f.Clock.Now, d.Router, options)
			if err != nil {
				t.Fatal(err)
			}
			d.Scheduler = s
			handOff := func() {
				t.Helper()
				a, err := s.Start(ctx, work)
				if err != nil {
					t.Fatal(err)
				}
				if err = s.Handoff(ctx, a.Lease, domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "more to do"}); err != nil {
					t.Fatal(err)
				}
			}
			if limit == "rate" {
				spend(t, f, "trigger/handed", 2)
				handOff()
				if _, err = s.Start(ctx, work); err == nil {
					t.Fatal("the budget did not hold the continuation back")
				}
				f.Clock.Advance(time.Minute)
				pollOnce(t, f)
			} else {
				handOff()
				handOff() // the second continuation is past the limit
				if h, held := holdOf(t, f, work); !held || !strings.Contains(h.Reason, "depth_limit") {
					t.Fatalf("held %v: %+v", held, h)
				}
				releaseHeld(t, f, work, "handed")
				pollOnce(t, f)
			}
			if _, err = s.Start(ctx, work); err != nil {
				t.Fatalf("the Work was never carried on: %v", err)
			}
		})
	}
}

func TestDependencyInstalledDuringAConfigApply(t *testing.T) {
	ctx := context.Background()
	f := waitFixture(t, "reopen", waitOptions(true))
	_, ref, target := waitForWork(t, f, "installer", true)
	source := domain.CorrelationKey{Source: "fixture/foreign", ExternalID: "prerequisite"}
	routingRead(t, f, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "source-scope", Name: "source"}, 0); err != nil {
			return err
		}
		return tx.PutWork(domain.Work{ID: "foreign", Kind: "fixture.work", ScopeID: "source-scope", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{source}}, 0)
	})
	w := domain.Wait{ID: "installing", AfterSequence: 1, Match: domain.EventMatch{Keys: []domain.CorrelationKey{target}, Types: []string{"fixture.alias"}}}
	if err := f.Driver.Wait(ref, w, true); err != nil {
		t.Fatal(err)
	}
	request := dependencyOn(w, source, target)
	request.SourceScopeID = "source-scope"
	routingRead(t, f, func(tx storage.Tx) error { return runtime.PutPendingSubscriptions(tx, w.ID, request) })
	d := f.Driver.(*waitDriver)
	options, applying := d.Options, true
	options.AuthorizeAlias = func(ctx context.Context, _ runtime.AliasAuthorization) error {
		if !applying {
			return nil
		}
		applying = false
		return f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
			s, err := tx.Scope("source-scope")
			if err != nil {
				return err
			}
			s.Name = "applied"
			return tx.PutScope(s, s.Revision)
		})
	}
	s, err := runtime.NewScheduler(f.Store, f.Clock.Now, d.Router, options)
	if err != nil {
		t.Fatal(err)
	}
	merged := routingEvent(f, "merged", &source)
	merged.Type = "fixture.ready"
	if _, _, err = d.Ingress.Accept(ctx, "source-scope", merged); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = s.ReconcileSubscriptions(ctx, 10); err != nil {
			t.Fatal(err)
		}
	}
	if applying {
		t.Fatal("the scope never changed")
	}
	if got := waitOf(t, f, w.ID); got.State != domain.WaitWoken {
		t.Fatalf("the dependency was dropped: %+v", got)
	}
}

// A dependency that can never be installed says so: the Work is held when
// nothing else can wake it, and a release tries it again.
func TestRefusedDependencyIsShown(t *testing.T) {
	for _, other := range []bool{false, true} {
		t.Run(fmt.Sprintf("other=%v", other), func(t *testing.T) {
			ctx := context.Background()
			f := waitFixture(t, "reopen", waitOptions(true))
			work, ref, target := waitForWork(t, f, "refused", true)
			source := domain.CorrelationKey{Source: "fixture/account", ExternalID: "nobody"}
			w := domain.Wait{ID: "refused", AfterSequence: 1, Match: domain.EventMatch{Keys: []domain.CorrelationKey{target}, Types: []string{"fixture.alias"}}}
			if other {
				w.Match.Types = append(w.Match.Types, "fixture.changed")
			}
			if err := f.Driver.Wait(ref, w, true); err != nil {
				t.Fatal(err)
			}
			request := dependencyOn(w, source, target)
			request.SourceScopeID = "source-scope"
			routingRead(t, f, func(tx storage.Tx) error {
				if err := tx.PutScope(domain.Scope{ID: "source-scope", Name: "source"}, 0); err != nil {
					return err
				}
				return runtime.PutPendingSubscriptions(tx, w.ID, request)
			})
			reconcileOnce(t, f)
			h, held := holdOf(t, f, work)
			if held == other {
				t.Fatalf("held %v with another way to wake %v", held, other)
			}
			if other {
				if c := waitsCheckOf(t, f); c.Status != runtime.CheckWarn || !strings.Contains(strings.Join(c.Items, "\n"), "pr:12:merged (unauthorized)") {
					t.Fatalf("doctor does not show the refusal: %+v", c)
				}
				recorded := false
				routingRead(t, f, func(tx storage.Tx) error {
					all, err := tx.Events(0, 0)
					for _, a := range all {
						recorded = recorded || a.Event.Type == "core.wait.dependency_refused" && a.Event.WorkID == work
					}
					return err
				})
				if !recorded {
					t.Fatal("the refusal is not in the Work's history")
				}
				return
			}
			if !strings.Contains(h.Reason, "pr:12:merged (unauthorized)") {
				t.Fatalf("hold does not say what was refused: %+v", h)
			}
			d := f.Driver.(*waitDriver)
			options := d.Options
			options.AuthorizeAlias = func(context.Context, runtime.AliasAuthorization) error { return nil }
			s, err := runtime.NewScheduler(f.Store, f.Clock.Now, d.Router, options)
			if err != nil {
				t.Fatal(err)
			}
			d.Scheduler = s
			releaseHeld(t, f, work, "authorized")
			ready := routingEvent(f, "ready", &source)
			ready.Type = "fixture.ready"
			if _, _, err = d.Ingress.Accept(ctx, "source-scope", ready); err != nil {
				t.Fatal(err)
			}
			reconcileOnce(t, f)
			if got := waitOf(t, f, w.ID); got.State != domain.WaitWoken {
				t.Fatalf("the release did not install the dependency: %+v", got)
			}
		})
	}
}

func TestDoctorFindsAWaitNothingCanWake(t *testing.T) {
	f := waitFixture(t, "reopen", waitOptions(true))
	work, ref, key := waitForWork(t, f, "stuck", true)
	w := parkUntil(t, f, work, ref, key, "stuck", true)
	request := dependencyOn(w, domain.CorrelationKey{Source: "fixture/account", ExternalID: "nobody"}, key)
	request.AliasType, request.SourceScopeID = "fixture.changed", ""
	routingRead(t, f, func(tx storage.Tx) error { return runtime.PutPendingSubscriptions(tx, w.ID, request) })
	if c := waitsCheckOf(t, f); c.Status != runtime.CheckOK {
		t.Fatalf("a wait with a timeout and a dependency to come is not stranded: %+v", c)
	}
	reconcileOnce(t, f)
	if _, held := holdOf(t, f, work); held {
		t.Fatal("a wait its timeout still wakes was held")
	}
	routingRead(t, f, func(tx storage.Tx) error { return runtime.RefuseTimerAsBefore(tx, w.TimeoutTimerID) })
	c := waitsCheckOf(t, f)
	if c.Status != runtime.CheckWarn || c.Code != "stranded" || len(c.Items) != 1 || !strings.Contains(c.Items[0], string(work)) || !strings.Contains(c.Items[0], "no timer, dependency or correlation") {
		t.Fatalf("doctor missed a wait nothing can wake: %+v", c)
	}
}
