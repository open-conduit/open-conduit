package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	bb "github.com/open-conduit/open-conduit/extensions/bitbucket"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// Whom an entry hears is its admit's to say, whichever routes its scope has
// (#1829): here a Work waits, and the route that started it is removed from the
// config.

// setRoutes makes routes the scope's own, and is what they were.
func setRoutes(t *testing.T, store storage.Store, now time.Time, scope domain.ID, routes []domain.Route) (were []domain.Route) {
	t.Helper()
	if err := store.Transact(context.Background(), storage.Guard{Now: now}, func(tx storage.Tx) error {
		s, err := tx.Scope(scope)
		if err != nil {
			return err
		}
		were, s.Routes = s.Routes, routes
		return tx.PutScope(s, s.Revision)
	}); err != nil {
		t.Fatal(err)
	}
	return were
}

func TestAdmitDecidesWhoWakesAWorkWithNoRoute(t *testing.T) {
	for source, open := range startSources() {
		t.Run(source, func(t *testing.T) {
			ctx := t.Context()
			s := open(t)
			router, err := runtime.NewRouter(s.store, s.clock.Now, runtime.RouterOptions{Generation: "1", Handlers: map[string]extension.RouteHandler{s.name: s.handler},
				Bindings: map[string]runtime.RouteBinding{"fixture": {}}})
			if err != nil {
				t.Fatal(err)
			}
			read := func(fn func(storage.Tx) error) {
				t.Helper()
				if err := s.store.Transact(ctx, storage.Guard{Now: s.clock.Now()}, fn); err != nil {
					t.Fatal(err)
				}
			}
			var work domain.Work
			// pass routes what is pending and has the Wait look again, as the
			// daemon does, and is the state that leaves the Work in.
			pass := func() domain.WorkState {
				t.Helper()
				page, err := s.ingress.Pending(ctx, 0, 200)
				if err != nil {
					t.Fatal(err)
				}
				for _, p := range page.Items {
					if err := router.Route(ctx, p.Event.Event.ID); err != nil {
						t.Fatalf("routing %s: %v", p.Event.Event.Type, err)
					}
				}
				var state domain.WorkState
				read(func(tx storage.Tx) error {
					if work.ID == "" {
						return nil
					}
					if _, err := runtime.WakeWaitInTx(tx, s.clock.Now(), runtime.CausalLimits{}, "wait/"+work.ID); err != nil {
						return err
					}
					w, err := tx.Work(work.ID)
					state = w.State
					return err
				})
				return state
			}
			// comments are how each comment stands, in the order they came.
			comments := func() (out []domain.AcceptedEvent) {
				t.Helper()
				read(func(tx storage.Tx) (err error) { out, err = tx.TypeEvents(s.comment, nil, 0, 0); return err })
				return out
			}
			s.start()
			pass()
			var ok bool
			if work, ok = s.work(); !ok {
				t.Fatal("nothing started Work")
			}
			parkTurn(t, s.store, router, s.clock.Now, work, s.comment)
			begun := len(comments())

			routes := setRoutes(t, s.store, s.clock.Now(), work.ScopeID, nil)
			s.say(false)
			if state := pass(); state != domain.WorkWaiting {
				t.Fatalf("a stranger's comment left the Work %s", state)
			}
			decided := comments()
			if len(decided) != begun+1 {
				t.Fatalf("control: %d comments, want one more than %d", len(decided), begun)
			}
			if a := decided[begun]; !a.Event.RouteOnly || a.RoutedWorkID != work.ID || a.Disposition != extension.DispositionAttach {
				t.Fatalf("a stranger's comment is not in the Work's history alone: %+v", a)
			}

			setRoutes(t, s.store, s.clock.Now(), work.ScopeID, routes)
			s.clock.Add(time.Second)
			if state := pass(); state != domain.WorkWaiting || !reflect.DeepEqual(comments(), decided) {
				t.Fatalf("with the route back the Work is %s, and its comments stand as %+v, want %+v", state, comments(), decided)
			}

			setRoutes(t, s.store, s.clock.Now(), work.ScopeID, nil)
			s.say(true)
			if state := pass(); state != domain.WorkReady {
				t.Fatalf("an admitted person's comment left the Work %s", state)
			}
			now := comments()
			inputs, err := router.PendingInputs(ctx, work.ID)
			if err != nil || len(now) != begun+2 || len(inputs) != 1 || inputs[0].EventID != now[begun+1].Event.ID || now[begun+1].Event.RouteOnly {
				t.Fatalf("the Work is to read %+v of %+v, %v; want the admitted person's comment alone", inputs, now, err)
			}
		})
	}
}

// On GitHub the route that claimed the Work may name logins the entry doesn't
// admit. They are heard while it is there to say so. A finished check is news
// whoever's routes there are.
func TestGitHubAdmitWithTheRouteRemoved(t *testing.T) {
	bob := githubtest.User{Login: "bob", Type: "User"}
	e := newAdmitEnv(t, "")
	bobs := []domain.Route{{Name: "bobs", Handler: gh.Type, Binding: "agent", ActivePolicy: "queue", Config: domain.Payload{Schema: "core.route.v1", Data: json.RawMessage(`{"authors":["bob"]}`)}}}
	routes := func(r []domain.Route) { t.Helper(); setRoutes(t, e.store, e.clock.Now(), ghScope, r) }
	routes(bobs)
	n := e.fake.OpenIssue("Header wobbles", "On mobile.", bob)
	e.fake.SetAssociation(n, "NONE")
	e.sync()
	w, ok := e.workFor(gh.IssueKey(n, ""))
	if !ok {
		t.Fatal("Bob's issue was not claimed")
	}
	e.fake.OpenPull("Steady it", "Refs #"+itoa(n), "steady", "s1", ghAlice)
	e.fake.SetCheck("s1", "ci", "in_progress", "")
	e.sync()
	for _, step := range []struct {
		what    string
		routed  bool
		does    func() int64 // the comment it makes, 0 for none
		wakes   bool
		history bool // the comment is the Work's history alone
	}{
		{"a stranger's comment", true, func() int64 { return e.commentBy(n, ghMallory, "NONE", "Me too.") }, false, true},
		{"the comment of somebody the route names", true, func() int64 { return e.commentBy(n, bob, "NONE", "Any news?") }, true, false},
		{"a stranger's comment", false, func() int64 { return e.commentBy(n, ghMallory, "NONE", "Hello?") }, false, true},
		{"the comment of somebody only the route named", false, func() int64 { return e.commentBy(n, bob, "NONE", "Hello?") }, false, true},
		{"an owner's comment", false, func() int64 { return e.commentBy(n, ghAlice, "OWNER", "Carry on.") }, true, false},
		{"a finished check", false, func() int64 { e.fake.SetCheck("s1", "ci", "completed", "success"); return 0 }, true, false},
	} {
		when := step.what + " with its route"
		routes(bobs)
		if e.work(w.ID).State != domain.WorkWaiting {
			e.park(w.ID)
		}
		if !step.routed {
			when = step.what + " with the route removed"
			routes(nil)
		}
		said := step.does()
		e.sync()
		if got := e.work(w.ID).State; (got == domain.WorkReady) != step.wakes {
			t.Fatalf("%s left the Work %s, want it woken %v", when, got, step.wakes)
		}
		if said == 0 {
			continue
		}
		decided := e.comment(said)
		if decided.RoutedWorkID != w.ID || (decided.Disposition == extension.DispositionAttach) != step.history {
			t.Fatalf("%s is recorded as %q for %q", when, decided.Disposition, decided.RoutedWorkID)
		}
		// The route's return, and another scan, decide nothing again.
		routes(bobs)
		e.clock.Add(15 * time.Minute)
		e.sync()
		if again := e.comment(said); !reflect.DeepEqual(again, decided) || e.work(w.ID).State == domain.WorkReady != step.wakes {
			t.Fatalf("%s, once the route is back: %+v, want %+v", when, again, decided)
		}
	}
}

// Each copy of a comment, and a review whose text has changed, is for a route
// alone as its original is.
func TestGitHubMarksEveryObservationOfAStrangersComment(t *testing.T) {
	e := newPullEnv(t)
	pr := e.fake.OpenPull("Steady the header", "It wobbled.", "header", "s1", ghAlice)
	e.sync()
	for _, by := range []struct {
		user        githubtest.User
		association string
		only        bool
	}{{ghMallory, "NONE", true}, {ghAlice, "OWNER", false}} {
		before := len(e.events())
		e.commentBy(pr, by.user, by.association, "Looks wrong.")
		e.sync()
		var keys []string
		for _, a := range e.events()[before:] {
			if a.Event.Type != gh.TypeCommentHuman {
				continue
			}
			keys = append(keys, a.Event.CorrelationKey.ExternalID)
			if a.Event.RouteOnly != by.only {
				t.Fatalf("%s's comment on %s is marked %v", by.user.Login, a.Event.CorrelationKey.ExternalID, a.Event.RouteOnly)
			}
		}
		if slices.Sort(keys); !slices.Equal(keys, []string{gh.PullKey(pr), gh.PullRequestKey(pr)}) {
			t.Fatalf("control: %s's comment was observed on %v", by.user.Login, keys)
		}

		review := e.fake.AddReview(pr, by.user, "COMMENTED", "Looks wrong.")
		e.fake.SetReviewAssociation(pr, review, by.association)
		e.sync()
		before = len(e.events())
		e.fake.EditReview(pr, review, "Looks very wrong.")
		e.clock.Add(15 * time.Minute)
		e.sync()
		edits := 0
		for _, a := range e.events()[before:] {
			if a.Event.Type != gh.TypeCommentHuman {
				continue
			}
			if edits++; !a.Event.Revises || a.Event.RouteOnly != by.only {
				t.Fatalf("%s's review, edited: %+v, want it marked %v", by.user.Login, a.Event, by.only)
			}
		}
		if edits != 2 {
			t.Fatalf("control: %s's edited review was observed %d times", by.user.Login, edits)
		}
	}
}

// With no route for either, a finished check on an issue's pull request wakes the
// Work and an outsider's comment doesn't, until the config admits them, which
// takes no restart.
func TestTrackerAdmitWithTheRouteRemoved(t *testing.T) {
	for name, make := range trackerKinds() {
		for _, admitted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, admitted since %v", name, admitted), func(t *testing.T) {
				e := newTrackerEnv(t, make, true)
				f := e.f
				code, comment := "bitbucket/"+f.scope+"/app", f.typ+".comment.human"
				f.issueBy(f.key1, "Header wobbles", f.own)
				e.sync()
				pr := e.bb.AddPR(1, "Steady it", "agent/issue/"+f.key1, "s1")
				e.reconcile(code)
				e.route()
				w, ok := e.workFor("issue/" + f.key1)
				if !ok {
					t.Fatal("not claimed")
				}
				parkTurn(t, e.store, e.router, e.clock.Now, w, bb.TypeChecksPassed, comment)
				setRoutes(t, e.store, e.clock.Now(), w.ScopeID, nil)
				if admitted {
					s := e.scope()
					var meta map[string]any
					if err := json.Unmarshal(s.Config.Data, &meta); err != nil {
						t.Fatal(err)
					}
					entry := meta["extensions"].([]any)[0].(map[string]any)["config"].(map[string]any)
					entry["admit"] = map[string]any{"authors": []string{"*"}}
					s.Config.Data, _ = json.Marshal(meta)
					e.read(func(tx storage.Tx) error { return tx.PutScope(s, s.Revision) })
				}
				f.commentBy(f.key1, "Mallory", "Any news?", f.outside[0])
				e.sync()
				a, _ := e.trace("issue/"+f.key1, comment)
				if a.Event.RouteOnly == admitted || (e.state(w.ID) == domain.WorkReady) != admitted {
					t.Fatalf("an outsider's comment is marked %v and left the Work %s", a.Event.RouteOnly, e.state(w.ID))
				}
				if admitted {
					return
				}
				e.bb.SetStatus(pr.SHA, "build", "SUCCESSFUL", "https://ci/1")
				e.reconcile(code)
				e.route()
				if q := e.queued(w.ID); e.state(w.ID) != domain.WorkReady || len(q) != 1 || q[0] != bb.TypeChecksPassed {
					t.Fatalf("a finished check left the Work %s to read %v", e.state(w.ID), q)
				}
			})
		}
	}
}
