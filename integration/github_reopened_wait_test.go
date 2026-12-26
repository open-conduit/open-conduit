package integration_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/storage"
)

// waiter parks Work until cond and returns it, with what it is told once cond
// has happened.
type waiter func(e *toolsEnv, cond string) (w domain.Work, told func() string)

// waiters are the two ways to wait on a condition: an issue held until it
// happens, and an agent that parks its turn on it.
func waiters() map[string]waiter {
	return map[string]waiter{
		"a held issue": func(e *toolsEnv, cond string) (domain.Work, func() string) {
			_, w := e.heldClaim("Wave 2", "<!-- waitFor: "+cond+" -->")
			if why := e.runHold(w.ID); why != "" {
				e.t.Fatalf("released before what it waits for: %q", why)
			}
			return w, func() string { return e.runHold(w.ID) }
		},
		"an agent": func(e *toolsEnv, cond string) (domain.Work, func() string) {
			_, w := e.claim("Wave 2", "", "bug")
			a := e.start(w.ID)
			e.must(a, gh.OpWait, "park", map[string]any{"conditions": []string{cond}, "reason": "After wave 1."})
			e.finish(a, handoff("done"))
			e.sync()
			return w, func() string { return strings.Join(e.queued(w.ID), " ") }
		},
	}
}

// tells is what each waiter hears of issue n closing.
func tells(name string, n int) string {
	if name == "an agent" {
		return gh.TypeDependencyMet
	}
	return "waiting for #" + itoa(n) + " to close. That has happened"
}

// parked fails the test unless w is still waiting.
func (e *toolsEnv) parked(w domain.Work, when string) {
	e.t.Helper()
	if got := e.work(w.ID).State; got != domain.WorkWaiting {
		e.t.Fatalf("%s, the waiting Work is %s", when, got)
	}
}

// An issue that closes and is reopened between two scans, with no webhook, ends
// a wait for it to close, whether or not any Work has the issue (#1637).
func TestGitHubWaitHearsAnIssueClosedAndReopenedBetweenScans(t *testing.T) {
	for issue, open := range map[string]func(e *toolsEnv) int{
		"no Work has it": func(e *toolsEnv) int { return e.fake.OpenIssue("Wave 1", "", ghAlice, "backlog") },
		"finished Work had it": func(e *toolsEnv) int {
			n, w := e.claim("Wave 1", "", "bug")
			e.handBack(w, domain.WorkCompleted)
			return n
		},
		"unfinished Work has it": func(e *toolsEnv) int {
			n, w := e.claim("Wave 1", "", "bug")
			e.handBack(w, domain.WorkReady)
			return n
		},
	} {
		for name, wait := range waiters() {
			t.Run(name+" when "+issue, func(t *testing.T) {
				e := newToolsEnv(t)
				n := open(e)
				w, told := wait(e, "issue:"+itoa(n)+":closed")
				e.sync()
				e.parked(w, "before the issue closes")

				e.reopenIssue(n)
				e.sync()
				if got := e.work(w.ID).State; got != domain.WorkReady {
					t.Fatalf("the waiting Work is %s after the scan, want it woken", got)
				}
				if got := told(); !strings.Contains(got, tells(name, n)) {
					t.Fatalf("it is told %q", got)
				}
				e.sync()
				if got := e.closes(gh.IssueKey(n, "")); len(got) != 1 || got[0].ReopenedAt == nil {
					t.Fatalf("closes accepted: %+v, want the one the scan found", got)
				}
			})
		}
	}
}

// A close from before the wait began doesn't end it, though no scan had found
// that close either. The next one does.
func TestGitHubWaitIgnoresACloseFromBeforeItBegan(t *testing.T) {
	for name, wait := range waiters() {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			n := e.fake.OpenIssue("Wave 1", "", ghAlice, "backlog")
			e.sync()
			second := e.reopenIssue(n)
			e.pass(time.Minute)
			w, told := wait(e, "issue:"+itoa(n)+":closed")
			for range 2 {
				e.sync()
				e.parked(w, "after an earlier close")
			}
			if got := e.closes(gh.IssueKey(n, "")); len(got) != 0 {
				t.Fatalf("the earlier close was accepted for nobody: %+v", got)
			}

			e.reopenIssue(n)
			e.sync()
			if got := told(); !strings.Contains(got, tells(name, n)) || len(e.closes(second)) != 1 {
				t.Fatalf("told %q, with %d closes of the generation it waited on", got, len(e.closes(second)))
			}
		})
	}
}

// What a hold waits for counts from when it was set, so it hears of an issue
// that closed and was reopened before it registered, or while it was woken. It
// doesn't hear of a close from before it was set.
func TestGitHubHoldHearsAnIssueReopenedBeforeItRegisters(t *testing.T) {
	for name, before := range map[string]bool{"since it was set": false, "before it was set": true} {
		t.Run(name, func(t *testing.T) {
			// released has the hold register, and a scan look at the issue.
			released := func(e *toolsEnv, held domain.ID, why string) string {
				if why == "" {
					e.sync()
					if e.work(held).State == domain.WorkReady {
						why = e.runHold(held)
					}
				}
				return why
			}
			check := func(t *testing.T, n int, why string) {
				t.Helper()
				if before && why != "" || !before && !strings.Contains(why, tells("a held issue", n)) {
					t.Fatalf("release: %q", why)
				}
			}
			t.Run("in an outage", func(t *testing.T) {
				e := newToolsEnv(t)
				n := e.fake.OpenIssue("Wave 1", "", ghAlice, "backlog")
				if before {
					e.reopenIssue(n)
				}
				e.pass(time.Minute)
				cond := "issue:" + itoa(n) + ":closed"
				issue, held := e.heldClaim("Wave 2", "<!-- waitFor: "+cond+" -->")
				e.pass(time.Minute)
				e.outage(issue, held.ID, cond)
				if !before {
					e.reopenIssue(n)
				}
				check(t, n, released(e, held.ID, e.back(held.ID)))
			})
			t.Run("while it is woken", func(t *testing.T) {
				e := newToolsEnv(t)
				n := e.fake.OpenIssue("Wave 1", "", ghAlice, "backlog")
				if before {
					e.reopenIssue(n)
				}
				e.pass(time.Minute)
				_, held := e.lateUnlabelled("issue:" + itoa(n) + ":closed")
				e.pass(time.Minute)
				if !before {
					e.reopenIssue(n)
				}
				check(t, n, released(e, held.ID, e.registers(held.ID)))
			})
		})
	}
}

// A wait that something else has ended is owed nothing: a scan records no close
// for it.
func TestGitHubEndedWaitHearsNoClose(t *testing.T) {
	for name, end := range map[string]func(e *toolsEnv, w domain.Work){
		"cancelled": func(e *toolsEnv, w domain.Work) { e.cancelWork(w.ID) },
		"waiting for something else": func(e *toolsEnv, w domain.Work) {
			number, _, _ := gh.ParseIssueKey(w.CorrelationKeys[0].ExternalID)
			// Else the new wait keeps what the earlier one was on.
			e.fake.AddComment(number, ghAlice, "<!-- waitFor: cancel -->")
			e.sync()
			a := e.start(w.ID)
			e.must(a, gh.OpWait, "again", map[string]any{"until": e.later(), "reason": "Paused."})
			e.finish(a, handoff("done"))
			e.sync()
			e.parked(w, "waiting until a time")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			n := e.fake.OpenIssue("Wave 1", "", ghAlice, "backlog")
			w, _ := waiters()["an agent"](e, "issue:"+itoa(n)+":closed")
			end(e, w)
			queued := e.queued(w.ID)
			e.reopenIssue(n)
			e.sync()
			if got := e.closes(gh.IssueKey(n, "")); len(got) != 0 || !slices.Equal(e.queued(w.ID), queued) {
				t.Fatalf("%d closes accepted and %v queued", len(got), e.queued(w.ID))
			}
		})
	}
}

// What is kept of a wait goes once its Work has ended.
func TestGitHubWaitRecordsGoWithTheirWork(t *testing.T) {
	e := newToolsEnv(t)
	n := e.fake.OpenIssue("Wave 1", "", ghAlice, "backlog")
	park := func() string {
		w, _ := waiters()["an agent"](e, "issue:"+itoa(n)+":closed")
		return string(w.ID)
	}
	kept := func() (ids []string) {
		e.read(func(tx storage.Tx) error {
			ids = nil
			rows, err := tx.List("github.tools.awaited", "")
			for _, row := range rows {
				ids = append(ids, row.Key)
			}
			return err
		})
		return ids
	}
	first, second := park(), park()
	if got := kept(); len(got) != 2 {
		t.Fatalf("kept %v, want both waits", got)
	}
	e.cancelWork(domain.ID(first))
	third := park()
	if got := kept(); len(got) != 2 || !slices.Contains(got, second) || !slices.Contains(got, third) {
		t.Fatalf("kept %v, want only the two still waiting", got)
	}
}
