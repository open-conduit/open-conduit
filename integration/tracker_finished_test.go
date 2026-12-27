package integration_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/storage"
)

// left is what an issue must carry: these labels, this status, and these
// comments, by how each begins.
func (e *trEnv) left(when, key, status string, labels []string, comments ...string) {
	e.t.Helper()
	got, st, bodies := e.f.snapshot(key)
	got = slices.Sorted(slices.Values(got))
	if !slices.Equal(got, labels) || st != status {
		e.t.Fatalf("%s: %v in %s, want %v in %s", when, got, st, labels, status)
	}
	if !slices.EqualFunc(bodies, comments, strings.HasPrefix) {
		e.t.Fatalf("%s: comments %q, want %q", when, bodies, comments)
	}
}

// ends has w's agent take a turn that finishes the Work.
func (e *trEnv) ends(w domain.Work) {
	e.t.Helper()
	e.finishAttempt(e.startAttempt(w.ID), domain.WorkCompleted, &domain.TurnDeclaration{Status: "finished"})
}

// A pull request merges and its issue stays open. The agent is told whether
// finishing moves the issue. Where it doesn't, the agent hands back as done and
// goes on hearing the issue. Where it does, it finishes, the issue moves, and
// one still open after that says that nobody is listening.
func TestTrackerIssueLeftOpenByItsMerge(t *testing.T) {
	for name, fake := range trackerKinds() {
		merged := func(t *testing.T, transitions map[string]string) (*trEnv, domain.Work, any) {
			t.Helper()
			e := newTrackerEnvOn(t, moving(fake, transitions), false, githubHost)
			w := e.claimed(e.f.key1)
			x := e.startAttempt(w.ID)
			pr := e.mustPull(w, x, gh.OpPRCreate, map[string]any{"title": "Steady the header", "body": "Pins it.", "head": "agent/issue/" + e.f.key1})
			e.finishAttempt(x, domain.WorkReady, &domain.TurnDeclaration{Status: "building"})
			e.converge()
			e.gh.fake.MergePull(int(pr["number"].(float64)))
			e.syncCode()
			if got := e.queued(w.ID); !slices.Equal(got, []string{gh.TypePullMerged}) {
				t.Fatalf("the merge: %v queued", got)
			}
			return e, w, e.tool(w, x, ".context", nil)["finished_status"]
		}
		t.Run(name+"/stays", func(t *testing.T) {
			e, w, moves := merged(t, map[string]string{"review": "In Review"})
			f := e.f
			if moves != nil {
				t.Fatalf("finishing is said to move the issue to %v", moves)
			}
			e.finishAttempt(e.startAttempt(w.ID), domain.WorkReady, &domain.TurnDeclaration{Status: "done"})
			e.converge()
			e.left("after the merge", f.key1, f.open, []string{"agent-in-progress", "might-be-done"})
			f.comment(f.key1, "Ada", "It still wobbles on Safari.")
			e.sync()
			if got, want := e.queued(w.ID), []string{tracker.TypesOf(f.typ).CommentHuman}; !slices.Equal(got, want) {
				t.Fatalf("a comment after the merge: %v queued, want %v", got, want)
			}
			e.finishAttempt(e.startAttempt(w.ID), domain.WorkReady, &domain.TurnDeclaration{Status: "done"})
			f.move(f.key1, f.done)
			e.sync()
			e.ends(w)
			e.converge()
			e.left("once closed", f.key1, f.done, nil, "It still wobbles")
		})
		t.Run(name+"/finishing closes it", func(t *testing.T) {
			e, w, moves := merged(t, map[string]string{"finished": "Done"})
			f := e.f
			if moves != "Done" {
				t.Fatalf("finishing is said to move the issue to %v", moves)
			}
			e.ends(w)
			// The pass that moves it hasn't seen it closed: the label still
			// keeps any other Open Conduit off, and nothing is said.
			e.converge()
			e.left("moved", f.key1, f.done, atWork)
			for range 2 {
				e.converge()
				e.left("closed", f.key1, f.done, nil)
				e.clock.Add(f.settings.VerifyInterval + time.Second)
			}
		})
		t.Run(name+"/finishing leaves it open", func(t *testing.T) {
			e, w, moves := merged(t, map[string]string{"finished": "In Review"})
			f := e.f
			if moves != "In Review" {
				t.Fatalf("finishing is said to move the issue to %v", moves)
			}
			e.ends(w)
			e.converge()
			e.left("moved", f.key1, "In Review", atWork)
			e.converge()
			e.left("settled", f.key1, "In Review", nil, tracker.FinishedNotice)
			// It is whoever takes it from here's to move.
			f.move(f.key1, f.open)
			e.clock.Add(f.settings.VerifyInterval + time.Second)
			if res := e.converge(); res.Labeled != 0 {
				t.Fatalf("a settled issue was read again: %+v", res)
			}
			e.left("moved by someone", f.key1, f.open, nil, tracker.FinishedNotice)
		})
	}
}

// Work that finishes with nothing to move its issue says so once, across a
// restart, and gives up the claim. Its issue isn't picked up again by itself,
// and claimed by hand it is the new Work's, which says so again when it ends.
func TestTrackerFinishedWorkSaysNobodyIsListening(t *testing.T) {
	eachTracker(t, false, func(t *testing.T, e *trEnv) {
		f := e.f
		f.settings.Transitions = nil
		e.reopen()
		w := e.claimed(f.key1)
		e.converge()
		e.ends(w)
		e.converge()
		e.left("finished", f.key1, f.open, nil, tracker.FinishedNotice)
		e.reopen()
		e.clock.Add(2 * storage.ChangeLag)
		f.comment(f.key1, "Ada", "One more thing")
		e.sync()
		e.converge()
		e.left("commented on", f.key1, f.open, nil, tracker.FinishedNotice, "One more thing")
		if n := e.works(); n != 1 {
			t.Fatalf("%d Works on an issue nobody claimed again", n)
		}

		again := e.claimAgain(f.key1, "issue/"+f.key1+"/claim/2")
		e.converge()
		e.left("claimed again", f.key1, f.open, atWork, tracker.FinishedNotice, "One more thing")
		e.ends(again)
		e.converge()
		e.converge()
		e.left("finished again", f.key1, f.open, nil, tracker.FinishedNotice, "One more thing", tracker.FinishedNotice)
	})
}

// The notice is posted once though its answer is lost, or the daemon stops
// after posting it and before recording that.
func TestTrackerFinishedNoticeIsPostedOnce(t *testing.T) {
	for how, lose := range map[string]func(e *trEnv){
		"answer lost":  func(e *trEnv) { e.f.loseComment() },
		"daemon stops": func(e *trEnv) { e.afterPost = func(string) { _ = e.store.Close() }; e.reopen() },
	} {
		t.Run(how, func(t *testing.T) {
			eachTracker(t, false, func(t *testing.T, e *trEnv) {
				w := e.claimed(e.f.key1)
				e.converge()
				lose(e)
				e.ends(w)
				_, _ = e.projector.Converge(context.Background(), 50)
				if _, _, bodies := e.f.snapshot(e.f.key1); len(bodies) != 1 {
					t.Fatalf("comments before the restart: %q", bodies)
				}
				e.afterPost = nil
				e.reopen()
				e.clock.Add(31 * time.Second)
				if res := e.converge(); res.Recovered != 1 || res.Posted != 0 {
					t.Fatalf("recovery: %+v", res)
				}
				e.left("after the restart", e.f.key1, "In Progress", nil, tracker.FinishedNotice)
			})
		})
	}
}

// The notice has no caller to send it again: refused for lack of access, it
// goes out once access is back.
func TestTrackerFinishedNoticeWaitsForAccess(t *testing.T) {
	eachTracker(t, false, func(t *testing.T, e *trEnv) {
		f := e.f
		f.settings.Transitions = nil
		e.reopen()
		w := e.claimed(f.key1)
		e.converge()
		e.ends(w)
		p, err := tracker.NewProjector(tracker.ProjectorOptions{Store: e.store, Service: refusedComments{e.service}, Settings: f.settings, Now: e.clock.Now})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := p.Converge(context.Background(), 50); err != nil || !slices.Equal(res.Codes, []string{"comment:http_403"}) {
			t.Fatalf("the refusal isn't reported: %+v %v", res, err)
		}
		e.left("refused", f.key1, f.open, nil)
		// Long after the change cursor has passed the Work.
		e.clock.Add(2 * storage.ChangeLag)
		e.claimed(f.key2)
		e.converge()
		e.converge()
		e.left("with access back", f.key1, f.open, nil, tracker.FinishedNotice)
	})
}

// refusedComments refuses every comment for lack of access.
type refusedComments struct{ tracker.Service }

func (refusedComments) PostComment(context.Context, string, string, tracker.Mark) (tracker.Posted, error) {
	return tracker.Posted{}, &tracker.StatusError{Status: 403}
}

// failingMoves fails every move of an issue with err, without making it.
type failingMoves struct {
	tracker.Service
	err error
}

func (s failingMoves) Transition(context.Context, string, string, func(string) error) error {
	return s.err
}

// A move the service turns down leaves the issue open with nobody listening,
// which is said at once, and it is still made when it can be. One that failed
// for a reason that passes is made by a later pass, and nothing is said.
func TestTrackerFinishedIssueThatCannotBeMoved(t *testing.T) {
	for name, make := range trackerKinds() {
		for how, c := range map[string]struct {
			err  error // nil: the entry names a status the workflow doesn't have
			said []string
		}{
			"no such status": {nil, []string{tracker.FinishedNotice}},
			"refused":        {&tracker.StatusError{Status: 400}, []string{tracker.FinishedNotice}},
			"unavailable":    {&tracker.StatusError{Status: 502}, nil},
			"rate limited":   {&tracker.RateLimitError{}, nil},
		} {
			t.Run(name+"/"+how, func(t *testing.T) {
				e := newTrackerEnv(t, moving(make, map[string]string{"finished": "Done"}), false)
				f := e.f
				w := e.claimed(f.key1)
				e.converge()
				e.ends(w)
				settings, service := f.settings, e.service
				if c.err != nil {
					service = failingMoves{service, c.err}
				} else {
					settings.Transitions = map[string]string{"finished": "Nowhere"}
				}
				p, err := tracker.NewProjector(tracker.ProjectorOptions{Store: e.store, Service: service, Settings: settings, Now: e.clock.Now})
				if err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if res, _ := p.Converge(context.Background(), 50); len(res.Codes) != 1 {
						t.Fatalf("the failed move: %+v", res)
					}
					e.left("not moved", f.key1, f.open, atWork, c.said...)
				}
				e.converge()
				e.converge()
				e.left("moved", f.key1, f.done, nil, c.said...)
			})
		}
	}
}

// Work that finished before the version that says so gives up its claim
// without a notice, or an upgrade would write on every such issue. A dry run
// changes nothing, and what finished during one is said afterwards.
func TestTrackerFinishedNoticeIsLeftOut(t *testing.T) {
	eachTracker(t, false, func(t *testing.T, e *trEnv) {
		f := e.f
		f.settings.Transitions = nil
		e.reopen()
		e.ends(e.claimed(f.key1))
		e.clock.Add(time.Minute)
		e.converge()
		e.converge()
		e.left("finished before the upgrade", f.key1, f.open, nil)

		w := e.claimed(f.key2)
		e.converge()
		e.ends(w)
		f.settings.Projection.DryRun = true
		e.reopen()
		e.converge()
		e.left("in a dry run", f.key2, f.open, atWork)
		f.settings.Projection.DryRun = false
		e.reopen()
		e.converge()
		e.left("after it", f.key2, f.open, nil, tracker.FinishedNotice)
	})
}
