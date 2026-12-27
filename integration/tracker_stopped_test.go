package integration_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// failing is a tracker's environment whose agent's runs end as result says,
// on the runtime's own scheduler and timers.
type failing struct {
	*trEnv
	scheduler *runtime.Scheduler
	timers    *runtime.Timers
	result    *extension.Result
	// room, when set before compose, is where its runs get their containers.
	room *pool
	// secrets, when set before compose, is where its runs get their secrets.
	secrets *missing
	// limits, when set before compose, changes the scheduler's options.
	limits func(*runtime.SchedulerOptions)
}

func newFailing(t *testing.T, make func(*testing.T, *ghClock) *trackerFake) *failing {
	e := &failing{trEnv: newTrackerEnv(t, func(t *testing.T, clock *ghClock) *trackerFake {
		f := make(t, clock)
		// In Review is the fakes' only other status to move to.
		f.settings.Transitions = map[string]string{"claimed": "In Progress", "help": "In Review"}
		return f
	}, false)}
	e.compose()
	return e
}

func (e *failing) compose() {
	e.t.Helper()
	executor := &schedulerExecutor{OnRun: func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &schedulerHandle{Result: *e.result}, nil
	}}
	options := runtime.SchedulerOptions{Owner: "test", LeaseDuration: time.Hour, Generation: "1", Executors: map[string]extension.Executor{"fixture": executor}}
	if e.room != nil {
		e.room.serve(&options)
	}
	if e.secrets != nil {
		e.secrets.serve(&options)
	}
	if e.limits != nil {
		e.limits(&options)
	}
	var err error
	if e.scheduler, err = runtime.NewScheduler(e.store, e.clock.Now, e.router, options); err != nil {
		e.t.Fatal(err)
	}
	if e.timers, err = runtime.NewTimers(e.store, e.clock.Now, runtime.TimerOptions{}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *failing) restart() {
	e.reopen()
	e.compose()
}

// claim opens an issue and gives it Work.
func (e *failing) claim(key string) domain.Work {
	e.t.Helper()
	e.f.addIssue(key, "Header wobbles", e.f.open)
	e.reconcile(e.source)
	e.route()
	w, ok := e.workFor("issue/" + key)
	if !ok {
		e.t.Fatalf("%s has no Work", key)
	}
	return w
}

// fails starts work's next run once after has passed, and has it end as r.
func (e *failing) fails(work domain.ID, after time.Duration, r *extension.Result) {
	e.t.Helper()
	e.clock.Add(after)
	if _, err := e.scheduler.Poll(context.Background(), e.timers, 20); err != nil {
		e.t.Fatal(err)
	}
	e.result = r
	a, err := e.scheduler.Start(context.Background(), work)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.scheduler.Observe(context.Background(), a); err != nil {
		e.t.Fatal(err)
	}
	e.route()
}

// trackerStopped is all an issue says when a comment has its agent try again.
const trackerStopped = tracker.StoppedNotice + tracker.RetryNotice

// shows is what an issue must carry: these labels, this status, and these
// comments, whose marks follow them. Only one that asks for a comment may.
func (e *failing) shows(when, key string, labels []string, status string, comments ...string) {
	e.t.Helper()
	gotLabels, gotStatus, bodies := e.f.snapshot(key)
	slices.Sort(gotLabels)
	if !slices.Equal(gotLabels, labels) || gotStatus != status {
		e.t.Fatalf("%s: %v %q, want %v %q", when, gotLabels, gotStatus, labels, status)
	}
	if len(bodies) != len(comments) {
		e.t.Fatalf("%s: comments %q, want %q", when, bodies, comments)
	}
	for i, c := range comments {
		if !strings.HasPrefix(bodies[i], c) || strings.Contains(bodies[i], "comment here") != strings.Contains(c, "comment here") || strings.Contains(bodies[i], "corp.internal") {
			e.t.Fatalf("%s: comment %q, want %q", when, bodies[i], c)
		}
	}
}

// A Linear or Jira issue whose agent fails on every try goes to help once the
// last has failed, and gets one comment, which asks for one to try again. A
// person's has it start again, which takes the issue out of help, and stopping
// again says so again. A manual retry does as much.
func TestTrackerIssueSaysItsAgentStoppedForGood(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newFailing(t, make)
			e.converge()
			key := e.f.key1
			w := e.claim(key)
			for i, after := range []time.Duration{0, 5 * time.Minute, 10 * time.Minute} {
				if i > 0 {
					e.converge()
					e.shows("while a retry is due", key, atWork, "In Progress")
				}
				e.fails(w.ID, after, failedRun(false))
			}
			e.converge()
			e.shows("after the last try", key, needsHelp, "In Review", trackerStopped)

			// Its own comment is no news, and nothing says it again.
			e.sync()
			e.restart()
			e.clock.Add(time.Hour)
			e.converge()
			e.shows("after a restart", key, needsHelp, "In Review", trackerStopped)

			e.f.comment(key, "Ada", "try again")
			e.sync()
			e.converge()
			e.shows("once someone asked", key, atWork, "In Progress", trackerStopped, "try again")
			e.fails(w.ID, 0, failedRun(true))
			e.converge()
			e.shows("stopped again", key, needsHelp, "In Review", trackerStopped, "try again", trackerStopped)

			control, err := runtime.NewControl(e.store, e.clock.Now, e.router, e.scheduler, runtime.CausalLimits{})
			if err != nil {
				t.Fatal(err)
			}
			w, _ = e.workFor("issue/" + key)
			if _, err := control.RetryWork(context.Background(), w.ID, w.Revision, "the key works", "retry-1"); err != nil {
				t.Fatal(err)
			}
			e.route()
			e.converge()
			e.shows("once retried", key, atWork, "In Progress", trackerStopped, "try again", trackerStopped)
			e.fails(w.ID, 0, failedRun(true))
			e.converge()
			e.shows("stopped once more", key, needsHelp, "In Review", trackerStopped, "try again", trackerStopped, trackerStopped)
		})
	}
}

// Held Work's issue is left as it is: while it waits for room for a container,
// even on its last try, and while a person holds it, even once it has stopped.
func TestTrackerHeldWorkChangesNothing(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newFailing(t, make)
			e.room = &pool{}
			e.compose()
			e.converge()
			key := e.f.key1
			w := e.claim(key)
			e.fails(w.ID, 0, failedRun(false))
			e.fails(w.ID, 5*time.Minute, failedRun(false))
			e.converge()
			e.room.full = true
			e.fails(w.ID, 10*time.Minute, failedRun(false))
			waitsForRoom(t, e.store, e.clock.Now, w.ID)
			e.converge()
			e.shows("with no room", key, atWork, "In Progress")

			e.room.full = false
			e.fails(w.ID, 5*time.Minute, failedRun(false))
			control, err := runtime.NewControl(e.store, e.clock.Now, e.router, e.scheduler, runtime.CausalLimits{})
			if err != nil {
				t.Fatal(err)
			}
			w, _ = e.workFor("issue/" + key)
			if _, err := control.HoldWork(context.Background(), w.ID, w.Revision, "not now", "hold-1"); err != nil {
				t.Fatal(err)
			}
			e.converge()
			e.shows("stopped and held", key, atWork, "In Progress")
			w, _ = e.workFor("issue/" + key)
			if _, err := control.ReleaseWork(context.Background(), w.ID, w.Revision, "go on", "release-1"); err != nil {
				t.Fatal(err)
			}
			e.converge()
			e.shows("once released", key, needsHelp, "In Review", trackerStopped)
		})
	}
}

// The comment is posted once though the daemon stops after posting it and
// before recording that, or its answer is lost.
func TestTrackerStoppedNoticeIsPostedOnce(t *testing.T) {
	for name, make := range trackerKinds() {
		for how, lose := range map[string]func(e *failing){
			"answer lost":  func(e *failing) { e.f.loseComment() },
			"daemon stops": func(e *failing) { e.afterPost = func(string) { _ = e.store.Close() }; e.restart() },
		} {
			t.Run(name+"/"+how, func(t *testing.T) {
				e := newFailing(t, make)
				e.converge()
				w := e.claim(e.f.key1)
				lose(e)
				e.fails(w.ID, 0, failedRun(true))
				_, _ = e.projector.Converge(context.Background(), 50)
				if _, _, bodies := e.f.snapshot(e.f.key1); len(bodies) != 1 {
					t.Fatalf("comments before the restart: %q", bodies)
				}
				e.afterPost = nil
				e.restart()
				e.clock.Add(31 * time.Second)
				if res := e.converge(); res.Recovered != 1 || res.Posted != 0 {
					t.Fatalf("recovery: %+v", res)
				}
				e.shows("after the restart", e.f.key1, needsHelp, "In Review", trackerStopped)
			})
		}
	}
}

// What stopped before the version that says so, or while the comment was off,
// goes to help without one; so does one whose agent left its own. An agent's
// own status stands. A closed issue isn't moved out of its closed status.
func TestTrackerStoppedNoticeIsLeftOut(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newFailing(t, make)
			old := e.claim(e.f.key1)
			e.fails(old.ID, 0, failedRun(true))
			e.clock.Add(time.Minute)
			e.converge()
			e.converge()
			e.shows("stopped before the upgrade", e.f.key1, needsHelp, "In Review")

			said := e.claim(e.f.key2)
			e.fails(said.ID, 0, declaring(failedRun(true), domain.TurnDeclaration{Status: "review", Comment: "See the PR."}))
			e.converge()
			e.shows("with a status of its own", e.f.key2, []string{"agent-in-progress", "ready-for-review"}, e.f.open, "See the PR.")

			e.f.settings.FailureComment = tracker.FailureComment{Disabled: true}
			e.restart()
			e.converge()
			off := e.claim(e.f.key3)
			e.converge()
			e.f.move(e.f.key3, e.f.done)
			e.fails(off.ID, 0, failedRun(true))
			e.converge()
			e.shows("closed, with the comment off", e.f.key3, needsHelp, e.f.done)
			e.clock.Add(time.Minute)
			e.f.settings.FailureComment = tracker.FailureComment{Text: "Ask in #web."}
			e.restart()
			e.converge()
			e.shows("the comment turned on", e.f.key3, needsHelp, e.f.done)

			worded := e.claim(e.f.other)
			e.fails(worded.ID, 0, failedRun(true))
			e.converge()
			e.shows("in the entry's words", e.f.other, needsHelp, "In Review", "Ask in #web.")
		})
	}
}
