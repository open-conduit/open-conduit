package runtime_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

func savedHome(t *testing.T, f conformance.RuntimeFixture, work domain.ID) (h runtime.HomeState, ok bool) {
	t.Helper()
	if err := storage.View(context.Background(), f.Store, f.Clock.Now(), func(tx storage.Tx) (err error) {
		h, ok, err = runtime.HomeStateInTx(tx, work)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return h, ok
}

// homeScheduler runs container attempts that end handing back, saving
// what save gives as the Work's home.
func homeScheduler(t *testing.T, launch bool, save func(context.Context) (*domain.ArtifactRef, error)) (conformance.RuntimeFixture, *runtime.Scheduler) {
	t.Helper()
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	executor.OnRun = func(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		kind := domain.OutcomeFailed
		if launch {
			kind = domain.OutcomeHandoff
			if _, err := r.Context.Container.Launch(ctx, extension.SandboxNeeds{}, extension.SandboxLaunch{Argv: []string{"x"}}); err != nil {
				return nil, err
			}
		}
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: kind, Summary: "over"}}}, nil
	}
	executor.OnRecover = func(_ context.Context, r extension.RunRequest, state domain.Payload) (extension.RunHandle, error) {
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "over"}}}, r.PersistRecovery(state)
	}
	o := schedulerDefaultOptions(f, executor)
	o.Container = func(_ context.Context, _ runtime.AttemptState, resources extension.ResourceBroker, _ map[string]string, pin func(extension.ContainerPin) error) (runtime.ContainerBinding, error) {
		return runtime.ContainerBinding{Broker: pinningContainers{pin}, Resources: resources, Settle: func(r extension.Result) extension.Result { return r },
			SaveHome: func(ctx context.Context, _ func([]byte) []byte) (*domain.ArtifactRef, error) { return save(ctx) }}, nil
	}
	return f, newTestScheduler(t, f, o)
}

// The home a segment saved is recorded before its result, held against
// collection while it is the Work's, and let go once another replaces it
// or the Work is finished.
func TestHomeSavedAtSegmentEndIsHeld(t *testing.T) {
	ctx := context.Background()
	store := newListedArtifacts()
	var ref domain.ArtifactRef
	f, s := homeScheduler(t, true, func(context.Context) (*domain.ArtifactRef, error) { return &ref, nil })
	work := seedSchedulerWork(t, f, "home")
	ref = store.add("home-1", f.Clock.Now())
	stray := store.add("stray", f.Clock.Now())
	a, err := s.Start(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.Await(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	// Before the result is applied, so no stop after it can lose the save.
	if h, ok := savedHome(t, f, work); !ok || h.Ref != ref || h.ExecutionID != a.Lease.ExecutionID {
		t.Fatalf("saved home %+v %v before the result, want %+v", h, ok, ref)
	}
	if err = s.Complete(ctx, a.Lease, result); err != nil {
		t.Fatal(err)
	}
	f.Clock.Advance(48 * time.Hour)
	if _, err = s.CollectArtifacts(ctx, store, f.Clock.Now()); err != nil {
		t.Fatal(err)
	}
	if got := store.taken(); len(got) != 1 || got[0] != stray.ID {
		t.Fatalf("collection deleted %v, want only the content nothing holds", got)
	}
	// The Work's end lets it go, in the same transition.
	if err = s.Cancel(ctx, work); err != nil {
		t.Fatal(err)
	}
	if _, ok := savedHome(t, f, work); ok {
		t.Fatal("a finished Work's home is still held")
	}
	if _, err = s.CollectArtifacts(ctx, store, f.Clock.Now()); err != nil {
		t.Fatal(err)
	}
	if got := store.taken(); len(got) != 1 || got[0] != "home-1" {
		t.Fatalf("collection deleted %v, want the finished Work's home", got)
	}
}

// A segment whose home couldn't be saved leaves the Work without a save: an
// older one would resume the session as if the turn hadn't happened. The
// turn's own result stands.
func TestHomeThatCantBeSavedDropsTheEarlierSave(t *testing.T) {
	ref := &domain.ArtifactRef{ID: "home-1", Size: 1, MediaType: "x"}
	var fail error
	f, s := homeScheduler(t, true, func(context.Context) (*domain.ArtifactRef, error) {
		if fail != nil {
			return nil, fail
		}
		return ref, nil
	})
	work := seedSchedulerWork(t, f, "unsaved")
	a, err := s.Start(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.Handle.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h, ok := savedHome(t, f, work); !ok || h.Ref != *ref {
		t.Fatalf("saved home %+v %v, want %+v", h, ok, ref)
	}
	// Its host goes before the result is recorded; the recovery can't save.
	fail = errors.New("the store is down")
	f.Clock.Advance(time.Hour)
	if a, err = s.Recover(context.Background(), a.Lease.ExecutionID); err != nil {
		t.Fatal(err)
	}
	if err = s.Observe(context.Background(), a); err != nil {
		t.Fatalf("a failed save failed the turn: %v", err)
	}
	if h, ok := savedHome(t, f, work); ok {
		t.Fatalf("the earlier save %+v outlived a turn it lacks", h)
	}
}

// An attempt superseded while it saved doesn't replace what is there, and
// one that never got a container saves nothing.
func TestHomeSaveIsFenced(t *testing.T) {
	ctx := context.Background()
	ref := &domain.ArtifactRef{ID: "late", Size: 1, MediaType: "x"}
	f, s := homeScheduler(t, true, func(context.Context) (*domain.ArtifactRef, error) { return ref, nil })
	work := seedSchedulerWork(t, f, "fenced")
	a, err := s.Start(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	f.Clock.Advance(time.Hour)
	if _, err = s.ClaimRecovery(ctx, a.Lease.ExecutionID); err != nil {
		t.Fatal(err)
	}
	if _, err = a.Handle.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if h, ok := savedHome(t, f, work); ok {
		t.Fatalf("a superseded attempt saved %+v", h)
	}

	saved := false
	f, s = homeScheduler(t, false, func(context.Context) (*domain.ArtifactRef, error) { saved = true; return ref, nil })
	if a, err = s.Start(ctx, seedSchedulerWork(t, f, "refused")); err != nil {
		t.Fatal(err)
	}
	if _, err = a.Handle.Wait(ctx); err != nil || saved {
		t.Fatalf("saved %v %v with no container launched", saved, err)
	}
}

// A resource is made again when the provider makes the one the Work last
// had, and every turn is told until one ends normally.
func TestRemadeResourceIsToldUntilATurnEnds(t *testing.T) {
	ctx := context.Background()
	f, s := homeScheduler(t, true, func(context.Context) (*domain.ArtifactRef, error) { return nil, nil })
	work := seedSchedulerWork(t, f, "remade")
	acquire := func(ref string, created, want bool) {
		t.Helper()
		var got bool
		if err := f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) (err error) {
			news, err := runtime.AcquiredResourceInTx(tx, work, runtime.AcquiredResource{Ref: ref, Created: created})
			got = news.Remade
			return err
		}); err != nil || got != want {
			t.Fatalf("acquire %s created=%v: remade %v %v, want %v", ref, created, got, err, want)
		}
	}
	acquire("work-1", true, false)  // the first
	acquire("work-1", false, false) // reused
	acquire("work-1", true, true)   // lost and made again
	acquire("work-1", false, true)  // that turn never ran: still to be told
	a, err := s.Start(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "over"}}); err != nil {
		t.Fatal(err)
	}
	acquire("work-1", false, false) // told
	acquire("fresh-2", true, false) // another resource, not one lost
}

// The version a Work is at is kept across its turns, whichever resource
// holds it, and a turn that starts at another is told the one the last turn
// started with until a turn ends normally. A provider that can't name the
// version now leaves the Work where it was, and versions of different
// things are never compared.
func TestMovedSnapshotIsToldUntilATurnEnds(t *testing.T) {
	ctx := context.Background()
	f, s := homeScheduler(t, true, func(context.Context) (*domain.ArtifactRef, error) { return nil, nil })
	work := seedSchedulerWork(t, f, "moved")
	repo := func(name string) extension.BindingResource {
		return extension.BindingResource{Provider: "git", Config: []byte(`{"checkout": "` + name + `", "mode": "fresh"}`)}
	}
	acquire := func(of extension.BindingResource, ref, snapshot, want string) {
		t.Helper()
		var news runtime.ResourceNews
		if err := f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) (err error) {
			news, err = runtime.AcquiredResourceInTx(tx, work, runtime.AcquiredResource{Of: of, Ref: ref, Snapshot: snapshot})
			return err
		}); err != nil || news.MovedFrom != want {
			t.Fatalf("acquire %s at %q: moved from %q %v, want %q", ref, snapshot, news.MovedFrom, err, want)
		}
	}
	turn := func() {
		t.Helper()
		a, err := s.Start(ctx, work)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "over"}}); err != nil {
			t.Fatal(err)
		}
	}
	a := repo("a")
	acquire(a, "fresh-1", "v1", "")   // the first
	acquire(a, "fresh-1", "v1", "")   // the same
	acquire(a, "fresh-2", "v2", "v1") // another execution's, made at a newer version
	acquire(a, "fresh-2", "", "")     // the provider can't say now
	acquire(a, "fresh-2", "v3", "v1") // that turn never ran: still from where the last one started
	acquire(a, "fresh-2", "v1", "")   // back where it was
	acquire(a, "fresh-2", "v3", "v1")
	turn()
	acquire(a, "fresh-3", "v3", "") // told
	// The same config, written as a stored token has it.
	acquire(extension.BindingResource{Provider: "git", Config: []byte(`{"mode":"fresh","checkout":"a"}`)}, "fresh-3", "v4", "v3")
	acquire(repo("b"), "fresh-4", "w1", "") // another repository
	acquire(repo("b"), "fresh-4", "w2", "w1")
}

// A refresh moves the Work to the version its resource holds, and tells the
// run that asked where it was. A turn that then ends normally leaves nothing
// to tell the next one; one that doesn't has its move told again. The Work
// keeps the resource it had, and one with none made moves all the same.
func TestRefreshMovesTheWork(t *testing.T) {
	ctx := context.Background()
	f, s := homeScheduler(t, true, func(context.Context) (*domain.ArtifactRef, error) { return nil, nil })
	work := seedSchedulerWork(t, f, "refreshed")
	repo := extension.BindingResource{Provider: "git", Config: []byte(`{"checkout":"a"}`)}
	in := func(fn func(storage.Tx) error) {
		t.Helper()
		if err := f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, fn); err != nil {
			t.Fatal(err)
		}
	}
	refresh := func(of extension.BindingResource, to, was string) {
		t.Helper()
		in(func(tx storage.Tx) error {
			from, err := runtime.RefreshedResourceInTx(tx, work, of, to, "")
			if from != was {
				t.Errorf("refresh to %q moved from %q, want %q", to, from, was)
			}
			return err
		})
	}
	at := func(of extension.BindingResource, ref, snapshot string) {
		t.Helper()
		in(func(tx storage.Tx) error {
			r, err := runtime.WorkResourceInTx(tx, work, of)
			if r.Ref != ref || r.Snapshot != snapshot {
				t.Errorf("the Work has %q at %q, want %q at %q", r.Ref, r.Snapshot, ref, snapshot)
			}
			return err
		})
	}
	acquire := func(ref, snapshot, moved string) {
		t.Helper()
		in(func(tx storage.Tx) error {
			news, err := runtime.AcquiredResourceInTx(tx, work, runtime.AcquiredResource{Of: repo, Ref: ref, Snapshot: snapshot})
			if news.MovedFrom != moved {
				t.Errorf("a turn at %q is told it moved from %q, want %q", snapshot, news.MovedFrom, moved)
			}
			return err
		})
	}
	turn := func() {
		t.Helper()
		a, err := s.Start(ctx, work)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "over"}}); err != nil {
			t.Fatal(err)
		}
	}
	refresh(repo, "v1", "") // none made
	at(repo, "", "v1")
	acquire("work-1", "v1", "")
	refresh(repo, "v1", "") // nothing new
	refresh(repo, "v2", "v1")
	at(repo, "work-1", "v2")
	acquire("work-1", "v2", "v1") // the turn that was told never ended normally
	refresh(repo, "v3", "v2")
	turn()
	acquire("work-1", "v3", "") // told by the refresh
	other := extension.BindingResource{Provider: "git", Config: []byte(`{"checkout":"b"}`)}
	refresh(other, "w1", "") // versions of different things aren't compared
	at(other, "", "w1")
	at(repo, "", "")
}

// A Work is told of the newest version upstream once: it stays news until a
// turn has ended normally, whether an acquisition or a refresh named it, and
// one after it is news again. What the provider doesn't name is still known
// while the Work is at the version it was named beside.
func TestLatestIsToldOnce(t *testing.T) {
	ctx := context.Background()
	f, s := homeScheduler(t, true, func(context.Context) (*domain.ArtifactRef, error) { return nil, nil })
	var work domain.ID
	repo := func(name string) extension.BindingResource {
		return extension.BindingResource{Provider: "git", Config: []byte(`{"checkout":"` + name + `"}`)}
	}
	in := func(fn func(storage.Tx) error) {
		t.Helper()
		if err := f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, fn); err != nil {
			t.Fatal(err)
		}
	}
	acquire := func(of, snapshot, latest, want string, told bool) {
		t.Helper()
		in(func(tx storage.Tx) error {
			news, err := runtime.AcquiredResourceInTx(tx, work, runtime.AcquiredResource{Of: repo(of), Ref: "work-1", Snapshot: snapshot, Latest: latest})
			if news.Latest != want || news.LatestTold != told {
				t.Errorf("at %q with %q named: the latest is %q, told %v, want %q, %v", snapshot, latest, news.Latest, news.LatestTold, want, told)
			}
			return err
		})
	}
	refresh := func(snapshot, latest string) {
		t.Helper()
		in(func(tx storage.Tx) error {
			_, err := runtime.RefreshedResourceInTx(tx, work, repo("a"), snapshot, latest)
			return err
		})
	}
	turn := func() {
		t.Helper()
		a, err := s.Start(ctx, work)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "over"}}); err != nil {
			t.Fatal(err)
		}
	}
	work = seedSchedulerWork(t, f, "behind")
	acquire("a", "v1", "v1", "v1", false)
	acquire("a", "v1", "v2", "v2", false)
	acquire("a", "v1", "v2", "v2", false) // that turn never ran
	acquire("a", "v1", "", "v2", false)   // the remote is away, and v2 is still newer
	acquire("a", "", "v2", "", false)     // nothing to say it is newer than
	turn()
	acquire("a", "v1", "v2", "v2", true)
	acquire("a", "v1", "", "v2", true)
	acquire("a", "v1", "v3", "v3", false) // newer again
	refresh("v1", "v4")
	acquire("a", "v1", "", "v4", false) // the turn that asked never ended normally
	acquire("a", "v4", "", "", false)   // moved, and what is newest now isn't known
	acquire("a", "v4", "v5", "v5", false)
	acquire("b", "v4", "", "", false) // another repository
	acquire("b", "v4", "v5", "v5", false)

	work = seedSchedulerWork(t, f, "asked")
	acquire("a", "v1", "v1", "v1", false)
	refresh("v1", "v2")
	turn()
	acquire("a", "v1", "v2", "v2", true) // told by the refresh
}

// The home holds every turn's session, so a save is scrubbed of what any of
// the Work's executions was served, not only the one that ended.
func TestHomeSaveIsScrubbedOfEveryTurnsSecrets(t *testing.T) {
	ctx := context.Background()
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	executor.OnRun = func(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if _, err := r.Context.Container.Launch(ctx, extension.SandboxNeeds{}, extension.SandboxLaunch{Argv: []string{"x"}}); err != nil {
			return nil, err
		}
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Summary: "over"}}}, nil
	}
	var served runtime.ServedSecrets
	var saved string
	o := schedulerDefaultOptions(f, executor)
	o.Served = &served
	o.Container = func(_ context.Context, _ runtime.AttemptState, resources extension.ResourceBroker, _ map[string]string, pin func(extension.ContainerPin) error) (runtime.ContainerBinding, error) {
		return runtime.ContainerBinding{Broker: pinningContainers{pin}, Resources: resources, Settle: func(r extension.Result) extension.Result { return r },
			SaveHome: func(_ context.Context, scrub func([]byte) []byte) (*domain.ArtifactRef, error) {
				saved = string(scrub([]byte("first-turn-token this-turn-token another-works-token")))
				return nil, nil
			}}, nil
	}
	s := newTestScheduler(t, f, o)
	work := seedSchedulerWork(t, f, "scrubbed")
	served.Add(work, "an-earlier-execution", []string{"first-turn-token"})
	served.Add("work/other", "another-execution", []string{"another-works-token"})
	// The earlier execution is over, and its own values are forgotten.
	if err := served.Reconcile(func([]domain.ID) (map[domain.ID]bool, error) { return nil, nil },
		func(ids []domain.ID) (map[domain.ID]bool, error) {
			open, err := s.OpenWorks(ctx, ids)
			if err == nil && (!open[work] || open["work/other"]) {
				t.Errorf("open Works %v", open)
			}
			return open, err
		}); err != nil {
		t.Fatal(err)
	}
	a, err := s.Start(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	served.Add(work, a.Lease.ExecutionID, []string{"this-turn-token"})
	if _, err = a.Handle.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if want := runtime.Redacted + " " + runtime.Redacted + " another-works-token"; saved != want {
		t.Fatalf("saved %q, want %q", saved, want)
	}
}

// An attempt whose Work was cancelled under it neither saves its home nor
// has its resource remembered: the Work's end has dropped both already.
func TestEndedWorkKeepsNoHomeOrResource(t *testing.T) {
	ctx := context.Background()
	saves := 0
	f, s := homeScheduler(t, true, func(context.Context) (*domain.ArtifactRef, error) {
		saves++
		return &domain.ArtifactRef{ID: "late", Size: 1, MediaType: "x"}, nil
	})
	work := seedSchedulerWork(t, f, "cancelled")
	acquire := func() (remade bool) {
		t.Helper()
		if err := f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) (err error) {
			news, err := runtime.AcquiredResourceInTx(tx, work, runtime.AcquiredResource{Ref: "work-1", Created: true, Snapshot: "v1"})
			remade = news.Remade
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return remade
	}
	acquire()
	a, err := s.Start(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Cancel(ctx, work); err != nil {
		t.Fatal(err)
	}
	_, _ = a.Handle.Wait(ctx)
	if h, ok := savedHome(t, f, work); ok || saves != 0 {
		t.Fatalf("an ended Work saved %+v (%d saves)", h, saves)
	}
	if acquire() {
		t.Fatal("an ended Work's resource is still remembered")
	}
	if err := f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
		_, err := runtime.RefreshedResourceInTx(tx, work, extension.BindingResource{Provider: "git"}, "v2", "v3")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err = storage.View(ctx, f.Store, f.Clock.Now(), func(tx storage.Tx) error {
		rows, err := tx.List("core.resource", "")
		if len(rows) != 0 {
			t.Errorf("%d resource records outlived the Work", len(rows))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
