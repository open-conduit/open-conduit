package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// failingRoute is an extension's own route, failing as fail does while it is
// set.
type failingRoute struct {
	extension.RouteHandler
	fail func(context.Context) error
}

func (r *failingRoute) Match(ctx context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	if r.fail != nil {
		return extension.RouteDecision{}, r.fail(ctx)
	}
	return r.RouteHandler.Match(ctx, in)
}

// lateSource is Work of one extension's, and what can happen to it at the
// service: something its route refuses, only attaches or accepts, each an Event
// of the type named.
type lateSource struct {
	store   storage.Store
	clock   *ghClock
	ingress *runtime.Ingress
	name    string
	handler extension.RouteHandler
	work    domain.Work
	observe func()
	happens map[string]lateNews
}

type lateNews struct {
	typ    string
	happen func()
}

func lateSources() map[string]func(t *testing.T) lateSource {
	sources := map[string]func(t *testing.T) lateSource{
		"github": func(t *testing.T) lateSource {
			e := newGitHubEnv(t)
			n := e.fake.OpenIssue("Header wobbles", "On mobile.", ghAlice)
			e.reconcile()
			e.route()
			w, ok := e.workFor(gh.IssueKey(n, ""))
			if !ok {
				t.Fatal("the issue was not claimed")
			}
			comment := func(user, association string) func() {
				return func() {
					by := ghAlice
					if user == ghMallory.Login {
						by = ghMallory
					}
					e.fake.SetCommentAssociation(e.fake.AddComment(n, by, "Any news?"), association)
				}
			}
			return lateSource{store: e.store, clock: e.clock, ingress: e.ingress, name: "github", handler: gh.Route{}, work: w, observe: func() { e.reconcile() }, happens: map[string]lateNews{
				"refused":  {gh.TypePullOpen, func() { e.fake.OpenPull("Fix the header", "Closes #"+itoa(n), "alice/header", "h1", ghAlice) }},
				"attached": {gh.TypeCommentHuman, comment(ghMallory.Login, "NONE")},
				"accepted": {gh.TypeCommentHuman, comment(ghAlice.Login, "OWNER")},
			}}
		},
		"slack": func(t *testing.T) lateSource {
			e := newSlackEnv(t, "", sl.IngressOptions{})
			root := e.fake.Post(slChannel, slAlice, "Can you review it?")
			e.sync()
			e.reconcile()
			e.route()
			w, ok := e.workFor(root)
			if !ok {
				t.Fatal("no conversation")
			}
			return lateSource{store: e.store, clock: e.clock, ingress: e.ingress, name: "slack", handler: sl.Route{}, work: w, observe: func() { e.sync(); e.reconcile() }, happens: map[string]lateNews{
				"refused": {sl.TypeMessageBot, func() { e.fake.AppReply(slChannel, root, "UOTHER", "BOTHER", "Build 12 passed.", nil) }},
				"attached": {sl.TypeMessageAgent, func() {
					data, _ := json.Marshal(sl.Agent{Work: string(w.ID), Intent: "i1"})
					e.fake.AppReply(slChannel, root, "", "BAPP", "On it.", &sl.Metadata{EventType: sl.MarkerEventType, EventPayload: data})
				}},
				"accepted": {sl.TypeMessageHuman, func() { e.fake.Reply(slChannel, root, slAlice, "Any news?") }},
			}}
		},
	}
	for name, make := range trackerKinds() {
		sources[name] = func(t *testing.T) lateSource {
			e := newTrackerEnv(t, make, false)
			f := e.f
			f.issueBy(f.key1, "Header wobbles", f.own)
			e.sync()
			w, ok := e.workFor("issue/" + f.key1)
			if !ok {
				t.Fatal("the issue was not claimed")
			}
			types := tracker.TypesOf(f.typ)
			return lateSource{store: e.store, clock: e.clock, ingress: e.ingress, name: f.typ, handler: tracker.Route{Type: f.typ, Authors: tracker.AuthorKinds{Own: f.own, Outside: f.outside}}, work: w,
				observe: func() { e.clock.Add(time.Minute); e.reconcile(e.source) }, happens: map[string]lateNews{
					"refused":  {types.IssueOpen, func() { f.move(f.key1, f.review) }},
					"attached": {types.CommentHuman, func() { f.commentBy(f.key1, "mallory", "Any news?", f.outside[0]) }},
					"accepted": {types.CommentHuman, func() { f.commentBy(f.key1, "ada", "Any news?", f.own) }},
				}}
		}
	}
	return sources
}

// An Event the Wait asks for by type, whose real route fails, is decided by what
// the route says once it can: refused or only attached, it is in the Work's
// history and wakes nothing; accepted, it wakes the Work once (#1686). Each
// answer follows another way a route fails.
func TestAWaitHearsTheRealRoutesLateAnswer(t *testing.T) {
	for source, open := range lateSources() {
		for answer, want := range map[string]struct {
			disposition, code string
			fail              func(context.Context) error
		}{
			"refused": {extension.DispositionUnmatched, runtime.RouteHandlerFailed, func(context.Context) error {
				return protocol.Errorf(protocol.CodeOverloaded, "too many requests in flight")
			}},
			"attached": {extension.DispositionAttach, runtime.RouteHandlerTimeout, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }},
			"accepted": {"wake", runtime.RouteHandlerNotRunning, func(context.Context) error { return runtime.ErrHandlerNotRunning }},
		} {
			t.Run(source+"/"+answer, func(t *testing.T) {
				ctx := t.Context()
				s := open(t)
				news := s.happens[answer]
				route := &failingRoute{RouteHandler: s.handler}
				router, err := runtime.NewRouter(s.store, s.clock.Now, runtime.RouterOptions{Generation: "1", Handlers: map[string]extension.RouteHandler{s.name: route},
					Bindings: map[string]runtime.RouteBinding{"fixture": {}}, RouteTimeout: 20 * time.Millisecond})
				if err != nil {
					t.Fatal(err)
				}
				parkTurn(t, s.store, router, s.clock.Now, s.work, news.typ)
				wait := func() (w domain.Wait) {
					t.Helper()
					if err := s.store.Transact(ctx, storage.Guard{Now: s.clock.Now()}, func(tx storage.Tx) error {
						// As the daemon's own pass over the active Waits does.
						if _, err := runtime.WakeWaitInTx(tx, s.clock.Now(), runtime.CausalLimits{}, "wait/"+s.work.ID); err != nil {
							return err
						}
						w, err = tx.Wait("wait/" + s.work.ID)
						return err
					}); err != nil {
						t.Fatal(err)
					}
					return w
				}
				// heard is what the Work's history has of the news.
				heard := func() (found domain.AcceptedEvent) {
					t.Helper()
					if err := s.store.Transact(ctx, storage.Guard{Now: s.clock.Now()}, func(tx storage.Tx) error {
						events, err := tx.WorkEvents(s.work.ID, 0, 0)
						for _, a := range events {
							if a.Event.Type == news.typ {
								found = a
							}
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
					return found
				}
				routeAll := func(failing bool) {
					t.Helper()
					page, err := s.ingress.Pending(ctx, 0, 200)
					if err != nil {
						t.Fatal(err)
					}
					if len(page.Items) == 0 {
						t.Fatal("nothing to route")
					}
					for _, p := range page.Items {
						err := router.Route(ctx, p.Event.Event.ID)
						var re *runtime.RouteError
						if failing && (!errors.As(err, &re) || re.Code != want.code || re.DeadLettered) || !failing && err != nil {
							t.Fatalf("routing %s: %v", p.Event.Event.Type, err)
						}
					}
				}

				before := heard()
				news.happen()
				s.observe()
				route.fail = want.fail
				routeAll(true)
				if a := heard(); a.Event.ID == before.Event.ID || a.Routed || a.Disposition != storage.DispositionUnanswered {
					t.Fatalf("not recorded as unanswered: %+v", a)
				}
				if w := wait(); w.State != domain.WaitActive {
					t.Fatalf("woken by %s before its route answered", w.WakeEventID)
				}

				route.fail = nil
				s.clock.Add(time.Minute)
				routeAll(false)
				a := heard()
				if !a.Routed || a.Disposition != want.disposition || a.RoutedWorkID != s.work.ID {
					t.Fatalf("decided as %+v", a)
				}
				inputs, err := router.PendingInputs(ctx, s.work.ID)
				if err != nil {
					t.Fatal(err)
				}
				read := slices.ContainsFunc(inputs, func(in runtime.QueuedInput) bool { return in.EventID == a.Event.ID })
				w := wait()
				if answer == "accepted" {
					if w.State != domain.WaitWoken || w.WakeEventID != a.Event.ID || len(inputs) != 1 || !read {
						t.Fatalf("the wait is %s by %q, and the Work is to read %+v", w.State, w.WakeEventID, inputs)
					}
				} else if w.State != domain.WaitActive || read {
					t.Fatalf("the wait is %s by %q, and the Work is to read %+v", w.State, w.WakeEventID, inputs)
				}
			})
		}
	}
}

// A comment whose route is failing is acknowledged only once it has answered,
// and holds up no other comment's acknowledgement or action. One the route then
// refuses is neither acknowledged nor acted on.
func TestAnUnansweredCommentHoldsUpNoOther(t *testing.T) {
	e := newGitHubEnv(t)
	var acts []string
	e.act = func(_ context.Context, r extension.ActRequest) (extension.ActResult, error) {
		acts = append(acts, r.Input)
		return extension.ActResult{}, nil
	}
	first := e.fake.OpenIssue("Header wobbles", "", ghAlice)
	second := e.fake.OpenIssue("Footer wobbles", "", ghAlice)
	e.reconcile()
	e.route()
	route := &commentRoute{fail: map[int64]bool{}, refuse: map[int64]bool{}}
	router, err := runtime.NewRouter(e.store, e.clock.Now, runtime.RouterOptions{Generation: "1", Handlers: map[string]extension.RouteHandler{"github": route}, Bindings: map[string]runtime.RouteBinding{"fixture": {}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{first, second} {
		w, ok := e.workFor(gh.IssueKey(n, ""))
		if !ok {
			t.Fatal("not claimed")
		}
		parkTurn(t, e.store, router, e.clock.Now, w, gh.TypeIssueClosed)
	}
	e.converge()
	routeAll := func() {
		t.Helper()
		page, err := e.ingress.Pending(t.Context(), 0, 200)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range page.Items {
			var re *runtime.RouteError
			if err := router.Route(t.Context(), p.Event.Event.ID); err != nil && !errors.As(err, &re) {
				t.Fatal(err)
			}
		}
	}
	say := func(n int, body string) int64 {
		id := e.fake.AddComment(n, ghAlice, body)
		e.fake.SetCommentAssociation(id, "OWNER")
		return id
	}
	heard, refused, other := say(first, "/answer first"), say(first, "/answer refused"), say(second, "/answer second")
	route.fail[heard], route.fail[refused], route.refuse[refused] = true, true, true
	e.reconcile()
	routeAll()
	for range 2 {
		e.converge()
	}
	if !slices.Equal(acts, []string{"second"}) || e.fake.Reactions(other)["+1"] != 1 || len(e.fake.Reactions(heard))+len(e.fake.Reactions(refused)) != 0 {
		t.Fatalf("while two comments are unanswered: acted on %q, reactions %v %v %v", acts, e.fake.Reactions(heard), e.fake.Reactions(refused), e.fake.Reactions(other))
	}
	clear(route.fail)
	e.clock.Add(time.Minute)
	routeAll()
	for range 2 {
		e.converge()
	}
	if !slices.Equal(acts, []string{"second", "first"}) || e.fake.Reactions(heard)["+1"] != 1 || len(e.fake.Reactions(refused)) != 0 {
		t.Fatalf("once they were answered: acted on %q, reactions %v %v", acts, e.fake.Reactions(heard), e.fake.Reactions(refused))
	}
}

// commentRoute is GitHub's route, which fails on some comments and refuses
// others, by their IDs.
type commentRoute struct {
	gh.Route
	fail, refuse map[int64]bool
}

func (r *commentRoute) Match(ctx context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	var p gh.CommentPayload
	if in.Event.Event.Type == gh.TypeCommentHuman && json.Unmarshal(in.Event.Event.Data.Data, &p) == nil {
		if r.fail[p.ID] {
			return extension.RouteDecision{}, errors.New("extension restarting")
		}
		if r.refuse[p.ID] {
			return extension.Skip("not for this work"), nil
		}
	}
	return r.Route.Match(ctx, in)
}
