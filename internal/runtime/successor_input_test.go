package runtime_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// succeeded is a fixture whose Work on key has finished and been succeeded,
// by news on key, by next, which is running under ref. The successor owns a
// key of its own; news still carries key.
func succeeded(t *testing.T, mode string) (f conformance.RuntimeFixture, key, own domain.CorrelationKey, next domain.ID, ref domain.LeaseRef) {
	t.Helper()
	key = domain.CorrelationKey{Source: "fixture/account", ExternalID: "report"}
	next = "work/report/g2"
	own = domain.CorrelationKey{Source: key.Source, ExternalID: string(next)}
	succeeds := routingHandlerFunc(func(in extension.RouteInput) (extension.RouteDecision, error) {
		if in.Work != nil && in.Work.State.Terminal() {
			return extension.RouteDecision{Match: true, Successor: true, CreateID: next, Kind: in.Work.Kind, AttachKeys: []domain.CorrelationKey{own}}, nil
		}
		return routingDecision(in)
	})
	f = waitFixture(t, mode, conformance.RuntimeOptions{Routes: []conformance.RuntimeRoute{{Route: domain.Route{Name: "default", ActivePolicy: "queue"}, Handler: succeeds}}})
	requireAccept(t, f, "first", &key)
	requireRoute(t, f.Driver, "first")
	first, err := f.Driver.Start("work/report")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Driver.Complete(first); err != nil {
		t.Fatal(err)
	}
	requireAccept(t, f, "again", &key)
	requireRoute(t, f.Driver, "again")
	routeUnrouted(t, f)
	if ref, err = f.Driver.Start(next); err != nil {
		t.Fatal(err)
	}
	return f, key, own, next, ref
}

// routeUnrouted routes what is unrouted, in the order it was accepted.
func routeUnrouted(t *testing.T, f conformance.RuntimeFixture) {
	t.Helper()
	var ids []domain.ID
	routingRead(t, f, func(tx storage.Tx) error {
		ids = nil
		events, err := tx.UnroutedEvents(0, 0)
		for _, a := range events {
			ids = append(ids, a.Event.ID)
		}
		return err
	})
	for _, id := range ids {
		requireRoute(t, f.Driver, id)
	}
}

// Input for a waiting successor carries the key of the Work it succeeds. What
// its Wait doesn't match is kept as context, as for any waiting Work, and is
// not left unrouted for good.
func TestWaitingSuccessorTakesInUnmatchedInput(t *testing.T) {
	for _, mode := range []string{"persistent", "reopen"} {
		t.Run(mode, func(t *testing.T) {
			f, key, own, next, ref := succeeded(t, mode)
			var boundary uint64
			routingRead(t, f, func(tx storage.Tx) error { var err error; boundary, err = tx.LatestSequence(); return err })
			if err := f.Driver.Wait(ref, domain.Wait{ID: "wait", AfterSequence: boundary, Match: domain.EventMatch{Keys: []domain.CorrelationKey{own}, Types: []string{"fixture.wanted"}}}, false); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"chatter", "more"} {
				requireAccept(t, f, id, &key)
			}
			// Routing the later one first takes in the earlier one with it.
			requireRoute(t, f.Driver, "more")
			routingRead(t, f, func(tx storage.Tx) error {
				for _, id := range []domain.ID{"chatter", "more"} {
					a, err := tx.Event(id)
					if err != nil {
						return err
					}
					if !a.Routed || a.RoutedWorkID != next || a.Disposition != "wait_context" {
						t.Errorf("%s was not taken in as context: %+v", id, a)
					}
				}
				w, err := tx.Work(next)
				if err == nil && w.State != domain.WorkWaiting {
					t.Errorf("unmatched input left the successor %s", w.State)
				}
				return err
			})
			wanted := routingEvent(f, "wanted", &key)
			wanted.Type = "fixture.wanted"
			if err := f.Driver.Accept(wanted); err != nil {
				t.Fatal(err)
			}
			requireRoute(t, f.Driver, "wanted")
			routingRead(t, f, func(tx storage.Tx) error {
				inputs, err := runtime.PendingInputsInTx(tx, next)
				if err != nil {
					return err
				}
				var got []domain.ID
				for _, in := range inputs {
					got = append(got, in.EventID)
				}
				if want := []domain.ID{"chatter", "more", "wanted"}; !slices.Equal(got, want) {
					t.Errorf("the woken successor reads %v, want %v", got, want)
				}
				return nil
			})
		})
	}
}

// A successor doesn't complete ahead of input that has been accepted for it
// and not yet routed, though that carries the key of the Work it succeeds.
// Input that names the finished Work itself is that Work's, and holds nothing
// up.
func TestSuccessorCompletesAfterItsUnroutedInput(t *testing.T) {
	for _, mode := range []string{"persistent", "reopen"} {
		t.Run(mode, func(t *testing.T) {
			f, key, _, next, ref := succeeded(t, mode)
			state := func() (s domain.WorkState) {
				t.Helper()
				routingRead(t, f, func(tx storage.Tx) error { w, err := tx.Work(next); s = w.State; return err })
				return s
			}
			requireAccept(t, f, "late", &key)
			if err := f.Driver.Complete(ref); err != nil {
				t.Fatal(err)
			}
			if got := state(); got != domain.WorkReady {
				t.Fatalf("the successor ended %s with input it never read", got)
			}
			requireRoute(t, f.Driver, "late")
			again, err := f.Driver.Start(next)
			if err != nil {
				t.Fatalf("the late input starts no attempt: %v", err)
			}
			named := routingEvent(f, "named", &key)
			named.WorkID = "work/report"
			if err := f.Driver.Accept(named); err != nil {
				t.Fatal(err)
			}
			if err := f.Driver.Complete(again); err != nil {
				t.Fatal(err)
			}
			if got := state(); got != domain.WorkCompleted {
				t.Fatalf("input for the Work it succeeds left the successor %s", got)
			}
		})
	}
}

// A long chain of successors is still routed: the keys that lead to the last
// of them are more than one storage query takes.
func TestLongSuccessorChainIsRouted(t *testing.T) {
	const links = 520
	f, key, _, first, ref := succeeded(t, "persistent")
	if err := f.Driver.Complete(ref); err != nil {
		t.Fatal(err)
	}
	var last domain.ID
	routingRead(t, f, func(tx storage.Tx) error {
		last = first // a transaction may be run again
		for i := range links {
			w, err := tx.Work(last)
			if err != nil {
				return err
			}
			if i > 0 {
				w.State = domain.WorkCompleted
				if err = tx.PutWork(w, w.Revision); err != nil {
					return err
				}
			}
			last = domain.ID(fmt.Sprintf("work/report/g%d", i+3))
			if err = runtime.LinkSuccessor(tx, w.ID, domain.Work{ID: last, Kind: w.Kind, ScopeID: w.ScopeID, State: domain.WorkReady,
				CorrelationKeys: []domain.CorrelationKey{{Source: key.Source, ExternalID: string(last)}}}); err != nil {
				return err
			}
		}
		return nil
	})
	requireAccept(t, f, "news", &key)
	requireRoute(t, f.Driver, "news")
	routingRead(t, f, func(tx storage.Tx) error {
		a, err := tx.Event("news")
		if err == nil && a.RoutedWorkID != last {
			t.Errorf("news went to %q, want %s", a.RoutedWorkID, last)
		}
		return err
	})
}
