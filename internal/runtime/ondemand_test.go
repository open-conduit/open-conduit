package runtime_test

import (
	"context"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// A Work's ask for its resource is kept until a launch settles it, and the
// answer until a turn has ended normally. A Work that was given the resource
// has it at every launch from then on; one that wasn't may ask again. The
// version it reads stays put while it has none.
func TestResourceDemand(t *testing.T) {
	ctx := context.Background()
	repo := extension.BindingResource{Provider: "git", Config: []byte(`{"checkout":"a"}`)}
	type fixture struct {
		ask, turn func()
		demand    func(wanted, asked bool, snapshot string)
		unmade    func(latest, problem string) runtime.ResourceNews
		acquired  func(ref, snapshot string, setupFailed bool) runtime.ResourceNews
	}
	start := func(t *testing.T) fixture {
		f, s := homeScheduler(t, true, func(context.Context) (*domain.ArtifactRef, error) { return nil, nil })
		work := seedSchedulerWork(t, f, "demand")
		in := func(fn func(storage.Tx) error) {
			t.Helper()
			if err := f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, fn); err != nil {
				t.Fatal(err)
			}
		}
		return fixture{
			ask: func() {
				t.Helper()
				in(func(tx storage.Tx) error { return runtime.AskResourceInTx(tx, work, f.Clock.Now()) })
			},
			turn: func() {
				t.Helper()
				a, err := s.Start(ctx, work)
				if err != nil {
					t.Fatal(err)
				}
				if err = s.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "over"}}); err != nil {
					t.Fatal(err)
				}
			},
			demand: func(wanted, asked bool, snapshot string) {
				t.Helper()
				in(func(tx storage.Tx) error {
					d, err := runtime.ResourceDemandInTx(tx, work, repo)
					if err == nil && (d.Wanted != wanted || d.Asked != asked || d.Snapshot != snapshot) {
						t.Fatalf("demand = %+v, want wanted %v, asked %v at %q", d, wanted, asked, snapshot)
					}
					return err
				})
			},
			unmade: func(latest, problem string) (news runtime.ResourceNews) {
				t.Helper()
				in(func(tx storage.Tx) (err error) {
					news, _, err = runtime.UnmadeResourceInTx(tx, work, runtime.UnmadeResource{Of: repo, Latest: latest, Problem: problem})
					return err
				})
				return news
			},
			acquired: func(ref, snapshot string, setupFailed bool) (news runtime.ResourceNews) {
				t.Helper()
				in(func(tx storage.Tx) (err error) {
					news, err = runtime.AcquiredResourceInTx(tx, work, runtime.AcquiredResource{Of: repo, Ref: ref, Snapshot: snapshot, SetupFailed: setupFailed})
					return err
				})
				return news
			},
		}
	}

	t.Run("made", func(t *testing.T) {
		f := start(t)
		f.demand(false, false, "")
		if news := f.unmade("v1", ""); news.Asked || news.Latest != "v1" {
			t.Fatalf("the first launch: %+v", news)
		}
		if news := f.unmade("v2", ""); news.Latest != "v2" || news.LatestTold {
			t.Fatalf("a newer version came out: %+v", news)
		}
		f.demand(false, false, "v1") // still where it was
		f.ask()
		f.demand(true, true, "v1")
		if news := f.acquired("work-1", "v1", false); !news.Asked || news.MovedFrom != "" {
			t.Fatalf("made: %+v", news)
		}
		f.demand(true, false, "v1")
		if news := f.acquired("work-1", "v1", false); !news.Asked {
			t.Fatalf("that turn never ran, and it isn't told again: %+v", news)
		}
		f.turn()
		if news := f.acquired("work-1", "v1", false); news.Asked {
			t.Fatalf("told, and told again: %+v", news)
		}
		f.demand(true, false, "v1")
	})

	t.Run("not made", func(t *testing.T) {
		f := start(t)
		f.unmade("v1", "")
		f.ask()
		if news := f.acquired("work-1", "v1", true); news.Asked {
			t.Fatalf("one whose setup failed answered the ask: %+v", news)
		}
		f.demand(true, true, "v1")
		if news := f.unmade("v1", "no room"); !news.Asked || news.Problem != "no room" {
			t.Fatalf("refused: %+v", news)
		}
		f.demand(false, false, "v1")
		if news := f.unmade("v1", ""); !news.Asked || news.Problem != "no room" {
			t.Fatalf("that turn never ran, and it isn't told again: %+v", news)
		}
		f.turn()
		if news := f.unmade("v1", ""); news.Asked || news.Problem != "" {
			t.Fatalf("told, and told again: %+v", news)
		}
		f.ask()
		f.demand(true, true, "v1")
	})

	// Work whose binding made the resource at launch before it was made on
	// demand goes on having it.
	t.Run("had one", func(t *testing.T) {
		f := start(t)
		f.acquired("work-1", "v1", false)
		f.demand(true, false, "v1")
	})
}
