package runtime_test

import (
	"context"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// wakeFixture is Work parked on a wait for "fixture.applied", whose route
// wakes it for "person/" input, only attaches "approval/" input and passes
// the rest on. failing, when given, is asked first, and fails the route.
func wakeFixture(t *testing.T, failing ...func(domain.ID) error) (*schedulerDriver, func(id string) domain.AcceptedEvent, func(id string), func() domain.Wait, conformance.RuntimeFixture) {
	t.Helper()
	f, _ := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		for _, fails := range failing {
			if err := fails(in.Event.Event.ID); err != nil {
				return extension.RouteDecision{}, err
			}
		}
		d, err := routingDecision(in)
		id := string(in.Event.Event.ID)
		d.Wake = strings.HasPrefix(id, "person/")
		if strings.HasPrefix(id, "approval/") {
			d.Deliver = extension.DeliverNone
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
	var after uint64
	routingRead(t, f, func(tx storage.Tx) (err error) { after, err = tx.LatestSequence(); return err })
	if err := driver.Scheduler.Wait(context.Background(), a.Lease, domain.Wait{ID: "wait", AfterSequence: after, Match: domain.EventMatch{Keys: []domain.CorrelationKey{key}, Types: []string{"fixture.applied"}}}, false); err != nil {
		t.Fatal(err)
	}
	accept := func(id string) {
		t.Helper()
		e := routingEvent(f, id, &key)
		if strings.HasPrefix(id, "approval/") {
			// The type the wait matches.
			e.Type = "fixture.applied"
		}
		if err := f.Driver.Accept(e); err != nil {
			t.Fatal(err)
		}
	}
	event := func(id string) (out domain.AcceptedEvent) {
		routingRead(t, f, func(tx storage.Tx) (err error) { out, err = tx.Event(domain.ID(id)); return err })
		return out
	}
	wait := func() (out domain.Wait) {
		routingRead(t, f, func(tx storage.Tx) (err error) { out, err = tx.Wait("wait"); return err })
		return out
	}
	return driver, event, accept, wait, f
}

// The trace says what routing then does: a message wakes the Work from a
// wait it doesn't match, and an attached Event doesn't.
func TestWakingInputWakesAWaitItDoesNotMatch(t *testing.T) {
	driver, event, accept, wait, _ := wakeFixture(t)
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "thread"}
	accept("approval/1")
	requireRoute(t, driver, "approval/1")
	if err := driver.Scheduler.Wake(context.Background(), "wait"); err != nil {
		t.Fatal(err)
	}
	if got := event("approval/1"); got.Disposition != extension.DispositionAttach || wait().State != domain.WaitActive {
		t.Fatalf("an attached event: %+v, wait %+v", got, wait())
	}
	e := event("approval/1").Event
	e.ID, e.DeliveryID, e.Type, e.CorrelationKey = "person/trace", "person/trace", "fixture.changed", &key
	if trace, err := driver.Router.Trace(context.Background(), "routing-scope", e, nil); err != nil || trace.Effect.Kind != runtime.EffectWake {
		t.Fatalf("trace: %+v %v", trace.Effect, err)
	}
	accept("person/1")
	requireRoute(t, driver, "person/1")
	if w := wait(); w.State != domain.WaitWoken || w.WakeEventID != "person/1" {
		t.Fatalf("the message did not wake the Work: %+v", w)
	}
}

// A message still unrouted when a later Event is routed is asked about
// itself, not swept in behind that Event as context.
func TestWakingInputIsNotSweptInAsContext(t *testing.T) {
	driver, event, accept, wait, _ := wakeFixture(t)
	accept("person/1")
	accept("news/1")
	requireRoute(t, driver, "news/1")
	if w := wait(); w.State != domain.WaitWoken || w.WakeEventID != "person/1" {
		t.Fatalf("the earlier message did not wake the Work: %+v", w)
	}
	if got := event("news/1"); !got.Routed || got.Disposition != "queue" {
		t.Fatalf("the later event: %+v", got)
	}
}

// A person's message to the Work wakes it from any wait, though its route
// didn't ask for that. Another operator Event that names the Work is kept as context, as the
// wait decides.
func TestOperatorMessageWakesAnyWait(t *testing.T) {
	driver, event, _, wait, f := wakeFixture(t)
	control, err := runtime.NewControl(f.Store, f.Clock.Now, driver.Router, driver.Scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	send := func(typ string) domain.AcceptedEvent {
		t.Helper()
		a, _, err := control.SubmitEvent(context.Background(), runtime.ManualEvent{ScopeID: "routing-scope", WorkID: wait().WorkID, Type: typ, DeliveryID: typ, Data: domain.Payload{Schema: extension.SchemaOperatorMessage, Data: []byte(`{"text":"any news?"}`)}})
		if err != nil {
			t.Fatal(err)
		}
		return event(string(a.Event.ID))
	}
	if got := send("operator.note"); got.Disposition != "wait_context" || wait().State != domain.WaitActive {
		t.Fatalf("an operator's other event: %+v, wait %+v", got, wait())
	}
	a := send(extension.TypeOperatorMessage)
	if w := wait(); w.State != domain.WaitWoken || w.WakeEventID != a.Event.ID {
		t.Fatalf("the message did not wake the Work: %+v", w)
	}
}
