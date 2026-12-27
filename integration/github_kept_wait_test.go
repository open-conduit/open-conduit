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

// ending is how something an agent waits for ends, once.
type ending struct {
	on, says string
	open     func(e *toolsEnv) int
	end      func(e *toolsEnv, n int)
}

func endings() map[string]ending {
	pull := func(e *toolsEnv) int { return e.fake.OpenPull("Feature", "", "feature", "h0", ghAlice) }
	return map[string]ending{
		"an issue closes": {on: "issue:%d:closed", says: "to close. That has happened",
			open: func(e *toolsEnv) int { return e.fake.OpenIssue("Wave 1", "", ghAlice, "backlog") },
			end:  func(e *toolsEnv, n int) { e.fake.CloseIssue(n, "completed") }},
		"a PR merges": {on: "pr:%d:merged", says: "was merged", open: pull, end: func(e *toolsEnv, n int) { e.fake.MergePull(n) }},
		"a PR closes": {on: "pr:%d:closed", says: "was closed", open: pull, end: func(e *toolsEnv, n int) { e.fake.CloseIssue(n, "") }},
	}
}

// waitsAgain ends the agent's next turn, which between runs in, waiting only
// until a time, and returns the conditions the new wait keeps.
func (e *toolsEnv) waitsAgain(w domain.Work, request string, between func()) any {
	e.t.Helper()
	a := e.start(w.ID)
	between()
	out := e.must(a, gh.OpWait, request, map[string]any{"until": e.later(), "reason": "Paused."})
	e.finish(a, handoff("done"))
	e.sync()
	return out["kept"]
}

// An issue or a PR that is relabelled or edited after it closed is recorded
// again, still closed. An agent told of the close isn't woken by it again, and
// no longer waits for it, however the wait came to be on it (#1894).
func TestGitHubKeptConditionHearsAnEditedCloseOnce(t *testing.T) {
	for how, wait := range map[string]func(e *toolsEnv, cond string) (domain.Work, func(says string)){
		"its last wait named it": func(e *toolsEnv, cond string) (domain.Work, func(string)) {
			_, w := e.claim("Wave 2", "", "bug")
			e.park(w.ID, cond)
			return w, func(says string) {
				if got := e.lastWoke(w); !strings.Contains(got, says) {
					e.t.Fatalf("woken by: %q", got)
				}
			}
		},
		"an earlier wait did, and its time came first": func(e *toolsEnv, cond string) (domain.Work, func(string)) {
			_, w := e.claim("Wave 2", "", "bug")
			a := e.start(w.ID)
			e.must(a, gh.OpWait, "first", map[string]any{"conditions": []string{cond}, "until": e.clock.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339), "reason": "After wave 1."})
			e.finish(a, handoff("done"))
			e.sync()
			e.pass(31 * time.Minute)
			if got := e.tick(0, w.ID); got != domain.WorkReady {
				e.t.Fatalf("its time left the agent %s", got)
			}
			if kept := e.waitsAgain(w, "second", func() {}); !slices.Equal(kept.([]any), []any{cond}) {
				e.t.Fatalf("carried over: %v", kept)
			}
			e.parked(w, "with the condition carried over")
			return w, func(says string) {
				if got := e.lastWoke(w); !strings.Contains(got, says) {
					e.t.Fatalf("woken by: %q", got)
				}
			}
		},
		"its issue was opened with it": func(e *toolsEnv, cond string) (domain.Work, func(string)) {
			_, w := e.heldClaim("Wave 2", "<!-- waitFor: "+cond+" -->")
			if why := e.runHold(w.ID); why != "" {
				e.t.Fatalf("released early: %q", why)
			}
			return w, func(says string) {
				if why := e.runHold(w.ID); !strings.Contains(why, says) {
					e.t.Fatalf("release: %q", why)
				}
			}
		},
	} {
		for what, o := range endings() {
			t.Run(what+", "+how, func(t *testing.T) {
				e := newToolsEnv(t)
				n := o.open(e)
				e.sync()
				w, told := wait(e, strings.ReplaceAll(o.on, "%d", itoa(n)))
				o.end(e, n)
				e.sync()
				told(o.says)

				e.pass(time.Minute)
				if kept := e.waitsAgain(w, "again", func() {
					e.fake.SetLabels(n, "shipped")
					e.sync()
					e.fake.DescribeIssue(n, "Shipped in 1.2.")
					e.sync()
				}); kept != nil {
					t.Errorf("kept once it had happened and the agent knew: %v", kept)
				}
				e.parked(w, "having been told")
				e.fake.SetLabels(n, "shipped", "announced")
				e.sync()
				e.parked(w, "having been told, after another edit")
			})
		}
	}
}

// Closing again once reopened is news, though: whether it is reopened in the
// turn and closes later, or does both in the turn, and though an edit of what
// closed first is heard of only after the second close.
func TestGitHubKeptConditionHearsTheNextClose(t *testing.T) {
	for what, o := range endings() {
		if what == "a PR merges" {
			continue // for good
		}
		t.Run(what, func(t *testing.T) {
			e := newToolsEnv(t)
			n := o.open(e)
			e.sync()
			cond := strings.ReplaceAll(o.on, "%d", itoa(n))
			_, w := e.claim("Wave 2", "", "bug")
			e.park(w.ID, cond)
			o.end(e, n)
			e.sync()

			kept := e.waitsAgain(w, "second", func() {
				e.fake.SetLabels(n, "shipped")
				e.sync()
				e.pass(time.Minute)
				e.fake.ReopenIssue(n)
				e.sync()
			})
			if got, _ := kept.([]any); !slices.Equal(got, []any{cond}) {
				t.Fatalf("kept while it is open again: %v", kept)
			}
			e.parked(w, "with only the first close, which it was told of")
			e.pass(time.Minute)
			o.end(e, n)
			e.sync()
			if got := e.lastWoke(w); !strings.Contains(got, o.says) {
				t.Fatalf("woken by the second close: %q", got)
			}

			e.waitsAgain(w, "third", func() {
				e.fake.SetLabels(n, "reverted")
				late := e.fake.IssuesHook("labeled", n)
				event := "issues"
				if what != "an issue closes" {
					late, event = e.fake.PullHook("labeled", n), "pull_request"
				}
				e.pass(time.Minute)
				e.fake.ReopenIssue(n)
				e.sync()
				e.pass(time.Minute)
				o.end(e, n)
				e.sync()
				e.hook(event, "late", late)
			})
			if got := e.lastWoke(w); !strings.Contains(got, o.says) {
				t.Fatalf("woken by the third close, in its turn: %q", got)
			}
			if kept := e.waitsAgain(w, "fourth", func() {}); kept != nil {
				t.Fatalf("kept once it had been told of all three: %v", kept)
			}
			e.parked(w, "having been told of all three")
		})
	}
}

// A PR edited after a push is recorded again, on the same head. An agent told
// of the push, which ended its wait for the checks, waits for those of the
// head there is now.
func TestGitHubKeptConditionHearsAnEditedPushOnce(t *testing.T) {
	e := newToolsEnv(t)
	pr := e.fake.OpenPull("Feature", "", "feature", "h0", ghAlice)
	e.fake.SetCheck("h0", "test", "in_progress", "")
	e.sync()
	push := func(head string) {
		e.fake.PushPull(pr, head)
		e.fake.SetCheck(head, "test", "in_progress", "")
		e.sync()
	}
	_, w := e.claim("Wave 2", "", "bug")
	e.park(w.ID, "pr:"+itoa(pr)+":checks")
	push("h1")
	if got := e.lastWoke(w); !strings.Contains(got, "got a new push before its checks finished") {
		t.Fatalf("woken by: %q", got)
	}
	e.waitsAgain(w, "second", func() {
		e.fake.DescribePull(pr, "Now with tests.")
		e.sync()
		push("h2")
	})
	e.parked(w, "having been told of the push that was then edited")
	e.fake.SetCheck("h2", "test", "completed", "success")
	e.sync()
	if got := e.lastWoke(w); !strings.Contains(got, "finished: passed") {
		t.Fatalf("woken by: %q", got)
	}
}
