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

// An Event whose names disagree (#1354): the door refuses it, and one already
// in the store is settled as failed the first time routing meets it.

var (
	namedKey   = domain.CorrelationKey{Source: "fixture/account", ExternalID: "named"}
	othersKey  = domain.CorrelationKey{Source: "fixture/account", ExternalID: "other"}
	foreignKey = domain.CorrelationKey{Source: "fixture/account", ExternalID: "foreign"}
	unownedKey = domain.CorrelationKey{Source: "fixture/account", ExternalID: "unowned"}
)

// identityFixture has Work work/named and work/other in the fixture's Scope,
// each owning the key of its name, and work/foreign in another Scope.
func identityFixture(t *testing.T) (conformance.RuntimeFixture, *schedulerDriver, *runtime.Control) {
	t.Helper()
	f, _ := schedulerFixture(t, "persistent", routingOptions(routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if in.Event.Event.Type == "fixture.failing" {
			return extension.RouteDecision{}, errors.New("the route is failing")
		}
		return routingDecision(in)
	}), "queue"))
	seedSchedulerWork(t, f, "named")
	seedSchedulerWork(t, f, "other")
	routingRead(t, f, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "foreign-scope", Name: "foreign"}, 0); err != nil {
			return err
		}
		return tx.PutWork(domain.Work{ID: "work/foreign", Kind: "fixture.work", ScopeID: "foreign-scope", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{foreignKey}}, 0)
	})
	driver := f.Driver.(*schedulerDriver)
	control, err := runtime.NewControl(f.Store, f.Clock.Now, driver.Router, driver.Scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	return f, driver, control
}

func TestOperatorEventWhoseNamesDisagreeIsRefused(t *testing.T) {
	f, _, control := identityFixture(t)
	ctx := context.Background()
	submit := func(delivery string, work domain.ID, key *domain.CorrelationKey) (domain.AcceptedEvent, error) {
		a, _, err := control.SubmitEvent(ctx, runtime.ManualEvent{ScopeID: "routing-scope", WorkID: work, CorrelationKey: key, Type: "operator.reply", DeliveryID: delivery})
		return a, err
	}
	for name, key := range map[string]*domain.CorrelationKey{"no Work's key": &unownedKey, "another Work's key": &othersKey} {
		_, err := submit(name, "work/named", key)
		var conflict *runtime.IdentityError
		if !errors.As(err, &conflict) || !errors.Is(err, storage.ErrConflict) || conflict.Work != "work/named" {
			t.Fatalf("%s: %v", name, err)
		}
		for _, want := range []string{"work_id and correlation_key disagree", "work/named", key.Source + "/" + key.ExternalID} {
			if !strings.Contains(conflict.Reason, want) {
				t.Errorf("%s: the refusal %q doesn't say %q", name, conflict.Reason, want)
			}
		}
	}
	routingRead(t, f, func(tx storage.Tx) error {
		all, err := tx.Events(0, 0)
		if slices.ContainsFunc(all, func(a domain.AcceptedEvent) bool { return a.Event.Source == runtime.ManualSource }) {
			t.Errorf("a refused Event was stored: %+v", all)
		}
		return err
	})
	// The control: either name on its own, and both when they agree.
	for name, send := range map[string]struct {
		work domain.ID
		key  *domain.CorrelationKey
	}{"work": {"work/named", nil}, "key": {"", &namedKey}, "both": {"work/named", &namedKey}} {
		if a, err := submit("agrees/"+name, send.work, send.key); err != nil || a.RoutedWorkID != "work/named" {
			t.Errorf("%s: routed to %q, %v", name, a.RoutedWorkID, err)
		}
	}
}

// Every way an Event's names can disagree is settled the first time routing
// meets it, by itself or as input ahead of a later Event, which then routes in
// the same call.
func TestStoredEventWhoseNamesDisagreeIsSettledWhenMet(t *testing.T) {
	for _, c := range []struct {
		name, reason string
		event        func(*domain.Event)
		scope        domain.ID // recorded, when set
		work         domain.ID // the record names
		history      bool      // in work/named's
		ahead        bool      // holds work/named's later input
	}{
		{name: "a key no Work owns", reason: "no Work owns the key", work: "work/named", history: true, ahead: true,
			event: func(e *domain.Event) { e.WorkID, e.CorrelationKey = "work/named", &unownedKey }},
		{name: "another Work's key", reason: "another Work owns the key", work: "work/named", history: true, ahead: true,
			event: func(e *domain.Event) { e.WorkID, e.CorrelationKey = "work/named", &othersKey }},
		{name: "this Work's key on another's Event", reason: "another Work owns the key", work: "work/other", ahead: true,
			event: func(e *domain.Event) { e.WorkID, e.CorrelationKey = "work/other", &namedKey }},
		{name: "a key owned in another scope", reason: "is in another scope", scope: "routing-scope",
			event: func(e *domain.Event) { e.CorrelationKey = &foreignKey }},
		{name: "Work in another scope", reason: "scope_id and work_id disagree", work: "work/named", history: true, ahead: true, scope: "foreign-scope",
			event: func(e *domain.Event) { e.WorkID = "work/named" }},
	} {
		for _, first := range []domain.ID{"disagrees", "later"} {
			if first == "later" && !c.ahead {
				continue
			}
			t.Run(c.name+"/"+string(first)+" first", func(t *testing.T) {
				f, driver, _ := identityFixture(t)
				ctx := context.Background()
				e := routingEvent(f, "disagrees", nil)
				c.event(&e)
				routingRead(t, f, func(tx storage.Tx) error {
					_, _, err := tx.AcceptEvent(e)
					if err == nil && c.scope != "" {
						err = tx.SetEventScope(e.ID, c.scope)
					}
					return err
				})
				requireAccept(t, f, "later", &namedKey)
				err := driver.Router.Route(ctx, first)
				if first == "later" && err != nil {
					t.Fatalf("later input is held: %v", err)
				}
				var re *runtime.RouteError
				if first == "disagrees" && (!errors.As(err, &re) || re.Code != runtime.RouteIdentityConflict || !re.DeadLettered) {
					t.Fatalf("not settled when met: %v", err)
				}
				if err = driver.Router.Route(ctx, "later"); err != nil {
					t.Fatal(err)
				}
				rec, err := driver.Router.Decision(ctx, e.ID)
				if err != nil || rec.Policy != runtime.DispositionFailed || rec.Reason != runtime.RouteIdentityConflict || !strings.Contains(rec.Error, c.reason) || rec.WorkID != c.work {
					t.Errorf("record %+v, %v; want Work %q and a reason with %q", rec, err, c.work, c.reason)
				}
				if c.work == "" && strings.Contains(rec.Error, "work/foreign") {
					t.Errorf("the record tells one scope of another's Work: %q", rec.Error)
				}
				routingRead(t, f, func(tx storage.Tx) error {
					a, err := tx.Event(e.ID)
					if err != nil {
						return err
					}
					if !a.Routed || a.Disposition != runtime.DispositionFailed || a.RoutedWorkID != "" {
						t.Errorf("settled as %q on %q", a.Disposition, a.RoutedWorkID)
					}
					if scope, err := runtime.EventScopeInTx(tx, a); err != nil || scope == "" {
						t.Errorf("it can't be read: scope %q, %v", scope, err)
					}
					if a, err = tx.Event("later"); err != nil || a.RoutedWorkID != "work/named" {
						t.Errorf("later input went to %q, %v", a.RoutedWorkID, err)
					}
					history, err := tx.WorkEvents("work/named", 0, 0)
					if in := slices.ContainsFunc(history, func(a domain.AcceptedEvent) bool { return a.Event.ID == e.ID }); in != c.history {
						t.Errorf("in the Work's history: %v, want %v", in, c.history)
					}
					return err
				})
			})
		}
	}
}

// It doesn't wait its turn behind the Work's earlier input, which a failing
// route can keep for as long as it fails.
func TestEventWhoseNamesDisagreeIsSettledAheadOfHeldInput(t *testing.T) {
	f, driver, _ := identityFixture(t)
	ctx := context.Background()
	held := routingEvent(f, "held", &namedKey)
	held.Type = "fixture.failing"
	if err := driver.Accept(held); err != nil {
		t.Fatal(err)
	}
	if err := driver.Router.Route(ctx, held.ID); err == nil {
		t.Fatal("control: the failing route decided the Event")
	}
	e := routingEvent(f, "disagrees", &unownedKey)
	e.WorkID = "work/named"
	routingRead(t, f, func(tx storage.Tx) error { _, _, err := tx.AcceptEvent(e); return err })
	_ = driver.Router.Route(ctx, e.ID)
	routingRead(t, f, func(tx storage.Tx) error {
		a, err := tx.Event(e.ID)
		if err == nil && a.Disposition != runtime.DispositionFailed {
			t.Errorf("left %+v behind the held input", a)
		}
		if a, err = tx.Event(held.ID); err == nil && a.Routed {
			t.Errorf("the held input was routed as %q", a.Disposition)
		}
		return err
	})
}

// A timer armed before the door refused such an Event is reported, not passed
// over in silence at every poll.
func TestTimerWhoseEventNamesDisagreeIsReported(t *testing.T) {
	f, _, _ := identityFixture(t)
	timers, err := runtime.NewTimers(f.Store, f.Clock.Now, runtime.TimerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e := routingEvent(f, "due", &unownedKey)
	e.WorkID = "work/named"
	timer := domain.Timer{ID: "timer", FireAt: f.Clock.Now().Add(time.Minute), Event: e}
	if err = timers.Arm(context.Background(), "routing-scope", timer, 0); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("armed a timer whose Event would be refused: %v", err)
	}
	routingRead(t, f, func(tx storage.Tx) error { return tx.PutTimer(timer, 0) })
	f.Clock.Advance(time.Minute)
	due, err := timers.Due(context.Background(), 10)
	if err != nil || len(due) != 1 || due[0].Diagnostic != "invalid_timer" {
		t.Fatalf("due: %+v, %v", due, err)
	}
}
