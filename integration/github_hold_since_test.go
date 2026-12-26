package integration_test

import (
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	gh "github.com/open-conduit/open-conduit/extensions/github"
)

// ends has the agent on issue n, whose Work is w, take a turn that ends in
// status.
func (e *toolsEnv) ends(n int, w domain.ID, status string) {
	e.t.Helper()
	e.fake.AddComment(n, ghAlice, "Go on")
	e.sync()
	e.finish(e.start(w), handoff(status))
	e.publishTurns()
}

// outage has the next hold attempt of held issue n find GitHub failing, as it
// reads what cond is on or, with nothing of GitHub's there, the issue itself.
func (e *toolsEnv) outage(n int, work domain.ID, cond string) {
	e.t.Helper()
	path := "issues/" + itoa(n)
	switch c, err := gh.ParseCond(cond); {
	case err != nil:
		e.t.Fatal(err)
	case c.Kind == gh.CondIssue:
		path = "issues/" + c.Ref
	case c.Kind == gh.CondPR:
		path = "pulls/" + c.Ref
	}
	e.fake.FailNext("/repos/"+ghRepo+"/"+path, 1)
	if got := e.tryHold(work); !strings.Contains(got, "GitHub couldn't be read, so it asks again at ") {
		e.t.Fatalf("attempt while GitHub fails: %q", got)
	}
}

// back ends the outage: the hold asks GitHub again and registers. It returns
// why the issue then starts, "" while it is still held.
func (e *toolsEnv) back(work domain.ID) string {
	e.t.Helper()
	e.pass(6 * time.Minute)
	if e.tick(0, work) != domain.WorkReady {
		e.t.Fatalf("GitHub isn't asked again: %v", e.work(work).State)
	}
	return e.registers(work)
}

// registers runs the hold attempt that registers what it waits for, and then
// the one that releases the issue when that has happened already.
func (e *toolsEnv) registers(work domain.ID) string {
	e.t.Helper()
	if why := e.runHold(work); why != "" {
		e.t.Fatalf("the hold didn't register: %q", why)
	}
	if e.work(work).State == domain.WorkWaiting {
		return ""
	}
	return e.runHold(work)
}

// occasion is something a hold can wait for the next of.
type occasion struct {
	// set makes what the hold is on and returns the condition, and what makes
	// it happen, which may be called again.
	set func(e *toolsEnv) (cond string, happen func())
	// says is what the released issue is told.
	says string
}

func occasions() map[string]occasion {
	pull := func(on string, happen func(e *toolsEnv, pr, nth int)) func(e *toolsEnv) (string, func()) {
		return func(e *toolsEnv) (string, func()) {
			pr, nth := e.fake.OpenPull("Feature", "", "feature", "h0", ghAlice), 0
			e.fake.SetCheck("h0", "test", "in_progress", "")
			e.sync()
			return "pr:" + itoa(pr) + ":" + on, func() {
				nth++
				happen(e, pr, nth)
				e.sync()
			}
		}
	}
	push := func(e *toolsEnv, pr, nth int) {
		head := "h" + itoa(nth)
		e.fake.PushPull(pr, head)
		e.fake.SetCheck(head, "test", "in_progress", "")
	}
	return map[string]occasion{
		"a turn on an issue": {says: "ended a turn in review", set: func(e *toolsEnv) (string, func()) {
			n, w := e.claim("Wave 1", "", "bug")
			return "issue:" + itoa(n) + ":review", func() { e.ends(n, w.ID, "review") }
		}},
		"a job's run": {says: "a run of the backup job ended: completed", set: func(e *toolsEnv) (string, func()) {
			e.withJobs("backup")
			var nth uint32
			return "job:backup", func() { nth++; e.endJobRun("backup", nth, domain.ExecutionCompleted) }
		}},
		"a comment": {says: "someone replied on PR", set: pull("commented", func(e *toolsEnv, pr, _ int) { e.fake.AddComment(pr, ghAlice, "Looks close") })},
		"a push":    {says: "got a new push", set: pull("pushed", push)},
		// The checks have finished once and run again by the time the hold
		// registers, so the head's checks are pending then.
		"checks that run again": {says: "finished: failed", set: pull("checks", func(e *toolsEnv, pr, _ int) {
			e.fake.SetCheck("h0", "test", "completed", "failure")
			e.sync()
			e.fake.SetCheck("h0", "test", "in_progress", "")
		})},
		"a push before the checks finish": {says: "got a new push before its checks finished", set: pull("checks", push)},
	}
}

// What a hold waits for counts from when its issue was opened, though GitHub
// can't be read until later (#1557). What happened before then doesn't, even
// when Open Conduit hears of the two together.
func TestGitHubHoldCountsWhatHappensInAnOutage(t *testing.T) {
	for name, o := range occasions() {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			cond, happen := o.set(e)
			happen()
			e.pass(time.Minute)
			n, held := e.heldClaim("Wave 2", "<!-- waitFor: "+cond+" -->")
			e.pass(time.Minute)

			e.outage(n, held.ID, cond)
			if why := e.back(held.ID); why != "" {
				t.Fatalf("what happened before the hold started the issue: %q", why)
			}
			happen()
			if why := e.runHold(held.ID); !strings.Contains(why, o.says) {
				t.Fatalf("release by what happens once the hold registers: %q", why)
			}

			n, held = e.heldClaim("Wave 3", "<!-- waitFor: "+cond+" -->")
			e.pass(time.Minute)
			e.outage(n, held.ID, cond)
			happen()
			if why := e.back(held.ID); !strings.Contains(why, o.says) {
				t.Fatalf("release by what happened in the outage: %q", why)
			}
		})
	}
}

// Nor is anything missed between a late, older version of the issue waking the
// hold and the hold registering again.
func TestGitHubHoldCountsWhatHappensWhileItIsWoken(t *testing.T) {
	for name, o := range occasions() {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			cond, happen := o.set(e)
			happen()
			e.pass(time.Minute)
			_, held := e.lateUnlabelled(cond)
			e.pass(time.Minute)
			happen()
			if why := e.registers(held.ID); !strings.Contains(why, o.says) {
				t.Fatalf("release: %q", why)
			}

			_, held = e.lateUnlabelled(cond)
			e.pass(time.Minute)
			if why := e.registers(held.ID); why != "" {
				t.Fatalf("what happened before the hold started the issue: %q", why)
			}
		})
	}
}

// A push Open Conduit hears of only after the hold is set, but made before it,
// is no news to the hold, whose checks are those of that head.
func TestGitHubHoldOnAPushHeardOfLate(t *testing.T) {
	for _, on := range []string{"pushed", "checks"} {
		t.Run(on, func(t *testing.T) {
			e := newToolsEnv(t)
			pr := e.fake.OpenPull("Feature", "", "feature", "h0", ghAlice)
			e.sync()
			late := e.fake.OpenIssue("Wave 2", "<!-- waitFor: pr:"+itoa(pr)+":"+on+" -->", ghAlice, "scheduled")
			opened := e.fake.IssuesHook("opened", late)
			e.fake.Advance(-10 * time.Second)
			e.fake.PushPull(pr, "h1")
			e.fake.SetCheck("h1", "test", "in_progress", "")
			e.fake.Advance(10 * time.Second)
			e.pass(time.Minute)
			e.hook("issues", "opened", opened)
			held, ok := e.workFor(gh.IssueKey(late, ""))
			if !ok {
				t.Fatal("not held")
			}
			if why := e.registers(held.ID); why != "" {
				t.Fatalf("a push from before the hold started the issue: %q", why)
			}
			e.fake.SetCheck("h1", "test", "completed", "success")
			if on == "pushed" {
				e.fake.PushPull(pr, "h2")
			}
			e.sync()
			if why := e.runHold(held.ID); !strings.Contains(why, map[string]string{"pushed": "got a new push", "checks": "finished: passed"}[on]) {
				t.Fatalf("release: %q", why)
			}
		})
	}
}

// A PR that ends during the outage ends a hold on its next push or its checks,
// as it would have had the hold registered. One that ended before the hold was
// set can't meet it.
func TestGitHubHoldOnAPRThatEndsInAnOutage(t *testing.T) {
	for on, says := range map[string]string{"pushed": "was merged, so it won't get new pushes", "checks": "was merged before its checks finished"} {
		t.Run(on, func(t *testing.T) {
			e := newToolsEnv(t)
			pr := e.fake.OpenPull("Feature", "", "feature", "h0", ghAlice)
			e.sync()
			cond := "pr:" + itoa(pr) + ":" + on
			marker := "<!-- waitFor: " + cond + " -->"
			n, held := e.heldClaim("Wave 2", marker)
			e.pass(time.Minute)
			e.outage(n, held.ID, cond)
			e.fake.MergePull(pr)
			e.sync()
			if why := e.back(held.ID); !strings.Contains(why, says) {
				t.Fatalf("release: %q", why)
			}
			_, after := e.heldClaim("Wave 3", marker)
			if why := e.runHold(after.ID); !strings.Contains(why, "which nothing here can tell has happened") || !strings.Contains(why, "is already merged") {
				t.Fatalf("release of a hold set after the merge: %q", why)
			}
		})
	}
}

// Without GitHub's record of the pushes, a hold is on the head the PR has when
// it registers, as an agent's wait is.
func TestGitHubHoldWithoutTheRecordOfPushes(t *testing.T) {
	e := newToolsEnv(t)
	e.fake.Answer("/repos/"+ghRepo+"/activity", 403)
	pr := e.fake.OpenPull("Feature", "", "feature", "h0", ghAlice)
	e.sync()
	_, held := e.heldClaim("Wave 2", "<!-- waitFor: pr:"+itoa(pr)+":pushed -->")
	e.pass(time.Minute)
	e.fake.PushPull(pr, "h1")
	e.sync()
	if why := e.registers(held.ID); why != "" {
		t.Fatalf("release: %q", why)
	}
	e.fake.PushPull(pr, "h2")
	e.sync()
	if why := e.runHold(held.ID); !strings.Contains(why, "got a new push") {
		t.Fatalf("release: %q", why)
	}
}

// A hold that was changed counts from the change, whether its marker is in the
// issue's body or a comment, and an edit that leaves the marker alone doesn't
// change it.
func TestGitHubHoldCountsFromItsLastChange(t *testing.T) {
	for where, w := range map[string]struct {
		change func(e *toolsEnv, n int, marker string) (reword func())
	}{
		"body": {func(e *toolsEnv, n int, marker string) func() {
			e.fake.DescribeIssue(n, marker)
			return func() { e.fake.DescribeIssue(n, "In other words\n\n"+marker) }
		}},
		"comment": {func(e *toolsEnv, n int, marker string) func() {
			id := e.fake.AddComment(n, ghAlice, marker)
			return func() { e.fake.EditComment(id, "In other words\n\n"+marker) }
		}},
		"edited comment": {func(e *toolsEnv, n int, marker string) func() {
			id := e.fake.AddComment(n, ghAlice, "I'll say what to wait for")
			e.sync()
			e.pass(time.Minute)
			e.fake.EditComment(id, marker)
			return func() { e.fake.EditComment(id, "In other words\n\n"+marker) }
		}},
	} {
		t.Run(where, func(t *testing.T) {
			e := newToolsEnv(t)
			first := e.fake.OpenIssue("Groundwork", "", ghAlice, "backlog")
			dep, agent := e.claim("Wave 1", "", "bug")
			marker := "<!-- waitFor: issue:" + itoa(dep) + ":review -->"
			hold := func() (int, domain.ID, func()) {
				cond := "issue:" + itoa(first) + ":closed"
				n, held := e.heldClaim("Wave 2", "<!-- waitFor: "+cond+" -->")
				e.pass(time.Minute)
				e.outage(n, held.ID, cond)
				e.ends(dep, agent.ID, "review")
				e.pass(time.Minute)
				reword := w.change(e, n, marker)
				e.sync()
				e.pass(time.Minute)
				return n, held.ID, reword
			}

			_, held, reword := hold()
			reword()
			e.sync()
			if why := e.back(held); why != "" {
				t.Fatalf("a turn from before the hold changed started the issue: %q", why)
			}

			_, held, reword = hold()
			e.ends(dep, agent.ID, "review")
			e.pass(time.Minute)
			reword()
			e.sync()
			if why := e.back(held); !strings.Contains(why, "ended a turn in review") {
				t.Fatalf("release: %q", why)
			}
		})
	}
}

// A hold on a PR's checks is told how its head stands. When the head's checks
// have finished more than once, that is the last result, not the first one
// recorded for it (#1590).
func TestGitHubHoldIsToldTheLastResultOfTheChecks(t *testing.T) {
	fails := func(e *toolsEnv) { e.fake.SetCheck("h0", "test", "completed", "failure"); e.sync() }
	passes := func(e *toolsEnv) { e.fake.SetCheck("h0", "test", "completed", "success"); e.sync() }
	reruns := func(e *toolsEnv) { e.fake.RerunCheck("h0", "test"); e.sync() }
	for name, c := range map[string]struct {
		// before is what happens to the checks before the hold is set, and
		// during while GitHub can't be read to register it.
		before, during []func(*toolsEnv)
		says           string
	}{
		"passed on a re-run": {before: []func(*toolsEnv){fails, reruns, passes}, says: "finished: passed"},
		"failed on a re-run": {before: []func(*toolsEnv){passes, reruns, fails}, says: "finished: failed"},
		"one result":         {before: []func(*toolsEnv){fails}, says: "finished: failed"},
		"passed on a re-run after the hold was set":  {before: []func(*toolsEnv){fails}, during: []func(*toolsEnv){reruns, passes}, says: "finished: passed"},
		"finished twice since the hold was set":      {during: []func(*toolsEnv){fails, reruns, passes}, says: "finished: passed"},
		"finished twice since, and running again":    {during: []func(*toolsEnv){fails, reruns, passes, reruns}, says: "finished: passed"},
		"finished twice since, then another push":    {during: []func(*toolsEnv){fails, reruns, passes, func(e *toolsEnv) { e.fake.PushPull(1, "h1"); e.sync() }}, says: "finished: passed"},
		"finished twice since, then the PR's merge":  {during: []func(*toolsEnv){fails, reruns, passes, func(e *toolsEnv) { e.fake.MergePull(1); e.sync() }}, says: "finished: passed"},
		"finished before the hold, and since pushed": {before: []func(*toolsEnv){fails}, during: []func(*toolsEnv){reruns, func(e *toolsEnv) { e.fake.PushPull(1, "h1"); e.sync() }}, says: "got a new push before its checks finished"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			if pr := e.fake.OpenPull("Feature", "", "feature", "h0", ghAlice); pr != 1 {
				t.Fatalf("the PR is #%d", pr)
			}
			e.fake.SetCheck("h0", "test", "in_progress", "")
			e.sync()
			for _, happens := range c.before {
				happens(e)
			}
			e.pass(time.Minute)
			cond := "pr:1:checks"
			n, held := e.heldClaim("Wave 2", "<!-- waitFor: "+cond+" -->")
			why := ""
			if c.during == nil {
				why = e.registers(held.ID)
			} else {
				e.pass(time.Minute)
				e.outage(n, held.ID, cond)
				for _, happens := range c.during {
					happens(e)
				}
				why = e.back(held.ID)
			}
			if !strings.Contains(why, "PR #1 "+c.says) {
				t.Fatalf("release: %q", why)
			}
		})
	}
}

// The same goes for a required check that reports late, once the head was said
// to be missing it.
func TestGitHubHoldIsToldOfARequiredCheckThatReportedLate(t *testing.T) {
	e := newToolsEnv(t)
	pr := e.fake.OpenPull("Feature", "", "feature", "h0", ghAlice)
	e.fake.RequireChecks("main", "test", "deploy")
	e.fake.SetCheck("h0", "test", "completed", "success")
	e.pass(11 * time.Minute)
	e.sync()
	if n := e.countType(gh.TypeChecksMissing); n != 1 {
		t.Fatalf("the missing check was recorded %d times", n)
	}
	e.fake.SetCheck("h0", "deploy", "completed", "success")
	e.sync()
	_, held := e.heldClaim("Wave 2", "<!-- waitFor: pr:"+itoa(pr)+":checks -->")
	if why := e.registers(held.ID); !strings.Contains(why, "finished: passed") {
		t.Fatalf("release: %q", why)
	}
}

// A hold may read a result from GitHub before Open Conduit has recorded it. The
// one recorded before it is out of date by then, so the hold waits for the
// record of the new one, or for what overtakes it.
func TestGitHubHoldOnAResultNotYetRecorded(t *testing.T) {
	for name, c := range map[string]struct {
		next func(*toolsEnv, int)
		says string
	}{
		"recorded next":     {func(*toolsEnv, int) {}, "finished: passed"},
		"pushed over first": {func(e *toolsEnv, pr int) { e.fake.PushPull(pr, "h1") }, "got a new push"},
		"merged first":      {func(e *toolsEnv, pr int) { e.fake.MergePull(pr) }, "was merged"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			pr := e.fake.OpenPull("Feature", "", "feature", "h0", ghAlice)
			e.fake.SetCheck("h0", "test", "completed", "failure")
			e.sync()
			_, held := e.heldClaim("Wave 2", "<!-- waitFor: pr:"+itoa(pr)+":checks -->")
			e.fake.RerunCheck("h0", "test")
			e.fake.SetCheck("h0", "test", "completed", "success")
			e.tryHold(held.ID)
			e.parked(held, "with only the earlier result recorded")
			c.next(e, pr)
			e.sync()
			if why := e.runHold(held.ID); !strings.Contains(why, c.says) {
				t.Fatalf("release: %q", why)
			}
		})
	}
}
