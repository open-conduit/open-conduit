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

// Events that only a route may make input (domain.Event.RouteOnly, #1829): with
// none that takes one, it is its Work's history and nothing more.

// acceptRouteOnly takes in id for the Work on key, for only a route to make
// input.
func (w *lateWork) acceptRouteOnly(id string, key domain.CorrelationKey) {
	w.t.Helper()
	e := routingEvent(w.f, id, &key)
	e.Type, e.RouteOnly = "fixture.applied", true
	if err := w.driver.Accept(e); err != nil {
		w.t.Fatal(err)
	}
}

// kept checks that id is in the Work's history and is no input of its, and that
// its record says why, with what each route answered.
func (w *lateWork) kept(id domain.ID) {
	w.t.Helper()
	if a := w.event(id); !a.Routed || a.Disposition != extension.DispositionAttach || a.RoutedWorkID != lateWorkID || !w.history(id) || slices.Contains(w.queued(), id) {
		w.t.Fatalf("%s is not the Work's history alone: %+v, queued %v", id, a, w.queued())
	}
	w.read(func(tx storage.Tx) error {
		rec, ok, err := runtime.RouteDecisionInTx(tx, id)
		if err != nil || !ok || rec.Reason != runtime.ReasonRouteOnly || rec.Route != "" || rec.WorkID != lateWorkID || len(rec.Refusals) != 1 || rec.Refusals[0].Reason != "not for this work" {
			w.t.Errorf("%s's record: %v %+v, %v", id, ok, rec, err)
		}
		return err
	})
}

// Whatever the Work is doing when the Event arrives, and though a route fails on
// it first, no Wait takes one that no route does. What the same route passes on,
// and an unmarked Event it doesn't, wake the Wait as ever.
func TestAnEventForARouteAloneWakesNothingUnrouted(t *testing.T) {
	for _, failing := range []bool{false, true} {
		for _, during := range []bool{false, true} {
			name := "while it waits"
			if during {
				name = "during the turn"
			}
			if failing {
				name += ", after its route failed"
			}
			t.Run(name, func(t *testing.T) {
				times := map[domain.ID]int{}
				if failing {
					times["skipped/marked"] = 1
				}
				w := newLateWork(t, failsFor(times))
				seen := w.latest()
				var wait domain.ID
				if !during {
					wait = w.park(false, "fixture.applied")
				}
				w.acceptRouteOnly("skipped/marked", w.key)
				if failing {
					if err := w.driver.Route("skipped/marked"); !errors.Is(err, errRouteBusy) {
						t.Fatalf("control: the route answered: %v", err)
					}
				}
				if during {
					wait = w.parkAfter(seen, false, "fixture.applied")
				}
				w.wokenBy(wait, "")
				w.f.Clock.Advance(time.Minute)
				requireRoute(t, w.driver, "skipped/marked")
				w.wokenBy(wait, "")
				w.kept("skipped/marked")

				w.accept("skipped/plain", "fixture.applied")
				requireRoute(t, w.driver, "skipped/plain")
				w.wokenBy(wait, "skipped/plain")
				if got := w.start(); !slices.Equal(got, []domain.ID{"skipped/plain"}) {
					t.Fatalf("the woken turn reads %v", got)
				}
				wait = w.park(false, "fixture.applied")
				w.acceptRouteOnly("accepted/marked", w.key)
				requireRoute(t, w.driver, "accepted/marked")
				w.wokenBy(wait, "accepted/marked")
			})
		}
	}
}

// One that arrived before the Work owned its key is asked about again, as any
// other a Wait would take is, and the copy is still for a route alone.
func TestAnEventForARouteAloneStaysSoWhenRoutedAgain(t *testing.T) {
	late := domain.CorrelationKey{Source: "fixture/account", ExternalID: "late"}
	for _, taken := range []bool{false, true} {
		w := startLateWork(t, "reopen", routingOptions(routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
			e := in.Event.Event
			if *e.CorrelationKey == late && (in.Work == nil || !taken) {
				return extension.Skip("not for this work"), nil
			}
			d, err := routingDecision(in)
			if e.Type == "fixture.opened" {
				d.AttachKeys, d.Deliver = []domain.CorrelationKey{late}, extension.DeliverNone
			}
			return d, err
		}), "queue"))
		seen := w.latest()
		w.acceptRouteOnly("news", late)
		requireRoute(t, w.driver, "news")
		if a := w.event("news"); a.Disposition != extension.DispositionUnmatched || a.RoutedWorkID != "" {
			t.Fatalf("with no Work to be history of: %+v", a)
		}
		w.accept("opened", "fixture.opened")
		requireRoute(t, w.driver, "opened")
		wait := domain.Wait{ID: "wait/late", AfterSequence: seen, Match: domain.EventMatch{Keys: []domain.CorrelationKey{late}, Types: []string{"fixture.applied"}}}
		if err := w.driver.Scheduler.Wait(context.Background(), w.lease, wait, false); err != nil {
			t.Fatal(err)
		}
		w.wokenBy(wait.ID, "")
		var again []domain.AcceptedEvent
		w.read(func(tx storage.Tx) (err error) { again, err = tx.UnroutedEvents(0, 0); return err })
		if len(again) != 1 || !again[0].Event.RouteOnly {
			t.Fatalf("to be routed again: %+v, want the news once, still for a route alone", again)
		}
		id := again[0].Event.ID
		requireRoute(t, w.driver, id)
		if taken {
			w.wokenBy(wait.ID, id)
			continue
		}
		w.wokenBy(wait.ID, "")
		w.kept(id)
	}
}

// A trace says what routing would do with one: nothing, for a Work that waits
// for it or one that is running, with no route to take it.
func TestATraceOfAnEventForARouteAlone(t *testing.T) {
	w := newLateWork(t, failsFor(nil))
	check := func(when string, id domain.ID, only bool, kind, says string) {
		t.Helper()
		e := routingEvent(w.f, string(id), &w.key)
		e.Type, e.RouteOnly = "fixture.applied", only
		tr, err := w.driver.Router.Trace(context.Background(), "routing-scope", e, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tr.Effect.Kind != kind || !strings.Contains(tr.Effect.Detail, says) {
			t.Fatalf("%s, %s (marked %v): %+v, want %s saying %q", when, id, only, tr.Effect, kind, says)
		}
	}
	const says = "only a route may make this event input"
	check("running", "skipped/1", true, runtime.EffectAttach, says)
	check("running", "skipped/1", false, runtime.EffectUnmatched, "no route matched")
	w.park(false, "fixture.applied")
	check("waiting", "skipped/1", true, runtime.EffectAttach, says)
	check("waiting", "skipped/1", false, runtime.EffectWake, "")
	check("waiting", "accepted/1", true, runtime.EffectWake, "")
	check("waiting", "attached/1", true, runtime.EffectAttach, "default attaches its keys")
}

// Finished Work's input is terminal, marked or not.
func TestAnEventForARouteAloneOfFinishedWork(t *testing.T) {
	f := routingFixture(t, "reopen", conformance.RuntimeOptions{Routes: []conformance.RuntimeRoute{{Route: domain.Route{Name: "default", ActivePolicy: "queue"}, Handler: routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if in.Event.Event.RouteOnly {
			return extension.Skip("not for this work"), nil
		}
		return routingDecision(in)
	})}}})
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "thread"}
	requireAccept(t, f, "start", &key)
	requireRoute(t, f.Driver, "start")
	routingRead(t, f, func(tx storage.Tx) error {
		w, err := tx.Work(lateWorkID)
		if err != nil {
			return err
		}
		w.State = domain.WorkCancelled
		return tx.PutWork(w, w.Revision)
	})
	e := routingEvent(f, "late", &key)
	e.RouteOnly = true
	if err := f.Driver.Accept(e); err != nil {
		t.Fatal(err)
	}
	requireRoute(t, f.Driver, "late")
	routingRead(t, f, func(tx storage.Tx) error {
		a, err := tx.Event("late")
		if err == nil && a.Disposition != "terminal" {
			t.Errorf("recorded as %q", a.Disposition)
		}
		return err
	})
}
