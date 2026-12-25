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

// lookups are the steps a launch looks something up in before its executor is
// called, by the reason an attempt without it fails for. Each step asks down
// whether it fails this time.
var lookups = map[string]func(o *runtime.SchedulerOptions, down func() bool){
	domain.FailureToolbelt: func(o *runtime.SchedulerOptions, down func() bool) {
		o.ToolbeltEndpoints = func(context.Context, domain.ID, string) (string, string, error) {
			if down() {
				return "", "", errors.New("socket unavailable")
			}
			return "unix:///fixture", "", nil
		}
	},
	domain.FailureSecret: func(o *runtime.SchedulerOptions, down func() bool) {
		o.Secrets = func(context.Context, runtime.AttemptState) (map[string]string, error) {
			if down() {
				return nil, errors.New("the provider timed out")
			}
			return map[string]string{"KEY": "value"}, nil
		}
	},
	domain.FailureResource: func(o *runtime.SchedulerOptions, down func() bool) {
		o.Resources = func(context.Context, runtime.AttemptState) (extension.ResourceBroker, error) {
			if down() {
				return nil, errors.New("the provider hasn't started")
			}
			return nil, nil
		}
	},
	domain.FailureSandbox: func(o *runtime.SchedulerOptions, down func() bool) {
		o.Sandbox = func(_ context.Context, _ runtime.AttemptState, r extension.ResourceBroker, _ func(extension.SandboxPlan) error) (extension.SandboxBroker, extension.ResourceBroker, error) {
			if down() {
				return nil, nil, errors.New("the provider hasn't started")
			}
			return nil, r, nil
		}
	},
	domain.FailureContainer: func(o *runtime.SchedulerOptions, down func() bool) {
		o.Container = func(context.Context, runtime.AttemptState, extension.ResourceBroker, map[string]string, func(extension.ContainerPin) error) (runtime.ContainerBinding, error) {
			if down() {
				return runtime.ContainerBinding{}, errors.New("docker is slow")
			}
			return runtime.ContainerBinding{}, nil
		}
	},
}

// adoptionFixture is a scheduler whose step named by missing fails while down
// says so, a turn limit of ten minutes, and the clock and timers to run it by.
type adoptionFixture struct {
	conformance.RuntimeFixture
	executor *schedulerExecutor
	options  runtime.SchedulerOptions
	timers   *runtime.Timers
	down     bool
}

func newAdoptionFixture(t *testing.T, missing string) *adoptionFixture {
	t.Helper()
	f, executor := schedulerFixture(t, "direct", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	executor.Caps.Toolbelt = extension.ToolbeltCLI
	a := &adoptionFixture{RuntimeFixture: f, executor: executor, options: schedulerDefaultOptions(f, executor)}
	belt, err := runtime.NewToolbelt(f.Store, f.Clock.Now, f.Driver.(*schedulerDriver).Router, runtime.ToolbeltOptions{})
	if err != nil {
		t.Fatal(err)
	}
	a.options.Timeout, a.options.Toolbelt = 10*time.Minute, belt
	lookups[domain.FailureToolbelt](&a.options, func() bool { return false })
	lookups[missing](&a.options, func() bool { return a.down })
	if a.timers, err = runtime.NewTimers(f.Store, f.Clock.Now, runtime.TimerOptions{}); err != nil {
		t.Fatal(err)
	}
	return a
}

// recover is one pass of a host: it launches what the pass claimed and
// returns the attempts and what their launches said.
func (a *adoptionFixture) recover(t *testing.T, s *runtime.Scheduler) (poll runtime.SchedulerPoll, launched []runtime.Attempt, errs []error) {
	t.Helper()
	poll, err := s.PollClaims(context.Background(), a.timers, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range poll.Recovered {
		r, err := s.Launch(context.Background(), r)
		launched, errs = append(launched, r), append(errs, err)
	}
	return poll, launched, errs
}

func (a *adoptionFixture) leaseCheck(t *testing.T) runtime.Check {
	t.Helper()
	for _, c := range runtime.Diagnose(context.Background(), a.Store, a.Clock.Now(), runtime.DoctorOptions{}) {
		if c.Name == "lease_recovery" {
			return c
		}
	}
	t.Fatal("no lease_recovery check")
	return runtime.Check{}
}

// TestRecoveryLooksUpAgain (#1425): a lookup that fails while a run is being
// recovered says nothing about the run, so the attempt stays running and the
// next recovery adopts the same process, or takes the result of one that had
// finished. No retry is spent, nothing is stopped, and doctor names what was
// missing until then.
func TestRecoveryLooksUpAgain(t *testing.T) {
	for missing := range lookups {
		for _, finished := range []bool{false, true} {
			name := missing + "/working"
			if finished {
				name = missing + "/finished"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				f := newAdoptionFixture(t, missing)
				work := seedSchedulerWork(t, f.RuntimeFixture, "kept")
				first, err := newTestScheduler(t, f.RuntimeFixture, f.options).Start(ctx, work)
				if err != nil {
					t.Fatal(err)
				}
				id := first.Lease.ExecutionID
				working := make(chan struct{})
				if finished {
					close(working)
				}
				f.executor.OnRecover = func(_ context.Context, r extension.RunRequest, state domain.Payload) (extension.RunHandle, error) {
					return &schedulerHandle{WaitFn: func(context.Context) (extension.Result, error) {
						<-working
						return extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "done while the daemon was away"}}, nil
					}}, r.PersistRecovery(state)
				}

				// The next daemon recovers it, and one lookup fails.
				s := newTestScheduler(t, f.RuntimeFixture, f.options)
				f.Clock.Advance(time.Minute)
				f.down = true
				_, launched, errs := f.recover(t, s)
				var pending *runtime.AdoptionPendingError
				if len(errs) != 1 || !errors.As(errs[0], &pending) || pending.Missing != missing || pending.RetryAfter != 5*time.Second {
					t.Fatalf("the recovery's launch: %v, want the adoption pending on %s for five seconds", errs, missing)
				}
				state, err := s.InspectAttempt(ctx, id)
				if err != nil || state.Result != nil || state.Adoption == nil || state.Adoption.Missing != missing || state.Adoption.Tries != 1 {
					t.Fatalf("attempt %+v (%v), want it unended and pending on %s", state, err, missing)
				}
				if c := f.leaseCheck(t); c.Code != "adoption_pending" || len(c.Items) != 1 || !strings.Contains(c.Items[0], string(id)) || !strings.Contains(c.Items[0], missing) {
					t.Fatalf("doctor %+v, want the attempt and %s", c, missing)
				}

				// The host lets its lease go, and the lookup works again.
				if err = s.Release(ctx, launched[0].Lease); err != nil {
					t.Fatal(err)
				}
				f.down = false
				poll, launched, errs := f.recover(t, s)
				if len(errs) != 1 || errs[0] != nil || launched[0].Lease.ExecutionID != id || len(poll.Stops) != 0 {
					t.Fatalf("the next recovery: %v, stops %v, want %s adopted", errs, poll.Stops, id)
				}
				if state, err = s.InspectAttempt(ctx, id); err != nil || state.LaunchState != "running" || state.Adoption != nil || len(state.Segments) != 2 {
					t.Fatalf("attempt %+v (%v), want it running, with one segment for the whole recovery", state, err)
				}
				if c := f.leaseCheck(t); c.Code != "current" {
					t.Fatalf("doctor %+v once adopted, want nothing left to say", c)
				}
				if !finished {
					close(working)
				}
				if err = s.Observe(ctx, launched[0]); err != nil {
					t.Fatal(err)
				}
				if runs, recoveries, _, _ := f.executor.Counts(); runs != 1 || recoveries != 1 {
					t.Fatalf("%d runs and %d recoveries, want one of each", runs, recoveries)
				}
				routingRead(t, f.RuntimeFixture, func(tx storage.Tx) error {
					xs, err := tx.ListExecutions(work)
					if err != nil {
						return err
					}
					w, err := tx.Work(work)
					if err != nil {
						return err
					}
					if len(xs) != 1 || xs[0].State != domain.ExecutionCompleted || xs[0].Outcome.Summary != "done while the daemon was away" || w.State != domain.WorkCompleted {
						t.Errorf("work %s with attempts %+v, want the one attempt to have completed it", w.State, xs)
					}
					if retry, ok, err := runtime.RetryStateInTx(tx, work); err != nil || ok {
						t.Errorf("retry %+v (%v), want none spent", retry, err)
					}
					return nil
				})
			})
		}
	}
}

// TestLaunchStillFailsOnALookup: the negative case. A first launch that can't
// look something up has run nothing, so its attempt fails and is retried.
func TestLaunchStillFailsOnALookup(t *testing.T) {
	for missing := range lookups {
		t.Run(missing, func(t *testing.T) {
			f := newAdoptionFixture(t, missing)
			f.down = true
			s := newTestScheduler(t, f.RuntimeFixture, f.options)
			work := seedSchedulerWork(t, f.RuntimeFixture, "fresh")
			a, err := s.Start(context.Background(), work)
			if err == nil || errors.Is(err, runtime.ErrAdoptionPending) {
				t.Fatalf("launch: %v, want it failed", err)
			}
			state, err := s.InspectAttempt(context.Background(), a.Lease.ExecutionID)
			if err != nil || state.Result == nil || !strings.Contains(string(state.Result.Outcome.Data.Data), missing) || !state.Excluded || state.Adoption != nil {
				t.Fatalf("attempt %+v (%v), want it failed as %s with nothing left to stop", state, err, missing)
			}
			if retry, err := s.RetryStatus(context.Background(), work); err != nil || retry.FailureCount != 1 {
				t.Fatalf("retry %+v (%v), want one failure counted", retry, err)
			}
			if runs, _, _, _ := f.executor.Counts(); runs != 0 {
				t.Fatalf("%d runs, want none", runs)
			}
		})
	}
}

// TestRecoveryEndsAtTheTurnsLimit: a step that never recovers is tried less
// and less often, in the one segment, until the turn's time limit ends the
// attempt and hands it to the host to stop. That holds whether the host has
// the lease when the limit falls or has let it go, so timing the attempt out
// has to recover it too.
func TestRecoveryEndsAtTheTurnsLimit(t *testing.T) {
	for missing := range lookups {
		for _, held := range []bool{false, true} {
			name := missing + "/lease let go"
			if held {
				name = missing + "/lease held"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				f := newAdoptionFixture(t, missing)
				work := seedSchedulerWork(t, f.RuntimeFixture, "gone")
				s := newTestScheduler(t, f.RuntimeFixture, f.options)
				first, err := s.Start(ctx, work)
				if err != nil {
					t.Fatal(err)
				}
				id, limit := first.Lease.ExecutionID, f.Clock.Now().Add(f.options.Timeout)
				f.Clock.Advance(time.Minute)
				f.down = true
				var waits []time.Duration
				for {
					_, launched, errs := f.recover(t, s)
					var pending *runtime.AdoptionPendingError
					if len(errs) != 1 || !errors.As(errs[0], &pending) {
						t.Fatalf("try %d: %v, want the adoption still pending", len(waits)+1, errs)
					}
					waits = append(waits, pending.RetryAfter)
					if left := limit.Sub(f.Clock.Now()); left <= pending.RetryAfter {
						if !held {
							if err = s.Release(ctx, launched[0].Lease); err != nil {
								t.Fatal(err)
							}
						}
						f.Clock.Advance(left)
						break
					}
					f.Clock.Advance(pending.RetryAfter)
					if err = s.Release(ctx, launched[0].Lease); err != nil && !errors.Is(err, storage.ErrLeaseLost) {
						t.Fatal(err)
					}
				}
				if want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, time.Minute, time.Minute}; !slices.Equal(waits[:len(want)], want) {
					t.Fatalf("waits %v, want them to grow to a lease", waits)
				}
				state, err := s.InspectAttempt(ctx, id)
				if err != nil || state.Result != nil || state.Adoption.Tries != len(waits) || len(state.Segments) != 2 {
					t.Fatalf("attempt %+v (%v) before the limit, want it unended after %d tries in one segment", state, err, len(waits))
				}

				poll, _, _ := f.recover(t, s)
				if len(poll.Recovered) != 0 {
					t.Fatalf("recovered %+v at the limit, want the turn ended", poll.Recovered)
				}
				state, err = s.InspectAttempt(ctx, id)
				if err != nil || state.Result == nil || !strings.Contains(string(state.Result.Outcome.Data.Data), domain.FailureTimeout) || state.Excluded {
					t.Fatalf("attempt %+v (%v) at the limit, want it timed out and still to be stopped", state, err)
				}
				f.Clock.Advance(runtime.StopFollowupBase)
				if poll, _, _ = f.recover(t, s); len(poll.Stops) != 1 || poll.Stops[0].ExecutionID != id || poll.Stops[0].Epoch != state.Epoch {
					t.Fatalf("stops %+v, want the host told to stop %s", poll.Stops, id)
				}
				if runs, recoveries, _, _ := f.executor.Counts(); runs != 1 || recoveries != 0 {
					t.Fatalf("%d runs and %d recoveries, want the executor asked for neither again", runs, recoveries)
				}
			})
		}
	}
}

// TestAnAgentThatCannotBeAdoptedCarriesOnAfterItsLimit: an executor that can
// be interrupted and resumed, as the agents' can, can't interrupt a run it
// never adopted. The turn still ends at its limit without spending a retry,
// and the Work carries on once the host has stopped the run.
func TestAnAgentThatCannotBeAdoptedCarriesOnAfterItsLimit(t *testing.T) {
	ctx := context.Background()
	f := newAdoptionFixture(t, domain.FailureSecret)
	f.executor.Caps.Interrupt, f.executor.Caps.Resume = true, true
	f.executor.OnInterrupt = func(context.Context, domain.ID) error { return errors.New("unknown execution") }
	work := seedSchedulerWork(t, f.RuntimeFixture, "agent")
	s := newTestScheduler(t, f.RuntimeFixture, f.options)
	first, err := s.Start(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	f.Clock.Advance(f.options.Timeout - time.Second)
	f.down = true
	if _, _, errs := f.recover(t, s); len(errs) != 1 || !errors.Is(errs[0], runtime.ErrAdoptionPending) {
		t.Fatalf("recovery: %v, want the adoption pending", errs)
	}
	f.Clock.Advance(time.Second)
	f.recover(t, s)
	state, err := s.InspectAttempt(ctx, first.Lease.ExecutionID)
	if err != nil || state.LaunchState != runtime.RoutedTurnLimit || state.Excluded {
		t.Fatalf("attempt %+v (%v), want its turn ended at the limit and still to be stopped", state, err)
	}
	f.down = false
	if _, err = s.Claim(ctx, work); !errors.Is(err, runtime.ErrResourceHeld) {
		t.Fatalf("the next start: %v, want it held until the run is stopped", err)
	}
	f.Clock.Advance(runtime.StopFollowupBase)
	poll, _, _ := f.recover(t, s)
	if len(poll.Stops) != 1 {
		t.Fatalf("stops %+v, want the run's", poll.Stops)
	}
	if err = s.ConfirmStopped(ctx, poll.Stops[0].ExecutionID, poll.Stops[0].Epoch); err != nil {
		t.Fatal(err)
	}
	next, err := s.Start(ctx, work)
	if err != nil || next.Lease.ExecutionID == first.Lease.ExecutionID {
		t.Fatalf("the Work's next start: %+v %v, want a new attempt", next.Lease, err)
	}
	routingRead(t, f.RuntimeFixture, func(tx storage.Tx) error {
		if retry, ok, err := runtime.RetryStateInTx(tx, work); err != nil || ok {
			t.Errorf("retry %+v (%v), want none spent", retry, err)
		}
		return nil
	})
}
