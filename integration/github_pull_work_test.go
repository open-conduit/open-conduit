package integration_test

import (
	"context"
	"encoding/json"
	"path/filepath"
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

// newPullEnv is the tools environment with an entry that claims pull
// requests and a scope that routes issues to a builder binding, each open
// PR to a second binding (here a reviewer, the recipe's use), and fixture
// requests (Work without an issue, such as a merge bot) to the first.
func newPullEnv(t *testing.T) *toolsEnv {
	t.Helper()
	fake := githubtest.New(ghRepo, "tok")
	t.Cleanup(fake.Close)
	ext := strings.TrimSuffix(ghExtensionConfig(), "}") + `,"track_pull_requests":true}`
	e := &toolsEnv{ghEnv: &ghEnv{t: t, fake: fake, clock: &ghClock{t: fake.Now()}, path: filepath.Join(t.TempDir(), "conduit.db"), extConfig: ext}, tokens: map[domain.ID]string{}}
	e.open()
	meta, _ := json.Marshal(map[string]any{"enabled": true, "extensions": []map[string]any{
		{"name": "widgets", "type": "github", "connection": "github", "config": json.RawMessage(ext), "secret_names": []string{"hook"}},
	}})
	agent := domain.Capabilities{Toolbelt: extension.ToolbeltCLI}
	if err := e.store.Transact(context.Background(), storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
		return tx.PutScope(domain.Scope{ID: ghScope, Name: ghScope,
			Bindings: []domain.Binding{{Name: "agent", Executor: "fixture", Requires: agent}, {Name: "reviewer", Executor: "fixture", Requires: agent}},
			Routes: []domain.Route{{Name: "issues", Handler: "github", Binding: "agent", ActivePolicy: "queue"},
				{Name: "pulls", Handler: "github", Binding: "reviewer", ActivePolicy: "queue", Config: domain.Payload{Data: json.RawMessage(`{"claim":"pull_requests"}`)}},
				{Name: "requests", Handler: "request", Binding: "agent", ActivePolicy: "queue"}},
			Config: domain.Payload{Schema: "core.config.scope.v1", Data: meta}}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	e.register()
	e.compose()
	return e
}

func (e *toolsEnv) bindingOf(work domain.ID) string {
	var binding string
	e.read(func(tx storage.Tx) error {
		xs, err := tx.ListExecutions(work)
		if err == nil && len(xs) > 0 {
			binding = xs[len(xs)-1].ExecutorBinding
		}
		return err
	})
	return binding
}

// The builder's issue Work opens a PR; the PR's own Work is claimed
// alongside, without disturbing the builder. The reviewer's own review
// wakes only the builder, a push wakes the parked reviewer, and the merge
// reaches both, each of which then completes.
func TestGitHubPullRequestWorkRunsAlongsideTheBuilder(t *testing.T) {
	e := newPullEnv(t)
	n, builder := e.claim("Header wobbles", "It wobbles on scroll.", "bug")
	b := e.start(builder.ID)
	e.finish(b, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("building")}})

	// The builder opens its PR (on the issue's branch, so keyed to the issue).
	pr := e.fake.OpenPull("Steady the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "sha1", ghAlice)
	e.sync()
	pull, ok := e.workFor(gh.PullRequestKey(pr))
	if !ok || pull.Kind != gh.WorkKindPull || pull.ID == builder.ID {
		t.Fatalf("no Work for PR %d: %+v", pr, pull)
	}
	if pull.Display == nil || pull.Display.Ref != "#"+itoa(pr) || pull.Display.Title != "Steady the header" {
		t.Fatalf("PR display: %+v", pull.Display)
	}
	if owner, _ := e.workFor(gh.IssueKey(n, "")); owner.ID != builder.ID {
		t.Fatalf("the issue's key moved to %s", owner.ID)
	}
	if q := e.queued(builder.ID); len(q) != 0 {
		t.Fatalf("the builder heard the PR open: %v", q)
	}

	// The reviewer reviews as itself, then parks with no condition named.
	r := e.start(pull.ID)
	if got := e.bindingOf(pull.ID); got != "reviewer" {
		t.Fatalf("the PR's Work ran on binding %q", got)
	}
	ctx := e.must(r, gh.OpContext, "context", map[string]any{})
	if ctx["pr"] != float64(pr) || ctx["repo"] != ghRepo {
		t.Fatalf("PR context: %v", ctx)
	}
	// It reads the issue the PR closes by number; with none it is told to name one.
	if got := e.must(r, gh.OpIssueView, "issue", map[string]any{"number": n}); got["title"] != "Header wobbles" {
		t.Fatalf("issue from the PR's Work: %v", got)
	}
	_, err := e.call(r, gh.OpIssueView, "issue-unnamed", map[string]any{})
	refused(t, err, "number_required")
	if list := e.must(r, gh.OpIssueList, "issues", map[string]any{}); !strings.Contains(string(mustJSON(list["issues"])), "Header wobbles") {
		t.Fatalf("issue list from the PR's Work: %v", list)
	}
	e.fake.ServeFile("wobble.png", []byte("png"), "")
	if out, err := e.call(r, gh.OpFetch, "attachment", map[string]any{"url": e.fake.URL + "/" + ghRepo + "/files/wobble.png"}); err != nil || out.Output.Schema != gh.FileSchema {
		t.Fatalf("attachment from the PR's Work: %v %+v", err, out)
	}
	e.must(r, gh.OpPRReview, "review-1", map[string]any{"number": pr, "event": "request_changes", "body": "Please name the constant.",
		"comments": []map[string]any{{"path": "header.go", "line": 3, "body": "This magic number."}}})
	e.must(r, gh.OpWait, "park-1", map[string]any{"reason": "Waiting for changes."})
	e.finish(r, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("review")}})
	e.sync()
	if got := e.work(pull.ID); got.State != domain.WorkWaiting {
		t.Fatalf("the reviewer's own review woke it: %v (input %v)", got.State, e.queued(pull.ID))
	}
	if q := e.queued(builder.ID); !contains(q, gh.TypeCommentAgent) {
		t.Fatalf("the builder did not hear the review: %v", q)
	}

	// The builder pushes a fix: the parked reviewer wakes with the push.
	e.fake.PushPull(pr, "sha2")
	e.sync()
	if got := e.work(pull.ID); got.State != domain.WorkReady || !contains(e.queued(pull.ID), gh.TypePullOpen) {
		t.Fatalf("the push did not wake the reviewer: %v %v", got.State, e.queued(pull.ID))
	}
	r = e.start(pull.ID)
	e.must(r, gh.OpWait, "park-2", map[string]any{"reason": "Approved; waiting for the merge."})
	e.finish(r, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("done")}})
	e.sync()
	if got := e.work(pull.ID); got.State != domain.WorkWaiting {
		t.Fatalf("reviewer not parked again: %v", got.State)
	}

	// The merge reaches both, and each completes.
	e.fake.MergePull(pr)
	e.sync()
	if !contains(e.queued(pull.ID), gh.TypePullMerged) || !contains(e.queued(builder.ID), gh.TypePullMerged) {
		t.Fatalf("merge input: reviewer %v, builder %v", e.queued(pull.ID), e.queued(builder.ID))
	}
	for _, w := range []domain.ID{pull.ID, builder.ID} {
		a := e.start(w)
		e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Data: statusData("finished")}})
		if got := e.work(w); got.State != domain.WorkCompleted {
			t.Fatalf("%s after the merge: %v", w, got.State)
		}
	}
}

// A PR opened while the daemon was down is claimed by the next
// reconcile, as is a draft once it is marked ready, and never before.
func TestGitHubReconcileClaimsMissedPullRequests(t *testing.T) {
	e := newPullEnv(t)
	orphan := e.fake.OpenPull("Bump deps", "", "chore/deps", "s1", ghAlice)
	draft := e.fake.OpenPull("WIP", "", "wip", "s2", ghAlice)
	e.fake.SetDraft(draft, true)
	e.sync()
	if w, ok := e.workFor(gh.PullRequestKey(orphan)); !ok || w.Kind != gh.WorkKindPull {
		t.Fatalf("missed PR not claimed: %+v", w)
	}
	if _, ok := e.workFor(gh.PullRequestKey(draft)); ok {
		t.Fatal("a draft was claimed")
	}
	e.fake.SetDraft(draft, false)
	e.sync()
	if _, ok := e.workFor(gh.PullRequestKey(draft)); !ok {
		t.Fatal("a draft marked ready was not claimed")
	}
}

// claimAction invokes the entry's claim action on n as the operator does, and
// routes what it accepts.
func (e *toolsEnv) claimAction(n int, key string) (string, error) {
	e.t.Helper()
	control, err := runtime.NewControl(e.store, e.clock.Now, e.router, e.scheduler, runtime.CausalLimits{})
	if err != nil {
		e.t.Fatal(err)
	}
	_, _, message, err := control.Act(context.Background(), gh.Type, gh.Actions{Store: e.store, Entries: []*gh.Ingress{e.adapter}},
		extension.ActionCall{Target: extension.ActionTarget{Scope: e.scope(ghScope)}, Action: gh.ActionClaim, Input: itoa(n), Caller: extension.LocalOperator}, key)
	e.route()
	return message, err
}

// A PR claimed before anything has read it is read for the first time later,
// which wakes no one: the claim gave the Work the PR as it is. A push does.
func TestGitHubPullRequestClaimedBeforeItIsRead(t *testing.T) {
	e := newPullEnv(t)
	pr := e.fake.OpenPull("Steady the header", "It wobbled.", "header", "sha1", ghAlice)
	if _, err := e.claimAction(pr, "claim"); err != nil {
		t.Fatal(err)
	}
	pull, ok := e.workFor(gh.PullRequestKey(pr))
	if !ok {
		t.Fatal("not claimed")
	}
	r := e.start(pull.ID)
	e.must(r, gh.OpWait, "park", map[string]any{"reason": "Waiting for changes."})
	e.finish(r, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("review")}})
	e.sync()
	if e.countType(gh.TypePullOpen) == 0 {
		t.Fatal("the PR was not read")
	}
	if got := e.work(pull.ID); got.State != domain.WorkWaiting || len(e.queued(pull.ID)) != 0 {
		t.Fatalf("reading the claimed PR woke the reviewer: %v %v", got.State, e.queued(pull.ID))
	}
	e.fake.PushPull(pr, "sha2")
	e.sync()
	if got := e.work(pull.ID); got.State != domain.WorkReady || !contains(e.queued(pull.ID), gh.TypePullOpen) {
		t.Fatalf("the push did not wake the reviewer: %v %v", got.State, e.queued(pull.ID))
	}
}

// A PR that was open, and read, before the scope reviewed PRs starts nothing
// when a pull_requests route is added, however often it is read again. Claimed
// by hand it gets the Work that route would have started: on the route's
// binding, hearing the PR's later pushes, reviews and comments, and not
// claimable twice.
func TestGitHubPullRequestClaimedByHand(t *testing.T) {
	e := newPullEnv(t)
	routed := e.scope(ghScope)
	route := func(routes []domain.Route) {
		t.Helper()
		if err := e.store.Transact(context.Background(), storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
			s, err := tx.Scope(ghScope)
			if err != nil {
				return err
			}
			s.Routes = routes
			return tx.PutScope(s, s.Revision)
		}); err != nil {
			t.Fatal(err)
		}
	}
	route(slices.DeleteFunc(slices.Clone(routed.Routes), func(r domain.Route) bool { return r.Name == "pulls" }))
	pr := e.fake.OpenPull("Steady the header", "It wobbled.", "header", "sha1", ghAlice)
	e.sync()
	_, err := e.claimAction(pr, "early")
	refused(t, err, "no_route")
	route(routed.Routes)
	e.sync()
	if w, ok := e.workFor(gh.PullRequestKey(pr)); ok {
		t.Fatalf("a quiet PR started %s without a claim", w.ID)
	}

	if message, err := e.claimAction(pr, "first"); err != nil || message != "claimed PR "+ghRepo+"#"+itoa(pr) {
		t.Fatalf("claim: %q %v", message, err)
	}
	pull, ok := e.workFor(gh.PullRequestKey(pr))
	if !ok || pull.Kind != gh.WorkKindPull || pull.Route != "pulls" || pull.Display == nil || pull.Display.Title != "Steady the header" {
		t.Fatalf("claimed PR's Work: %+v", pull)
	}
	if _, ok := e.workFor(gh.IssueKey(pr, "")); ok {
		t.Fatal("the PR was claimed as an issue as well")
	}
	before := e.countType(gh.TypeClaimRequested)
	_, err = e.claimAction(pr, "second")
	refused(t, err, "already_claimed")
	if e.countType(gh.TypeClaimRequested) != before {
		t.Fatal("a refused claim left an Event")
	}

	// The reviewer runs on the PR, and reading the PR again tells it nothing.
	r := e.start(pull.ID)
	if got := e.bindingOf(pull.ID); got != "reviewer" {
		t.Fatalf("the claimed PR ran on binding %q", got)
	}
	if ctx := e.must(r, gh.OpContext, "context", map[string]any{}); ctx["pr"] != float64(pr) || ctx["repo"] != ghRepo {
		t.Fatalf("PR context: %v", ctx)
	}
	park := func(a runtime.Attempt, request string) {
		t.Helper()
		e.must(a, gh.OpWait, request, map[string]any{"reason": "Waiting for changes."})
		e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("review")}})
		e.sync()
		if got := e.work(pull.ID); got.State != domain.WorkWaiting {
			t.Fatalf("%s: not parked: %v (input %v)", request, got.State, e.queued(pull.ID))
		}
	}
	park(r, "park-1")

	// The PR's news reaches it, as it does Work the route started.
	for i, news := range []struct {
		typ string
		do  func()
	}{
		{gh.TypePullOpen, func() { e.fake.PushPull(pr, "sha2") }},
		{gh.TypeCommentHuman, func() { e.fake.AddReview(pr, ghAlice, "COMMENTED", "Have another look.") }},
		{gh.TypeCommentHuman, func() { e.fake.AddComment(pr, ghAlice, "Any news?") }},
	} {
		news.do()
		e.sync()
		if got := e.work(pull.ID); got.State != domain.WorkReady || !contains(e.queued(pull.ID), news.typ) {
			t.Fatalf("news %d did not wake the reviewer: %v %v", i, got.State, e.queued(pull.ID))
		}
		park(e.start(pull.ID), "park-"+itoa(i+2))
	}
}

// A wait subscribes to the news its role acts on (issue #460). The
// reviewer parks ignoring conflicts: the PR picking them up doesn't wake
// it, and the push that resolves them does. The builder's wait, ignoring
// nothing, is woken by the same conflicts (the negative control).
func TestGitHubReviewerWaitIgnoresConflicts(t *testing.T) {
	e := newPullEnv(t)
	n, builder := e.claim("Header wobbles", "It wobbles on scroll.", "bug")
	pr := e.fake.OpenPull("Steady the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "sha1", ghAlice)
	b := e.start(builder.ID)
	e.must(b, gh.OpWait, "builder-park", map[string]any{"until": e.clock.Now().Add(72 * time.Hour).UTC().Format(time.RFC3339), "reason": "Waiting for review."})
	e.finish(b, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("review")}})
	e.sync()
	pull, ok := e.workFor(gh.PullRequestKey(pr))
	if !ok {
		t.Fatalf("no Work for PR %d", pr)
	}
	r := e.start(pull.ID)
	_, err := e.call(r, gh.OpWait, "reviewer-park-bad", map[string]any{"reason": "Waiting for changes.", "ignore": []string{"comments"}})
	refused(t, err, "invalid_ignore")
	out := e.must(r, gh.OpWait, "reviewer-park", map[string]any{"reason": "Waiting for changes.", "ignore": []string{"conflicts"}})
	if w, _ := out["waiting_for"].(string); !strings.Contains(w, "its checks") {
		t.Fatalf("waiting for %q", w)
	}
	e.finish(r, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("review")}})
	e.sync()
	for _, w := range []domain.ID{builder.ID, pull.ID} {
		if got := e.work(w); got.State != domain.WorkWaiting {
			t.Fatalf("%s not parked: %v (input %v)", w, got.State, e.queued(w))
		}
	}

	// main moves under the PR and it no longer merges.
	no := false
	e.fake.SetMergeable(pr, &no)
	e.sync()
	if got := e.work(builder.ID); got.State != domain.WorkReady || !contains(e.queued(builder.ID), gh.TypePullConflicts) {
		t.Fatalf("the conflicts did not wake the builder: %v %v", got.State, e.queued(builder.ID))
	}
	if got := e.work(pull.ID); got.State != domain.WorkWaiting {
		t.Fatalf("the conflicts woke the reviewer: %v (input %v)", got.State, e.queued(pull.ID))
	}

	// The builder rebases and pushes: that wakes the reviewer.
	yes := true
	e.fake.SetMergeable(pr, &yes)
	e.fake.PushPull(pr, "sha2")
	e.sync()
	if got := e.work(pull.ID); got.State != domain.WorkReady || !contains(e.queued(pull.ID), gh.TypePullOpen) {
		t.Fatalf("the push did not wake the reviewer: %v %v", got.State, e.queued(pull.ID))
	}
}

// `"ignore": ["checks"]` leaves the check results out of the Wait on both
// the issue's path and the PR's, and what the agent is told says so; a
// wait that ignores nothing keeps them (the control).
func TestGitHubWaitIgnoresChecks(t *testing.T) {
	e := newPullEnv(t)
	n, builder := e.claim("Header wobbles", "It wobbles on scroll.", "bug")
	pr := e.fake.OpenPull("Steady the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "sha1", ghAlice)
	e.sync()
	pull, ok := e.workFor(gh.PullRequestKey(pr))
	if !ok {
		t.Fatalf("no Work for PR %d", pr)
	}
	until := e.clock.Now().Add(72 * time.Hour).UTC().Format(time.RFC3339)
	types := func(work domain.ID) []string {
		var got []string
		e.read(func(tx storage.Tx) error {
			ws, err := tx.ListWaits(work)
			for _, w := range ws {
				if w.State == domain.WaitActive {
					got = w.Match.Types
				}
			}
			return err
		})
		return got
	}
	checks := []string{gh.TypeChecksPassed, gh.TypeChecksFailed, gh.TypeChecksNone, gh.TypeChecksMissing}
	for _, c := range []struct {
		name   string
		work   domain.ID
		ignore []string
		field  string
		want   string // in what the agent is told
		absent string // not in it
	}{
		{"issue ignoring checks", builder.ID, []string{"checks"}, "next", "(comments also resume you)", "check results"},
		{"PR ignoring checks", pull.ID, []string{"checks"}, "waiting_for", "a comment or review, or its merge", "its checks"},
		{"issue ignoring nothing", builder.ID, nil, "next", "comments and check results also resume you", "\x00"},
		{"PR ignoring nothing", pull.ID, nil, "waiting_for", "its checks", "\x00"},
	} {
		a := e.start(c.work)
		in := map[string]any{"reason": "Waiting.", "until": until}
		if c.ignore != nil {
			in["ignore"] = c.ignore
		}
		out := e.must(a, gh.OpWait, "park-"+c.name, in)
		e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("review")}})
		text, _ := out[c.field].(string)
		if !strings.Contains(text, c.want) || strings.Contains(text, c.absent) {
			t.Fatalf("%s: told %s %q", c.name, c.field, text)
		}
		got := types(c.work)
		for _, typ := range checks {
			if slices.Contains(got, typ) == (c.ignore != nil) {
				t.Fatalf("%s: Wait types %v", c.name, got)
			}
		}
		if !slices.Contains(got, gh.TypePullMerged) || !slices.Contains(got, gh.TypePullConflicts) {
			t.Fatalf("%s: Wait types %v lost what it didn't ignore", c.name, got)
		}
		// Wake it so the next case can start it again.
		e.fake.AddComment(pr, ghAlice, "nudge")
		e.sync()
	}
}
