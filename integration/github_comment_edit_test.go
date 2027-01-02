package integration_test

import (
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// commentID is the comment an operation's answer says it posted.
func commentID(out map[string]any) int64 { return int64(out["comment_id"].(float64)) }

// nextTurn hands a's turn back, has a person comment on issue n and starts
// the turn that wakes.
func (e *toolsEnv) nextTurn(a runtime.Attempt, work domain.ID, n int) runtime.Attempt {
	e.t.Helper()
	e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("review")}})
	e.clock.Add(time.Minute)
	e.fake.AddComment(n, ghAlice, "And now?")
	e.sync()
	return e.start(work)
}

// An agent replaces the text of a comment it posted in an earlier turn: there
// is still one, signed and marked as it was, and the edit wakes nobody.
func TestGitHubCommentEdit(t *testing.T) {
	e := newSignedEnv(t, "claude-code")
	n, w := e.claim("Upgrade the parser", "", "bug")
	a := e.start(w.ID)
	id := commentID(e.must(a, gh.OpIssueComment, "report", map[string]any{"body": "Report: first."}))
	was := e.agentComments(n)[0]
	a = e.nextTurn(a, w.ID, n)

	before := e.queued(w.ID)
	// What the agent read back, its mark included, is no part of its text.
	edit := map[string]any{"comment_id": id, "body": "Report: second.\n\n" + was.Body[strings.Index(was.Body, "<!--"):]}
	if out := e.must(a, gh.OpCommentEdit, "edit", edit); out["state"] != "edited" || out["url"] == nil {
		t.Fatalf("edit: %v", out)
	}
	mine, mark := e.agentComments(n), gh.ParseAgent(was.Body)
	if len(mine) != 1 || mine[0].ID != id || mine[0].Body != gh.WithMarker("Report: second."+byAgent, string(w.ID), mark.Intent) {
		t.Fatalf("after the edit: %+v", mine)
	}
	e.clock.Add(time.Minute)
	e.sync()
	if got := e.queued(w.ID); len(got) != len(before) {
		t.Fatalf("the edit was handed back to its agent: %v, was %v", got, before)
	}
	// It is still the Work's to edit, and the same text again is no write.
	if out := e.must(a, gh.OpCommentEdit, "same", map[string]any{"comment_id": itoa(int(id)), "body": "Report: second."}); out["state"] != "unchanged" || !e.agentComments(n)[0].Updated.Equal(mine[0].Updated) {
		t.Fatalf("the same text: %v", out)
	}
	e.must(a, gh.OpCommentEdit, "third", map[string]any{"comment_id": id, "body": "Report: third."})

	// On the issue's PR, in the conversation and in a review thread, where a
	// reply carries no signature.
	pr := int(e.must(a, gh.OpPRCreate, "pr", map[string]any{"title": "Upgrade it", "body": "Upgrades it."})["number"].(float64))
	said := commentID(e.must(a, gh.OpPRComment, "said", map[string]any{"number": pr, "body": "Ready."}))
	point := e.fake.AddReviewComment(pr, ghAlice, "Why?", "go.mod", 3)
	reply := commentID(e.must(a, gh.OpPRReply, "reply", map[string]any{"number": pr, "comment_id": point, "body": "Because."}))
	for _, id := range []int64{said, reply} {
		if out := e.must(a, gh.OpCommentEdit, "", map[string]any{"comment_id": id, "body": "Edited."}); out["state"] != "edited" {
			t.Fatalf("edit of %d: %v", id, out)
		}
	}
	inline := e.fake.InlineComments(pr)
	if got := e.agentComments(pr); len(got) != 1 || !strings.HasPrefix(got[0].Body, "Edited."+byAgent) {
		t.Fatalf("the PR comment: %+v", got)
	}
	if len(inline) != 2 || !strings.HasPrefix(inline[1].Body, "Edited.\n\n<!-- open-conduit:agent work="+string(w.ID)) || inline[0].Body != "Why?" {
		t.Fatalf("the reply: %+v", inline)
	}
	e.clock.Add(time.Minute)
	e.sync()
	for _, typ := range e.queued(w.ID) {
		if typ == gh.TypeCommentAgent {
			t.Fatal("an edit on the PR was handed back to its agent")
		}
	}

	// A dry run edits nothing.
	e.mu.Lock()
	e.settings.Projection.DryRun = true
	e.mu.Unlock()
	if out := e.must(a, gh.OpCommentEdit, "dry", map[string]any{"comment_id": id, "body": "Report: fourth."}); out["state"] != "dry_run" || !strings.HasPrefix(e.agentComments(n)[0].Body, "Report: third.") {
		t.Fatalf("dry run: %v", out)
	}
}

// Every other comment is refused, saying whose it is, and is left as it was.
func TestGitHubCommentEditIsForTheWorksOwn(t *testing.T) {
	e := newToolsEnv(t)
	n, w := e.claim("Upgrade the parser", "", "bug")
	m, other := e.claim("Fix the footer", "", "bug")
	a, b := e.start(w.ID), e.start(other.ID)
	mine := commentID(e.must(a, gh.OpIssueComment, "mine", map[string]any{"body": "Mine."}))
	person := e.fake.AddComment(n, ghAlice, "Mine, says Alice.")
	copied := e.fake.AddComment(n, ghAlice, e.agentComments(n)[0].Body)
	theirs := commentID(e.must(b, gh.OpIssueComment, "theirs", map[string]any{"number": n, "body": "From the other agent."}))
	elsewhere := commentID(e.must(a, gh.OpIssueComment, "elsewhere", map[string]any{"number": m, "body": "For the other agent."}))
	feature := e.fake.OpenPull("Another's", "", "feature", "o1", ghBob)
	onPull := commentID(e.must(a, gh.OpPRComment, "on-pull", map[string]any{"number": feature, "body": "A note."}))
	deleted := commentID(e.must(a, gh.OpIssueComment, "deleted", map[string]any{"body": "Soon gone."}))
	e.fake.DeleteComment(deleted)

	bodies := func() (all []githubtest.Comment) {
		for _, on := range []int{n, m, feature} {
			all = append(all, e.fake.Comments(on)...)
		}
		return all
	}
	before := bodies()
	refuses := func(id int64, code string, says ...string) {
		t.Helper()
		_, err := e.call(a, gh.OpCommentEdit, "", map[string]any{"comment_id": id, "body": "Changed."})
		refusedSaying(t, err, code, says...)
	}
	refuses(person, "not_own_comment", "by "+ghAlice.Login)
	refuses(copied, "not_own_comment", "by "+ghAlice.Login)
	refuses(theirs, "not_own_comment", "another Work", string(other.ID))
	refuses(elsewhere, "other_item", "#"+itoa(m))
	refuses(onPull, "other_item", "#"+itoa(feature))
	refuses(deleted, "comment_not_found", "deleted", "post a new comment")
	_, err := e.call(a, gh.OpCommentEdit, "", map[string]any{"comment_id": mine, "body": " \n"})
	refused(t, err, "missing_field")

	// Work with no issue or PR of its own has nothing to edit.
	thread := e.start(e.request("thread-edit").ID)
	on := commentID(e.must(thread, gh.OpIssueComment, "on", map[string]any{"number": n, "body": "From the thread."}))
	before = append(before[:0:0], bodies()...)
	_, err = e.call(thread, gh.OpCommentEdit, "", map[string]any{"comment_id": on, "body": "Changed."})
	refused(t, err, "no_item")

	after := bodies()
	if len(after) != len(before) {
		t.Fatalf("%d comments, want %d", len(after), len(before))
	}
	for i := range after {
		if after[i].Body != before[i].Body || strings.Contains(after[i].Body, "Changed.") {
			t.Errorf("a refused edit changed comment %d: %q", after[i].ID, after[i].Body)
		}
	}
}

// What Open Conduit itself says about the Work, and the comment a wait is kept
// in, are posted for the Work too, and aren't its agent's to rewrite.
func TestGitHubCommentEditLeavesNoticesAlone(t *testing.T) {
	e := newToolsEnv(t)
	n, w := e.claim("After the other", "", "bug")
	pr := e.fake.OpenPull("First", "", "feature", "o1", ghBob)
	e.park(w.ID, "pr:"+itoa(pr)+":merged")
	e.fake.AddComment(n, ghAlice, "Carry on.")
	e.clock.Add(time.Minute)
	e.sync()
	a := e.start(w.ID)
	var wait int64
	for _, c := range e.agentComments(n) {
		if _, ok := gh.HoldIn(c.Body); ok {
			wait = c.ID
		}
	}
	if wait == 0 {
		t.Fatalf("no comment keeps the wait: %+v", e.agentComments(n))
	}
	_, err := e.call(a, gh.OpCommentEdit, "", map[string]any{"comment_id": wait, "body": "Changed."})
	refusedSaying(t, err, "wait_comment", gh.OpWait)

	m, stopped := e.claim("Fix the footer", "", "bug")
	e.spend(stopped.ID)
	e.converge()
	notices := e.agentComments(m)
	if len(notices) != 1 || !strings.HasPrefix(notices[0].Body, gh.StoppedNotice) {
		t.Fatalf("no notice that the Work stopped: %+v", notices)
	}
	e.fake.AddComment(m, ghAlice, "Try again.")
	e.clock.Add(time.Minute)
	e.sync()
	_, err = e.call(e.start(stopped.ID), gh.OpCommentEdit, "", map[string]any{"comment_id": notices[0].ID, "body": "Changed."})
	refusedSaying(t, err, "not_own_comment", "Open Conduit's own notice")
}

// A PR's own Work, such as a reviewer's, keeps its report on that PR current.
func TestGitHubCommentEditOnAPullRequestsOwnWork(t *testing.T) {
	e := newPullEnv(t)
	pr := e.fake.OpenPull("Bump the parser", "", "bump", "sha1", ghAlice)
	e.sync()
	w, ok := e.workFor(gh.PullRequestKey(pr))
	if !ok {
		t.Fatal("the PR has no Work")
	}
	a := e.start(w.ID)
	id := commentID(e.must(a, gh.OpPRComment, "report", map[string]any{"number": pr, "body": "Safe."}))
	e.must(a, gh.OpCommentEdit, "", map[string]any{"comment_id": id, "body": "Not safe."})
	if got := e.agentComments(pr); len(got) != 1 || !strings.HasPrefix(got[0].Body, "Not safe.") {
		t.Fatalf("the report: %+v", got)
	}
}
