package integration_test

import (
	"context"
	"errors"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// With every slot of the scope taken by long turns, a PR still gets the two
// short turns it has left once its code is written (#1562): the one that marks
// a green draft ready, and the one that reads its approval, after which it
// merges. Nothing that has more to do gets past the limit: not a new issue, not
// failed checks, not a review that asks for changes, and not an approval that
// came with an inline comment. The control is the same scope with no finishing
// slot, where the green draft waits like the rest.
func TestGitHubFinishedPullMergesPastLongTurns(t *testing.T) {
	for name, slots := range map[string]int{"a finishing slot": 1, "none": 0} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			e.limits = func(o *runtime.SchedulerOptions) {
				o.GlobalLimit, o.ScopeLimits = 8, map[domain.ID]int{ghScope: 2}
				if slots > 0 {
					o.FinishingSlots = map[domain.ID]int{ghScope: slots}
				}
			}
			e.compose()
			e.fake.SetMergeRules("main", githubtest.MergeRules{Approvals: 1, Checks: []string{"ci"}})
			full := func(when string, work domain.ID) {
				t.Helper()
				var capacity *runtime.CapacityError
				if _, err := e.scheduler.Start(context.Background(), work); !errors.As(err, &capacity) || capacity.Scope != ghScope {
					t.Fatalf("%s: %v, want the scope's limit to hold it back", when, err)
				}
			}
			// opens has an issue's agent open a draft PR and hand back.
			opens := func(title string) (int, string, domain.Work) {
				t.Helper()
				_, w := e.claim(title, "", "bug")
				a := e.start(w.ID)
				pr := int(e.must(a, gh.OpPRCreate, "pr", map[string]any{"title": title, "body": "Done.", "draft": true})["number"].(float64))
				e.finish(a, handoff("building"))
				yes := true
				e.fake.SetMergeable(pr, &yes)
				e.sync()
				return pr, e.fake.Pull(pr).HeadSHA, w
			}
			pr, head, builder := opens("Fix the header")
			other, otherHead, unfinished := opens("Fix the footer")
			// The merge agent and a build now fill the scope, to the end.
			merger := e.start(e.request("merge-bot").ID)
			_, long := e.claim("Rewrite the parser", "", "bug")
			build := e.start(long.ID)

			e.fake.SetCheck(otherHead, "ci", "completed", "failure")
			e.sync()
			full("failed checks", unfinished.ID)
			_, fresh := e.claim("Add a sitemap", "", "bug")
			full("a new issue", fresh.ID)

			e.fake.SetCheck(head, "ci", "completed", "success")
			e.sync()
			if slots == 0 {
				full("a green draft with no finishing slot", builder.ID)
				return
			}
			a := e.start(builder.ID)
			full("a new issue while one finishes", fresh.ID)
			e.must(a, gh.OpPREdit, "ready", map[string]any{"number": pr, "draft": false})
			e.finish(a, handoff("review"))

			bob := githubtest.User{Login: "bob", Type: "User"}
			e.fake.AddReview(pr, bob, "CHANGES_REQUESTED", "Rename the offset.")
			e.sync()
			full("a review that asks for changes", builder.ID)
			// It gets its turn once there is room, and answers.
			e.finish(build, handoff("review"))
			e.finish(e.start(builder.ID), handoff("review"))
			_, long = e.claim("Rewrite the lexer", "", "bug")
			e.start(long.ID)

			e.fake.AddReview(pr, bob, "APPROVED", "Good now.")
			e.sync()
			merge := map[string]any{"number": pr, "head": head}
			_, err := e.call(merger, gh.OpPRMerge, "", merge)
			refusedSaying(t, err, "work_active", "unread")
			e.finish(e.start(builder.ID), handoff("done"))
			out, err := e.call(merger, gh.OpPRMerge, "", merge)
			if err != nil || decodeMap(t, out)["state"] != "merged" {
				t.Fatalf("merge: %v %v", out, err)
			}
			if got := e.work(long.ID).State; got != domain.WorkRunning {
				t.Fatalf("the long turn is %s, want it still running", got)
			}

			// An approval that came with something to change is no finishing turn.
			e.finish(merger, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}})
			e.finish(e.start(unfinished.ID), handoff("review"))
			e.start(fresh.ID)
			e.fake.AddReview(other, bob, "APPROVED", "Good, with one thing.")
			e.fake.AddReviewComment(other, bob, "Rename this first.", "footer.go", 3)
			e.sync()
			full("an approval with an inline comment", unfinished.ID)
		})
	}
}

// An agent parked on a wait of its own hears its PR's approval as one that
// handed back does: in a finishing slot, past a long turn. The control is a
// comment, which waits for room.
func TestGitHubApprovalFinishesAParkedAgent(t *testing.T) {
	for name, tc := range map[string]struct {
		news   func(e *toolsEnv, pr int, point int64)
		starts bool
	}{
		"approval": {func(e *toolsEnv, pr int, _ int64) {
			e.fake.AddReview(pr, githubtest.User{Login: "bob", Type: "User"}, "APPROVED", "Good.")
		}, true},
		"approval that closes a reply": {func(e *toolsEnv, pr int, point int64) {
			bob := githubtest.User{Login: "bob", Type: "User"}
			e.fake.AddReviewReply(pr, bob, point, "It's a constant already. Resolving.")
			e.fake.ResolveThread(point, "bob")
			e.fake.AddReview(pr, bob, "APPROVED", "")
		}, true},
		"comment": {func(e *toolsEnv, pr int, _ int64) { e.fake.AddComment(pr, ghAlice, "Can the logo move too?") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			e.limits = func(o *runtime.SchedulerOptions) {
				o.ScopeLimits, o.FinishingSlots = map[domain.ID]int{ghScope: 1}, map[domain.ID]int{ghScope: 1}
			}
			e.compose()
			n, builder := e.claim("Fix the header", "", "bug")
			pr := e.fake.OpenPull("Fix the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
			point := e.fake.AddReviewComment(pr, githubtest.User{Login: "bob", Type: "User"}, "Name the offset.", "header.go", 3)
			e.sync()
			e.park(builder.ID)
			_, long := e.claim("Rewrite the parser", "", "bug")
			e.start(long.ID)
			tc.news(e, pr, point)
			e.sync()
			if got := e.work(builder.ID).State; got != domain.WorkReady {
				t.Fatalf("the news left the parked agent %s", got)
			}
			_, err := e.scheduler.Start(context.Background(), builder.ID)
			if tc.starts != (err == nil) || err != nil && !errors.Is(err, runtime.ErrCapacity) {
				t.Fatalf("start: %v, want one %v", err, tc.starts)
			}
		})
	}
}

// A reviewer who asked for changes says in each thread that its point is fixed,
// resolves it and approves (#1659). Those replies ask for no more than the
// approval does, so the last turn still takes a finishing slot past a long
// one, whichever Event comes first, and the PR merges. A reply that may ask
// for something, or that someone else wrote, waits for room, and so does a new
// inline comment.
func TestGitHubApprovalFinishesPastTheRepliesItCloses(t *testing.T) {
	bob, carol := githubtest.User{Login: "bob", Type: "User"}, githubtest.User{Login: "carol", Type: "User"}
	type review struct {
		*toolsEnv
		pr int
		// point is the inline comment bob asked for a change with.
		point int64
	}
	resolved := func(e review) {
		e.fake.AddReviewReply(e.pr, bob, e.point, "Fixed in h1. Resolving.")
		e.fake.ResolveThread(e.point, "bob")
	}
	marked := func(body, work string) string { return gh.WithMarker(body, work, "") }
	for name, tc := range map[string]struct {
		news   func(e review)
		starts bool
		// agent has an agent, on bob's account, ask for the change.
		agent bool
	}{
		"replied, resolved and approved": {func(e review) {
			resolved(e)
			e.fake.AddReview(e.pr, bob, "APPROVED", "Good now.")
		}, true, false},
		"by an agent": {func(e review) {
			e.fake.AddReviewReply(e.pr, bob, e.point, marked("Fixed in h1. Resolving.", "work/reviewer"))
			e.fake.ResolveThread(e.point, "bob")
			e.fake.AddReview(e.pr, bob, "APPROVED", marked("Good now.", "work/reviewer"))
		}, true, true},
		"another agent on its account replied": {func(e review) {
			e.fake.AddReviewReply(e.pr, bob, e.point, marked("The name is still wrong.", "work/other"))
			e.fake.ResolveThread(e.point, "bob")
			e.fake.AddReview(e.pr, bob, "APPROVED", marked("Good now.", "work/reviewer"))
		}, false, true},
		"approved with no text": {func(e review) {
			resolved(e)
			e.fake.AddReview(e.pr, bob, "APPROVED", "")
		}, true, false},
		"heard as it happened": {func(e review) {
			reply := e.fake.AddReviewReply(e.pr, bob, e.point, "Fixed in h1. Resolving.")
			e.hook("pull_request_review_comment", "reply", e.fake.ReviewCommentHook("created", reply))
			e.fake.ResolveThread(e.point, "bob")
			approval := e.fake.AddReview(e.pr, bob, "APPROVED", "Good now.")
			e.hook("pull_request_review", "approval", e.fake.ReviewHook("submitted", e.pr, approval))
		}, true, false},
		"not approved": {resolved, false, false},
		"approved by someone else": {func(e review) {
			resolved(e)
			e.fake.AddReview(e.pr, carol, "APPROVED", "Good.")
		}, false, false},
		"the thread is still open": {func(e review) {
			e.fake.AddReviewReply(e.pr, bob, e.point, "Better. Can the offset go too?")
			e.fake.AddReview(e.pr, bob, "APPROVED", "Good, with one thing.")
		}, false, false},
		"someone else replied as well": {func(e review) {
			resolved(e)
			e.fake.AddReviewReply(e.pr, carol, e.point, "The name is still wrong.")
			e.fake.AddReview(e.pr, bob, "APPROVED", "Good now.")
		}, false, false},
		"a new inline comment came with it": {func(e review) {
			resolved(e)
			e.fake.AddReview(e.pr, bob, "APPROVED", "Good, with one thing.")
			e.fake.AddReviewComment(e.pr, bob, "Rename this first.", "header.go", 9)
		}, false, false},
		"GitHub can't say what is resolved": {func(e review) {
			resolved(e)
			e.fake.AddReview(e.pr, bob, "APPROVED", "Good now.")
			e.fake.Answer("/graphql", 403)
		}, false, false},
		"replied again after approving": {func(e review) {
			resolved(e)
			e.fake.AddReview(e.pr, bob, "APPROVED", "Good now.")
			e.fake.AddReviewReply(e.pr, bob, e.point, "On reflection, rename it.")
		}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			e.limits = func(o *runtime.SchedulerOptions) {
				o.GlobalLimit, o.ScopeLimits, o.FinishingSlots = 8, map[domain.ID]int{ghScope: 2}, map[domain.ID]int{ghScope: 1}
			}
			e.compose()
			e.fake.SetMergeRules("main", githubtest.MergeRules{Approvals: 1})
			n, builder := e.claim("Fix the header", "", "bug")
			e.finish(e.start(builder.ID), handoff("review"))
			pr := e.fake.OpenPull("Fix the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
			yes := true
			e.fake.SetMergeable(pr, &yes)
			e.fake.AddReview(pr, bob, "CHANGES_REQUESTED", "One thing, inline.")
			ask := "Rename the offset."
			if tc.agent {
				ask = marked(ask, "work/reviewer")
			}
			point := e.fake.AddReviewComment(pr, bob, ask, "header.go", 3)
			e.sync()
			e.finish(e.start(builder.ID), handoff("review"))

			merger := e.start(e.request("merge-bot").ID)
			_, long := e.claim("Rewrite the parser", "", "bug")
			e.start(long.ID)
			tc.news(review{e, pr, point})
			e.sync()
			// A later scan sees the same approval, not another version of it.
			e.fake.UnresolveThread(point)
			e.sync()
			for _, a := range e.events() {
				if a.Event.Revises {
					t.Fatalf("a scan made another version of %s", a.Event.DeliveryID)
				}
			}
			a, err := e.scheduler.Start(context.Background(), builder.ID)
			if !tc.starts {
				var capacity *runtime.CapacityError
				if !errors.As(err, &capacity) || capacity.Scope != ghScope {
					t.Fatalf("start: %v, want the scope's limit to hold it back", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("start: %v, want it on the finishing slot", err)
			}
			e.finish(a, handoff("done"))
			out, err := e.call(merger, gh.OpPRMerge, "", map[string]any{"number": pr, "head": "h1"})
			if err != nil || decodeMap(t, out)["state"] != "merged" {
				t.Fatalf("merge: %v %v", out, err)
			}
			if got := e.work(long.ID).State; got != domain.WorkRunning {
				t.Fatalf("the long turn is %s, want it still running", got)
			}
		})
	}
}
