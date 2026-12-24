package integration_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

func handoff(status string) *extension.Result {
	return &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData(status)}}
}

// approvedWhileChecksRun is a PR with no issue whose reviewer approved it
// while its check was running, then parked with github.wait, ignoring what
// ignore names. The PR needs the approval and the check to merge.
func approvedWhileChecksRun(t *testing.T, ignore ...string) (e *toolsEnv, pr int, reviewer domain.Work) {
	t.Helper()
	e = newPullEnv(t)
	e.fake.SetMergeRules("main", githubtest.MergeRules{Approvals: 1, Checks: []string{"ci"}})
	pr = e.fake.OpenPull("feat: a thing", "", "feature", "h1", ghAlice)
	yes := true
	e.fake.SetMergeable(pr, &yes)
	e.fake.SetCheck("h1", "ci", "in_progress", "")
	e.sync()
	reviewer, ok := e.workFor(gh.PullRequestKey(pr))
	if !ok {
		t.Fatal("no Work for the PR")
	}
	r := e.start(reviewer.ID)
	e.fake.AddReview(pr, githubtest.User{Login: "bob", Type: "User"}, "APPROVED", "")
	in := map[string]any{"reason": "approved; waiting for a push"}
	if len(ignore) > 0 {
		in["ignore"] = ignore
	}
	e.must(r, gh.OpWait, "park", in)
	e.finish(r, handoff("done"))
	e.publishTurns()
	if got := e.work(reviewer.ID); got.State != domain.WorkWaiting {
		t.Fatalf("the reviewer didn't park: %v", got.State)
	}
	return e, pr, reviewer
}

func (e *toolsEnv) finishCheck(conclusion string) {
	e.t.Helper()
	e.clock.Add(time.Minute)
	e.fake.SetCheck("h1", "ci", "completed", conclusion)
	e.sync()
}

func (e *toolsEnv) unread(work domain.ID) (types []string) {
	e.read(func(tx storage.Tx) error {
		types = nil
		in, err := runtime.UnreadInputsInTx(tx, work)
		for _, q := range in {
			types = append(types, q.Type)
		}
		return err
	})
	return types
}

// A reviewer that approves while the checks run and won't be woken by them
// never takes a turn on their passing, so that doesn't hold the merge (#1262).
func TestGitHubMergeAfterChecksPassOnAParkedReviewer(t *testing.T) {
	e, pr, reviewer := approvedWhileChecksRun(t, "checks", "conflicts")
	e.finishCheck("success")
	if got := e.unread(reviewer.ID); len(got) != 1 || got[0] != gh.TypeChecksPassed || e.work(reviewer.ID).State != domain.WorkWaiting {
		t.Fatalf("the parked reviewer's unread input: %v (%v)", got, e.work(reviewer.ID).State)
	}
	m := e.start(e.request("merge-bot").ID)
	out, err := e.call(m, gh.OpPRMerge, "", map[string]any{"number": pr, "head": "h1"})
	if err != nil || decodeMap(t, out)["state"] != "merged" {
		t.Fatalf("merge: %v %v", out, err)
	}
	var turns int
	e.read(func(tx storage.Tx) error {
		xs, err := tx.ListExecutions(reviewer.ID)
		turns = len(xs)
		return err
	})
	if turns != 1 {
		t.Fatalf("the reviewer took %d turns, want 1", turns)
	}
}

// What an agent may act on still holds the merge: a person's comment
// whatever its wait ignores, and failed checks when its wait doesn't leave
// them out. Failed checks it does leave out are GitHub's rules to hold.
func TestGitHubMergeStillHeldByWhatAnAgentMayActOn(t *testing.T) {
	merge := func(e *toolsEnv, pr int) error {
		_, err := e.call(e.start(e.request("merge-bot").ID), gh.OpPRMerge, "", map[string]any{"number": pr, "head": "h1"})
		return err
	}
	t.Run("a person's comment", func(t *testing.T) {
		e, pr, _ := approvedWhileChecksRun(t, "checks", "conflicts")
		e.finishCheck("success")
		e.fake.AddComment(pr, ghAlice, "Hold on, one more thing.")
		e.sync()
		refusedSaying(t, merge(e, pr), "work_active", "unread", gh.TypeCommentHuman)
	})
	t.Run("failed checks that wake it", func(t *testing.T) {
		e, pr, _ := approvedWhileChecksRun(t)
		e.finishCheck("failure")
		refusedSaying(t, merge(e, pr), "work_active", "unread", gh.TypeChecksFailed)
	})
	t.Run("failed checks it ignores", func(t *testing.T) {
		e, pr, _ := approvedWhileChecksRun(t, "checks")
		e.finishCheck("failure")
		refused(t, merge(e, pr), "blocked")
	})
}

// A merge bot refused by an earlier release over the reviewer's unread
// passing checks is parked on a turn that won't come. It is woken once, with
// no turn from the reviewer, and merges (#1262).
func TestGitHubMergeStuckBeforeTheUpgradeIsWoken(t *testing.T) {
	const busy = "github.tools.busy"
	e, pr, _ := approvedWhileChecksRun(t, "checks", "conflicts")
	e.finishCheck("success")
	e.clock.Add(time.Minute)
	merger := e.request("merge-bot")
	m := e.start(merger.ID)
	item := "pr:" + string(ghScope) + "/" + itoa(pr)
	// The refusal, as 7.14.0 recorded it.
	record := func(trigger domain.ID) {
		data, _ := json.Marshal(map[string]any{"execution": m.Lease.ExecutionID, "trigger": trigger, "seen": map[string]time.Time{item: e.clock.Now()}})
		e.read(func(tx storage.Tx) error { return tx.Put(busy, string(merger.ID), data) })
	}
	var trigger domain.ID
	e.read(func(tx storage.Tx) error {
		x, err := tx.Execution(m.Lease.ExecutionID)
		trigger = x.TriggerID
		return err
	})
	record(trigger)
	e.must(m, gh.OpWait, "park", map[string]any{"conditions": []string{item + ":review", item + ":done"}, "reason": "the reviewer has unread input"})
	e.finish(m, handoff("done"))
	record(trigger)
	e.publishTurns()
	if got := e.work(merger.ID); got.State != domain.WorkWaiting {
		t.Fatalf("the merge bot isn't stuck: %v", got.State)
	}
	wake := func() {
		t.Helper()
		if err := e.tools.WakeRefused(context.Background()); err != nil {
			t.Fatal(err)
		}
		e.route()
	}

	if wake(); e.work(merger.ID).State != domain.WorkReady {
		t.Fatalf("not woken though the reviewer has handed back: %v", e.work(merger.ID).State)
	}
	if wake(); e.countType(gh.TypeDependencyMet) != 1 {
		t.Fatalf("woken %d times", e.countType(gh.TypeDependencyMet))
	}
	m = e.start(merger.ID)
	out, err := e.call(m, gh.OpPRMerge, "", map[string]any{"number": pr, "head": "h1"})
	if err != nil || decodeMap(t, out)["state"] != "merged" {
		t.Fatalf("merge: %v %v", out, err)
	}
}

// A refused merge stays parked while the agent it waits on has a comment to
// read, and is woken when that agent's Work ends with no turn to wait for.
func TestGitHubRefusedMergeWakesWhenTheAgentsWorkEnds(t *testing.T) {
	e, pr, reviewer := approvedWhileChecksRun(t, "checks", "conflicts")
	e.fake.AddComment(pr, ghAlice, "Is this the right name?")
	e.sync()
	e.clock.Add(time.Minute) // past the reviewer's turn, which the wait mustn't count
	merger := e.request("merge-bot")
	m := e.start(merger.ID)
	_, err := e.call(m, gh.OpPRMerge, "", map[string]any{"number": pr, "head": "h1"})
	refused(t, err, "work_active")
	done := "pr:" + string(ghScope) + "/" + itoa(pr) + ":done"
	e.must(m, gh.OpWait, "park", map[string]any{"conditions": []string{done}, "reason": "the reviewer has a comment to read"})
	e.finish(m, handoff("done"))
	if err := e.tools.WakeRefused(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.publishTurns()
	if got := e.work(merger.ID); got.State != domain.WorkWaiting {
		t.Fatalf("woken while the reviewer has a comment to read: %v", got.State)
	}

	e.read(func(tx storage.Tx) error {
		w, err := tx.Work(reviewer.ID)
		if err != nil {
			return err
		}
		w.State = domain.WorkCancelled
		return tx.PutWork(w, w.Revision)
	})
	if err := e.tools.WakeRefused(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.route()
	if got := e.work(merger.ID); got.State != domain.WorkReady {
		t.Fatalf("not woken when the reviewer's Work ended: %v", got.State)
	}
}

// A refused merge that waits for something else isn't woken by the agent it
// was refused for handing back.
func TestGitHubRefusedMergeWaitingForSomethingElseStaysParked(t *testing.T) {
	e, pr, reviewer := approvedWhileChecksRun(t, "checks", "conflicts")
	e.fake.AddComment(pr, ghAlice, "Is this the right name?")
	e.sync()
	e.clock.Add(time.Minute) // past the reviewer's turn, which the wait mustn't count
	merger := e.request("merge-bot")
	m := e.start(merger.ID)
	_, err := e.call(m, gh.OpPRMerge, "", map[string]any{"number": pr, "head": "h1"})
	refused(t, err, "work_active")
	e.must(m, gh.OpWait, "park", map[string]any{"conditions": []string{"pr:" + string(ghScope) + "/" + itoa(pr) + ":pushed"}, "reason": "waiting for a push"})
	e.finish(m, handoff("done"))
	e.finish(e.start(reviewer.ID), handoff("done"))
	if err := e.tools.WakeRefused(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.publishTurns()
	if got := e.work(merger.ID); got.State != domain.WorkWaiting {
		t.Fatalf("woken by a hand-back it didn't wait for: %v", got.State)
	}
}
