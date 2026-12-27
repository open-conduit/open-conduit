package integration_test

import (
	"cmp"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

func (e *failing) retry(work domain.ID) (st runtime.RetryState) {
	e.t.Helper()
	e.read(func(tx storage.Tx) error {
		var err error
		st, _, err = runtime.RetryStateInTx(tx, work)
		return err
	})
	return st
}

func (e *failing) attempts(work domain.ID) (n int) {
	e.t.Helper()
	e.read(func(tx storage.Tx) error {
		xs, err := tx.ListExecutions(work)
		n = len(xs)
		return err
	})
	return n
}

// spent claims the fake's first issue and has its agent stop for good.
func (e *failing) spent() domain.Work {
	e.t.Helper()
	w := e.claim(e.f.key1)
	e.fails(w.ID, 0, failedRun(true))
	if !e.retry(w.ID).Exhausted {
		e.t.Fatal("a permanent failure left retries")
	}
	return w
}

// A comment on a Linear or Jira issue whose retries are spent starts its agent
// again when a person admit.authors admits wrote it, whether a webhook or a
// scan brings it. One by somebody the entry doesn't admit doesn't, nor does an
// app's or an agent's, admitted or not.
func TestTrackerAdmittedCommentRestartsSpentWork(t *testing.T) {
	for name, make := range trackerKinds() {
		for _, admitted := range []bool{false, true} {
			with, who := make, "the team's own/"
			if admitted {
				with, who = admitting(make, "*"), "anyone/"
			}
			kinds := map[string][]string{"linear": {"member", "", "guest", "external", "app"}, "jira": {"atlassian", "", "customer", "app"}}[name]
			for _, kind := range kinds {
				renews := kind == kinds[0] || kind == "" || admitted && kind != "app"
				for how, bring := range map[string]func(e *failing, id string){
					"scan":    func(e *failing, _ string) { e.sync() },
					"webhook": func(e *failing, id string) { e.push(e.f.key1, id) },
				} {
					t.Run(name+"/"+who+cmp.Or(kind, "nobody says whose")+"/"+how, func(t *testing.T) {
						e := newFailing(t, with)
						w := e.spent()
						bring(e, e.f.commentBy(e.f.key1, "Ada", "I fixed the key, try again", kind))
						if got := !e.retry(w.ID).Exhausted; got != renews {
							t.Fatalf("renewed %v, want %v", got, renews)
						}
						if renews {
							e.fails(w.ID, 0, failedRun(true))
						} else if _, err := e.scheduler.Start(context.Background(), w.ID); err == nil {
							t.Fatal("spent Work started")
						}
						// The comment is news once: another scan of it renews nothing.
						e.sync()
						if !e.retry(w.ID).Exhausted {
							t.Fatal("the same comment renewed the retries again")
						}
					})
				}
			}
		}
	}
}

// Another Work's comment is input, and renews nothing.
func TestTrackerAgentCommentRenewsNothing(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newFailing(t, make)
			w := e.spent()
			if _, err := e.service.PostComment(context.Background(), e.f.key1, "Heads up.", tracker.Mark{Work: "work/other", Intent: "i1"}); err != nil {
				t.Fatal(err)
			}
			e.sync()
			if q := e.queued(w.ID); !slices.Contains(q, e.f.typ+".comment.agent") || !e.retry(w.ID).Exhausted {
				t.Fatalf("queued %v, retries %+v", q, e.retry(w.ID))
			}
		})
	}
}

// A comment that arrives while a retry is due starts no run of its own and
// gives back no retries: the retry comes when it was due, and takes it in.
func TestTrackerCommentWaitsForTheRetryThatIsDue(t *testing.T) {
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			e := newFailing(t, make)
			e.converge()
			w := e.claim(e.f.key1)
			e.fails(w.ID, 0, failedRun(false))
			before := e.retry(w.ID)
			if before.Exhausted || before.EligibleAt.IsZero() {
				t.Fatalf("no retry is due: %+v", before)
			}

			e.f.comment(e.f.key1, "Ada", "try again")
			e.sync()
			if _, err := e.scheduler.Poll(context.Background(), e.timers, 20); err != nil {
				t.Fatal(err)
			}
			if _, err := e.scheduler.Start(context.Background(), w.ID); err == nil {
				t.Fatal("the comment started a run before the retry was due")
			}
			if got := e.retry(w.ID); got.FailureCount != before.FailureCount || !got.EligibleAt.Equal(before.EligibleAt) {
				t.Fatalf("the comment changed the retry: %+v, was %+v", got, before)
			}

			e.fails(w.ID, 5*time.Minute, failedRun(false))
			if q, n := e.queued(w.ID), e.attempts(w.ID); n != 2 || e.retry(w.ID).FailureCount != 2 {
				t.Fatalf("%d attempts, %+v, queued %v; want the retry alone", n, e.retry(w.ID), q)
			}
			e.converge()
			e.shows("while the next retry is due", e.f.key1, atWork, "In Progress", "try again")
		})
	}
}

// The comment asks for one only where that has the agent try again: not
// without a route that would hear it. A route the scope inherits does.
func TestTrackerStoppedNoticeAsksOnlyWhereACommentHelps(t *testing.T) {
	for name, make := range trackerKinds() {
		for where, want := range map[string]string{"no route": tracker.StoppedNotice, "inherited": trackerStopped} {
			t.Run(name+"/"+where, func(t *testing.T) {
				e := newFailing(t, make)
				e.converge()
				e.spent()
				e.read(func(tx storage.Tx) error {
					scope, err := tx.Scope(domain.ID(e.f.scope))
					if err != nil {
						return err
					}
					routes := scope.Routes
					scope.Routes = nil
					if where == "inherited" {
						scope.ParentID = "root"
						if err := tx.PutScope(domain.Scope{ID: "root", Name: "root", Bindings: scope.Bindings, Routes: routes}, 0); err != nil {
							return err
						}
					}
					return tx.PutScope(scope, scope.Revision)
				})
				e.converge()
				e.shows("stopped", e.f.key1, needsHelp, "In Review", want)
			})
		}
	}
}
