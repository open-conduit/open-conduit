package conformance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

type routeFunc func(extension.RouteInput) (extension.RouteDecision, error)

func (f routeFunc) Match(_ context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	return f(in)
}
func runtimeRoutes(policy string) []RuntimeRoute {
	return []RuntimeRoute{{Route: domain.Route{Name: "default", ActivePolicy: policy}, Handler: routeFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		id := domain.ID("uncorrelated/" + string(in.Event.Event.ID))
		if key := in.Event.Event.CorrelationKey; key != nil {
			id = domain.ID(key.Source + "/" + key.ExternalID)
		}
		return extension.RouteDecision{Match: true, CreateID: id, Kind: "fixture.work"}, nil
	})}}
}
func runtimeEvent(f RuntimeFixture, id string, key *domain.CorrelationKey) domain.Event {
	return domain.Event{ID: domain.ID(id), Type: "fixture.changed", Source: "fixture/account", DeliveryID: id, OccurredAt: f.Clock.Now(), ReceivedAt: f.Clock.Now(), CorrelationKey: key}
}

var runtimeKey = domain.CorrelationKey{Source: "fixture/account", ExternalID: "thread"}

const runtimeWork domain.ID = "fixture/account/thread"

func runtimeSeed(factory RuntimeFactory, o RuntimeOptions) (RuntimeFixture, domain.LeaseRef, error) {
	if o.Routes == nil {
		o.Routes = runtimeRoutes("queue")
	}
	f := factory(o)
	if err := f.Driver.Accept(runtimeEvent(f, "trigger", &runtimeKey)); err != nil {
		return f, domain.LeaseRef{}, err
	}
	if err := f.Driver.Route("trigger"); err != nil {
		return f, domain.LeaseRef{}, err
	}
	ref, err := f.Driver.Start(runtimeWork)
	return f, ref, err
}
func runtimeWait(f RuntimeFixture, ref domain.LeaseRef, resume bool, after uint64, timeout bool) error {
	w := domain.Wait{ID: "wait", AfterSequence: after, Match: domain.EventMatch{Keys: []domain.CorrelationKey{runtimeKey}, Types: []string{"fixture.changed"}}}
	if timeout {
		w.TimeoutTimerID = "timeout"
		if err := RuntimeRead(f, func(tx storage.Tx) error {
			e := runtimeEvent(f, "timeout-event", nil)
			e.Type = "core.wait.timeout"
			e.Source = "core.timer"
			e.WorkID = runtimeWork
			e.CausationID = "trigger"
			return tx.PutTimer(domain.Timer{ID: "timeout", FireAt: f.Clock.Now().Add(time.Minute), Event: e}, 0)
		}); err != nil {
			return err
		}
	}
	return f.Driver.Wait(ref, w, resume)
}
func RuntimeCases() []RuntimeCase {
	return []RuntimeCase{
		{"concurrent_correlations_and_attempts", runtimeConcurrent},
		{"independent_work_progress", runtimeIndependent},
		{"first_match_replay_and_drop_audit", runtimePolicies},
		{"multi_key_attachment_conflict_and_order", runtimeKeys},
		{"uncorrelated_and_terminal_successor", runtimeTerminal},
		{"route_opened_successor", runtimeRouteSuccessor},
		{"created_work_names_its_route", runtimeCreatingRoute},
		{"created_work_names_who_asked", runtimeRequestedBy},
		{"scope_route_inheritance", runtimeScopes},
		{"unsupported_policy_explicit_fallback", runtimeFallback},
		{"wait_event_registration_orders", runtimeWaitOrders},
		{"wait_timeout_acceptance_tie", runtimeTimeout},
		{"wait_cancel_orders", runtimeWaitCancel},
		{"wait_watermark_and_timeout_only", runtimeWaitBoundary},
		{"dependency_subscription_alias", runtimeAlias},
		{"completion_inject_orders", runtimeInject},
		{"completion_settles_unrouted_input", runtimeSettle},
		{"lease_loss_adoption_and_stale_result", runtimeAdoption},
		{"retry_backoff_exhaustion_and_manual_event", runtimeRetries},
		{"retry_cancel_orders", runtimeRetryCancel},
		{"input_renews_spent_retries", runtimeRenew},
		{"input_wakes_any_wait", runtimeWake},
		{"failed_route_is_asked_again", runtimeLateAnswer},
		{"event_before_its_work_waits_its_turn", runtimeBeforeWork},
		{"attached_event_wakes_no_wait", runtimeAttachedWait},
		{"route_only_event_wakes_by_a_route", runtimeRouteOnly},
		{"unrouted_event_holds_wait", runtimeUnroutedWait},
		{"causal_depth_rate_replay_and_clock", runtimeChains},
		{"concurrent_chain_budget", runtimeChainRace},
		{"unmatched_and_contradictory_target", runtimeUnmatched},
		{"contradictory_event_holds_nothing", runtimeContradictory},
		{"attach_without_input", runtimeAttachOnly},
	}
}
func RunRuntime(t *testing.T, factory RuntimeFactory) {
	t.Helper()
	for _, c := range RuntimeCases() {
		t.Run(c.Name, func(t *testing.T) {
			if err := c.Check(factory); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func runtimeConcurrent(factory RuntimeFactory) error {
	f := factory(RuntimeOptions{Routes: runtimeRoutes("queue")})
	// Acceptance completes before either router starts; both refer to one key.
	for _, id := range []string{"a", "b"} {
		if err := f.Driver.Accept(runtimeEvent(f, id, &runtimeKey)); err != nil {
			return err
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	gate := make(chan struct{})
	for _, id := range []domain.ID{"a", "b"} {
		wg.Add(1)
		go func(id domain.ID) { defer wg.Done(); <-gate; errs <- f.Driver.Route(id) }(id)
	}
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil && !errors.Is(err, storage.ErrConflict) {
			return err
		}
	}
	// A conflict must be replayable from accepted input.
	for _, id := range []domain.ID{"a", "b"} {
		if err := f.Driver.Route(id); err != nil {
			return err
		}
	}
	refs := make(chan error, 2)
	gate = make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); <-gate; _, err := f.Driver.Start(runtimeWork); refs <- err }()
	}
	close(gate)
	wg.Wait()
	close(refs)
	success := 0
	for err := range refs {
		if err == nil {
			success++
		}
	}
	if success != 1 {
		return fmt.Errorf("competing schedulers started %d attempts", success)
	}
	return RuntimeRead(f, func(tx storage.Tx) error {
		works, err := tx.ListWorks()
		if err != nil {
			return err
		}
		xs, err := tx.ListExecutions(runtimeWork)
		if err != nil {
			return err
		}
		if len(works) != 1 || len(xs) != 1 || xs[0].State != domain.ExecutionRunning {
			return fmt.Errorf("duplicate work or active attempts")
		}
		return nil
	})
}
func runtimeIndependent(factory RuntimeFactory) error {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	routes := runtimeRoutes("queue")
	base := routes[0].Handler
	routes[0].Handler = routeFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if in.Event.Event.ID == "blocked" {
			once.Do(func() { close(entered) })
			<-release
		}
		return base.Match(context.Background(), in)
	})
	f := factory(RuntimeOptions{Routes: routes})
	other := domain.CorrelationKey{Source: "fixture/account", ExternalID: "other"}
	if err := f.Driver.Accept(runtimeEvent(f, "blocked", &runtimeKey)); err != nil {
		return err
	}
	if err := f.Driver.Accept(runtimeEvent(f, "independent", &other)); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- f.Driver.Route("blocked") }()
	defer func() { close(release); <-done }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		return fmt.Errorf("blocked handler never entered")
	}
	progress := make(chan error, 1)
	go func() {
		err := f.Driver.Route("independent")
		if err == nil {
			_, err = f.Driver.Start("fixture/account/other")
		}
		progress <- err
	}()
	select {
	case err := <-progress:
		return err
	case <-time.After(5 * time.Second):
		return fmt.Errorf("independent work globally serialized behind blocked route")
	}
}
func runtimePolicies(factory RuntimeFactory) error {
	count := 0
	routes := runtimeRoutes("drop")
	routes = append(routes, RuntimeRoute{Route: domain.Route{Name: "never"}, Handler: routeFunc(func(extension.RouteInput) (extension.RouteDecision, error) {
		count++
		return extension.RouteDecision{}, nil
	})})
	f, ref, err := runtimeSeed(factory, RuntimeOptions{Routes: routes})
	if err != nil {
		return err
	}
	if err := f.Driver.Accept(runtimeEvent(f, "dropped", &runtimeKey)); err != nil {
		return err
	}
	if err := f.Driver.Route("dropped"); err != nil {
		return err
	}
	if err := f.Driver.Route("dropped"); err != nil {
		return err
	}
	if count != 0 {
		return fmt.Errorf("route evaluation continued after first match")
	}
	if err := f.Driver.Complete(ref); err != nil {
		return err
	}
	return RuntimeRead(f, func(tx storage.Tx) error {
		a, err := tx.Event("dropped")
		if err != nil {
			return err
		}
		w, err := tx.Work(runtimeWork)
		if err != nil {
			return err
		}
		if !a.Routed || a.Disposition != "drop" || a.RoutedWorkID != runtimeWork || a.Event.ID != "dropped" || w.State != domain.WorkCompleted {
			return fmt.Errorf("drop audit or replay changed outcome")
		}
		return nil
	})
}
func runtimeKeys(factory RuntimeFactory) error {
	second := domain.CorrelationKey{Source: runtimeKey.Source, ExternalID: "second"}
	routes := runtimeRoutes("queue")
	base := routes[0].Handler
	routes[0].Handler = routeFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		d, err := base.Match(context.Background(), in)
		if in.Event.Event.ID == "attach" {
			d.AttachKeys = []domain.CorrelationKey{second}
		}
		return d, err
	})
	f, _, err := runtimeSeed(factory, RuntimeOptions{Routes: routes})
	if err != nil {
		return err
	}
	for _, v := range []struct {
		id  string
		key domain.CorrelationKey
	}{{"attach", runtimeKey}, {"via-second", second}} {
		if err := f.Driver.Accept(runtimeEvent(f, v.id, &v.key)); err != nil {
			return err
		}
	}
	if err := f.Driver.Route("attach"); err != nil {
		return err
	}
	if err := f.Driver.Route("via-second"); err != nil {
		return err
	}
	if err := RuntimeRead(f, func(tx storage.Tx) error {
		w, err := tx.WorkByCorrelation(second)
		if err != nil {
			return err
		}
		if w.ID != runtimeWork || len(w.CorrelationKeys) != 2 {
			return fmt.Errorf("second key split ownership")
		}
		return nil
	}); err != nil {
		return err
	}

	for _, v := range []struct {
		id  string
		key domain.CorrelationKey
	}{{"earlier", runtimeKey}, {"later", second}} {
		if err := f.Driver.Accept(runtimeEvent(f, v.id, &v.key)); err != nil {
			return err
		}
	}
	if err := f.Driver.Route("later"); !errors.Is(err, storage.ErrConflict) {
		return fmt.Errorf("multiple keys bypassed Work acceptance order: %v", err)
	}
	if err := f.Driver.Route("earlier"); err != nil {
		return err
	}
	if err := f.Driver.Route("later"); err != nil {
		return err
	}
	// A separately owned key cannot be stolen; both attachment and checkpoint roll back.
	f = factory(RuntimeOptions{Routes: routes})
	for _, v := range []struct {
		id  string
		key domain.CorrelationKey
	}{{"foreign", second}, {"attach", runtimeKey}} {
		if err := f.Driver.Accept(runtimeEvent(f, v.id, &v.key)); err != nil {
			return err
		}
	}
	if err := f.Driver.Route("foreign"); err != nil {
		return err
	}
	if err := f.Driver.Route("attach"); !errors.Is(err, storage.ErrConflict) {
		return fmt.Errorf("attachment conflict accepted: %v", err)
	}
	return RuntimeRead(f, func(tx storage.Tx) error {
		a, err := tx.Event("attach")
		if err != nil {
			return err
		}
		if a.Routed {
			return fmt.Errorf("conflicting attachment checkpoint committed")
		}
		if _, err := tx.Work(runtimeWork); !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("partial conflicting work leaked")
		}
		return nil
	})
}
func runtimeTerminal(factory RuntimeFactory) error {
	f, ref, err := runtimeSeed(factory, RuntimeOptions{})
	if err != nil {
		return err
	}
	if err := f.Driver.Complete(ref); err != nil {
		return err
	}
	for _, id := range []string{"late", "reopened"} {
		if err := f.Driver.Accept(runtimeEvent(f, id, &runtimeKey)); err != nil {
			return err
		}
		if err := f.Driver.Route(domain.ID(id)); err != nil {
			return err
		}
	}
	successor := domain.CorrelationKey{Source: runtimeKey.Source, ExternalID: "thread/generation/2"}
	if err := f.Driver.Accept(runtimeEvent(f, "successor", &successor)); err != nil {
		return err
	}
	if err := f.Driver.Route("successor"); err != nil {
		return err
	}
	if err := f.Driver.Accept(runtimeEvent(f, "unkeyed", nil)); err != nil {
		return err
	}
	if err := f.Driver.Route("unkeyed"); err != nil {
		return err
	}
	return RuntimeRead(f, func(tx storage.Tx) error {
		old, err := tx.WorkByCorrelation(runtimeKey)
		if err != nil {
			return err
		}
		next, err := tx.WorkByCorrelation(successor)
		if err != nil {
			return err
		}
		free, err := tx.Event("unkeyed")
		if err != nil {
			return err
		}
		if old.State != domain.WorkCompleted || next.ID == old.ID || free.RoutedWorkID == "" {
			return fmt.Errorf("terminal ownership or explicit uncorrelated creation broken")
		}
		return nil
	})
}

// runtimeCreatingRoute: Work a route created names that route for good,
// whichever route takes its later input, and a successor names the route that
// opened it, so a handler can tell whose Work it is handed.
func runtimeCreatingRoute(factory RuntimeFactory) error {
	next := runtimeWork + "/next"
	seen := map[domain.ID]string{}
	succeeds := routeFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if in.Work == nil {
			return extension.Skip("no Work"), nil
		}
		seen[in.Event.Event.ID] = in.Work.Route
		if in.Work.State.Terminal() {
			return extension.RouteDecision{Match: true, Successor: true, CreateID: next, Kind: "fixture.work",
				AttachKeys: []domain.CorrelationKey{{Source: runtimeKey.Source, ExternalID: string(next)}}}, nil
		}
		return extension.RouteDecision{Match: true}, nil
	})
	creates := routeFunc(func(extension.RouteInput) (extension.RouteDecision, error) {
		return extension.RouteDecision{Match: true, CreateID: runtimeWork, Kind: "fixture.work"}, nil
	})
	f, ref, err := runtimeSeed(factory, RuntimeOptions{Routes: []RuntimeRoute{
		{Route: domain.Route{Name: "succeeds", ActivePolicy: "queue"}, Handler: succeeds},
		{Route: domain.Route{Name: "creates", ActivePolicy: "queue"}, Handler: creates}}})
	if err != nil {
		return err
	}
	named := func(id domain.ID, want string) error {
		return RuntimeRead(f, func(tx storage.Tx) error {
			w, err := tx.Work(id)
			if err == nil && w.Route != want {
				return fmt.Errorf("work %s names route %q as its creator, want %q", id, w.Route, want)
			}
			return err
		})
	}
	if err := named(runtimeWork, "creates"); err != nil {
		return err
	}
	if err := f.Store.Transact(context.Background(), storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
		w, err := tx.Work(runtimeWork)
		if err != nil {
			return err
		}
		w.Route = "succeeds"
		if err := tx.PutWork(w, w.Revision); !errors.Is(err, storage.ErrInvalid) {
			return fmt.Errorf("the route that created work was changed: %v", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := f.Driver.Complete(ref); err != nil {
		return err
	}
	if err := f.Driver.Accept(runtimeEvent(f, "reopened", &runtimeKey)); err != nil {
		return err
	}
	if err := f.Driver.Route("reopened"); err != nil {
		return err
	}
	if seen["reopened"] != "creates" {
		return fmt.Errorf("a handler was handed work created by route %q, want \"creates\"", seen["reopened"])
	}
	if err := named(runtimeWork, "creates"); err != nil {
		return err
	}
	return named(next, "succeeds")
}

// runtimeRequestedBy: Work a route created is asked for by whoever the route said,
// and a successor by whoever its own route names or else by the same person, so
// that carrying Work on never makes it nobody's.
func runtimeRequestedBy(factory RuntimeFactory) error {
	const next = runtimeWork + "/next"
	for named, want := range map[string]string{"": "fixture:alice", "fixture:bob": "fixture:bob"} {
		route := routeFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
			if in.Work == nil {
				return extension.RouteDecision{Match: true, CreateID: runtimeWork, Kind: "fixture.work", RequestedBy: "fixture:alice"}, nil
			}
			return extension.RouteDecision{Match: true, Successor: true, CreateID: next, Kind: "fixture.work", RequestedBy: named,
				AttachKeys: []domain.CorrelationKey{{Source: runtimeKey.Source, ExternalID: string(next)}}}, nil
		})
		f, ref, err := runtimeSeed(factory, RuntimeOptions{Routes: []RuntimeRoute{{Route: domain.Route{Name: "asked", ActivePolicy: "queue"}, Handler: route}}})
		if err != nil {
			return err
		}
		if err := f.Driver.Complete(ref); err != nil {
			return err
		}
		if err := f.Driver.Accept(runtimeEvent(f, "reopened", &runtimeKey)); err != nil {
			return err
		}
		if err := f.Driver.Route("reopened"); err != nil {
			return err
		}
		if err := RuntimeRead(f, func(tx storage.Tx) error {
			for id, want := range map[domain.ID]string{runtimeWork: "fixture:alice", next: want} {
				w, err := tx.Work(id)
				if err != nil {
					return err
				}
				if w.RequestedBy != want {
					return fmt.Errorf("work %s was asked for by %q, want %q", id, w.RequestedBy, want)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// runtimeRouteSuccessor: a route may answer input for finished Work with
// a successor. The successor is new Work linked to its predecessor by a
// core.work.created Event, the input is its first input, and the
// predecessor's key routes to it from then on, through every generation,
// while the predecessor keeps the key and stays finished.
func runtimeRouteSuccessor(factory RuntimeFactory) error {
	succeed := routeFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if in.Work != nil && in.Work.State.Terminal() {
			next := in.Work.ID + "/next"
			return extension.RouteDecision{Match: true, Successor: true, CreateID: next, Kind: "fixture.work",
				AttachKeys: []domain.CorrelationKey{{Source: runtimeKey.Source, ExternalID: string(next)}}}, nil
		}
		return extension.RouteDecision{Match: true, CreateID: runtimeWork, Kind: "fixture.work"}, nil
	})
	f, ref, err := runtimeSeed(factory, RuntimeOptions{Routes: []RuntimeRoute{{Route: domain.Route{Name: "default", ActivePolicy: "queue"}, Handler: succeed}}})
	if err != nil {
		return err
	}
	if err := f.Driver.Complete(ref); err != nil {
		return err
	}
	// pending routes what is unrouted in acceptance order, as the daemon's
	// router does: a successor's core.work.created Event names it, and is
	// routed (unmatched or as context) before later input for it.
	pending := func() error {
		var ids []domain.ID
		if err := RuntimeRead(f, func(tx storage.Tx) error {
			events, err := tx.UnroutedEvents(0, 0)
			for _, a := range events {
				ids = append(ids, a.Event.ID)
			}
			return err
		}); err != nil {
			return err
		}
		for _, id := range ids {
			if err := f.Driver.Route(id); err != nil {
				return fmt.Errorf("route %s: %w", id, err)
			}
		}
		return nil
	}
	route := func(id string) (domain.AcceptedEvent, error) {
		var a domain.AcceptedEvent
		if err := pending(); err != nil {
			return a, err
		}
		if err := f.Driver.Accept(runtimeEvent(f, id, &runtimeKey)); err != nil {
			return a, err
		}
		if err := f.Driver.Route(domain.ID(id)); err != nil {
			return a, fmt.Errorf("route %s: %w", id, err)
		}
		err := RuntimeRead(f, func(tx storage.Tx) error { var e error; a, e = tx.Event(domain.ID(id)); return e })
		return a, err
	}
	second := runtimeWork + "/next"
	for _, id := range []string{"reopened", "more"} {
		a, err := route(id)
		if err != nil {
			return err
		}
		if a.RoutedWorkID != second {
			return fmt.Errorf("successor not opened: %s routed to %q", id, a.RoutedWorkID)
		}
	}
	if err := pending(); err != nil {
		return err
	}
	next, err := f.Driver.Start(second)
	if err != nil {
		return fmt.Errorf("start the successor: %w", err)
	}
	if err := f.Driver.Complete(next); err != nil {
		return fmt.Errorf("complete the successor: %w", err)
	}
	third := second + "/next"
	if a, err := route("again"); err != nil {
		return err
	} else if a.RoutedWorkID != third {
		return fmt.Errorf("successor not opened: again routed to %q", a.RoutedWorkID)
	}
	return RuntimeRead(f, func(tx storage.Tx) error {
		owner, err := tx.WorkByCorrelation(runtimeKey)
		if err != nil {
			return err
		}
		if owner.ID != runtimeWork || owner.State != domain.WorkCompleted {
			return fmt.Errorf("the predecessor lost its key or changed: %+v", owner)
		}
		works, err := tx.ListWorks()
		if err != nil {
			return err
		}
		if len(works) != 3 {
			return fmt.Errorf("successor chain has %d works", len(works))
		}
		events, err := tx.Events(0, 0)
		if err != nil {
			return err
		}
		links := map[domain.ID]string{}
		for _, a := range events {
			if a.Event.Type == "core.work.created" {
				links[a.Event.WorkID] = string(a.Event.Data.Data) + " caused by " + string(a.Event.CausationID)
			}
		}
		want := map[domain.ID]string{
			second: `{"WorkID":"` + string(second) + `","ParentID":"","PredecessorID":"` + string(runtimeWork) + `"} caused by reopened`,
			third:  `{"WorkID":"` + string(third) + `","ParentID":"","PredecessorID":"` + string(second) + `"} caused by again`,
		}
		for id, link := range want {
			if links[id] != link {
				return fmt.Errorf("successor %s link %q, want %q", id, links[id], link)
			}
		}
		return nil
	})
}
func runtimeScopes(_ RuntimeFactory) error {
	got := extension.InheritRoutes([]domain.Route{{Name: "first", Binding: "root"}, {Name: "second", Binding: "root"}}, []domain.Route{{Name: "second", Binding: "child"}, {Name: "third", Binding: "child"}})
	if len(got) != 3 || got[0].Name != "first" || got[1].Name != "second" || got[1].Binding != "child" || got[2].Name != "third" {
		return fmt.Errorf("scope override changed route slots")
	}
	return nil
}
func runtimeFallback(factory RuntimeFactory) error {
	for _, policy := range []string{"inject", "interrupt"} {
		for _, fallback := range []string{"", "queue", "drop"} {
			f, _, err := runtimeSeed(factory, RuntimeOptions{Routes: runtimeRoutes(policy), Fallback: fallback})
			// Implementations may reject the invalid binding before any route executes.
			if err != nil {
				if fallback == "" && errors.Is(err, extension.ErrUnsupported) {
					continue
				}
				return err
			}
			if err := f.Driver.Accept(runtimeEvent(f, "active", &runtimeKey)); err != nil {
				return err
			}
			err = f.Driver.Route("active")
			if fallback == "" {
				if !errors.Is(err, extension.ErrUnsupported) {
					return fmt.Errorf("unsupported %s silently fell back: %v", policy, err)
				}
				continue
			}
			if err != nil {
				return err
			}
			if err := RuntimeRead(f, func(tx storage.Tx) error {
				a, err := tx.Event("active")
				if err == nil && a.Disposition != fallback {
					return fmt.Errorf("explicit fallback not recorded")
				}
				return err
			}); err != nil {
				return err
			}
		}
	}
	return nil
}
func runtimeWaitOrders(factory RuntimeFactory) error {
	for _, resume := range []bool{false, true} {
		for _, before := range []bool{false, true} {
			f, ref, err := runtimeSeed(factory, RuntimeOptions{Capabilities: domain.Capabilities{Resume: resume}})
			if err != nil {
				return err
			}
			if before {
				if err := f.Driver.Accept(runtimeEvent(f, "wake", &runtimeKey)); err != nil {
					return err
				}
			}
			if err := runtimeWait(f, ref, resume, 1, false); err != nil {
				return err
			}
			if !before {
				if err := f.Driver.Accept(runtimeEvent(f, "wake", &runtimeKey)); err != nil {
					return err
				}
			}
			if err := f.Driver.Route("wake"); err != nil {
				return err
			}
			if err := f.Driver.Wake("wait"); err != nil {
				return err
			}
			if err := f.Driver.Wake("wait"); err != nil {
				return err
			}
			next, err := f.Driver.Start(runtimeWork)
			if err != nil {
				return err
			}
			if resume && (next.ExecutionID != ref.ExecutionID || next.Epoch <= ref.Epoch) || !resume && next.ExecutionID == ref.ExecutionID {
				return fmt.Errorf("wake bypassed resume/attempt N+1 path")
			}
			if err := RuntimeRead(f, func(tx storage.Tx) error {
				w, err := tx.Wait("wait")
				if err != nil {
					return err
				}
				xs, err := tx.ListExecutions(runtimeWork)
				if err != nil {
					return err
				}
				want := 1
				if !resume {
					want = 2
				}
				if w.State != domain.WaitWoken || w.WakeEventID != "wake" || len(xs) != want {
					return fmt.Errorf("wait woke more than once or lost accepted event")
				}
				return nil
			}); err != nil {
				return err
			}
		}
	}
	return nil
}
func runtimeTimeout(factory RuntimeFactory) error {
	for _, eventFirst := range []bool{false, true} {
		f, ref, err := runtimeSeed(factory, RuntimeOptions{})
		if err != nil {
			return err
		}
		if err := runtimeWait(f, ref, false, 1, true); err != nil {
			return err
		}
		f.Clock.Advance(time.Minute)
		if eventFirst {
			if err := f.Driver.Accept(runtimeEvent(f, "wake", &runtimeKey)); err != nil {
				return err
			}
			if err := f.Driver.Route("wake"); err != nil {
				return err
			}
		} else {
			if err := RuntimeRead(f, func(tx storage.Tx) error {
				t, err := tx.Timer("timeout")
				if err != nil {
					return err
				}
				return tx.FireTimer(t.ID, t.Revision, nil)
			}); err != nil {
				return err
			}
			if err := f.Driver.Accept(runtimeEvent(f, "wake", &runtimeKey)); err != nil {
				return err
			}
		}
		if err := f.Driver.Wake("wait"); err != nil {
			return err
		}
		if err := f.Driver.Wake("wait"); err != nil {
			return err
		}
		if err := RuntimeRead(f, func(tx storage.Tx) error {
			w, err := tx.Wait("wait")
			if err != nil {
				return err
			}
			want := domain.ID("timeout-event")
			if eventFirst {
				want = "wake"
			}
			if w.WakeEventID != want {
				return fmt.Errorf("timeout tie ignored acceptance order: got %s want %s", w.WakeEventID, want)
			}
			if _, err := tx.Timer("timeout"); !errors.Is(err, storage.ErrNotFound) {
				return fmt.Errorf("timeout survived wake")
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
func runtimeWaitCancel(factory RuntimeFactory) error {
	for _, cancelFirst := range []bool{false, true} {
		f, ref, err := runtimeSeed(factory, RuntimeOptions{})
		if err != nil {
			return err
		}
		if err := runtimeWait(f, ref, false, 1, true); err != nil {
			return err
		}
		if err := f.Driver.Accept(runtimeEvent(f, "wake", &runtimeKey)); err != nil {
			return err
		}
		if cancelFirst {
			if err := f.Driver.Cancel(runtimeWork); err != nil {
				return err
			}
		}
		if err := f.Driver.Route("wake"); err != nil {
			return err
		}
		if err := f.Driver.Wake("wait"); err != nil {
			return err
		}
		if err := f.Driver.Cancel(runtimeWork); err != nil {
			return err
		}
		if _, err := f.Driver.Start(runtimeWork); err == nil {
			return fmt.Errorf("cancelled wait started execution")
		}
		if err := RuntimeRead(f, func(tx storage.Tx) error {
			w, err := tx.Wait("wait")
			if err != nil {
				return err
			}
			want := domain.WaitWoken
			if cancelFirst {
				want = domain.WaitCancelled
			}
			if w.State != want {
				return fmt.Errorf("cancel overwrote committed wait winner")
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
func runtimeAlias(factory RuntimeFactory) error {
	f, ref, err := runtimeSeed(factory, RuntimeOptions{})
	if err != nil {
		return err
	}
	foreign := domain.CorrelationKey{Source: runtimeKey.Source, ExternalID: "dependency"}
	if err := f.Driver.Accept(runtimeEvent(f, "dependency", &foreign)); err != nil {
		return err
	}
	if err := f.Driver.Route("dependency"); err != nil {
		return err
	}
	// Foreign key is not legal on the dependent Work's Wait.
	bad := domain.Wait{ID: "foreign-wait", AfterSequence: 1, Match: domain.EventMatch{Keys: []domain.CorrelationKey{foreign}}}
	if err := f.Driver.Wait(ref, bad, false); !errors.Is(err, storage.ErrInvalid) {
		return fmt.Errorf("foreign wait stole dependency ownership: %v", err)
	}
	if err := runtimeWait(f, ref, false, 1, false); err != nil {
		return err
	}
	alias := runtimeEvent(f, "subscription/wait/dependency", &runtimeKey)
	alias.CausationID = "dependency"
	alias.WorkID = runtimeWork
	if err := f.Driver.Derive(alias); err != nil {
		return err
	}
	if err := f.Driver.Derive(alias); err != nil {
		return err
	}
	if err := f.Driver.Route(alias.ID); err != nil {
		return err
	}
	if err := f.Driver.Wake("wait"); err != nil {
		return err
	}
	return RuntimeRead(f, func(tx storage.Tx) error {
		owner, err := tx.WorkByCorrelation(foreign)
		if err != nil {
			return err
		}
		w, err := tx.Wait("wait")
		if err != nil {
			return err
		}
		if owner.ID == runtimeWork || w.WakeEventID != alias.ID {
			return fmt.Errorf("subscription alias lost correlation/causation")
		}
		return nil
	})
}
func runtimeInject(factory RuntimeFactory) error {
	// What happens to input by when the attempt completes: after routing
	// injected it, while it is accepted but not yet routed, or before it.
	for _, order := range []struct{ completes, disposition string }{{"after routing", "inject"}, {"before routing", "queue"}, {"before acceptance", "terminal"}} {
		f, ref, err := runtimeSeed(factory, RuntimeOptions{Routes: runtimeRoutes("inject"), Capabilities: domain.Capabilities{Inject: true}})
		if err != nil {
			return err
		}
		steps := map[string]func() error{
			"complete": func() error {
				if err := f.Driver.Complete(ref); err != nil {
					return fmt.Errorf("completion %s refused: %w", order.completes, err)
				}
				return RuntimeRead(f, func(tx storage.Tx) error {
					x, err := tx.Execution(ref.ExecutionID)
					if err != nil {
						return err
					}
					w, err := tx.Work(runtimeWork)
					if err != nil {
						return err
					}
					if x.State != domain.ExecutionCompleted {
						return fmt.Errorf("completion %s left the attempt %s", order.completes, x.State)
					}
					if w.State.Terminal() != (order.completes == "before acceptance") {
						return fmt.Errorf("completion %s left work %s", order.completes, w.State)
					}
					return nil
				})
			},
			"accept": func() error { return f.Driver.Accept(runtimeEvent(f, "incoming", &runtimeKey)) },
			"route":  func() error { return f.Driver.Route("incoming") },
		}
		sequence := map[string][]string{
			"after routing":     {"accept", "route", "complete"},
			"before routing":    {"accept", "complete", "route"},
			"before acceptance": {"complete", "accept", "route"},
		}[order.completes]
		for _, step := range sequence {
			if err := steps[step](); err != nil {
				return err
			}
		}
		if order.completes != "before acceptance" {
			if _, err := f.Driver.Start(runtimeWork); err != nil {
				return fmt.Errorf("unconfirmed input lost at completion %s: %w", order.completes, err)
			}
		}
		if err := RuntimeRead(f, func(tx storage.Tx) error {
			a, err := tx.Event("incoming")
			if err != nil {
				return err
			}
			if a.Disposition != order.disposition {
				return fmt.Errorf("input with completion %s checkpointed as %q, want %q", order.completes, a.Disposition, order.disposition)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// runtimeSettle: Work completed ahead of unrouted input stays ready only
// until that input is routed. Input for the Work starts the next attempt;
// when none was, the Work completes without one.
func runtimeSettle(factory RuntimeFactory) error {
	for _, disposition := range []string{"unmatched", "attach", "queue"} {
		routes := runtimeRoutes("queue")
		base := routes[0].Handler
		routes[0].Handler = routeFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
			d, err := base.Match(context.Background(), in)
			if in.Event.Event.ID == "incoming" {
				switch disposition {
				case "unmatched":
					return extension.RouteDecision{}, nil
				case "attach":
					d.Deliver = extension.DeliverNone
				}
			}
			return d, err
		})
		f, ref, err := runtimeSeed(factory, RuntimeOptions{Routes: routes})
		if err != nil {
			return err
		}
		// check reads the Work's state and that no other attempt was made.
		check := func(when string, want domain.WorkState) error {
			return RuntimeRead(f, func(tx storage.Tx) error {
				w, err := tx.Work(runtimeWork)
				if err != nil {
					return err
				}
				xs, err := tx.ListExecutions(runtimeWork)
				if err != nil {
					return err
				}
				if w.State != want {
					return fmt.Errorf("%s input left completed work %s %s, want %s", disposition, w.State, when, want)
				}
				if len(xs) != 1 || xs[0].State != domain.ExecutionCompleted {
					return fmt.Errorf("%s input made another attempt %s", disposition, when)
				}
				return nil
			})
		}
		if err := f.Driver.Accept(runtimeEvent(f, "incoming", &runtimeKey)); err != nil {
			return err
		}
		if err := f.Driver.Complete(ref); err != nil {
			return err
		}
		if err := f.Driver.Settle(); err != nil {
			return err
		}
		if err := check("before routing", domain.WorkReady); err != nil {
			return err
		}
		// What is owed must survive the runtime that recorded it.
		f.Driver = f.Restart()
		if err := f.Driver.Route("incoming"); err != nil {
			return err
		}
		if err := RuntimeRead(f, func(tx storage.Tx) error {
			a, err := tx.Event("incoming")
			if err == nil && a.Disposition != disposition {
				return fmt.Errorf("input checkpointed as %q, want %q", a.Disposition, disposition)
			}
			return err
		}); err != nil {
			return err
		}
		if err := f.Driver.Settle(); err != nil {
			return err
		}
		want := domain.WorkCompleted
		if disposition == "queue" {
			want = domain.WorkReady
		}
		if err := check("after settling", want); err != nil {
			return err
		}
		_, err = f.Driver.Start(runtimeWork)
		if started := err == nil; started != (disposition == "queue") {
			return fmt.Errorf("start after %s input was settled: %v", disposition, err)
		}
	}
	return nil
}
func runtimeAdoption(factory RuntimeFactory) error {
	for _, adoptable := range []bool{false, true} {
		f, old, err := runtimeSeed(factory, RuntimeOptions{})
		if err != nil {
			return err
		}
		if _, err := f.Driver.Recover(old.ExecutionID, adoptable); err == nil {
			return fmt.Errorf("live lease was adopted")
		}
		f.Clock.Advance(RuntimeLease)
		ref, err := f.Driver.Recover(old.ExecutionID, adoptable)
		if err != nil {
			return err
		}
		if ref.ExecutionID != old.ExecutionID || ref.Epoch <= old.Epoch {
			return fmt.Errorf("adoption started a replacement or reused epoch")
		}
		if err := f.Driver.Complete(old); !errors.Is(err, storage.ErrLeaseLost) {
			return fmt.Errorf("stale completion accepted: %v", err)
		}
		if err := RuntimeRead(f, func(tx storage.Tx) error {
			xs, err := tx.ListExecutions(runtimeWork)
			if err != nil {
				return err
			}
			want := domain.ExecutionFailed
			if adoptable {
				want = domain.ExecutionRunning
			}
			if len(xs) != 1 || xs[0].State != want {
				return fmt.Errorf("unverifiable adoption launched a replacement")
			}
			return nil
		}); err != nil {
			return err
		}
		if err := f.Driver.Cancel(runtimeWork); err != nil {
			return err
		}
		if _, err := f.Driver.Recover(old.ExecutionID, true); err == nil {
			return fmt.Errorf("cancelled execution adopted")
		}
	}
	return nil
}
func runtimeRetries(factory RuntimeFactory) error {
	f, ref, err := runtimeSeed(factory, RuntimeOptions{MaxAttempts: 4})
	if err != nil {
		return err
	}
	for n := 1; n <= 4; n++ {
		if err := f.Driver.Fail(ref); err != nil {
			return err
		}
		if _, err := f.Driver.Start(runtimeWork); err == nil {
			return fmt.Errorf("failure bypassed eligibility")
		}
		if n == 4 {
			break
		}
		if err := f.Driver.Retry(runtimeWork, "", false); err == nil {
			return fmt.Errorf("retry ran before backoff")
		}
		f.Clock.Advance(time.Duration(n) * 5 * time.Minute)
		if err := f.Driver.Retry(runtimeWork, "", false); err != nil {
			return err
		}
		ref, err = f.Driver.Start(runtimeWork)
		if err != nil {
			return err
		}
	}
	if err := f.Driver.Retry(runtimeWork, "", false); err == nil {
		return fmt.Errorf("exhausted automatic retries continued")
	}
	manual := runtimeEvent(f, "manual", nil)
	manual.Type = "core.retry.requested"
	manual.WorkID = runtimeWork
	if err := f.Driver.Accept(manual); err != nil {
		return err
	}
	if err := f.Driver.Retry(runtimeWork, manual.ID, true); err != nil {
		return err
	}
	ref, err = f.Driver.Start(runtimeWork)
	if err != nil {
		return err
	}
	if err := f.Driver.Fail(ref); err != nil {
		return err
	}
	if err := f.Driver.Retry(runtimeWork, manual.ID, true); err != nil {
		return err
	}
	if _, err := f.Driver.Start(runtimeWork); err == nil {
		return fmt.Errorf("replayed manual event cleared newer backoff")
	}
	if err := RuntimeRead(f, func(tx storage.Tx) error {
		timer, err := tx.Timer(domain.ID("retry/" + string(runtimeWork)))
		if err != nil {
			return err
		}
		if !timer.FireAt.Equal(f.Clock.Now().Add(5 * time.Minute)) {
			return fmt.Errorf("manual retry failed to reset failure budget")
		}
		return nil
	}); err != nil {
		return err
	}
	return RuntimeRead(f, func(tx storage.Tx) error {
		xs, err := tx.ListExecutions(runtimeWork)
		if err != nil {
			return err
		}
		if len(xs) != 5 {
			return fmt.Errorf("manual retry did not create N+1")
		}
		for _, x := range xs {
			if x.Attempt == 5 && x.TriggerID != manual.ID {
				return fmt.Errorf("manual retry bypassed accepted event")
			}
		}
		return nil
	})
}

// runtimeRenew: input whose route asks for it (RouteDecision.Renew) starts
// Work whose automatic retries are spent, on a fresh budget. The same input
// without it does not, nor does either while a retry is still backing off.
func runtimeRenew(factory RuntimeFactory) error {
	routes := runtimeRoutes("queue")
	base := routes[0].Handler
	routes[0].Handler = routeFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		d, err := base.Match(context.Background(), in)
		d.Renew = in.Event.Event.Type == "fixture.person"
		return d, err
	})
	f, ref, err := runtimeSeed(factory, RuntimeOptions{Routes: routes, MaxAttempts: 2})
	if err != nil {
		return err
	}
	send := func(id domain.ID, typ string) error {
		e := runtimeEvent(f, string(id), &runtimeKey)
		e.Type = typ
		if err := f.Driver.Accept(e); err != nil {
			return err
		}
		return f.Driver.Route(e.ID)
	}
	if err := f.Driver.Fail(ref); err != nil {
		return err
	}
	if err := send("during-backoff", "fixture.person"); err != nil {
		return err
	}
	if _, err := f.Driver.Start(runtimeWork); err == nil {
		return fmt.Errorf("renewing input bypassed backoff")
	}
	f.Clock.Advance(5 * time.Minute)
	if err := f.Driver.Retry(runtimeWork, "", false); err != nil {
		return err
	}
	if ref, err = f.Driver.Start(runtimeWork); err != nil {
		return err
	}
	if err := f.Driver.Fail(ref); err != nil {
		return err
	}
	if err := send("automated", "fixture.news"); err != nil {
		return err
	}
	if _, err := f.Driver.Start(runtimeWork); err == nil {
		return fmt.Errorf("ordinary input renewed spent retries")
	}
	if err := send("person", "fixture.person"); err != nil {
		return err
	}
	if ref, err = f.Driver.Start(runtimeWork); err != nil {
		return fmt.Errorf("renewing input did not start work whose retries are spent: %w", err)
	}
	if err := f.Driver.Fail(ref); err != nil {
		return err
	}
	return RuntimeRead(f, func(tx storage.Tx) error {
		timer, err := tx.Timer(domain.ID("retry/" + string(runtimeWork)))
		if err != nil {
			return fmt.Errorf("renewed work has no fresh retry budget: %w", err)
		}
		if !timer.FireAt.Equal(f.Clock.Now().Add(5 * time.Minute)) {
			return fmt.Errorf("renewed work has no fresh retry budget: retry at %s", timer.FireAt)
		}
		return nil
	})
}

// runtimeWake: input whose route asks for it (RouteDecision.Wake) wakes Work
// from a Wait it doesn't match, whether it arrives while the Work waits or
// was queued during the turn that then waited. The same input without it
// leaves the Work waiting.
func runtimeWake(factory RuntimeFactory) error {
	for _, before := range []bool{false, true} {
		routes := runtimeRoutes("queue")
		base := routes[0].Handler
		routes[0].Handler = routeFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
			d, err := base.Match(context.Background(), in)
			d.Wake = in.Event.Event.Type == "fixture.person"
			return d, err
		})
		f, ref, err := runtimeSeed(factory, RuntimeOptions{Routes: routes})
		if err != nil {
			return err
		}
		send := func(id domain.ID, typ string) error {
			e := runtimeEvent(f, string(id), &runtimeKey)
			e.Type = typ
			if err := f.Driver.Accept(e); err != nil {
				return err
			}
			return f.Driver.Route(e.ID)
		}
		wait := func() error { return runtimeWait(f, ref, false, 1, false) }
		if !before {
			if err := wait(); err != nil {
				return err
			}
		}
		if err := send("news", "fixture.news"); err != nil {
			return err
		}
		if !before {
			if _, err := f.Driver.Start(runtimeWork); err == nil {
				return fmt.Errorf("ordinary input woke a wait it does not match")
			}
		}
		if err := send("person", "fixture.person"); err != nil {
			return err
		}
		if before {
			if err := wait(); err != nil {
				return err
			}
		}
		if err := RuntimeRead(f, func(tx storage.Tx) error {
			w, err := tx.Wait("wait")
			if err != nil {
				return err
			}
			if w.State != domain.WaitWoken || w.WakeEventID != "person" {
				return fmt.Errorf("waking input did not wake the wait: %s by %q", w.State, w.WakeEventID)
			}
			return nil
		}); err != nil {
			return err
		}
		if _, err := f.Driver.Start(runtimeWork); err != nil {
			return fmt.Errorf("woken work did not start: %w", err)
		}
	}
	return nil
}

// runtimeLateAnswer: while its route fails, for a reason that passes, an Event
// for waiting Work wakes nothing, though the Wait matches it, and holds up
// neither later input nor the Wait's timeout. The failure delays what happens to
// the Event and never changes it. So once the route answers, an Event the Wait
// matches wakes the Work whether the route takes it or skips it, and one the
// route only attaches, or skips though the Wait never asked for it, is in the
// Work's history alone.
func runtimeLateAnswer(factory RuntimeFactory) error {
	const late = domain.ID("late")
	for _, c := range []struct {
		answer, typ string
		want        domain.ID
	}{
		{"accepted", "fixture.changed", late},
		{"skipped", "fixture.changed", late},
		{"skipped unasked", "fixture.person", ""},
		{"attached", "fixture.changed", ""},
		{"wakes", "fixture.person", late},
		{"matching", "fixture.changed", "matching"},
		{"timeout", "fixture.changed", "timeout-event"},
	} {
		routes := runtimeRoutes("queue")
		base := routes[0].Handler
		failed := false
		routes[0].Handler = routeFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
			if in.Event.Event.ID != late {
				return base.Match(context.Background(), in)
			}
			if !failed {
				failed = true
				return extension.RouteDecision{}, errors.New("fixture: the route is restarting")
			}
			if strings.HasPrefix(c.answer, "skipped") {
				return extension.Skip("not for this work"), nil
			}
			d, err := base.Match(context.Background(), in)
			d.Wake = c.answer == "wakes"
			if c.answer == "attached" {
				d.Deliver = extension.DeliverNone
			}
			return d, err
		})
		f, ref, err := runtimeSeed(factory, RuntimeOptions{Routes: routes})
		if err != nil {
			return err
		}
		if err := runtimeWait(f, ref, false, 1, c.answer == "timeout"); err != nil {
			return err
		}
		check := func(want domain.ID, diagnostic string) error {
			if err := f.Driver.Wake("wait"); err != nil {
				return err
			}
			return RuntimeRead(f, func(tx storage.Tx) error {
				w, err := tx.Wait("wait")
				if err == nil && (w.WakeEventID != want || (w.State == domain.WaitActive) != (want == "")) {
					err = fmt.Errorf("%s (%s): the wait is %s by %q, want it woken by %q", diagnostic, c.answer, w.State, w.WakeEventID, want)
				}
				return err
			})
		}
		event, other := runtimeEvent(f, string(late), &runtimeKey), runtimeEvent(f, "other", &runtimeKey)
		event.Type, other.Type = c.typ, "fixture.news"
		if err := f.Driver.Accept(event); err != nil {
			return err
		}
		if err := f.Driver.Route(late); err == nil {
			return fmt.Errorf("a failed route was not reported")
		}
		if err := check("", "a wait was judged on an event before its route answered"); err != nil {
			return err
		}
		if err := f.Driver.Accept(other); err != nil {
			return err
		}
		if err := f.Driver.Route("other"); err != nil {
			return fmt.Errorf("a failed route held later input: %w", err)
		}
		f.Clock.Advance(time.Minute)
		route := late
		switch c.answer {
		case "matching":
			route = c.want
			if err := f.Driver.Accept(runtimeEvent(f, string(route), &runtimeKey)); err != nil {
				return err
			}
		case "timeout":
			route = ""
		}
		if route != "" {
			if err := f.Driver.Route(route); err != nil {
				return err
			}
		}
		if err := check(c.want, "after a failed route"); err != nil {
			return err
		}
		if err := RuntimeRead(f, func(tx storage.Tx) error {
			events, err := tx.WorkEvents(runtimeWork, 0, 0)
			if err == nil && !slices.ContainsFunc(events, func(a domain.AcceptedEvent) bool { return a.Event.ID == late && a.Routed == (route == late) }) {
				err = fmt.Errorf("the work's history doesn't have the event whose route failed (%s)", c.answer)
			}
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// runtimeBeforeWork: an Event on a key no Work owns yet isn't decided while an
// earlier one on that key is unrouted, since that one may start the Work it is
// for. So when that one's route fails at first, what the route then says of the
// later Event, seeing the Work, is what counts: here that it is only attached,
// and it ends no Wait.
func runtimeBeforeWork(factory RuntimeFactory) error {
	const second = domain.ID("second")
	routes := runtimeRoutes("queue")
	base := routes[0].Handler
	failed := false
	routes[0].Handler = routeFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if in.Event.Event.ID == "trigger" && !failed {
			failed = true
			return extension.RouteDecision{}, errors.New("fixture: the route is restarting")
		}
		if in.Event.Event.ID == second && in.Work == nil {
			return extension.Skip("starts nothing"), nil
		}
		d, err := base.Match(context.Background(), in)
		if in.Event.Event.ID == second {
			d.Deliver = extension.DeliverNone
		}
		return d, err
	})
	f := factory(RuntimeOptions{Routes: routes})
	for _, id := range []domain.ID{"trigger", second} {
		if err := f.Driver.Accept(runtimeEvent(f, string(id), &runtimeKey)); err != nil {
			return err
		}
	}
	if err := f.Driver.Route("trigger"); err == nil {
		return fmt.Errorf("a failed route was not reported")
	}
	if err := f.Driver.Route(second); err == nil {
		return fmt.Errorf("an event was decided before the one ahead of it on its key")
	}
	f.Clock.Advance(time.Minute)
	for _, id := range []domain.ID{"trigger", second} {
		if err := f.Driver.Route(id); err != nil {
			return err
		}
	}
	ref, err := f.Driver.Start(runtimeWork)
	if err != nil {
		return err
	}
	if err := runtimeWait(f, ref, false, 1, false); err != nil {
		return err
	}
	if err := f.Driver.Wake("wait"); err != nil {
		return err
	}
	return RuntimeRead(f, func(tx storage.Tx) error {
		a, err := tx.Event(second)
		if err != nil {
			return err
		}
		w, err := tx.Wait("wait")
		if err != nil {
			return err
		}
		if a.Disposition != extension.DispositionAttach || a.RoutedWorkID != runtimeWork || w.State != domain.WaitActive {
			return fmt.Errorf("an event from before its work was decided as %q for %q, and the wait is %s by %q", a.Disposition, a.RoutedWorkID, w.State, w.WakeEventID)
		}
		return nil
	})
}

// runtimeAttachedWait: an Event a route only attached (DeliverNone) never
// wakes a Wait, though the Wait matches it, whether it arrives while the Work
// waits or during the turn that then waited. Input of the same type does.
func runtimeAttachedWait(factory RuntimeFactory) error {
	for _, before := range []bool{false, true} {
		routes := runtimeRoutes("queue")
		base := routes[0].Handler
		routes[0].Handler = routeFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
			d, err := base.Match(context.Background(), in)
			if in.Event.Event.ID == "attached" {
				d.Deliver = extension.DeliverNone
			}
			return d, err
		})
		f, ref, err := runtimeSeed(factory, RuntimeOptions{Routes: routes})
		if err != nil {
			return err
		}
		send := func(id domain.ID) error {
			if err := f.Driver.Accept(runtimeEvent(f, string(id), &runtimeKey)); err != nil {
				return err
			}
			return f.Driver.Route(id)
		}
		wait := func() error { return runtimeWait(f, ref, false, 1, false) }
		steps := []func() error{wait, func() error { return send("attached") }}
		if before {
			slices.Reverse(steps)
		}
		// Asked again, the Wait still has nothing to wake it.
		steps = append(steps, func() error { return f.Driver.Wake("wait") })
		for _, step := range steps {
			if err := step(); err != nil {
				return err
			}
		}
		check := func(state domain.WaitState, by domain.ID, diagnostic string) error {
			return RuntimeRead(f, func(tx storage.Tx) error {
				w, err := tx.Wait("wait")
				if err != nil {
					return err
				}
				if w.State != state || w.WakeEventID != by {
					return fmt.Errorf("%s: %s by %q", diagnostic, w.State, w.WakeEventID)
				}
				return nil
			})
		}
		if err := check(domain.WaitActive, "", "an attached event woke a wait"); err != nil {
			return err
		}
		if err := send("input"); err != nil {
			return err
		}
		if err := f.Driver.Wake("wait"); err != nil {
			return err
		}
		if err := check(domain.WaitWoken, "input", "input of the attached event's type did not wake the wait"); err != nil {
			return err
		}
	}
	return nil
}

// runtimeRouteOnly: an Event that only a route may make input
// (domain.Event.RouteOnly) and none takes is in its Work's history and wakes no
// Wait, though the Wait matches it, whether it arrives while the Work waits or
// during the turn that then waited. One that a route takes wakes the Wait as any
// input does, and so does an unmarked Event no route takes.
func runtimeRouteOnly(factory RuntimeFactory) error {
	for _, c := range []struct {
		id           domain.ID
		marked, wake bool
	}{{"declined", true, false}, {"taken", true, true}, {"unmarked", false, true}} {
		for _, before := range []bool{false, true} {
			routes := runtimeRoutes("queue")
			base := routes[0].Handler
			routes[0].Handler = routeFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
				if id := in.Event.Event.ID; id == "declined" || id == "unmarked" {
					return extension.Skip("no route's"), nil
				}
				return base.Match(context.Background(), in)
			})
			f, ref, err := runtimeSeed(factory, RuntimeOptions{Routes: routes})
			if err != nil {
				return err
			}
			wait := func() error { return runtimeWait(f, ref, false, 1, false) }
			steps := []func() error{wait, func() error {
				e := runtimeEvent(f, string(c.id), &runtimeKey)
				e.RouteOnly = c.marked
				if err := f.Driver.Accept(e); err != nil {
					return err
				}
				return f.Driver.Route(c.id)
			}}
			if before {
				slices.Reverse(steps)
			}
			for _, step := range append(steps, func() error { return f.Driver.Wake("wait") }) {
				if err := step(); err != nil {
					return err
				}
			}
			if err := RuntimeRead(f, func(tx storage.Tx) error {
				w, err := tx.Wait("wait")
				if err != nil {
					return err
				}
				if woken := w.State == domain.WaitWoken && w.WakeEventID == c.id; woken != c.wake {
					return fmt.Errorf("%s event, routed before the wait %v: the wait is %s by %q, want woken %v", c.id, before, w.State, w.WakeEventID, c.wake)
				}
				a, err := tx.Event(c.id)
				if err == nil && c.id == "declined" && (!a.Routed || a.RoutedWorkID != runtimeWork || a.Disposition != extension.DispositionAttach) {
					return fmt.Errorf("%s event is not in its work's history as no input: %q for %q", c.id, a.Disposition, a.RoutedWorkID)
				}
				return err
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// runtimeUnroutedWait: a sweep that reaches an Event before the router leaves
// it alone, since only its route says whether it is input. Once routed, it
// wakes the Wait if it is input and never if it was only attached. A due
// timeout still wakes the Wait, and never makes an earlier attached Event
// input on the way.
func runtimeUnroutedWait(factory RuntimeFactory) error {
	for _, c := range []struct {
		typ               string
		attached, timeout bool
		want              domain.ID
	}{
		{"fixture.changed", false, false, "early"},
		{"fixture.changed", true, false, ""},
		{"fixture.changed", true, true, "timeout-event"},
		{"fixture.other", true, true, "timeout-event"},
	} {
		routes := runtimeRoutes("queue")
		base := routes[0].Handler
		routes[0].Handler = routeFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
			d, err := base.Match(context.Background(), in)
			if in.Event.Event.ID == "early" && c.attached {
				d.Deliver = extension.DeliverNone
			}
			return d, err
		})
		f, ref, err := runtimeSeed(factory, RuntimeOptions{Routes: routes})
		if err != nil {
			return err
		}
		if err := runtimeWait(f, ref, false, 1, c.timeout); err != nil {
			return err
		}
		early := runtimeEvent(f, "early", &runtimeKey)
		early.Type = c.typ
		if err := f.Driver.Accept(early); err != nil {
			return err
		}
		if c.timeout {
			f.Clock.Advance(time.Minute)
		}
		if err := f.Driver.Wake("wait"); err != nil {
			return err
		}
		if err := RuntimeRead(f, func(tx storage.Tx) error {
			w, err := tx.Wait("wait")
			if err != nil {
				return err
			}
			a, err := tx.Event("early")
			if err != nil {
				return err
			}
			if w.State != domain.WaitActive || a.Routed {
				return fmt.Errorf("a sweep judged an event before it was routed: wait %s, event %q", w.State, a.Disposition)
			}
			return nil
		}); err != nil {
			return err
		}
		if err := f.Driver.Route("early"); err != nil {
			return err
		}
		if err := f.Driver.Wake("wait"); err != nil {
			return err
		}
		if err := RuntimeRead(f, func(tx storage.Tx) error {
			w, err := tx.Wait("wait")
			if err != nil {
				return err
			}
			if w.WakeEventID != c.want {
				return fmt.Errorf("a wait swept before its event was routed woke by %q, want %q", w.WakeEventID, c.want)
			}
			a, err := tx.Event("early")
			if err != nil {
				return err
			}
			if c.attached && a.Disposition != extension.DispositionAttach {
				return fmt.Errorf("an attached event was taken as input: %q", a.Disposition)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
func runtimeRetryCancel(factory RuntimeFactory) error {
	for _, cancelFirst := range []bool{false, true} {
		f, ref, err := runtimeSeed(factory, RuntimeOptions{})
		if err != nil {
			return err
		}
		if err := f.Driver.Fail(ref); err != nil {
			return err
		}
		f.Clock.Advance(5 * time.Minute)
		if cancelFirst {
			if err := f.Driver.Cancel(runtimeWork); err != nil {
				return err
			}
			if err := f.Driver.Retry(runtimeWork, "", false); err == nil {
				return fmt.Errorf("cancelled work retried")
			}
		} else {
			if err := f.Driver.Retry(runtimeWork, "", false); err != nil {
				return err
			}
			if err := f.Driver.Cancel(runtimeWork); err != nil {
				return err
			}
		}
		if _, err := f.Driver.Start(runtimeWork); err == nil {
			return fmt.Errorf("retry/cancel left runnable work")
		}
	}
	return nil
}
func runtimeChains(factory RuntimeFactory) error {
	f := factory(RuntimeOptions{MaxDepth: 2, PerMinute: 2})
	root := runtimeEvent(f, "root", nil)
	if err := f.Driver.Accept(root); err != nil {
		return err
	}
	parent := root.ID
	for _, id := range []string{"child-created", "generated-timer"} {
		e := runtimeEvent(f, id, nil)
		e.Type = "core.work.created"
		if id == "generated-timer" {
			e.Type = "core.timer.fired"
		}
		e.CausationID = parent
		if err := f.Driver.Derive(e); err != nil {
			return err
		}
		if err := f.Driver.Derive(e); err != nil {
			return fmt.Errorf("replay consumed chain budget: %w", err)
		}
		parent = e.ID
	}
	if f.Restart == nil {
		return fmt.Errorf("missing restart adapter")
	}
	f.Driver = f.Restart()
	tooDeep := runtimeEvent(f, "too-deep", nil)
	tooDeep.CausationID = parent
	if err := f.Driver.Derive(tooDeep); err == nil {
		return fmt.Errorf("chain depth bound bypassed")
	}
	tooFast := runtimeEvent(f, "too-fast", nil)
	tooFast.CausationID = root.ID
	if err := f.Driver.Derive(tooFast); err == nil {
		return fmt.Errorf("per-chain rate bound bypassed")
	}
	f.Clock.Advance(time.Minute)
	if err := f.Driver.Derive(tooFast); err != nil {
		return err
	}
	if err := f.Driver.Derive(tooDeep); err == nil {
		return fmt.Errorf("clock reset chain depth")
	}
	return RuntimeRead(f, func(tx storage.Tx) error {
		if _, err := tx.Event("too-deep"); !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("rejected child leaked")
		}
		return nil
	})
}

func runtimeWaitBoundary(factory RuntimeFactory) error {
	f, ref, err := runtimeSeed(factory, RuntimeOptions{})
	if err != nil {
		return fmt.Errorf("boundary: %w", err)
	}
	// The trigger at sequence 1 must not satisfy an exclusive boundary of 1.
	if err := runtimeWait(f, ref, false, 1, true); err != nil {
		return fmt.Errorf("boundary: %w", err)
	}
	if err := RuntimeRead(f, func(tx storage.Tx) error {
		w, err := tx.Wait("wait")
		if err == nil && w.State != domain.WaitActive {
			return fmt.Errorf("watermark reused observed event")
		}
		return err
	}); err != nil {
		return fmt.Errorf("boundary: %w", err)
	}
	f.Driver = f.Restart()
	f.Clock.Advance(time.Minute)
	if err := f.Driver.Wake("wait"); err != nil {
		return fmt.Errorf("boundary wake: %w", err)
	}
	if err := RuntimeRead(f, func(tx storage.Tx) error {
		w, err := tx.Wait("wait")
		if err == nil && w.WakeEventID != "timeout-event" {
			return fmt.Errorf("deadline woke without accepted timeout")
		}
		return err
	}); err != nil {
		return fmt.Errorf("boundary: %w", err)
	}
	if _, err := f.Driver.Start(runtimeWork); err != nil {
		return fmt.Errorf("boundary start: %w", err)
	}
	return nil
}
func runtimeChainRace(factory RuntimeFactory) error {
	f := factory(RuntimeOptions{PerMinute: 1})
	if err := f.Driver.Accept(runtimeEvent(f, "root", nil)); err != nil {
		return err
	}
	gate := make(chan struct{})
	results := make(chan error, 2)
	for _, id := range []string{"left", "right"} {
		go func(id string) {
			<-gate
			e := runtimeEvent(f, id, nil)
			e.CausationID = "root"
			results <- f.Driver.Derive(e)
		}(id)
	}
	close(gate)
	success := 0
	for i := 0; i < 2; i++ {
		if <-results == nil {
			success++
		}
	}
	if success != 1 {
		return fmt.Errorf("concurrent siblings exceeded shared chain budget: %d", success)
	}
	return RuntimeRead(f, func(tx storage.Tx) error {
		all, err := tx.Events(0, 0)
		if err != nil {
			return err
		}
		if len(all) != 2 {
			return fmt.Errorf("chain rejection leaked accepted effects")
		}
		return nil
	})
}
func runtimeUnmatched(factory RuntimeFactory) error {
	f := factory(RuntimeOptions{})
	if err := f.Driver.Accept(runtimeEvent(f, "unmatched", nil)); err != nil {
		return err
	}
	if err := f.Driver.Route("unmatched"); err != nil {
		return err
	}
	if err := RuntimeRead(f, func(tx storage.Tx) error {
		a, err := tx.Event("unmatched")
		if err != nil {
			return err
		}
		if !a.Routed || a.Disposition != "unmatched" || a.RoutedWorkID != "" {
			return fmt.Errorf("unmatched audit missing")
		}
		return nil
	}); err != nil {
		return err
	}
	f, _, err := runtimeSeed(factory, RuntimeOptions{})
	if err != nil {
		return err
	}
	key := domain.CorrelationKey{Source: runtimeKey.Source, ExternalID: "unowned"}
	e := runtimeEvent(f, "contradictory", &key)
	e.WorkID = runtimeWork
	if err := f.Driver.Accept(e); !errors.Is(err, storage.ErrConflict) {
		return fmt.Errorf("accepted an event whose work doesn't own its key: %v", err)
	}
	return nil
}

// runtimeContradictory: an Event whose Work and key disagree is refused at
// acceptance, but one can be in the store already (an older writer's). Routing
// settles it as failed the first time it meets it, so it holds neither the
// waiting Work's timeout nor its later input, and it wakes nothing itself.
func runtimeContradictory(factory RuntimeFactory) error {
	const other = domain.ID("work/other")
	unowned := domain.CorrelationKey{Source: runtimeKey.Source, ExternalID: "unowned"}
	theirs := domain.CorrelationKey{Source: runtimeKey.Source, ExternalID: "theirs"}
	for _, c := range []struct {
		name string
		work domain.ID
		key  domain.CorrelationKey
	}{
		{"a key no work owns", runtimeWork, unowned},
		{"another work's key", runtimeWork, theirs},
		{"another work, and the key waited on", other, runtimeKey},
	} {
		for _, wake := range []domain.ID{"timeout-event", "later"} {
			f, ref, err := runtimeSeed(factory, RuntimeOptions{})
			if err != nil {
				return err
			}
			if err := runtimeWait(f, ref, false, 1, true); err != nil {
				return err
			}
			e := runtimeEvent(f, "contradictory", &c.key)
			e.WorkID = c.work
			if err := RuntimeRead(f, func(tx storage.Tx) error {
				w, err := tx.Work(runtimeWork)
				if err != nil {
					return err
				}
				if err = tx.PutWork(domain.Work{ID: other, Kind: "fixture.work", ScopeID: w.ScopeID, State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{theirs}}, 0); err != nil {
					return err
				}
				_, _, err = tx.AcceptEvent(e)
				return err
			}); err != nil {
				return err
			}
			// A runtime may say why it gave up on the Event, as it does
			// when a route fails for good; what counts is what it stored.
			routeErr := f.Driver.Route(e.ID)
			if err := RuntimeRead(f, func(tx storage.Tx) error {
				a, err := tx.Event(e.ID)
				if err == nil && (!a.Routed || a.Disposition != "failed" || a.RoutedWorkID != "") {
					err = fmt.Errorf("%s: a contradictory event was left routed %v as %q to %q: %v", c.name, a.Routed, a.Disposition, a.RoutedWorkID, routeErr)
				}
				return err
			}); err != nil {
				return err
			}
			if wake == "timeout-event" {
				f.Clock.Advance(time.Minute)
			} else {
				if err := f.Driver.Accept(runtimeEvent(f, "later", &runtimeKey)); err != nil {
					return err
				}
				if err := f.Driver.Route("later"); err != nil {
					return fmt.Errorf("%s: a contradictory event held later input: %w", c.name, err)
				}
			}
			if err := f.Driver.Wake("wait"); err != nil {
				return fmt.Errorf("%s: a contradictory event held a wake: %w", c.name, err)
			}
			if err := RuntimeRead(f, func(tx storage.Tx) error {
				w, err := tx.Wait("wait")
				if err == nil && (w.State != domain.WaitWoken || w.WakeEventID != wake) {
					err = fmt.Errorf("%s: wait %s woke by %q, want %q", c.name, w.State, w.WakeEventID, wake)
				}
				return err
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// runtimeAttachOnly: a match that only attaches (extension.DeliverNone)
// gives the Work the key and records the Event in its history, but queues
// no input, so the attempt's completion ends the Work instead of starting
// another turn. With no Work to attach to it creates none.
func runtimeAttachOnly(factory RuntimeFactory) error {
	opened := domain.CorrelationKey{Source: runtimeKey.Source, ExternalID: "opened"}
	routes := runtimeRoutes("queue")
	base := routes[0].Handler
	routes[0].Handler = routeFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		d, err := base.Match(context.Background(), in)
		if in.Event.Event.Type == "fixture.opened" {
			d.AttachKeys, d.Deliver = []domain.CorrelationKey{opened}, extension.DeliverNone
		}
		return d, err
	})
	f, ref, err := runtimeSeed(factory, RuntimeOptions{Routes: routes})
	if err != nil {
		return err
	}
	e := runtimeEvent(f, "opened", nil)
	e.Type, e.WorkID = "fixture.opened", runtimeWork
	if err := f.Driver.Accept(e); err != nil {
		return err
	}
	if err := f.Driver.Route(e.ID); err != nil {
		return err
	}
	if err := f.Driver.Complete(ref); err != nil {
		return err
	}
	if err := RuntimeRead(f, func(tx storage.Tx) error {
		a, err := tx.Event("opened")
		if err != nil {
			return err
		}
		if !a.Routed || a.Disposition != extension.DispositionAttach || a.RoutedWorkID != runtimeWork {
			return fmt.Errorf("attach audit missing: %q %q", a.Disposition, a.RoutedWorkID)
		}
		owner, err := tx.WorkByCorrelation(opened)
		if err != nil || owner.ID != runtimeWork {
			return fmt.Errorf("attached key not owned by the Work: %v", err)
		}
		if owner.State != domain.WorkCompleted {
			return fmt.Errorf("attach-only event was queued as input: Work is %s", owner.State)
		}
		return nil
	}); err != nil {
		return err
	}
	orphan := runtimeEvent(f, "orphan", &domain.CorrelationKey{Source: runtimeKey.Source, ExternalID: "orphan"})
	orphan.Type = "fixture.opened"
	if err := f.Driver.Accept(orphan); err != nil {
		return err
	}
	if err := f.Driver.Route(orphan.ID); err != nil {
		return err
	}
	return RuntimeRead(f, func(tx storage.Tx) error {
		o, err := tx.Event("orphan")
		if err != nil {
			return err
		}
		if !o.Routed || o.Disposition != "unmatched" || o.RoutedWorkID != "" {
			return fmt.Errorf("attach with no Work created one: %q %q", o.Disposition, o.RoutedWorkID)
		}
		if _, err := tx.Work("fixture/account/orphan"); !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("attach with no Work created one")
		}
		return nil
	})
}
