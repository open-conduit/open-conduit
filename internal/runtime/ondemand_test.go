package runtime_test

import (
	"context"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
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

// Calling extension.AcquireResource, which a run must be granted, is the one
// thing that asks for a Work's resource. A plan for the very same wait from
// another operation, or from a gate, parks the run and has nothing made.
func TestOnlyAcquireResourceAsks(t *testing.T) {
	repo := extension.BindingResource{Provider: "git", Config: []byte(`{"checkout":"a"}`)}
	plan := extension.WaitPlan{Wait: extension.WaitRequest{Match: domain.EventMatch{Types: []string{domain.TypeResourceAsked}}}}
	waits := func(context.Context, extension.Authority, domain.Payload) (extension.WaitPlan, error) {
		return plan, nil
	}
	for name, tc := range map[string]struct {
		call  string
		gated bool
		asks  bool
	}{
		"the operation":        {extension.AcquireResource, false, true},
		"another one's wait":   {"fixture.wait", false, false},
		"a gate that holds it": {extension.AcquireResource, true, false},
		"a gate on another":    {"fixture.wait", true, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f, e := schedulerFixture(t, "open", routingOptions(routingHandlerFunc(routingDecision), "queue"))
			belt, err := runtime.NewToolbelt(f.Store, f.Clock.Now, f.Driver.(*schedulerDriver).Router, runtime.ToolbeltOptions{})
			if err != nil {
				t.Fatal(err)
			}
			regs := []extension.Registration{
				{Name: "resource", Operations: []extension.Operation{{Name: extension.AcquireResource, Wait: waits}}},
				{Name: "fixture", Operations: []extension.Operation{{Name: "fixture.wait", Wait: waits}}},
			}
			if tc.gated {
				regs = append(regs, extension.Registration{Name: "holds", Gate: func(context.Context, extension.Authority, extension.GateCall) (*extension.WaitPlan, error) {
					return &plan, nil
				}})
			}
			for _, r := range regs {
				r.Version = extension.ContractVersion
				if err = belt.Register(r); err != nil {
					t.Fatal(err)
				}
			}
			e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
				return &schedulerHandle{}, r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)})
			}
			s := runtimetest.NewScheduler(t, f, runtime.SchedulerOptions{Owner: "daemon", LeaseDuration: time.Hour, Timeout: time.Hour, Generation: "fixture-generation",
				Executors: map[string]extension.Executor{"fixture": e}, Toolbelt: belt,
				ToolbeltEndpoints: func(context.Context, domain.ID, string) (string, string, error) { return "", "", nil }})
			work := seedSchedulerWork(t, f, "asks")
			a, err := s.Start(ctx, work)
			if err != nil {
				t.Fatal(err)
			}
			token, err := belt.Issue(ctx, extension.Authority{ScopeID: "routing-scope", WorkID: work, ExecutionID: a.Lease.ExecutionID, Lease: a.Lease, ExpiresAt: f.Clock.Now().Add(time.Hour), Operations: []string{tc.call}})
			if err != nil {
				t.Fatal(err)
			}
			out, err := belt.Call(ctx, token, extension.ToolCall{Operation: tc.call})
			if err != nil || out.Wait == nil {
				t.Fatalf("the call: %+v %v", out, err)
			}
			if err = s.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "parked"}}); err != nil {
				t.Fatal(err)
			}
			if err = f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
				demand, err := runtime.ResourceDemandInTx(tx, work, repo)
				if err != nil {
					return err
				}
				w, err := tx.Work(work)
				if err != nil {
					return err
				}
				want := domain.WorkWaiting
				if tc.asks {
					want = domain.WorkReady // to be launched, and its resource made
				}
				if demand.Wanted != tc.asks || w.State != want {
					t.Errorf("its resource is wanted: %v, and its Work is %s, want %v and %s", demand.Wanted, w.State, tc.asks, want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// turnGap launches the Work's next turn the moment one's end has committed,
// before Complete does anything else.
type turnGap struct {
	storage.Store
	turn domain.ID // the execution whose end to wait for
	next func()
}

func (g *turnGap) Transact(ctx context.Context, guard storage.Guard, fn func(storage.Tx) error) error {
	over := false
	err := g.Store.Transact(ctx, guard, func(tx storage.Tx) error {
		if err := fn(tx); err != nil || g.next == nil {
			return err
		}
		x, err := tx.Execution(g.turn)
		over = err == nil && x.State != domain.ExecutionRunning
		return err
	})
	if err == nil && over {
		next := g.next
		g.next = nil
		next()
	}
	return err
}

// What a turn was told is settled as it ends, so that a next turn that starts
// at once isn't told again, and what that turn's own launch has to tell is
// still told to its retry. A turn that fails leaves its news to its retry,
// whoever says that it failed.
func TestTurnsNewsIsSettledAsItEnds(t *testing.T) {
	repo := extension.BindingResource{Provider: "git", Config: []byte(`{"checkout":"a"}`)}
	outcome := func(kind domain.OutcomeKind) *domain.Outcome { return &domain.Outcome{Kind: kind, Summary: "over"} }
	for name, tc := range map[string]struct {
		call  *extension.ToolCall // what the turn declares before it ends
		ends  domain.OutcomeKind
		state domain.ExecutionState
		again bool
	}{
		"handed back": {ends: domain.OutcomeHandoff, state: domain.ExecutionHandoff},
		"left waiting": {call: &extension.ToolCall{Operation: extension.Wait, Wait: &extension.WaitRequest{Match: domain.EventMatch{Types: []string{"fixture.changed"}}}},
			ends: domain.OutcomeHandoff, state: domain.ExecutionWaiting},
		"failed": {ends: domain.OutcomeFailed, state: domain.ExecutionFailed, again: true},
		"declared failed": {call: &extension.ToolCall{Operation: extension.DeclareOutcome, Outcome: outcome(domain.OutcomeFailed)},
			ends: domain.OutcomeHandoff, state: domain.ExecutionFailed, again: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f, e := schedulerFixture(t, "open", routingOptions(routingHandlerFunc(routingDecision), "queue"))
			e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
				return &schedulerHandle{}, r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)})
			}
			belt, err := runtime.NewToolbelt(f.Store, f.Clock.Now, f.Driver.(*schedulerDriver).Router, runtime.ToolbeltOptions{})
			if err != nil {
				t.Fatal(err)
			}
			in := func(fn func(storage.Tx) error) {
				t.Helper()
				if err := f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, fn); err != nil {
					t.Fatal(err)
				}
			}
			work := seedSchedulerWork(t, f, "gap")
			unmade := func(problem string) (news runtime.ResourceNews) {
				t.Helper()
				in(func(tx storage.Tx) (err error) {
					news, _, err = runtime.UnmadeResourceInTx(tx, work, runtime.UnmadeResource{Of: repo, Latest: "v1", Problem: problem})
					return err
				})
				return news
			}
			moved := func() (news runtime.ResourceNews) {
				t.Helper()
				in(func(tx storage.Tx) (err error) {
					news, err = runtime.AcquiredResourceInTx(tx, work, runtime.AcquiredResource{Of: repo, Ref: "work-1", Snapshot: "v2"})
					return err
				})
				return news
			}

			gap := &turnGap{Store: f.Store}
			behind := f
			behind.Store = gap
			s := runtimetest.NewScheduler(t, behind, runtime.SchedulerOptions{Owner: "daemon", LeaseDuration: time.Hour, Timeout: time.Hour, Generation: "fixture-generation",
				Executors: map[string]extension.Executor{"fixture": e}, Toolbelt: belt,
				ToolbeltEndpoints: func(context.Context, domain.ID, string) (string, string, error) { return "", "", nil }})
			a, err := s.Start(ctx, work)
			if err != nil {
				t.Fatal(err)
			}
			if news := unmade("no room"); !news.Asked || news.Problem != "no room" {
				t.Fatalf("the turn was told %+v", news)
			}
			if tc.call != nil {
				token, err := belt.Issue(ctx, extension.Authority{ScopeID: "routing-scope", WorkID: work, ExecutionID: a.Lease.ExecutionID, Lease: a.Lease, ExpiresAt: f.Clock.Now().Add(time.Hour), Operations: []string{tc.call.Operation}})
				if err != nil {
					t.Fatal(err)
				}
				if _, err = belt.Call(ctx, token, *tc.call); err != nil {
					t.Fatal(err)
				}
			}
			var next runtime.ResourceNews
			gap.turn, gap.next = a.Lease.ExecutionID, func() {
				next = unmade("")
				if news := moved(); news.MovedFrom != "v1" {
					t.Errorf("the next turn, now at v2, was told %+v", news)
				}
			}
			if err = s.Complete(ctx, a.Lease, extension.Result{Outcome: *outcome(tc.ends)}); err != nil {
				t.Fatal(err)
			}
			if gap.next != nil {
				t.Fatal("no next turn started")
			}
			in(func(tx storage.Tx) error {
				x, err := tx.Execution(a.Lease.ExecutionID)
				if x.State != tc.state {
					t.Errorf("the turn ended %s, want %s", x.State, tc.state)
				}
				return err
			})
			if next.Asked != tc.again || (next.Problem != "") != tc.again {
				t.Errorf("the next turn was told %+v, want the failed ask told again: %v", next, tc.again)
			}
			if news := moved(); news.MovedFrom != "v1" {
				t.Errorf("the next turn's retry was told %+v, want its move from v1", news)
			}
		})
	}
}
