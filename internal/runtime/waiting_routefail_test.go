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

// Route failures on waiting Work (#1393): its Wait takes the input in at
// once, and the route is asked again, since it may say the input wakes the
// Work.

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

// requireTakenIn routes id, whose route fails for the attempt'th time, and
// checks that the Work has it as input of the given disposition all the same.
func requireTakenIn(t *testing.T, d *schedulerDriver, f conformance.RuntimeFixture, id domain.ID, attempt int, disposition string) *runtime.RouteError {
	t.Helper()
	var re *runtime.RouteError
	if err := d.Route(id); !errors.As(err, &re) || !errors.Is(err, errRouteBusy) || !re.TakenIn || re.Backoff || re.Attempts != attempt || re.WorkID != "work/thread" || re.Route != "default" {
		t.Fatalf("failure %d of %s's route: %+v", attempt, id, err)
	}
	var a domain.AcceptedEvent
	routingRead(t, f, func(tx storage.Tx) (err error) { a, err = tx.Event(id); return err })
	if a.Disposition != disposition || a.RoutedWorkID != re.WorkID {
		t.Fatalf("%s was not taken in as %s: %+v", id, disposition, a)
	}
	return re
}

func unanswered(t *testing.T, d *schedulerDriver, want ...domain.ID) {
	t.Helper()
	got, err := d.Router.Unanswered(context.Background())
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("still to be asked again: %v %v, want %v", got, err, want)
	}
}

func queuedInput(t *testing.T, d *schedulerDriver) (ids []domain.ID) {
	t.Helper()
	inputs, err := d.Router.PendingInputs(context.Background(), "work/thread")
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range inputs {
		ids = append(ids, in.EventID)
	}
	return ids
}

// A message whose route failed for a reason that passed wakes the Work once
// the route says so. Meanwhile it holds up nothing, and the daemon isn't idle.
func TestALateRouteAnswerWakesWaitingWork(t *testing.T) {
	driver, event, accept, wait, f := wakeFixture(t, failsFor(map[domain.ID]int{"person/1": 2}))
	busy := func() bool {
		var reasons []runtime.QuiescenceReason
		routingRead(t, f, func(tx storage.Tx) (err error) { reasons, _, err = runtime.QuiescenceInTx(tx); return err })
		return slices.Contains(reasons, runtime.QuiescenceReason{Code: runtime.QuiescentUnansweredRoute, Count: 1})
	}
	accept("person/1")
	requireTakenIn(t, driver, f, "person/1", 1, "wait_context")
	if !busy() {
		t.Fatal("a daemon with a route still to ask again may stop")
	}
	accept("news/1")
	requireRoute(t, driver, "news/1")
	if got := event("news/1"); got.Disposition != "wait_context" || wait().State != domain.WaitActive {
		t.Fatalf("control: ordinary input: %+v, wait %+v", got, wait())
	}
	var re *runtime.RouteError
	if err := driver.Route("person/1"); !errors.As(err, &re) || !re.Backoff || re.WorkID != "work/thread" {
		t.Fatalf("asked again inside its backoff: %+v", err)
	}
	f.Clock.Advance(time.Minute)
	requireTakenIn(t, driver, f, "person/1", 2, "wait_context")
	unanswered(t, driver, "person/1")
	f.Clock.Advance(time.Minute)
	requireRoute(t, driver, "person/1")
	if w := wait(); w.State != domain.WaitWoken || w.WakeEventID != "person/1" {
		t.Fatalf("the message did not wake the Work: %+v", w)
	}
	unanswered(t, driver)
	if busy() {
		t.Fatal("an answered route still counts as unanswered")
	}
	if got := queuedInput(t, driver); !slices.Equal(got, []domain.ID{"person/1", "news/1"}) {
		t.Fatalf("the woken turn reads %v", got)
	}
}

// Input the Wait matches wakes the Work at once, whichever Event's route is
// failing: an earlier one's or its own.
func TestAWaitTakesItsInputWhateverRouteFails(t *testing.T) {
	for _, failing := range []domain.ID{"person/1", "approval/1"} {
		t.Run(string(failing), func(t *testing.T) {
			driver, _, accept, wait, f := wakeFixture(t, failsFor(map[domain.ID]int{failing: always}))
			if failing == "person/1" {
				accept("person/1")
				requireTakenIn(t, driver, f, "person/1", 1, "wait_context")
			}
			// Of the type the wait matches.
			key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "thread"}
			applied := routingEvent(f, "approval/1", &key)
			if failing == "person/1" {
				applied = routingEvent(f, "applied/1", &key)
			}
			applied.Type = "fixture.applied"
			if err := driver.Accept(applied); err != nil {
				t.Fatal(err)
			}
			if failing == "person/1" {
				requireRoute(t, driver, applied.ID)
			} else {
				requireTakenIn(t, driver, f, applied.ID, 1, "wake")
			}
			if w := wait(); w.State != domain.WaitWoken || w.WakeEventID != applied.ID {
				t.Fatalf("the input the wait matches did not wake the Work: %+v", w)
			}
			// An attempt that has read the input leaves a late answer
			// nothing to wake.
			if _, err := driver.Start("work/thread"); err != nil {
				t.Fatal(err)
			}
			if got := queuedInput(t, driver); len(got) != 0 {
				t.Fatalf("left unread: %v", got)
			}
		})
	}
}

// A route that never answers is given up on as for any other Work: the input
// stays the Work's context, the record says why, and nothing was held up.
func TestARouteThatNeverAnswersIsGivenUpOn(t *testing.T) {
	driver, event, accept, wait, f := wakeFixture(t, failsFor(map[domain.ID]int{"person/1": always}))
	accept("person/1")
	for attempt := 1; ; attempt++ {
		re := requireTakenIn(t, driver, f, "person/1", attempt, "wait_context")
		later := "news/" + string(rune('a'+attempt))
		accept(later)
		requireRoute(t, driver, domain.ID(later))
		if re.DeadLettered {
			if attempt != runtime.DefaultMaxRouteFailures {
				t.Fatalf("given up on after %d failures", attempt)
			}
			break
		}
		f.Clock.Advance(runtime.DefaultRouteFailureWindow / 4)
	}
	unanswered(t, driver)
	requireRoute(t, driver, "person/1")
	rec, err := driver.Router.Decision(context.Background(), "person/1")
	if err != nil || rec.WorkID != "work/thread" || rec.Route != "default" || rec.Reason != runtime.RouteHandlerFailed || rec.Error != errRouteBusy.Error() || rec.Attempts != runtime.DefaultMaxRouteFailures {
		t.Fatalf("the record doesn't say why: %+v %v", rec, err)
	}
	if got := event("person/1"); got.Disposition != "wait_context" || wait().State != domain.WaitActive || queuedInput(t, driver)[0] != "person/1" {
		t.Fatalf("the input was lost: %+v, wait %+v", got, wait())
	}
}

// A failure that asking again can't mend is recorded at once.
func TestAWaitsInputWhoseRouteIsBrokenIsGivenUpOnAtOnce(t *testing.T) {
	driver, _, accept, wait, _ := wakeFixture(t, func(id domain.ID) error {
		if id == "person/1" {
			return extension.ErrInvalid
		}
		return nil
	})
	accept("person/1")
	var re *runtime.RouteError
	if err := driver.Route("person/1"); !errors.As(err, &re) || !re.TakenIn || !re.DeadLettered || re.Code != runtime.RouteHandlerInvalid {
		t.Fatalf("a broken route: %+v", err)
	}
	unanswered(t, driver)
	if wait().State != domain.WaitActive || !slices.Equal(queuedInput(t, driver), []domain.ID{"person/1"}) {
		t.Fatalf("the input was not kept: %v, wait %+v", queuedInput(t, driver), wait())
	}
}

// A late answer that the Event is not the Work's input, only its history or
// nothing to do with it, is heard too: the waiting Work doesn't read it, and
// gets the keys it was to be given.
func TestALateRouteAnswerThatItIsNotInput(t *testing.T) {
	opened := domain.CorrelationKey{Source: "fixture/account", ExternalID: "opened"}
	fails := failsFor(map[domain.ID]int{"attached": 1, "unmatched": 1})
	f, _ := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if err := fails(in.Event.Event.ID); err != nil {
			return extension.RouteDecision{}, err
		}
		d, err := routingDecision(in)
		switch in.Event.Event.ID {
		case "attached":
			d.Deliver, d.AttachKeys = extension.DeliverNone, []domain.CorrelationKey{opened}
		case "unmatched":
			return extension.Skip("not for this work"), nil
		}
		return d, err
	}), "queue"))
	driver := f.Driver.(*schedulerDriver)
	work := seedSchedulerWork(t, f, "thread")
	a, err := driver.Scheduler.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "thread"}
	if err := driver.Scheduler.Wait(context.Background(), a.Lease, domain.Wait{ID: "wait", AfterSequence: 1, Match: domain.EventMatch{Keys: []domain.CorrelationKey{key}, Types: []string{"fixture.applied"}}}, false); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"attached", "unmatched"} {
		requireAccept(t, f, id, &key)
		requireTakenIn(t, driver, f, domain.ID(id), 1, "wait_context")
	}
	f.Clock.Advance(time.Minute)
	requireRoute(t, driver, "attached")
	requireRoute(t, driver, "unmatched")
	if got := queuedInput(t, driver); len(got) != 0 {
		t.Fatalf("the Work is still to read %v", got)
	}
	unanswered(t, driver)
	routingRead(t, f, func(tx storage.Tx) error {
		w, err := tx.WorkByCorrelation(opened)
		if err != nil || w.ID != work || w.State != domain.WorkWaiting {
			t.Errorf("the key was not attached: %+v %v", w, err)
		}
		return nil
	})
	rec, err := driver.Router.Decision(context.Background(), "unmatched")
	if err != nil || rec.Policy != "unmatched" || len(rec.Refusals) != 1 || !strings.Contains(rec.Refusals[0].Reason, "not for this work") {
		t.Fatalf("the record doesn't say why: %+v %v", rec, err)
	}
}

// Work that ends before its route answers needs no answer.
func TestALateRouteAnswerForFinishedWorkIsForgotten(t *testing.T) {
	driver, _, accept, _, f := wakeFixture(t, failsFor(map[domain.ID]int{"person/1": always}))
	accept("person/1")
	requireTakenIn(t, driver, f, "person/1", 1, "wait_context")
	if err := driver.Router.Cancel(context.Background(), "work/thread"); err != nil {
		t.Fatal(err)
	}
	f.Clock.Advance(time.Minute)
	requireRoute(t, driver, "person/1")
	unanswered(t, driver)
}
