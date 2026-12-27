package integration_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// The lines a reader on GitHub sees, in the words people were promised.
const (
	byAgent       = "\n\n<sub>Written by an agent running on [Open Conduit](https://openconduit.net/written-by-an-agent/)</sub>"
	byConduit     = "\n\n<sub>Posted by [Open Conduit](https://openconduit.net/)</sub>"
	pullByAgent   = "\n\nOpened by an agent running on [Open Conduit](https://openconduit.net/written-by-an-agent/)"
	pullByConduit = "\n\nPosted by [Open Conduit](https://openconduit.net/)"
)

// newSignedEnv is newToolsEnv whose agent binding runs executor.
func newSignedEnv(t *testing.T, executor string) *toolsEnv {
	t.Helper()
	e := newToolsEnv(t)
	e.executor = executor
	e.putScope(ghScope, ghExtensionConfig())
	return e
}

// attribution sets the entry's connection's own, as a config change does.
func (e *toolsEnv) attribution(on bool) {
	e.t.Helper()
	cfg := `{"api_url":"` + e.fake.URL + `"}`
	if !on {
		cfg = `{"api_url":"` + e.fake.URL + `","attribution":false}`
	}
	c, err := gh.ParseConnection([]byte(cfg))
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.client.Reconfigure(c, func(context.Context, string) (string, error) { return "tok", nil }); err != nil {
		e.t.Fatal(err)
	}
}

// Every kind of write ends with the one line that is true of who wrote it, and
// with attribution off is byte for byte what it was before there was a line.
// Inline comments and replies in a thread never carry one.
func TestGitHubWritesSayWhoWroteThem(t *testing.T) {
	for _, c := range []struct {
		name, executor string
		off            bool
		line, pull     string
		notice         string
	}{
		{name: "a coding agent", executor: "claude-code", line: byAgent, pull: pullByAgent, notice: byConduit},
		{name: "a chat agent", executor: "chat-completions", line: byAgent, pull: pullByAgent, notice: byConduit},
		{name: "a shell job", executor: "shell", line: byConduit, pull: pullByConduit, notice: byConduit},
		{name: "an executor nobody here knows", executor: "fixture", line: byConduit, pull: pullByConduit, notice: byConduit},
		{name: "attribution off", executor: "claude-code", off: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newSignedEnv(t, c.executor)
			e.attribution(!c.off)
			n, w := e.claim("Header wobbles", "", "bug")
			a := e.start(w.ID)
			// is checks a body whole: the text, the line if any, then the mark
			// as it has always been.
			is := func(what, body, text, line string) {
				t.Helper()
				mark := gh.ParseAgent(body)
				if mark == nil || mark.Work != string(w.ID) {
					t.Fatalf("%s isn't marked: %q", what, body)
				}
				if want := gh.WithMarker(text+line, mark.Work, mark.Intent); body != want {
					t.Errorf("%s:\n got %q\nwant %q", what, body, want)
				}
			}

			e.must(a, gh.OpIssueComment, "comment", map[string]any{"body": "Started."})
			is("an issue comment", e.agentComments(n)[0].Body, "Started.", c.line)
			// One the agent signed itself, or copied, isn't signed again.
			if !c.off {
				e.must(a, gh.OpIssueComment, "copied", map[string]any{"body": "Again." + c.line})
				is("a comment that ends with the line", e.agentComments(n)[1].Body, "Again.", c.line)
			}

			filed := e.must(a, gh.OpIssueCreate, "issue", map[string]any{"title": "Follow-up", "body": "Later.", "backlog": true})
			is("an issue", e.fake.Issue(int(filed["number"].(float64))).Body, "Later.", c.line)

			opened := e.must(a, gh.OpPRCreate, "pr", map[string]any{"title": "Steady it", "body": "Steadies it."})
			pr := int(opened["number"].(float64))
			is("a PR's description", e.fake.Issue(pr).Body, "Closes #"+itoa(n)+"\n\nSteadies it.", c.pull)
			e.must(a, gh.OpPRComment, "pr-comment", map[string]any{"number": pr, "body": "Ready."})
			is("a PR comment", e.agentComments(pr)[0].Body, "Ready.", c.line)

			theirs := e.fake.OpenPull("Fix the footer", "", "feature/footer", "f1", ghAlice)
			e.must(a, gh.OpPRReview, "review", map[string]any{"number": theirs, "event": "comment", "body": "One thing.",
				"comments": []map[string]any{{"path": "header.go", "line": 12, "body": "Name this."}}})
			e.must(a, gh.OpPRReview, "approve", map[string]any{"number": theirs, "event": "approve"})
			reviews, inline := e.fake.Reviews(theirs), e.fake.InlineComments(theirs)
			is("a review", reviews[0].Body, "One thing.", c.line)
			is("an approval with no text", reviews[1].Body, "", "")
			is("an inline comment", inline[0].Body, "Name this.", "")
			e.must(a, gh.OpPRReply, "reply", map[string]any{"number": theirs, "comment_id": inline[0].ID, "body": "Named."})
			is("a reply in the thread", e.fake.InlineComments(theirs)[1].Body, "Named.", "")

			// What the agent declares at the end is its own words. What the
			// daemon says once the Work is over isn't.
			before := len(e.agentComments(n))
			e.finish(a, declaring(&extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}, domain.TurnDeclaration{Status: "finished", Comment: "All done."}))
			e.converge()
			said := e.agentComments(n)[before:]
			if len(said) != 2 {
				t.Fatalf("%d comments once it finished, want the agent's and the notice: %+v", len(said), said)
			}
			slices.SortFunc(said, func(a, b githubtest.Comment) int { return strings.Compare(a.Body, b.Body) })
			is("a declared comment", said[0].Body, "All done.", c.line)
			is("the daemon's notice", said[1].Body, gh.FinishedNotice, c.notice)
		})
	}
}

// A PR's description carries the line once however often it is edited and
// whatever is copied into it. The line is no change of its own, so an edit that
// changes nothing else isn't sent, and a PR from before gains it with its next
// real one.
func TestGitHubPREditSignsOnce(t *testing.T) {
	e := newSignedEnv(t, "claude-code")
	e.attribution(false)
	n, w := e.claim("Header wobbles", "", "bug")
	a := e.start(w.ID)
	opened := e.must(a, gh.OpPRCreate, "pr", map[string]any{"title": "Steady it", "body": "Steadies it."})
	pr := int(opened["number"].(float64))
	reads := func(when, text, line string) {
		t.Helper()
		if got, want := e.fake.Issue(pr).Body, "Closes #"+itoa(n)+"\n\n"+text+line+"\n\n<!-- open-conduit:agent work="+string(w.ID)+" -->\n"; got != want {
			t.Fatalf("%s:\n got %q\nwant %q", when, got, want)
		}
	}
	unchanged := func(when, body string) {
		t.Helper()
		before := len(e.fake.Writes())
		if out := e.must(a, gh.OpPREdit, when, map[string]any{"number": pr, "body": body}); out["state"] != "unchanged" || len(e.fake.Writes()) != before {
			t.Fatalf("%s: %v, %d writes", when, out, len(e.fake.Writes())-before)
		}
	}
	shown := func() string {
		t.Helper()
		body := e.must(a, gh.OpPRView, "", map[string]any{"number": pr})["body"].(string)
		if strings.Contains(body, "openconduit.net") {
			t.Fatalf("the agent is shown the line: %q", body)
		}
		return body
	}

	reads("opened with attribution off", "Steadies it.", "")
	e.attribution(true)
	unchanged("only the line would be new", shown())
	reads("still as it was", "Steadies it.", "")
	e.must(a, gh.OpPREdit, "title", map[string]any{"number": pr, "title": "Steady the header"})
	reads("a new title", "Steadies it.", "")

	for i, text := range []string{"Steadies it twice.", "Steadies it for good."} {
		e.must(a, gh.OpPREdit, "edit-"+itoa(i), map[string]any{"number": pr, "body": text})
		reads("an edit", text, pullByAgent)
	}
	unchanged("the body as the agent is shown it", shown())
	unchanged("the body as GitHub has it", e.fake.Issue(pr).Body)
	e.must(a, gh.OpPREdit, "copied", map[string]any{"number": pr, "body": strings.Replace(e.fake.Issue(pr).Body, "for good", "again", 1)})
	reads("the whole body copied and changed", "Steadies it again.", pullByAgent)

	e.attribution(false)
	unchanged("only the line would go", shown())
	e.must(a, gh.OpPREdit, "off", map[string]any{"number": pr, "body": "Steadies it, quietly."})
	reads("an edit with attribution off", "Steadies it, quietly.", "")
}

// Each connection has its own say: a binding that writes as its own connection
// is signed, or not, as that one sets.
func TestGitHubAttributionIsTheWritersOwn(t *testing.T) {
	e := newSignedEnv(t, "claude-code")
	e.fake.AddToken("tok-reviewer")
	e.connMu.Lock()
	e.connections = map[string]string{"github-reviewer": "tok-reviewer"}
	e.connMu.Unlock()
	e.attribution(false)
	n, w := e.claim("Header wobbles", "", "bug")
	e.mu.Lock()
	e.connection = "github-reviewer"
	e.mu.Unlock()
	a := e.start(w.ID)
	e.must(a, gh.OpIssueComment, "c", map[string]any{"body": "Looks right."})
	if body := e.agentComments(n)[0].Body; !strings.HasPrefix(body, "Looks right."+byAgent) {
		t.Fatalf("written as a connection that signs: %q", body)
	}
}

// A comment whose answer was lost is found again, line and all, and one GitHub's
// rate limit kept back is still the agent's when a pass posts it, whoever has
// the Work by then.
func TestGitHubLateCommentIsStillTheAgents(t *testing.T) {
	e := newSignedEnv(t, "claude-code")
	n, w := e.claim("Header wobbles", "", "bug")
	path := "/repos/" + ghRepo + "/issues/" + itoa(n) + "/comments"
	says := func(when string, want ...string) {
		t.Helper()
		mine := e.agentComments(n)
		if len(mine) != len(want) {
			t.Fatalf("%s: %d comments, want %d: %+v", when, len(mine), len(want), mine)
		}
		for i, c := range mine {
			if !strings.HasPrefix(c.Body, want[i]+"\n\n<!--") {
				t.Fatalf("%s: comment %d is %q, want %q", when, i, c.Body, want[i])
			}
		}
	}

	a := e.start(w.ID)
	e.fake.LoseNextResponse(path, 1)
	if out := e.must(a, gh.OpIssueComment, "lost", map[string]any{"body": "Started."}); out["state"] != "pending" {
		t.Fatalf("lost: %v", out)
	}
	e.finish(a, nil)
	e.clock.Add(31 * time.Second)
	if res := e.converge(); res.Recovered != 1 {
		t.Fatalf("recovery: %+v", res)
	}
	says("after a lost answer", "Started."+byAgent)

	e.says(n, "again", "Once more, please.")
	b := e.start(w.ID)
	e.fake.RateLimitPath(path, e.clock.Now().Add(time.Minute))
	if out := e.must(b, gh.OpIssueComment, "late", map[string]any{"body": "Ready."}); out["state"] != "pending" {
		t.Fatalf("kept back: %v", out)
	}
	e.finish(b, nil)
	e.executor = "shell"
	e.putScope(ghScope, ghExtensionConfig())
	e.says(n, "and-again", "And run the script.")
	c := e.start(w.ID)
	if got := e.work(w.ID).LatestExecutor; got != "shell" {
		t.Fatalf("the Work is %s's, want shell's", got)
	}
	e.clock.Add(2 * time.Minute)
	e.converge()
	says("posted by a pass", "Started."+byAgent, "Ready."+byAgent)
	e.must(c, gh.OpIssueComment, "ran", map[string]any{"body": "Ran."})
	says("the script's own", "Started."+byAgent, "Ready."+byAgent, "Ran."+byConduit)
	e.finish(c, nil)
}
