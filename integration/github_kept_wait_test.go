package integration_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	githubext "github.com/open-conduit/open-conduit/extensions/github/pkg"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// keptOccasions are the occasions a kept condition can be on: those a hold
// waits for the next of, and an issue closing and being reopened, whether or
// not a scan sees it closed.
func keptOccasions() map[string]occasion {
	all := occasions()
	closes := func(seen bool) func(e *toolsEnv) (string, func()) {
		return func(e *toolsEnv) (string, func()) {
			n := e.fake.OpenIssue("Wave 1", "", ghAlice, "backlog")
			e.sync()
			return "issue:" + itoa(n) + ":closed", func() {
				if seen {
					e.fake.CloseIssue(n, "completed")
					e.sync()
					e.fake.ReopenIssue(n)
				} else {
					e.reopenIssue(n)
				}
				e.sync()
				e.pass(time.Minute)
			}
		}
	}
	all["an issue closed and reopened"] = occasion{says: "to close. That has happened", set: closes(true)}
	all["an issue closed and reopened between scans"] = occasion{says: "to close. That has happened", set: closes(false)}
	return all
}

// interrupted wakes parked issue n with a comment and starts its agent's turn.
func (e *toolsEnv) interrupted(n int, w domain.Work) (again func(request string)) {
	e.t.Helper()
	e.fake.AddComment(n, ghAlice, "How is this going?")
	e.sync()
	if got := e.work(w.ID).State; got != domain.WorkReady {
		e.t.Fatalf("a comment left the agent %s", got)
	}
	return e.turn(w)
}

// turn starts the agent's next turn. again ends it waiting only until a time.
func (e *toolsEnv) turn(w domain.Work) (again func(request string)) {
	e.t.Helper()
	a := e.start(w.ID)
	return func(request string) {
		e.t.Helper()
		e.must(a, gh.OpWait, request, map[string]any{"until": e.later(), "reason": "Still waiting."})
		e.finish(a, handoff("done"))
		e.sync()
	}
}

// lastWoke is what ended Work's latest wait, "" while it waits.
func (e *toolsEnv) lastWoke(w domain.Work) (text string) {
	e.t.Helper()
	if e.work(w.ID).State == domain.WorkWaiting {
		return ""
	}
	e.read(func(tx storage.Tx) error {
		text = ""
		waits, err := tx.ListWaits(w.ID)
		if err != nil {
			return err
		}
		var last uint64
		for _, wt := range waits {
			wake, err := tx.Event(wt.WakeEventID)
			if err != nil {
				return err
			}
			if wake.Sequence > last {
				last = wake.Sequence
				text, _ = gh.RenderEvent(wake.Event, nil)
			}
		}
		return nil
	})
	return text
}

// What an agent waits for may happen while it answers something else. When it
// waits again, that still wakes it, though it doesn't name the condition
// (#1644). It wakes it once.
func TestGitHubKeptConditionCountsTheTurnBetween(t *testing.T) {
	for name, o := range keptOccasions() {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			cond, happen := o.set(e)
			happen()
			n, w := e.claim("Wave 2", "", "bug")
			e.park(w.ID, cond)

			again := e.interrupted(n, w)
			happen()
			again("second")
			if got := e.lastWoke(w); !strings.Contains(got, o.says) {
				t.Fatalf("woken by what happened in its turn: %q", got)
			}

			e.turn(w)("third")
			e.sync()
			e.parked(w, "having been told")
			happen()
			if got := e.lastWoke(w); !strings.Contains(got, o.says) {
				t.Fatalf("woken by the next one: %q", got)
			}
		})
	}
}

// An agent that what it waits for has woken isn't woken by it again when it
// waits again, however often. The next one wakes it, though it comes in the
// same turn.
func TestGitHubKeptConditionIsNotToldTwice(t *testing.T) {
	for name, o := range keptOccasions() {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			cond, happen := o.set(e)
			n, w := e.claim("Wave 2", "", "bug")
			e.park(w.ID, cond)
			happen()
			if got := e.lastWoke(w); !strings.Contains(got, o.says) {
				t.Fatalf("woken by the first: %q", got)
			}

			e.turn(w)("second")
			e.sync()
			e.parked(w, "having been told")
			e.interrupted(n, w)("third")
			e.sync()
			e.parked(w, "having been told and then interrupted")

			again := e.interrupted(n, w)
			happen()
			again("fourth")
			if got := e.lastWoke(w); !strings.Contains(got, o.says) {
				t.Fatalf("woken by one in its turn: %q", got)
			}
		})
	}
}

// One that happens in the very turn the last one started counts too.
func TestGitHubKeptConditionHearsTheNextInTheTurnOfTheLast(t *testing.T) {
	for _, name := range []string{"a turn on an issue", "a job's run", "a comment", "a push"} {
		t.Run(name, func(t *testing.T) {
			o := occasions()[name]
			e := newToolsEnv(t)
			cond, happen := o.set(e)
			_, w := e.claim("Wave 2", "", "bug")
			e.park(w.ID, cond)
			happen()
			again := e.turn(w)
			e.pass(time.Minute)
			happen()
			again("second")
			if got := e.lastWoke(w); !strings.Contains(got, o.says) {
				t.Fatalf("woken by the next one: %q", got)
			}
			e.turn(w)("third")
			e.sync()
			e.parked(w, "having been told of both")
		})
	}
}

// A comment too late for the turn ends the wait as it registers, before
// anything it waits for is looked at. What happened in that turn isn't lost.
func TestGitHubKeptConditionOutlastsAWaitThatEndsAtOnce(t *testing.T) {
	for name, o := range keptOccasions() {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			cond, happen := o.set(e)
			n, w := e.claim("Wave 2", "", "bug")
			e.park(w.ID, cond)
			again := e.interrupted(n, w)
			happen()
			e.fake.AddComment(n, ghAlice, "And another thing.")
			e.sync()
			again("second")
			if got := e.lastWoke(w); strings.Contains(got, o.says) || got == "" {
				t.Fatalf("the late comment should come first: %q", got)
			}
			e.turn(w)("third")
			if got := e.lastWoke(w); !strings.Contains(got, o.says) {
				t.Fatalf("woken by what happened two turns ago: %q", got)
			}
		})
	}
}

// A PR that merges or closes in the turn between ends what is kept of a wait on
// it, whichever part of it that was. The agent is told, and nothing is kept.
func TestGitHubKeptConditionOnAPRThatEnds(t *testing.T) {
	for on, says := range map[string]string{"merged": "was merged", "closed": "was merged", "pushed": "was merged, so it won't get new pushes", "checks": "was merged before its checks finished"} {
		for when, scanned := range map[string]bool{"recorded in the turn": true, "recorded later": false} {
			t.Run(on+" "+when, func(t *testing.T) {
				e := newToolsEnv(t)
				pr := e.fake.OpenPull("Feature", "", "feature", "h0", ghAlice)
				e.fake.SetCheck("h0", "test", "in_progress", "")
				e.sync()
				n, w := e.claim("Wave 2", "", "bug")
				e.park(w.ID, "pr:"+itoa(pr)+":"+on)
				again := e.interrupted(n, w)
				e.fake.MergePull(pr)
				if scanned {
					e.sync()
				}
				again("second")
				e.sync()
				if got := e.lastWoke(w); !strings.Contains(got, says) {
					t.Fatalf("woken by the merge: %q", got)
				}
				a := e.start(w.ID)
				if out := e.must(a, gh.OpWait, "third", map[string]any{"until": e.later(), "reason": "Paused."}); out["kept"] != nil {
					t.Fatalf("kept once the PR had ended: %v", out)
				}
				e.finish(a, handoff("done"))
				e.sync()
				e.parked(w, "having been told")
			})
		}
	}
}

// The checks of the head an agent waits on may finish twice in one turn. It is
// told the last result.
func TestGitHubKeptConditionIsToldTheLastResultOfTheChecks(t *testing.T) {
	e := newToolsEnv(t)
	pr := e.fake.OpenPull("Feature", "", "feature", "h0", ghAlice)
	e.fake.SetCheck("h0", "test", "in_progress", "")
	e.sync()
	n, w := e.claim("Wave 2", "", "bug")
	e.park(w.ID, "pr:"+itoa(pr)+":checks")
	again := e.interrupted(n, w)
	e.fake.SetCheck("h0", "test", "completed", "failure")
	e.sync()
	e.fake.RerunCheck("h0", "test")
	e.sync()
	e.fake.SetCheck("h0", "test", "completed", "success")
	e.sync()
	e.fake.PushPull(pr, "h1")
	e.sync()
	again("second")
	if got := e.lastWoke(w); !strings.Contains(got, "finished: passed") {
		t.Fatalf("woken by: %q", got)
	}
}

// An issue held for two things starts on the first. When the second happens in
// the agent's first turn, the wait that ends the turn hears of it, and not of
// the first again.
func TestGitHubKeptConditionOfAHold(t *testing.T) {
	for _, second := range []bool{true, false} {
		t.Run("the second happens: "+map[bool]string{true: "yes", false: "no"}[second], func(t *testing.T) {
			e := newToolsEnv(t)
			one, first := e.claim("Wave 1a", "", "bug")
			two, other := e.claim("Wave 1b", "", "bug")
			_, w := e.heldClaim("Wave 2", "<!-- waitFor: issue:"+itoa(one)+":review issue:"+itoa(two)+":review -->")
			if why := e.runHold(w.ID); why != "" {
				t.Fatalf("released early: %q", why)
			}
			e.ends(one, first.ID, "review")
			if why := e.runHold(w.ID); !strings.Contains(why, "the agent on #"+itoa(one)) {
				t.Fatalf("release: %q", why)
			}
			again := e.turn(w)
			if second {
				e.ends(two, other.ID, "review")
			}
			again("first")
			if !second {
				e.sync()
				e.parked(w, "with only what released it")
				return
			}
			if got := e.lastWoke(w); !strings.Contains(got, "the agent on #"+itoa(two)) {
				t.Fatalf("woken by: %q", got)
			}
		})
	}
}

// A condition a person gave the issue, which no wait of the agent's has been on
// yet, counts from when they gave it.
func TestGitHubKeptConditionAPersonSet(t *testing.T) {
	for name, o := range occasions() {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			cond, happen := o.set(e)
			happen()
			e.pass(time.Minute)
			n, w := e.claim("Wave 2", "", "bug")
			again := e.turn(w)
			e.fake.AddComment(n, ghAlice, "<!-- waitFor: "+cond+" -->")
			e.sync()
			e.pass(time.Minute)
			happen()
			again("first")
			for range 3 { // The comment itself may come first.
				if got := e.lastWoke(w); strings.Contains(got, o.says) {
					return
				}
				if e.work(w.ID).State == domain.WorkWaiting {
					break
				}
				e.turn(w)("later")
			}
			t.Fatalf("not woken by what happened after the comment: %q", e.lastWoke(w))
		})
	}
}

// A condition an agent names again counts from that call: it may have just
// asked the other agent for something, and its last report is no answer.
func TestGitHubConditionNamedAgainCountsFromTheCall(t *testing.T) {
	e := newToolsEnv(t)
	dep, agent := e.claim("Wave 1", "", "bug")
	cond := "issue:" + itoa(dep) + ":review"
	n, w := e.claim("Wave 2", "", "bug")
	e.park(w.ID, cond)
	e.fake.AddComment(n, ghAlice, "How is this going?")
	e.sync()
	a := e.start(w.ID)
	e.ends(dep, agent.ID, "review")
	e.must(a, gh.OpWait, "second", map[string]any{"conditions": []string{cond}, "reason": "Asked for a change."})
	e.finish(a, handoff("done"))
	e.sync()
	e.parked(w, "on the report before it asked")
	e.ends(dep, agent.ID, "review")
	if got := e.lastWoke(w); !strings.Contains(got, "ended a turn in review") {
		t.Fatalf("woken by: %q", got)
	}
}

// One turn's end is news of each PR its agent opened, on a key each. An agent
// waiting on two of them is woken by it once, and by the next turn again.
func TestGitHubKeptConditionHearsOneTurnOnTwoPRsOnce(t *testing.T) {
	e := newToolsEnv(t)
	author := e.request("thread-1")
	a := e.start(author.ID)
	var conds []string
	for _, head := range []string{"one", "two"} {
		pr := e.must(a, gh.OpPRCreate, head, map[string]any{"title": "Part " + head, "body": "Part.", "head": head})
		conds = append(conds, "pr:"+itoa(int(pr["number"].(float64)))+":review")
	}
	e.route()
	_, w := e.claim("Review both", "", "bug")
	e.park(w.ID, conds...)
	e.finish(a, handoff("review"))
	e.publishTurns()
	if got := e.lastWoke(w); !strings.Contains(got, "ended a turn in review") {
		t.Fatalf("woken by: %q", got)
	}
	again := e.turn(w)
	e.pass(time.Minute)
	again("second")
	e.sync()
	e.parked(w, "having been told of the turn")
}

// The record is kept, and what happened is read, through the store an extension
// has in its own process.
func TestGitHubKeptConditionOverTheProtocol(t *testing.T) {
	for name, o := range keptOccasions() {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			svc, err := extproc.NewService(githubext.Manifest(), extproc.Deps{Store: e.store, Now: e.clock.Now, Scopes: func() []domain.ID { return []domain.ID{ghScope} }})
			if err != nil {
				t.Fatal(err)
			}
			e.toolStore = storage.Retry(sdk.NewStore(pipeHandler(t, svc.Handle)), storage.DefaultRetry)
			e.compose()
			cond, happen := o.set(e)
			n, w := e.claim("Wave 2", "", "bug")
			e.park(w.ID, cond)
			again := e.interrupted(n, w)
			happen()
			again("second")
			if got := e.lastWoke(w); !strings.Contains(got, o.says) {
				t.Fatalf("woken by what happened in its turn: %q", got)
			}
			e.turn(w)("third")
			e.sync()
			e.parked(w, "having been told")
		})
	}
}

// However often an agent waits again, it is subscribed to each thing once.
func TestGitHubKeptConditionDoesNotGrow(t *testing.T) {
	e := newToolsEnv(t)
	dep, _ := e.claim("Wave 1", "", "bug")
	n, w := e.claim("Wave 2", "", "bug")
	e.park(w.ID, "issue:"+itoa(dep)+":review")
	kept := func() (size int) {
		e.read(func(tx storage.Tx) error {
			row, err := tx.Get("github.tools.waits", string(w.ID))
			size = len(row)
			return err
		})
		return size
	}
	e.interrupted(n, w)("once")
	first := kept()
	for _, request := range []string{"twice", "three times"} {
		e.interrupted(n, w)(request)
	}
	if got := kept(); got > first+8 { // The sequence may gain a digit.
		t.Fatalf("the record grew from %d bytes to %d", first, got)
	}
	e.cancelWork(w.ID)
	_, other := e.claim("Wave 3", "", "bug")
	e.park(other.ID, "issue:"+itoa(dep)+":review")
	e.read(func(tx storage.Tx) error {
		rows, err := tx.List("github.tools.waits", "")
		var ids []string
		for _, row := range rows {
			ids = append(ids, row.Key)
		}
		if err == nil && !slices.Equal(ids, []string{string(other.ID)}) {
			t.Fatalf("kept %v, want only the Work still waiting", ids)
		}
		return err
	})
}
