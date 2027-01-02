package github_test

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
)

func scopeWith(t *testing.T, config string) domain.Scope {
	t.Helper()
	meta, _ := json.Marshal(map[string]any{"enabled": true, "extensions": []map[string]any{
		{"name": "repo", "type": "github", "config": json.RawMessage(config), "secret_names": []string{}},
	}})
	return domain.Scope{ID: "eng", Name: "eng", Config: domain.Payload{Schema: "core.config.scope.v1", Data: meta}}
}

// event is an accepted Event. A comment that doesn't say what its author was
// to the entry is given it as the ingress would: alice is an owner, bot this
// daemon's own account and anyone else a stranger.
func event(typ, external string, schema string, p any) domain.AcceptedEvent {
	if c, ok := p.(gh.CommentPayload); ok && c.Standing == "" {
		c.Standing = gh.StandingNone
		if at, known := map[string]gh.Standing{"alice": gh.StandingAuthor, "bot": gh.StandingConnection}[c.Author]; known && typ != gh.TypeCommentBot {
			c.Standing = at
		}
		p = c
	}
	data, _ := json.Marshal(p)
	return domain.AcceptedEvent{Event: domain.Event{ID: "e", Type: typ, Source: ns, DeliveryID: "d",
		CorrelationKey: &domain.CorrelationKey{Source: ns, ExternalID: external}, Data: domain.Payload{Schema: schema, Data: data}}}
}

func match(t *testing.T, scope domain.Scope, e domain.AcceptedEvent, w *domain.Work) extension.RouteDecision {
	t.Helper()
	d, err := gh.Route{}.Match(context.Background(), extension.RouteInput{Event: e, Scope: scope, Work: w})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRouteClaimAdmission(t *testing.T) {
	scope := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`","webhook_secret":"hook"}`)
	issue := func(labels ...string) gh.IssuePayload {
		return gh.IssuePayload{Repo: repo, Number: 1, State: "open", Labels: append([]string{}, labels...), Author: "alice", AuthorAssociation: "MEMBER"}
	}
	stranger := issue()
	stranger.Author, stranger.AuthorAssociation = "mallory", "NONE"
	unknown := issue()
	unknown.AuthorAssociation = ""
	contributor := issue()
	contributor.AuthorAssociation = "CONTRIBUTOR"
	// A member whose org membership is private reads as CONTRIBUTOR; their
	// write permission on the repository admits them, while a contributor
	// who can only read is still refused (#432).
	privateMember := contributor
	privateMember.AuthorPermission = "write"
	privateAdmin := contributor
	privateAdmin.AuthorPermission = "admin"
	readContributor := contributor
	readContributor.AuthorPermission = "read"
	agentFiled := issue()
	agentFiled.Author, agentFiled.AuthorType, agentFiled.AuthorAssociation, agentFiled.ByConnection = "openconduit-bot[bot]", "Bot", "NONE", true
	agentFiled.Body = "Follow-up.\n\n<!-- open-conduit:agent work=work/1 -->"
	// Another App's bot carrying a marker (release notes Dependabot copied
	// in, say) is not this connection's, so it is refused.
	otherBot := agentFiled
	otherBot.Author, otherBot.ByConnection = "dependabot[bot]", false
	forgedMarker := stranger
	forgedMarker.Body = agentFiled.Body
	for name, tc := range map[string]struct {
		p     gh.IssuePayload
		claim bool
	}{
		"plain":                    {issue(), true},
		"skip label":               {issue("backlog"), false},
		"human":                    {issue("bug", "human"), false},
		"claimed by another owner": {issue("agent-in-progress"), false},
		"scheduled waits for hold": {issue("scheduled"), false},
		"closed":                   {gh.IssuePayload{State: "closed"}, false},
		"owner":                    {func() gh.IssuePayload { p := issue(); p.AuthorAssociation = "OWNER"; return p }(), true},
		"collaborator":             {func() gh.IssuePayload { p := issue(); p.AuthorAssociation = "COLLABORATOR"; return p }(), true},
		"stranger":                 {stranger, false},
		"contributor":              {contributor, false},
		"private member, write":    {privateMember, true},
		"private member, admin":    {privateAdmin, true},
		"contributor, read":        {readContributor, false},
		"unknown association":      {unknown, false},
		"an agent's follow-up":     {agentFiled, true},
		"another App's marked bot": {otherBot, false},
		"a stranger's marker":      {forgedMarker, false},
	} {
		d := match(t, scope, event(gh.TypeIssueOpen, "issue/1", gh.SchemaIssue, tc.p), nil)
		if d.Match != tc.claim || d.Match && d.Kind != gh.WorkKind {
			t.Fatalf("%s: %+v", name, d)
		}
	}
	reopened := issue("agent-in-progress")
	reopened.Generation = "reopen-9"
	if d := match(t, scope, event(gh.TypeIssueOpen, "issue/1/generation/reopen-9", gh.SchemaIssue, reopened), nil); !d.Match {
		t.Fatal("a reopened generation carrying our old claim label must be claimable")
	}
	optIn := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`","labels":{"require":["agent"]}}`)
	if match(t, optIn, event(gh.TypeIssueOpen, "issue/1", gh.SchemaIssue, issue()), nil).Match {
		t.Fatal("opt-in scope claimed an unlabelled issue")
	}
	if !match(t, optIn, event(gh.TypeIssueOpen, "issue/1", gh.SchemaIssue, issue("agent")), nil).Match {
		t.Fatal("opt-in label ignored")
	}
	d := match(t, scope, event(gh.TypeIssueOpen, "issue/1", gh.SchemaIssue, stranger), nil)
	if !strings.Contains(d.Reason, "mallory is NONE") || !strings.Contains(d.Reason, "admit.authors") {
		t.Fatalf("a refused author's reason doesn't say why: %q", d.Reason)
	}
	widened := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`","admit":{"authors":["owner","member","collaborator","contributor"]}}`)
	if !match(t, widened, event(gh.TypeIssueOpen, "issue/1", gh.SchemaIssue, contributor), nil).Match || match(t, widened, event(gh.TypeIssueOpen, "issue/1", gh.SchemaIssue, stranger), nil).Match {
		t.Fatal("admit.authors did not widen to exactly the associations named")
	}
	ownersOnly := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`","admit":{"authors":["owner","member"]}}`)
	if match(t, ownersOnly, event(gh.TypeIssueOpen, "issue/1", gh.SchemaIssue, privateMember), nil).Match {
		t.Fatal("write permission admitted an author when admit.authors leaves out COLLABORATOR")
	}
	anyone := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`","admit":{"authors":["*"]}}`)
	if !match(t, anyone, event(gh.TypeIssueOpen, "issue/1", gh.SchemaIssue, stranger), nil).Match {
		t.Fatal(`admit.authors "*" refused a stranger`)
	}
	// A claim by hand overrides the author rule, as it does the labels.
	claim := event(gh.TypeClaimRequested, "issue/1", "", struct{}{})
	claim.Event.Source = extension.ActionSource
	if !match(t, scope, claim, nil).Match {
		t.Fatal("a claim by hand was refused")
	}
	// Comments, PRs and checks never create Work.
	for _, typ := range []string{gh.TypeCommentHuman, gh.TypePullOpen, gh.TypeChecksFailed, gh.TypeIssueClosed} {
		if match(t, scope, event(typ, "issue/1", gh.SchemaComment, gh.CommentPayload{Body: "x"}), nil).Match {
			t.Fatalf("%s created Work", typ)
		}
	}
	// Events from another namespace or scope are not this handler's.
	foreign := event(gh.TypeIssueOpen, "issue/1", gh.SchemaIssue, issue())
	foreign.Event.Source = "github/github.com/other/repo"
	if match(t, scope, foreign, nil).Match {
		t.Fatal("foreign namespace matched")
	}
}

func TestRouteInputSelection(t *testing.T) {
	scope := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`"}`)
	work := &domain.Work{ID: "work/1", Kind: gh.WorkKind, ScopeID: "eng", State: domain.WorkRunning,
		CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: "issue/5"}}}
	comment := func(typ string, p gh.CommentPayload) bool {
		d := match(t, scope, event(typ, "issue/5", gh.SchemaComment, p), work)
		return d.Match && d.Deliver != extension.DeliverNone
	}
	if !comment(gh.TypeCommentHuman, gh.CommentPayload{Author: "alice", Kind: gh.KindIssue, Body: "please change the colour"}) {
		t.Fatal("human comment not delivered")
	}
	early := event(gh.TypeCommentHuman, "issue/5", gh.SchemaComment, gh.CommentPayload{Author: "alice", Kind: gh.KindIssue, Body: "x", Edited: true})
	if !match(t, scope, early, work).Match {
		t.Fatal("a comment edited before it was first seen not delivered")
	}
	// An edit is history, never input: a skip would let a parked Work's wait
	// take it.
	early.Event.Revises = true
	if d := match(t, scope, early, work); !d.Match || d.Deliver != extension.DeliverNone {
		t.Fatalf("an edit of a comment already seen: %+v", d)
	}
	late := event(gh.TypeCommentHuman, "issue/5", gh.SchemaComment, gh.CommentPayload{Author: "alice", Kind: gh.KindIssue, Body: "x"})
	late.Event.Revises = true
	if d := match(t, scope, late, work); !d.Match || d.Deliver != extension.DeliverNone {
		t.Fatalf("an original accepted after its edit: %+v", d)
	}
	if comment(gh.TypeCommentBot, gh.CommentPayload{Author: "alice", Kind: gh.KindIssue, Body: "beep"}) {
		t.Fatal("unmarked bot comment delivered")
	}
	if comment(gh.TypeCommentAgent, gh.CommentPayload{Author: "bot", Kind: gh.KindIssue, Body: "my note", Agent: &gh.Agent{Work: "work/1"}}) {
		t.Fatal("own note handed back")
	}
	// What the Work itself said and made stays in its history; an unmarked
	// note, or a PR another Work opened, doesn't.
	mark := func(work string) gh.PullPayload {
		return gh.PullPayload{Number: 6, Title: "x", HeadRef: "agent/issue-5", Issue: &gh.IssueRef{Repo: repo, Number: 5}, Body: "b\n\n<!-- open-conduit:agent work=" + work + " -->\n"}
	}
	forked := mark("work/1")
	forked.Fork = true
	elsewhere := mark("work/1")
	elsewhere.HeadRef = "patch-1"
	for name, tc := range map[string]struct {
		typ, schema string
		p           any
		kept        bool
	}{
		"a fork's PR with a copied mark":   {gh.TypePullOpen, gh.SchemaPull, forked, false},
		"a branch's PR with a copied mark": {gh.TypePullOpen, gh.SchemaPull, elsewhere, false},
		"own note":                         {gh.TypeCommentAgent, gh.SchemaComment, gh.CommentPayload{Author: "bot", Kind: gh.KindIssue, Body: "my note", Agent: &gh.Agent{Work: "work/1"}}, true},
		"unmarked":                         {gh.TypeCommentAgent, gh.SchemaComment, gh.CommentPayload{Author: "bot", Kind: gh.KindIssue, Body: "a note", Agent: &gh.Agent{}}, false},
		"own PR":                           {gh.TypePullOpen, gh.SchemaPull, mark("work/1"), true},
		"another's PR":                     {gh.TypePullOpen, gh.SchemaPull, mark("work/9"), false},
	} {
		d := match(t, scope, event(tc.typ, "issue/5", tc.schema, tc.p), work)
		if d.Match != tc.kept || tc.kept && d.Deliver != extension.DeliverNone {
			t.Errorf("%s: %+v", name, d)
		}
	}
	if !comment(gh.TypeCommentAgent, gh.CommentPayload{Author: "bot", Kind: gh.KindIssue, Body: "I'm doing the header", Agent: &gh.Agent{Work: "work/9"}}) {
		t.Fatal("another agent's comment not delivered")
	}
	// An approval with no text is history too, never input: a skip would let
	// a parked Work's wait take it.
	if d := match(t, scope, event(gh.TypeCommentHuman, "issue/5", gh.SchemaComment, gh.CommentPayload{Author: "alice", Kind: gh.KindReview, State: "APPROVED"}), work); !d.Match || d.Deliver != extension.DeliverNone {
		t.Fatalf("an approval with no text: %+v", d)
	}
	if !comment(gh.TypeCommentHuman, gh.CommentPayload{Author: "alice", Kind: gh.KindReview, State: "CHANGES_REQUESTED", Body: "rename"}) {
		t.Fatal("review with body not delivered")
	}
	for typ, want := range map[string]bool{
		gh.TypeIssueClosed: true, gh.TypePullMerged: true, gh.TypePullClosed: true, gh.TypePullConflicts: true, gh.TypePullDequeued: true, gh.TypeChecksPassed: true, gh.TypeChecksFailed: true,
		gh.TypeIssueOpen: false, gh.TypePullOpen: false, gh.TypeChecksPending: false, gh.TypeDelivery: false,
	} {
		if got := match(t, scope, event(typ, "issue/5", "", struct{}{}), work).Match; got != want {
			t.Fatalf("%s on existing Work: match=%v want %v", typ, got, want)
		}
	}
}

// Only an approval, and passing checks on a PR the Work made, are finishing
// news (RouteDecision.Finishing). Anything that may ask for changes isn't, nor
// are passing checks to a PR's own Work, whose review may begin with them.
func TestRouteMarksFinishingNews(t *testing.T) {
	scope := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`","track_pull_requests":true}`)
	issue := &domain.Work{ID: "work/1", Kind: gh.WorkKind, ScopeID: "eng", CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: "issue/5"}}}
	opened := &domain.Work{ID: "work/2", Kind: "slack.thread", ScopeID: "eng", CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: "pr/6"}}}
	pull := &domain.Work{ID: "work/3", Kind: gh.WorkKindPull, ScopeID: "eng", CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: "pull_request/6"}}}
	review := func(state, body string) gh.CommentPayload {
		return gh.CommentPayload{Author: "alice", Kind: gh.KindReview, State: state, Body: body}
	}
	for _, tc := range []struct {
		name, typ string
		p         any
		// issue is the answer for the Work of the PR's issue and for Work
		// that opened the PR without one; pull for the PR's own Work.
		issue, pull bool
	}{
		{"checks passed", gh.TypeChecksPassed, struct{}{}, true, false},
		{"approved, from the API", gh.TypeCommentHuman, review("APPROVED", "Good."), true, true},
		{"approved, from a webhook", gh.TypeCommentAgent, review("approved", "Good."), true, true},
		{"changes requested", gh.TypeCommentHuman, review("CHANGES_REQUESTED", "Rename it."), false, false},
		{"reviewed", gh.TypeCommentHuman, review("COMMENTED", "Why this offset?"), false, false},
		{"an inline comment", gh.TypeCommentHuman, gh.CommentPayload{Author: "alice", Kind: gh.KindReviewComment, State: "APPROVED", Body: "Rename it."}, false, false},
		{"a comment", gh.TypeCommentHuman, gh.CommentPayload{Author: "alice", Kind: gh.KindIssue, Body: "approved"}, false, false},
		{"checks failed", gh.TypeChecksFailed, struct{}{}, false, false},
		{"no checks", gh.TypeChecksNone, struct{}{}, false, false},
		{"checks missing", gh.TypeChecksMissing, struct{}{}, false, false},
		{"conflicts", gh.TypePullConflicts, struct{}{}, false, false},
		{"left the merge queue", gh.TypePullDequeued, struct{}{}, false, false},
		{"merged", gh.TypePullMerged, struct{}{}, false, false},
	} {
		for _, on := range []struct {
			work   *domain.Work
			key    string
			config string
			want   bool
		}{{issue, "issue/5", `{}`, tc.issue}, {opened, "pr/6", `{}`, tc.issue}, {pull, "pull_request/6", `{"claim":"pull_requests"}`, tc.pull}} {
			d := matchRoute(t, scope, on.config, event(tc.typ, on.key, gh.SchemaComment, tc.p), on.work)
			if !d.Match || d.Finishing != on.want {
				t.Errorf("%s for %s: %+v, want finishing %v", tc.name, on.work.Kind, d, on.want)
			}
		}
	}
}

// An approval settles the topics of the replies it closes, with or without
// text. Only a reply has one: a new inline comment asks for something.
func TestRouteSettlesTheRepliesAnApprovalCloses(t *testing.T) {
	scope := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`"}`)
	work := &domain.Work{ID: "work/1", Kind: gh.WorkKind, ScopeID: "eng", CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: "issue/5"}}}
	decide := func(p gh.CommentPayload) extension.RouteDecision {
		t.Helper()
		p.Author = "alice"
		d := match(t, scope, event(gh.TypeCommentHuman, "issue/5", gh.SchemaComment, p), work)
		if !d.Match {
			t.Fatalf("%+v: %+v", p, d)
		}
		return d
	}
	reply := decide(gh.CommentPayload{ID: 7, Kind: gh.KindReviewComment, InReplyTo: 3, Body: "Fixed. Resolving."})
	other := decide(gh.CommentPayload{ID: 8, Kind: gh.KindReviewComment, InReplyTo: 3, Body: "Still wrong."})
	if reply.Topic == "" || reply.Topic == other.Topic || reply.Finishing || len(reply.Settles) > 0 {
		t.Fatalf("replies: %+v and %+v", reply, other)
	}
	for _, kind := range []string{gh.KindReviewComment, gh.KindPullRequest, gh.KindIssue} {
		if d := decide(gh.CommentPayload{ID: 7, Kind: kind, Body: "Rename it."}); d.Topic != "" {
			t.Errorf("a new %s has the topic %q", kind, d.Topic)
		}
	}
	for _, body := range []string{"Good now.", ""} {
		d := decide(gh.CommentPayload{ID: 9, Kind: gh.KindReview, State: "APPROVED", Body: body, Closes: []int64{7}})
		if !slices.Equal(d.Settles, []string{reply.Topic}) || (d.Deliver == extension.DeliverNone) != (body == "") {
			t.Errorf("an approval saying %q: %+v", body, d)
		}
	}
	if d := decide(gh.CommentPayload{ID: 9, Kind: gh.KindReview, State: "CHANGES_REQUESTED", Body: "No.", Closes: []int64{7}}); len(d.Settles) > 0 {
		t.Errorf("a review that asks for changes: %+v", d)
	}
}

// A GitHub issue's Work says what it is: the issue's title, number, author
// and link, then the link of a PR whose input reaches it.
func TestRouteDisplay(t *testing.T) {
	scope := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`","webhook_secret":"hook"}`)
	issue := gh.IssuePayload{Repo: repo, Number: 136, State: "open", Title: "TUI: show a held Work's reason in the list\nmore", Author: "example-user", AuthorAssociation: "OWNER", URL: "https://github.com/" + repo + "/issues/136"}
	d := match(t, scope, event(gh.TypeIssueOpen, "issue/136", gh.SchemaIssue, issue), nil)
	want := domain.WorkDisplay{Title: "TUI: show a held Work's reason in the list", Ref: "#136", Requester: "example-user", Links: []domain.Link{{Label: "Issue #136", URL: "https://github.com/" + repo + "/issues/136"}}}
	if d.Display == nil || !reflect.DeepEqual(*d.Display, want) {
		t.Fatalf("display %+v", d.Display)
	}
	if err := extension.ValidateDisplay(d.Display); err != nil {
		t.Fatal(err)
	}
	w := &domain.Work{ID: "work/136", Kind: gh.WorkKind, State: domain.WorkReady, Display: d.Display}
	d = match(t, scope, event(gh.TypeChecksPassed, "issue/136", gh.SchemaChecks, gh.ChecksPayload{Repo: repo, Number: 137, Complete: true}), w)
	if !d.Match || d.Display == nil || len(d.Display.Links) != 2 || d.Display.Links[1] != (domain.Link{Label: "PR #137", URL: "https://github.com/" + repo + "/pull/137"}) {
		t.Fatalf("checks on PR #137: %+v", d.Display)
	}
	w.Display = d.Display
	// A close found once the issue was open again says nothing of the issue.
	reopened := event(gh.TypeIssueClosed, "issue/136", gh.SchemaIssue, gh.IssuePayload{Repo: repo, Number: 136, State: "closed", ReopenedAt: &time.Time{}, URL: issue.URL})
	if d = match(t, scope, reopened, w); !d.Match || d.Display != nil {
		t.Fatalf("a close without a title changed the display: %+v", d.Display)
	}
	if text, ok := gh.RenderEvent(reopened.Event, nil); !ok || !strings.Contains(text, "The issue was closed") || !strings.Contains(text, "reopened") {
		t.Fatalf("rendered as %q", text)
	}
	if d = match(t, scope, event(gh.TypePullMerged, "issue/136", gh.SchemaPull, gh.PullPayload{Repo: repo, Number: 137, URL: "https://github.com/" + repo + "/pull/137"}), w); !d.Match || d.Display != nil {
		t.Fatalf("a PR already linked changed the display: %+v", d.Display)
	}
}

func matchRoute(t *testing.T, scope domain.Scope, config string, e domain.AcceptedEvent, w *domain.Work) extension.RouteDecision {
	t.Helper()
	d, err := gh.Route{}.Match(context.Background(), extension.RouteInput{Event: e, Scope: scope, Work: w,
		Route: domain.Route{Name: "pulls", Handler: "github", Binding: "reviewer", Config: domain.Payload{Data: json.RawMessage(config)}}})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestParseRoute(t *testing.T) {
	for _, raw := range []string{``, `{}`, `null`, `{"claim":"issues"}`, `{"claim":"pull_requests"}`, `{"claim":"pull_requests","drafts":true}`, `{"claim":"pull_requests","authors":["dependabot[bot]","renovate[bot]"]}`, `{"authors":["dependabot[bot]"]}`, `{"claim":"issues","authors":["dependabot[bot]"]}`, `{"claim":"acknowledgements"}`} {
		if err := gh.ValidateRoute(json.RawMessage(raw)); err != nil {
			t.Fatalf("%q: %v", raw, err)
		}
	}
	for _, raw := range []string{`{"claim":"prs"}`, `{"claim":"issues","drafts":true}`, `{"label":"x"}`, `{"authors":[""]}`, `{"claim":"pull_requests","authors":[""]}`, `{"claim":"pull_requests","authors":["acme/bots"]}`, `{"claim":"acknowledgements","drafts":true}`, `{"claim":"acknowledgements","authors":["mallory"]}`} {
		if gh.ValidateRoute(json.RawMessage(raw)) == nil {
			t.Fatalf("%q validated", raw)
		}
	}
}

// An issues route with authors claims only those logins' issues, admitted by
// name, and the labels still decide. What names no author it leaves to a
// route without authors, and other Work's news stays on that Work's binding.
func TestIssuesRouteNamesAuthors(t *testing.T) {
	scope := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`","labels":{"require":["agent"]}}`)
	const tracker = `{"authors":["Some-Tracker[bot]"]}`
	issue := func(author, association string, labels ...string) domain.AcceptedEvent {
		return event(gh.TypeIssueOpen, "issue/1", gh.SchemaIssue, gh.IssuePayload{Repo: repo, Number: 1, State: "open", Labels: labels, Author: author, AuthorType: "Bot", AuthorAssociation: association})
	}
	for name, tc := range map[string]struct {
		config string
		e      domain.AcceptedEvent
		reason string // "" when claimed
	}{
		"the named bot":                 {tracker, issue("some-tracker[bot]", "NONE", "agent"), ""},
		"without the required label":    {tracker, issue("some-tracker[bot]", "NONE"), "none of agent"},
		"with a skip label":             {tracker, issue("some-tracker[bot]", "NONE", "agent", "backlog"), "skip label backlog"},
		"already claimed":               {tracker, issue("some-tracker[bot]", "NONE", "agent", "agent-in-progress"), "already carries"},
		"another bot":                   {tracker, issue("other[bot]", "NONE", "agent"), "the issue is by other[bot], not one of this route's authors (Some-Tracker[bot])"},
		"the team":                      {tracker, issue("alice", "MEMBER", "agent"), "not one of this route's authors"},
		"the team, on the next route":   {`{}`, issue("alice", "MEMBER", "agent"), ""},
		"the bot, on the next route":    {`{}`, issue("some-tracker[bot]", "NONE", "agent"), "is NONE on the repository"},
		"a stranger, on the next route": {`{}`, issue("mallory", "NONE", "agent"), "is NONE on the repository"},
	} {
		d := matchRoute(t, scope, tc.config, tc.e, nil)
		if d.Match != (tc.reason == "") || !strings.Contains(d.Reason, tc.reason) || d.Match && d.Kind != gh.WorkKind {
			t.Errorf("%s: %+v", name, d)
		}
	}
	claim := event(gh.TypeClaimRequested, "issue/1", "", struct{}{})
	claim.Event.Source = extension.ActionSource
	if d := matchRoute(t, scope, tracker, claim, nil); d.Match || !strings.Contains(d.Reason, "without authors") {
		t.Fatalf("a claim by hand: %+v", d)
	}
	held := &domain.Work{ID: "work/h", Kind: gh.WorkKindHeld}
	released := event(gh.TypeHoldReleased, "issue/1", gh.SchemaHoldReleased, gh.ReleasedPayload{Why: "now"})
	released.Event.WorkID = held.ID
	if d := matchRoute(t, scope, tracker, released, held); d.Match || !strings.Contains(d.Reason, "without authors") {
		t.Fatalf("a held issue's release: %+v", d)
	}
	if d := matchRoute(t, scope, `{}`, released, held); !d.Match || d.Deliver != extension.DeliverRoute {
		t.Fatalf("a held issue's release on the next route: %+v", d)
	}
	// A comment during the hold must not queue on the hold's own binding.
	comment := event(gh.TypeCommentHuman, "issue/1", gh.SchemaComment, gh.CommentPayload{Author: "alice", Kind: gh.KindIssue, Body: "also the footer"})
	if d := matchRoute(t, scope, `{}`, comment, held); !d.Match || d.Deliver != extension.DeliverRoute {
		t.Fatalf("a comment on a held issue: %+v", d)
	}
	if d := matchRoute(t, scope, `{}`, comment, &domain.Work{ID: "work/1", Kind: gh.WorkKind}); !d.Match || d.Deliver != extension.DeliverCurrent {
		t.Fatalf("a comment on a claimed issue: %+v", d)
	}
}

// A route that matches labels claims only what carries one, in any case, and
// leaves the rest to the next route. It admits nothing the entry doesn't, and a
// claim by hand goes by the labels the issue had.
func TestRouteMatchesLabels(t *testing.T) {
	scope := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`","track_pull_requests":true}`)
	const docs, docPulls = `{"match":{"labels":["Docs","guide"]}}`, `{"claim":"pull_requests","match":{"labels":["docs"]}}`
	issue := func(association string, labels ...string) domain.AcceptedEvent {
		return event(gh.TypeIssueOpen, "issue/1", gh.SchemaIssue, gh.IssuePayload{Repo: repo, Number: 1, State: "open", Labels: labels, Author: "alice", AuthorAssociation: association})
	}
	pull := func(labels ...string) domain.AcceptedEvent {
		return event(gh.TypePullOpen, gh.PullRequestKey(7), gh.SchemaPull, gh.PullPayload{Repo: repo, Number: 7, State: "open", Labels: labels, Author: "alice", AuthorAssociation: "OWNER"})
	}
	claim := func(data any) domain.AcceptedEvent {
		e := event(gh.TypeClaimRequested, "issue/1", gh.SchemaClaim, data)
		e.Event.Source = extension.ActionSource
		return e
	}
	for name, tc := range map[string]struct {
		config string
		e      domain.AcceptedEvent
		reason string // "" when claimed
	}{
		"a label it names":           {docs, issue("OWNER", "bug", "docs"), ""},
		"none of them":               {docs, issue("OWNER", "bug"), "the issue has none of this route's labels (Docs, guide)"},
		"no label, the next route":   {`{}`, issue("OWNER"), ""},
		"a stranger's":               {docs, issue("NONE", "docs"), "is NONE on the repository"},
		"a skip label":               {docs, issue("OWNER", "docs", "backlog"), "skip label backlog"},
		"a PR with it":               {docPulls, pull("docs"), ""},
		"a PR without":               {docPulls, pull("bug"), "the PR has none of this route's labels (docs)"},
		"claimed by hand":            {docs, claim(map[string]any{"number": 1, "labels": []string{"guide"}}), ""},
		"claimed by hand without it": {docs, claim(map[string]any{"number": 1}), "none of this route's labels"},
		"claimed, the next route":    {`{}`, claim(map[string]any{"number": 1}), ""},
	} {
		if d := matchRoute(t, scope, tc.config, tc.e, nil); d.Match != (tc.reason == "") || !strings.Contains(d.Reason, tc.reason) {
			t.Errorf("%s: %+v", name, d)
		}
	}
	held := &domain.Work{ID: "work/h", Kind: gh.WorkKindHeld}
	comment := event(gh.TypeCommentHuman, "issue/1", gh.SchemaComment, gh.CommentPayload{Author: "alice", Kind: gh.KindIssue, Body: "also the footer"})
	if d := matchRoute(t, scope, docs, comment, held); d.Match || !strings.Contains(d.Reason, "without match") {
		t.Fatalf("a held issue's comment: %+v", d)
	}
	if d := matchRoute(t, scope, docs, comment, &domain.Work{ID: "work/1", Kind: gh.WorkKind}); !d.Match {
		t.Fatalf("news of a claimed issue, which it need not match any more: %+v", d)
	}
	for config, path := range map[string]string{`{"match":{"label":["docs"]}}`: "/match/label", `{"match":{"labels":[""]}}`: "/match/labels/0", `{"claim":"acknowledgements","match":{"labels":["docs"]}}`: "/match"} {
		if d := extension.ConfigDiagnostics(gh.ValidateRoute([]byte(config))); len(d) != 1 || d[0].Path != path {
			t.Errorf("%s: %+v", config, d)
		}
	}
}

// A pull_requests route claims each open PR's copy as the PR's own Work,
// whether or not an issue's Work owns the PR's issue key, and hands it only
// the copies' news; an issues route never touches the PR's Work.
func TestRouteClaimsPullRequests(t *testing.T) {
	cfg := `{"namespace":"` + ns + `","scope":"eng","repo":"` + repo + `","track_pull_requests":true}`
	scope := scopeWith(t, cfg)
	const pulls = `{"claim":"pull_requests"}`
	pull := gh.PullPayload{Repo: repo, Number: 7, State: "open", Title: "Make the header blue", Author: "alice", AuthorAssociation: "COLLABORATOR", URL: "https://github.com/" + repo + "/pull/7", HeadSHA: "a1"}
	open := event(gh.TypePullOpen, gh.PullRequestKey(7), gh.SchemaPull, pull)

	d := matchRoute(t, scope, pulls, open, nil)
	if !d.Match || d.Kind != gh.WorkKindPull {
		t.Fatalf("open PR not claimed: %+v", d)
	}
	want := domain.WorkDisplay{Title: "Make the header blue", Ref: "#7", Requester: "alice", Links: []domain.Link{{Label: "PR #7", URL: pull.URL}}}
	if d.Display == nil || !reflect.DeepEqual(*d.Display, want) {
		t.Fatalf("PR display %+v", d.Display)
	}
	// A fork's PR, or a stranger's, starts nothing unless admit widens it.
	fork := pull
	fork.Fork = true
	stranger := pull
	stranger.Author, stranger.AuthorAssociation = "mallory", "FIRST_TIME_CONTRIBUTOR"
	writer := stranger
	writer.AuthorAssociation, writer.AuthorPermission = "CONTRIBUTOR", "write"
	if !matchRoute(t, scope, pulls, event(gh.TypePullOpen, gh.PullRequestKey(7), gh.SchemaPull, writer), nil).Match {
		t.Fatal("a PR by an author with write permission was refused")
	}
	for name, p := range map[string]gh.PullPayload{"fork": fork, "stranger": stranger} {
		if d := matchRoute(t, scope, pulls, event(gh.TypePullOpen, gh.PullRequestKey(7), gh.SchemaPull, p), nil); d.Match || d.Reason == "" {
			t.Fatalf("%s's PR claimed: %+v", name, d)
		}
	}
	widened := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`","track_pull_requests":true,"admit":{"forks":true}}`)
	if !matchRoute(t, widened, pulls, event(gh.TypePullOpen, gh.PullRequestKey(7), gh.SchemaPull, fork), nil).Match {
		t.Fatal("admit.forks refused a collaborator's fork")
	}
	if matchRoute(t, widened, pulls, event(gh.TypePullOpen, gh.PullRequestKey(7), gh.SchemaPull, stranger), nil).Match {
		t.Fatal("admit.forks admitted a stranger")
	}
	// The issues route leaves the copy alone, and the pull_requests route
	// the PR's original observation (keyed to its issue or to pr/N).
	if match(t, scope, open, nil).Match {
		t.Fatal("an issues route claimed a PR's copy")
	}
	for _, key := range []string{"issue/3", "pr/7"} {
		if matchRoute(t, scope, pulls, event(gh.TypePullOpen, key, gh.SchemaPull, pull), nil).Match {
			t.Fatalf("a pull_requests route claimed the original under %s", key)
		}
	}
	draft := pull
	draft.Draft = true
	if matchRoute(t, scope, pulls, event(gh.TypePullOpen, gh.PullRequestKey(7), gh.SchemaPull, draft), nil).Match {
		t.Fatal("a draft was claimed by default")
	}
	if !matchRoute(t, scope, `{"claim":"pull_requests","drafts":true}`, event(gh.TypePullOpen, gh.PullRequestKey(7), gh.SchemaPull, draft), nil).Match {
		t.Fatal("drafts: true did not claim a draft")
	}
	// authors claims only those logins' PRs; another's falls through.
	const deps = `{"claim":"pull_requests","authors":["dependabot[bot]","Renovate[bot]"]}`
	if d := matchRoute(t, scope, deps, open, nil); d.Match || !strings.Contains(d.Reason, "not one of this route's authors") {
		t.Fatalf("an authors route claimed alice's PR: %+v", d)
	}
	// It admits them by name though admit.authors doesn't name their
	// association, but not from a fork, and admits no one else by it.
	for _, login := range []string{"dependabot[bot]", "renovate[bot]"} {
		bot := pull
		bot.Author, bot.AuthorAssociation = login, "NONE"
		if d := matchRoute(t, scope, deps, event(gh.TypePullOpen, gh.PullRequestKey(7), gh.SchemaPull, bot), nil); !d.Match {
			t.Fatalf("an authors route did not claim %s's PR: %+v", login, d)
		}
		if d := matchRoute(t, scope, pulls, event(gh.TypePullOpen, gh.PullRequestKey(7), gh.SchemaPull, bot), nil); d.Match {
			t.Fatalf("a route without authors admitted %s: %+v", login, d)
		}
		bot.Fork = true
		if d := matchRoute(t, scope, deps, event(gh.TypePullOpen, gh.PullRequestKey(7), gh.SchemaPull, bot), nil); d.Match || !strings.Contains(d.Reason, "fork") {
			t.Fatalf("an authors route claimed %s's fork: %+v", login, d)
		}
	}
	closed := pull
	closed.State = "closed"
	if matchRoute(t, scope, pulls, event(gh.TypePullClosed, gh.PullRequestKey(7), gh.SchemaPull, closed), nil).Match {
		t.Fatal("a closed PR started Work")
	}
	if matchRoute(t, scope, pulls, event(gh.TypeCommentHuman, gh.PullRequestKey(7), gh.SchemaComment, gh.CommentPayload{Author: "alice", Kind: gh.KindPullRequest, Number: 7, Body: "x"}), nil).Match {
		t.Fatal("a comment started Work")
	}
	// Without track_pull_requests the entry observes no copies, and
	// the route says so in a trace.
	plain := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`"}`)
	if d := matchRoute(t, plain, pulls, open, nil); d.Match || !strings.Contains(d.Reason, "track_pull_requests") {
		t.Fatalf("claimed without track_pull_requests: %+v", d)
	}

	own := &domain.Work{ID: "work/r7", Kind: gh.WorkKindPull, ScopeID: "eng", State: domain.WorkRunning,
		CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: gh.PullRequestKey(7)}}}
	in := func(typ string, p any) bool {
		schema := gh.SchemaPull
		if _, ok := p.(gh.CommentPayload); ok {
			schema = gh.SchemaComment
		}
		e := event(typ, gh.PullRequestKey(7), schema, p)
		if match(t, scope, e, own).Match {
			t.Fatalf("an issues route took %s for a PR's Work", typ)
		}
		d := matchRoute(t, scope, pulls, e, own)
		return d.Match && d.Deliver != extension.DeliverNone
	}
	pushed := pull
	pushed.HeadSHA = "b2"
	merged := pull
	merged.State, merged.Merged = "closed", true
	for name, tc := range map[string]struct {
		typ  string
		p    any
		want bool
	}{
		"push":               {gh.TypePullOpen, pushed, true},
		"merge":              {gh.TypePullMerged, merged, true},
		"close":              {gh.TypePullClosed, closed, true},
		"human reply":        {gh.TypeCommentHuman, gh.CommentPayload{Author: "alice", Kind: gh.KindReviewComment, Number: 7, Body: "done, see a1b2"}, true},
		"builder's reply":    {gh.TypeCommentAgent, gh.CommentPayload{Author: "bot", Kind: gh.KindReviewComment, Number: 7, Body: "fixed", Agent: &gh.Agent{Work: "work/3"}}, true},
		"own review":         {gh.TypeCommentAgent, gh.CommentPayload{Author: "bot", Kind: gh.KindReview, Number: 7, Body: "please rename", Agent: &gh.Agent{Work: "work/r7"}}, false},
		"own inline comment": {gh.TypeCommentAgent, gh.CommentPayload{Author: "bot", Kind: gh.KindReviewComment, Number: 7, Body: "here", Agent: &gh.Agent{Work: "work/r7"}}, false},
		"edited unseen":      {gh.TypeCommentHuman, gh.CommentPayload{Author: "alice", Kind: gh.KindPullRequest, Number: 7, Body: "x", Edited: true}, true},
		"empty review":       {gh.TypeCommentHuman, gh.CommentPayload{Author: "alice", Kind: gh.KindReview, Number: 7, State: "APPROVED"}, false},
		"unmarked bot":       {gh.TypeCommentBot, gh.CommentPayload{Author: "alice", Kind: gh.KindPullRequest, Number: 7, Body: "deployed"}, false},
		"conversation":       {gh.TypeCommentHuman, gh.CommentPayload{Author: "alice", Kind: gh.KindPullRequest, Number: 7, Body: "looks close"}, true},
		"review with a body": {gh.TypeCommentHuman, gh.CommentPayload{Author: "alice", Kind: gh.KindReview, Number: 7, State: "COMMENTED", Body: "one more thing"}, true},
		"checks passed":      {gh.TypeChecksPassed, pull, true},
		"checks failed":      {gh.TypeChecksFailed, pull, true},
		"checks pending":     {gh.TypeChecksPending, pull, false},
		"conflicts":          {gh.TypePullConflicts, pull, true},
		"left the queue":     {gh.TypePullDequeued, pull, true},
	} {
		if got := in(tc.typ, tc.p); got != tc.want {
			t.Fatalf("%s: match=%v want %v", name, got, tc.want)
		}
	}
	// A pull_requests route never feeds an issue's Work.
	builder := &domain.Work{ID: "work/3", Kind: gh.WorkKind, ScopeID: "eng", State: domain.WorkRunning,
		CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: "issue/3"}}}
	if matchRoute(t, scope, pulls, event(gh.TypePullMerged, "issue/3", gh.SchemaPull, merged), builder).Match {
		t.Fatal("a pull_requests route fed an issue's Work")
	}
}

func TestLabelsBacklog(t *testing.T) {
	for skip, want := range map[string]string{"": "", "human": "human", "human,Backlog": "Backlog", "backlog,human": "backlog"} {
		l := gh.Labels{}
		if skip != "" {
			l.Skip = strings.Split(skip, ",")
		}
		if got := l.Backlog(); got != want {
			t.Fatalf("skip %q: backlog %q, want %q", skip, got, want)
		}
	}
	if gh.DefaultLabels().Backlog() != "backlog" {
		t.Fatal("default backlog label")
	}
}

// An acknowledgements route claims the copy of a new issue's opening when
// admit.authors doesn't admit its author, the inverse of an issues route,
// and says why it skips anyone else. The Work owns only the copy's key,
// takes no input once it exists, and leaves the issue's key free for an
// issues route or a claim by hand.
func TestRouteClaimsAcknowledgements(t *testing.T) {
	scope := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`","acknowledge_issues":true}`)
	const acks = `{"claim":"acknowledgements"}`
	issue := gh.IssuePayload{Repo: repo, Number: 9, State: "open", Title: "Header wobbles", Author: "mallory", AuthorAssociation: "NONE", URL: "https://github.com/" + repo + "/issues/9"}
	copied := event(gh.TypeIssueOpen, gh.IssueAckKey(9), gh.SchemaIssue, issue)

	d := matchRoute(t, scope, acks, copied, nil)
	if !d.Match || d.Kind != gh.WorkKindAck || !strings.Contains(d.Reason, "mallory") {
		t.Fatalf("an outsider's issue was not acknowledged: %+v", d)
	}
	if d.Display == nil || d.Display.Ref != "#9" || d.Display.Title != "Header wobbles" {
		t.Fatalf("ack display %+v", d.Display)
	}
	for name, tc := range map[string]struct {
		mutate func(*gh.IssuePayload)
		reason string
	}{
		"member":          {func(p *gh.IssuePayload) { p.AuthorAssociation = "MEMBER" }, "admit.authors admits"},
		"private member":  {func(p *gh.IssuePayload) { p.AuthorAssociation, p.AuthorPermission = "CONTRIBUTOR", "write" }, "admit.authors admits"},
		"other bot":       {func(p *gh.IssuePayload) { p.Author, p.AuthorType = "dependabot[bot]", "Bot" }, "bot"},
		"own follow-up":   {func(p *gh.IssuePayload) { p.Author, p.AuthorType, p.ByConnection = "conduit[bot]", "Bot", true }, "bot"},
		"another's issue": {func(p *gh.IssuePayload) { p.Number = 10 }, "unreadable"},
	} {
		p := issue
		tc.mutate(&p)
		if d := matchRoute(t, scope, acks, event(gh.TypeIssueOpen, gh.IssueAckKey(9), gh.SchemaIssue, p), nil); d.Match || !strings.Contains(d.Reason, tc.reason) {
			t.Fatalf("%s: %+v, want a skip saying %q", name, d, tc.reason)
		}
	}
	// admit.authors "*" admits everyone, so no one is acknowledged.
	open := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`","acknowledge_issues":true,"admit":{"authors":["*"]}}`)
	if d := matchRoute(t, open, acks, copied, nil); d.Match {
		t.Fatalf("acknowledged an admitted author: %+v", d)
	}
	// Only the copy: the issue's own observation, a comment and an entry
	// without acknowledge_issues start nothing.
	if d := matchRoute(t, scope, acks, event(gh.TypeIssueOpen, gh.IssueKey(9, ""), gh.SchemaIssue, issue), nil); d.Match {
		t.Fatalf("acknowledged the issue's own observation: %+v", d)
	}
	plain := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`"}`)
	if d := matchRoute(t, plain, acks, copied, nil); d.Match || !strings.Contains(d.Reason, "acknowledge_issues") {
		t.Fatalf("acknowledged without acknowledge_issues: %+v", d)
	}
	// Once acknowledged, nothing reaches the Work: a re-observation of the
	// copy (reconcile, a redelivery) is not a second acknowledgement.
	ack := &domain.Work{ID: "work/a9", Kind: gh.WorkKindAck, ScopeID: "eng", State: domain.WorkCompleted,
		CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: gh.IssueAckKey(9)}}}
	if d := matchRoute(t, scope, acks, copied, ack); d.Match || !strings.Contains(d.Reason, "already acknowledged") {
		t.Fatalf("re-acknowledged: %+v", d)
	}
	// An issues route and a hold route leave the copy alone, and the
	// issue's own key stays free to claim, by admission or by hand.
	if d := match(t, scope, copied, nil); d.Match {
		t.Fatalf("an issues route claimed the copy: %+v", d)
	}
	if d := match(t, scope, copied, ack); d.Match {
		t.Fatalf("an issues route fed the ack Work: %+v", d)
	}
	scheduled := issue
	scheduled.Labels = []string{"scheduled"}
	if d, _ := (gh.HoldRoute{}).Match(context.Background(), extension.RouteInput{Event: event(gh.TypeIssueOpen, gh.IssueAckKey(9), gh.SchemaIssue, scheduled), Scope: scope}); d.Match {
		t.Fatalf("a hold route claimed the copy: %+v", d)
	}
	claim := domain.AcceptedEvent{Event: domain.Event{ID: "c", Type: gh.TypeClaimRequested, Source: extension.ActionSource, DeliveryID: "c",
		CorrelationKey: &domain.CorrelationKey{Source: ns, ExternalID: gh.IssueKey(9, "")}}}
	if d := match(t, scope, claim, nil); !d.Match || d.Kind != gh.WorkKind {
		t.Fatalf("the acknowledged issue could not be claimed by hand: %+v", d)
	}
	widened := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`","acknowledge_issues":true,"admit":{"authors":["*"]}}`)
	if d := match(t, widened, event(gh.TypeIssueOpen, gh.IssueKey(9, ""), gh.SchemaIssue, issue), nil); !d.Match || d.Kind != gh.WorkKind {
		t.Fatalf("a widened admit did not claim the acknowledged issue: %+v", d)
	}
}

// A PR that Work without an issue opened is attached to that Work alone,
// from the entry's own source, without being input; its news is queued on
// the binding that Work runs on, under any github route (#590).
func TestRouteGivesAnOwnedPRToTheWorkThatOpenedIt(t *testing.T) {
	scope := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`","webhook_secret":"hook"}`)
	opener := &domain.Work{ID: "work/thread", Kind: "slack.conversation", ScopeID: "eng"}
	ownedEvent := func(source, work string, n int) domain.AcceptedEvent {
		data, _ := json.Marshal(gh.PullOwned{Namespace: ns, Repo: repo, Number: n})
		return domain.AcceptedEvent{Event: domain.Event{ID: "o", Type: gh.TypePullOwned, Source: source, DeliveryID: "d", WorkID: domain.ID(work),
			Data: domain.Payload{Schema: gh.SchemaPullOwned, Data: data}}}
	}
	d := match(t, scope, ownedEvent(ns, "work/thread", 7), opener)
	want := []domain.CorrelationKey{{Source: ns, ExternalID: gh.PullKey(7)}}
	if !d.Match || d.Deliver != extension.DeliverNone || !reflect.DeepEqual(d.AttachKeys, want) || d.Display != nil {
		t.Fatalf("owned: %+v", d)
	}
	for name, tc := range map[string]struct {
		e domain.AcceptedEvent
		w *domain.Work
	}{
		"no work":         {ownedEvent(ns, "work/thread", 7), nil},
		"another work":    {ownedEvent(ns, "work/other", 7), opener},
		"another source":  {ownedEvent("github/github.com/octo/elsewhere", "work/thread", 7), opener},
		"acknowledgement": {ownedEvent(ns, "work/ack", 7), &domain.Work{ID: "work/ack", Kind: gh.WorkKindAck}},
		"no number":       {ownedEvent(ns, "work/thread", 0), opener},
	} {
		if d := match(t, scope, tc.e, tc.w); d.Match {
			t.Fatalf("%s: attached %+v", name, d)
		}
	}

	// An issue's or a PR's own Work is given one too: it isn't from the issue's
	// branch (#2078).
	for _, kind := range []string{gh.WorkKind, gh.WorkKindHeld, gh.WorkKindPull} {
		if d := match(t, scope, ownedEvent(ns, "work/item", 7), &domain.Work{ID: "work/item", Kind: kind, ScopeID: "eng"}); !d.Match || d.Deliver != extension.DeliverNone || !reflect.DeepEqual(d.AttachKeys, want) {
			t.Fatalf("%s: %+v", kind, d)
		}
	}

	opener.CorrelationKeys = want
	checks := event(gh.TypeChecksFailed, gh.PullKey(7), gh.SchemaChecks, gh.ChecksPayload{Repo: repo, Number: 7})
	for _, claim := range []string{`{}`, `{"claim":"pull_requests"}`, `{"claim":"acknowledgements"}`} {
		d := gh.Route{}
		got, err := d.Match(context.Background(), extension.RouteInput{Event: checks, Scope: scope, Work: opener, Route: domain.Route{Config: domain.Payload{Data: []byte(claim)}}})
		if err != nil || !got.Match || got.Deliver != extension.DeliverCurrent {
			t.Fatalf("checks under %s: %+v %v", claim, got, err)
		}
	}
	if d := match(t, scope, event(gh.TypePullOpen, gh.PullKey(7), gh.SchemaPull, gh.PullPayload{Repo: repo, Number: 7, State: "open"}), opener); d.Match {
		t.Fatalf("a push was input: %+v", d)
	}
	// An issue's Work hears its PRs on the binding it runs on too.
	issueWork := &domain.Work{ID: "work/issue", Kind: gh.WorkKind, CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: gh.IssueKey(3, "")}}}
	if d := match(t, scope, event(gh.TypeChecksFailed, gh.IssueKey(3, ""), gh.SchemaChecks, gh.ChecksPayload{Repo: repo, Number: 7}), issueWork); !d.Match || d.Deliver != extension.DeliverCurrent {
		t.Fatalf("issue's checks: %+v", d)
	}
}
