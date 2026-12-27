package github

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

const testMark = "<!-- open-conduit:agent work=work/1 intent=i1 -->"

func TestSignEndsABodyWithOneLine(t *testing.T) {
	for name, c := range map[string]struct {
		body  string
		agent bool
		want  string
	}{
		"an agent's":            {"Done.\n", true, "Done.\n\n" + agentWrote},
		"anyone else's":         {"Done.", false, "Done.\n\n" + conduitWrote},
		"already signed":        {"Done.\n\n" + agentWrote + "\n", true, "Done.\n\n" + agentWrote},
		"signed twice":          {"Done.\n\n" + agentWrote + "\n\n" + agentWrote, true, "Done.\n\n" + agentWrote},
		"signed as another":     {"Done.\n\n" + agentWrote, false, "Done.\n\n" + conduitWrote},
		"signed by GitHub's UI": {"Done.\r\n\r\n" + agentWrote + "\r\n", true, "Done.\n\n" + agentWrote},
		"no text":               {" \n", true, " \n"},
		"quotes the line":       {"> " + agentWrote + "\n\nWhy?", true, "> " + agentWrote + "\n\nWhy?\n\n" + agentWrote},
		"shows the line":        {"It reads:\n\n" + agentWrote + "\n\nat the end.", true, "It reads:\n\n" + agentWrote + "\n\nat the end.\n\n" + agentWrote},
	} {
		if got := sign(c.body, c.agent); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// What is left of a body once its line is out is what it was written as, its
// mark included. A line that isn't where this package puts it stays.
func TestUnsignedLeavesTheRest(t *testing.T) {
	for name, c := range map[string][2]string{
		"unsigned":         {"Done.\n\n" + testMark + "\n", "Done.\n\n" + testMark + "\n"},
		"a comment":        {"Done.\n\n" + agentWrote + "\n\n" + testMark + "\n", "Done.\n\n" + testMark + "\n"},
		"a daemon's":       {"Done.\n\n" + conduitWrote + "\n\n" + testMark, "Done.\n\n" + testMark},
		"a PR":             {"Done.\n\n" + agentOpened + "\n\n" + testMark, "Done.\n\n" + testMark},
		"a script's PR":    {"Done.\n\n" + conduitOpened, "Done.\n\n"},
		"text added after": {"Done.\n\n" + agentWrote + "\n\n" + testMark + "\n\nEdit: twice.", "Done.\n\n" + testMark + "\n\nEdit: twice."},
		"an example":       {"It reads:\n\n" + agentWrote + "\n\nat the end.", "It reads:\n\n" + agentWrote + "\n\nat the end."},
		"mid-sentence":     {"It ends " + agentWrote, "It ends " + agentWrote},
	} {
		if got := unsigned(c[0]); got != c[1] {
			t.Errorf("%s: %q, want %q", name, got, c[1])
		}
	}
}

func TestPullDescriptionIsSignedOnce(t *testing.T) {
	const plain = "Fixes it.\n\n<!-- open-conduit:agent work=work/1 -->\n"
	signed := "Fixes it.\n\n" + agentOpened + "\n\n<!-- open-conduit:agent work=work/1 -->\n"
	if strings.Contains(agentOpened+conduitOpened, "<") {
		t.Error("a PR's description can become a commit's message, which shows HTML as it is")
	}
	for name, body := range map[string]string{"new": "Fixes it.", "read back": signed, "from before": plain, "copied whole, then signed again": signed + "\n" + agentOpened} {
		if got := withPullMarker(body, "work/1", true, true); got != signed {
			t.Errorf("%s: %q, want %q", name, got, signed)
		}
		if got := withPullMarker(body, "work/1", false, true); got != plain {
			t.Errorf("%s, with attribution off: %q, want %q", name, got, plain)
		}
	}
}

// Another tool may add a footer of its own after the line and the mark. A body
// copied with it still has the line once, last.
func TestPullDescriptionWithAnothersFooterIsSignedOnce(t *testing.T) {
	const footer = "<!-- other:footer -->\n---\nOpen in Other"
	body := withPullMarker("Fixes it.", "work/1", true, true) + "\n" + footer
	for range 3 {
		body = withPullMarker(body, "work/1", true, true)
		if text, ok := strings.CutSuffix(body, footer+"\n\n"+agentOpened+"\n\n<!-- open-conduit:agent work=work/1 -->\n"); !ok || strings.TrimSpace(text) != "Fixes it." {
			t.Fatalf("%q", body)
		}
	}
}

// The links stay in other people's repositories for good, and are the same for
// everyone.
func TestSignatureLinksCarryNothing(t *testing.T) {
	for _, line := range []string{agentWrote, conduitWrote, agentOpened, conduitOpened} {
		_, link, _ := strings.Cut(line, "](")
		link, _, _ = strings.Cut(link, ")")
		if link != "https://openconduit.net/" && link != "https://openconduit.net/written-by-an-agent/" {
			t.Errorf("%q links to %q", line, link)
		}
	}
}

func TestIsAgent(t *testing.T) {
	for executor, want := range map[string]bool{"claude-code": true, "codex": true, "antigravity": true, "chat-completions": true,
		"shell": false, "human": false, HoldExecutor: false, "acme-agent": false, "": false} {
		if isAgent(executor) != want {
			t.Errorf("isAgent(%q) is %t", executor, !want)
		}
	}
}

// Agents and the web view are told who wrote something, so neither is shown
// the line that says it to a reader on GitHub.
func TestSignatureIsNotShown(t *testing.T) {
	body := "Done.\n\n" + agentWrote + "\n\n" + testMark + "\n"
	if v := view(KindIssue, rawComment{Body: body}, ""); v.Body != "Done.\n\n"+testMark || v.Agent != "agent on work/1" {
		t.Errorf("github.issue.view shows %+v", v)
	}
	comment, _ := json.Marshal(CommentPayload{ID: 1, Kind: KindReview, Number: 3, Author: "bot", Body: body, Agent: &Agent{Work: "work/1"}, Standing: StandingConnection})
	pull, _ := json.Marshal(PullPayload{Number: 3, Title: "fix: it", Body: "Fixes it.\n\n" + agentOpened + "\n\n" + testMark})
	for _, e := range []domain.Event{
		{Type: TypeCommentAgent, Data: domain.Payload{Schema: SchemaComment, Data: comment}},
		{Type: TypePullOpen, Data: domain.Payload{Schema: SchemaPull, Data: pull}},
	} {
		text, ok := RenderEvent(e, nil)
		if !ok || strings.Contains(text, "openconduit.net") || !strings.Contains(text, "> ") {
			t.Errorf("a turn is handed %q (%t)", text, ok)
		}
	}
	d, ok := DescribeEvent(domain.Work{ID: "work/1"}, domain.Event{Type: TypeCommentAgent, Data: domain.Payload{Schema: SchemaComment, Data: comment}}, func(*Agent, int64) domain.ID { return "" })
	if !ok || d.Text != "Done." {
		t.Errorf("the web view shows %q (%t)", d.Text, ok)
	}
	if !(CommentPayload{Kind: KindReview, Body: "\n\n" + testMark}).bareReview() {
		t.Error("an approval with no text no longer reads as one")
	}
}

func TestConnectionAttribution(t *testing.T) {
	client := func(cfg string) *Client {
		c, err := ParseConnection([]byte(cfg))
		if err != nil {
			t.Fatal(err)
		}
		out, err := NewClient(c, func(context.Context, string) (string, error) { return "tok", nil }, ClientOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	on, off := client(`{}`), client(`{"attribution":false}`)
	if !on.Signs() || !client(`{"attribution":true}`).Signs() || off.Signs() {
		t.Fatal("attribution is on unless the connection turns it off")
	}
	if notes := driftNotes(on, client(`{"attribution":true}`)); len(notes) != 0 {
		t.Errorf("drift between the default and itself: %v", notes)
	}
	if notes := driftNotes(on, off); len(notes) != 1 || !strings.Contains(notes[0], "attribution true, the config says false") {
		t.Errorf("doctor on a connection still signing: %v", notes)
	}
	// A changed setting takes effect on the running client's next write.
	cfg, _ := ParseConnection([]byte(`{"attribution":false}`))
	if err := on.Reconfigure(cfg, func(context.Context, string) (string, error) { return "tok", nil }); err != nil || on.Signs() {
		t.Errorf("still signing once turned off (%v)", err)
	}
}
