package integration_test

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// waitsOn has a new agent end its first turn waiting for cond.
func (e *toolsEnv) waitsOn(cond string) domain.Work {
	e.t.Helper()
	_, w := e.claim("Waits on "+cond, "", "bug")
	e.park(w.ID, cond)
	return w
}

// wokeTo is what Work that has waited once woke to, "" while it waits.
func (e *toolsEnv) wokeTo(work domain.ID) (text string) {
	e.t.Helper()
	if e.work(work).State == domain.WorkWaiting {
		return ""
	}
	e.read(func(tx storage.Tx) error {
		waits, err := tx.ListWaits(work)
		if err != nil {
			return err
		}
		if len(waits) != 1 {
			e.t.Fatalf("%s has waited %d times", work, len(waits))
		}
		wake, err := tx.Event(waits[0].WakeEventID)
		text, _ = gh.RenderEvent(wake.Event, nil)
		return err
	})
	return text
}

// tryWait asks to wait for cond without ending the turn.
func (e *toolsEnv) tryWait(a runtime.Attempt, cond string) error {
	_, err := e.call(a, gh.OpWait, "", map[string]any{"conditions": []string{cond}, "reason": "x"})
	return err
}

// A head reported to have no checks, or to be missing one its base branch
// requires, is never reported so again. A wait for its checks is refused with
// that result, and a hold on them releases (#1411).
func TestGitHubWaitOnChecksThatNeverRan(t *testing.T) {
	for _, c := range []struct {
		name, typ, says string
		required        bool
	}{
		{name: "no checks", typ: gh.TypeChecksNone, says: "no checks ran"},
		{name: "a missing required check", typ: gh.TypeChecksMissing, says: "required checks never reported", required: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newToolsEnv(t)
			pr := e.fake.OpenPull("Feature", "", "feature", "h1", ghAlice)
			if c.required {
				e.fake.RequireChecks("main", "test", "deploy")
				e.fake.SetCheck("h1", "test", "completed", "success")
			}
			cond := "pr:" + itoa(pr) + ":checks"
			finished := "checks on PR #" + itoa(pr) + " finished: " + c.says
			_, w := e.claim("Merge it", "", "bug")
			_, held := e.heldClaim("After the checks", "<!-- waitFor: "+cond+" -->")
			e.clock.Add(11 * time.Minute)
			e.sync()
			if n := e.countType(c.typ); n != 1 {
				t.Fatalf("%s recorded %d times", c.typ, n)
			}

			a := e.start(w.ID)
			// The age of the head's commit tells that its checks never ran. When
			// GitHub can't give it for now, waiting would be for ever.
			answer := e.answerCommit("h1")
			answer.Store(http.StatusBadGateway)
			refused(t, e.tryWait(a, cond), "github_unavailable")
			answer.Store(0)
			refusedSaying(t, e.tryWait(a, cond), "already_met", c.says)
			e.finish(a, nil)

			if why := e.runHold(held.ID); why != "" {
				t.Fatalf("the hold's first attempt released it: %q", why)
			}
			if why := e.runHold(held.ID); !strings.Contains(why, finished) {
				t.Fatalf("release: %q", why)
			}

			// A head pushed a moment ago still has time.
			e.fake.CommitAt("h2", e.clock.Now())
			e.fake.PushPull(pr, "h2")
			if c.required {
				e.fake.SetCheck("h2", "test", "completed", "success")
			}
			next := e.waitsOn(cond)
			e.clock.Add(9 * time.Minute)
			e.sync()
			if got := e.wokeTo(next.ID); got != "" {
				t.Fatalf("woke before the head's time was up:\n%s", got)
			}
			e.clock.Add(2 * time.Minute)
			e.sync()
			if got := e.wokeTo(next.ID); !strings.Contains(got, finished) {
				t.Fatalf("wake turn reads:\n%s", got)
			}
		})
	}
}

// answerCommit has GitHub answer a read of commit sha itself, and of nothing
// beneath it, with the status stored, 0 for its usual answer.
func (e *toolsEnv) answerCommit(sha string) *atomic.Int32 {
	status, serve := new(atomic.Int32), e.fake.Config.Handler
	e.fake.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if code := status.Load(); code != 0 && r.URL.Path == "/repos/"+ghRepo+"/commits/"+sha {
			http.Error(w, `{"message":"no"}`, int(code))
			return
		}
		serve.ServeHTTP(w, r)
	})
	return status
}

// A connection that may not read commits never reports a head to have no
// checks, so there is no such result to miss: its waits aren't refused.
func TestGitHubWaitOnChecksWithoutReadingCommits(t *testing.T) {
	e := newToolsEnv(t)
	_, w := e.claim("Merge it", "", "bug")
	e.answerCommit("h1").Store(http.StatusForbidden)
	pr := e.fake.OpenPull("Feature", "", "feature", "h1", ghAlice)
	e.clock.Add(11 * time.Minute)
	e.sync()
	e.park(w.ID, "pr:"+itoa(pr)+":checks")
	e.fake.SetCheck("h1", "test", "completed", "success")
	e.sync()
	if got := e.wokeTo(w.ID); !strings.Contains(got, "checks on PR #"+itoa(pr)+" finished: passed") {
		t.Fatalf("wake turn reads:\n%s", got)
	}
}

// How long a head has gone without checks is told by its commit's age, which
// says nothing of when it was pushed. So a commit made an hour before its push
// isn't taken to have no checks before anything has recorded that.
func TestGitHubWaitOnChecksOfAnOldCommitJustPushed(t *testing.T) {
	e := newToolsEnv(t)
	_, w := e.claim("Merge it", "", "bug")
	e.fake.CommitAt("h1", e.clock.Now().Add(-time.Hour))
	pr := e.fake.OpenPull("Feature", "", "feature", "h1", ghAlice)
	a := e.start(w.ID)
	if err := e.tryWait(a, "pr:"+itoa(pr)+":checks"); err != nil {
		t.Fatalf("wait right after the push: %v", err)
	}
	e.finish(a, handoff("done"))
	e.fake.SetCheck("h1", "test", "completed", "success")
	e.sync()
	if got := e.wokeTo(w.ID); !strings.Contains(got, "checks on PR #"+itoa(pr)+" finished: passed") {
		t.Fatalf("wake turn reads:\n%s", got)
	}
}

// A PR's merge or close counts from when it was last opened: the close it was
// reopened from meets no wait and no hold (#1411), nor does one GitHub
// delivers only once the wait has begun.
func TestGitHubWaitOnAReopenedPR(t *testing.T) {
	reopened := func(t *testing.T) (*toolsEnv, int) {
		e := newToolsEnv(t)
		pr := e.fake.OpenPull("Schema", "", "schema", "h1", ghAlice)
		e.fake.SetCheck("h1", "test", "in_progress", "")
		e.sync()
		e.fake.CloseIssue(pr, "")
		e.sync()
		if n := e.countType(gh.TypePullClosed); n != 1 {
			t.Fatalf("the close was recorded %d times", n)
		}
		e.fake.ReopenIssue(pr)
		e.sync()
		return e, pr
	}
	for on, c := range map[string]struct {
		end  func(*toolsEnv, int)
		says string
	}{
		"merged": {func(e *toolsEnv, pr int) { e.fake.MergePull(pr) }, " was merged"},
		"closed": {func(e *toolsEnv, pr int) { e.fake.CloseIssue(pr, "") }, " was closed"},
	} {
		t.Run(on, func(t *testing.T) {
			e, pr := reopened(t)
			cond := "pr:" + itoa(pr) + ":" + on
			w := e.waitsOn(cond)
			_, held := e.heldClaim("After the schema", "<!-- waitFor: "+cond+" -->")
			if why := e.runHold(held.ID); why != "" || e.work(held.ID).State != domain.WorkWaiting {
				t.Fatalf("the hold isn't registered: %v, %q", e.work(held.ID).State, why)
			}
			c.end(e, pr)
			e.sync()
			if got := e.wokeTo(w.ID); !strings.Contains(got, "That has happened: PR #"+itoa(pr)+c.says) || strings.Contains(got, "without merging") {
				t.Fatalf("wake turn reads:\n%s", got)
			}
			if why := e.runHold(held.ID); !strings.Contains(why, "That has happened: PR #"+itoa(pr)+c.says) || strings.Contains(why, "without merging") {
				t.Fatalf("release: %q", why)
			}
		})
	}
	// GitHub gives both the same time, in whole seconds.
	t.Run("closed and reopened within a second", func(t *testing.T) {
		e := newToolsEnv(t)
		pr := e.fake.OpenPull("Schema", "", "schema", "h1", ghAlice)
		e.fake.CloseIssue(pr, "")
		e.sync()
		closed := e.fake.Now()
		e.fake.Advance(-time.Second)
		e.fake.ReopenIssue(pr)
		if !e.fake.Now().Equal(closed) || e.countType(gh.TypePullClosed) != 1 {
			t.Fatal("not closed and reopened at the same time")
		}
		w := e.waitsOn("pr:" + itoa(pr) + ":merged")
		e.fake.MergePull(pr)
		e.sync()
		if got := e.wokeTo(w.ID); !strings.Contains(got, "PR #"+itoa(pr)+" was merged") {
			t.Fatalf("wake turn reads:\n%s", got)
		}
	})
	// The hold registers only after the PR has merged: what met it is the
	// merge, not the earlier close.
	t.Run("merged before the hold registers", func(t *testing.T) {
		e, pr := reopened(t)
		_, held := e.heldClaim("After the schema", "<!-- waitFor: pr:"+itoa(pr)+":merged -->")
		e.fake.MergePull(pr)
		e.sync()
		e.runHold(held.ID)
		if why := e.runHold(held.ID); !strings.Contains(why, "PR #"+itoa(pr)+" was merged") {
			t.Fatalf("release: %q", why)
		}
	})
	for _, on := range []string{"merged", "pushed", "checks"} {
		t.Run("a close delivered late, "+on, func(t *testing.T) {
			e := newToolsEnv(t)
			pr := e.fake.OpenPull("Schema", "", "schema", "h1", ghAlice)
			e.fake.SetCheck("h1", "test", "in_progress", "")
			e.sync()
			e.fake.CloseIssue(pr, "")
			late := e.fake.PullHook("closed", pr)
			e.fake.ReopenIssue(pr)
			w := e.waitsOn("pr:" + itoa(pr) + ":" + on)
			e.hook("pull_request", "late", late)
			if n := e.countType(gh.TypePullClosed); n != 1 {
				t.Fatalf("the late close was recorded %d times", n)
			}
			if got := e.wokeTo(w.ID); got != "" {
				t.Fatalf("the old close woke it:\n%s", got)
			}
			e.fake.MergePull(pr)
			e.sync()
			if got := e.wokeTo(w.ID); !strings.Contains(got, "PR #"+itoa(pr)+" was merged") {
				t.Fatalf("wake turn reads:\n%s", got)
			}
		})
	}
}

// A wait for a push ends when the PR does, saying how (#1411).
func TestGitHubWaitOnAPushEndsWithThePR(t *testing.T) {
	for name, c := range map[string]struct {
		end  func(*toolsEnv, int)
		says string
	}{
		"merged": {func(e *toolsEnv, pr int) { e.fake.MergePull(pr) }, "was merged, so it won't get new pushes"},
		"closed": {func(e *toolsEnv, pr int) { e.fake.CloseIssue(pr, "") }, "was closed without merging, so it won't get new pushes"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			pr := e.fake.OpenPull("Feature", "", "feature", "h1", ghAlice)
			other := e.fake.OpenPull("Another", "", "another", "h9", ghAlice)
			e.sync()
			w := e.waitsOn("pr:" + itoa(pr) + ":pushed")
			c.end(e, other)
			e.sync()
			if got := e.wokeTo(w.ID); got != "" {
				t.Fatalf("another PR woke it:\n%s", got)
			}
			c.end(e, pr)
			e.sync()
			if got := e.wokeTo(w.ID); !strings.Contains(got, "PR #"+itoa(pr)+" "+c.says) {
				t.Fatalf("wake turn reads:\n%s", got)
			}
			a := e.start(w.ID)
			refused(t, e.tryWait(a, "pr:"+itoa(pr)+":pushed"), "invalid_condition")
			if name == "merged" {
				refusedSaying(t, e.tryWait(a, "pr:"+itoa(pr)+":merged"), "already_met", "already merged")
			}
		})
	}
}
