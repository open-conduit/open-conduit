package integration_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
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

// Another agent's comment that is queued as the reviewer's turn is launched
// isn't in its prompt. The reviewer approves and parks, and github.pr.merge
// counts the comment as unread, so the Work gets a turn for it: once it has
// taken that turn the PR merges (#1520).
func TestGitHubMergeAfterACommentReachesTheReviewerAsItsTurnStarts(t *testing.T) {
	e := newPullEnv(t)
	e.fake.SetMergeRules("main", githubtest.MergeRules{Approvals: 1})
	n, builder := e.claim("Header wobbles", "", "bug")
	pr := e.fake.OpenPull("fix(web): steady the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
	yes := true
	e.fake.SetMergeable(pr, &yes)
	e.sync()
	reviewer, ok := e.workFor(gh.PullRequestKey(pr))
	if !ok {
		t.Fatal("no Work for the PR")
	}
	b := e.start(builder.ID)

	// The turn is claimed, with its input, and the comment is accepted before
	// the executor has been given its prompt.
	r, err := e.scheduler.Claim(context.Background(), reviewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.must(b, gh.OpPRComment, "note", map[string]any{"number": pr, "body": "Rebased; nothing else changed."})
	e.finish(b, handoff("review"))
	e.sync()
	if r, err = e.scheduler.Launch(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	for _, in := range r.Request.Inputs {
		if in.Type == gh.TypeCommentAgent {
			t.Fatal("the comment was in the turn's prompt, so this tests nothing")
		}
	}

	e.fake.AddReview(pr, githubtest.User{Login: "bob", Type: "User"}, "APPROVED", "")
	e.must(r, gh.OpWait, "park", map[string]any{"reason": "approved; waiting for a push"})
	e.finish(r, handoff("done"))
	e.sync()
	e.publishTurns()
	m := e.start(e.request("merge-bot").ID)
	merge := func() error {
		_, err := e.call(m, gh.OpPRMerge, "", map[string]any{"number": pr, "head": "h1"})
		return err
	}
	refusedSaying(t, merge(), "work_active", "unread", gh.TypeCommentAgent)
	if got := e.work(reviewer.ID); got.State != domain.WorkReady {
		t.Fatalf("the reviewer is %v with %v unread, and nothing will wake it", got.State, e.unread(reviewer.ID))
	}

	// The turn it gets has the comment, and parks again with nothing unread.
	r = e.start(reviewer.ID)
	if !slices.ContainsFunc(r.Request.Inputs, func(in domain.Event) bool { return in.Type == gh.TypeCommentAgent }) {
		t.Fatalf("the turn wasn't given the comment: %+v", r.Request.Inputs)
	}
	e.must(r, gh.OpWait, "park-again", map[string]any{"reason": "still approved"})
	e.finish(r, handoff("done"))
	e.sync()
	e.publishTurns()
	if got := e.work(reviewer.ID); got.State != domain.WorkWaiting || len(e.unread(reviewer.ID)) != 0 {
		t.Fatalf("the reviewer is %v with %v unread, want parked with none", got.State, e.unread(reviewer.ID))
	}

	// One that comes once the turn has ended still holds the merge, until
	// each agent it reached has acted on it.
	late := e.start(e.request("another-agent").ID)
	e.must(late, gh.OpPRComment, "late", map[string]any{"number": pr, "body": "Wait, one more thing."})
	e.sync()
	e.finish(e.start(builder.ID), handoff("review"))
	refusedSaying(t, merge(), "work_active", "(Work "+string(reviewer.ID)+") has 2 unread input(s) ("+gh.TypeCommentAgent)
	r = e.start(reviewer.ID)
	e.must(r, gh.OpWait, "park-last", map[string]any{"reason": "still approved"})
	e.finish(r, handoff("done"))
	e.sync()
	if err := merge(); err != nil {
		t.Fatalf("merge: %v", err)
	}
}

// Work without an issue is woken by another agent's comment on the PR it
// opened, as an issue's agent is by one on its PR: whether the comment came
// too late for its turn or while it was parked. Its own never wakes it.
func TestGitHubPeerCommentWakesTheAgentThatOpenedThePR(t *testing.T) {
	for _, during := range []bool{true, false} {
		name := "while it is parked"
		if during {
			name = "as its turn starts"
		}
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			w := e.request("thread-pr")
			a := e.start(w.ID)
			out := e.must(a, gh.OpPRCreate, "c1", map[string]any{"title": "Fix the header", "body": "Centres the logo.", "head": "fix/header"})
			pr := int(out["number"].(float64))
			e.route()
			e.must(a, gh.OpPRComment, "mine", map[string]any{"number": pr, "body": "Ready for review."})
			peer := e.start(e.request("thread-reviewer").ID)
			comment := func() {
				e.must(peer, gh.OpPRComment, "peer", map[string]any{"number": pr, "body": "The logo is still off."})
				e.sync()
			}
			if during {
				comment()
			}
			e.must(a, gh.OpWait, "park", map[string]any{"until": e.clock.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339), "reason": "Waiting for a review."})
			e.finish(a, handoff("review"))
			e.sync()
			if !during {
				if got := e.work(w.ID); got.State != domain.WorkWaiting {
					t.Fatalf("its own comment woke it: %v %v", got.State, e.queued(w.ID))
				}
				comment()
			}
			if got := e.work(w.ID); got.State != domain.WorkReady || !contains(e.queued(w.ID), gh.TypeCommentAgent) {
				t.Fatalf("another agent's comment on its PR did not wake it: %v %v", got.State, e.queued(w.ID))
			}
		})
	}
}

// The pull request a thread's Work opened is its successor's once that Work
// has ended and the thread is taken up again, though the ended Work keeps the
// PR's key. A merge waits for the successor, and is woken by its handing back:
// by the turn itself, or, when the thread was taken up again while the merge
// was parked, by the refusal being judged again.
func TestGitHubMergeWaitsForTheWorkThatSucceedsThePRsOpener(t *testing.T) {
	setup := func(t *testing.T) (e *toolsEnv, pr int, second domain.Work) {
		e = newToolsEnv(t)
		first := e.request("thread-pr")
		a := e.start(first.ID)
		pr = int(e.must(a, gh.OpPRCreate, "c1", map[string]any{"title": "Fix the header", "body": "Centres the logo.", "head": "fix/header"})["number"].(float64))
		yes := true
		e.fake.SetMergeable(pr, &yes)
		e.finish(a, handoff("review"))
		e.sync()
		return e, pr, e.takenUpAgain(first, "1")
	}
	merge := func(e *toolsEnv, m runtime.Attempt, pr int) error {
		_, err := e.call(m, gh.OpPRMerge, "", map[string]any{"number": pr, "head": e.fake.Pull(pr).HeadSHA})
		return err
	}
	// parked is a merge refused for w's Work, waiting on what the refusal names.
	parked := func(t *testing.T, e *toolsEnv, pr int, w domain.Work) domain.Work {
		t.Helper()
		merger := e.request("merge-bot")
		m := e.start(merger.ID)
		item := "pr:" + string(ghScope) + "/" + itoa(pr)
		refusedSaying(t, merge(e, m, pr), "work_active", string(w.ID), `"`+item+`:review"`, `"`+item+`:done"`)
		e.must(m, gh.OpWait, "park", map[string]any{"conditions": []string{item + ":review", item + ":done"}, "reason": "the agent is at work"})
		e.finish(m, handoff("done"))
		e.publishTurns()
		return merger
	}
	judge := func(t *testing.T, e *toolsEnv) {
		t.Helper()
		if err := e.tools.WakeRefused(context.Background()); err != nil {
			t.Fatal(err)
		}
		e.route()
	}
	state := func(t *testing.T, e *toolsEnv, w domain.Work, want domain.WorkState, when string) {
		t.Helper()
		if got := e.work(w.ID).State; got != want {
			t.Fatalf("%s the merge is %s, want %s", when, got, want)
		}
	}

	t.Run("by its turn", func(t *testing.T) {
		e, pr, second := setup(t)
		a := e.start(second.ID)
		merger := parked(t, e, pr, second)
		judge(t, e)
		state(t, e, merger, domain.WorkWaiting, "while the successor works")
		e.finish(a, handoff("review"))
		e.publishTurns()
		state(t, e, merger, domain.WorkReady, "once the successor handed back")
		if err := merge(e, e.start(merger.ID), pr); err != nil {
			t.Fatalf("merge: %v", err)
		}
	})
	t.Run("taken up again during the wait", func(t *testing.T) {
		e, pr, second := setup(t)
		merger := parked(t, e, pr, second)
		third := e.takenUpAgain(second, "2")
		judge(t, e)
		state(t, e, merger, domain.WorkWaiting, "while the latest successor has input to read")
		e.finish(e.start(third.ID), handoff("review"))
		judge(t, e)
		state(t, e, merger, domain.WorkReady, "once the latest successor handed back")
		if err := merge(e, e.start(merger.ID), pr); err != nil {
			t.Fatalf("merge: %v", err)
		}
	})
}

// takenUpAgain cancels w, a thread's Work, and returns the Work the thread's
// next request starts to succeed it.
func (e *toolsEnv) takenUpAgain(w domain.Work, id string) domain.Work {
	e.t.Helper()
	e.cancelWork(w.ID)
	e.clock.Add(time.Minute)
	thread := domain.CorrelationKey{Source: "slack/T1", ExternalID: strings.ReplaceAll(w.CorrelationKeys[0].ExternalID, "/again", "")}
	at := e.clock.Now()
	if _, _, err := e.ingress.Accept(context.Background(), ghScope, domain.Event{ID: domain.ID("request-again-" + id), Type: "fixture.request", Source: "slack/T1",
		DeliveryID: "again-" + id, OccurredAt: at, ReceivedAt: at, CorrelationKey: &thread}); err != nil {
		e.t.Fatal(err)
	}
	e.route()
	next := e.work(w.ID + "/again")
	if next.State != domain.WorkReady {
		e.t.Fatalf("the thread's next request started no Work: %+v", next)
	}
	return next
}
