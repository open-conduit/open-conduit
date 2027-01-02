package integration_test

import (
	"context"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/storage"
)

// eachTold runs a case for Linear and for Jira, by scan and by webhook, on an
// entry that moves issues by transitions through s.
func eachTold(t *testing.T, transitions map[string]string, run func(t *testing.T, e *trEnv, s *movesService, tell func(comments ...string))) {
	for name, make := range trackerKinds() {
		for how, tell := range told {
			t.Run(name+"/"+how, func(t *testing.T) {
				s := &movesService{}
				e := newTrackerEnv(t, movedBy(make, transitions, s), false)
				run(t, e, s, func(comments ...string) { t.Helper(); tell(e, e.f.key1, comments...) })
			})
		}
	}
}

// The close that an agent's own state made is in its Work's history and isn't
// its input, whenever the news of it comes. Moved on to another closed status
// by someone, the issue is closed by them.
func TestTrackerOwnCloseIsHistory(t *testing.T) {
	eachTold(t, backOut, func(t *testing.T, e *trEnv, s *movesService, tell func(...string)) {
		key := e.f.key1
		w := e.claimed(key)
		e.clock.Add(time.Minute)
		s.made = func() { e.push(key) } // before the move is answered
		e.turn(w, key, domain.WorkReady, "review", "In Progress", "Done")
		tell()
		e.news("closed by review", w)
		if got := e.closes("issue/" + key); len(got) != 1 || got[0].ClosedFor == nil || *got[0].ClosedFor != (tracker.ClosedFor{Work: w.ID, State: "review"}) {
			t.Fatalf("the history has the closes %+v, want the one for the Work's review", got)
		}
		e.read(func(tx storage.Tx) error {
			events, err := tx.WorkEvents(w.ID, 0, 0)
			if err != nil {
				return err
			}
			if last := events[len(events)-1]; last.Event.Type != e.f.typ+".issue.closed" || last.Disposition != "attach" {
				t.Fatalf("the Work's history ends with %s (%s)", last.Event.Type, last.Disposition)
			}
			return nil
		})

		e.clock.Add(time.Minute)
		e.f.move(key, canceled)
		tell()
		e.news("canceled by Ada", w, ".issue.closed")
	})
}

// In the state done, a close is all an agent still waits for. It is told of one
// its own state made, so that it can finish, whether done closed the issue or
// review had already.
func TestTrackerOwnCloseEndsWorkThatIsDone(t *testing.T) {
	for how, transitions := range map[string]map[string]string{
		"closed by done":             {"claimed": "In Progress", "done": "Done"},
		"closed by review":           {"claimed": "In Progress", "review": "Done"},
		"closed by review, then too": {"claimed": "In Progress", "review": "Done", "done": "Done"},
	} {
		t.Run(how, func(t *testing.T) {
			eachTold(t, transitions, func(t *testing.T, e *trEnv, _ *movesService, tell func(...string)) {
				key, during := e.f.key1, "In Progress"
				w := e.claimed(key)
				e.clock.Add(time.Minute)
				if transitions["review"] != "" {
					e.turn(w, key, domain.WorkReady, "review", during, "Done")
					during = "Done"
					tell(e.f.comment(key, "Ada", "looks good"))
					e.news("closed by review", w, ".comment.human")
				}
				e.turn(w, key, domain.WorkReady, "done", during, "Done")
				tell()
				e.news("done", w, ".issue.closed")
				e.turn(w, key, domain.WorkReady, "done", "Done", "Done")
				tell()
				e.news("told once", w)
			})
		})
	}
}

// A move the service turned down closed nothing, so someone who then closes the
// issue has closed it, in the same status too.
func TestTrackerSomeoneClosesWhatItCouldNot(t *testing.T) {
	eachTold(t, backOut, func(t *testing.T, e *trEnv, s *movesService, tell func(...string)) {
		key := e.f.key1
		w := e.claimed(key)
		e.converge()
		e.finishAttempt(e.startAttempt(w.ID), domain.WorkReady, &domain.TurnDeclaration{Status: "review"})
		s.refuse = true
		for range 2 {
			e.clock.Add(time.Minute)
			if res, err := e.projector.Converge(context.Background(), 50); err != nil || len(res.Codes) != 1 {
				t.Fatalf("the refused move: %+v %v", res, err)
			}
		}
		e.clock.Add(time.Second)
		e.f.move(key, "Done")
		tell()
		e.news("closed by Ada", w, ".issue.closed")
	})
}

// An issue that the projector closed is still closed by it while a move that
// would reopen it is under way, or is turned down.
func TestTrackerOwnCloseWhileItsReopeningIsNotMade(t *testing.T) {
	for how, refuse := range map[string]bool{"under way": false, "refused": true} {
		t.Run(how, func(t *testing.T) {
			eachTold(t, backOut, func(t *testing.T, e *trEnv, s *movesService, tell func(...string)) {
				key := e.f.key1
				w := e.claimed(key)
				e.clock.Add(time.Minute)
				e.turn(w, key, domain.WorkReady, "review", "In Progress", "Done")
				tell(e.f.comment(key, "Ada", "one more thing"))
				e.finishAttempt(e.startAttempt(w.ID), domain.WorkReady, &domain.TurnDeclaration{Status: "building"})
				s.refuse = refuse
				s.sent = func() { tell(e.f.comment(key, "Ada", "and another")) }
				want := []string{".comment.human"}
				if refuse {
					for range 2 {
						e.clock.Add(time.Minute)
						if res, err := e.projector.Converge(context.Background(), 50); err != nil || len(res.Codes) != 1 {
							t.Fatalf("the refused move: %+v %v", res, err)
						}
						tell(e.f.comment(key, "Ada", "hello?"))
					}
					want = append(want, want[0])
					e.in("refused", key, "Done")
				} else {
					e.converge()
					e.in("moved back out", key, "In Progress")
				}
				e.news("its reopening "+how, w, want...)
			})
		})
	}
}

// The close that the projector made for one Work is no news to the next one,
// which an operator started on the closed issue. Once someone has reopened the
// issue, closing it again is news to the Work that starts then, before the
// projector has looked at the issue since.
func TestTrackerCloseMadeForEarlierWork(t *testing.T) {
	eachTold(t, map[string]string{"claimed": "In Progress", "review": "Done"}, func(t *testing.T, e *trEnv, _ *movesService, tell func(...string)) {
		key := e.f.key1
		w := e.claimed(key)
		e.clock.Add(time.Minute)
		e.turn(w, key, domain.WorkReady, "review", "In Progress", "Done")
		tell()
		e.cancelWork(w.ID)
		e.converge()
		again := e.claimAgain(key, "issue/"+key+"/claim/2")
		e.turn(again, key, domain.WorkReady, "review", "Done", "Done")
		tell()
		e.news("claimed by hand", again)

		e.clock.Add(time.Minute)
		e.f.move(key, e.f.open)
		reopened := e.clock.Now()
		tell()
		third, ok := e.workFor(tracker.IssueKey(key, tracker.GenerationAt([]time.Time{reopened}, reopened)))
		if !ok {
			t.Fatal("the reopened issue has no Work")
		}
		e.handBack(third, domain.WorkReady)
		e.clock.Add(time.Minute)
		e.f.move(key, "Done")
		tell()
		e.news("closed by Ada", third, ".issue.closed")
	})
}
