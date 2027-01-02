package runtime_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// When a source moves away from waiting Work (#1662), the news of that ends a
// Wait for what the source gave, on the Work's own key or another's. A Wait for
// anything else goes on, and the Work reads the news when it ends. No route is
// asked about it, and a turn that was running when it came can't wait for good
// afterwards.
func TestAWaitForASourceThatMovedEnds(t *testing.T) {
	// The Work's own key is the hook's, which gives only oneShotFamily.
	hook := extension.Source{Namespace: "fixture/account", ScopeID: "routing-scope"}
	pulls := extension.Source{Namespace: "fixture/pulls", ScopeID: "routing-scope"}
	pull := domain.CorrelationKey{Source: pulls.Namespace, ExternalID: "pull/7"}
	dependency := func(w *lateWork, wait domain.ID) {
		if err := w.driver.Scheduler.Subscribe(w.t.Context(), runtime.SubscriptionRequest{ID: "sub", WaitID: wait, SourceScopeID: "routing-scope", SourceKey: pull, Types: []string{changedFamily}, TargetKey: w.key, AliasType: "fixture.alias"}); err != nil {
			w.t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name     string
		moves    extension.Source
		types    []string
		depends  bool
		told     bool
		wakes    bool
		standing bool
	}{
		{name: "its own key, any type", moves: hook, told: true, wakes: true},
		{name: "its own key, a type the source gives", moves: hook, types: []string{oneShotFamily}, told: true, wakes: true},
		{name: "its own key, another type", moves: hook, types: []string{"fixture.applied"}, told: true},
		{name: "a dependency", moves: pulls, types: []string{"fixture.alias"}, depends: true, told: true, wakes: true},
		{name: "another source's dependency", moves: pulls, types: []string{"fixture.alias"}},
		{name: "standing Work's dependency", moves: pulls, types: []string{"fixture.alias"}, depends: true, told: true, wakes: true, standing: true},
	} {
		for _, during := range []bool{false, true} {
			if during && (tc.depends || !tc.told) {
				continue // a dependency is declared only as the turn ends
			}
			name := tc.name + ", waiting"
			if during {
				name = tc.name + ", in a turn that then waits"
			}
			t.Run(name, func(t *testing.T) {
				w := newLateWork(t, func(id domain.ID) error {
					if strings.HasPrefix(string(id), "source-unheard/") {
						t.Errorf("a route was asked about %s", id)
					}
					return nil
				})
				if err := w.f.Store.Transact(t.Context(), storage.Guard{Now: w.f.Clock.Now()}, func(tx storage.Tx) error {
					return tx.PutScope(domain.Scope{ID: "elsewhere", Name: "elsewhere"}, 0)
				}); err != nil {
					t.Fatal(err)
				}
				ingress, err := runtime.NewIngress(w.f.Store, w.f.Clock.Now, runtime.IngressOptions{
					Declared: func() map[string]string { return nil }, Standing: func(string) bool { return tc.standing }})
				if err != nil {
					t.Fatal(err)
				}
				register := func(s extension.Source) {
					t.Helper()
					adapter := newFixtureIngress()
					if s.Namespace == hook.Namespace {
						adapter = pushOnlyIngress()
					}
					if err := ingress.Register(context.Background(), s.Namespace+" in "+string(s.ScopeID), s, adapter, time.Minute); err != nil {
						t.Fatal(err)
					}
				}
				register(hook)
				register(pulls)
				move := func() {
					ingress.Unregister(tc.moves.Namespace + " in routing-scope")
					moved := tc.moves
					moved.ScopeID = "elsewhere"
					register(moved)
				}
				var wait domain.ID
				if during {
					seen := w.latest()
					move()
					wait = w.parkAfter(seen, false, tc.types...)
				} else {
					wait = w.park(false, tc.types...)
					if tc.depends {
						dependency(w, wait)
					}
					move()
				}
				var news []domain.AcceptedEvent
				w.read(func(tx storage.Tx) (err error) {
					news, err = tx.TypeEvents(domain.TypeSourceUnheard, nil, 0, 0)
					return err
				})
				if !tc.told {
					if len(news) != 0 {
						t.Fatalf("the Work was told %+v", news)
					}
					w.wokenBy(wait, "")
					return
				}
				if len(news) != 1 || news[0].Event.WorkID != lateWorkID {
					t.Fatalf("the Work was told %+v", news)
				}
				id := news[0].Event.ID
				requireRoute(t, w.driver, id)
				if !tc.wakes {
					w.wokenBy(wait, "")
					if got := w.queued(); !slices.Equal(got, []domain.ID{id}) {
						t.Fatalf("the Work is to read %v, want %s", got, id)
					}
					return
				}
				w.wokenBy(wait, id)
				if got := w.start(); !slices.Contains(got, id) {
					t.Fatalf("the woken turn reads %v, want %s", got, id)
				}
			})
		}
	}
}
