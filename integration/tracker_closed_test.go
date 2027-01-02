package integration_test

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extensions/tracker"
)

// canceled is a status both fakes have that closes an issue, besides Done.
const canceled = "Canceled"

// moving is a tracker whose entry moves issues by transitions.
func moving(make func(*testing.T, *ghClock) *trackerFake, transitions map[string]string) func(*testing.T, *ghClock) *trackerFake {
	return func(t *testing.T, clock *ghClock) *trackerFake {
		f := make(t, clock)
		f.settings.Transitions = maps.Clone(transitions)
		return f
	}
}

// claimed opens an issue and returns the Work it is given.
func (e *trEnv) claimed(key string) domain.Work {
	e.t.Helper()
	e.f.addIssue(key, "Header wobbles", e.f.open)
	e.sync()
	w, ok := e.workFor("issue/" + key)
	if !ok {
		e.t.Fatalf("%s has no Work", key)
	}
	return w
}

// turn has w's agent take a turn that ends as status, with a pass while it
// runs and two after it, the second once the issue is due to be verified. The
// issue must be in during, then in after.
func (e *trEnv) turn(w domain.Work, key string, state domain.WorkState, status, during, after string) {
	e.t.Helper()
	pass := func() {
		e.t.Helper()
		if res := e.converge(); len(res.Codes) > 0 {
			e.t.Fatalf("a pass on the turn that ends as %s failed: %v", status, res.Codes)
		}
	}
	x := e.startAttempt(w.ID)
	pass()
	e.in("while the turn that ends as "+status+" runs", key, during)
	e.finishAttempt(x, state, &domain.TurnDeclaration{Status: status})
	pass()
	e.in("after a turn that ended as "+status, key, after)
	e.clock.Add(e.f.settings.VerifyInterval + time.Second)
	pass()
	e.in("verified after a turn that ended as "+status, key, after)
}

func (e *trEnv) in(when, key, want string) {
	e.t.Helper()
	if _, status, _ := e.f.snapshot(key); status != want {
		e.t.Fatalf("%s: %s is in %s, want %s", when, key, status, want)
	}
}

// An issue someone closed stays in the status they gave it while its agent
// takes that in, and however the agent's turns end. Moving it back would reopen
// it, which starts a second Work. Reopened, it is moved again.
func TestTrackerLeavesAnIssueSomeoneClosed(t *testing.T) {
	transitions := map[string]string{"claimed": "In Progress", "building": "In Progress", "review": "In Review", "done": "Done", "finished": "Done"}
	for name, make := range trackerKinds() {
		for _, closed := range []string{"Done", canceled} {
			t.Run(name+"/"+closed, func(t *testing.T) {
				e := newTrackerEnv(t, moving(make, transitions), false)
				f := e.f
				f.settings.Transitions["help"] = f.open
				w := e.claimed(f.key1)
				e.turn(w, f.key1, domain.WorkReady, "review", "In Progress", "In Review")

				e.clock.Add(time.Minute)
				f.move(f.key1, closed)
				for _, status := range []string{"review", "help", "building", "done"} {
					f.comment(f.key1, "Ada", "and one more thing")
					e.sync()
					e.turn(w, f.key1, domain.WorkReady, status, closed, closed)
					e.reopen() // whose close it was is not held in memory
				}
				f.comment(f.key1, "Ada", "thanks")
				e.sync()
				e.turn(w, f.key1, domain.WorkCompleted, "finished", closed, closed)
				e.sync()
				if n := e.works(); n != 1 {
					t.Fatalf("%d Works on an issue nobody reopened", n)
				}

				reopened := e.clock.Now()
				f.move(f.key1, f.open)
				e.sync()
				again, ok := e.workFor(tracker.IssueKey(f.key1, tracker.GenerationAt([]time.Time{reopened}, reopened)))
				if !ok {
					t.Fatal("the reopened issue has no Work")
				}
				e.turn(again, f.key1, domain.WorkReady, "review", "In Progress", "In Review")
			})
		}
	}
}

// An issue closed before its agent's first run isn't moved to the status of a
// claimed one. Reopened while no other Work takes it, it is moved again.
func TestTrackerMovesAReopenedIssueOfTheSameWork(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newTrackerEnv(t, make, false)
			f := e.f
			w := e.claimed(f.key1)
			f.move(f.key1, f.done)
			e.converge()
			e.in("closed before the first run", f.key1, f.done)
			e.sync()
			e.turn(w, f.key1, domain.WorkReady, "review", f.done, f.done)
			f.move(f.key1, f.open)
			e.clock.Add(f.settings.VerifyInterval + time.Second)
			e.converge()
			e.in("reopened", f.key1, f.review)
		})
	}
}

// losingMoves makes an issue's next move and loses the answer, when set.
type losingMoves struct {
	tracker.Service
	lose bool
}

func (s *losingMoves) Transition(ctx context.Context, key, status string, record func(string) error) error {
	err := s.Service.Transition(ctx, key, status, record)
	if s.lose {
		s.lose = false
		return &tracker.StatusError{Status: 502}
	}
	return err
}

// An issue the agent's own status closed is still moved on by its later ones,
// across a restart and a move whose answer was lost, until someone else moves
// it.
func TestTrackerMovesOnAnIssueItClosedItself(t *testing.T) {
	transitions := map[string]string{"claimed": "In Progress", "review": "Done", "done": canceled}
	for name, make := range trackerKinds() {
		for _, lost := range []bool{false, true} {
			t.Run(name+map[bool]string{true: "/answer lost"}[lost], func(t *testing.T) {
				e := newTrackerEnv(t, moving(make, transitions), false)
				f := e.f
				w := e.claimed(f.key1)
				e.converge()
				e.finishAttempt(e.startAttempt(w.ID), domain.WorkReady, &domain.TurnDeclaration{Status: "review"})
				if lost {
					p, err := tracker.NewProjector(tracker.ProjectorOptions{Store: e.store, Service: &losingMoves{Service: e.service, lose: true}, Settings: f.settings, Now: e.clock.Now})
					if err != nil {
						t.Fatal(err)
					}
					if res, err := p.Converge(context.Background(), 50); err != nil || len(res.Codes) != 1 {
						t.Fatalf("the lost answer: %+v %v", res, err)
					}
				}
				e.converge()
				e.in("after review", f.key1, "Done")

				e.reopen()
				f.comment(f.key1, "Ada", "no longer needed")
				e.sync()
				e.turn(w, f.key1, domain.WorkReady, "done", "Done", canceled)

				f.move(f.key1, "Done")
				f.comment(f.key1, "Ada", "this was done, not canceled")
				e.sync()
				e.turn(w, f.key1, domain.WorkReady, "done", "Done", "Done")
			})
		}
	}
}
