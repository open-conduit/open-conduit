package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/storage"
)

const ghSecond = "octo/gadgets"

// secondRepo adds an entry for octo/gadgets, tracking its issues, to the scope
// beside octo/widgets, and returns its GitHub and what reads its news.
func (e *toolsEnv) secondRepo() (*githubtest.Server, func()) {
	t := e.t
	t.Helper()
	fake := githubtest.New(ghSecond, "tok")
	t.Cleanup(fake.Close)
	for range 20 { // so that no number there is also one in octo/widgets
		fake.OpenIssue("Older", "", ghAlice, "backlog")
	}
	ext := `{"namespace":"github/github.com/` + ghSecond + `","scope":"` + ghScope + `","repo":"` + ghSecond + `"}`
	if err := e.store.Transact(context.Background(), storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
		s, err := tx.Scope(ghScope)
		if err != nil {
			return err
		}
		var meta map[string]any
		if err := json.Unmarshal(s.Config.Data, &meta); err != nil {
			return err
		}
		meta["extensions"] = append(meta["extensions"].([]any), map[string]any{"name": "gadgets", "type": "github", "connection": "github", "config": json.RawMessage(ext)})
		s.Config.Data, _ = json.Marshal(meta)
		return tx.PutScope(s, s.Revision)
	}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := gh.ParseConnection([]byte(`{"api_url":"` + fake.URL + `"}`))
	c, _ := gh.NewClient(cfg, func(context.Context, string) (string, error) { return "tok", nil }, gh.ClientOptions{Now: e.clock.Now})
	s, err := gh.ParseExtension([]byte(ext), nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := gh.NewProjector(gh.ProjectorOptions{Store: e.store, Client: c, Settings: s, Now: e.clock.Now, Scope: ghScope})
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.extra = append(e.extra, gh.Source{Settings: s, Connection: "github", Client: c, Projector: p})
	e.mu.Unlock()
	const source = "github/gadgets"
	if err := e.ingress.Register(context.Background(), source, extension.Source{Namespace: s.Namespace, ScopeID: ghScope}, gh.NewIngress(s, c, e.clock.Now, gh.IngressOptions{Store: e.store}), 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	return fake, func() {
		t.Helper()
		for {
			r, err := e.ingress.Reconcile(context.Background(), source)
			if err != nil {
				t.Fatal(err)
			}
			if r.Complete {
				break
			}
		}
		e.sync()
	}
}

// allow gives the agents' binding access.github: the operations each
// repository takes.
func (e *toolsEnv) allow(repos map[string][]string) {
	var a gh.RepoAccess
	for r, ops := range repos {
		a.Repos = append(a.Repos, gh.AccessRepo{Repo: r, Operations: ops})
	}
	e.mu.Lock()
	e.access, _ = json.Marshal(a)
	e.mu.Unlock()
}

// hears is the news waiting for work, as its agent reads it.
func (e *toolsEnv) hears(work domain.ID) string {
	e.t.Helper()
	inputs, err := e.router.PendingInputs(context.Background(), work)
	if err != nil {
		e.t.Fatal(err)
	}
	var said []string
	e.read(func(tx storage.Tx) error {
		for _, in := range inputs {
			a, err := tx.Event(in.EventID)
			if err != nil {
				return err
			}
			text, _ := gh.RenderEvent(a.Event, nil)
			said = append(said, text)
		}
		return nil
	})
	return strings.Join(said, "\n")
}

var prOps = []string{gh.OpPRCreate, gh.OpPREdit, gh.OpPRList, gh.OpPRView}

func number(out map[string]any) int { n, _ := out["number"].(float64); return int(n) }

// An issue's Work opens a PR in a second repository its binding's access lists
// with github.pr.create. It is the Work's own: it edits and lists it, and hears
// its checks and comments, parked or not. It never closes the issue, which the
// PR from the issue's branch still does, and its merge doesn't pass for that
// one's.
func TestGitHubIssueWorkOpensAPRInASecondRepository(t *testing.T) {
	e := newToolsEnv(t)
	gadgets, sync := e.secondRepo()
	e.allow(map[string][]string{ghRepo: gh.Operations(), ghSecond: prOps})
	n, w := e.claim("Rename the field", "In both repositories.", "bug")
	a := e.start(w.ID)
	own := number(e.must(a, gh.OpPRCreate, "own", map[string]any{"title": "Rename it here", "body": "The caller."}))

	_, err := e.call(a, gh.OpPRCreate, "", map[string]any{"repo": ghSecond, "title": "t", "body": "b"})
	refused(t, err, "head_required")
	_, err = e.call(a, gh.OpPRCreate, "", map[string]any{"repo": ghSecond, "title": "t", "body": "b", "head": "agent/issue-3"})
	refused(t, err, "issue_branch")
	_, err = e.call(a, gh.OpPRCreate, "", map[string]any{"repo": ghSecond, "title": "t", "body": "b", "head": "rename", "closes_issue": true})
	refused(t, err, "no_issue")
	closes := fmt.Sprintf("Closes %s#%d, fixes https://github.com/%s/issues/%d.", ghRepo, n, ghRepo, n)
	in := map[string]any{"repo": ghSecond, "title": "Rename it there", "body": closes, "head": "rename", "closes_issue": false}
	out := e.must(a, gh.OpPRCreate, "second", in)
	pr := number(out)
	if out["repo"] != ghSecond || out["note"] != nil {
		t.Fatalf("create: %v", out)
	}
	if again := e.must(a, gh.OpPRCreate, "again", in); number(again) != pr {
		t.Fatalf("a retry opened another: %v", again)
	}
	keepsIssueOpen := func() {
		t.Helper()
		body := gadgets.Issue(pr).Body
		if strings.Contains(strings.ToLower(body), "closes") || strings.Contains(strings.ToLower(body), "fixes") || !strings.Contains(body, fmt.Sprintf("Refs %s#%d", ghRepo, n)) {
			t.Errorf("the second repository's PR would close the issue: %q", body)
		}
	}
	keepsIssueOpen()
	if body := e.fake.Issue(own).Body; !strings.Contains(body, fmt.Sprintf("Closes #%d", n)) {
		t.Errorf("the issue's own PR doesn't close it: %q", body)
	}
	e.route()
	if q := e.queued(w.ID); len(q) != 0 {
		t.Fatalf("its own PRs were input: %v", q)
	}

	if ed := e.must(a, gh.OpPREdit, "", map[string]any{"repo": ghSecond, "number": pr, "title": "Rename the field", "body": "Done. " + closes}); ed["state"] != "edited" || gadgets.Issue(pr).Title != "Rename the field" {
		t.Errorf("edit: %v", ed)
	}
	keepsIssueOpen()
	_, err = e.call(a, gh.OpPREdit, "", map[string]any{"repo": ghSecond, "number": pr, "closes_issue": true})
	refused(t, err, "no_issue")
	stranger := gadgets.OpenPull("Mine", gadgets.Issue(pr).Body, "mine", "s9", ghAlice)
	_, err = e.call(a, gh.OpPREdit, "", map[string]any{"repo": ghSecond, "number": stranger, "title": "Taken"})
	refused(t, err, "not_own_pull_request")
	listed := func(in map[string]any) (found []int) {
		for _, p := range e.must(a, gh.OpPRList, "", in)["prs"].([]any) {
			found = append(found, number(p.(map[string]any)))
		}
		return found
	}
	if all, there := listed(map[string]any{}), listed(map[string]any{"repo": ghSecond}); !slices.Equal(all, []int{own, pr}) || !slices.Equal(there, []int{pr}) {
		t.Errorf("listed %v, and %v in %s", all, there, ghSecond)
	}

	// A repository it can't read any more doesn't hide the issue's own PR.
	gadgets.Answer("/repos/"+ghSecond+"/pulls/", 404)
	all := e.must(a, gh.OpPRList, "", map[string]any{})["prs"].([]any)
	if len(all) != 2 || number(all[0].(map[string]any)) != own || number(all[1].(map[string]any)) != pr || all[1].(map[string]any)["unreadable"] == nil {
		t.Errorf("listed with %s unreadable: %v", ghSecond, all)
	}
	gadgets.Answer("/repos/"+ghSecond+"/pulls/", 0)

	// Parked, it is resumed by the checks there, by a person and by another
	// agent, though its access doesn't list github.wait there.
	park := func() {
		t.Helper()
		if parked, err := e.call(a, gh.OpWait, "", map[string]any{"until": e.clock.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339), "reason": "Waiting."}); err != nil || parked.Wait == nil {
			t.Fatalf("wait: %v", err)
		}
		e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("review")}})
		sync()
		if got := e.work(w.ID).State; got != domain.WorkWaiting {
			t.Fatalf("parked: %v", got)
		}
	}
	for news, happen := range map[string]func(){
		gh.TypeChecksFailed: func() { gadgets.SetCheck(gadgets.Pull(pr).HeadSHA, "ci", "completed", "failure") },
		gh.TypeCommentHuman: func() { gadgets.AddComment(pr, ghAlice, "And the docs?") },
		gh.TypeCommentAgent: func() {
			gadgets.AddComment(pr, githubtest.User{Login: "tok-user", Type: "User"}, gh.WithMarker("Looks right.", "work/reviewer", "r1"))
		},
	} {
		park()
		happen()
		sync()
		if got := e.work(w.ID).State; got != domain.WorkReady {
			t.Fatalf("%s in %s left it %v", news, ghSecond, got)
		}
		if q := e.queued(w.ID); news != gh.TypeCommentAgent && !slices.Contains(q, news) {
			t.Fatalf("%s: queued %v", news, q)
		}
		// It says which repository's PR it is, and so do the calls it suggests.
		if said, call := e.hears(w.ID), fmt.Sprintf(`{"repo": %q, "number": %d`, ghSecond, pr); !strings.Contains(said, fmt.Sprintf("PR %s#%d", ghSecond, pr)) || !strings.Contains(said, call) {
			t.Errorf("%s is told as %q", news, said)
		}
		a = e.start(w.ID)
	}
	e.finish(a, nil)

	gadgets.MergePull(pr)
	sync()
	if q := e.queued(w.ID); !slices.Contains(q, gh.TypePullMerged) || e.fake.Issue(n).State != "open" || e.work(w.ID).State.Terminal() {
		t.Errorf("after the second repository's merge: queued %v, issue %s, Work %s", q, e.fake.Issue(n).State, e.work(w.ID).State)
	}
	if said := e.hears(w.ID); !strings.Contains(said, fmt.Sprintf("### PR %s#%d merged", ghSecond, pr)) {
		t.Errorf("the merge is told as %q", said)
	}
	links := map[string]bool{}
	for _, l := range e.work(w.ID).Display.Links {
		links[l.Label] = true
	}
	if !links[fmt.Sprintf("PR %s#%d", ghSecond, pr)] || e.work(w.ID).Display.Title != "Rename the field" {
		t.Errorf("display: %+v", e.work(w.ID).Display)
	}
	if body := e.fake.Issue(own).Body; !strings.Contains(body, fmt.Sprintf("Closes #%d", n)) {
		t.Errorf("the issue's own PR no longer closes it: %q", body)
	}
}

// A PR's own Work opens PRs where its binding's access lists github.pr.create,
// its own repository included, and hears them without taking them for the PR it
// is for. Negative control: with no access it opens none.
func TestGitHubPullRequestWorkOpensAPRInASecondRepository(t *testing.T) {
	e := newPullEnv(t)
	gadgets, sync := e.secondRepo()
	reviewed := e.fake.OpenPull("Rename the field", "", "rename", "s1", ghAlice)
	sync()
	w, ok := e.workFor(gh.PullRequestKey(reviewed))
	if !ok {
		t.Fatal("the PR has no Work of its own")
	}
	a := e.start(w.ID)
	there := map[string]any{"repo": ghSecond, "title": "Rename it there", "body": "As in the other.", "head": "rename"}
	here := map[string]any{"title": "Follow up", "body": "A tidy.", "head": "tidy"}
	_, err := e.call(a, gh.OpPRCreate, "", there)
	refused(t, err, "pull_request_work")
	e.allow(map[string][]string{ghRepo: {gh.OpPRView}, ghSecond: prOps})
	_, err = e.call(a, gh.OpPRCreate, "", here)
	refused(t, err, "operation_not_allowed")
	pr := number(e.must(a, gh.OpPRCreate, "there", there))
	e.allow(map[string][]string{ghRepo: prOps, ghSecond: prOps})
	tidy := number(e.must(a, gh.OpPRCreate, "here", here))
	e.route()
	for repo, n := range map[string]int{ghSecond: pr, ghRepo: tidy} {
		if ed := e.must(a, gh.OpPREdit, "", map[string]any{"repo": repo, "number": n, "title": "Better"}); ed["state"] != "edited" {
			t.Errorf("edit in %s: %v", repo, ed)
		}
	}
	_, err = e.call(a, gh.OpPREdit, "", map[string]any{"number": reviewed, "title": "Taken"})
	refused(t, err, "not_own_pull_request")

	if parked, err := e.call(a, gh.OpWait, "", map[string]any{"reason": "Waiting for changes."}); err != nil || parked.Wait == nil {
		t.Fatalf("wait: %v", err)
	}
	e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("review")}})
	sync()
	if got := e.work(w.ID); got.State != domain.WorkWaiting || got.Display.Title != "Rename the field" {
		t.Fatalf("its own PRs' opening left it %v as %q", got.State, got.Display.Title)
	}
	gadgets.SetCheck(gadgets.Pull(pr).HeadSHA, "ci", "completed", "success")
	sync()
	if got := e.work(w.ID); got.State != domain.WorkReady || got.Display.Title != "Rename the field" || !slices.Contains(e.queued(w.ID), gh.TypeChecksPassed) {
		t.Errorf("the checks left it %v as %q with %v", got.State, got.Display.Title, e.queued(w.ID))
	}
}

// Work that succeeds an issue's has the PRs that one opened elsewhere.
func TestGitHubIssueClaimedAgainKeepsItsPRElsewhere(t *testing.T) {
	e := newToolsEnv(t)
	gadgets, sync := e.secondRepo()
	e.allow(map[string][]string{ghRepo: gh.Operations(), ghSecond: prOps})
	n, w := e.claim("Rename the field", "", "bug")
	a := e.start(w.ID)
	pr := number(e.must(a, gh.OpPRCreate, "", map[string]any{"repo": ghSecond, "title": "t", "body": "b", "head": "rename"}))
	e.route()
	e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}})
	next := e.claimAgain(n, gh.IssueKey(n, "")+"/claim/2")
	gadgets.AddComment(pr, ghAlice, "And the docs?")
	sync()
	if q := e.queued(next.ID); !slices.Contains(q, gh.TypeCommentHuman) {
		t.Errorf("queued: %v", q)
	}
	a = e.start(next.ID)
	if ed := e.must(a, gh.OpPREdit, "", map[string]any{"repo": ghSecond, "number": pr, "title": "Better"}); ed["state"] != "edited" {
		t.Errorf("edit: %v", ed)
	}
}

// An issue's Work opens, reads, lists, comments on and releases issues in a
// second repository its binding's access lists with those operations.
func TestGitHubIssueWorkFilesInASecondRepository(t *testing.T) {
	e := newToolsEnv(t)
	gadgets, _ := e.secondRepo()
	e.allow(map[string][]string{ghRepo: gh.Operations(), ghSecond: gh.Operations()})
	n, w := e.claim("Rename the field", "", "bug")
	a := e.start(w.ID)
	in := func(more map[string]any) map[string]any {
		more["repo"] = ghSecond
		return more
	}
	filed := number(e.must(a, gh.OpIssueCreate, "file", in(map[string]any{"title": "Rename it there", "body": "b", "backlog": true})))
	if i := gadgets.Issue(filed); i.Title != "Rename it there" || !slices.Equal(gadgets.Labels(filed), []string{"backlog"}) {
		t.Fatalf("filed: %+v %v", i, gadgets.Labels(filed))
	}
	if c := e.must(a, gh.OpIssueComment, "", in(map[string]any{"number": filed, "body": "From widgets."})); c["state"] != "posted" || len(gadgets.Comments(filed)) != 1 {
		t.Errorf("comment: %v", c)
	}
	view := e.must(a, gh.OpIssueView, "", in(map[string]any{"number": filed}))
	if view["title"] != "Rename it there" || !strings.Contains(string(mustJSON(view["comments"])), `\"repo\": \"octo/gadgets\", \"number\": `+itoa(filed)) {
		t.Errorf("view: %v", view)
	}
	if list := string(mustJSON(e.must(a, gh.OpIssueList, "", in(map[string]any{})))); !strings.Contains(list, "Rename it there") || strings.Contains(list, "Rename the field") {
		t.Errorf("list: %s", list)
	}
	if r := e.must(a, gh.OpIssueRelease, "", in(map[string]any{"number": filed})); r["state"] != "released" || len(gadgets.Labels(filed)) != 0 {
		t.Errorf("release: %v %v", r, gadgets.Labels(filed))
	}
	_, err := e.call(a, gh.OpIssueComment, "", in(map[string]any{"body": "b"}))
	refusedSaying(t, err, "number_required", ghSecond)
	_, err = e.call(a, gh.OpIssueCreate, "", in(map[string]any{"title": "t", "body": "b", "until": "2030-01-01T00:00Z"}))
	refused(t, err, "hold_unsupported")
	_, err = e.call(a, gh.OpIssueList, "", in(map[string]any{"project": "ops"}))
	refused(t, err, "invalid_input")
	// The Work's own is still what a call that names none is about.
	if own := e.must(a, gh.OpIssueView, "", map[string]any{"repo": ghRepo}); number(own) != n {
		t.Errorf("its own, named: %v", own)
	}
	if c := e.must(a, gh.OpIssueComment, "", map[string]any{"body": "Filed it."}); c["state"] != "posted" || len(e.agentComments(n)) != 1 {
		t.Errorf("its own: %v", c)
	}
}

// Negative case: each is refused in a repository listed without the operation,
// in one that isn't listed though the scope registers it, and with no access at
// all, and GitHub is asked to write nothing.
func TestGitHubSecondRepositoryNeedsTheOperationListed(t *testing.T) {
	e := newToolsEnv(t)
	gadgets, _ := e.secondRepo()
	_, w := e.claim("Rename the field", "", "bug")
	a := e.start(w.ID)
	calls := map[string]map[string]any{
		gh.OpPRCreate:     {"title": "t", "body": "b", "head": "rename"},
		gh.OpPREdit:       {"number": 1, "title": "t"},
		gh.OpIssueCreate:  {"title": "t", "body": "b"},
		gh.OpIssueComment: {"number": 1, "body": "b"},
		gh.OpIssueView:    {"number": 1},
		gh.OpIssueList:    {},
		gh.OpIssueRelease: {"number": 1},
	}
	before := len(gadgets.Writes())
	for op, in := range calls {
		in["repo"] = ghSecond
		e.allow(map[string][]string{ghRepo: gh.Operations(), ghSecond: slices.DeleteFunc(gh.Operations(), func(o string) bool { return o == op })})
		_, err := e.call(a, op, "", in)
		refused(t, err, "operation_not_allowed")
		e.allow(map[string][]string{ghRepo: gh.Operations()})
		_, err = e.call(a, op, "", in)
		refused(t, err, "unregistered_repo")
		e.mu.Lock()
		e.access = nil
		e.mu.Unlock()
		if _, err = e.call(a, op, "", in); err == nil {
			t.Errorf("%s with no access was served", op)
		}
	}
	if n := len(gadgets.Writes()); n != before {
		t.Errorf("%d writes reached %s", n-before, ghSecond)
	}
}
