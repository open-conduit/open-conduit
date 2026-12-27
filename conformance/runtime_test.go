package conformance_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/conformance/reference"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

func TestReferenceRuntime(t *testing.T) { conformance.RunRuntime(t, reference.NewRuntime) }

type brokenWake struct{ conformance.RuntimeDriver }

func (b brokenWake) Wake(domain.ID) error { return nil }

// judgesUnrouted is a runtime whose sweep takes an Event as input before its
// route is asked.
type judgesUnrouted struct {
	conformance.RuntimeDriver
	store storage.Store
	now   func() time.Time
}

func (d judgesUnrouted) Wake(id domain.ID) error {
	if err := d.store.Transact(context.Background(), storage.Guard{Now: d.now()}, func(tx storage.Tx) error {
		w, err := tx.Wait(id)
		if err != nil {
			return err
		}
		events, err := tx.Events(w.AfterSequence, 0)
		if err != nil {
			return err
		}
		for _, a := range events {
			if !a.Routed {
				if err := tx.MarkRouted(a.Event.ID, w.WorkID, "wake"); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return d.RuntimeDriver.Wake(id)
}

// scansPast is a runtime whose sweep never looks again at what it saw, though
// it was not yet routed.
type scansPast struct {
	conformance.RuntimeDriver
	swept bool
}

func (d *scansPast) Wake(id domain.ID) error {
	if d.swept {
		return nil
	}
	d.swept = true
	return d.RuntimeDriver.Wake(id)
}

// neverSettles is a runtime that leaves Work completed ahead of unrouted
// input ready, though none of that input was for it.
type neverSettles struct{ conformance.RuntimeDriver }

func (neverSettles) Settle() error { return nil }

// completesEarly is a runtime that settles such Work without waiting for
// its input to be routed.
type completesEarly struct {
	conformance.RuntimeDriver
	store storage.Store
	now   func() time.Time
}

func (b completesEarly) Settle() error {
	return b.store.Transact(context.Background(), storage.Guard{Now: b.now()}, func(tx storage.Tx) error {
		works, err := tx.ListWorks()
		if err != nil {
			return err
		}
		for _, w := range works {
			if w.State == domain.WorkReady {
				w.State = domain.WorkCompleted
				if err := tx.PutWork(w, w.Revision); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// refusesCompletion is a runtime that won't record a finished attempt while
// input for its Work is unrouted, which strands the attempt when that input
// is waiting for it to end.
type refusesCompletion struct {
	conformance.RuntimeDriver
	store storage.Store
	now   func() time.Time
}

func (b refusesCompletion) Complete(ref domain.LeaseRef) error {
	err := b.store.Transact(context.Background(), storage.Guard{Now: b.now()}, func(tx storage.Tx) error {
		events, err := tx.UnroutedEvents(0, 1)
		if err == nil && len(events) > 0 {
			return storage.ErrConflict
		}
		return err
	})
	if err != nil {
		return err
	}
	return b.RuntimeDriver.Complete(ref)
}

// takesAnything is a runtime that accepts an Event whatever it names.
type takesAnything struct {
	conformance.RuntimeDriver
	store storage.Store
	now   func() time.Time
}

func (d takesAnything) Accept(e domain.Event) error {
	return d.store.Transact(context.Background(), storage.Guard{Now: d.now()}, func(tx storage.Tx) error {
		_, _, err := tx.AcceptEvent(e)
		return err
	})
}

// refusesForever is a runtime that refuses to route an Event whose Work and
// key disagree and leaves it unrouted, each time it is asked.
type refusesForever struct {
	conformance.RuntimeDriver
	store storage.Store
	now   func() time.Time
}

func (d refusesForever) Route(id domain.ID) error {
	err := d.store.Transact(context.Background(), storage.Guard{Now: d.now()}, func(tx storage.Tx) error {
		a, err := tx.Event(id)
		if err != nil || a.Routed || a.Event.WorkID == "" || a.Event.CorrelationKey == nil {
			return err
		}
		if w, err := tx.WorkByCorrelation(*a.Event.CorrelationKey); err != nil || w.ID != a.Event.WorkID {
			return storage.ErrInvalid
		}
		return nil
	})
	if err != nil {
		return err
	}
	return d.RuntimeDriver.Route(id)
}

// forgetsFailedRoute is a runtime that never asks a route again about an Event
// it failed on while the Work waited.
type forgetsFailedRoute struct {
	conformance.RuntimeDriver
	failed map[domain.ID]bool
}

func (d forgetsFailedRoute) Route(id domain.ID) error {
	if d.failed[id] {
		return nil
	}
	err := d.RuntimeDriver.Route(id)
	d.failed[id] = err != nil
	return err
}

// takesInUnanswered is a runtime whose Wait takes an Event in at once when its
// route fails.
type takesInUnanswered struct {
	conformance.RuntimeDriver
	store storage.Store
	now   func() time.Time
}

func (d takesInUnanswered) Route(id domain.ID) error {
	err := d.RuntimeDriver.Route(id)
	if err == nil {
		return nil
	}
	return errors.Join(err, d.store.Transact(context.Background(), storage.Guard{Now: d.now()}, func(tx storage.Tx) error {
		a, err := tx.Event(id)
		if err != nil || a.Routed {
			return err
		}
		return tx.MarkRouted(id, a.RoutedWorkID, "wait_context")
	}))
}

// decidesOutOfTurn is a runtime that decides an Event no Work owns the key of
// without the earlier ones on that key.
type decidesOutOfTurn struct {
	conformance.RuntimeDriver
	store storage.Store
	now   func() time.Time
}

func (d decidesOutOfTurn) Route(id domain.ID) error {
	err := d.RuntimeDriver.Route(id)
	if id != "second" || !errors.Is(err, storage.ErrConflict) {
		return err
	}
	return d.store.Transact(context.Background(), storage.Guard{Now: d.now()}, func(tx storage.Tx) error {
		return tx.MarkRouted(id, "", extension.DispositionUnmatched)
	})
}

// attachesSkipped is a runtime that keeps an Event no route takes from a Wait
// that matches it, as one a route only attached is kept.
type attachesSkipped struct{ extension.RouteHandler }

func (h attachesSkipped) Match(ctx context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	d, err := h.RouteHandler.Match(ctx, in)
	if err == nil && !d.Match {
		d.Match, d.Deliver = true, extension.DeliverNone
	}
	return d, err
}

// marksRouteOnly is a runtime that takes every Event as marked, or as not, for
// only a route to make input.
type marksRouteOnly struct {
	conformance.RuntimeDriver
	as bool
}

func (d marksRouteOnly) Accept(e domain.Event) error {
	e.RouteOnly = d.as
	return d.RuntimeDriver.Accept(e)
}

// shutsOutMarked is a runtime that files an Event marked for only a route to make
// input as history, without asking the routes.
type shutsOutMarked struct{ extension.RouteHandler }

func (h shutsOutMarked) Match(ctx context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	d, err := h.RouteHandler.Match(ctx, in)
	if in.Event.Event.RouteOnly {
		d.Match, d.Deliver = true, extension.DeliverNone
	}
	return d, err
}

// holdsForFailedRoute is a runtime that leaves waiting Work's input unrouted
// while its route fails.
type holdsForFailedRoute struct{ conformance.RuntimeDriver }

func (d holdsForFailedRoute) Route(id domain.ID) error {
	if id == "late" {
		return errors.New("fixture: the route is restarting")
	}
	return d.RuntimeDriver.Route(id)
}

type unboundedChain struct{ conformance.RuntimeDriver }

func (b unboundedChain) Derive(e domain.Event) error { return b.Accept(e) }

// noSuccessor checkpoints input for finished Work as terminal without
// asking a route, as the runtime did before routes could open successors.
type noSuccessor struct {
	conformance.RuntimeDriver
	store storage.Store
	now   func() time.Time
}

func (b noSuccessor) Route(id domain.ID) error {
	finished := false
	err := b.store.Transact(context.Background(), storage.Guard{Now: b.now()}, func(tx storage.Tx) error {
		a, err := tx.Event(id)
		if err != nil || a.Routed || a.Event.CorrelationKey == nil {
			return err
		}
		w, err := tx.WorkByCorrelation(*a.Event.CorrelationKey)
		if err != nil || !w.State.Terminal() {
			return nil
		}
		finished = true
		return tx.MarkRouted(id, w.ID, "terminal")
	})
	if err != nil || finished {
		return err
	}
	return b.RuntimeDriver.Route(id)
}

// deliverAlways is a router that ignores RouteDecision.Deliver and queues
// every match as input.
type deliverAlways struct{ extension.RouteHandler }

func (h deliverAlways) Match(ctx context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	d, err := h.RouteHandler.Match(ctx, in)
	d.Deliver = extension.DeliverRoute
	return d, err
}

// neverRenews is a router that ignores RouteDecision.Renew, and alwaysRenews
// one that renews for any input.
type neverRenews struct{ extension.RouteHandler }

func (h neverRenews) Match(ctx context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	d, err := h.RouteHandler.Match(ctx, in)
	d.Renew = false
	return d, err
}

type alwaysRenews struct{ extension.RouteHandler }

func (h alwaysRenews) Match(ctx context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	d, err := h.RouteHandler.Match(ctx, in)
	d.Renew = true
	return d, err
}

// setsWake is a router that takes every decision's RouteDecision.Wake as
// wake: never waking, or waking for any input.
type setsWake struct {
	extension.RouteHandler
	wake bool
}

func (h setsWake) Match(ctx context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	d, err := h.RouteHandler.Match(ctx, in)
	d.Wake = h.wake
	return d, err
}

// withHandlers wraps every route's handler.
func withHandlers(wrap func(extension.RouteHandler) extension.RouteHandler) func(conformance.RuntimeOptions) conformance.RuntimeOptions {
	return func(o conformance.RuntimeOptions) conformance.RuntimeOptions {
		o.Routes = slices.Clone(o.Routes)
		for i := range o.Routes {
			o.Routes[i].Handler = wrap(o.Routes[i].Handler)
		}
		return o
	}
}

// nobodyAsked loses who asked for the Work a route creates.
type nobodyAsked struct{ extension.RouteHandler }

func (h nobodyAsked) Match(ctx context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	d, err := h.RouteHandler.Match(ctx, in)
	d.RequestedBy = ""
	return d, err
}

// namelessRoutes gives a runtime that doesn't know which route created Work.
func namelessRoutes(o conformance.RuntimeOptions) conformance.RuntimeOptions {
	o.Routes = slices.Clone(o.Routes)
	for i := range o.Routes {
		o.Routes[i].Route.Name = ""
	}
	return o
}

func TestWeakenedRuntimeContractsAreRejected(t *testing.T) {
	for _, test := range []struct {
		name, diagnostic string
		wrap             func(conformance.RuntimeDriver) conformance.RuntimeDriver
		fixture          func(conformance.RuntimeFixture, conformance.RuntimeDriver) conformance.RuntimeDriver
		options          func(conformance.RuntimeOptions) conformance.RuntimeOptions
	}{
		{"route_opened_successor", "successor not opened", nil, func(f conformance.RuntimeFixture, d conformance.RuntimeDriver) conformance.RuntimeDriver {
			return noSuccessor{d, f.Store, f.Clock.Now}
		}, nil},
		{"created_work_names_its_route", "names route \"\" as its creator", nil, nil, namelessRoutes},
		{"created_work_names_who_asked", "was asked for by \"\"", nil, nil, withHandlers(func(h extension.RouteHandler) extension.RouteHandler { return nobodyAsked{h} })},
		{"completion_inject_orders", "completion before routing refused", nil, func(f conformance.RuntimeFixture, d conformance.RuntimeDriver) conformance.RuntimeDriver {
			return refusesCompletion{d, f.Store, f.Clock.Now}
		}, nil},
		{"completion_settles_unrouted_input", "left completed work ready after settling", func(d conformance.RuntimeDriver) conformance.RuntimeDriver { return neverSettles{d} }, nil, nil},
		{"completion_settles_unrouted_input", "left completed work completed before routing", nil, func(f conformance.RuntimeFixture, d conformance.RuntimeDriver) conformance.RuntimeDriver {
			return completesEarly{d, f.Store, f.Clock.Now}
		}, nil},
		{"wait_event_registration_orders", "invalid", func(d conformance.RuntimeDriver) conformance.RuntimeDriver { return brokenWake{d} }, nil, nil},
		{"causal_depth_rate_replay_and_clock", "chain depth bound bypassed", func(d conformance.RuntimeDriver) conformance.RuntimeDriver { return unboundedChain{d} }, nil, nil},
		{"attach_without_input", "attach audit missing", nil, nil, withHandlers(func(h extension.RouteHandler) extension.RouteHandler { return deliverAlways{h} })},
		{"input_renews_spent_retries", "did not start work whose retries are spent", nil, nil, withHandlers(func(h extension.RouteHandler) extension.RouteHandler { return neverRenews{h} })},
		{"input_renews_spent_retries", "ordinary input renewed spent retries", nil, nil, withHandlers(func(h extension.RouteHandler) extension.RouteHandler { return alwaysRenews{h} })},
		{"input_wakes_any_wait", "waking input did not wake the wait", nil, nil, withHandlers(func(h extension.RouteHandler) extension.RouteHandler { return setsWake{h, false} })},
		{"input_wakes_any_wait", "ordinary input woke a wait", nil, nil, withHandlers(func(h extension.RouteHandler) extension.RouteHandler { return setsWake{h, true} })},
		{"failed_route_is_asked_again", "after a failed route (accepted): the wait is active", func(d conformance.RuntimeDriver) conformance.RuntimeDriver {
			return forgetsFailedRoute{d, map[domain.ID]bool{}}
		}, nil, nil},
		{"failed_route_is_asked_again", "judged on an event before its route answered", nil, func(f conformance.RuntimeFixture, d conformance.RuntimeDriver) conformance.RuntimeDriver {
			return takesInUnanswered{d, f.Store, f.Clock.Now}
		}, nil},
		{"failed_route_is_asked_again", "after a failed route (skipped): the wait is active", nil, nil, withHandlers(func(h extension.RouteHandler) extension.RouteHandler { return attachesSkipped{h} })},
		{"failed_route_is_asked_again", `after a failed route (attached): the wait is woken by "late"`, nil, nil, withHandlers(func(h extension.RouteHandler) extension.RouteHandler { return deliverAlways{h} })},
		{"failed_route_is_asked_again", "a failed route held later input", func(d conformance.RuntimeDriver) conformance.RuntimeDriver { return holdsForFailedRoute{d} }, nil, nil},
		{"event_before_its_work_waits_its_turn", "decided before the one ahead of it", nil, func(f conformance.RuntimeFixture, d conformance.RuntimeDriver) conformance.RuntimeDriver {
			return decidesOutOfTurn{d, f.Store, f.Clock.Now}
		}, nil},
		{"event_before_its_work_waits_its_turn", `decided as "queue"`, nil, nil, withHandlers(func(h extension.RouteHandler) extension.RouteHandler { return deliverAlways{h} })},
		{"unrouted_event_holds_wait", "judged an event before it was routed", nil, func(f conformance.RuntimeFixture, d conformance.RuntimeDriver) conformance.RuntimeDriver {
			return judgesUnrouted{d, f.Store, f.Clock.Now}
		}, nil},
		{"unrouted_event_holds_wait", "woke by \"\", want \"early\"", func(d conformance.RuntimeDriver) conformance.RuntimeDriver { return &scansPast{RuntimeDriver: d} }, nil, nil},
		{"unmatched_and_contradictory_target", "accepted an event whose work doesn't own its key", nil, func(f conformance.RuntimeFixture, d conformance.RuntimeDriver) conformance.RuntimeDriver {
			return takesAnything{d, f.Store, f.Clock.Now}
		}, nil},
		{"contradictory_event_holds_nothing", "a contradictory event was left routed false", nil, func(f conformance.RuntimeFixture, d conformance.RuntimeDriver) conformance.RuntimeDriver {
			return refusesForever{d, f.Store, f.Clock.Now}
		}, nil},
		{"attached_event_wakes_no_wait", "an attached event woke a wait", nil, nil, withHandlers(func(h extension.RouteHandler) extension.RouteHandler { return deliverAlways{h} })},
		{"route_only_event_wakes_by_a_route", `declined event, routed before the wait false: the wait is woken by "declined"`, func(d conformance.RuntimeDriver) conformance.RuntimeDriver { return marksRouteOnly{d, false} }, nil, nil},
		{"route_only_event_wakes_by_a_route", "taken event, routed before the wait false: the wait is active", nil, nil, withHandlers(func(h extension.RouteHandler) extension.RouteHandler { return shutsOutMarked{h} })},
		{"route_only_event_wakes_by_a_route", "unmarked event, routed before the wait false: the wait is active", func(d conformance.RuntimeDriver) conformance.RuntimeDriver { return marksRouteOnly{d, true} }, nil, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			found := false
			for _, c := range conformance.RuntimeCases() {
				if c.Name != test.name {
					continue
				}
				found = true
				err := c.Check(func(o conformance.RuntimeOptions) conformance.RuntimeFixture {
					if test.options != nil {
						o = test.options(o)
					}
					f := reference.NewRuntime(o)
					wrap := test.wrap
					if test.fixture != nil {
						wrap = func(d conformance.RuntimeDriver) conformance.RuntimeDriver { return test.fixture(f, d) }
					}
					if wrap != nil {
						f.Driver = wrap(f.Driver)
						restart := f.Restart
						f.Restart = func() conformance.RuntimeDriver { return wrap(restart()) }
					}
					return f
				})
				if err == nil || !strings.Contains(err.Error(), test.diagnostic) {
					t.Fatalf("weakened contract not detected: %v", err)
				}
			}
			if !found {
				t.Fatal("negative control did not select shared case")
			}
		})
	}
}
