package github

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// A comment observed again is the version of it already accepted, whatever its
// author has become since and without asking GitHub: one accepted before
// standings were recorded, and a review accepted as an edit of another, too.
func TestObservedCommentKeepsTheStandingItWasAcceptedWith(t *testing.T) {
	at := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	key := domain.CorrelationKey{Source: "github/o/r", ExternalID: "pr/4"}
	comment := rawComment{ID: 7, Body: "x", User: rawUser{Login: "mallory", Type: "User"}, Association: "OWNER", CreatedAt: &at, SubmittedAt: &at}
	// observe is the comment's observation while the host has accepted the
	// delivery accept picks from those that would be the same comment.
	observe := func(kind string, accept func([]string) string) (CommentPayload, string, []string) {
		t.Helper()
		var offered []string
		n := &normalizer{s: Settings{Namespace: "github/o/r", Repo: "o/r", Authors: DefaultAdmitAuthors}, m: newMemo(),
			accepted: func(_ context.Context, deliveries []string) (string, error) {
				offered = deliveries
				return accept(deliveries), nil
			}}
		o, err := n.commentObservation(context.Background(), kind, 4, comment, key)
		if err != nil {
			t.Fatal(err)
		}
		var p CommentPayload
		if err := json.Unmarshal(o.Event.Data.Data, &p); err != nil {
			t.Fatal(err)
		}
		return p, o.Event.DeliveryID, offered
	}
	nothing := func([]string) string { return "" }
	for _, kind := range []string{KindPullRequest, KindReviewComment, KindReview} {
		p, fresh, offered := observe(kind, nothing)
		if p.Standing != StandingAuthor || !slices.Contains(offered, fresh) {
			t.Fatalf("a new %s: standing %q, delivery %s of %v", kind, p.Standing, fresh, offered)
		}
		if slices.Sort(offered); len(slices.Compact(offered)) != map[bool]int{false: 6, true: 12}[kind == KindReview] {
			t.Fatalf("a %s may have been accepted as any of %v", kind, offered)
		}
		seen := map[string]bool{}
		for i := range 6 {
			p, delivery, all := observe(kind, func(all []string) string { return all[i] })
			if delivery != all[i] || seen[delivery] {
				t.Fatalf("a %s accepted as %s was observed as %s", kind, all[i], delivery)
			}
			seen[delivery] = true
			if i == 0 && p.Standing != "" {
				t.Fatalf("a %s from before standings has %q", kind, p.Standing)
			}
		}
	}
	// settleReviews marks the edit again, as it did when it was accepted.
	p, _, _ := observe(KindReview, func(all []string) string { return all[len(all)-1] })
	if p.Standing != StandingOther || p.Edited {
		t.Fatalf("an edited review: %+v", p)
	}
}

// A thread asks who is speaking only of the comments a reply gives, and the
// answer never makes the reply longer than an agent can read.
func TestThreadAsksOnlyAboutTheCommentsItGives(t *testing.T) {
	var asked []int64
	th := testThread("It wobbles.")
	th.admits = func(c commentView) bool { asked = append(asked, c.ID); return c.ID%2 == 0 }
	for i := range 400 {
		body := strings.Repeat("word ", 300) + "\n<!-- open-conduit:agent work=work/" + fmt.Sprint(i) + " -->"
		th.comments = append(th.comments, view(KindIssue, rawComment{ID: int64(i), Body: body, User: rawUser{Login: "u"}, CreatedAt: &[]time.Time{time.Unix(int64(1000+i), 0)}[0]}, "reply"))
	}
	given, next := 0, ""
	for {
		asked = nil
		out := readPart(t, th, next)
		cs := out["comments"].([]commentView)
		if len(asked) != len(cs) || len(cs) == len(th.comments) {
			t.Fatalf("asked about %d comments to give %d of %d", len(asked), len(cs), len(th.comments))
		}
		for _, c := range cs {
			if admitted := c.ID%2 == 0; c.NotAdmitted == admitted || (c.Agent != "") != admitted {
				t.Fatalf("comment %d: %+v", c.ID, c)
			}
		}
		given += len(cs)
		if next, _ = out["next"].(string); next == "" {
			break
		}
	}
	if given < len(th.comments) {
		t.Fatalf("gave %d of %d comments", given, len(th.comments))
	}
}
