package github_test

import (
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
)

// A manual claim (the claim action's Event keyed to the entry's issue)
// creates Work whatever the labels; nothing else can claim this way, not
// even the same Event posted by the operator through POST /v1/events.
func TestRouteManualClaim(t *testing.T) {
	scope := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`"}`)
	claim := event(gh.TypeClaimRequested, "issue/7", "github.claim.v1", map[string]int{"number": 7})
	claim.Event.Source = extension.ActionSource
	if d := match(t, scope, claim, nil); !d.Match || d.Kind != gh.WorkKind {
		t.Fatalf("manual claim: %+v", d)
	}
	if d := match(t, scope, claim, &domain.Work{ID: "w", Kind: gh.WorkKind}); d.Match {
		t.Fatal("a claim fed existing Work")
	}
	forged := event(gh.TypeClaimRequested, "issue/7", "github.claim.v1", nil)
	for _, source := range []string{"execution/x", "core.manual"} {
		forged.Event.Source = source
		if match(t, scope, forged, nil).Match {
			t.Fatalf("a claim from %s matched", source)
		}
	}
	gen := event(gh.TypeClaimRequested, "issue/7/generation/reopen-1", "github.claim.v1", nil)
	gen.Event.Source = extension.ActionSource
	if d := match(t, scope, gen, nil); !d.Match || d.Kind != gh.WorkKind {
		t.Fatalf("a reopened issue claimed by hand: %+v", d)
	}
	// No news carries a later claim's own key.
	nth := event(gh.TypeClaimRequested, "issue/7/claim/2", "github.claim.v1", nil)
	nth.Event.Source = extension.ActionSource
	if match(t, scope, nth, nil).Match {
		t.Fatal("a claim's own key was claimed by hand")
	}
	other := event(gh.TypeClaimRequested, "issue/7", "github.claim.v1", nil)
	other.Event.Source = extension.ActionSource
	other.Event.CorrelationKey.Source = "github/github.com/other/repo"
	if match(t, scope, other, nil).Match {
		t.Fatal("a claim for another entry matched")
	}
	text, ok := gh.RenderEvent(claim.Event, nil)
	if !ok || !strings.Contains(text, "#7") || !strings.Contains(text, gh.OpContext) {
		t.Fatalf("render: %q", text)
	}
}

// A claim of an issue whose Work has finished starts Work that succeeds it, on
// the route's own binding, under a key of its own. It shows the issue and none
// of what the earlier Work made. Nothing else succeeds finished Work.
func TestRouteManualClaimAfterFinishedWork(t *testing.T) {
	scope := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`"}`)
	for _, tc := range []struct{ news, had, next string }{
		{"issue/7", "issue/7", "issue/7/claim/2"},
		{"issue/7", "issue/7/claim/2", "issue/7/claim/3"},
		{"issue/7/generation/reopen-1", "issue/7/generation/reopen-1", "issue/7/generation/reopen-1/claim/2"},
		{"issue/7/generation/reopen-1", "issue/7/generation/reopen-1/claim/9", "issue/7/generation/reopen-1/claim/10"},
	} {
		claim := event(gh.TypeClaimRequested, tc.news, "github.claim.v1", map[string]int{"number": 7})
		claim.Event.Source = extension.ActionSource
		w := domain.Work{ID: "w", Kind: gh.WorkKindHeld, CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: tc.had}},
			Display: &domain.WorkDisplay{Title: "Header wobbles", Ref: "#7", Requester: "alice", Links: []domain.Link{{Label: "Issue #7", URL: "https://github.com/octo/widgets/issues/7"}, {Label: "PR #8", URL: "https://github.com/octo/widgets/pull/8"}}}}
		for _, state := range []domain.WorkState{domain.WorkCancelled, domain.WorkFailed, domain.WorkCompleted} {
			w.State = state
			d := match(t, scope, claim, &w)
			if !d.Match || !d.Successor || d.Kind != gh.WorkKind || d.Deliver != extension.DeliverRoute || len(d.AttachKeys) != 1 || d.AttachKeys[0] != (domain.CorrelationKey{Source: ns, ExternalID: tc.next}) {
				t.Fatalf("claim of %s after %s Work on %s: %+v", tc.news, state, tc.had, d)
			}
			if d.Display == nil || d.Display.Title != "Header wobbles" || len(d.Display.Links) != 1 || d.Display.Links[0].Label != "Issue #7" || len(w.Display.Links) != 2 {
				t.Fatalf("display: %+v, the earlier Work's %+v", d.Display, w.Display)
			}
			if d := match(t, scope, event(gh.TypeIssueOpen, tc.news, gh.SchemaIssue, gh.IssuePayload{Repo: repo, Number: 7, State: "open", Author: "alice", AuthorAssociation: "MEMBER"}), &w); d.Successor {
				t.Fatalf("an issue's own news succeeded finished Work: %+v", d)
			}
		}
		for _, state := range []domain.WorkState{domain.WorkReady, domain.WorkRunning, domain.WorkWaiting} {
			w.State = state
			if d := match(t, scope, claim, &w); d.Match {
				t.Fatalf("a claim fed %s Work: %+v", state, d)
			}
		}
	}
}

func TestAnnotate(t *testing.T) {
	s, err := gh.ParseExtension([]byte(`{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`","projection":{"dry_run":true}}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	w := domain.Work{ID: "w1", Kind: gh.WorkKindHeld, State: domain.WorkWaiting, CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: "issue/12"}}}
	lines, ok := gh.Annotate(s, "https://github.com", w)
	got := map[string]string{}
	for _, l := range lines {
		got[l.Name] = l.Value
	}
	if !ok || got["issue"] != repo+"#12" || got["url"] != "https://github.com/"+repo+"/issues/12" || got["held"] == "" || got["projection"] == "" {
		t.Fatalf("annotations: %v %v", got, ok)
	}
	if _, ok := gh.Annotate(s, "https://github.com", domain.Work{ID: "x", CorrelationKeys: []domain.CorrelationKey{{Source: "other", ExternalID: "issue/1"}}}); ok {
		t.Fatal("annotated Work of another entry")
	}
}
