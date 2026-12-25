package integration_test

import (
	"context"
	"encoding/json"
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

// spend fails the Work's next attempt permanently, so its automatic retries
// are spent.
func (e *toolsEnv) spend(work domain.ID) {
	e.t.Helper()
	e.finish(e.start(work), &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed, Summary: "the model key was refused"}, Permanent: true})
	if !e.spent(work) {
		e.t.Fatal("a permanent failure left retries")
	}
}

func (e *toolsEnv) spent(work domain.ID) bool {
	e.t.Helper()
	st, err := e.scheduler.RetryStatus(context.Background(), work)
	if err != nil {
		e.t.Fatal(err)
	}
	return st.Exhausted
}

func (e *toolsEnv) permissionReads() int {
	n := 0
	for _, r := range e.fake.Requests() {
		if strings.Contains(r, "/collaborators/") {
			n++
		}
	}
	return n
}

// An admitted person's comment on an issue whose retries are spent starts a
// fresh attempt, whether it arrives by webhook or by reconcile; anyone
// else's isn't input. What the failed attempt was started with is still
// queued before it. A member whose org membership is private is admitted by
// their permission on the repository, read once for each new comment and not
// on later scans; while GitHub can't say, the comment waits for a scan that
// can, rather than being taken for a stranger's.
func TestGitHubAdmittedCommentRestartsSpentWork(t *testing.T) {
	priya := githubtest.User{Login: "Priya", Type: "User"}
	for name, c := range map[string]struct {
		user        githubtest.User
		association string
		permission  string
		failRead    bool
		renews      bool
		reads       int
	}{
		"owner":                         {user: ghAlice, association: "OWNER", renews: true},
		"private member":                {user: priya, association: "CONTRIBUTOR", permission: "write", renews: true, reads: 1},
		"stranger":                      {user: ghMallory, association: "NONE", permission: "read", reads: 1},
		"member, permission unreadable": {user: priya, association: "CONTRIBUTOR", permission: "write", failRead: true, renews: true, reads: 2},
	} {
		for _, push := range []bool{true, false} {
			t.Run(name+map[bool]string{true: "/webhook", false: "/reconcile"}[push], func(t *testing.T) {
				e := newToolsEnv(t)
				n, w := e.claim("Header wobbles", "On mobile.")
				e.spend(w.ID)
				if c.permission != "" {
					e.fake.SetCollaborator(c.user.Login, c.permission)
				}
				if c.failRead {
					e.fake.FailNext("/repos/"+ghRepo+"/collaborators/", 1)
				}
				id := e.fake.AddComment(n, c.user, "I fixed the key, try again")
				e.fake.SetCommentAssociation(id, c.association)
				if push {
					want := 202
					if c.failRead {
						want = 503
					}
					if code := e.deliver("issue_comment", "c-1", e.fake.CommentHook("created", id)); code != want {
						t.Fatalf("delivery: %d", code)
					}
					e.route()
				} else {
					e.sync()
				}
				if c.failRead {
					// A scan that couldn't read it runs again at once.
					if push && e.countType("github.comment.") != 0 {
						t.Fatal("a comment was accepted before its author was known")
					}
					e.clock.Add(15 * time.Minute)
					e.sync()
				}
				want := []string{gh.TypeIssueOpen}
				if c.renews {
					want = append(want, gh.TypeCommentHuman)
				}
				if q := e.queued(w.ID); !slices.Equal(q, want) {
					t.Fatalf("queued %v, want %v: the comment only from someone admitted", q, want)
				}
				if e.spent(w.ID) == c.renews {
					t.Fatalf("spent %v after the comment, want renewed %v", e.spent(w.ID), c.renews)
				}
				if c.renews {
					e.finish(e.start(w.ID), nil)
				} else if _, err := e.scheduler.Start(context.Background(), w.ID); err == nil {
					t.Fatal("spent Work started for someone not admitted")
				}
				e.clock.Add(15 * time.Minute)
				e.sync()
				e.clock.Add(15 * time.Minute)
				e.sync()
				if got := e.permissionReads(); got != c.reads {
					t.Fatalf("%d permission reads after more scans, want %d", got, c.reads)
				}
			})
		}
	}
}

// What a comment's author is to the repository survives a restart between
// the comment's acceptance and its routing, and losing access takes effect
// with their next comment.
func TestGitHubCommentersStandingSurvivesRestart(t *testing.T) {
	e := newToolsEnv(t)
	n, w := e.claim("Header wobbles", "On mobile.")
	e.spend(w.ID)
	e.deliver("issue_comment", "c-1", e.fake.CommentHook("created", e.fake.AddComment(n, ghAlice, "try again")))
	e.reopen()
	e.compose()
	e.route()
	if e.spent(w.ID) {
		t.Fatal("the restart lost who commented")
	}
	e.spend(w.ID)
	id := e.fake.AddComment(n, ghAlice, "and again")
	e.fake.SetCommentAssociation(id, "NONE")
	e.deliver("issue_comment", "c-2", e.fake.CommentHook("created", id))
	e.route()
	if !e.spent(w.ID) {
		t.Fatal("someone no longer admitted renewed the retries")
	}
}

// Another Work's comment never renews, even posted from an admitted
// person's account.
func TestGitHubAgentCommentRenewsNothing(t *testing.T) {
	e := newToolsEnv(t)
	n, w := e.claim("Header wobbles", "On mobile.")
	e.deliver("issue_comment", "c-1", e.fake.CommentHook("created", e.fake.AddComment(n, ghAlice, "hello")))
	e.route()
	e.spend(w.ID)
	e.deliver("issue_comment", "c-2", e.fake.CommentHook("created", e.fake.AddComment(n, ghAlice, "Heads up.\n\n<!-- open-conduit:agent work=work/other -->")))
	e.route()
	if q := e.queued(w.ID); !slices.Equal(q, []string{gh.TypeIssueOpen, gh.TypeCommentHuman, gh.TypeCommentAgent}) || !e.spent(w.ID) {
		t.Fatalf("queued %v, spent %v", q, e.spent(w.ID))
	}
}

// A comment on a PR, inline or a review, restarts the PR's own Work too.
func TestGitHubAdmittedCommentRestartsSpentPullWork(t *testing.T) {
	for name, comment := range map[string]func(e *toolsEnv, n int) (string, []byte){
		"conversation": func(e *toolsEnv, n int) (string, []byte) {
			return "issue_comment", e.fake.CommentHook("created", e.fake.AddComment(n, ghAlice, "again"))
		},
		"inline": func(e *toolsEnv, n int) (string, []byte) {
			return "pull_request_review_comment", e.fake.ReviewCommentHook("created", e.fake.AddReviewComment(n, ghAlice, "again", "a.go", 1))
		},
		"review": func(e *toolsEnv, n int) (string, []byte) {
			return "pull_request_review", e.fake.ReviewHook("submitted", n, e.fake.AddReview(n, ghAlice, "COMMENTED", "again"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newPullEnv(t)
			n := e.fake.OpenPull("Fix", "", "fix", "s1", ghAlice)
			e.sync()
			w, ok := e.workFor(gh.PullRequestKey(n))
			if !ok {
				t.Fatal("the PR has no Work")
			}
			e.spend(w.ID)
			event, body := comment(e, n)
			if code := e.deliver(event, "c-1", body); code != 202 {
				t.Fatalf("delivery: %d", code)
			}
			e.route()
			if e.spent(w.ID) {
				t.Fatal("the comment renewed nothing")
			}
		})
	}
}

// A comment keeps the standing it was accepted with. A change in its author's
// association is no new version of it, so it redelivers nothing, reads nothing
// again and renews nothing. Nor does a review whose text has changed ask about
// its author at every scan.
func TestGitHubCommentIdentityIgnoresItsAuthorsStanding(t *testing.T) {
	e := newToolsEnv(t)
	n, w := e.claim("Header wobbles", "On mobile.")
	id := e.fake.AddComment(n, ghMallory, "me too")
	e.fake.SetCommentAssociation(id, "NONE")
	pr := e.fake.OpenPull("Fix the header", "Closes #1", "agent/issue-1", "sha1", ghAlice)
	review := e.fake.AddReview(pr, ghMallory, "COMMENTED", "rename it")
	e.fake.SetReviewAssociation(pr, review, "NONE")
	e.sync()
	e.fake.EditReview(pr, review, "rename it, please")
	e.clock.Add(15 * time.Minute)
	e.sync()
	comments := e.countType("github.comment.")
	if comments != 3 {
		t.Fatalf("%d comment events, want the comment, the review and its edit", comments)
	}
	e.spend(w.ID)
	reads := e.permissionReads()
	for _, association := range []string{"CONTRIBUTOR", "MEMBER"} {
		e.fake.SetCommentAssociation(id, association)
		e.fake.SetReviewAssociation(pr, review, association)
		e.clock.Add(15 * time.Minute)
		e.sync()
	}
	if got := e.countType("github.comment."); got != comments || !e.spent(w.ID) || e.permissionReads() != reads {
		t.Fatalf("%d comment events (want %d), spent %v, %d permission reads (want %d)", got, comments, e.spent(w.ID), e.permissionReads(), reads)
	}
}

// The extension's own registration judges a commenter for the route it serves,
// by entry, and forgets what earlier versions recorded of them.
func TestGitHubExtensionJudgesItsCommenters(t *testing.T) {
	s := newGitHubShared(t)
	n := s.fake.OpenIssue("Header", "", ghAlice)
	for i, c := range []struct {
		user        githubtest.User
		association string
		renews      bool
	}{{ghAlice, "OWNER", true}, {ghMallory, "NONE", false}} {
		id := s.fake.AddComment(n, c.user, "try again")
		s.fake.SetCommentAssociation(id, c.association)
		receiptOf(t, s.post(ghSecret, "issue_comment", "c-"+itoa(i), s.fake.CommentHook("created", id)))
		seen := 0
		if err := s.store.Transact(context.Background(), storage.Guard{Now: s.fake.Now()}, func(tx storage.Tx) error {
			all, err := tx.Events(0, 0)
			if err != nil {
				return err
			}
			for _, a := range all {
				var p gh.CommentPayload
				if a.Event.Type != gh.TypeCommentHuman || json.Unmarshal(a.Event.Data.Data, &p) != nil || p.Author != c.user.Login {
					continue
				}
				seen++
				scope, err := tx.Scope(a.ScopeID)
				if err != nil {
					return err
				}
				d, err := s.x.Routes()[gh.Type].Match(context.Background(), extension.RouteInput{Event: a, Scope: scope, Work: &domain.Work{ID: "work/1", Kind: gh.WorkKind}})
				if err != nil {
					return err
				}
				if !d.Match || d.Renew != c.renews {
					t.Errorf("%s in %s: %+v", c.user.Login, a.ScopeID, d)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if seen != 2 {
			t.Fatalf("%s's comment reached %d entries", c.user.Login, seen)
		}
	}
}

// Reading a new commenter's permission is spent from the scan page's
// budget, so a page of many strangers' comments ends sooner than one of the
// owners'.
func TestGitHubCommenterReadsSpendTheScanBudget(t *testing.T) {
	// firstPage is how many comments the first page holding any has, and
	// the permission reads made by then.
	firstPage := func(association string) (int, int) {
		e := newToolsEnv(t)
		issue := e.fake.OpenIssue("Header", "", ghAlice)
		for i := range 6 {
			id := e.fake.AddComment(issue, githubtest.User{Login: "user" + itoa(i), Type: "User"}, "me too")
			e.fake.SetCommentAssociation(id, association)
		}
		in := gh.NewIngress(e.settings, e.client, e.clock.Now, gh.IngressOptions{BatchUnits: 4, PageBudget: time.Minute, Store: e.store})
		scan := extension.Scan{Source: extension.Source{Namespace: ghNS, ScopeID: ghScope}}
		for range 50 {
			page, err := in.Reconcile(context.Background(), scan)
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, o := range page.Observations {
				if o.Event.Type == gh.TypeCommentHuman {
					n++
				}
			}
			if n > 0 {
				return n, e.permissionReads()
			}
			scan.ScanID, scan.Cursor, scan.Checkpoint = page.ScanID, page.NextCursor, page.Checkpoint
		}
		t.Fatal("no comment was scanned")
		return 0, 0
	}
	if n, reads := firstPage("OWNER"); n != 4 || reads != 0 {
		t.Fatalf("owners: %d comments, %d reads; want 4 and 0", n, reads)
	}
	if n, reads := firstPage("NONE"); n != 2 || reads != 2 {
		t.Fatalf("strangers: %d comments, %d reads; want 2 and 2", n, reads)
	}
}
