package integration_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

var ghBob = githubtest.User{Login: "bob", Type: "User"}

// told is ev as the extension words it for the agent it wakes.
func (e *toolsEnv) told(ev domain.Event) string {
	e.t.Helper()
	x := gh.New()
	if err := x.Start(context.Background(), inproc.Host{Store: e.store, Now: e.clock.Now}); err != nil {
		e.t.Fatal(err)
	}
	text, ok := x.Render(context.Background(), ev)
	if !ok {
		e.t.Fatalf("%s isn't rendered", ev.Type)
	}
	return text
}

// last is the latest accepted Event of typ.
func (e *toolsEnv) last(typ string) (ev domain.Event) {
	e.t.Helper()
	for _, a := range e.events() {
		if a.Event.Type == typ {
			ev = a.Event
		}
	}
	if ev.ID == "" {
		e.t.Fatalf("no %s", typ)
	}
	return ev
}

// pushReview delivers review's webhook, then routes it.
func (e *toolsEnv) pushReview(pr int, review int64, action string) {
	e.t.Helper()
	if code := e.deliver("pull_request_review", action+"-"+itoa(int(review)), e.fake.ReviewHook(action, pr, review)); code != 202 {
		e.t.Fatalf("delivery: %d", code)
	}
	e.route()
	if err := e.scheduler.ReconcileSubscriptions(context.Background(), 50); err != nil {
		e.t.Fatal(err)
	}
	e.route()
}

// A person approving a PR without writing anything wakes the agent waiting to
// merge it, once, whichever of the webhook and the scan brings it first. The
// agent is told who approved and merges, with no turn from the PR's own agent,
// whether that one is parked on a wait or not (#1412).
func TestGitHubApprovalWithNoTextWakesTheMerge(t *testing.T) {
	for name, tc := range map[string]struct{ scanFirst, parked bool }{
		"webhook first": {}, "scan first": {scanFirst: true},
		"webhook first, author parked": {parked: true}, "scan first, author parked": {scanFirst: true, parked: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			e.fake.SetMergeRules("main", githubtest.MergeRules{Approvals: 1})
			n, builder := e.claim("Header wobbles", "", "bug")
			pr := e.fake.OpenPull("Fix the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
			yes := true
			e.fake.SetMergeable(pr, &yes)
			if tc.parked {
				e.park(builder.ID)
			} else {
				e.finish(e.start(builder.ID), handoff("review"))
			}
			e.sync()

			merger := e.request("merge-bot")
			m := e.start(merger.ID)
			merge := map[string]any{"number": pr, "head": "h1"}
			_, err := e.call(m, gh.OpPRMerge, "", merge)
			refused(t, err, "blocked")
			e.must(m, gh.OpWait, "park", map[string]any{"conditions": []string{"pr:" + itoa(pr) + ":commented"}, "reason": "It needs an approval."})
			e.finish(m, handoff("done"))
			e.sync()
			if got := e.work(merger.ID); got.State != domain.WorkWaiting {
				t.Fatalf("not parked: %v", got.State)
			}

			review := e.fake.AddReview(pr, ghBob, "APPROVED", "")
			ways := []func(){func() { e.pushReview(pr, review, "submitted") }, e.sync}
			if tc.scanFirst {
				ways[0], ways[1] = ways[1], ways[0]
			}
			for i, way := range ways {
				if way(); e.work(merger.ID).State != domain.WorkReady {
					t.Fatalf("after way %d: %v", i+1, e.work(merger.ID).State)
				}
				if comments, wakes := e.countType(gh.TypeCommentHuman), e.countType(gh.TypeDependencyMet); comments != 1 || wakes != 1 {
					t.Fatalf("after way %d: %d Events for the approval and %d wakes, want 1 each", i+1, comments, wakes)
				}
			}
			if a := e.comment(review); a.RoutedWorkID != builder.ID {
				t.Fatalf("the approval is in the history of %q, want the PR's own agent's", a.RoutedWorkID)
			}
			if text := e.told(e.last(gh.TypeDependencyMet)); !strings.Contains(text, "That has happened: bob approved PR #"+itoa(pr)+".") {
				t.Fatalf("the wake reads:\n%s", text)
			}

			out, err := e.call(e.start(merger.ID), gh.OpPRMerge, "", merge)
			if err != nil || decodeMap(t, out)["state"] != "merged" {
				t.Fatalf("merge: %v %v", out, err)
			}
			var turns int
			e.read(func(tx storage.Tx) error {
				xs, err := tx.ListExecutions(builder.ID)
				turns = len(xs)
				return err
			})
			if q := e.queued(builder.ID); turns != 1 || len(q) != 0 {
				t.Fatalf("the PR's own agent took %d turns and has %v queued, want 1 and nothing", turns, q)
			}
		})
	}
}

// An agent's approval with no text, which carries only its mark, takes no turn
// from the PR's own agent either, parked or not.
func TestGitHubAgentsApprovalWithNoTextTakesNoTurn(t *testing.T) {
	for name, parked := range map[string]bool{"handed back": false, "parked": true} {
		t.Run(name, func(t *testing.T) {
			e := newToolsEnv(t)
			n, builder := e.claim("Header wobbles", "", "bug")
			pr := e.fake.OpenPull("Fix the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
			if parked {
				e.park(builder.ID)
			} else {
				e.finish(e.start(builder.ID), handoff("review"))
			}
			was := e.work(builder.ID).State
			e.must(e.start(e.request("reviewer").ID), gh.OpPRReview, "", map[string]any{"number": pr, "event": "approve"})
			e.sync()
			if e.countType(gh.TypeCommentAgent) == 0 {
				t.Fatal("the approval was not recorded")
			}
			if got, q := e.work(builder.ID).State, e.queued(builder.ID); got != was || len(q) != 0 {
				t.Fatalf("the PR's own agent went from %v to %v with %v queued", was, got, q)
			}
		})
	}
}

// The other reviews with no text still end no wait: a pending one, a
// dismissed approval, and the one GitHub wraps an inline comment in, whose
// comment ends it once.
func TestGitHubOtherReviewsWithNoTextWakeNothing(t *testing.T) {
	e := newToolsEnv(t)
	pr := e.fake.OpenPull("Elsewhere", "", "elsewhere", "s1", ghAlice)
	_, w := e.claim("Header wobbles", "", "bug")
	e.park(w.ID, "pr:"+itoa(pr)+":commented")
	tell := func(state, action string, dismiss bool) {
		t.Helper()
		review := e.fake.AddReview(pr, ghBob, state, "")
		if dismiss {
			e.fake.DismissReview(pr, review)
		}
		e.pushReview(pr, review, action)
		e.sync()
		if got := e.work(w.ID); got.State != domain.WorkWaiting || e.countType(gh.TypeCommentHuman) != 0 {
			t.Fatalf("%s %s: %v with %d Events recorded", action, state, got.State, e.countType(gh.TypeCommentHuman))
		}
	}
	tell("PENDING", "submitted", false)
	tell("APPROVED", "dismissed", true)
	tell("COMMENTED", "submitted", false)
	e.fake.AddReviewComment(pr, ghBob, "Why this offset?", "header.go", 12)
	e.sync()
	e.sync()
	if got := e.work(w.ID); got.State != domain.WorkReady || e.countType(gh.TypeCommentHuman) != 1 || e.countType(gh.TypeDependencyMet) != 1 {
		t.Fatalf("%v with %d comments and %d wakes, want ready with 1 each", got.State, e.countType(gh.TypeCommentHuman), e.countType(gh.TypeDependencyMet))
	}
}

// Text added to an approval that had none is the first its PR's agent hears
// of the review, so it takes a turn for it.
func TestGitHubTextAddedToAnApprovalIsHeard(t *testing.T) {
	e := newToolsEnv(t)
	n, builder := e.claim("Header wobbles", "", "bug")
	pr := e.fake.OpenPull("Fix the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
	e.finish(e.start(builder.ID), handoff("review"))
	review := e.fake.AddReview(pr, ghBob, "APPROVED", "")
	e.pushReview(pr, review, "submitted")
	e.sync()
	if q := e.queued(builder.ID); len(q) != 0 {
		t.Fatalf("the approval alone queued %v", q)
	}
	e.fake.EditReview(pr, review, "Please rename the offset first.")
	e.pushReview(pr, review, "edited")
	e.sync()
	if q := e.queued(builder.ID); len(q) != 1 || q[0] != gh.TypeCommentHuman {
		t.Fatalf("the text queued %v", q)
	}
}

// An issue held for a reply on a PR starts on an approval with no text, and
// its first turn is told who approved.
func TestGitHubHeldIssueStartsOnAnApprovalWithNoText(t *testing.T) {
	e := newToolsEnv(t)
	pr := e.fake.OpenPull("Schema", "", "elsewhere", "s1", ghAlice)
	_, w := e.heldClaim("Follow-up", "After the schema.\n\n<!-- waitFor: pr:"+itoa(pr)+":commented -->")
	if why := e.runHold(w.ID); why != "" {
		t.Fatalf("released early: %q", why)
	}
	e.fake.AddReview(pr, ghBob, "APPROVED", "")
	e.sync()
	if why := e.runHold(w.ID); why == "" {
		t.Fatal("not released")
	}
	if text := e.told(e.last(gh.TypeHoldReleased)); !strings.Contains(text, "That has happened: bob approved PR #"+itoa(pr)+".") {
		t.Fatalf("the first turn reads:\n%s", text)
	}
}

// Approvals with no text that were given before the daemon began to observe
// them are observed by neither the webhook nor the scan, so an upgrade wakes
// nobody for them. Those given after are, and a restart loses none.
func TestGitHubApprovalsBeforeTheUpgradeAreNotObserved(t *testing.T) {
	s := newGitHubShared(t)
	ctx := context.Background()
	pr := s.fake.OpenPull("Fix the header", "", "feature", "h1", ghAlice)
	approve := func(ago time.Duration) int64 {
		s.fake.Advance(-ago)
		id := s.fake.AddReview(pr, ghBob, "APPROVED", "")
		s.fake.Advance(ago)
		return id
	}
	// check asks x's entry about each review both ways.
	check := func(x *gh.Extension, want map[int64]bool) {
		t.Helper()
		in, src := func() (extension.Ingress, extension.Source) {
			for _, src := range x.Sources() {
				if src.Source.ScopeID == "eng" {
					return src.Ingress, src.Source
				}
			}
			t.Fatal("no entry in eng")
			return nil, extension.Source{}
		}()
		ids := func(obs []extension.Observation) map[int64]bool {
			out := map[int64]bool{}
			for _, o := range obs {
				var p gh.CommentPayload
				if o.Event.Data.Schema == gh.SchemaComment && json.Unmarshal(o.Event.Data.Data, &p) == nil {
					out[p.ID] = true
				}
			}
			return out
		}
		var scanned []extension.Observation
		scan := extension.Scan{Source: src}
		for complete := false; !complete; {
			page, err := in.Reconcile(ctx, scan)
			if err != nil {
				t.Fatal(err)
			}
			scanned = append(scanned, page.Observations...)
			scan.ScanID, scan.Cursor, complete = page.ScanID, page.NextCursor, page.Complete
		}
		for id, observed := range want {
			body := s.fake.ReviewHook("submitted", pr, id)
			d, err := gh.VerifyDelivery(ghSecret, githubtest.Sign(ghSecret, "pull_request_review", "d-"+itoa(int(id)), body), body, s.fake.Now())
			if err != nil {
				t.Fatal(err)
			}
			res, err := in.Push(ctx, src, d)
			if err != nil {
				t.Fatal(err)
			}
			if pushed := ids(res.Observations)[id]; pushed != observed || ids(scanned)[id] != observed {
				t.Fatalf("review %d: observed %v by webhook and %v by scan, want %v", id, pushed, ids(scanned)[id], observed)
			}
		}
	}
	before, after := approve(time.Hour), approve(0)
	check(s.x, map[int64]bool{before: false, after: true})

	s.fake.Advance(time.Hour)
	down := approve(30 * time.Minute)
	x := gh.New()
	if err := x.Start(ctx, inproc.Host{Store: s.store, Now: s.fake.Now, Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
		return map[string]string{gh.SecretToken: "tok", gh.SecretWebhook: ghSecret}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	x.Configure(ctx, protocol.ConfigureParams{Entries: s.entries})
	check(x, map[int64]bool{before: false, after: true, down: true})
}
