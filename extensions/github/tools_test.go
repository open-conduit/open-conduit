package github_test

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
	"github.com/open-conduit/open-conduit/storage"
)

// TestParseCondAndHoldMarkers covers the agent-facing wait and hold syntax
// only.
func TestParseCondAndHoldMarkers(t *testing.T) {
	for in, want := range map[string]string{
		"pr:12": "pr:12:merged", "pr:#12:closed": "pr:12:closed", "issue:7": "issue:7:closed", "issue:7:review": "issue:7:review", "issue:7:Approved": "issue:7:approved",
		"job:backup": "job:backup", "pr:club/88:merged": "pr:club/88:merged", "pr:5:commented": "pr:5:commented", "pr:5:Pushed": "pr:5:pushed",
	} {
		c, err := gh.ParseCond(in)
		if err != nil || c.String() != want {
			t.Fatalf("%s: %v %v", in, c, err)
		}
	}
	for in, want := range map[string]string{
		"pr:abc": "isn't a PR number", "job:backup:ok": "next run to end", "issue:3:2nd": "can be waited on", "issue:3:in_review!": "can be waited on", "bug:1": "waits are on",
		"pr:/3": "<project>/<ref>", "pr": "isn't a condition",
	} {
		if _, err := gh.ParseCond(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: got %v, want %q", in, err, want)
		}
	}
	at := time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)
	h := gh.Hold{Conds: []gh.Cond{{Kind: gh.CondPR, Ref: "1257", On: "merged"}, {Kind: gh.CondIssue, Ref: "12", On: "review"}}, Until: &at}
	if h.Marker() != "<!-- waitFor: pr:1257:merged issue:12:review; until 2026-10-25T09:00Z -->" {
		t.Fatalf("marker %s", h.Marker())
	}
	if h.Describe() != "PR #1257 to merge, or the agent on #12 to end a turn in review, or 25 Oct 2026 09:00 UTC" {
		t.Fatalf("describe %s", h.Describe())
	}
	if h.Waiting() != "it waits for PR #1257 to merge, or the agent on #12 to end a turn in review, or until 25 Oct 2026 09:00 UTC" {
		t.Fatalf("waiting %s", h.Waiting())
	}
	for hold, want := range map[*gh.Hold]string{
		{Conds: []gh.Cond{{Kind: gh.CondIssue, Ref: "342", On: "closed"}}}: "it waits for #342 to close",
		{Until: &at}: "it waits until 25 Oct 2026 09:00 UTC",
	} {
		if got := hold.Waiting(); got != want {
			t.Fatalf("waiting %q, want %q", got, want)
		}
	}
	// The last valid marker wins; both runtimes read and write them.
	body := "a\n<!-- runAt: 2026-10-25T09:00Z -->\nb [waitFor: pr:3] <!-- waitFor: nonsense -->"
	got, ok := gh.HoldIn(body)
	if !ok || len(got.Conds) != 1 || got.Conds[0].String() != "pr:3:merged" || got.Until != nil {
		t.Fatalf("hold %+v %v", got, ok)
	}
	if got, ok := gh.HoldIn("<!-- runAt: 2026-10-25T09:00Z -->"); !ok || !got.Until.Equal(at) {
		t.Fatalf("runAt %+v", got)
	}
	if got, ok := gh.HoldIn("never mind\n<!-- waitFor: cancel -->"); !ok || !got.Cancel {
		t.Fatalf("cancel %+v", got)
	}
	if _, ok := gh.HoldIn("<!-- waitFor: -->"); ok {
		t.Fatal("empty hold parsed")
	}
	if c, _ := gh.ParseCond("pr:9:commented"); c.Describe() != "a reply or review on PR #9" || c.Happened(gh.TypeCommentHuman) != "someone replied on PR #9" {
		t.Fatal(c.Describe(), c.Happened(gh.TypeCommentHuman))
	}
	if _, err := gh.ParseCond("pr:9:2nd"); err == nil || !strings.Contains(err.Error(), "merged, closed, commented, pushed, checks, or for its own agent's turn") {
		t.Fatal(err)
	}
	// Any other turn status waits on the PR's own agent (#627).
	if c, err := gh.ParseCond("pr:eng/9:Done"); err != nil || c.String() != "pr:eng/9:done" || !c.TurnState() || c.Describe() != "the agent on PR #9 in eng to end a turn in done" || c.Happened(domain.TypeTurnEnded) != "the agent on PR #9 in eng ended a turn in done" {
		t.Fatal(c, err, c.Describe(), c.Happened(domain.TypeTurnEnded))
	}
	if c, _ := gh.ParseCond("pr:9:checks"); c.TurnState() {
		t.Fatal("pr:9:checks read as a turn state")
	}
	if c, _ := gh.ParseCond("pr:9:merged"); c.Happened(gh.TypePullClosed) != "PR #9 was closed without merging, so it won't merge" {
		t.Fatal(c.Happened(gh.TypePullClosed))
	}
	pushed, _ := gh.ParseCond("pr:eng/9:pushed")
	for typ, says := range map[string]string{
		gh.TypePullOpen:   "PR #9 in eng got a new push",
		gh.TypePullMerged: "PR #9 in eng was merged, so it won't get new pushes",
		gh.TypePullClosed: "PR #9 in eng was closed without merging, so it won't get new pushes",
	} {
		if got := pushed.Happened(typ); got != says {
			t.Fatalf("%s reads %q, want %q", typ, got, says)
		}
	}
	if c, err := gh.ParseCond("pr:137:checks"); err != nil || c.Describe() != "checks on PR #137" || c.Happened(gh.TypeChecksFailed) != "checks on PR #137 finished: failed" || c.Happened(gh.TypePullOpen) != "PR #137 got a new push before its checks finished; wait on pr:137:checks again for the new head's" {
		t.Fatal(c.Describe(), err)
	}
	// A Wait on a hold is described by its conditions, or by its time alone.
	due := time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)
	c137, _ := gh.ParseCond("pr:137:checks")
	if d := (gh.Hold{Conds: []gh.Cond{c137}}).WaitDescription(); d != "checks on PR #137" {
		t.Fatal(d)
	}
	if d := (gh.Hold{Until: &due}).WaitDescription(); d != "until 25 Oct 2026 09:00 UTC" {
		t.Fatal(d)
	}
}

func TestDependencyFilterSelectsTheNamedItem(t *testing.T) {
	meets := gh.DependencyFilter
	// "bot" is this daemon's own account, and anyone else an admitted author.
	by := func(author string) gh.Standing {
		if author == "bot" {
			return gh.StandingConnection
		}
		return gh.StandingAuthor
	}
	filter := func(f map[string]any) domain.Payload {
		data, _ := json.Marshal(f)
		return domain.Payload{Schema: gh.SchemaFilter, Data: data}
	}
	ev := func(schema string, p any) domain.Event {
		data, _ := json.Marshal(p)
		return domain.Event{Data: domain.Payload{Schema: schema, Data: data}}
	}
	pr := filter(map[string]any{"kind": "pr", "repo": repo, "number": 8})
	if !meets(pr, ev(gh.SchemaPull, gh.PullPayload{Repo: repo, Number: 8})) {
		t.Fatal("named PR rejected")
	}
	if meets(pr, ev(gh.SchemaPull, gh.PullPayload{Repo: repo, Number: 7})) || meets(pr, ev(gh.SchemaPull, gh.PullPayload{Repo: "other/repo", Number: 8})) {
		t.Fatal("another PR on the same key accepted")
	}
	checks := filter(map[string]any{"kind": "pr_checks", "repo": repo, "number": 8, "head": "aaa"})
	if !meets(checks, ev(gh.SchemaChecks, gh.ChecksPayload{Repo: repo, Number: 8, SHA: "aaa", Complete: true})) {
		t.Fatal("checks on the waited head rejected")
	}
	if meets(checks, ev(gh.SchemaChecks, gh.ChecksPayload{Repo: repo, Number: 8, SHA: "bbb", Complete: true})) || meets(checks, ev(gh.SchemaChecks, gh.ChecksPayload{Repo: repo, Number: 7, SHA: "aaa"})) {
		t.Fatal("checks on another head or PR accepted")
	}
	turn := filter(map[string]any{"kind": "turn", "repo": repo, "number": 21, "state": "review"})
	ended := func(status string) domain.Event {
		e := ev(domain.SchemaTurnEnded, domain.TurnEnded{Status: status, Work: "work/21", Execution: "x/1"})
		e.Type = domain.TypeTurnEnded
		return e
	}
	if !meets(turn, ended("review")) || meets(turn, ended("building")) {
		t.Fatal("turn state filter")
	}
	// The waiting Work's own turn never meets its turn wait (a merge bot
	// keyed to the PR whose agent it waits on).
	self := filter(map[string]any{"kind": "turn", "repo": repo, "number": 21, "state": "review", "work": "work/21"})
	other := filter(map[string]any{"kind": "turn", "repo": repo, "number": 21, "state": "review", "work": "work/9"})
	if meets(self, ended("review")) || !meets(other, ended("review")) {
		t.Fatal("turn filter and the waiting Work's own turn")
	}
	peer := filter(map[string]any{"kind": "peer", "number": 5, "work": "work/1"})
	for _, c := range []struct {
		author  string
		agent   *gh.Agent
		revises bool
		want    bool
	}{
		{"bot", &gh.Agent{Work: "work/9"}, false, true},
		{"bot", &gh.Agent{Work: "work/1"}, false, false},
		{"bot", &gh.Agent{}, false, false},
		{"bot", nil, false, false},
		{"bot", &gh.Agent{Work: "work/9"}, true, false},
		// The waiting Work's mark in a comment this daemon didn't post is
		// a copy, so the comment isn't the Work's own.
		{"alice", &gh.Agent{Work: "work/1"}, false, true},
	} {
		e := ev(gh.SchemaComment, gh.CommentPayload{Kind: gh.KindIssue, Body: "x", Author: c.author, Standing: by(c.author), Agent: c.agent})
		e.Revises = c.revises
		if got := meets(peer, e); got != c.want {
			t.Fatalf("peer filter on %+v by %s (revises %v) = %v", c.agent, c.author, c.revises, got)
		}
	}
	// A push is a new head; any other change to the PR (a title, a label) is not.
	push := filter(map[string]any{"kind": "pr_push", "repo": repo, "number": 8, "head": "s1"})
	if !meets(push, ev(gh.SchemaPull, gh.PullPayload{Repo: repo, Number: 8, HeadSHA: "s2"})) || meets(push, ev(gh.SchemaPull, gh.PullPayload{Repo: repo, Number: 8, HeadSHA: "s1", Title: "Renamed"})) || meets(push, ev(gh.SchemaPull, gh.PullPayload{Repo: repo, Number: 7, HeadSHA: "s2"})) {
		t.Fatal("push filter")
	}
	// The PR merging or closing ends each wait on it, at its last head too,
	// but only from when it was last opened.
	opened := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	for _, kind := range []string{"pr", "pr_push", "pr_checks"} {
		f := filter(map[string]any{"kind": kind, "repo": repo, "number": 8, "head": "s1", "since": opened})
		for _, typ := range []string{gh.TypePullMerged, gh.TypePullClosed} {
			for at, want := range map[time.Time]bool{opened.Add(-time.Second): false, opened: true, opened.Add(time.Hour): true} {
				for _, head := range []string{"s1", "s2"} {
					e := ev(gh.SchemaPull, gh.PullPayload{Repo: repo, Number: 8, HeadSHA: head})
					e.Type, e.OccurredAt = typ, at
					if meets(f, e) != want {
						t.Fatalf("%s: %s at %s with head %s: met %v", kind, typ, at, head, !want)
					}
				}
			}
		}
	}
	// A new comment, review or thread reply on the PR from anyone but the
	// waiting Work; not another version of one already seen, nor a comment on an issue of the same number.
	comment := filter(map[string]any{"kind": "pr_comment", "repo": repo, "number": 8, "work": "work/me"})
	for _, c := range []gh.CommentPayload{{Kind: gh.KindPullRequest}, {Kind: gh.KindPullRequest, Edited: true}, {Kind: gh.KindReview}, {Kind: gh.KindReviewComment, InReplyTo: 4}, {Kind: gh.KindPullRequest, Author: "bot", Agent: &gh.Agent{Work: "work/author"}}, {Kind: gh.KindPullRequest, Author: "alice", Agent: &gh.Agent{Work: "work/me"}}} {
		c.Repo, c.Number, c.Standing = repo, 8, by(c.Author)
		if !meets(comment, ev(gh.SchemaComment, c)) {
			t.Fatalf("comment filter rejected %+v", c)
		}
	}
	for _, c := range []gh.CommentPayload{{Kind: gh.KindIssue}, {Kind: gh.KindPullRequest, Author: "bot", Agent: &gh.Agent{Work: "work/me"}}} {
		c.Repo, c.Number, c.Standing = repo, 8, by(c.Author)
		if meets(comment, ev(gh.SchemaComment, c)) {
			t.Fatalf("comment filter accepted %+v", c)
		}
	}
	for _, edited := range []bool{true, false} {
		e := ev(gh.SchemaComment, gh.CommentPayload{Kind: gh.KindPullRequest, Repo: repo, Number: 8, Edited: edited, Standing: gh.StandingAuthor})
		e.Revises = true
		if meets(comment, e) {
			t.Fatalf("comment filter accepted another version of a comment (edited %v)", edited)
		}
	}
	// Both waits go by who the comment says its author was, and by the logins
	// the waiting Work's route names, and by nothing else.
	for name, f := range map[string]domain.Payload{
		"peer":       filter(map[string]any{"kind": "peer", "number": 5, "work": "work/1", "named": []string{"jane"}}),
		"pr_comment": filter(map[string]any{"kind": "pr_comment", "repo": repo, "number": 8, "work": "work/me", "named": []string{"jane"}}),
	} {
		for _, c := range []struct {
			author string
			at     gh.Standing
			typ    string
			want   bool
		}{
			{"mallory", gh.StandingNone, gh.TypeCommentAgent, false},
			{"Jane", gh.StandingNone, gh.TypeCommentAgent, true},
			{"mallory", gh.StandingCommenter, gh.TypeCommentAgent, true},
			// Accepted before standings were recorded.
			{"mallory", "", gh.TypeCommentAgent, true},
			{"jane", gh.StandingNone, gh.TypeCommentBot, false},
			{"coverage[bot]", "", gh.TypeCommentBot, false},
		} {
			e := ev(gh.SchemaComment, gh.CommentPayload{Kind: gh.KindPullRequest, Repo: repo, Number: 8, Author: c.author, Body: "x", Agent: &gh.Agent{Work: "work/9"}, Standing: c.at})
			e.Type = c.typ
			if got := meets(f, e); got != c.want {
				t.Fatalf("%s: met %v by %+v", name, got, c)
			}
		}
	}
	// The open issue seen without its scheduled label releases a hold; with
	// it, closed, or another issue does not.
	unscheduled := filter(map[string]any{"kind": "unscheduled", "repo": repo, "number": 3, "label": "scheduled"})
	issue := func(p gh.IssuePayload) domain.Event {
		e := ev(gh.SchemaIssue, p)
		e.Type = gh.TypeIssueOpen
		return e
	}
	if !meets(unscheduled, issue(gh.IssuePayload{Repo: repo, Number: 3, State: "open", Labels: []string{"bug"}})) {
		t.Fatal("unscheduled filter rejected the issue without its label")
	}
	for _, p := range []gh.IssuePayload{{Repo: repo, Number: 3, State: "open", Labels: []string{"Scheduled"}}, {Repo: repo, Number: 4, State: "open"}, {Repo: repo, Number: 3, State: "closed"}} {
		if meets(unscheduled, issue(p)) {
			t.Fatalf("unscheduled filter accepted %+v", p)
		}
	}
	if meets(domain.Payload{Schema: "other"}, ev(gh.SchemaPull, gh.PullPayload{Repo: repo, Number: 8})) {
		t.Fatal("foreign filter schema accepted")
	}
}

func TestRouteHoldsAndToolInputs(t *testing.T) {
	scope := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`"}`)
	hold := func(labels ...string) extension.RouteDecision {
		e := event(gh.TypeIssueOpen, "issue/3", gh.SchemaIssue, gh.IssuePayload{Repo: repo, Number: 3, State: "open", Labels: labels, AuthorAssociation: "OWNER"})
		d, err := gh.HoldRoute{}.Match(context.Background(), extension.RouteInput{Event: e, Scope: scope})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if d := hold("scheduled"); !d.Match || d.Kind != gh.WorkKindHeld {
		t.Fatalf("scheduled issue not held: %+v", d)
	}
	stranger := event(gh.TypeIssueOpen, "issue/3", gh.SchemaIssue, gh.IssuePayload{Repo: repo, Number: 3, State: "open", Labels: []string{"scheduled"}, AuthorAssociation: "NONE"})
	if d, _ := (gh.HoldRoute{}).Match(context.Background(), extension.RouteInput{Event: stranger, Scope: scope}); d.Match {
		t.Fatal("a stranger's scheduled issue was held")
	}
	if hold().Match || hold("scheduled", "backlog").Match || hold("scheduled", "agent-in-progress").Match {
		t.Fatal("hold route ignored admission rules")
	}
	if d := match(t, scope, event(gh.TypeIssueOpen, "issue/3", gh.SchemaIssue, gh.IssuePayload{Repo: repo, Number: 3, State: "open", Labels: []string{"scheduled"}}), nil); d.Match {
		t.Fatal("github route claimed a scheduled issue")
	}
	work := &domain.Work{ID: "work/3", Kind: gh.WorkKindHeld, ScopeID: "eng", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: "issue/3"}}}
	if d, _ := (gh.HoldRoute{}).Match(context.Background(), extension.RouteInput{Event: event(gh.TypeCommentHuman, "issue/3", gh.SchemaComment, gh.CommentPayload{Body: "x"}), Scope: scope, Work: work}); d.Match {
		t.Fatal("hold route matched existing Work")
	}
	released := event(gh.TypeHoldReleased, "issue/3", gh.SchemaHoldReleased, gh.ReleasedPayload{Why: "now"})
	released.Event.Source, released.Event.WorkID = "execution/x", work.ID
	if !match(t, scope, released, work).Match {
		t.Fatal("hold release not queued for the agent")
	}
	released.Event.WorkID = "work/other"
	if match(t, scope, released, work).Match {
		t.Fatal("another Work's release accepted")
	}
	for typ, want := range map[string]bool{gh.TypeChecksNone: true, gh.TypeChecksMissing: true, gh.TypeChecksPending: false, domain.TypeTurnEnded: false, gh.TypeDependencyMet: false} {
		if got := match(t, scope, event(typ, "issue/3", "", struct{}{}), work).Match; got != want {
			t.Fatalf("%s: match=%v want %v", typ, got, want)
		}
	}
}

func TestRenderEventsWithReplyHints(t *testing.T) {
	at := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	ev := func(typ, schema string, p any) domain.Event {
		data, _ := json.Marshal(p)
		return domain.Event{Type: typ, Data: domain.Payload{Schema: schema, Data: data}}
	}
	cases := map[string]domain.Event{
		"### Inline comment on PR #4 by bob (2026-10-01T09:00:00Z; reply with `call github.pr.reply {\"number\": 4, \"comment_id\": 77, \"body\": …}`)\nu\n\n> File: a.go:9\n>\n> x": ev(gh.TypeCommentHuman, gh.SchemaComment, gh.CommentPayload{Kind: gh.KindReviewComment, Number: 4, ID: 77, Path: "a.go", Line: 9, Author: "bob", CreatedAt: at, URL: "u", Body: "x"}),
		"### Comment on the issue by bob":         ev(gh.TypeCommentHuman, gh.SchemaComment, gh.CommentPayload{Kind: gh.KindIssue, Number: 4, Author: "bob", CreatedAt: at}),
		"### Review on PR #4 (changes requested)": ev(gh.TypeCommentHuman, gh.SchemaComment, gh.CommentPayload{Kind: gh.KindReview, Number: 4, State: "CHANGES_REQUESTED", CreatedAt: at}),
		"### Checks failed on PR #4 at abcdef1\nSee `call github.checks {\"number\": 4}` for links to each.\n\n> Failed: ci": ev(gh.TypeChecksFailed, gh.SchemaChecks, gh.ChecksPayload{Number: 4, SHA: "abcdef1234", Failed: []string{"ci"}}),
		"### Checks passed on PR #4 at abcdef1\nPreview: u":                                                                  ev(gh.TypeChecksPassed, gh.SchemaChecks, gh.ChecksPayload{Number: 4, SHA: "abcdef1234", Preview: "u"}),
		"### No checks ran on PR #4": ev(gh.TypeChecksNone, gh.SchemaChecks, gh.ChecksPayload{Number: 4, SHA: "abcdef1234", None: true}),
		// A required check that never reported.
		"### Required checks never reported on PR #5 at 995bdda: netlify/site/deploy-preview\nThe PR can't merge without them.":                                                                                       ev(gh.TypeChecksMissing, gh.SchemaChecks, gh.ChecksPayload{Number: 5, SHA: "995bdda12", Missing: []string{"netlify/site/deploy-preview"}}),
		"### Checks failed on PR #6 at abcdef1\nSee `call github.checks {\"number\": 6}` for links to each.\nThese required checks never reported either: deploy. The PR can't merge without them.\n\n> Failed: lint": ev(gh.TypeChecksFailed, gh.SchemaChecks, gh.ChecksPayload{Number: 6, SHA: "abcdef1234", Failed: []string{"lint"}, Missing: []string{"deploy"}}),
		"### PR #4 has conflicts with main at abcdef1\nIt can't merge until they're resolved.":                                                                                                                        ev(gh.TypePullConflicts, gh.SchemaConflict, gh.ConflictsPayload{Number: 4, HeadSHA: "abcdef1234", BaseRef: "main"}),
		"### PR #4 is open at abcdef1\nOpened by bob at 2026-10-01T09:00:00Z\nu\nThis comes when the PR opens and again whenever anything about it changes: a push":                                                   ev(gh.TypePullOpen, gh.SchemaPull, gh.PullPayload{Number: 4, State: "open", HeadSHA: "abcdef1234", Author: "bob", CreatedAt: at, Title: "t", URL: "u", Body: "b"}),
		"### PR #4 is open as a draft at abcdef1\n":                                                                                         ev(gh.TypePullOpen, gh.SchemaPull, gh.PullPayload{Number: 4, State: "open", Draft: true, HeadSHA: "abcdef1234"}),
		"### PR #4 left the merge queue without merging\nGitHub's reason: failed checks.":                                                   ev(gh.TypePullDequeued, gh.SchemaDequeued, gh.DequeuedPayload{Number: 4, Reason: "failed_checks"}),
		"### PR #4 left the merge queue without merging\nGitHub gave no reason.":                                                            ev(gh.TypePullDequeued, gh.SchemaDequeued, gh.DequeuedPayload{Number: 4}),
		"### What you were waiting for\nYou were waiting for PR #8 to merge. That has happened: PR #8 left the merge queue without merging": ev(gh.TypeDependencyMet, "core.subscription.alias.v1", map[string]string{"label": "pr:8:merged", "source_type": gh.TypePullDequeued}),
		"### PR #4 merged": ev(gh.TypePullMerged, gh.SchemaPull, gh.PullPayload{Number: 4}),
		"### What you were waiting for\nThis issue was held":                                                                      ev(gh.TypeHoldReleased, gh.SchemaHoldReleased, gh.ReleasedPayload{Why: "This issue was held."}),
		"### What you were waiting for\nYou were waiting for PR #9 to merge. That has happened: PR #9 was closed without merging": ev(gh.TypeDependencyMet, "core.subscription.alias.v1", map[string]string{"label": "pr:9:merged", "source_type": gh.TypePullClosed}),
		"### What you were waiting for\nIt is now past":                                                                           {Type: "core.wait.timeout"},
	}
	for want, e := range cases {
		got, ok := gh.RenderEvent(e, nil)
		if !ok || !strings.HasPrefix(got, want) {
			t.Errorf("render %s:\n got %q\nwant prefix %q", e.Type, got, want)
		}
	}
	if _, ok := gh.RenderEvent(domain.Event{Type: "manual.note"}, nil); ok {
		t.Fatal("rendered an Event the extension does not own")
	}
}

// News on a PR's own key goes to the Work that opened it, which may be that of
// an issue or a PR in another repository: it names the PR's, in the heading and
// in each call it suggests. Negative control: the same news on an issue's key,
// or on the key of a PR's own Work, doesn't.
func TestRenderNamesTheRepositoryOfAPRTheWorkOpened(t *testing.T) {
	const there = "octo/gadgets"
	pull := gh.PullPayload{Repo: there, Number: 21, State: "open"}
	checks := gh.ChecksPayload{Repo: there, Number: 21, SHA: "abcdef1234", Missing: []string{"deploy"}}
	comment := func(kind string) gh.CommentPayload {
		return gh.CommentPayload{Repo: there, Kind: kind, Number: 21, ID: 77, Author: "bob"}
	}
	for name, c := range map[string]struct {
		typ, schema string
		payload     any
		heading     string // with the PR as %s
		call        string // what it suggests, with the repo field as %s
	}{
		"checks failed":  {gh.TypeChecksFailed, gh.SchemaChecks, checks, "### Checks failed on %s at abcdef1\n", `call github.checks {%s"number": 21}`},
		"checks passed":  {gh.TypeChecksPassed, gh.SchemaChecks, checks, "### Checks passed on %s at abcdef1", ""},
		"no checks":      {gh.TypeChecksNone, gh.SchemaChecks, checks, "### No checks ran on %s at abcdef1\n", ""},
		"checks missing": {gh.TypeChecksMissing, gh.SchemaChecks, checks, "### Required checks never reported on %s at abcdef1: ", ""},
		"conflicts":      {gh.TypePullConflicts, gh.SchemaConflict, gh.ConflictsPayload{Repo: there, Number: 21, BaseRef: "main"}, "### %s has conflicts with main", ""},
		"left the queue": {gh.TypePullDequeued, gh.SchemaDequeued, gh.DequeuedPayload{Repo: there, Number: 21}, "### %s left the merge queue", ""},
		"open":           {gh.TypePullOpen, gh.SchemaPull, pull, "### %s is open\n", ""},
		"merged":         {gh.TypePullMerged, gh.SchemaPull, pull, "### %s merged", ""},
		"closed":         {gh.TypePullClosed, gh.SchemaPull, pull, "### %s closed", ""},
		"comment":        {gh.TypeCommentHuman, gh.SchemaComment, comment(gh.KindPullRequest), "### Comment on %s by bob", `call github.pr.comment {%s"number": 21, "body": …}`},
		"inline comment": {gh.TypeCommentHuman, gh.SchemaComment, comment(gh.KindReviewComment), "### Inline comment on %s by bob", `call github.pr.reply {%s"number": 21, "comment_id": 77, "body": …}`},
		"review":         {gh.TypeCommentHuman, gh.SchemaComment, comment(gh.KindReview), "### Review on %s by bob", `call github.pr.comment {%s"number": 21, "body": …}`},
	} {
		data, _ := json.Marshal(c.payload)
		for key, named := range map[string]bool{gh.PullKey(21): true, gh.IssueKey(3, ""): false, gh.PullRequestKey(21): false} {
			pr, field := "PR #21", ""
			if named {
				pr, field = "PR octo/gadgets#21", `"repo": "octo/gadgets", `
			}
			e := domain.Event{Type: c.typ, CorrelationKey: &domain.CorrelationKey{Source: "github", ExternalID: key}, Data: domain.Payload{Schema: c.schema, Data: data}}
			got, ok := gh.RenderEvent(e, nil)
			if !ok || !strings.HasPrefix(got, strings.Replace(c.heading, "%s", pr, 1)) || !strings.Contains(got, strings.Replace(c.call, "%s", field, 1)) {
				t.Errorf("%s on %s:\n%s", name, key, got)
			}
		}
	}
}

// TestRenderStatesFactsNotInstructions: the same render reaches every Work
// subscribed to an item, an issue's author and a PR's reviewer alike, so it
// says what happened and leaves the response to the role's playbook (issue
// #460).
func TestRenderStatesFactsNotInstructions(t *testing.T) {
	ev := func(typ, schema string, p any) domain.Event {
		data, _ := json.Marshal(p)
		return domain.Event{Type: typ, Data: domain.Payload{Schema: schema, Data: data}}
	}
	conflicts := ev(gh.TypePullConflicts, gh.SchemaConflict, gh.ConflictsPayload{Number: 4, HeadSHA: "abcdef1234", BaseRef: "main"})
	if got, _ := gh.RenderEvent(conflicts, nil); got != "### PR #4 has conflicts with main at abcdef1\nIt can't merge until they're resolved." {
		t.Fatalf("conflicts render %q", got)
	}
	issue := domain.CorrelationKey{Source: "github", ExternalID: gh.IssueKey(3, "")}
	events := []domain.Event{
		conflicts,
		ev(gh.TypePullDequeued, gh.SchemaDequeued, gh.DequeuedPayload{Number: 4, Reason: "failed_checks"}),
		ev(gh.TypeChecksNone, gh.SchemaChecks, gh.ChecksPayload{Number: 4, SHA: "abcdef1234", None: true}),
		ev(gh.TypeChecksMissing, gh.SchemaChecks, gh.ChecksPayload{Number: 4, SHA: "abcdef1234", Missing: []string{"deploy"}}),
		ev(gh.TypeChecksFailed, gh.SchemaChecks, gh.ChecksPayload{Number: 4, SHA: "abcdef1234", Failed: []string{"ci"}, Missing: []string{"deploy"}}),
		ev(gh.TypeDependencyMet, "core.subscription.alias.v1", map[string]string{"label": "pr:9:merged", "source_type": gh.TypePullMerged}),
		ev(gh.TypeDependencyMet, "core.subscription.alias.v1", map[string]string{"label": "comment:peer", "source_type": gh.TypeCommentAgent}),
		ev(gh.TypeDependencyMet, "core.subscription.alias.v1", map[string]string{"label": "nonsense", "source_type": gh.TypePullMerged}),
		{Type: "core.wait.timeout"},
		{Type: gh.TypeClaimRequested, CorrelationKey: &issue},
	}
	// What a render used to tell its reader to do.
	instructions := []string{"rebase", "resolve them", "push", "wait again", "treat the PR", "find out", "start them", "read it", "act on it", "check where", "say so"}
	for _, e := range events {
		got, ok := gh.RenderEvent(e, nil)
		if !ok {
			t.Fatalf("%s: not rendered", e.Type)
		}
		for _, w := range instructions {
			if strings.Contains(strings.ToLower(got), w) {
				t.Errorf("%s render tells its reader to act (%q):\n%s", e.Type, w, got)
			}
		}
	}
}

func TestToolsRegistration(t *testing.T) {
	tools, err := gh.NewTools(gh.ToolsOptions{Store: nopStore{}, Sources: func() []gh.Source { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	r := tools.Registration()
	if r.Version != extension.ContractVersion || r.Name != gh.Type || r.DependencyFilter == nil ||
		!slices.Equal(r.EventTypes, []string{gh.TypeHoldReleased, gh.TypePullOwned, gh.TypeDependencyMet}) || !slices.Equal(r.SealedEventTypes, []string{gh.TypePullOwned, gh.TypeDependencyMet}) {
		t.Fatalf("registration %+v", r)
	}
	names := map[string]bool{}
	for _, op := range r.Operations {
		if (op.Handler == nil) == (op.Wait == nil) {
			t.Fatalf("%s: exactly one of Handler and Wait", op.Name)
		}
		names[op.Name] = true
	}
	for _, op := range gh.Operations() {
		if !names[op] {
			t.Fatalf("%s listed but not registered", op)
		}
	}
	if len(names) != len(gh.Operations()) {
		t.Fatal("registered operations not listed")
	}
}

type nopStore struct{}

func (nopStore) Transact(context.Context, storage.Guard, func(storage.Tx) error) error { return nil }
