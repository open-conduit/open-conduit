package integration_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	bb "github.com/open-conduit/open-conduit/extensions/bitbucket"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/extensions/tracker"
)

// Every write an agent makes keeps to the shared write contract when the
// service refuses it, limits it or loses the answer (#1171).

const refusalReason = "Body is too long (maximum is 65536 characters)"

func TestGitHubWritesConformance(t *testing.T) {
	const marked = "written by the suite"
	for _, op := range []string{gh.OpIssueComment, gh.OpPRComment, gh.OpPRReply, gh.OpPRReview, gh.OpIssueCreate} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			conformance.RunWrites(t, func() conformance.WriteFixture {
				e := newToolsEnv(t)
				n, w := e.claim("Header wobbles", "", "bug")
				pr := e.fake.OpenPull("Fix", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
				thread := e.fake.AddReviewComment(pr, ghAlice, "Why?", "header.go", 12)
				a := e.start(w.ID)
				repo := "/repos/" + ghRepo
				comments := func(n int) func() int {
					return func() int {
						return count(e.fake.Comments(n), func(c githubtest.Comment) bool { return strings.Contains(c.Body, marked) })
					}
				}
				var path string
				var made func() int
				in := map[string]any{"body": marked}
				switch op {
				case gh.OpIssueComment:
					path, made = repo+"/issues/"+itoa(n)+"/comments", comments(n)
				case gh.OpPRComment:
					in["number"] = pr
					path, made = repo+"/issues/"+itoa(pr)+"/comments", comments(pr)
				case gh.OpPRReply:
					in["number"], in["comment_id"] = pr, thread
					path, made = repo+"/pulls/"+itoa(pr)+"/comments/"+itoa(int(thread))+"/replies", func() int {
						return count(e.fake.InlineComments(pr), func(c githubtest.Comment) bool { return strings.Contains(c.Body, marked) })
					}
				case gh.OpPRReview:
					in["number"], in["event"] = pr, "comment"
					path = repo + "/pulls/" + itoa(pr) + "/reviews"
					made = func() int {
						return count(e.fake.Reviews(pr), func(r githubtest.Review) bool { return strings.Contains(r.Body, marked) })
					}
				case gh.OpIssueCreate:
					in["title"] = "Follow-up"
					path = repo + "/issues"
					made = func() int {
						return count(e.fake.Issues(), func(i githubtest.Issue) bool { return i.Title == "Follow-up" })
					}
				}
				return conformance.WriteFixture{Reason: refusalReason, Made: made,
					Call: func() error { _, err := e.call(a, op, "r", in); return err },
					Answer: func(x conformance.WriteAnswer) {
						if x.Lost {
							e.fake.LoseNextResponse(path, 1)
						} else {
							e.fake.RefuseNext(path, x.Status, refusalReason)
						}
					},
					Settle: func() error {
						e.clock.Add(time.Minute)
						_, err := e.projector.Converge(context.Background(), 50)
						return err
					}}
			})
		})
	}
}

func count[T any](xs []T, is func(T) bool) int {
	n := 0
	for _, x := range xs {
		if is(x) {
			n++
		}
	}
	return n
}

// trackerWrites is a tracker's environment with an issue's Work running, and
// a caller of its tools and Bitbucket's.
func trackerWrites(t *testing.T, make func(*testing.T, *ghClock) *trackerFake) (*trEnv, func(op string, in any) error) {
	t.Helper()
	e := newTrackerEnv(t, make, true)
	e.f.addIssue(e.f.key1, "Header wobbles", e.f.open, "bug")
	e.reconcile(e.source)
	e.route()
	w, ok := e.workFor("issue/" + e.f.key1)
	if !ok {
		t.Fatal("no Work")
	}
	auth := extension.Authority{ScopeID: w.ScopeID, WorkID: w.ID, ExecutionID: e.startAttempt(w.ID)}
	tools, err := tracker.NewTools(tracker.ToolsOptions{Type: e.f.typ, Store: e.store, Now: e.clock.Now, Sources: func() []tracker.Source {
		return []tracker.Source{{Settings: e.f.settings, Service: e.service, Projector: e.projector}}
	}})
	if err != nil {
		t.Fatal(err)
	}
	host, err := bb.NewTools(bb.ToolsOptions{Store: e.store, Now: e.clock.Now, Sources: func() []bb.Source { return []bb.Source{e.bbSource} }})
	if err != nil {
		t.Fatal(err)
	}
	ops := append(tools.Registration().Operations, host.Registration().Operations...)
	return e, func(op string, in any) error {
		data, _ := json.Marshal(in)
		for _, o := range ops {
			if o.Name == op {
				_, err := o.Handler(context.Background(), auth, domain.Payload{Data: data})
				return err
			}
		}
		t.Fatalf("no operation %s", op)
		return nil
	}
}

func (e *trEnv) settle() error {
	e.clock.Add(time.Minute)
	_, err := e.projector.Converge(context.Background(), 50)
	return err
}

func TestTrackerWritesConformance(t *testing.T) {
	for name, make := range trackerKinds() {
		for _, op := range []string{tracker.OpIssueComment, tracker.OpIssueCreate} {
			t.Run(name+op, func(t *testing.T) {
				t.Parallel()
				conformance.RunWrites(t, func() conformance.WriteFixture {
					e, call := trackerWrites(t, make)
					in := map[string]any{"body": "Working on it"}
					made := func() int { _, _, bodies := e.f.snapshot(e.f.key1); return len(bodies) }
					if op == tracker.OpIssueCreate {
						in["title"] = "Follow-up"
						made = func() int { return e.f.titled("Follow-up") }
					}
					return conformance.WriteFixture{Reason: refusalReason, Made: made, Settle: e.settle, Answer: e.f.answerWrite,
						Call: func() error { return call(e.f.typ+op, in) }}
				})
			})
		}
	}
}

func TestBitbucketWritesConformance(t *testing.T) {
	for _, op := range []string{bb.OpPRComment, bb.OpPRReply} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			conformance.RunWrites(t, func() conformance.WriteFixture {
				e, call := trackerWrites(t, linearFake)
				e.bb.AddPR(1, "Fix "+e.f.key1, "agent/issue/"+e.f.key1, "abc1")
				first := e.bb.AddComment(1, "Ada", "Why?")
				in := map[string]any{"number": 1, "body": "pushed a fix"}
				if op == bb.OpPRReply {
					in["comment_id"] = first.ID
				}
				return conformance.WriteFixture{Reason: refusalReason, Made: func() int { return len(e.bb.PRComments(1)) - 1 }, Settle: e.settle,
					Answer: func(a conformance.WriteAnswer) {
						if a.Lost {
							e.bb.LoseCommentResponse = 1
							return
						}
						e.bb.RefuseWrite, e.bb.WriteReason = a.Status, refusalReason
					},
					Call: func() error { return call(op, in) }}
			})
		})
	}
}

// An outcome's comment has no caller to send it again, so the passes decide:
// one refused for its content is done with, one refused for lack of access
// goes out once access is back.
func TestOutcomeCommentWritesConformance(t *testing.T) {
	const comment = "Ready for review."
	declared := &domain.TurnDeclaration{Status: "review", Comment: comment}
	t.Run("github", func(t *testing.T) {
		t.Parallel()
		conformance.RunOutcomeWrites(t, func() conformance.OutcomeFixture {
			e := newGitHubEnv(t)
			n := e.fake.OpenIssue("Header", "", ghAlice, "bug")
			e.reconcile()
			e.route()
			w, ok := e.workFor("issue/" + itoa(n))
			if !ok {
				t.Fatal("no Work")
			}
			e.finishAttempt(e.startAttempt(w.ID), domain.WorkCompleted, declared)
			e.fake.CloseIssue(n, "completed") // or the finished notice is the first write
			path := "/repos/" + ghRepo + "/issues/" + itoa(n) + "/comments"
			return conformance.OutcomeFixture{
				Made: func() int {
					return count(e.fake.Comments(n), func(c githubtest.Comment) bool { return strings.Contains(c.Body, comment) })
				},
				Answer: func(a conformance.WriteAnswer) {
					if a.Lost {
						e.fake.LoseNextResponse(path, 1)
					} else {
						e.fake.RefuseNext(path, a.Status, refusalReason)
					}
				},
				Pass: func(after time.Duration) error {
					e.clock.Add(after)
					// A limit stops the pass with its error; the next carries on.
					if res, err := e.projector.Converge(context.Background(), 50); err != nil && len(res.Codes) == 0 {
						return err
					}
					return nil
				}}
		})
	})
	for name, make := range trackerKinds() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conformance.RunOutcomeWrites(t, func() conformance.OutcomeFixture {
				e := newTrackerEnv(t, make, false)
				e.f.addIssue(e.f.key1, "Header", e.f.open, "bug")
				e.reconcile(e.source)
				e.route()
				w, ok := e.workFor("issue/" + e.f.key1)
				if !ok {
					t.Fatal("no Work")
				}
				e.finishAttempt(e.startAttempt(w.ID), domain.WorkCompleted, declared)
				e.f.move(e.f.key1, e.f.done) // or the finished notice is a write too
				return conformance.OutcomeFixture{Answer: e.f.answerWrite,
					Made: func() int {
						_, _, bodies := e.f.snapshot(e.f.key1)
						return count(bodies, func(b string) bool { return strings.Contains(b, comment) })
					},
					Pass: func(after time.Duration) error {
						e.clock.Add(after)
						if res, err := e.projector.Converge(context.Background(), 50); err != nil && len(res.Codes) == 0 {
							return err
						}
						return nil
					}}
			})
		})
	}
}

// One issue GitHub refuses doesn't hold up the ones a pass finishes after it.
func TestGitHubRefusedIssueDoesNotBlockTheNext(t *testing.T) {
	e := newGitHubEnv(t)
	ctx := context.Background()
	path := "/repos/" + ghRepo + "/issues"
	for _, title := range []string{"One", "Two", "Three"} {
		// A limit leaves each pending, for a pass to open.
		e.fake.RefuseNext(path, 429, "slow down")
		if _, state, err := e.projector.CreateIssue(ctx, gh.IssueIntent{ID: "call/x/" + title, Work: "w", Title: title, Body: "Later."}); state != "pending" || err == nil {
			t.Fatalf("%s: state %q, err %v", title, state, err)
		}
		e.clock.Add(time.Minute)
	}
	e.fake.RefuseNext(path, 422, refusalReason)
	res := e.converge()
	if got := len(e.fake.Issues()); got != 2 || !strings.Contains(strings.Join(res.Codes, " "), "issue:http_422") {
		t.Fatalf("%d issues opened, want 2: %+v", got, res)
	}
	if e.converge(); len(e.fake.Issues()) != 2 {
		t.Fatal("the refused issue was tried again")
	}
}

// The notice that the Work finished has no caller either: refused for lack of
// access, it goes out once access is back, and the projector sleeps till then.
func TestGitHubFinishedNoticeWaitsForAccess(t *testing.T) {
	e := newGitHubEnv(t)
	ctx := context.Background()
	n := e.fake.OpenIssue("Header", "", ghAlice, "bug")
	e.reconcile()
	e.route()
	w, ok := e.workFor("issue/" + itoa(n))
	if !ok {
		t.Fatal("no Work")
	}
	e.finishAttempt(e.startAttempt(w.ID), domain.WorkCompleted, nil)
	e.fake.RefuseNext("/repos/"+ghRepo+"/issues/"+itoa(n)+"/comments", 403, "Resource not accessible by integration")
	if res := e.converge(); !strings.Contains(strings.Join(res.Codes, " "), "comment:http_403") {
		t.Fatalf("the refusal isn't reported: %+v", res)
	}
	quiet, next, err := e.projector.Quiet(ctx)
	if want := e.clock.Now().Add(time.Minute); err != nil || !quiet || !next.Equal(want) {
		t.Fatalf("quiet %v until %v (%v), want until %v", quiet, next, err, want)
	}
	e.clock.Add(time.Minute)
	if quiet, _, err := e.projector.Quiet(ctx); err != nil || quiet {
		t.Fatalf("asleep though the notice is due (%v)", err)
	}
	if res := e.converge(); res.Posted != 1 || len(e.fake.Comments(n)) != 1 {
		t.Fatalf("not posted once access came back: %+v", res)
	}
	if quiet, next, err := e.projector.Quiet(ctx); err != nil || !quiet || !next.IsZero() {
		t.Fatalf("quiet %v until %v (%v), want nothing left", quiet, next, err)
	}
}
