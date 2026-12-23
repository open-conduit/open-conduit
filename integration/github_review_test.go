package integration_test

import (
	"testing"
	"time"

	gh "github.com/open-conduit/open-conduit/extensions/github"
)

// A review is input once: neither dismissing it nor editing it hands it to
// the agent again, by webhook or by reconcile. A new review still arrives.
func TestGitHubReviewIsDeliveredOnce(t *testing.T) {
	for _, push := range []bool{true, false} {
		t.Run(map[bool]string{true: "webhook", false: "reconcile"}[push], func(t *testing.T) {
			e := newToolsEnv(t)
			_, w := e.claim("Header wobbles", "On mobile.")
			pr := e.fake.OpenPull("Fix the header", "Closes #1", "agent/issue-1", "sha1", ghAlice)
			tell := func(action, delivery string, review int64) {
				t.Helper()
				if push {
					if code := e.deliver("pull_request_review", delivery, e.fake.ReviewHook(action, pr, review)); code != 202 {
						t.Fatalf("delivery: %d", code)
					}
					e.route()
				}
				// A scan follows in either case and must agree.
				e.clock.Add(15 * time.Minute)
				e.sync()
			}
			want := func(when string, n int) {
				t.Helper()
				got := 0
				for _, typ := range e.queued(w.ID) {
					if typ == gh.TypeCommentHuman {
						got++
					}
				}
				if got != n {
					t.Fatalf("%s: %d reviews queued, want %d", when, got, n)
				}
			}
			review := e.fake.AddReview(pr, ghAlice, "CHANGES_REQUESTED", "rename it")
			tell("submitted", "r-1", review)
			want("submitted", 1)
			e.fake.EditReview(pr, review, "rename it, please")
			tell("edited", "r-2", review)
			want("edited", 1)
			e.fake.DismissReview(pr, review)
			tell("dismissed", "r-3", review)
			want("dismissed", 1)
			tell("submitted", "r-4", e.fake.AddReview(pr, ghAlice, "COMMENTED", "one more thing"))
			want("a new review", 2)
		})
	}
}
