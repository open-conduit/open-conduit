package integration_test

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// startSource is a service where something is about to start Work, and people
// comment on it.
type startSource struct {
	store   storage.Store
	clock   *ghClock
	ingress *runtime.Ingress
	name    string
	handler extension.RouteHandler
	comment string // the type of a person's comment
	// start opens the issue or the thread, and say comments on it, as somebody
	// the entry admits or not. Both are observed, and neither is routed.
	start func()
	say   func(admitted bool)
	work  func() (domain.Work, bool)
}

func startSources() map[string]func(t *testing.T) startSource {
	sources := map[string]func(t *testing.T) startSource{
		"github": func(t *testing.T) startSource {
			e := newGitHubEnv(t)
			var n int
			return startSource{store: e.store, clock: e.clock, ingress: e.ingress, name: "github", handler: gh.Route{}, comment: gh.TypeCommentHuman,
				start: func() { n = e.fake.OpenIssue("Header wobbles", "On mobile.", ghAlice); e.reconcile() },
				say: func(admitted bool) {
					by, association := ghMallory, "NONE"
					if admitted {
						by, association = ghAlice, "OWNER"
					}
					e.fake.SetCommentAssociation(e.fake.AddComment(n, by, "Any news?"), association)
					e.reconcile()
				},
				work: func() (domain.Work, bool) { return e.workFor(gh.IssueKey(n, "")) }}
		},
		"slack": func(t *testing.T) startSource {
			e := newSlackEnv(t, "", sl.IngressOptions{})
			deliver := func(ts string) {
				t.Helper()
				e.sync()
				if code := e.deliver(e.fake.MessageEvent(slChannel, ts)); code != http.StatusOK {
					t.Fatalf("delivery: %d", code)
				}
			}
			var root string
			return startSource{store: e.store, clock: e.clock, ingress: e.ingress, name: "slack", handler: sl.Route{}, comment: sl.TypeMessageHuman,
				start: func() { root = e.fake.Post(slChannel, slAlice, "Can you review it?"); deliver(root) },
				say: func(admitted bool) {
					user, team := "UCAROL", "T0OTHER"
					if admitted {
						user, team = slAlice, slTeam
					}
					ts := e.fake.Reply(slChannel, root, user, "Any news?")
					e.fake.From(slChannel, ts, team, team)
					deliver(ts)
				},
				work: func() (domain.Work, bool) { return e.workFor(root) }}
		},
	}
	for name, make := range trackerKinds() {
		sources[name] = func(t *testing.T) startSource {
			e := newTrackerEnv(t, make, false)
			f := e.f
			observe := func() { e.clock.Add(time.Second); e.reconcile(e.source) } // before a failed route is asked again
			return startSource{store: e.store, clock: e.clock, ingress: e.ingress, name: f.typ, handler: tracker.Route{Type: f.typ, Authors: tracker.AuthorKinds{Own: f.own, Outside: f.outside}},
				comment: tracker.TypesOf(f.typ).CommentHuman,
				start:   func() { f.issueBy(f.key1, "Header wobbles", f.own); observe() },
				say: func(admitted bool) {
					by, kind := "mallory", f.outside[0]
					if admitted {
						by, kind = "ada", f.own
					}
					f.commentBy(f.key1, by, "Any news?", kind)
					observe()
				},
				work: func() (domain.Work, bool) { return e.workFor("issue/" + f.key1) }}
		}
	}
	return sources
}

// failsOnce is an extension's own route, which fails the first time it is asked.
type failsOnce struct {
	extension.RouteHandler
	failed *bool
}

func (r failsOnce) Match(ctx context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	if !*r.failed {
		*r.failed = true
		return extension.RouteDecision{}, errors.New("extension restarting")
	}
	return r.RouteHandler.Match(ctx, in)
}

// commentFate is what became of a comment.
type commentFate struct {
	Disposition string
	// History says the comment is in the Work's history.
	History bool
	// First is what the first turn read, and Second what the next did, which a
	// Wait for a comment had to be woken for.
	First, Second []string
}

// A comment that arrives while the route of the Event that starts its Work is
// failing comes to what it would have had the route answered at once (#1777):
// one by somebody the entry doesn't admit is history only and ends no Wait, and
// one it does is read with what started the Work. The real routes decide both.
func TestACommentBeforeItsWorkIsDecidedByTheRoute(t *testing.T) {
	for source, open := range startSources() {
		for by, want := range map[string]commentFate{
			"admitted": {Disposition: "queue", History: true, First: []string{"start", "comment"}},
			"stranger": {Disposition: extension.DispositionAttach, History: true, First: []string{"start"}},
		} {
			for _, failing := range []bool{false, true} {
				name := source + "/" + by + "/the route answers at once"
				if failing {
					name = source + "/" + by + "/the route fails first"
				}
				t.Run(name, func(t *testing.T) {
					if got := fateOfComment(t, open(t), by == "admitted", failing); !reflect.DeepEqual(got, want) {
						t.Fatalf("the comment came to %+v, want %+v", got, want)
					}
				})
			}
		}
	}
}

func fateOfComment(t *testing.T, s startSource, admitted, failing bool) (fate commentFate) {
	t.Helper()
	ctx := t.Context()
	failed := !failing
	router, err := runtime.NewRouter(s.store, s.clock.Now, runtime.RouterOptions{Generation: "1", Handlers: map[string]extension.RouteHandler{s.name: failsOnce{s.handler, &failed}},
		Bindings: map[string]runtime.RouteBinding{"fixture": {}}})
	if err != nil {
		t.Fatal(err)
	}
	// pass routes what is pending in order, as the daemon's does, and is how many
	// it couldn't.
	pass := func() (held int) {
		t.Helper()
		page, err := s.ingress.Pending(ctx, 0, 200)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range page.Items {
			err := router.Route(ctx, p.Event.Event.ID)
			var re *runtime.RouteError
			if errors.As(err, &re) && re.Retryable && !re.DeadLettered {
				held++
			} else if err != nil {
				t.Fatalf("routing %s: %v", p.Event.Event.Type, err)
			}
		}
		return held
	}
	read := func(fn func(storage.Tx) error) {
		t.Helper()
		if err := s.store.Transact(ctx, storage.Guard{Now: s.clock.Now()}, fn); err != nil {
			t.Fatal(err)
		}
	}

	s.start()
	var began uint64 // the last Event from before the comment
	read(func(tx storage.Tx) (err error) { began, err = tx.LatestSequence(); return err })
	pass()
	if _, started := s.work(); started == failing {
		t.Fatalf("control: the route failed %v and Work started %v", failing, started)
	}
	s.say(admitted)
	pass()
	s.clock.Add(time.Minute)
	if held := pass(); held != 0 {
		t.Fatalf("%d events are still held once the route answers", held)
	}
	work, ok := s.work()
	if !ok {
		t.Fatal("nothing started Work")
	}

	executor := &schedulerExecutor{Caps: domain.Capabilities{Resume: true}}
	run := func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		return &schedulerHandle{}, r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)})
	}
	executor.OnRun = run
	executor.OnResume = func(ctx context.Context, r extension.RunRequest, _ domain.Payload) (extension.RunHandle, error) {
		return run(ctx, r)
	}
	scheduler, err := runtime.NewScheduler(s.store, s.clock.Now, router, runtime.SchedulerOptions{Owner: "test", LeaseDuration: time.Hour, Generation: "1",
		Executors: map[string]extension.Executor{"fixture": executor}})
	if err != nil {
		t.Fatal(err)
	}
	// turn is what the Work's next turn reads, and the last of it in the log.
	turn := func() (inputs []string, seen uint64, lease domain.LeaseRef) {
		t.Helper()
		attempt, err := scheduler.Start(ctx, work.ID)
		if err != nil {
			t.Fatal(err)
		}
		read(func(tx storage.Tx) error {
			for _, e := range attempt.Request.Inputs {
				a, err := tx.Event(e.ID)
				if err != nil {
					return err
				}
				kind := "start"
				if a.Sequence > began {
					kind = "comment"
				}
				inputs, seen = append(inputs, kind), max(seen, a.Sequence)
			}
			return nil
		})
		return inputs, seen, attempt.Lease
	}
	first, seen, lease := turn()
	fate.First = first
	// The Wait hears everything the turn didn't read, as an agent's does.
	wait := domain.Wait{ID: "wait/" + work.ID, AfterSequence: seen, Match: domain.EventMatch{Keys: work.CorrelationKeys, Types: []string{s.comment}}}
	if err := scheduler.Wait(ctx, lease, wait, true); err != nil {
		t.Fatal(err)
	}
	pass()
	read(func(tx storage.Tx) error {
		if _, err := runtime.WakeWaitInTx(tx, s.clock.Now(), runtime.CausalLimits{}, wait.ID); err != nil {
			return err
		}
		w, err := tx.Wait(wait.ID)
		if err != nil {
			return err
		}
		if wait = w; w.State != domain.WaitActive {
			fate.Second = []string{"woken"}
		}
		events, err := tx.TypeEvents(s.comment, nil, began, 0)
		for _, a := range events {
			fate.Disposition, fate.History = a.Disposition, a.RoutedWorkID == work.ID
		}
		return err
	})
	if fate.Second != nil {
		fate.Second, _, _ = turn()
	}
	return fate
}
