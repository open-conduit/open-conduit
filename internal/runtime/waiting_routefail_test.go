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

// Route failures on waiting Work (#1393, #1686): the Event is set aside,
// holding nothing else up, and the Wait is judged on it only once its route has
// said whether it is input.

var errRouteBusy = errors.New("extension restarting")

// failsFor fails the route the given number of times for each named Event.
func failsFor(times map[domain.ID]int) func(domain.ID) error {
	return func(id domain.ID) error {
		if times[id] == 0 {
			return nil
		}
		times[id]--
		return errRouteBusy
	}
}

const always = 1 << 30

// lateWork is Work on the key "thread" whose route skips "skipped/" Events, only
// attaches "attached/" ones, wakes the Work for "person/" ones and passes the
// rest on, once it has stopped failing (lateRoute).
type lateWork struct {
	t      *testing.T
	f      conformance.RuntimeFixture
	driver *schedulerDriver
	key    domain.CorrelationKey
	lease  domain.LeaseRef
	waits  int
	// resumes parks each attempt to be resumed, rather than ending it.
	resumes bool
}

const lateWorkID domain.ID = "work/thread"

func newLateWork(t *testing.T, fails func(domain.ID) error) *lateWork {
	t.Helper()
	return startLateWork(t, "reopen", routingOptions(lateRoute(t, fails), "queue"))
}

func lateRoute(t *testing.T, fails func(domain.ID) error) extension.RouteHandler {
	return routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		id := string(in.Event.Event.ID)
		if err := fails(in.Event.Event.ID); err != nil {
			return extension.RouteDecision{}, err
		}
		if in.Event.Disposition != "" || in.Event.RoutedWorkID != "" {
			t.Errorf("the route was told how %s stands: %+v", id, in.Event)
		}
		d, err := routingDecision(in)
		switch {
		case strings.HasPrefix(id, "skipped/"):
			return extension.Skip("not for this work"), nil
		case strings.HasPrefix(id, "attached/"):
			d.Deliver = extension.DeliverNone
		case strings.HasPrefix(id, "person/"):
			d.Wake = true
		}
		return d, err
	})
}

func startLateWork(t *testing.T, mode string, o conformance.RuntimeOptions) *lateWork {
	t.Helper()
	f, _ := schedulerFixture(t, mode, o)
	w := &lateWork{t: t, f: f, driver: f.Driver.(*schedulerDriver), key: domain.CorrelationKey{Source: "fixture/account", ExternalID: "thread"}, resumes: o.Capabilities.Resume}
	seedSchedulerWork(t, f, "thread")
	w.start()
	return w
}

func (w *lateWork) read(fn func(storage.Tx) error) { w.t.Helper(); routingRead(w.t, w.f, fn) }

// start runs the Work's next turn and is what it reads.
func (w *lateWork) start() (inputs []domain.ID) {
	w.t.Helper()
	a, err := w.driver.Scheduler.Start(context.Background(), lateWorkID)
	if err != nil {
		w.t.Fatal(err)
	}
	w.lease = a.Lease
	for _, e := range a.Request.Inputs {
		inputs = append(inputs, e.ID)
	}
	return inputs
}

// park ends the turn waiting for types from now on, for an hour when timeout.
func (w *lateWork) park(timeout bool, types ...string) domain.ID {
	w.t.Helper()
	return w.parkAfter(w.latest(), timeout, types...)
}

// latest is the sequence of the last Event accepted.
func (w *lateWork) latest() (seq uint64) {
	w.t.Helper()
	w.read(func(tx storage.Tx) (err error) { seq, err = tx.LatestSequence(); return err })
	return seq
}

// parkAfter is park for a turn that saw nothing accepted after seq.
func (w *lateWork) parkAfter(seq uint64, timeout bool, types ...string) domain.ID {
	w.t.Helper()
	w.waits++
	wait := domain.Wait{ID: domain.ID("wait/" + string(rune('0'+w.waits))), AfterSequence: seq, Match: domain.EventMatch{Keys: []domain.CorrelationKey{w.key}, Types: types}}
	w.read(func(tx storage.Tx) error {
		if !timeout {
			return nil
		}
		x, err := tx.Execution(w.lease.ExecutionID)
		if err != nil {
			return err
		}
		e := routingEvent(w.f, "timeout", nil)
		e.Type, e.Source, e.WorkID, e.CausationID = "core.wait.timeout", "core.timer", lateWorkID, x.TriggerID
		wait.TimeoutTimerID = "timeout"
		return tx.PutTimer(domain.Timer{ID: "timeout", FireAt: w.f.Clock.Now().Add(time.Hour), Event: e}, 0)
	})
	if err := w.driver.Scheduler.Wait(context.Background(), w.lease, wait, w.resumes); err != nil {
		w.t.Fatal(err)
	}
	return wait.ID
}

// accept takes in id for the Work: news of its own children or resources when
// typ is that, else an Event on its key.
func (w *lateWork) accept(id, typ string) {
	w.t.Helper()
	e := routingEvent(w.f, id, &w.key)
	e.Type = typ
	if domain.IsChildNews(typ) || typ == domain.TypeResourceSettled {
		e.Source, e.WorkID = domain.LineageSource, lateWorkID
	}
	if err := w.driver.Accept(e); err != nil {
		w.t.Fatal(err)
	}
}

// fail routes id, whose route fails for the attempt'th time.
func (w *lateWork) fail(id domain.ID, attempt int) *runtime.RouteError {
	w.t.Helper()
	var re *runtime.RouteError
	if err := w.driver.Route(id); !errors.As(err, &re) || !errors.Is(err, errRouteBusy) || re.Backoff || re.Attempts != attempt || re.WorkID != lateWorkID || re.Route != "default" {
		w.t.Fatalf("failure %d of %s's route: %+v", attempt, id, err)
	}
	return re
}

func (w *lateWork) event(id domain.ID) (a domain.AcceptedEvent) {
	w.t.Helper()
	w.read(func(tx storage.Tx) (err error) { a, err = tx.Event(id); return err })
	return a
}

// unanswered checks that id is set aside: no input, and in the Work's history.
func (w *lateWork) unanswered(id domain.ID) {
	w.t.Helper()
	if a := w.event(id); a.Routed || a.Disposition != storage.DispositionUnanswered || a.RoutedWorkID != lateWorkID || !w.history(id) || slices.Contains(w.queued(), id) {
		w.t.Fatalf("%s is not set aside: %+v, queued %v", id, a, w.queued())
	}
}

func (w *lateWork) history(id domain.ID) bool {
	w.t.Helper()
	var found bool
	w.read(func(tx storage.Tx) error {
		events, err := tx.WorkEvents(lateWorkID, 0, 0)
		found = slices.ContainsFunc(events, func(a domain.AcceptedEvent) bool { return a.Event.ID == id })
		return err
	})
	return found
}

func (w *lateWork) queued() (ids []domain.ID) {
	w.t.Helper()
	inputs, err := w.driver.Router.PendingInputs(context.Background(), lateWorkID)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, in := range inputs {
		ids = append(ids, in.EventID)
	}
	return ids
}

// wokenBy checks what woke wait, "" for nothing, once every pass has run.
func (w *lateWork) wokenBy(wait, want domain.ID) {
	w.t.Helper()
	if err := w.driver.Scheduler.Wake(context.Background(), wait); err != nil {
		w.t.Fatal(err)
	}
	var got domain.Wait
	w.read(func(tx storage.Tx) (err error) { got, err = tx.Wait(wait); return err })
	if got.WakeEventID != want || (got.State == domain.WaitActive) != (want == "") {
		w.t.Fatalf("%s is %s by %q, want it woken by %q", wait, got.State, got.WakeEventID, want)
	}
}

// busy is how many Events keep the daemon up until their route answers.
func (w *lateWork) busy() (n int) {
	w.t.Helper()
	w.read(func(tx storage.Tx) error {
		n = 0
		reasons, _, err := runtime.QuiescenceInTx(tx)
		for _, r := range reasons {
			if r.Code == runtime.QuiescentUnansweredRoute {
				n = r.Count
			}
		}
		return err
	})
	return n
}

// While its route fails, an Event the Wait matches (or that would wake the Work
// whatever it waits for) wakes nothing and holds nothing up. The answer then
// decides it in full.
func TestAWaitIsJudgedOnAnEventOnceItsRouteAnswers(t *testing.T) {
	for _, tc := range []struct {
		id, typ, disposition string
		wakes, input         bool
	}{
		{"skipped/1", "fixture.applied", "wake", true, true},
		{"skipped/2", "fixture.changed", extension.DispositionUnmatched, false, false},
		{"attached/1", "fixture.applied", extension.DispositionAttach, false, false},
		{"accepted/1", "fixture.applied", "wake", true, true},
		{"person/1", "fixture.changed", "wake", true, true},
		{"accepted/2", "fixture.changed", "wait_context", false, true},
	} {
		t.Run(tc.id+" "+tc.typ, func(t *testing.T) {
			id := domain.ID(tc.id)
			w := newLateWork(t, failsFor(map[domain.ID]int{id: 2}))
			wait := w.park(false, "fixture.applied")
			w.accept(tc.id, tc.typ)
			w.fail(id, 1)
			w.unanswered(id)
			w.wokenBy(wait, "")
			if w.busy() != 1 {
				t.Fatal("a daemon with a route still to ask again may stop")
			}
			w.accept("later", "fixture.changed")
			requireRoute(t, w.driver, "later")
			if got := w.event("later"); got.Disposition != "wait_context" {
				t.Fatalf("later input was held up: %+v", got)
			}
			var re *runtime.RouteError
			if err := w.driver.Route(id); !errors.As(err, &re) || !re.Backoff || re.WorkID != lateWorkID {
				t.Fatalf("asked again inside its backoff: %+v", err)
			}
			w.f.Clock.Advance(time.Minute)
			w.fail(id, 2)
			w.unanswered(id)
			w.f.Clock.Advance(time.Minute)
			for range 2 {
				requireRoute(t, w.driver, id)
			}
			if a := w.event(id); !a.Routed || a.Disposition != tc.disposition || a.RoutedWorkID != lateWorkID || !w.history(id) {
				t.Fatalf("decided as %+v, in the history %v", a, w.history(id))
			}
			if w.busy() != 0 {
				t.Fatal("an answered route still counts as unanswered")
			}
			want, reads := domain.ID(""), []domain.ID{"later"}
			if tc.wakes {
				want = id
			}
			if tc.input {
				reads = []domain.ID{id, "later"}
			}
			w.wokenBy(wait, want)
			if got := w.queued(); !slices.Equal(got, reads) {
				t.Fatalf("the Work is to read %v, want %v", got, reads)
			}
			rec, err := w.driver.Router.Decision(context.Background(), id)
			if unmatched := tc.disposition == extension.DispositionUnmatched; unmatched && (err != nil || rec.WorkID != lateWorkID || len(rec.Refusals) != 1 || rec.Refusals[0].Reason != "not for this work") {
				t.Fatalf("the record doesn't say why: %+v %v", rec, err)
			}
			if !tc.wakes {
				return
			}
			// Once: what the turn has read wakes no later Wait.
			if got := w.start(); !slices.Equal(got, reads) {
				t.Fatalf("the woken turn reads %v, want %v", got, reads)
			}
			w.wokenBy(w.park(false, "fixture.applied"), "")
		})
	}
}

// A route's failure may delay what happens to an Event, never change it: each
// answer comes to the same whichever of the routes failed first, if any. So an
// Event every route skips ends the Wait that matches it, once, as it does when
// they all answer first time.
func TestARouteFailureDelaysAnEventAndNeverChangesIt(t *testing.T) {
	for _, tc := range []struct {
		id, typ      string
		wakes, input bool
	}{
		{"skipped/1", "fixture.applied", true, true},
		{"skipped/1", "fixture.changed", false, false},
		{"attached/1", "fixture.applied", false, false},
		{"accepted/1", "fixture.applied", true, true},
		{"accepted/1", "fixture.changed", false, true},
		{"person/1", "fixture.changed", true, true},
	} {
		for _, failing := range [][]string{nil, {"other"}, {"default"}, {"other", "default"}} {
			// The Event arrives while the Work waits, or during the turn
			// that then does without having seen it.
			for _, during := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s %s, failing %v, during a turn %v", tc.id, tc.typ, failing, during), func(t *testing.T) {
					id := domain.ID(tc.id)
					left := map[string]int{}
					for _, name := range failing {
						left[name] = 1
					}
					route := func(name string, h extension.RouteHandler) conformance.RuntimeRoute {
						return conformance.RuntimeRoute{Route: domain.Route{Name: name, ActivePolicy: "queue"}, Handler: routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
							if in.Event.Event.ID == id && left[name] > 0 {
								left[name]--
								return extension.RouteDecision{}, errRouteBusy
							}
							return h.Match(context.Background(), in)
						})}
					}
					skips := routingHandlerFunc(func(extension.RouteInput) (extension.RouteDecision, error) {
						return extension.Skip("another route's"), nil
					})
					w := startLateWork(t, "open", conformance.RuntimeOptions{Routes: []conformance.RuntimeRoute{route("other", skips), route("default", lateRoute(t, failsFor(nil)))}})
					answered := func() bool {
						t.Helper()
						err := w.driver.Route(id)
						if err != nil && !errors.Is(err, errRouteBusy) {
							t.Fatal(err)
						}
						return err == nil
					}
					var wait domain.ID
					var done bool
					if seen := w.latest(); during {
						w.accept(tc.id, tc.typ)
						done = answered()
						wait = w.parkAfter(seen, false, "fixture.applied")
					} else {
						wait = w.park(false, "fixture.applied")
						w.accept(tc.id, tc.typ)
						done = answered()
					}
					failures := 0
					for ; !done; done = answered() {
						failures++
						w.wokenBy(wait, "")
						w.unanswered(id)
						w.f.Clock.Advance(time.Minute)
					}
					if failures != len(failing) {
						t.Fatalf("control: the routes failed %d times, want %d", failures, len(failing))
					}
					want, reads := domain.ID(""), []domain.ID(nil)
					if tc.wakes {
						want = id
					}
					if tc.input {
						reads = []domain.ID{id}
					}
					w.wokenBy(wait, want)
					if got := w.queued(); !slices.Equal(got, reads) {
						t.Fatalf("the Work is to read %v, want %v", got, reads)
					}
					if !tc.wakes {
						return
					}
					if got := w.start(); !slices.Equal(got, reads) {
						t.Fatalf("the woken turn reads %v, want %v", got, reads)
					}
					w.wokenBy(w.park(false, "fixture.applied"), "") // once
				})
			}
		}
	}
}

// What no route decides wakes the Wait as ever while an earlier Event it
// matches is unanswered, and that Event is no part of the turn.
func TestAnUnansweredEventHoldsNoWakeUp(t *testing.T) {
	for name, wake := range map[string]func(t *testing.T, w *lateWork, wait domain.ID) domain.ID{
		"timeout": func(t *testing.T, w *lateWork, wait domain.ID) domain.ID {
			w.f.Clock.Advance(2 * time.Hour)
			w.wokenBy(wait, "timeout")
			return "timeout"
		},
		"dependency": func(t *testing.T, w *lateWork, wait domain.ID) domain.ID {
			seedSchedulerWork(t, w.f, "other")
			other := domain.CorrelationKey{Source: "fixture/account", ExternalID: "other"}
			if err := w.driver.Scheduler.Subscribe(t.Context(), runtime.SubscriptionRequest{ID: "sub", WaitID: wait, SourceScopeID: "routing-scope", SourceKey: other, Types: []string{"fixture.ready"}, TargetKey: w.key, AliasType: "fixture.alias"}); err != nil {
				t.Fatal(err)
			}
			ready := routingEvent(w.f, "ready", &other)
			ready.Type = "fixture.ready"
			if err := w.driver.Accept(ready); err != nil {
				t.Fatal(err)
			}
			if err := w.driver.Scheduler.ReconcileSubscriptions(t.Context(), 10); err != nil {
				t.Fatal(err)
			}
			var alias domain.ID
			w.read(func(tx storage.Tx) error {
				events, err := tx.TypeEvents("fixture.alias", nil, 0, 0)
				if err == nil && len(events) == 1 {
					alias = events[0].Event.ID
				}
				return err
			})
			w.wokenBy(wait, alias)
			return alias
		},
		"other input": func(t *testing.T, w *lateWork, wait domain.ID) domain.ID {
			w.accept("accepted/2", "fixture.applied")
			requireRoute(t, w.driver, "accepted/2")
			w.wokenBy(wait, "accepted/2")
			return "accepted/2"
		},
	} {
		// The route fails while the Work waits, or during the turn that
		// then does.
		for _, tc := range []struct {
			id      domain.ID
			typ     string
			running bool
		}{
			{"accepted/1", "fixture.applied", false},
			{"accepted/1", "fixture.applied", true},
			{"child-reported", domain.TypeChildReported, false},
			{"child-reported", domain.TypeChildReported, true},
		} {
			id := tc.id
			t.Run(fmt.Sprintf("%s, %s failing in a turn %v", name, id, tc.running), func(t *testing.T) {
				w := newLateWork(t, failsFor(map[domain.ID]int{id: always}))
				var wait domain.ID
				if tc.running {
					w.accept(string(id), tc.typ)
					w.fail(id, 1)
					if a := w.event(id); a.Disposition != "" {
						t.Fatalf("control: running Work reads its input in order: %+v", a)
					}
					wait = w.park(true, "fixture.applied", "fixture.alias")
				} else {
					wait = w.park(true, "fixture.applied", "fixture.alias")
					w.accept(string(id), tc.typ)
					w.fail(id, 1)
				}
				w.wokenBy(wait, "")
				by := wake(t, w, wait)
				w.unanswered(id)
				if got := w.start(); !slices.Equal(got, []domain.ID{by}) {
					t.Fatalf("the woken turn reads %v, want %v alone", got, by)
				}
			})
		}
	}
}

// An Event whose route failed before any Work owned its key can turn out to be
// from another scope than the Work that then comes to own it. It is input to no
// Work (#1489), so whatever meets it first settles it, though its route isn't
// due to be asked again: the Work's timeout and its next input each go through
// at the first try. One from the Work's own scope is kept for its route.
func TestAnEventFromAnotherScopeHoldsNoWakeUp(t *testing.T) {
	const id domain.ID = "accepted/1"
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "later-owned"}
	for name, meet := range map[string]func(t *testing.T, w *lateWork, wait domain.ID){
		"timeout": func(t *testing.T, w *lateWork, wait domain.ID) {
			// Its route has failed for so long that it isn't due yet either.
			w.read(func(tx storage.Tx) error { return runtime.DelayRouteRetry(tx, id, w.f.Clock.Now().Add(3*time.Hour)) })
			w.f.Clock.Advance(2 * time.Hour)
			w.wokenBy(wait, "timeout")
		},
		"input that wakes": func(t *testing.T, w *lateWork, wait domain.ID) {
			w.accept("accepted/2", "fixture.applied")
			requireRoute(t, w.driver, "accepted/2")
			w.wokenBy(wait, "accepted/2")
		},
		"input that doesn't": func(t *testing.T, w *lateWork, wait domain.ID) {
			w.accept("accepted/2", "fixture.changed")
			requireRoute(t, w.driver, "accepted/2")
			w.wokenBy(wait, "")
			if a := w.event("accepted/2"); a.Disposition != "wait_context" {
				t.Fatalf("the later input isn't context: %+v", a)
			}
		},
	} {
		for _, scope := range []domain.ID{"foreign-scope", "routing-scope"} {
			for _, seen := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s, from %s, before the wait's boundary %v", name, scope, seen), func(t *testing.T) {
					w := newLateWork(t, failsFor(map[domain.ID]int{id: always}))
					w.read(func(tx storage.Tx) error {
						foreign, err := tx.Scope("routing-scope")
						if err != nil {
							return err
						}
						foreign.ID, foreign.Name, foreign.Revision = "foreign-scope", "foreign", 0
						return tx.PutScope(foreign, 0)
					})
					before := w.latest()
					e := routingEvent(w.f, string(id), &key)
					e.Type = "fixture.applied"
					w.read(func(tx storage.Tx) error {
						if _, _, err := tx.AcceptEvent(e); err != nil {
							return err
						}
						return tx.SetEventScope(id, scope)
					})
					var re *runtime.RouteError
					if err := w.driver.Route(id); !errors.As(err, &re) || !errors.Is(err, errRouteBusy) || re.WorkID != "" {
						t.Fatalf("control: its route fails while no Work owns its key: %+v", err)
					}
					w.read(func(tx storage.Tx) error {
						work, err := tx.Work(lateWorkID)
						if err != nil {
							return err
						}
						work.CorrelationKeys = append(work.CorrelationKeys, key)
						return tx.PutWork(work, work.Revision)
					})
					if seen {
						before = w.latest()
					}
					wait := w.parkAfter(before, true, "fixture.applied")
					meet(t, w, wait)
					if err := w.driver.Route(id); scope == "routing-scope" {
						if !errors.As(err, &re) || !re.Backoff {
							t.Fatalf("control: its route was due: %v", err)
						}
						w.unanswered(id)
						return
					} else if err != nil {
						t.Fatal(err)
					}
					if a := w.event(id); !a.Routed || a.Disposition != runtime.DispositionFailed || a.RoutedWorkID != "" || slices.Contains(w.queued(), id) {
						t.Fatalf("not settled as input to no Work: %+v, queued %v", a, w.queued())
					}
					rec, err := w.driver.Router.Decision(t.Context(), id)
					if err != nil || rec.Policy != runtime.DispositionFailed || rec.Reason != runtime.RouteIdentityConflict || rec.WorkID != "" || rec.Route != "" || rec.Attempts != 2 || rec.Generation == "" ||
						!strings.Contains(rec.Error, "scope_id and correlation_key disagree") || strings.Contains(rec.Error, string(lateWorkID)) {
						t.Fatalf("recorded as %+v, %v", rec, err)
					}
					if w.busy() != 0 {
						t.Fatal("its route is still to be asked")
					}
				})
			}
		}
	}
}

// An answer that comes once something else has woken the Work is routed by
// where the Work is by then, and a Wait it begins later still takes what no turn
// has read, though that is from before its boundary. One no route takes is input
// only if the Wait it came for would have taken it: that Wait has ended, but the
// Work asked for it. A later Wait that matches it doesn't make it input, as it
// wouldn't have had the routes answered at once.
func TestALateRouteAnswerReachesWorkThatMovedOn(t *testing.T) {
	for _, tc := range []struct {
		name, id, typ, next string
		wakes, input        bool
	}{
		{"matching the next wait", "accepted/1", "fixture.applied", "fixture.applied", true, true},
		{"from a person", "person/1", "fixture.changed", "fixture.applied", true, true},
		{"context", "accepted/1", "fixture.changed", "fixture.applied", false, true},
		{"attached", "attached/1", "fixture.applied", "fixture.applied", false, false},
		{"skipped, matching both waits", "skipped/1", "fixture.applied", "fixture.applied", true, true},
		{"skipped, matching the wait that ended", "skipped/1", "fixture.applied", "fixture.ready", false, true},
		{"skipped, matching the next wait alone", "skipped/1", "fixture.changed", "fixture.changed", false, false},
		{"skipped, matching neither", "skipped/1", "fixture.changed", "fixture.applied", false, false},
	} {
		for _, parkFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, answered in the next wait %v", tc.name, parkFirst), func(t *testing.T) {
				id := domain.ID(tc.id)
				w := newLateWork(t, failsFor(map[domain.ID]int{id: 1}))
				first := w.park(false, "fixture.applied")
				w.accept(tc.id, tc.typ)
				w.fail(id, 1)
				w.accept("accepted/9", "fixture.applied")
				requireRoute(t, w.driver, "accepted/9")
				w.wokenBy(first, "accepted/9")
				if got := w.start(); !slices.Equal(got, []domain.ID{"accepted/9"}) {
					t.Fatalf("the turn reads %v", got)
				}
				w.f.Clock.Advance(10 * time.Second) // past the backoff, within the lease
				var next domain.ID
				if parkFirst {
					next = w.park(false, tc.next)
					w.wokenBy(next, "")
					requireRoute(t, w.driver, id)
				} else {
					requireRoute(t, w.driver, id)
					next = w.park(false, tc.next)
				}
				want := domain.ID("")
				if tc.wakes {
					want = id
				}
				w.wokenBy(next, want)
				if got := w.queued(); slices.Contains(got, id) != tc.input {
					t.Fatalf("queued %v", got)
				}
				if !w.history(id) {
					t.Fatal("it left the Work's history")
				}
				if parkFirst {
					return // the Wait took it in, which its disposition says
				}
				if rec, err := w.driver.Router.Decision(t.Context(), id); err != nil || (rec.Reason == runtime.ReasonAwaited) != (tc.input && strings.HasPrefix(tc.id, "skipped/")) {
					t.Fatalf("recorded as %+v, %v", rec, err)
				}
			})
		}
	}
}

// An Event no route takes is the Work's input when the Wait that was open as it
// arrived matches it, and not for one that had ended by then, however it ended.
// That is what comes of it when its routes answer at once, too.
func TestAnEventIsJudgedByTheWaitThatWasOpen(t *testing.T) {
	const id domain.ID = "skipped/1"
	end := map[string]func(t *testing.T, w *lateWork, wait domain.ID) (resume func()){
		"woken": func(_ *testing.T, w *lateWork, wait domain.ID) func() {
			w.accept("accepted/9", "fixture.applied")
			requireRoute(w.t, w.driver, "accepted/9")
			w.wokenBy(wait, "accepted/9")
			return func() {}
		},
		"cancelled": func(t *testing.T, w *lateWork, wait domain.ID) func() {
			control, err := runtime.NewControl(w.f.Store, w.f.Clock.Now, w.driver.Router, w.driver.Scheduler, runtime.CausalLimits{})
			if err != nil {
				t.Fatal(err)
			}
			var x domain.Execution
			w.read(func(tx storage.Tx) (err error) { x, err = tx.Execution(w.lease.ExecutionID); return err })
			if _, _, err := control.CancelExecution(t.Context(), x.ID, x.Revision, "stop", "cancel"); err != nil {
				t.Fatal(err)
			}
			w.read(func(tx storage.Tx) error {
				ended, err := tx.Wait(wait)
				if err == nil && ended.State != domain.WaitCancelled {
					t.Errorf("control: the wait is %s", ended.State)
				}
				return err
			})
			return func() {
				var work domain.Work
				w.read(func(tx storage.Tx) (err error) { work, err = tx.Work(lateWorkID); return err })
				_, err := control.RetryWork(t.Context(), lateWorkID, work.Revision, "go on", "retry")
				if errors.Is(err, storage.ErrConflict) {
					// An Event for Work that isn't waiting holds the retry
					// back until its route answers.
					w.f.Clock.Advance(time.Minute)
					requireRoute(t, w.driver, id)
					_, err = control.RetryWork(t.Context(), lateWorkID, work.Revision, "go on", "retry")
				}
				if err != nil {
					t.Fatal(err)
				}
			}
		},
	}
	for how, ends := range end {
		for _, tc := range []struct {
			arrives string
			fails   int
			input   bool
		}{
			{"while it was open", 1, true},
			{"before the next turn", 0, false},
			{"before the next turn", 1, false},
			{"before the next wait", 0, false},
			{"before the next wait", 1, false},
			{"in the next wait", 0, false},
			{"in the next wait", 1, false},
		} {
			t.Run(fmt.Sprintf("%s, arriving %s, failing %d times", how, tc.arrives, tc.fails), func(t *testing.T) {
				o := routingOptions(lateRoute(t, failsFor(map[domain.ID]int{id: tc.fails})), "queue")
				o.Capabilities.Resume = how == "cancelled" // a parked attempt, to cancel
				w := startLateWork(t, "open", o)
				arrive := func(when string) {
					t.Helper()
					if when != tc.arrives {
						return
					}
					w.accept(string(id), "fixture.applied")
					if tc.fails > 0 {
						w.fail(id, 1)
						return
					}
					requireRoute(t, w.driver, id)
				}
				first := w.park(false, "fixture.applied")
				arrive("while it was open")
				resume := ends(t, w, first)
				arrive("before the next turn")
				resume()
				w.start()
				arrive("before the next wait")
				next := w.park(false, "fixture.ready")
				arrive("in the next wait")
				w.f.Clock.Advance(time.Minute)
				requireRoute(t, w.driver, id)
				w.wokenBy(next, "")
				a := w.event(id)
				if got := slices.Contains(w.queued(), id); got != tc.input || (a.Disposition == extension.DispositionUnmatched) == tc.input {
					t.Fatalf("decided as %+v, queued %v", a, w.queued())
				}
			})
		}
	}
}

// told routes the news that id was given up on, as the daemon's next pass does,
// and is that news. It says which Event it was and why, and nothing it carried.
func (w *lateWork) told(id domain.ID, reason string) domain.ID {
	w.t.Helper()
	var news domain.AcceptedEvent
	w.read(func(tx storage.Tx) error {
		all, err := tx.TypeEvents(domain.TypeInputFailed, nil, 0, 0)
		if err != nil {
			return err
		}
		if len(all) != 1 {
			return fmt.Errorf("the Work is told %d times", len(all))
		}
		news = all[0]
		return nil
	})
	failed := w.event(id)
	want := fmt.Sprintf(`{"type":%q,"sequence":%d,"reason":%q}`, failed.Event.Type, failed.Sequence, reason)
	if e := news.Event; string(e.Data.Data) != want || e.Data.Schema != domain.SchemaInputFailed || e.CausationID != id || e.WorkID != lateWorkID || e.CorrelationKey != nil {
		w.t.Fatalf("the Work is told %+v with %s, want %s", e, e.Data.Data, want)
	}
	requireRoute(w.t, w.driver, news.Event.ID)
	return news.Event.ID
}

// A route that never answers is given up on as for any other Work: the Event is
// in the history as failed, and the Work is never given it. A Wait for it ends
// with the news that it failed. A failure that asking again can't mend is given up
// on at once.
func TestARouteThatNeverAnswersIsGivenUpOn(t *testing.T) {
	w := newLateWork(t, failsFor(map[domain.ID]int{"person/1": always}))
	wait := w.park(false, "fixture.applied")
	w.accept("person/1", "fixture.applied")
	for attempt := 1; ; attempt++ {
		re := w.fail("person/1", attempt)
		later := "news/" + string(rune('a'+attempt))
		w.accept(later, "fixture.changed")
		requireRoute(t, w.driver, domain.ID(later))
		if re.DeadLettered {
			if attempt != runtime.DefaultMaxRouteFailures {
				t.Fatalf("given up on after %d failures", attempt)
			}
			break
		}
		w.unanswered("person/1")
		w.f.Clock.Advance(runtime.DefaultRouteFailureWindow / 4)
	}
	requireRoute(t, w.driver, "person/1")
	if a := w.event("person/1"); !a.Routed || a.Disposition != runtime.DispositionFailed || a.RoutedWorkID != lateWorkID || slices.Contains(w.queued(), "person/1") {
		t.Fatalf("given up on as %+v, queued %v", a, w.queued())
	}
	rec, err := w.driver.Router.Decision(context.Background(), "person/1")
	if err != nil || rec.WorkID != lateWorkID || rec.Route != "default" || rec.Reason != runtime.RouteHandlerFailed || rec.Error != errRouteBusy.Error() || rec.Attempts != runtime.DefaultMaxRouteFailures {
		t.Fatalf("the record doesn't say why: %+v %v", rec, err)
	}
	w.wokenBy(wait, w.told("person/1", runtime.RouteHandlerFailed))

	w = newLateWork(t, func(id domain.ID) error {
		if id == "broken" {
			return extension.ErrInvalid
		}
		return nil
	})
	wait = w.park(false, "fixture.applied")
	w.accept("broken", "fixture.applied")
	var re *runtime.RouteError
	if err := w.driver.Route("broken"); !errors.As(err, &re) || !re.DeadLettered || re.Code != runtime.RouteHandlerInvalid {
		t.Fatalf("a broken route: %+v", err)
	}
	if a := w.event("broken"); a.Disposition != runtime.DispositionFailed || a.RoutedWorkID != lateWorkID {
		t.Fatalf("a broken route: %+v", a)
	}
	w.wokenBy(wait, w.told("broken", runtime.RouteHandlerInvalid))
}

// Work is told of an Event for it that routing gave up on, wherever the Work was
// by then, and is never given the Event itself: no route said that it may have
// it. The news wakes only a Wait for that Event, which would otherwise wait for
// good, and a turn otherwise reads it with its next input. No route is asked
// about the news, or it would fail as the Event did.
func TestWorkIsToldOfAnEventItNeverGets(t *testing.T) {
	const id domain.ID = "lost"
	for _, typ := range []string{domain.TypeChildEnded, domain.TypeChildReported, domain.TypeResourceSettled, "fixture.applied"} {
		for _, tc := range []struct {
			name    string
			arrives string // "wait", for something else, or "turn"
			broken  bool   // the first failure is for good
			later   string // the Wait the Work begins for it once its route has failed: from what the turn was "given", or the "newest" Event, or that once the news had been routed ("told")
		}{
			{"waiting for something else", "wait", false, ""},
			{"waiting for something else, for good at once", "wait", true, ""},
			{"then waiting for it", "wait", false, "newest"},
			{"in a turn", "turn", false, ""},
			{"in a turn, for good at once", "turn", true, ""},
			{"in a turn that then waits for it", "turn", false, "newest"},
			{"in a turn, for good at once, that then waits for it", "turn", true, "given"},
			{"in a turn, for good at once, that then waits for it from now", "turn", true, "newest"},
			{"in a turn it had the news in, that then waits for it from now", "turn", true, "told"},
		} {
			t.Run(typ+" "+tc.name, func(t *testing.T) {
				cause, reason := errRouteBusy, runtime.RouteHandlerFailed
				if tc.broken {
					cause, reason = extension.ErrInvalid, runtime.RouteHandlerInvalid
				}
				w := newLateWork(t, func(e domain.ID) error {
					if e == id {
						return cause
					}
					if strings.HasPrefix(string(e), "input-failed/") {
						t.Errorf("a route was asked about the news, %s", e)
					}
					return nil
				})
				given := w.latest()
				var wait domain.ID
				if tc.arrives == "wait" {
					wait = w.park(false, "fixture.other")
				}
				w.accept(string(id), typ)
				waitForIt := func() {
					switch {
					case tc.later == "":
						return
					case tc.arrives == "wait":
						w.accept("other", "fixture.other")
						requireRoute(t, w.driver, "other")
						w.start()
					}
					switch tc.later {
					case "given":
						wait = w.parkAfter(given, false, typ)
					case "told":
						w.told(id, reason)
						fallthrough
					default:
						wait = w.park(false, typ)
					}
				}
				for {
					var re *runtime.RouteError
					if err := w.driver.Route(id); !errors.As(err, &re) || !errors.Is(err, cause) || re.Backoff {
						t.Fatalf("its route: %+v", err)
					}
					if re.Attempts == 1 {
						waitForIt()
					}
					if re.DeadLettered {
						break
					}
					if tc.later != "" {
						w.wokenBy(wait, "")
					}
					w.f.Clock.Advance(runtime.DefaultRouteFailureWindow / 4)
				}
				news := w.told(id, reason)
				if a := w.event(id); !a.Routed || a.Disposition != runtime.DispositionFailed || a.RoutedWorkID != lateWorkID || !w.history(id) {
					t.Fatalf("the Event is %+v", a)
				}
				want := []domain.ID{news}
				switch {
				case tc.later != "":
					w.wokenBy(wait, news)
				case tc.arrives == "wait":
					w.wokenBy(wait, "") // it waits for something else
					w.accept("other", "fixture.other")
					requireRoute(t, w.driver, "other")
					w.wokenBy(wait, "other")
					want = append(want, "other")
				case !tc.broken:
					// Its turn's lease ran out as the route was retried.
					if got := w.queued(); !slices.Equal(got, want) {
						t.Fatalf("the next turn would read %v, want %v", got, want)
					}
					return
				default:
					if err := w.driver.Scheduler.Complete(t.Context(), w.lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}); err != nil {
						t.Fatal(err)
					}
				}
				if got := w.start(); !slices.Equal(got, want) {
					t.Fatalf("the next turn reads %v, want %v", got, want)
				}
			})
		}
	}
}

// Work that has ended by the time routing gives up is told nothing.
func TestFinishedWorkIsNotToldOfAFailedEvent(t *testing.T) {
	w := newLateWork(t, failsFor(map[domain.ID]int{"lost": always}))
	w.accept("lost", domain.TypeChildReported)
	w.fail("lost", 1)
	control, err := runtime.NewControl(w.f.Store, w.f.Clock.Now, w.driver.Router, w.driver.Scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	var work domain.Work
	w.read(func(tx storage.Tx) (err error) { work, err = tx.Work(lateWorkID); return err })
	if _, err := control.CancelWork(t.Context(), lateWorkID, work.Revision, "stop", "cancel"); err != nil {
		t.Fatal(err)
	}
	for range runtime.DefaultMaxRouteFailures {
		w.f.Clock.Advance(runtime.DefaultRouteFailureWindow)
		_ = w.driver.Route("lost")
	}
	if a := w.event("lost"); !a.Routed {
		t.Fatalf("control: still being routed: %+v", a)
	}
	w.read(func(tx storage.Tx) error {
		all, err := tx.TypeEvents(domain.TypeInputFailed, nil, 0, 0)
		if err == nil && len(all) != 0 {
			t.Errorf("told %+v", all)
		}
		return err
	})
}

// An earlier release gave up on a child's end without telling the parent. A Wait
// for it that begins now still ends, or the parent would wait for good.
func TestAWaitEndsForWhatAnEarlierReleaseGaveUpOn(t *testing.T) {
	w := newLateWork(t, failsFor(nil))
	given := w.latest()
	w.accept("child-ended", domain.TypeChildEnded)
	if err := w.f.Store.Transact(t.Context(), storage.Guard{Now: w.f.Clock.Now()}, func(tx storage.Tx) error {
		return tx.MarkRouted("child-ended", lateWorkID, runtime.DispositionFailed)
	}); err != nil {
		t.Fatal(err)
	}
	w.wokenBy(w.parkAfter(given, false, domain.TypeChildEnded), "child-ended")
}

// doctor names an Event routing gave up on, its type and the route that failed,
// while the Work that missed it is open, until an operator sends it again or a
// week has passed.
func TestDoctorNamesAnEventItsWorkNeverGot(t *testing.T) {
	for _, clears := range []string{"rerouted", "ended", "a week later"} {
		t.Run(clears, func(t *testing.T) {
			w := newLateWork(t, func(e domain.ID) error {
				if e == "lost" {
					return fmt.Errorf("%w: no such field", extension.ErrInvalid)
				}
				return nil
			})
			check := func() runtime.Check {
				t.Helper()
				for _, c := range runtime.Diagnose(t.Context(), w.f.Store, w.f.Clock.Now(), runtime.DoctorOptions{}) {
					if c.Name == "failed_routes" {
						return c
					}
				}
				t.Fatal("doctor makes no failed_routes check")
				return runtime.Check{}
			}
			if c := check(); c.Status != runtime.CheckOK {
				t.Fatalf("control: %+v", c)
			}
			w.park(false, "fixture.other")
			w.accept("lost", domain.TypeChildEnded)
			_ = w.driver.Route("lost")
			want := "lost (core.work.child.ended) for work/thread: route default failed 1 time(s), last handler_invalid: invalid extension contract: no such field"
			if c := check(); c.Status != runtime.CheckWarn || c.Code != "events_given_up_on" || !slices.Equal(c.Items, []string{want}) {
				t.Fatalf("doctor says %+v, want %s", c, want)
			}
			control, err := runtime.NewControl(w.f.Store, w.f.Clock.Now, w.driver.Router, w.driver.Scheduler, runtime.CausalLimits{})
			if err != nil {
				t.Fatal(err)
			}
			switch clears {
			case "rerouted":
				_, _, err = control.RerouteEvent(t.Context(), "lost", "fixed", "again")
			case "ended":
				var work domain.Work
				w.read(func(tx storage.Tx) (err error) { work, err = tx.Work(lateWorkID); return err })
				_, err = control.CancelWork(t.Context(), lateWorkID, work.Revision, "stop", "cancel")
			default:
				w.f.Clock.Advance(8 * 24 * time.Hour)
			}
			if err != nil {
				t.Fatal(err)
			}
			if c := check(); c.Status != runtime.CheckOK {
				t.Fatalf("doctor still says %+v", c)
			}
		})
	}
}

// News of the Work's own children wakes the Wait that asks for it whatever a
// route does: no route can refuse it, and it comes once. Other news of theirs
// that a route fails on is set aside only while the Work still waits. Whichever
// came first, the Work reads both once the route has answered.
func TestAChildsEndWakesItsParentThoughARouteFails(t *testing.T) {
	types := map[domain.ID]string{"child-reported": domain.TypeChildReported, "child-ended": domain.TypeChildEnded}
	for _, order := range [][]domain.ID{{"child-reported", "child-ended"}, {"child-ended", "child-reported"}} {
		t.Run(string(order[0])+" first", func(t *testing.T) {
			w := newLateWork(t, failsFor(map[domain.ID]int{"child-ended": always, "child-reported": 1}))
			wait := w.park(false, domain.TypeChildEnded)
			for _, id := range order {
				w.accept(string(id), types[id])
			}
			w.fail("child-reported", 1) // not what the Wait is for
			aside := 0
			if order[0] == "child-reported" {
				aside = 1
				w.unanswered("child-reported")
				w.wokenBy(wait, "")
				requireRoute(t, w.driver, "child-ended")
			} else if a := w.event("child-reported"); a.Routed || a.Disposition != "" || slices.Contains(w.queued(), "child-reported") {
				t.Fatalf("the child's end had woken the Work: %+v, queued %v", a, w.queued())
			}
			w.wokenBy(wait, "child-ended")
			if w.busy() != aside {
				t.Fatal("a failure was left on record for what woke the Work")
			}
			w.f.Clock.Advance(time.Minute)
			requireRoute(t, w.driver, "child-reported")
			if got := w.start(); !slices.Equal(got, order) {
				t.Fatalf("the woken turn reads %v, want %v", got, order)
			}
		})
	}
}

// News of a child whose route failed when no Wait was for it, as the Work waited
// for something else or during its turn, still reaches a later Wait that is.
func TestAChildsLateReportReachesALaterWait(t *testing.T) {
	for _, running := range []bool{false, true} {
		t.Run(fmt.Sprintf("failing in a turn %v", running), func(t *testing.T) {
			w := newLateWork(t, failsFor(map[domain.ID]int{"child-reported": 1}))
			if !running {
				w.park(false, "fixture.applied")
			}
			w.accept("child-reported", domain.TypeChildReported)
			w.fail("child-reported", 1)
			if !running {
				w.accept("accepted/1", "fixture.applied")
				requireRoute(t, w.driver, "accepted/1")
				w.start()
			}
			wait := w.park(false, domain.TypeChildReported)
			w.wokenBy(wait, "")
			w.f.Clock.Advance(time.Minute)
			requireRoute(t, w.driver, "child-reported")
			w.wokenBy(wait, "child-reported")
		})
	}
}

// Work that finishes while an Event for it is unanswered is not completed ahead
// of the answer: what the route accepts, the Work still reads.
func TestWorkIsNotCompletedAheadOfAnUnansweredEvent(t *testing.T) {
	for id, want := range map[domain.ID]domain.WorkState{"accepted/1": domain.WorkReady, "skipped/1": domain.WorkCompleted} {
		t.Run(string(id), func(t *testing.T) {
			w := newLateWork(t, failsFor(map[domain.ID]int{id: 1}))
			w.park(false, "fixture.applied")
			w.accept(string(id), "fixture.changed")
			w.fail(id, 1)
			w.accept("accepted/9", "fixture.applied")
			requireRoute(t, w.driver, "accepted/9")
			w.start()
			if err := w.driver.Scheduler.Complete(t.Context(), w.lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}); err != nil {
				t.Fatal(err)
			}
			state := func() (s domain.WorkState) {
				t.Helper()
				if err := w.driver.Settle(); err != nil {
					t.Fatal(err)
				}
				w.read(func(tx storage.Tx) error { work, err := tx.Work(lateWorkID); s = work.State; return err })
				return s
			}
			if got := state(); got != domain.WorkReady {
				t.Fatalf("%s before the route answered", got)
			}
			w.f.Clock.Advance(time.Minute)
			requireRoute(t, w.driver, id)
			if got := state(); got != want {
				t.Fatalf("%s once the route answered, want %s", got, want)
			}
			if want == domain.WorkReady {
				if got := w.start(); !slices.Equal(got, []domain.ID{id}) {
					t.Fatalf("the next turn reads %v", got)
				}
			}
		})
	}
}

// Work that ends before its route answers is not changed by the answer.
func TestALateRouteAnswerForFinishedWork(t *testing.T) {
	w := newLateWork(t, failsFor(map[domain.ID]int{"person/1": 1}))
	w.park(false, "fixture.applied")
	w.accept("person/1", "fixture.applied")
	w.fail("person/1", 1)
	if err := w.driver.Router.Cancel(context.Background(), lateWorkID); err != nil {
		t.Fatal(err)
	}
	w.f.Clock.Advance(time.Minute)
	requireRoute(t, w.driver, "person/1")
	if a := w.event("person/1"); !a.Routed || a.Disposition != "terminal" || w.busy() != 0 || len(w.queued()) != 0 {
		t.Fatalf("after the Work ended: %+v, queued %v", a, w.queued())
	}
}

// A key that another Work owns can't be attached, perhaps for good: that is a
// failure like any other, which holds up nothing the Wait is for.
func TestAKeyAnotherWorkOwnsHoldsNoWaitUp(t *testing.T) {
	taken := domain.CorrelationKey{Source: "fixture/account", ExternalID: "taken"}
	f, _ := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		d, err := routingDecision(in)
		if in.Event.Event.ID == "attached" {
			d.Deliver, d.AttachKeys = extension.DeliverNone, []domain.CorrelationKey{taken}
		}
		return d, err
	}), "queue"))
	w := &lateWork{t: t, f: f, driver: f.Driver.(*schedulerDriver), key: domain.CorrelationKey{Source: "fixture/account", ExternalID: "thread"}}
	seedSchedulerWork(t, f, "taken")
	seedSchedulerWork(t, f, "thread")
	w.start()
	wait := w.park(false, "fixture.applied")
	w.accept("attached", "fixture.changed")
	var re *runtime.RouteError
	if err := w.driver.Route("attached"); !errors.As(err, &re) || !errors.Is(err, storage.ErrConflict) || re.Route != "default" || re.DeadLettered {
		t.Fatalf("attaching another Work's key: %+v", err)
	}
	w.unanswered("attached")
	w.accept("accepted/1", "fixture.applied")
	requireRoute(t, w.driver, "accepted/1")
	w.wokenBy(wait, "accepted/1")
}

// A late answer doesn't put back what the Work was called before later input
// renamed it.
func TestALateRouteAnswerKeepsTheNewerDisplay(t *testing.T) {
	fails := failsFor(map[domain.ID]int{"older": 1})
	f, _ := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if err := fails(in.Event.Event.ID); err != nil {
			return extension.RouteDecision{}, err
		}
		d, err := routingDecision(in)
		d.Display = &domain.WorkDisplay{Title: string(in.Event.Event.ID)}
		return d, err
	}), "queue"))
	w := &lateWork{t: t, f: f, driver: f.Driver.(*schedulerDriver), key: domain.CorrelationKey{Source: "fixture/account", ExternalID: "thread"}}
	seedSchedulerWork(t, f, "thread")
	w.start()
	w.park(false, "fixture.applied")
	w.accept("older", "fixture.changed")
	w.fail("older", 1)
	w.accept("newer", "fixture.changed")
	requireRoute(t, w.driver, "newer")
	f.Clock.Advance(time.Minute)
	requireRoute(t, w.driver, "older")
	w.read(func(tx storage.Tx) error {
		work, err := tx.Work(lateWorkID)
		if err == nil && (work.Display == nil || work.Display.Title != "newer") {
			t.Errorf("the Work is called %+v", work.Display)
		}
		return err
	})
}

// An operator can act on an unanswered Event as on any unrouted one.
func TestAnOperatorSettlesAnUnansweredEvent(t *testing.T) {
	setUp := func(t *testing.T) (*lateWork, *runtime.Control, domain.ID) {
		w := newLateWork(t, failsFor(map[domain.ID]int{"accepted/1": 1}))
		wait := w.park(false, "fixture.applied")
		w.accept("accepted/1", "fixture.applied")
		w.fail("accepted/1", 1)
		control, err := runtime.NewControl(w.f.Store, w.f.Clock.Now, w.driver.Router, w.driver.Scheduler, runtime.CausalLimits{})
		if err != nil {
			t.Fatal(err)
		}
		return w, control, wait
	}
	t.Run("skip", func(t *testing.T) {
		w, control, wait := setUp(t)
		if _, err := control.SkipEvent(t.Context(), "accepted/1", "not needed", "k"); err != nil {
			t.Fatal(err)
		}
		if a := w.event("accepted/1"); !a.Routed || a.Disposition != runtime.DispositionSkipped || w.busy() != 0 {
			t.Fatalf("skipped as %+v", a)
		}
		w.wokenBy(wait, "")
	})
	t.Run("reroute", func(t *testing.T) {
		w, control, wait := setUp(t)
		if _, routed, err := control.RerouteEvent(t.Context(), "accepted/1", "it is back", "k"); err != nil || routed != "accepted/1" {
			t.Fatalf("rerouted as %s: %v", routed, err)
		}
		w.wokenBy(wait, "") // not before the route answers
		requireRoute(t, w.driver, "accepted/1")
		w.wokenBy(wait, "accepted/1")
	})
}

// An earlier release had a Wait take the Event in at once, as context, and asked
// its route again afterwards. What it left undecided is routed again.
func TestWhatAnEarlierReleaseTookInIsRoutedAgain(t *testing.T) {
	for _, tc := range []struct {
		id       string
		read     bool
		repaired int
	}{
		{"person/1", false, 1},
		{"person/2", true, 0},
	} {
		t.Run(tc.id, func(t *testing.T) {
			w := newLateWork(t, failsFor(nil))
			wait := w.park(false, "fixture.applied")
			w.accept(tc.id, "fixture.changed")
			w.read(func(tx storage.Tx) error {
				return runtime.TakeInUnanswered(tx, lateWorkID, domain.ID(tc.id), w.f.Clock.Now())
			})
			if tc.read {
				w.accept("accepted/1", "fixture.applied")
				requireRoute(t, w.driver, "accepted/1")
				if got := w.start(); !slices.Equal(got, []domain.ID{domain.ID(tc.id), "accepted/1"}) {
					t.Fatalf("the turn reads %v", got)
				}
			}
			got, err := w.driver.Router.RepairTakenIn(t.Context())
			if err != nil || len(got) != tc.repaired {
				t.Fatalf("repaired %+v, %v", got, err)
			}
			if again, err := w.driver.Router.RepairTakenIn(t.Context()); err != nil || len(again) != 0 {
				t.Fatalf("repaired twice: %+v, %v", again, err)
			}
			if tc.repaired == 0 {
				return
			}
			if got[0].WorkID != lateWorkID || len(w.queued()) != 0 {
				t.Fatalf("repaired %+v, still queued %v", got[0], w.queued())
			}
			// The copy's ID isn't one the fixture's route knows.
			copied := got[0].EventID
			if a := w.event(copied); a.Routed || a.Event.Type != "fixture.changed" || *a.Event.CorrelationKey != w.key {
				t.Fatalf("the copy: %+v", a)
			}
			requireRoute(t, w.driver, copied)
			if a := w.event(copied); !a.Routed || a.RoutedWorkID != lateWorkID {
				t.Fatalf("the copy was routed as %+v", a)
			}
			w.wokenBy(wait, "")
		})
	}
}
