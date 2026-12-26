package integration_test

import (
	"cmp"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// queueEnv is a repository whose main has a merge queue, with a PR ready to
// land there.
func queueEnv(t *testing.T, e *toolsEnv) (pr int) {
	t.Helper()
	e.fake.SetMergeQueue("main", true)
	pr = e.fake.OpenPull("feat: a thing", "", "feature", "f1", ghAlice)
	e.fake.SetCheck("f1", "ci", "completed", "success")
	yes := true
	e.fake.SetMergeable(pr, &yes)
	return pr
}

// graphqlWrites are the mutations GitHub was sent that name what.
func (e *toolsEnv) graphqlWrites(what string) (n int) {
	for _, w := range e.fake.Writes() {
		if strings.Contains(string(w.Body), what) {
			n++
		}
	}
	return n
}

func (e *toolsEnv) merge(a runtime.Attempt, pr int, head string) (map[string]any, error) {
	e.t.Helper()
	out, err := e.call(a, gh.OpPRMerge, "", map[string]any{"number": pr, "head": head})
	if err != nil {
		return nil, err
	}
	return decodeMap(e.t, out), nil
}

// waitFor ends a, a turn of work, waiting for cond.
func (e *toolsEnv) waitFor(work domain.ID, a runtime.Attempt, cond string) {
	e.t.Helper()
	if err := e.tryWait(a, cond); err != nil {
		e.t.Fatalf("wait for %s: %v", cond, err)
	}
	e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("done")}})
	e.sync()
	if got := e.work(work); got.State != domain.WorkWaiting {
		e.t.Fatalf("not parked: %v (%v)", got.State, e.queued(got.ID))
	}
}

// On a branch with a merge queue github.pr.merge adds the PR to it, at the
// head the caller read, and says it is queued. Asked again it adds nothing.
// The Work that asked wakes when the queue merges the PR (#1614).
func TestGitHubMergeJoinsTheMergeQueue(t *testing.T) {
	for _, by := range []string{"webhook", "scan"} {
		t.Run(by, func(t *testing.T) {
			e := newToolsEnv(t)
			pr := queueEnv(t, e)
			w := e.request("merge-bot")
			a := e.start(w.ID)
			out, err := e.call(a, gh.OpPRMerge, "", map[string]any{"number": pr, "head": "f1", "method": "rebase"})
			if err != nil {
				t.Fatal(err)
			}
			got := decodeMap(t, out)
			if note, _ := got["note"].(string); got["state"] != "queued" || got["head"] != "f1" || got["position"] != 1.0 || !strings.Contains(note, "method has no effect") || !strings.Contains(note, "hasn't merged yet") {
				t.Fatalf("merge: %v", got)
			}
			if p := e.fake.Pull(pr); p.QueuedAt == nil || p.MergedAt != nil {
				t.Fatalf("the PR isn't queued: %+v", p)
			}
			if got, err = e.merge(a, pr, "f1"); err != nil || got["state"] != "queued" || !strings.Contains(got["note"].(string), "already in") {
				t.Fatalf("asked again: %v %v", got, err)
			}
			if n := e.graphqlWrites("enqueuePullRequest"); n != 1 {
				t.Fatalf("GitHub was asked to queue it %d times", n)
			}
			if q, _ := e.must(a, gh.OpPRView, "", map[string]any{"number": pr})["merge_queue"].(map[string]any); q["state"] != "queued" {
				t.Fatalf("view of a queued PR: %v", q)
			}

			e.waitFor(w.ID, a, "pr:"+itoa(pr)+":merged")
			e.fake.LandQueued(pr)
			if by == "webhook" {
				e.hook("pull_request", "left", e.fake.PullHook("dequeued", pr))
				e.hook("pull_request", "merged", e.fake.PullHook("closed", pr))
			} else {
				e.sync()
			}
			if got := e.wokeTo(w.ID); !strings.Contains(got, "PR #"+itoa(pr)+" was merged") {
				t.Fatalf("woke to %q", got)
			}
			if n := e.countType(gh.TypePullDequeued); n != 0 {
				t.Fatalf("a merge was also told as leaving the queue %d times", n)
			}
			a = e.start(w.ID)
			if got, err := e.merge(a, pr, "f1"); err != nil || got["state"] != "merged" {
				t.Fatalf("asked once it merged: %v %v", got, err)
			}
			if view := e.must(a, gh.OpPRView, "", map[string]any{"number": pr}); view["merge_queue"] != nil {
				t.Fatalf("view of a merged PR still tells of the queue: %v", view["merge_queue"])
			}
		})
	}
}

// A PR whose checks fail in the queue wakes the Work that queued it, which
// github.pr.view then tells GitHub's reason, and nothing says it merged. An
// agent that only waits for the merge, and an issue held for it, wait on: it
// may yet merge. Queued again, it is waited for afresh (#1614).
func TestGitHubLeavingTheMergeQueueWakesTheWorkThatQueued(t *testing.T) {
	for _, by := range []string{"webhook", "scan"} {
		t.Run(by, func(t *testing.T) {
			e := newToolsEnv(t)
			pr := queueEnv(t, e)
			cond := "pr:" + itoa(pr) + ":merged"
			w := e.request("merge-bot")
			a := e.start(w.ID)
			if _, err := e.merge(a, pr, "f1"); err != nil {
				t.Fatal(err)
			}
			e.waitFor(w.ID, a, cond)
			bystander := e.waitsOn(cond)
			_, held := e.heldClaim("After the thing", "<!-- waitFor: "+cond+" -->")
			if why := e.runHold(held.ID); why != "" {
				t.Fatalf("held issue released: %q", why)
			}

			e.fake.LeaveQueue(pr, "failed_checks")
			if by == "webhook" {
				e.hook("pull_request", "left", e.fake.PullHook("dequeued", pr))
			} else {
				e.sync()
			}
			if got := e.wokeTo(w.ID); !strings.Contains(got, "PR #"+itoa(pr)+" left the merge queue without merging") {
				t.Fatalf("woke to %q", got)
			}
			for name, x := range map[string]domain.ID{"an agent waiting for the merge": bystander.ID, "a held issue": held.ID} {
				if got := e.work(x); got.State != domain.WorkWaiting {
					t.Errorf("%s was woken: %v %v", name, got.State, e.queued(x))
				}
			}
			if n := e.countType(gh.TypePullMerged); n != 0 || e.fake.Pull(pr).MergedAt != nil {
				t.Fatalf("a PR that left the queue was told as merged %d times", n)
			}

			a = e.start(w.ID)
			view := e.must(a, gh.OpPRView, "", map[string]any{"number": pr})
			if q, _ := view["merge_queue"].(map[string]any); view["state"] != "open" || q["state"] != "left" || q["reason"] != "failed checks" {
				t.Fatalf("view: state %v, merge queue %v", view["state"], view["merge_queue"])
			}
			// It joins again: what came before is over, so the wait holds.
			if got, err := e.merge(a, pr, "f1"); err != nil || got["state"] != "queued" {
				t.Fatalf("queued again: %v %v", got, err)
			}
			e.waitFor(w.ID, a, cond)
			e.fake.LandQueued(pr)
			e.sync()
			for _, x := range []domain.ID{w.ID, bystander.ID, held.ID} {
				if got := e.work(x); got.State != domain.WorkReady {
					t.Errorf("%s did not hear of the merge: %v", x, got.State)
				}
			}
		})
	}
}

// A PR can leave the queue before the Work that queued it has got as far as
// waiting. The wait is refused saying so, rather than waiting for a merge
// that isn't coming; a Work that waits all the same does.
func TestGitHubLeavingTheMergeQueueBeforeTheWait(t *testing.T) {
	e := newToolsEnv(t)
	pr := queueEnv(t, e)
	cond := "pr:" + itoa(pr) + ":merged"
	w := e.request("merge-bot")
	a := e.start(w.ID)
	if _, err := e.merge(a, pr, "f1"); err != nil {
		t.Fatal(err)
	}
	e.fake.LeaveQueue(pr, "merge_conflict")
	e.hook("pull_request", "left", e.fake.PullHook("dequeued", pr))
	refusedSaying(t, e.tryWait(a, cond), "already_met", "left the merge queue without merging (merge conflict)")
	e.waitFor(w.ID, a, cond)
	e.fake.MergePull(pr)
	e.sync()
	if got := e.wokeTo(w.ID); !strings.Contains(got, "was merged") {
		t.Fatalf("woke to %q", got)
	}
}

// leaves takes a queued PR out of the queue as GitHub does, telling by webhook.
func (e *toolsEnv) leaves(pr int, reason string) {
	e.t.Helper()
	e.fake.LeaveQueue(pr, reason)
	e.hook("pull_request", "left-"+itoa(len(e.events())), e.fake.PullHook("dequeued", pr))
}

// lastWake is what the last wait of work ended on, "" while it waits.
func (e *toolsEnv) lastWake(work domain.ID) (text string) {
	e.t.Helper()
	e.read(func(tx storage.Tx) error {
		waits, err := tx.ListWaits(work)
		if err != nil || len(waits) == 0 {
			return err
		}
		last := slices.MaxFunc(waits, func(a, b domain.Wait) int { return cmp.Compare(a.AfterSequence, b.AfterSequence) })
		if last.WakeEventID == "" {
			return nil
		}
		wake, err := tx.Event(last.WakeEventID)
		text, _ = gh.RenderEvent(wake.Event, nil)
		return err
	})
	return text
}

// A Work hears once that a PR it queued has left. Told by the end of its wait,
// or as news of its own PR, it can then wait for someone else to land the PR.
func TestGitHubLeavingTheMergeQueueIsToldOnce(t *testing.T) {
	landsAfter := func(e *toolsEnv, w domain.ID, pr int) {
		e.t.Helper()
		e.waitFor(w, e.start(w), "pr:"+itoa(pr)+":merged")
		e.fake.MergePull(pr)
		e.sync()
		if got := e.lastWake(w); !strings.Contains(got, "merged") || strings.Contains(got, "without merging") {
			e.t.Fatalf("woke to %q", got)
		}
	}
	t.Run("by its wait", func(t *testing.T) {
		e := newToolsEnv(t)
		pr := queueEnv(t, e)
		w := e.request("merge-bot")
		a := e.start(w.ID)
		if _, err := e.merge(a, pr, "f1"); err != nil {
			t.Fatal(err)
		}
		e.waitFor(w.ID, a, "pr:"+itoa(pr)+":merged")
		e.leaves(pr, "failed_checks")
		if got := e.lastWake(w.ID); !strings.Contains(got, "left the merge queue") {
			t.Fatalf("woke to %q", got)
		}
		landsAfter(e, w.ID, pr)
	})
	// The news of its own PR reaches it whether it is waiting or in a turn.
	for _, during := range []string{"a wait", "a turn"} {
		t.Run("as news of its own PR during "+during, func(t *testing.T) {
			e := newToolsEnv(t)
			e.fake.SetMergeQueue("main", true)
			n, w := e.claim("Header wobbles", "", "bug")
			pr := e.fake.OpenPull("Steady the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
			yes := true
			e.fake.SetMergeable(pr, &yes)
			e.sync()
			a := e.start(w.ID)
			if got, err := e.merge(a, pr, "h1"); err != nil || got["state"] != "queued" {
				t.Fatalf("merge: %v %v", got, err)
			}
			if during == "a wait" {
				e.waitFor(w.ID, a, "issue:"+itoa(e.fake.OpenIssue("Another", "", ghAlice))+":closed")
				e.leaves(pr, "failed_checks")
			} else {
				e.leaves(pr, "failed_checks")
				if err := e.tryWait(a, "pr:"+itoa(pr)+":merged"); err != nil {
					t.Fatal(err)
				}
				e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("done")}})
				e.sync()
			}
			if got := e.lastWake(w.ID); !strings.Contains(got, "left the merge queue") {
				t.Fatalf("woke to %q (%v)", got, e.work(w.ID).State)
			}
			landsAfter(e, w.ID, pr)
		})
	}
}

// A Work whose turn is about something else when the PR leaves still hears of
// it: its next wait, whatever that is for, keeps the one for the merge, which
// ends at once.
func TestGitHubLeavingTheMergeQueueEndsAKeptWait(t *testing.T) {
	e := newToolsEnv(t)
	pr := queueEnv(t, e)
	n, w := e.claim("Land it", "", "bug")
	a := e.start(w.ID)
	if _, err := e.merge(a, pr, "f1"); err != nil {
		t.Fatal(err)
	}
	e.waitFor(w.ID, a, "pr:"+itoa(pr)+":merged")
	e.fake.AddComment(n, ghAlice, "How is it going?")
	e.sync()
	a = e.start(w.ID)
	e.leaves(pr, "failed_checks")
	if err := e.tryWait(a, "issue:"+itoa(e.fake.OpenIssue("Another", "", ghAlice))+":closed"); err != nil {
		t.Fatal(err)
	}
	e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("done")}})
	e.sync()
	if got := e.lastWake(w.ID); !strings.Contains(got, "PR #"+itoa(pr)+" left the merge queue without merging") {
		t.Fatalf("woke to %q (%v)", got, e.work(w.ID).State)
	}
}

// An issue is held for the merge itself, so the Work that queued the PR can
// hold one for it once the PR has left, and still hears that it left.
func TestGitHubHoldingAnIssueForAPullThatLeftTheMergeQueue(t *testing.T) {
	e := newToolsEnv(t)
	pr := queueEnv(t, e)
	cond := "pr:" + itoa(pr) + ":merged"
	_, w := e.claim("Land it", "", "bug")
	a := e.start(w.ID)
	if _, err := e.merge(a, pr, "f1"); err != nil {
		t.Fatal(err)
	}
	e.leaves(pr, "failed_checks")
	if _, err := e.call(a, gh.OpIssueCreate, "", map[string]any{"title": "After it", "body": "Then this.", "wait": []string{cond}}); err != nil {
		t.Fatalf("hold an issue for the merge: %v", err)
	}
	refusedSaying(t, e.tryWait(a, cond), "already_met", "left the merge queue without merging (failed checks)")
}

// The PR's own people hear that it left the queue with no wait on it, as they
// hear of its merge: the issue's agent and the PR's own (its reviewer).
func TestGitHubLeavingTheMergeQueueIsNewsOfThePull(t *testing.T) {
	e := newPullEnv(t)
	e.fake.SetMergeQueue("main", true)
	n, builder := e.claim("Header wobbles", "", "bug")
	pr := e.fake.OpenPull("Steady the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
	e.sync()
	reviewer, ok := e.workFor(gh.PullRequestKey(pr))
	if !ok {
		t.Fatal("no Work for the PR")
	}
	e.park(builder.ID)
	e.park(reviewer.ID)
	e.fake.QueuePull(pr)
	e.sync()
	for _, w := range []domain.ID{builder.ID, reviewer.ID} {
		if got := e.work(w); got.State != domain.WorkWaiting {
			t.Fatalf("joining the queue woke %s: %v", w, e.queued(w))
		}
	}
	e.fake.LeaveQueue(pr, "checks_timed_out")
	e.hook("pull_request", "left", e.fake.PullHook("dequeued", pr))
	for _, w := range []domain.ID{builder.ID, reviewer.ID} {
		if got := e.work(w); got.State != domain.WorkReady || !slices.Contains(e.queued(w), gh.TypePullDequeued) {
			t.Errorf("%s did not hear that it left: %v %v", w, got.State, e.queued(w))
		}
	}
	// The scan sees the same leaving, and tells nobody again.
	e.sync()
	if got := e.countType(gh.TypePullDequeued); got != 2 { // the PR's Event and its copy
		t.Fatalf("told %d times", got)
	}
}

// Everything github.pr.merge checks of a PR it checks before queueing it, and
// a refusal queues nothing.
func TestGitHubMergeQueueKeepsEveryCheck(t *testing.T) {
	e := newToolsEnv(t)
	e.fake.SetMergeQueue("main", true)
	e.fake.SetMergeRules("main", githubtest.MergeRules{Checks: []string{"ci"}})
	n, builder := e.claim("Header wobbles", "", "bug")
	pr := e.fake.OpenPull("Steady the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
	yes := true
	e.fake.SetMergeable(pr, &yes)
	e.sync()
	a := e.start(e.request("merge-bot").ID)
	b := e.start(builder.ID)
	refuses := func(head, code string, says ...string) {
		t.Helper()
		_, err := e.merge(a, pr, head)
		refusedSaying(t, err, code, says...)
	}
	refuses("stale", "head_moved")
	refuses("h1", "work_active", "working on a turn")
	e.finish(b, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("review")}})
	refuses("h1", "blocked", "reports the PR as blocked")
	if e.graphqlWrites("enqueuePullRequest") != 0 || e.fake.Pull(pr).QueuedAt != nil {
		t.Fatal("a refused merge reached the queue")
	}
	e.fake.SetCheck("h1", "ci", "completed", "success")
	if got, err := e.merge(a, pr, "h1"); err != nil || got["state"] != "queued" {
		t.Fatalf("merge: %v %v", got, err)
	}
}

// An identity the branch's rules don't bind could merge past the queue, so
// what lands doesn't go by it: the PR is queued like anyone's. Negative
// control: with no queue the same call merges, and asks for no queueing.
func TestGitHubBypassingConnectionStillQueues(t *testing.T) {
	for _, queue := range []bool{true, false} {
		e := newToolsEnv(t)
		pr := queueEnv(t, e)
		e.fake.SetMergeQueue("main", queue)
		e.fake.SetMergeRules("main", githubtest.MergeRules{Bypass: true})
		got, err := e.merge(e.start(e.request("merge-bot").ID), pr, "f1")
		if err != nil {
			t.Fatal(err)
		}
		p := e.fake.Pull(pr)
		if queue && (got["state"] != "queued" || p.MergedAt != nil || p.QueuedAt == nil) {
			t.Errorf("with a queue: %v, %+v", got, p)
		}
		if !queue && (got["state"] != "merged" || p.MergedAt == nil || e.graphqlWrites("enqueuePullRequest") != 0) {
			t.Errorf("with no queue: %v, %+v", got, p)
		}
	}
}

// A GitHub from before merge queues has none, so a PR merges there as ever.
func TestGitHubMergesWhereGitHubHasNoMergeQueues(t *testing.T) {
	e := newToolsEnv(t)
	pr := queueEnv(t, e)
	e.fake.SetMergeQueue("main", false)
	e.fake.WithoutMergeQueues()
	a := e.start(e.request("merge-bot").ID)
	if view := e.must(a, gh.OpPRView, "", map[string]any{"number": pr}); view["merge_queue"] != nil {
		t.Fatalf("view: %v", view["merge_queue"])
	}
	if got, err := e.merge(a, pr, "f1"); err != nil || got["state"] != "merged" {
		t.Fatalf("merge: %v %v", got, err)
	}
}

// When whether the branch has a queue can't be read, nothing merges: a direct
// merge might go past one. The PR still reads.
func TestGitHubMergeNeedsToKnowOfTheQueue(t *testing.T) {
	e := newToolsEnv(t)
	pr := queueEnv(t, e)
	e.fake.SetMergeRules("main", githubtest.MergeRules{Bypass: true})
	a := e.start(e.request("merge-bot").ID)
	e.fake.Answer("/graphql", 502)
	_, err := e.merge(a, pr, "f1")
	refused(t, err, "github_unavailable")
	if q, _ := e.must(a, gh.OpPRView, "", map[string]any{"number": pr})["merge_queue"].(map[string]any); q["state"] != "unknown" {
		t.Fatalf("view: %v", q)
	}
	if e.fake.Pull(pr).MergedAt != nil {
		t.Fatal("merged without knowing of the queue")
	}
}

// github.pr.dequeue stops a merge that hasn't happened: the PR stays open
// and out of the queue, whoever is working. It has nothing to do for a PR that
// isn't queued, and says when it is too late.
func TestGitHubDequeueStopsAMerge(t *testing.T) {
	e := newToolsEnv(t)
	pr := queueEnv(t, e)
	in := map[string]any{"number": pr}
	w := e.request("merge-bot")
	a := e.start(w.ID)
	if got := e.must(a, gh.OpPRDequeue, "", in); got["state"] != "not_queued" {
		t.Fatalf("a PR that isn't queued: %v", got)
	}
	if _, err := e.merge(a, pr, "f1"); err != nil {
		t.Fatal(err)
	}
	if got := e.must(a, gh.OpPRDequeue, "", in); got["state"] != "dequeued" {
		t.Fatalf("dequeue: %v", got)
	}
	if p := e.fake.Pull(pr); p.QueuedAt != nil || p.MergedAt != nil || e.fake.Issue(pr).State != "open" {
		t.Fatalf("the PR isn't out of the queue and open: %+v", p)
	}
	if got := e.must(a, gh.OpPRDequeue, "", in); got["state"] != "not_queued" || e.graphqlWrites("dequeuePullRequest") != 1 {
		t.Fatalf("dequeued again: %v", got)
	}
	// Its own wait for the merge isn't ended by what it did itself.
	e.waitFor(w.ID, a, "pr:"+itoa(pr)+":merged")

	// Someone else queues it, and another Work takes it out.
	e.fake.QueuePull(pr)
	other := e.start(e.request("supervisor").ID)
	if got := e.must(other, gh.OpPRDequeue, "", in); got["state"] != "dequeued" {
		t.Fatalf("another Work's dequeue: %v", got)
	}
	e.fake.QueuePull(pr)
	e.fake.LandQueued(pr)
	_, err := e.call(other, gh.OpPRDequeue, "", in)
	refusedSaying(t, err, "pull_request_closed", "already merged", "too late")
	_, err = e.call(other, gh.OpPRDequeue, "", map[string]any{})
	refused(t, err, "missing_field")
}

// Taking a PR out of the queue is granted on its own: a binding that may
// merge but isn't granted it is refused by the host.
func TestGitHubDequeueIsGrantedOnItsOwn(t *testing.T) {
	ops := append([]string{extension.ReadContext, extension.Emit, extension.Wait, extension.DeclareOutcome},
		slices.DeleteFunc(gh.Operations(), func(op string) bool { return op == gh.OpPRDequeue })...)
	doc, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{}, "connections": []any{},
		"scopes": []any{map[string]any{"id": ghScope, "name": ghRepo,
			"authorization": map[string]any{"connections": []string{}, "operations": ops, "read_scopes": []string{}},
			"bindings": []any{map[string]any{"name": "agent", "executor": "fixture", "requires": map[string]any{"toolbelt": "cli"},
				"operations": ops, "secret_names": []string{}, "config": map[string]any{}}},
			"routes":      []any{map[string]any{"name": "issues", "handler": "github", "binding": "agent", "active_policy": "queue", "config": map[string]any{}}},
			"secret_refs": map[string]any{}}}})
	e := newToolsEnvWith(t, string(doc))
	pr := queueEnv(t, e)
	_, w := e.claim("Land it", "", "bug")
	a := e.start(w.ID)
	if got, err := e.merge(a, pr, "f1"); err != nil || got["state"] != "queued" {
		t.Fatalf("merge: %v %v", got, err)
	}
	if _, err := e.call(a, gh.OpPRDequeue, "", map[string]any{"number": pr}); !errors.Is(err, extension.ErrUnauthorized) {
		t.Fatalf("an ungranted github.pr.dequeue: %v", err)
	}
	if e.fake.Pull(pr).QueuedAt == nil {
		t.Fatal("an ungranted call took the PR out of the queue")
	}
}

// A refusal for want of a permission names the permission: the one GitHub
// says it needs, else the ones the operation is known to need.
func TestGitHubMergeQueueRefusalNamesThePermission(t *testing.T) {
	for _, c := range []struct{ accepted, says string }{
		{"merge_queues=write", "GitHub says it needs Merge queues write"},
		{"", "it needs Pull requests write and Contents write"},
	} {
		e := newToolsEnv(t)
		pr := queueEnv(t, e)
		e.fake.SetAcceptedPermissions(c.accepted)
		e.fake.RefuseMergeQueue()
		a := e.start(e.request("merge-bot").ID)
		_, err := e.merge(a, pr, "f1")
		refusedSaying(t, err, "github_forbidden", "add PR #"+itoa(pr)+" to main's merge queue", c.says)
		e.fake.QueuePull(pr)
		_, err = e.call(a, gh.OpPRDequeue, "", map[string]any{"number": pr})
		refusedSaying(t, err, "github_forbidden", "take PR #"+itoa(pr)+" out of the merge queue", c.says)
	}
}

// A dry run says what it would do to the queue and does none of it.
func TestGitHubMergeQueueDryRun(t *testing.T) {
	e := newToolsEnv(t)
	e.mu.Lock()
	e.settings.Projection.DryRun = true
	e.mu.Unlock()
	pr := queueEnv(t, e)
	a := e.start(e.request("landing-dry").ID)
	got, err := e.merge(a, pr, "f1")
	if note, _ := got["note"].(string); err != nil || got["state"] != "dry_run" || !strings.Contains(note, "would add PR #"+itoa(pr)+" to main's merge queue at f1") {
		t.Fatalf("merge: %v %v", got, err)
	}
	e.fake.QueuePull(pr)
	if got := e.must(a, gh.OpPRDequeue, "", map[string]any{"number": pr}); got["state"] != "dry_run" {
		t.Fatalf("dequeue: %v", got)
	}
	if e.graphqlWrites("enqueuePullRequest")+e.graphqlWrites("dequeuePullRequest") != 0 {
		t.Fatal("a dry run wrote to the queue")
	}
}
