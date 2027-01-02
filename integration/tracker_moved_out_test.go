package integration_test

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/tracker"
)

// backOut are transitions that close an issue for review and reopen it when its
// agent goes on building.
var backOut = map[string]string{"claimed": "In Progress", "review": "Done", "building": "In Progress"}

// push delivers a webhook about an issue and comments on it, and routes it.
func (e *trEnv) push(key string, comments ...string) {
	e.t.Helper()
	e.deliveries++
	hook := tracker.Hook{ID: "d" + strconv.Itoa(e.deliveries), Event: "issue", Issues: []string{key}}
	for _, id := range comments {
		hook.Comments = append(hook.Comments, tracker.CommentRef{Issue: key, ID: id})
	}
	body, _ := json.Marshal(hook)
	if _, err := e.ingress.Push(context.Background(), e.source, extension.Delivery{ID: hook.ID, ReceivedAt: e.clock.Now(),
		ContentType: tracker.DeliveryContentType(e.f.typ), Body: body}); err != nil {
		e.t.Fatal(err)
	}
	e.route()
}

// news is what a Work has queued, after its tracker's type.
func (e *trEnv) news(when string, w domain.Work, want ...string) {
	e.t.Helper()
	for i := range want {
		want[i] = e.f.typ + want[i]
	}
	if got := e.queued(w.ID); !slices.Equal(got, want) {
		e.t.Fatalf("%s: %v queued, want %v", when, got, want)
	}
}

func (e *trEnv) only(when string, n int) {
	e.t.Helper()
	if got := e.works(); got != n {
		e.t.Fatalf("%s: %d Works, want %d", when, got, n)
	}
}

// second is the Work of the generation that starts at a time, on an issue whose
// first has Work too.
func (e *trEnv) second(key string, reopened time.Time) domain.Work {
	e.t.Helper()
	e.only("reopened by Ada", 2)
	w, ok := e.workFor(tracker.IssueKey(key, tracker.GenerationAt([]time.Time{reopened}, reopened)))
	if !ok {
		e.t.Fatal("the reopened issue has no Work")
	}
	return w
}

// told are the ways a tracker's news arrives. A scan follows a webhook sooner
// or later, and has nothing to add.
var told = map[string]func(e *trEnv, key string, comments ...string){
	"scan": func(e *trEnv, _ string, _ ...string) { e.sync() },
	"webhook": func(e *trEnv, key string, comments ...string) {
		e.t.Helper()
		e.push(key, comments...)
		e.reconcile(e.source)
		e.route()
	},
}

// An issue that its own agent's status closed and a later one reopened keeps
// its one Work, which goes on hearing its comments and whoever else closes it,
// but not of the close its own status made. Someone reopening it starts another,
// as ever.
func TestTrackerReopeningAnIssueItselfStartsNoWork(t *testing.T) {
	for name, make := range trackerKinds() {
		for how, tell := range told {
			t.Run(name+"/"+how, func(t *testing.T) {
				e := newTrackerEnv(t, moving(make, backOut), false)
				f, key := e.f, e.f.key1
				w := e.claimed(key)
				cycle := func(w domain.Work, works int) {
					t.Helper()
					e.clock.Add(time.Minute)
					e.turn(w, key, domain.WorkReady, "review", "In Progress", "Done")
					tell(e, key)
					e.news("closed by review", w)
					tell(e, key, f.comment(key, "Ada", "one more thing"))
					e.news("asked for a change", w, ".comment.human")
					e.turn(w, key, domain.WorkReady, "building", "Done", "In Progress")
					tell(e, key)
					e.news("moved back out", w)
					e.only("moved back out", works)
					tell(e, key, f.comment(key, "Ada", "and another"))
					e.news("commented on since", w, ".comment.human")
					e.reopen() // whose reopening it was is not held in memory
				}
				cycle(w, 1)
				cycle(w, 1)

				e.clock.Add(time.Minute)
				f.move(key, "Done")
				tell(e, key)
				e.news("closed by Ada", w, ".comment.human", ".issue.closed")
				e.handBack(w, domain.WorkReady)
				e.clock.Add(time.Minute)
				f.move(key, "In Progress")
				reopened := e.clock.Now()
				tell(e, key)
				second := e.second(key, reopened)
				cycle(second, 2)
				e.news("the first Work", w)

				// Closed and reopened between two scans, after a close the
				// Work had been told of.
				e.handBack(second, domain.WorkReady)
				e.reopenIssue(key)
				e.sync()
				e.news("closed and reopened between scans", second, ".issue.closed")
				e.only("closed and reopened between scans", 3)
			})
		}
	}
}

// A Jira entry's transitions can name a workflow's transition instead of the
// status it leads to, which is what the issue and its history then say.
func TestTrackerReopeningByATransitionsName(t *testing.T) {
	for how, tell := range told {
		for _, transitions := range []map[string]string{
			{"claimed": "In Progress", "review": "Done", "building": "Move to To Do"},
			{"claimed": "Move to In Progress", "review": "Move to Done", "building": "Move to To Do"},
		} {
			t.Run(how+"/review by "+transitions["review"], func(t *testing.T) {
				s := &movesService{}
				e, w := closedByReview(t, jiraFake, transitions, s)
				key := e.f.key1
				s.made = func() { e.push(key) }
				for range 2 {
					e.turn(w, key, domain.WorkReady, "building", "Done", "To Do")
					tell(e, key)
					e.only("moved back out", 1)
					tell(e, key, e.f.comment(key, "Ada", "and another"))
					e.news("commented on since", w, ".comment.human")
					e.turn(w, key, domain.WorkReady, "review", "To Do", "Done")
					tell(e, key)
					e.news("closed again", w)
					tell(e, key, e.f.comment(key, "Ada", "one more thing"))
				}
				e.clock.Add(time.Minute)
				e.f.move(key, "To Do")
				reopened := e.clock.Now()
				tell(e, key)
				e.second(key, reopened)
			})
		}
	}
}

// Someone reopening an issue that its agent's status closed starts new Work,
// even in the status the agent's next one would have moved it to.
func TestTrackerSomeoneReopensAnIssueItClosed(t *testing.T) {
	for name, make := range trackerKinds() {
		for how, tell := range told {
			t.Run(name+"/"+how, func(t *testing.T) {
				e := newTrackerEnv(t, moving(make, backOut), false)
				key := e.f.key1
				w := e.claimed(key)
				e.clock.Add(time.Minute)
				e.turn(w, key, domain.WorkReady, "review", "In Progress", "Done")
				tell(e, key)
				e.clock.Add(time.Minute)
				e.f.move(key, "In Progress")
				reopened := e.clock.Now()
				tell(e, key)
				e.news("the first Work", w, ".issue.closed")
				e.news("the second", e.second(key, reopened), ".issue.open")
			})
		}
	}
}

// movesService is a tracker whose moves, and what its history says of them, go
// wrong when set to.
type movesService struct {
	tracker.Service
	// drop fails the next move without making it, and lose makes it and loses
	// the answer. sent runs before one is made, and made after, before it is
	// answered. refuse turns every move down.
	drop, lose, refuse bool
	sent, made         func()
	// hidden leaves a reopening out of the history.
	hidden func(tracker.Reopen) bool
}

func (s *movesService) Transition(ctx context.Context, key, status string, record func(string) error) error {
	if err := s.Service.Transition(ctx, key, status, func(lands string) error {
		if err := record(lands); err != nil {
			return err
		}
		if s.refuse {
			return &tracker.StatusError{Status: 400}
		}
		if s.drop {
			s.drop = false
			return &tracker.StatusError{Status: 502}
		}
		if s.sent != nil {
			s.sent()
		}
		return nil
	}); err != nil {
		return err
	}
	if s.made != nil {
		s.made()
	}
	if s.lose {
		s.lose = false
		return &tracker.StatusError{Status: 502}
	}
	return nil
}

func (s *movesService) History(ctx context.Context, key string) (tracker.History, error) {
	h, err := s.Service.History(ctx, key)
	if s.hidden != nil {
		h.Reopens = slices.DeleteFunc(h.Reopens, s.hidden)
	}
	return h, err
}

// movedBy is moving with s in front of the service.
func movedBy(make func(*testing.T, *ghClock) *trackerFake, transitions map[string]string, s *movesService) func(*testing.T, *ghClock) *trackerFake {
	return func(t *testing.T, clock *ghClock) *trackerFake {
		f := moving(make, transitions)(t, clock)
		service := f.service
		f.service = func(now func() time.Time) tracker.Service {
			s.Service = service(now)
			return s
		}
		return f
	}
}

// closedByReview is a tracker by s whose one issue its agent's review has
// closed, with a comment the agent has yet to answer.
func closedByReview(t *testing.T, make func(*testing.T, *ghClock) *trackerFake, transitions map[string]string, s *movesService) (*trEnv, domain.Work) {
	e := newTrackerEnv(t, movedBy(make, transitions, s), false)
	w := e.claimed(e.f.key1)
	e.clock.Add(time.Minute)
	e.turn(w, e.f.key1, domain.WorkReady, "review", "In Progress", "Done")
	e.f.comment(e.f.key1, "Ada", "one more thing")
	e.sync()
	e.clock.Add(time.Minute)
	return e, w
}

// The webhook about the projector's own reopening can arrive before the
// service has answered the move.
func TestTrackerWebhookBeatsTheAnswerToItsOwnReopening(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			s := &movesService{}
			e, w := closedByReview(t, make, backOut, s)
			pushed := 0
			s.made = func() { pushed++; e.push(e.f.key1) }
			e.turn(w, e.f.key1, domain.WorkReady, "building", "Done", "In Progress")
			e.sync()
			if pushed != 1 {
				t.Fatalf("%d moves, want one", pushed)
			}
			e.only("moved back out", 1)
			e.news("moved back out", w)
		})
	}
}

// A reopening whose move fails is made on a later pass, and one whose answer is
// lost is still the projector's own. Neither hides that someone reopens the
// issue afterwards.
func TestTrackerReopeningWhoseMoveFails(t *testing.T) {
	for name, make := range trackerKinds() {
		for how, fail := range map[string]func(*movesService){"not made": func(s *movesService) { s.drop = true }, "answer lost": func(s *movesService) { s.lose = true }} {
			t.Run(name+"/"+how, func(t *testing.T) {
				s := &movesService{}
				e, w := closedByReview(t, make, backOut, s)
				key := e.f.key1
				x := e.startAttempt(w.ID)
				e.finishAttempt(x, domain.WorkReady, &domain.TurnDeclaration{Status: "building"})
				fail(s)
				if res, err := e.projector.Converge(context.Background(), 50); err != nil || len(res.Codes) != 1 {
					t.Fatalf("the move: %+v %v", res, err)
				}
				e.sync()
				e.reopen()
				e.clock.Add(15 * time.Second)
				e.converge()
				e.in("a pass later", key, "In Progress")
				e.sync()
				e.only("a pass later", 1)

				e.reopenIssueTo(key, "In Progress")
				reopened := e.clock.Now()
				e.sync()
				e.news("the first Work", w, ".issue.closed")
				e.second(key, reopened)
			})
		}
	}
}

// A move that failed and is no longer wanted leaves nothing that would take
// someone's reopening for the projector's own.
func TestTrackerSomeoneReopensAfterAMoveThatWasNotMade(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			s := &movesService{}
			e, w := closedByReview(t, make, backOut, s)
			x := e.startAttempt(w.ID)
			e.finishAttempt(x, domain.WorkReady, &domain.TurnDeclaration{Status: "building"})
			s.drop = true
			if res, err := e.projector.Converge(context.Background(), 50); err != nil || len(res.Codes) != 1 {
				t.Fatalf("the move: %+v %v", res, err)
			}
			e.f.comment(e.f.key1, "Ada", "never mind")
			e.sync()
			x = e.startAttempt(w.ID)
			e.finishAttempt(x, domain.WorkReady, &domain.TurnDeclaration{Status: "review"})
			e.converge()
			e.in("wanted closed again", e.f.key1, "Done")
			e.clock.Add(time.Minute)
			e.f.move(e.f.key1, "In Progress")
			reopened := e.clock.Now()
			e.sync()
			e.second(e.f.key1, reopened)
		})
	}
}

// Someone who reopens the issue just ahead of the projector's move has reopened
// it, though the move goes through as well.
func TestTrackerSomeoneReopensAheadOfItsMove(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			s := &movesService{}
			e, w := closedByReview(t, make, backOut, s)
			key := e.f.key1
			var reopened time.Time
			s.sent = func() {
				s.sent = nil
				e.f.move(key, e.f.open)
				reopened = e.clock.Now()
				e.clock.Add(time.Second)
			}
			e.finishAttempt(e.startAttempt(w.ID), domain.WorkReady, &domain.TurnDeclaration{Status: "building"})
			e.converge()
			e.in("moved as well", key, "In Progress")
			e.sync()
			e.second(key, reopened)
			e.converge()
			e.sync()
			e.second(key, reopened)
		})
	}
}

// A history can show a reopening late, or never: Linear can group changes made
// close together into one entry.
func TestTrackerOwnReopeningTheHistoryDoesNotShow(t *testing.T) {
	for name, make := range trackerKinds() {
		for how, late := range map[string]time.Duration{"late": 30 * time.Second, "never": 1000 * time.Hour} {
			t.Run(name+"/"+how, func(t *testing.T) {
				s := &movesService{}
				e, w := closedByReview(t, make, backOut, s)
				// The service has its own time for the move.
				key, made := e.f.key1, e.clock.Now().Add(time.Second)
				s.sent = func() { e.clock.Add(time.Second) }
				s.hidden = func(r tracker.Reopen) bool { return r.At.Equal(made) && e.clock.Now().Before(made.Add(late)) }
				e.finishAttempt(e.startAttempt(w.ID), domain.WorkReady, &domain.TurnDeclaration{Status: "building"})
				for range 8 { // to before the history shows it, and past when it is given up on
					e.converge()
					e.f.comment(key, "Ada", "and another") // so its history is read again
					e.reconcile(e.source)
					e.route()
					e.only("moved back out", 1)
					e.clock.Add(15 * time.Second)
				}
				e.in("moved back out", key, "In Progress")
				e.news("moved back out", w, slices.Repeat([]string{".comment.human"}, 8)...)
				e.handBack(w, domain.WorkReady)
				e.f.move(key, "Done")
				e.sync()
				e.news("closed by Ada", w, ".issue.closed")
				e.handBack(w, domain.WorkReady)
				e.clock.Add(time.Minute)
				e.f.move(key, "In Progress")
				reopened := e.clock.Now()
				e.sync()
				e.second(key, reopened)
			})
		}
	}
}

// Someone who closes the issue again straight after the projector reopened it
// has closed it, whether or not the history shows the reopening by then.
func TestTrackerSomeoneClosesWhatItJustReopened(t *testing.T) {
	for name, make := range trackerKinds() {
		for _, hidden := range []bool{false, true} {
			t.Run(name+"/hidden="+strconv.FormatBool(hidden), func(t *testing.T) {
				s := &movesService{}
				e, w := closedByReview(t, make, backOut, s)
				key := e.f.key1
				s.hidden = func(tracker.Reopen) bool { return hidden }
				e.finishAttempt(e.startAttempt(w.ID), domain.WorkReady, &domain.TurnDeclaration{Status: "building"})
				e.converge()
				e.in("moved back out", key, "In Progress")
				e.clock.Add(time.Second)
				e.f.move(key, "Done")
				for range 3 {
					e.converge()
					e.in("closed again by Ada", key, "Done")
					e.sync()
				}
				e.only("closed again by Ada", 1)
			})
		}
	}
}

// The projector's own reopening is still its own once the issue has a new key
// in another team or project.
func TestTrackerOwnReopeningOfAnIssueThatMoves(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e, w := closedByReview(t, make, backOut, &movesService{})
			e.turn(w, e.f.key1, domain.WorkReady, "building", "Done", "In Progress")
			e.clock.Add(time.Minute)
			e.f.relocate(e.f.key1, "OPS-70")
			e.f.comment("OPS-70", "Ada", "moved it")
			e.sync()
			e.news("moved to OPS", w, ".comment.human")
			e.clock.Add(time.Minute)
			e.f.move("OPS-70", "Done")
			e.sync()
			e.news("closed there", w, ".comment.human", ".issue.closed")
			e.only("closed there", 1)
		})
	}
}
