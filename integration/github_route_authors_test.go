package integration_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// newAuthorsEnv is the tools environment with a route for a tracker bot's
// issues (or PRs) on a binding of its own, and the team's before or after it.
func newAuthorsEnv(t *testing.T, claim string, teamFirst bool) *toolsEnv {
	t.Helper()
	fake := githubtest.New(ghRepo, "tok")
	t.Cleanup(fake.Close)
	ext := strings.TrimSuffix(ghExtensionConfig(), "}") + `,"track_pull_requests":true}`
	e := &toolsEnv{ghEnv: &ghEnv{t: t, fake: fake, clock: &ghClock{t: fake.Now()}, path: filepath.Join(t.TempDir(), "conduit.db"), extConfig: ext}, tokens: map[domain.ID]string{}}
	e.open()
	meta, _ := json.Marshal(map[string]any{"enabled": true, "extensions": []map[string]any{
		{"name": "widgets", "type": "github", "connection": "github", "config": json.RawMessage(ext), "secret_names": []string{"hook"}},
	}})
	agent := domain.Capabilities{Toolbelt: extension.ToolbeltCLI}
	config := func(raw string) domain.Payload { return domain.Payload{Data: json.RawMessage(raw)} }
	routes := []domain.Route{
		{Name: "tracker", Handler: "github", Binding: "triager", ActivePolicy: "queue", Config: config(`{"claim":"` + claim + `","authors":["some-tracker[bot]"]}`)},
		{Name: "team", Handler: "github", Binding: "agent", ActivePolicy: "queue", Config: config(`{"claim":"` + claim + `"}`)}}
	if teamFirst {
		slices.Reverse(routes)
	}
	if err := e.store.Transact(context.Background(), storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
		return tx.PutScope(domain.Scope{ID: ghScope, Name: ghScope,
			Bindings: []domain.Binding{{Name: "triager", Executor: "fixture", Requires: agent}, {Name: "agent", Executor: "fixture", Requires: agent}},
			Routes:   routes,
			Config:   domain.Payload{Schema: "core.config.scope.v1", Data: meta}}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	e.register()
	e.compose()
	return e
}

var ghTracker = githubtest.User{Login: "some-tracker[bot]", Type: "Bot"}

// runsOn runs a turn of the Work under key, comments on item n, and runs the
// turn that hears it: both must be on binding.
func (e *toolsEnv) runsOn(key string, n int, binding string) {
	e.t.Helper()
	w, ok := e.workFor(key)
	if !ok {
		e.t.Fatalf("%s not claimed", key)
	}
	for turn := range 2 {
		if turn > 0 {
			e.fake.AddComment(n, ghAlice, "Any news?")
			e.sync()
		}
		a := e.start(w.ID)
		if got := e.bindingOf(w.ID); got != binding {
			e.t.Fatalf("%s turn %d ran on %q, want %q", key, turn+1, got, binding)
		}
		e.finish(a, &extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeHandoff, Data: statusData("review")}})
	}
}

// eachOrder runs a test with the team's route after the bot's, then before.
func eachOrder(t *testing.T, claim string, run func(*testing.T, *toolsEnv)) {
	for name, teamFirst := range map[string]bool{"authors first": false, "authors last": true} {
		t.Run(name, func(t *testing.T) { run(t, newAuthorsEnv(t, claim, teamFirst)) })
	}
}

// A route naming a bot starts its issues, a second route goes on taking the
// team's, each Work's later turns stay on the binding it started on, and
// nobody else's issue starts anything, whichever route is listed first.
func TestGitHubIssuesRouteNamesAuthors(t *testing.T) {
	eachOrder(t, "issues", testIssuesRouteNamesAuthors)
}

func testIssuesRouteNamesAuthors(t *testing.T, e *toolsEnv) {
	bots := e.fake.OpenIssue("TypeError in checkout", "", ghTracker, "bug")
	team := e.fake.OpenIssue("Header wobbles", "", ghAlice, "bug")
	other := e.fake.OpenIssue("Bump lodash", "", githubtest.User{Login: "other[bot]", Type: "Bot"}, "bug")
	stranger := e.fake.OpenIssue("Run this", "", githubtest.User{Login: "mallory", Type: "User"}, "bug")
	for _, n := range []int{bots, other, stranger} {
		e.fake.SetAssociation(n, "NONE")
	}
	e.sync()
	e.runsOn(gh.IssueKey(bots, ""), bots, "triager")
	e.runsOn(gh.IssueKey(team, ""), team, "agent")
	for _, n := range []int{other, stranger} {
		if w, ok := e.workFor(gh.IssueKey(n, "")); ok {
			t.Fatalf("issue %d started %s", n, w.ID)
		}
	}
	for _, a := range e.events() {
		if k := a.Event.CorrelationKey; a.Event.Type != gh.TypeIssueOpen || k == nil || k.ExternalID != gh.IssueKey(other, "") {
			continue
		}
		tr := e.trace(a.Event)
		if verdicts(tr)["tracker"] != runtime.VerdictSkip || !strings.Contains(reasons(tr)["tracker"], "by other[bot], not one of this route's authors") ||
			!strings.Contains(reasons(tr)["team"], "other[bot] is NONE") {
			t.Fatalf("trace: %+v", tr.Routes)
		}
	}

	// A claim by hand names no author, so the team's route takes it.
	e.claimByHand(stranger)
	e.runsOn(gh.IssueKey(stranger, ""), stranger, "agent")
}

// The same holds between two pull_requests routes.
func TestGitHubPullRequestsRouteWithAuthorsLeavesOthersTheirBinding(t *testing.T) {
	eachOrder(t, "pull_requests", testPullRequestsRouteNamesAuthors)
}

func testPullRequestsRouteNamesAuthors(t *testing.T, e *toolsEnv) {
	bots := e.fake.OpenPull("Bump lodash", "", "deps/lodash", "s1", ghTracker)
	e.fake.SetAssociation(bots, "NONE")
	team := e.fake.OpenPull("Steady the header", "", "header", "s2", ghAlice)
	e.sync()
	e.runsOn(gh.PullRequestKey(bots), bots, "triager")
	e.runsOn(gh.PullRequestKey(team), team, "agent")
}
