package integration_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	gh "github.com/open-conduit/open-conduit/extensions/github"
)

// clientResultLimit is the longest tool result, in characters, that Claude
// Code (2.1.358) shows an agent; it moves a longer one into a file.
const clientResultLimit = 50_000

// A merge bot has no files or shell, only the toolbelt. It reads an issue's
// and a PR's threads of hundreds of comments, each reply short enough to be
// shown: the body and the newest comments first, then every other comment.
func TestGitHubLongThreadsAreReadInParts(t *testing.T) {
	e := newToolsEnv(t)
	n, owner := e.claim("Header wobbles", "It wobbles on scroll.", "bug")
	pr := e.fake.OpenPull("Steady the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
	text := strings.Repeat("The header still wobbles when I scroll. ", 40)
	want := map[string]map[string]bool{gh.OpIssueView: {}, gh.OpPRView: {}}
	for i := range 300 {
		body := fmt.Sprintf("Point %d. %s", i, strings.TrimSpace(text))
		e.fake.AddComment(n, ghAlice, body)
		want[gh.OpIssueView][body] = true
		switch i % 3 {
		case 0:
			e.fake.AddComment(pr, ghAlice, body)
		case 1:
			e.fake.AddReviewComment(pr, ghAlice, body, "header.go", 12)
		default:
			e.fake.AddReview(pr, ghAlice, "COMMENTED", body)
		}
		want[gh.OpPRView][body] = true
	}
	a := e.start(e.request("merge").ID)

	for op, number := range map[string]int{gh.OpIssueView: n, gh.OpPRView: pr} {
		in := map[string]any{"number": number}
		got := map[string]bool{}
		for replies := 1; ; replies++ {
			out := e.must(a, op, "", in)
			shown, err := json.MarshalIndent(map[string]any{"schema": gh.SchemaTool, "data": out}, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			if n := len(client.PlainJSON(shown)); n > clientResultLimit {
				t.Fatalf("%s reply %d has %d characters", op, replies, n)
			}
			comments := out["comments"].([]any)
			if replies == 1 {
				last := comments[len(comments)-1].(map[string]any)["body"].(string)
				if out["body"] == "" || !strings.HasPrefix(last, "Point 299.") || out["total_comments"] != float64(300) || !strings.Contains(out["note"].(string), op) {
					t.Fatalf("%s's first reply ends at %.20q: %v", op, last, out["note"])
				}
			}
			for _, c := range comments {
				body := c.(map[string]any)["body"].(string)
				if got[body] || !want[op][body] {
					t.Fatalf("%s gave %.20q twice, or it is no comment", op, body)
				}
				got[body] = true
			}
			if out["next"] == nil {
				break
			}
			if replies > 100 {
				t.Fatalf("%s never ends", op)
			}
			in["next"] = out["next"]
		}
		if len(got) != 300 {
			t.Fatalf("%s reached %d of 300 comments", op, len(got))
		}
	}

	// next from one thread doesn't read on in another.
	first := e.must(a, gh.OpIssueView, "", map[string]any{"number": n})
	_, err := e.call(a, gh.OpPRView, "", map[string]any{"number": pr, "next": first["next"]})
	refused(t, err, "thread_changed")
	e.finish(a, nil)

	// Negative control: a short thread comes whole in one reply.
	short := e.fake.OpenIssue("Footer wobbles", "It wobbles too.", ghAlice)
	e.fake.AddComment(short, ghAlice, "Only on mobile.")
	b := e.start(owner.ID)
	out := e.must(b, gh.OpIssueView, "", map[string]any{"number": short})
	if out["next"] != nil || out["note"] != nil || out["total_comments"] != nil || out["body"] != "It wobbles too." || len(out["comments"].([]any)) != 1 {
		t.Fatalf("short thread: %v", out)
	}
	e.finish(b, nil)
}
