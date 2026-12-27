package runtime_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// Events that arrive before a Work owns their key (#1777): no turn reads one,
// and no Wait takes one, that the routes haven't decided for that Work.

// An Event on a key no Work owns is routed after the earlier ones on it, which
// may start the Work it is for. It is held while the first can't be routed, for
// whatever reason, and holds up nothing on another key.
func TestAnEventBeforeItsWorkFollowsTheOnesBeforeIt(t *testing.T) {
	ctx := context.Background()
	const scope = domain.ID("routing-scope")
	panics := errors.New("the route panics")
	for _, tc := range []struct {
		name  string
		fails error
		// started says the first Event starts the Work in the end.
		started bool
		held    func(error) bool
	}{
		{"its route fails", errRouteBusy, true, func(err error) bool {
			var re *runtime.RouteError
			return errors.As(err, &re) && re.EventID == "first" && re.Attempts == 1
		}},
		{"its scope is disabled", nil, true, func(err error) bool { return errors.Is(err, runtime.ErrScopeInactive) }},
		{"it is given up on", panics, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failing := tc.fails
			var asked []domain.ID
			f := routingFixture(t, "reopen", routingOptions(routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
				id := in.Event.Event.ID
				if id == "first" && failing != nil {
					if failing == panics {
						panic(panics)
					}
					return extension.RouteDecision{}, failing
				}
				asked = append(asked, id)
				if in.Work == nil && strings.HasPrefix(string(id), "news/") {
					return extension.Skip("starts nothing"), nil
				}
				return routingDecision(in)
			}), "queue"))
			router := f.Driver.(*routingDriver).Router
			key, other := domain.CorrelationKey{Source: "fixture/account", ExternalID: "thread"}, domain.CorrelationKey{Source: "fixture/account", ExternalID: "other"}
			requireAccept(t, f, "first", &key)
			requireAccept(t, f, "news/1", &key)
			requireAccept(t, f, "news/2", &key)
			requireAccept(t, f, "elsewhere", &other)
			enable := func(on bool) {
				routingRead(t, f, func(tx storage.Tx) error { return runtime.SyncScopeStatesInTx(tx, map[domain.ID]bool{scope: on}) })
			}
			event := func(id domain.ID) (a domain.AcceptedEvent) {
				routingRead(t, f, func(tx storage.Tx) (err error) { a, err = tx.Event(id); return err })
				return a
			}
			if tc.held != nil {
				enable(tc.fails != nil)
				for range 2 { // the second time inside the backoff
					for _, id := range []domain.ID{"news/1", "news/2"} {
						if err := router.Route(ctx, id); !tc.held(err) || event(id).Routed {
							t.Fatalf("%s wasn't held for the event before it: %v", id, err)
						}
					}
				}
				if len(asked) != 0 && tc.fails != nil {
					t.Fatalf("the route was asked about %v ahead of the event before", asked)
				}
				enable(true)
				requireRoute(t, f.Driver, "elsewhere")
			}
			if !tc.started {
				requireRoute(t, f.Driver, "news/2")
				for _, id := range []domain.ID{"news/1", "news/2"} {
					if a := event(id); a.Disposition != extension.DispositionUnmatched || a.RoutedWorkID != "" {
						t.Fatalf("%s, once the first was given up on: %+v", id, a)
					}
				}
				return
			}
			failing = nil
			f.Clock.Advance(time.Minute)
			asked = nil
			requireRoute(t, f.Driver, "news/1") // after the first, which it brings along
			requireRoute(t, f.Driver, "news/2")
			if want := []domain.ID{"first", "news/1", "news/2"}; !slices.Equal(asked, want) {
				t.Fatalf("the route was asked about %v, want %v", asked, want)
			}
			inputs, err := router.PendingInputs(ctx, "work/thread")
			if err != nil || len(inputs) != 3 {
				t.Fatalf("the Work is to read %+v, %v", inputs, err)
			}
		})
	}
}

// An Event in no Scope has no routes to start Work with, so it holds up nothing.
func TestAnEventInNoScopeHoldsNoOtherOnItsKey(t *testing.T) {
	f := routingFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "thread"}
	routingRead(t, f, func(tx storage.Tx) error {
		_, _, err := tx.AcceptEvent(routingEvent(f, "unscoped", &key))
		return err
	})
	requireAccept(t, f, "start", &key)
	requireRoute(t, f.Driver, "start")
	routingRead(t, f, func(tx storage.Tx) error { _, err := tx.Work("work/thread"); return err })
}

// News on a key that is attached to a Work only once it has begun to arrive, as
// a pull request's may be to the Work that opened it: a Wait for it has the
// routes asked again, and is judged on what they say of it for this Work.
func TestAWaitHasNewsFromBeforeItsKeyRoutedAgain(t *testing.T) {
	late := domain.CorrelationKey{Source: "fixture/account", ExternalID: "late"}
	for typ, want := range map[string]struct {
		disposition string
		wakes       bool
	}{
		"fixture.erased":   {"", false},
		"fixture.accepted": {"wake", true},
		"fixture.skipped":  {"wake", true}, // which keeps an Event from no Wait
		"fixture.attached": {extension.DispositionAttach, false},
		"fixture.unasked":  {"", false},
	} {
		t.Run(typ, func(t *testing.T) {
			var first []bool // whether the route was told that the news is of something new
			w := startLateWork(t, "reopen", routingOptions(routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
				e := in.Event.Event
				if *e.CorrelationKey == late {
					first = append(first, !e.Revises)
				}
				if in.Work == nil && *e.CorrelationKey == late {
					return extension.Skip("starts nothing"), nil
				}
				d, err := routingDecision(in)
				switch e.Type {
				case "fixture.opened":
					d.AttachKeys, d.Deliver = []domain.CorrelationKey{late}, extension.DeliverNone
				case "fixture.skipped":
					return extension.Skip("not for this work"), nil
				case "fixture.attached":
					d.Deliver = extension.DeliverNone
				}
				return d, err
			}), "queue"))
			seen := w.latest()
			news := routingEvent(w.f, "news", &late)
			news.Type, news.Revises = typ, true
			w.read(func(tx storage.Tx) error { // as an ingress accepts another version of an item
				if _, _, err := tx.AcceptEvent(news); err != nil {
					return err
				}
				return tx.SetEventScope("news", "routing-scope")
			})
			requireRoute(t, w.driver, "news")
			if typ == "fixture.erased" { // as with other Work the key was once of
				w.read(func(tx storage.Tx) error {
					return tx.EraseEvent("news", domain.Erasure{By: "operator:alice", At: w.f.Clock.Now()})
				})
			}
			w.accept("opened", "fixture.opened")
			requireRoute(t, w.driver, "opened")
			wait := domain.Wait{ID: "wait/late", AfterSequence: seen, Match: domain.EventMatch{Keys: []domain.CorrelationKey{w.key, late}, Types: []string{"fixture.accepted", "fixture.skipped", "fixture.attached", "fixture.erased"}}}
			if err := w.driver.Scheduler.Wait(context.Background(), w.lease, wait, false); err != nil {
				t.Fatal(err)
			}
			w.wokenBy(wait.ID, "")
			w.wokenBy(wait.ID, "")
			var again []domain.AcceptedEvent
			w.read(func(tx storage.Tx) (err error) { again, err = tx.UnroutedEvents(0, 0); return err })
			if want.disposition == "" {
				if len(again) != 0 {
					t.Fatalf("news no Wait asks for is routed again: %+v", again)
				}
				return
			}
			if len(again) != 1 || again[0].Event.Type != typ {
				t.Fatalf("to be routed again: %+v, want the news once", again)
			}
			id := again[0].Event.ID
			requireRoute(t, w.driver, id)
			woken := domain.ID("")
			if want.wakes {
				woken = id
			}
			w.wokenBy(wait.ID, woken)
			if a := w.event(id); a.Disposition != want.disposition || a.RoutedWorkID != lateWorkID {
				t.Fatalf("decided for the Work as %+v", a)
			}
			if !slices.Equal(first, []bool{false, false}) {
				t.Fatalf("the route was told the news is new: %v", first)
			}
			if a := w.event("news"); a.Disposition != extension.DispositionUnmatched || a.RoutedWorkID != "" {
				t.Fatalf("the first decision changed: %+v", a)
			}
			if want.wakes {
				if got := w.start(); !slices.Equal(got, []domain.ID{id}) {
					t.Fatalf("the woken turn reads %v, want %v", got, id)
				}
			}
		})
	}
}

// What was routed to finished Work is no news to the one that succeeds it, even
// when that was opened by an earlier Event whose route answered late.
func TestASuccessorsWaitTakesNothingRoutedToItsPredecessor(t *testing.T) {
	ctx := context.Background()
	next := domain.CorrelationKey{Source: "fixture/account", ExternalID: "thread/2"}
	busy := true
	f, _ := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if in.Event.Event.ID == "opener" && busy {
			return extension.RouteDecision{}, errRouteBusy
		}
		if in.Work != nil && in.Work.State.Terminal() {
			return extension.RouteDecision{Match: true, Successor: true, CreateID: "work/next", Kind: "fixture.work", AttachKeys: []domain.CorrelationKey{next}}, nil
		}
		return routingDecision(in)
	}), "queue"))
	d := f.Driver.(*schedulerDriver)
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "thread"}
	seedSchedulerWork(t, f, "thread")
	w := &lateWork{t: t, f: f, driver: d, key: key}
	w.start()
	w.park(false, "fixture.never")
	w.accept("opener", "fixture.changed")
	if err := d.Route("opener"); !errors.Is(err, errRouteBusy) {
		t.Fatalf("control: the opener's route answered: %v", err)
	}
	w.accept("predecessors", "fixture.changed")
	requireRoute(t, d, "predecessors")
	control, err := runtime.NewControl(f.Store, f.Clock.Now, d.Router, d.Scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	var work domain.Work
	w.read(func(tx storage.Tx) (err error) { work, err = tx.Work(lateWorkID); return err })
	if _, err := control.CancelWork(ctx, lateWorkID, work.Revision, "done with", "cancel"); err != nil {
		t.Fatal(err)
	}
	busy = false
	f.Clock.Advance(time.Minute)
	requireRoute(t, d, "opener")
	a, err := d.Scheduler.Start(ctx, "work/next")
	if err != nil {
		t.Fatal(err)
	}
	wait := domain.Wait{ID: "wait/next", AfterSequence: w.event("opener").Sequence, Match: domain.EventMatch{Keys: []domain.CorrelationKey{next}, Types: []string{"fixture.changed"}}}
	if err := d.Scheduler.Wait(ctx, a.Lease, wait, false); err != nil {
		t.Fatal(err)
	}
	w.wokenBy(wait.ID, "")
	w.accept("successors", "fixture.changed")
	requireRoute(t, d, "successors")
	w.wokenBy(wait.ID, "successors")
}
