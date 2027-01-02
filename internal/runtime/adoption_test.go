package runtime_test

import (
	"context"
	"errors"
	"fmt"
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

// adoptions are the ways an adoption can stay undecided: one of the lookups
// fails, or, with asks, they all work and the executor can't tell what to make
// of a run, because the container or sandbox it was launched in didn't answer
// (#1549) or for a reason of the executor's own (#1660), which in names
// whatever the run was launched in.
type adoption struct {
	missing string
	asks    bool
	in      string
}

func adoptions() map[string]adoption {
	all := map[string]adoption{}
	for missing := range lookups {
		all[missing] = adoption{missing: missing}
	}
	for name, a := range undecidedAdoptions {
		all["executor can't tell/"+name] = a
	}
	return all
}

var undecidedAdoptions = map[string]adoption{
	"container":           {missing: domain.FailureContainer, asks: true, in: domain.FailureContainer},
	"sandbox":             {missing: domain.FailureSandbox, asks: true, in: domain.FailureSandbox},
	"executor":            {missing: domain.FailureExecutor, asks: true},
	"executor, contained": {missing: domain.FailureExecutor, asks: true, in: domain.FailureContainer},
	"executor, sandboxed": {missing: domain.FailureExecutor, asks: true, in: domain.FailureSandbox},
}

// undecided is what an executor of the adoption a says of a run it can't
// decide about, once it has asked the run's container or sandbox.
func (a adoption) undecided(ctx context.Context, c extension.ExecutionContext) error {
	var err error
	switch a.in {
	case domain.FailureContainer:
		_, err = c.Container.Adopt(ctx, true)
	case domain.FailureSandbox:
		err = c.Sandbox.Adopt(ctx, 2)
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: no process table", extension.ErrAdoptionUnavailable)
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

// newUndecidedFixture is the adoptionFixture of one of adoptions. The
// executor's Recover is recovers, once it can tell.
func newUndecidedFixture(t *testing.T, a adoption, recovers func(context.Context, extension.RunRequest, domain.Payload) (extension.RunHandle, error)) *adoptionFixture {
	t.Helper()
	if !a.asks {
		f := newAdoptionFixture(t, a.missing)
		f.executor.OnRecover = recovers
		return f
	}
	f := newAdoptionFixture(t, domain.FailureSecret)
	f.options.Secrets = nil
	var answer error
	if a.missing != domain.FailureExecutor {
		answer = fmt.Errorf("%w: docker is slow", extension.ErrAdoptionUnavailable)
	}
	switch a.in {
	case domain.FailureContainer:
		f.options.Container = func(_ context.Context, _ runtime.AttemptState, r extension.ResourceBroker, _ map[string]string, _ func(extension.ContainerPin) error) (runtime.ContainerBinding, error) {
			return runtime.ContainerBinding{Broker: askedContainer{answer: answer}, Resources: r}, nil
		}
	case domain.FailureSandbox:
		f.options.Sandbox = func(_ context.Context, _ runtime.AttemptState, r extension.ResourceBroker, _ func(extension.SandboxPlan) error) (extension.SandboxBroker, extension.ResourceBroker, error) {
			return askedSandbox{answer}, r, nil
		}
	}
	f.executor.OnRecover = func(ctx context.Context, r extension.RunRequest, state domain.Payload) (extension.RunHandle, error) {
		if f.down {
			return nil, a.undecided(ctx, r.Context)
		}
		return recovers(ctx, r, state)
	}
	return f
}

// askedContainer and askedSandbox stand for a binding's container and sandbox,
// which answer the fixture's executor with answer.
type askedContainer struct {
	pinningContainers
	answer error
}

func (c askedContainer) Adopt(context.Context, bool) (extension.ContainerExit, error) {
	return extension.ContainerExit{}, c.answer
}

type askedSandbox struct{ answer error }

func (askedSandbox) Plan(context.Context, extension.SandboxNeeds, extension.SandboxLaunch) (extension.SandboxPlan, error) {
	return extension.SandboxPlan{}, extension.ErrSandboxUnavailable
}
func (s askedSandbox) Adopt(context.Context, int) error { return s.answer }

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

// TestRecoveryLooksUpAgain (#1425, #1549): a lookup that fails while a run is
// being recovered, or an executor that can't tell, says nothing about the run,
// so the attempt stays running and the
// next recovery adopts the same process, or takes the result of one that had
// finished. No retry is spent, nothing is stopped, and doctor names what was
// missing until then.
func TestRecoveryLooksUpAgain(t *testing.T) {
	for of, a := range adoptions() {
		missing := a.missing
		for _, finished := range []bool{false, true} {
			name := of + "/working"
			if finished {
				name = of + "/finished"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				working := make(chan struct{})
				if finished {
					close(working)
				}
				f := newUndecidedFixture(t, a, func(_ context.Context, r extension.RunRequest, state domain.Payload) (extension.RunHandle, error) {
					return &schedulerHandle{WaitFn: func(context.Context) (extension.Result, error) {
						<-working
						return extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "done while the daemon was away"}}, nil
					}}, r.PersistRecovery(state)
				})
				work := seedSchedulerWork(t, f.RuntimeFixture, "kept")
				first, err := newTestScheduler(t, f.RuntimeFixture, f.options).Start(ctx, work)
				if err != nil {
					t.Fatal(err)
				}
				id := first.Lease.ExecutionID

				// The next daemon recovers it, and can't decide.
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
				asked := 1
				if a.asks {
					asked = 2
				}
				if runs, recoveries, _, _ := f.executor.Counts(); runs != 1 || recoveries != asked {
					t.Fatalf("%d runs and %d recoveries, want one and %d", runs, recoveries, asked)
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
	for of, a := range adoptions() {
		for _, held := range []bool{false, true} {
			name := of + "/lease let go"
			if held {
				name = of + "/lease held"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				f := newUndecidedFixture(t, a, nil)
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
				asked := 0
				if a.asks {
					asked = len(waits)
				}
				if runs, recoveries, _, _ := f.executor.Counts(); runs != 1 || recoveries != asked {
					t.Fatalf("%d runs and %d recoveries, want one and %d", runs, recoveries, asked)
				}
			})
		}
	}
}

// TestARunItsHandleLostIsRecovered (#1549): a handle whose extension restarted
// under the run, and couldn't tell whether it can be adopted again, ends
// nothing. The attempt waits as one a recovery couldn't adopt does, on record
// and named by doctor, and the next recovery adopts the same run. The recovery
// is a segment of its own however many tries it takes, each time the run is
// lost. The negative case: a handle that says the run is gone ends the attempt.
func TestARunItsHandleLostIsRecovered(t *testing.T) {
	for name, a := range undecidedAdoptions {
		missing := a.missing
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			waits := 0
			// The handle asks with what its run was launched or recovered with.
			handle := func(r extension.RunRequest) *schedulerHandle {
				return &schedulerHandle{WaitFn: func(ctx context.Context) (extension.Result, error) {
					if waits++; waits <= 2 {
						return extension.Result{}, a.undecided(ctx, r.Context)
					}
					return extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "carried on"}}, nil
				}}
			}
			f := newUndecidedFixture(t, a, func(_ context.Context, r extension.RunRequest, state domain.Payload) (extension.RunHandle, error) {
				return handle(r), r.PersistRecovery(state)
			})
			f.executor.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
				return handle(r), r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)})
			}
			s := newTestScheduler(t, f.RuntimeFixture, f.options)
			held, err := s.Start(ctx, seedSchedulerWork(t, f.RuntimeFixture, "lost"))
			if err != nil {
				t.Fatal(err)
			}
			id := held.Lease.ExecutionID
			// pending checks what is on record after a try, then lets the lease go.
			pending := func(err error, tries, segments int, after time.Duration) {
				t.Helper()
				var p *runtime.AdoptionPendingError
				if !errors.As(err, &p) || p.Missing != missing || p.RetryAfter != after {
					t.Fatalf("%v, want the adoption pending on %s for %s", err, missing, after)
				}
				state, err := s.InspectAttempt(ctx, id)
				if err != nil || state.Result != nil || state.Adoption == nil || state.Adoption.Missing != missing || state.Adoption.Tries != tries || len(state.Segments) != segments {
					t.Fatalf("attempt %+v (%v), want it unended after %d tries in %d segments", state, err, tries, segments)
				}
				if c := f.leaseCheck(t); c.Code != "adoption_pending" || len(c.Items) != 1 || !strings.Contains(c.Items[0], missing) {
					t.Fatalf("doctor %+v, want the attempt and %s", c, missing)
				}
				if err = s.Release(ctx, held.Lease); err != nil {
					t.Fatal(err)
				}
			}
			recovered := func() error {
				t.Helper()
				_, launched, errs := f.recover(t, s)
				if len(errs) != 1 || launched[0].Lease.ExecutionID != id {
					t.Fatalf("recovered %+v (%v), want the same attempt", launched, errs)
				}
				held = launched[0]
				return errs[0]
			}
			segments := 1
			for range 2 {
				pending(s.Observe(ctx, held), 1, segments, 5*time.Second)
				segments++
				f.down = true
				pending(recovered(), 2, segments, 10*time.Second)
				pending(recovered(), 3, segments, 20*time.Second)
				f.down = false
				if err = recovered(); err != nil {
					t.Fatal(err)
				}
				if state, err := s.InspectAttempt(ctx, id); err != nil || state.LaunchState != "running" || state.Adoption != nil || len(state.Segments) != segments {
					t.Fatalf("attempt %+v (%v), want it running in %d segments", state, err, segments)
				}
			}
			if err = s.Observe(ctx, held); err != nil {
				t.Fatal(err)
			}
			if state, err := s.InspectAttempt(ctx, id); err != nil || state.Result == nil || state.Result.Outcome.Summary != "carried on" {
				t.Fatalf("attempt %+v (%v), want the run's own result", state, err)
			}
			if runs, _, _, _ := f.executor.Counts(); runs != 1 {
				t.Fatalf("%d runs, want the one", runs)
			}
		})
	}
	t.Run("gone", func(t *testing.T) {
		f := newAdoptionFixture(t, domain.FailureSecret)
		s := newTestScheduler(t, f.RuntimeFixture, f.options)
		a, err := s.Start(context.Background(), seedSchedulerWork(t, f.RuntimeFixture, "gone"))
		if err != nil {
			t.Fatal(err)
		}
		a.Handle = &schedulerHandle{Err: errors.Join(extension.ErrNotAdoptable, extension.ErrAdoptionUnavailable)}
		if err = s.Observe(context.Background(), a); err == nil || errors.Is(err, runtime.ErrAdoptionPending) {
			t.Fatalf("%v, want the attempt ended", err)
		}
		if state, err := s.InspectAttempt(context.Background(), a.Lease.ExecutionID); err != nil || state.Result == nil || state.Adoption != nil {
			t.Fatalf("attempt %+v (%v), want it failed", state, err)
		}
	})
}

// TestARefusedAdoptionEndsTheAttempt: the negative case. An executor that
// refuses the run ends the attempt at once and leaves it to be stopped, as
// does one that wraps what it couldn't tell in a refusal, and only a recovery
// is asked again: a launch that fails so has failed.
func TestARefusedAdoptionEndsTheAttempt(t *testing.T) {
	ended := func(t *testing.T, f *adoptionFixture, s *runtime.Scheduler, id domain.ID, err error) {
		t.Helper()
		if err == nil || errors.Is(err, runtime.ErrAdoptionPending) {
			t.Fatalf("%v, want the attempt ended", err)
		}
		state, err := s.InspectAttempt(context.Background(), id)
		if err != nil || state.Result == nil || !strings.Contains(string(state.Result.Outcome.Data.Data), domain.FailureExecutor) || state.Excluded || state.Adoption != nil {
			t.Fatalf("attempt %+v (%v), want it failed and still to be stopped", state, err)
		}
		if retry, err := s.RetryStatus(context.Background(), "work/refused"); err != nil || retry.FailureCount != 1 {
			t.Fatalf("retry %+v (%v), want one failure counted", retry, err)
		}
	}
	for name, refusal := range map[string]error{
		"refused":                       extension.ErrNotAdoptable,
		"refused for want of an answer": errors.Join(extension.ErrNotAdoptable, extension.ErrAdoptionUnavailable),
	} {
		t.Run(name, func(t *testing.T) {
			f := newUndecidedFixture(t, undecidedAdoptions["container"],
				func(context.Context, extension.RunRequest, domain.Payload) (extension.RunHandle, error) {
					return nil, refusal
				})
			s := newTestScheduler(t, f.RuntimeFixture, f.options)
			first, err := s.Start(context.Background(), seedSchedulerWork(t, f.RuntimeFixture, "refused"))
			if err != nil {
				t.Fatal(err)
			}
			f.Clock.Advance(time.Minute)
			_, _, errs := f.recover(t, s)
			if len(errs) != 1 {
				t.Fatalf("recoveries %v, want one", errs)
			}
			ended(t, f, s, first.Lease.ExecutionID, errs[0])
		})
	}
	t.Run("launch", func(t *testing.T) {
		f := newAdoptionFixture(t, domain.FailureSecret)
		f.executor.OnRun = func(context.Context, extension.RunRequest) (extension.RunHandle, error) {
			return nil, extension.ErrAdoptionUnavailable
		}
		s := newTestScheduler(t, f.RuntimeFixture, f.options)
		a, err := s.Start(context.Background(), seedSchedulerWork(t, f.RuntimeFixture, "refused"))
		ended(t, f, s, a.Lease.ExecutionID, err)
	})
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
