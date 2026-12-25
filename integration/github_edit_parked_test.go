package integration_test

import (
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/storage"
)

// ghSaid is a way a person comments on an issue or its PR, how they edit it
// and the webhook GitHub sends of either.
type ghSaid struct {
	event                 string
	add                   func(f *githubtest.Server, issue, pr int, body string) int64
	edit                  func(f *githubtest.Server, pr int, id int64, body string)
	hook                  func(f *githubtest.Server, action string, pr int, id int64) []byte
	createdAs, editedHook string
}

func ghSayings() map[string]ghSaid {
	editComment := func(f *githubtest.Server, _ int, id int64, body string) { f.EditComment(id, body) }
	return map[string]ghSaid{
		"conversation comment": {event: "issue_comment", createdAs: "created", editedHook: "edited", edit: editComment,
			add:  func(f *githubtest.Server, issue, _ int, body string) int64 { return f.AddComment(issue, ghAlice, body) },
			hook: func(f *githubtest.Server, action string, _ int, id int64) []byte { return f.CommentHook(action, id) }},
		"inline comment": {event: "pull_request_review_comment", createdAs: "created", editedHook: "edited", edit: editComment,
			add: func(f *githubtest.Server, _, pr int, body string) int64 {
				return f.AddReviewComment(pr, ghAlice, body, "header.go", 12)
			},
			hook: func(f *githubtest.Server, action string, _ int, id int64) []byte {
				return f.ReviewCommentHook(action, id)
			}},
		"review": {event: "pull_request_review", createdAs: "submitted", editedHook: "edited",
			add: func(f *githubtest.Server, _, pr int, body string) int64 {
				return f.AddReview(pr, ghAlice, "COMMENTED", body)
			},
			edit: func(f *githubtest.Server, pr int, id int64, body string) { f.EditReview(pr, id, body) },
			hook: func(f *githubtest.Server, action string, pr int, id int64) []byte {
				return f.ReviewHook(action, pr, id)
			}},
	}
}

// tell brings what was said about id to the daemon, by its webhook and then a
// scan, or by the scan alone.
func (s ghSaid) tell(e *toolsEnv, webhook bool, delivery, action string, pr int, id int64) {
	e.t.Helper()
	if webhook {
		if code := e.deliver(s.event, delivery, s.hook(e.fake, action, pr, id)); code != 202 {
			e.t.Fatalf("delivery: %d", code)
		}
		e.route()
	}
	e.sync()
}

func eachSaying(t *testing.T, run func(t *testing.T, s ghSaid, webhook bool)) {
	for name, s := range ghSayings() {
		for way, webhook := range map[string]bool{"webhook": true, "scan": false} {
			t.Run(name+" by "+way, func(t *testing.T) { run(t, s, webhook) })
		}
	}
}

// An edit of what a parked agent has already read leaves it parked with
// nothing unread, so it holds up no merge of its PR. The edit stays in the
// Work's history (#1434).
func TestGitHubEditLeavesAParkedAgentParked(t *testing.T) {
	eachSaying(t, func(t *testing.T, s ghSaid, webhook bool) {
		e := newToolsEnv(t)
		n, w := e.claim("Header wobbles", "", "bug")
		pr := e.fake.OpenPull("Fix the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
		yes := true
		e.fake.SetMergeable(pr, &yes)
		id := s.add(e.fake, n, pr, "rename it")
		s.tell(e, webhook, "d-1", s.createdAs, pr, id)
		e.park(w.ID)

		s.edit(e.fake, pr, id, "rename it, please")
		s.tell(e, webhook, "d-2", s.editedHook, pr, id)
		if got, q := e.work(w.ID).State, e.queued(w.ID); got != domain.WorkWaiting || len(q) != 0 {
			t.Fatalf("the edit left the agent %v with %v queued", got, q)
		}
		var kept int
		for _, a := range e.events() {
			if a.Event.Type == gh.TypeCommentHuman && a.Event.Revises && a.RoutedWorkID == w.ID && a.Disposition == extension.DispositionAttach {
				kept++
			}
		}
		if kept != 1 {
			t.Fatalf("%d edits in the Work's history, want 1", kept)
		}

		out, err := e.call(e.start(e.request("merge-bot").ID), gh.OpPRMerge, "", map[string]any{"number": pr, "head": "h1"})
		if err != nil || decodeMap(t, out)["state"] != "merged" {
			t.Fatalf("merge: %v %v", out, err)
		}
	})
}

// An edit that arrives during the turn that then parks doesn't end the wait
// as it begins.
func TestGitHubEditDuringTheTurnThatParks(t *testing.T) {
	eachSaying(t, func(t *testing.T, s ghSaid, webhook bool) {
		e := newToolsEnv(t)
		n, w := e.claim("Header wobbles", "", "bug")
		pr := e.fake.OpenPull("Fix the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
		id := s.add(e.fake, n, pr, "rename it")
		s.tell(e, webhook, "d-1", s.createdAs, pr, id)
		a := e.start(w.ID)
		s.edit(e.fake, pr, id, "rename it, please")
		s.tell(e, webhook, "d-2", s.editedHook, pr, id)
		e.must(a, gh.OpWait, "", map[string]any{"until": e.clock.Now().Add(90 * 24 * time.Hour).UTC().Format("2006-01-02T15:04Z"), "reason": "Parked."})
		e.finish(a, handoff("done"))
		e.sync()
		if got, q := e.work(w.ID).State, e.queued(w.ID); got != domain.WorkWaiting || len(q) != 0 {
			t.Fatalf("the edit left the agent %v with %v queued", got, q)
		}
	})
}

// What a parked agent hasn't read still wakes it, once: a new comment, and
// one that was edited before Open Conduit first saw it.
func TestGitHubNewCommentWakesAParkedAgent(t *testing.T) {
	eachSaying(t, func(t *testing.T, s ghSaid, webhook bool) {
		for name, edited := range map[string]bool{"new": false, "edited before it was seen": true} {
			t.Run(name, func(t *testing.T) {
				e := newToolsEnv(t)
				n, w := e.claim("Header wobbles", "", "bug")
				pr := e.fake.OpenPull("Fix the header", "Closes #"+itoa(n), "agent/issue-"+itoa(n), "h1", ghAlice)
				e.sync()
				e.park(w.ID)
				id, action := s.add(e.fake, n, pr, "rename it"), s.createdAs
				if edited {
					s.edit(e.fake, pr, id, "rename it, please")
					action = s.editedHook
				}
				s.tell(e, webhook, "d-1", action, pr, id)
				if got, q := e.work(w.ID).State, e.queued(w.ID); got != domain.WorkReady || len(q) != 1 || q[0] != gh.TypeCommentHuman {
					t.Fatalf("the comment left the agent %v with %v queued", got, q)
				}
				var by domain.ID
				e.read(func(tx storage.Tx) error {
					waits, err := tx.ListWaits(w.ID)
					if err == nil && len(waits) == 1 {
						by = waits[0].WakeEventID
					}
					return err
				})
				if by != e.comment(id).Event.ID {
					t.Fatalf("woken by %q, want the comment", by)
				}
			})
		}
	})
}
