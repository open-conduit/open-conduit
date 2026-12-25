package integration_test

import (
	"context"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// cancelWork cancels Work as an operator does.
func (e *toolsEnv) cancelWork(id domain.ID) domain.Work {
	e.t.Helper()
	control, err := runtime.NewControl(e.store, e.clock.Now, e.router, e.scheduler, runtime.CausalLimits{})
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := control.CancelWork(context.Background(), id, e.work(id).Revision, "went the wrong way", "cancel/"+string(id)); err != nil {
		e.t.Fatal(err)
	}
	w := e.work(id)
	if w.State != domain.WorkCancelled {
		e.t.Fatalf("cancelled Work is %s", w.State)
	}
	return w
}

// claimAgain claims n by hand and returns the Work that owns key, which must
// be new.
func (e *toolsEnv) claimAgain(n int, key string) domain.Work {
	e.t.Helper()
	if _, ok := e.workFor(key); ok {
		e.t.Fatalf("%s has Work before the claim", key)
	}
	if _, err := e.claimAction(n, "claim/"+key); err != nil {
		e.t.Fatalf("claim of #%d: %v", n, err)
	}
	w, ok := e.workFor(key)
	if !ok || w.State != domain.WorkReady {
		e.t.Fatalf("the claim of #%d started no Work on %s: %+v", n, key, w)
	}
	return w
}

func (e *toolsEnv) later() string {
	return e.clock.Now().Add(90 * 24 * time.Hour).UTC().Format("2006-01-02T15:04Z")
}

// An issue whose Work was cancelled is claimed again by hand, and once more
// after that Work completes. While any Work on it is alive the claim is
// refused, naming it. The new Work has the issue to itself: its news and its
// labels, and nothing the cancelled Work was waiting for.
func TestGitHubIssueClaimedAgainAfterItsWorkEnds(t *testing.T) {
	e := newToolsEnv(t)
	dep, _ := e.claim("Schema", "", "bug")
	n, first := e.claim("Header wobbles", "", "bug")
	refusedFor := func(w domain.Work, key string) {
		t.Helper()
		before := e.countType(gh.TypeClaimRequested)
		_, err := e.claimAction(n, key)
		refusedSaying(t, err, "already_claimed", string(w.ID), string(e.work(w.ID).State), "work get "+string(w.ID), "work cancel "+string(w.ID))
		if e.countType(gh.TypeClaimRequested) != before {
			t.Fatal("a refused claim left an Event")
		}
	}

	// Ready, running, waiting and held by an operator are all alive.
	refusedFor(first, "ready")
	a := e.start(first.ID)
	refusedFor(first, "running")
	e.must(a, gh.OpWait, "park", map[string]any{"conditions": []string{"issue:" + itoa(dep) + ":closed"}, "until": e.later(), "reason": "After the schema."})
	e.finish(a, handoff("done"))
	e.sync()
	if got := e.work(first.ID); got.State != domain.WorkWaiting {
		t.Fatalf("not parked: %v", got.State)
	}
	refusedFor(first, "waiting")
	control, err := runtime.NewControl(e.store, e.clock.Now, e.router, e.scheduler, runtime.CausalLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := control.HoldWork(context.Background(), first.ID, e.work(first.ID).Revision, "let me look", "hold"); err != nil {
		t.Fatal(err)
	}
	refusedFor(first, "held")

	ended := e.cancelWork(first.ID)
	key := gh.IssueKey(n, "")
	second := e.claimAgain(n, key+"/claim/2")
	if second.ID == first.ID || second.Kind != gh.WorkKind || second.Route != "issues" || second.Display == nil || second.Display.Title != "Header wobbles" {
		t.Fatalf("the new Work: %+v", second)
	}
	refusedFor(second, "second")
	if got := e.queued(second.ID); !reflect.DeepEqual(got, []string{gh.TypeClaimRequested}) {
		t.Fatalf("the new Work starts with %v", got)
	}

	// Its agent works on the issue, and waits only for what it asks for. The
	// wait the first one left on the issue would have ended this one.
	b := e.start(second.ID)
	if ctx := e.must(b, gh.OpContext, "context", map[string]any{}); ctx["issue"] != float64(n) {
		t.Fatalf("context: %v", ctx)
	}
	if out := e.must(b, gh.OpWait, "park", map[string]any{"until": e.later(), "reason": "Paused."}); out["kept"] != nil {
		t.Fatalf("the new Work took over the old one's wait: %v", out)
	}
	e.finish(b, handoff("done"))
	e.fake.CloseIssue(dep, "completed")
	e.sync()
	if got := e.work(second.ID); got.State != domain.WorkWaiting {
		t.Fatalf("what the cancelled Work waited for woke the new one: %v %v", got.State, e.queued(second.ID))
	}

	// Its own waits are its own to keep.
	pr := e.fake.OpenPull("Logo", "", "elsewhere", "s1", ghAlice)
	e.fake.AddComment(n, ghAlice, "Any news?")
	e.sync()
	if got := e.work(second.ID); got.State != domain.WorkReady || !contains(e.queued(second.ID), gh.TypeCommentHuman) {
		t.Fatalf("a comment did not wake the new Work: %v %v", got.State, e.queued(second.ID))
	}
	b = e.start(second.ID)
	e.must(b, gh.OpWait, "park-2", map[string]any{"conditions": []string{"pr:" + itoa(pr) + ":merged"}, "reason": "After the logo."})
	e.finish(b, handoff("done"))
	e.fake.AddComment(n, ghAlice, "And now?")
	e.sync()
	b = e.start(second.ID)
	out := e.must(b, gh.OpWait, "park-3", map[string]any{"until": e.later(), "reason": "Paused again."})
	if kept, _ := out["kept"].([]any); len(kept) != 1 || kept[0] != "pr:"+itoa(pr)+":merged" {
		t.Fatalf("the new Work lost its own wait: %v", out)
	}
	e.finish(b, handoff("done"))
	e.sync()

	// Another agent's comment on the issue wakes it as well.
	peer := e.request("thread")
	p := e.start(peer.ID)
	e.must(p, gh.OpIssueComment, "release", map[string]any{"number": n, "body": "The logo is in."})
	e.sync()
	if got := e.work(second.ID); got.State != domain.WorkReady {
		t.Fatalf("another agent's comment did not wake the new Work: %v", got.State)
	}
	e.converge()
	if labels := e.fake.Labels(n); !contains(labels, "agent-in-progress") {
		t.Fatalf("labels: %v", labels)
	}

	// The cancelled Work heard none of it and is as it was.
	if got := e.work(first.ID); !reflect.DeepEqual(got, ended) {
		t.Fatalf("the cancelled Work changed: %+v, was %+v", got, ended)
	}

	b = e.start(second.ID)
	e.finish(b, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Data: statusData("finished")}})
	if got := e.work(second.ID); got.State != domain.WorkCompleted {
		t.Fatalf("not finished: %v", got.State)
	}
	third := e.claimAgain(n, key+"/claim/3")
	e.fake.AddComment(n, ghAlice, "Once more, please.")
	e.sync()
	if got := e.queued(third.ID); !reflect.DeepEqual(got, []string{gh.TypeClaimRequested, gh.TypeCommentHuman}) {
		t.Fatalf("the third Work's input: %v", got)
	}
}

// A held issue whose Work was cancelled starts at once when it is claimed by
// hand, and its agent isn't held to what the issue was opened to wait for.
func TestGitHubHeldIssueClaimedAgainIsNotHeld(t *testing.T) {
	e := newToolsEnv(t)
	dep, _ := e.claim("Schema", "", "bug")
	n, held := e.heldClaim("Wave 2", "After the schema.\n\n<!-- waitFor: issue:"+itoa(dep)+":closed -->")
	if why := e.runHold(held.ID); why != "" {
		t.Fatalf("released early: %q", why)
	}
	_, err := e.claimAction(n, "held")
	refusedSaying(t, err, "already_claimed", string(held.ID), "waiting")
	e.cancelWork(held.ID)
	w := e.claimAgain(n, gh.IssueKey(n, "")+"/claim/2")
	if w.Kind != gh.WorkKind || w.Route != "issues" {
		t.Fatalf("the new Work is held: %+v", w)
	}
	a := e.start(w.ID)
	if got := e.bindingOf(w.ID); got != "agent" {
		t.Fatalf("the new Work ran on binding %q", got)
	}
	if out := e.must(a, gh.OpWait, "park", map[string]any{"until": e.later(), "reason": "Paused."}); out["kept"] != nil {
		t.Fatalf("the new Work took over the issue's hold: %v", out)
	}
}

// The news of a reopened issue carries its generation's key, so a claim is of
// the generation that is current, and Work from before the issue was reopened
// keeps it from being claimed while it is alive.
func TestGitHubReopenedIssueClaimedAgain(t *testing.T) {
	e := newToolsEnv(t)
	n, first := e.claim("Header wobbles", "", "bug")
	e.fake.CloseIssue(n, "completed")
	e.sync()
	generation := gh.IssueKey(n, "reopen-"+strconv.FormatInt(e.fake.ReopenIssue(n), 10))
	e.sync()
	reopened, ok := e.workFor(generation)
	if !ok {
		t.Fatal("the reopened issue has no Work")
	}
	e.cancelWork(reopened.ID)
	_, err := e.claimAction(n, "first-alive")
	refusedSaying(t, err, "already_claimed", string(first.ID))
	e.cancelWork(first.ID)
	w := e.claimAgain(n, generation+"/claim/2")
	e.fake.AddComment(n, ghAlice, "Still broken.")
	e.sync()
	if got := e.queued(w.ID); !reflect.DeepEqual(got, []string{gh.TypeClaimRequested, gh.TypeCommentHuman}) {
		t.Fatalf("the new Work's input: %v", got)
	}
}

// Other agents wait on the issue's agent, whichever Work it is: one that was
// waiting when the issue was claimed again, and one that waits afterwards. A
// merge of the issue's PR waits for it too.
func TestGitHubOthersFollowAnIssueClaimedAgain(t *testing.T) {
	e := newToolsEnv(t)
	n, first := e.claim("Wave 1", "", "bug")
	waits := func(title string) domain.Work {
		t.Helper()
		_, w := e.heldClaim(title, "After wave 1.\n\n<!-- waitFor: issue:"+itoa(n)+":review -->")
		if why := e.runHold(w.ID); why != "" {
			t.Fatalf("%s released early: %q", title, why)
		}
		return w
	}
	before := waits("Wave 2")
	e.cancelWork(first.ID)
	second := e.claimAgain(n, gh.IssueKey(n, "")+"/claim/2")
	e.finish(e.start(second.ID), handoff("review"))
	e.publishTurns()
	if got := e.work(before.ID); got.State != domain.WorkReady {
		t.Fatalf("the new agent's review didn't wake Work that was waiting before the claim: %v", got.State)
	}
	e.cancelWork(second.ID)
	third := e.claimAgain(n, gh.IssueKey(n, "")+"/claim/3")
	after := waits("Wave 3")

	pr := e.fake.OpenPull("Wave 1", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
	yes := true
	e.fake.SetMergeable(pr, &yes)
	e.sync()
	m := e.start(e.request("merge-bot").ID)
	a := e.start(third.ID)
	_, err := e.call(m, gh.OpPRMerge, "", map[string]any{"number": pr, "head": "h1"})
	refusedSaying(t, err, "work_active", "issue #"+itoa(n), string(third.ID))

	e.finish(a, handoff("review"))
	e.publishTurns()
	if got := e.work(after.ID); got.State != domain.WorkReady {
		t.Fatalf("the latest agent's review didn't wake Work that waited since: %v", got.State)
	}
	if out, err := e.call(m, gh.OpPRMerge, "", map[string]any{"number": pr, "head": "h1"}); err != nil || decodeMap(t, out)["state"] != "merged" {
		t.Fatalf("merge once the new agent handed back: %v %v", out, err)
	}
}

// An issue one route claimed by its author's name goes, when it is claimed
// again by hand, to the route that takes such claims: on that route's binding,
// and hearing whom that route hears, not whom the first one did.
func TestGitHubIssueClaimedAgainByAnotherRoute(t *testing.T) {
	eachOrder(t, "issues", func(t *testing.T, e *toolsEnv) {
		n := e.fake.OpenIssue("TypeError in checkout", "", ghTracker, "bug")
		e.fake.SetAssociation(n, "NONE")
		e.sync()
		fork := func(head string) []string {
			t.Helper()
			pr := e.fake.OpenPull("Mine", "Refs #"+itoa(n), head, head, ghTracker)
			e.fake.SetAssociation(pr, "NONE")
			e.fake.SetHeadRepo(pr, "some-tracker/widgets")
			e.sync()
			return e.pullKeys(pr)
		}
		key := gh.IssueKey(n, "")
		e.runsOn(key, n, "triager")
		if keys := fork("f1"); !contains(keys, key) {
			t.Fatalf("a PR by an author the issue's route names has keys %v", keys)
		}
		first, _ := e.workFor(key)
		e.cancelWork(first.ID)
		if w := e.claimAgain(n, key+"/claim/2"); w.Route != "team" {
			t.Fatalf("claimed by route %q", w.Route)
		}
		e.runsOn(key+"/claim/2", n, "agent")
		if keys := fork("f2"); contains(keys, key) {
			t.Fatalf("a PR by an author only the earlier Work's route names has keys %v", keys)
		}
	})
}

// A PR's own Work is claimed again as an issue's is: on its route's binding,
// hearing the PR's news and answering for the PR.
func TestGitHubPullRequestClaimedAgain(t *testing.T) {
	e := newPullEnv(t)
	pr := e.fake.OpenPull("Steady the header", "It wobbled.", "header", "sha1", ghAlice)
	e.sync()
	first, ok := e.workFor(gh.PullRequestKey(pr))
	if !ok {
		t.Fatal("the PR has no Work")
	}
	_, err := e.claimAction(pr, "alive")
	refusedSaying(t, err, "already_claimed", string(first.ID))
	e.cancelWork(first.ID)
	w := e.claimAgain(pr, gh.PullRequestKey(pr)+"/claim/2")
	if w.Kind != gh.WorkKindPull || w.Route != "pulls" || w.Display == nil || w.Display.Title != "Steady the header" {
		t.Fatalf("the new Work: %+v", w)
	}
	r := e.start(w.ID)
	if got := e.bindingOf(w.ID); got != "reviewer" {
		t.Fatalf("the new Work ran on binding %q", got)
	}
	if ctx := e.must(r, gh.OpContext, "context", map[string]any{}); ctx["pr"] != float64(pr) {
		t.Fatalf("context: %v", ctx)
	}
	e.must(r, gh.OpWait, "park", map[string]any{"reason": "Waiting for changes."})
	e.finish(r, handoff("review"))
	e.sync()
	if got := e.work(w.ID); got.State != domain.WorkWaiting {
		t.Fatalf("not parked: %v %v", got.State, e.queued(w.ID))
	}
	e.fake.PushPull(pr, "sha2")
	e.sync()
	if got := e.work(w.ID); got.State != domain.WorkReady || !contains(e.queued(w.ID), gh.TypePullOpen) {
		t.Fatalf("the push did not wake the new Work: %v %v", got.State, e.queued(w.ID))
	}
}
