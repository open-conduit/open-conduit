package integration_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// An agent closes its own issue and finishes in the same turn: the issue
// closes once, for the reason given, with no word that it is still open and no
// new Work when the close is observed (#1450).
func TestGitHubIssueClose(t *testing.T) {
	for reason, in := range map[string]map[string]any{"completed": {}, "not_planned": {"reason": "not_planned"}} {
		t.Run(reason, func(t *testing.T) {
			e := newToolsEnv(t)
			n, w := e.claim("Which provider?", "Report, then close this.", "bug")
			a := e.start(w.ID)
			_, err := e.call(a, gh.OpIssueClose, "", map[string]any{"reason": "bored"})
			refusedSaying(t, err, "invalid_reason", "completed, not_planned")
			_, err = e.call(a, gh.OpIssueClose, "", map[string]any{"number": n})
			refused(t, err, "invalid_input") // only its own, so there is none to name
			if e.fake.Issue(n).State != "open" {
				t.Fatal("a refused call closed the issue")
			}
			if out := e.must(a, gh.OpIssueClose, "", in); out["state"] != "closed" || out["number"] != float64(n) {
				t.Fatalf("close: %v", out)
			}
			if i := e.fake.Issue(n); i.State != "closed" || i.StateReason != reason {
				t.Fatalf("issue after the close: %s %s", i.State, i.StateReason)
			}
			if out := e.must(a, gh.OpIssueClose, "again", in); out["state"] != "already_closed" {
				t.Fatalf("second close: %v", out)
			}
			e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Data: statusData("finished")}})
			e.converge()
			e.sync()
			e.converge()
			if got := e.work(w.ID); got.State != domain.WorkCompleted {
				t.Fatalf("Work after its turn: %s", got.State)
			}
			if labels, said := e.fake.Labels(n), e.fake.Comments(n); !equal(labels, "bug") || len(said) != 0 {
				t.Fatalf("the closed issue has labels %v and comments %+v", labels, said)
			}
			if works := e.issueWorks(n); works != 1 {
				t.Fatalf("the closed issue has had %d Works, want 1", works)
			}
		})
	}
}

// Work still open when its issue closes hears of the close, though its own
// call made it.
func TestGitHubIssueCloseIsNews(t *testing.T) {
	e := newToolsEnv(t)
	_, w := e.claim("Which provider?", "", "bug")
	a := e.start(w.ID)
	e.must(a, gh.OpIssueClose, "", map[string]any{})
	e.finish(a, handoff("done"))
	e.sync()
	if q := e.queued(w.ID); !slices.Equal(q, issueClosed) {
		t.Fatalf("queued: %v, want the close", q)
	}
}

// Only the Work that owns the issue closes it: not Work without one, an
// acknowledgement, or Work whose issue has been reopened since, which another
// Work owns.
func TestGitHubIssueCloseIsForTheIssuesOwnWork(t *testing.T) {
	e := newToolsEnv(t)
	_, err := e.call(e.start(e.request("thread-close").ID), gh.OpIssueClose, "", map[string]any{})
	refused(t, err, "no_issue")

	n, w := e.claim("Which provider?", "", "bug")
	a := e.start(w.ID)
	again := e.reopenIssue(n)
	_, err = e.call(a, gh.OpIssueClose, "", map[string]any{})
	refused(t, err, "issue_reopened")
	if e.fake.Issue(n).State != "open" {
		t.Fatal("the reopened issue was closed")
	}
	e.sync()
	second, ok := e.workFor(again)
	if !ok {
		t.Fatal("the reopened issue has no Work")
	}
	if out := e.must(e.start(second.ID), gh.OpIssueClose, "", map[string]any{}); out["state"] != "closed" || e.fake.Issue(n).State != "closed" {
		t.Fatalf("close by the reopened issue's Work: %v", out)
	}

	acks := newAckEnv(t)
	m := acks.fake.OpenIssue("Header wobbles", "", ghMallory)
	acks.fake.SetAssociation(m, "NONE")
	acks.sync()
	ack, ok := acks.workFor(gh.IssueAckKey(m))
	if !ok {
		t.Fatal("no acknowledgement Work")
	}
	_, err = acks.call(acks.start(ack.ID), gh.OpIssueClose, "", map[string]any{})
	refused(t, err, "acknowledgement")
	if acks.fake.Issue(m).State != "open" {
		t.Fatal("an acknowledgement closed the issue")
	}
}

// The close goes out as the binding's own connection. GitHub's refusal says
// what is missing, and a dry run closes nothing.
func TestGitHubIssueCloseWrites(t *testing.T) {
	e := newToolsEnv(t)
	e.fake.AddToken("tok-own")
	e.fake.SetIdentity("tok-own", githubtest.User{Login: "own[bot]", Type: "Bot"})
	e.connMu.Lock()
	e.connections = map[string]string{"github-own": "tok-own"}
	e.connMu.Unlock()
	e.mu.Lock()
	e.connection, e.settings.Projection.DryRun = "github-own", true
	e.mu.Unlock()
	n, w := e.claim("Which provider?", "", "bug")
	a := e.start(w.ID)
	before := len(e.fake.Writes())
	if out := e.must(a, gh.OpIssueClose, "dry", map[string]any{}); out["state"] != "dry_run" || out["note"] != "dry run: would close #"+itoa(n)+" as completed" {
		t.Fatalf("dry run: %v", out)
	}
	if len(e.fake.Writes()) != before || e.fake.Issue(n).State != "open" {
		t.Fatal("a dry run wrote")
	}
	e.mu.Lock()
	e.settings.Projection.DryRun = false
	e.mu.Unlock()

	e.fake.RefuseNext("/repos/"+ghRepo+"/issues/"+itoa(n), 403, "Resource not accessible by integration")
	_, err := e.call(a, gh.OpIssueClose, "", map[string]any{})
	refusedSaying(t, err, "github_forbidden", "close issues", "Issues write")
	if e.fake.Issue(n).State != "open" {
		t.Fatal("a refused close closed the issue")
	}
	if out := e.must(a, gh.OpIssueClose, "", map[string]any{}); out["state"] != "closed" {
		t.Fatalf("close: %v", out)
	}
	writes := e.fake.Writes()
	if last := writes[len(writes)-1]; last.Method != "PATCH" || !strings.HasSuffix(last.Path, "/issues/"+itoa(n)) || last.Token != "tok-own" {
		t.Fatalf("the close went out as %s: %s %s", last.Token, last.Method, last.Path)
	}
}
