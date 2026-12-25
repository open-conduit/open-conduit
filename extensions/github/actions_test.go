package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/storage"
)

// claimStore answers Scope, WorkByCorrelation and LiveWorks from a fixed scope
// and set of owned keys.
type claimStore struct {
	scope domain.Scope
	owned map[domain.CorrelationKey]domain.Work
}
type claimTx struct {
	storage.Tx
	claimStore
}

func (s claimStore) Transact(_ context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	return fn(claimTx{claimStore: s})
}
func (t claimTx) WorkByCorrelation(k domain.CorrelationKey) (domain.Work, error) {
	if w, ok := t.owned[k]; ok {
		return w, nil
	}
	return domain.Work{}, storage.ErrNotFound
}
func (t claimTx) LiveWorks() ([]domain.Work, error) {
	var live []domain.Work
	for k, w := range t.owned {
		if !w.State.Terminal() {
			w.CorrelationKeys = []domain.CorrelationKey{k}
			live = append(live, w)
		}
	}
	return live, nil
}
func (t claimTx) Scope(id domain.ID) (domain.Scope, error) {
	if id != t.scope.ID {
		return domain.Scope{}, storage.ErrNotFound
	}
	return t.scope, nil
}

// pullsRoute is a route that claims PRs, with more of its config.
func pullsRoute(name, more string) domain.Route {
	return domain.Route{Name: name, Handler: gh.Type, Config: domain.Payload{Data: []byte(`{"claim":"pull_requests"` + more + `}`)}}
}

var issuesRoute = domain.Route{Name: "issues", Handler: gh.Type}

// claimer is the claim action of an entry whose config ends in extra, on a
// scope with routes, over a fake GitHub.
func claimer(t *testing.T, extra string, routes ...domain.Route) (gh.Actions, *fixture, claimStore) {
	t.Helper()
	store := claimStore{scope: scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`"`+extra+`}`), owned: map[domain.CorrelationKey]domain.Work{}}
	store.scope.Routes = routes
	f := newFixtureWith(t, extra, gh.IngressOptions{Store: store})
	return gh.Actions{Store: store, Ingress: f.in}, f, store
}

func claim(a gh.Actions, n int) (extension.ActionPlan, error) {
	return a.Invoke(context.Background(), extension.ActionCall{Target: extension.ActionTarget{Scope: domain.Scope{ID: "eng"}}, Action: gh.ActionClaim, Input: strconv.Itoa(n), Caller: extension.LocalOperator})
}

// refusedAs requires a refusal with code whose message has every one of says.
func refusedAs(t *testing.T, err error, code string, says ...string) {
	t.Helper()
	var oe *extension.OperationError
	if !errors.As(err, &oe) || oe.Code != code {
		t.Fatalf("refusal: %v, want %s", err, code)
	}
	for _, s := range says {
		if !strings.Contains(oe.Message, s) {
			t.Fatalf("refusal %q lacks %q", oe.Message, s)
		}
	}
}

// The claim action meets the shared action contract, for an issue and for a
// PR: offered on its entry's scope (not on Work), only to the local operator,
// for a number.
func TestClaimActionContract(t *testing.T) {
	for name, open := range map[string]func(*githubtest.Server) int{
		"issue": func(s *githubtest.Server) int { return s.OpenIssue("Header wobbles", "", alice) },
		"PR":    func(s *githubtest.Server) int { return s.OpenPull("Steady the header", "", "header", "s1", alice) },
	} {
		t.Run(name, func(t *testing.T) {
			a, f, _ := claimer(t, `,"track_pull_requests":true`, issuesRoute, pullsRoute("reviews", ""))
			n := open(f.fake)
			bad := "seven"
			conformance.RunActions(t, func() conformance.ActionFixture {
				return conformance.ActionFixture{Provider: a, Available: extension.ActionTarget{Scope: domain.Scope{ID: "eng"}}, Unavailable: extension.ActionTarget{Scope: domain.Scope{ID: "eng"}, Work: &domain.Work{ID: "w"}},
					Action: gh.ActionClaim, Input: "#" + strconv.Itoa(n), BadInput: &bad, Caller: extension.LocalOperator, Stranger: extension.Caller{Kind: "github_user", ID: "octocat"}, EventType: gh.TypeClaimRequested}
			})
			if acts, _ := a.Actions(context.Background(), extension.ActionTarget{Scope: domain.Scope{ID: "other"}}); len(acts) != 0 {
				t.Fatalf("claim offered on another scope: %+v", acts)
			}
		})
	}
}

// What the action says it takes follows what the entry reads.
func TestClaimActionSaysWhatItTakes(t *testing.T) {
	for extra, want := range map[string][2]string{
		``:                            {"Claim an issue in octo/widgets by hand", "issue number"},
		`,"track_pull_requests":true`: {"Claim an issue or PR in octo/widgets by hand", "issue or PR number"},
		`,"track_pull_requests":true,"track_issues":false`: {"Claim a PR in octo/widgets by hand", "PR number"},
	} {
		a, _, _ := claimer(t, extra)
		acts, err := a.Actions(context.Background(), extension.ActionTarget{Scope: domain.Scope{ID: "eng"}})
		if err != nil || len(acts) != 1 || acts[0].Label != want[0] || acts[0].Prompt != want[1] {
			t.Errorf("%s: %+v %v", extra, acts, err)
		}
	}
}

// An issue is claimed on its own key whatever its labels and author, with or
// without a route for PRs.
func TestClaimActionTakesAnIssue(t *testing.T) {
	a, f, store := claimer(t, "", issuesRoute)
	n := f.fake.OpenIssue("Someday", "", githubtest.User{Login: "mallory", Type: "User"}, "backlog")
	f.fake.SetAssociation(n, "NONE")
	plan, err := claim(a, n)
	if err != nil || plan.Event.CorrelationKey == nil || *plan.Event.CorrelationKey != (domain.CorrelationKey{Source: ns, ExternalID: gh.IssueKey(n, "")}) || plan.Message != "claimed "+repo+"#"+strconv.Itoa(n) {
		t.Fatalf("claim plan: %+v %v", plan, err)
	}
	store.owned[*plan.Event.CorrelationKey] = domain.Work{ID: "w7", State: domain.WorkRunning}
	_, err = claim(a, n)
	refusedAs(t, err, "already_claimed", "w7", "running", "open-conduit work get w7", "open-conduit work cancel w7")
}

// Only Work that is still alive keeps an issue from being claimed. Finished
// Work owns its keys for good, so the claim is of the key the issue's news
// carries, whatever became of the Work on it.
func TestClaimActionTakesAnIssueWhoseWorkFinished(t *testing.T) {
	a, f, store := claimer(t, "", issuesRoute)
	n := f.fake.OpenIssue("Header wobbles", "", alice)
	first := domain.CorrelationKey{Source: ns, ExternalID: gh.IssueKey(n, "")}
	second := domain.CorrelationKey{Source: ns, ExternalID: first.ExternalID + "/claim/2"}
	claims := func(key domain.CorrelationKey) {
		t.Helper()
		if plan, err := claim(a, n); err != nil || *plan.Event.CorrelationKey != key {
			t.Fatalf("claim: %+v %v, want key %s", plan.Event.CorrelationKey, err, key.ExternalID)
		}
	}
	for _, state := range []domain.WorkState{domain.WorkCancelled, domain.WorkFailed, domain.WorkCompleted} {
		store.owned[first] = domain.Work{ID: "w1", ScopeID: "eng", State: state}
		claims(first)
	}
	for _, state := range []domain.WorkState{domain.WorkReady, domain.WorkRunning, domain.WorkWaiting} {
		store.owned[second] = domain.Work{ID: "w2", ScopeID: "eng", State: state}
		_, err := claim(a, n)
		refusedAs(t, err, "already_claimed", "w2", string(state))
	}
	store.owned[second] = domain.Work{ID: "w2", ScopeID: "eng", State: domain.WorkCancelled}
	claims(first)

	// A reopened issue's news carries its generation's key. Work from before
	// it was reopened has the issue all the same while it is alive.
	f.fake.CloseIssue(n, "completed")
	reopened := domain.CorrelationKey{Source: ns, ExternalID: gh.IssueKey(n, "reopen-"+strconv.FormatInt(f.fake.ReopenIssue(n), 10))}
	claims(reopened)
	store.owned[second] = domain.Work{ID: "w2", ScopeID: "eng", State: domain.WorkWaiting}
	_, err := claim(a, n)
	refusedAs(t, err, "already_claimed", "w2")
	delete(store.owned, second)
	store.owned[reopened] = domain.Work{ID: "w3", ScopeID: "eng", State: domain.WorkFailed}
	claims(reopened)

	// Finished Work in another scope keeps the issue's news there, so Work
	// here would never hear it.
	store.owned[reopened] = domain.Work{ID: "w3", ScopeID: "old", State: domain.WorkFailed}
	_, err = claim(a, n)
	refusedAs(t, err, "other_scope", "scope old", "w3", "reopen it")
}

// A PR is claimed on its own key, carrying the PR as a scan observes it, by
// the first route that admits it.
func TestClaimActionTakesAPull(t *testing.T) {
	a, f, _ := claimer(t, `,"track_pull_requests":true`, issuesRoute, pullsRoute("deps", `,"authors":["dependabot[bot]"]`), pullsRoute("reviews", ""))
	n := f.fake.OpenPull("Steady the header", "It wobbled.", "header", "s1", alice)
	plan, err := claim(a, n)
	if err != nil || plan.Event.CorrelationKey == nil || *plan.Event.CorrelationKey != (domain.CorrelationKey{Source: ns, ExternalID: gh.PullRequestKey(n)}) || plan.Message != "claimed PR "+repo+"#"+strconv.Itoa(n) {
		t.Fatalf("claim plan: %+v %v", plan, err)
	}
	observed := f.scan(t)["pull_request/"+strconv.Itoa(n)]
	if plan.Event.Data.Schema != gh.SchemaPull || string(plan.Event.Data.Data) != string(observed.Event.Data.Data) {
		t.Fatalf("claimed %s, a scan observes %s", plan.Event.Data.Data, observed.Event.Data.Data)
	}
}

// Every PR no route admits is refused, saying why, and claimed once whatever
// kept it back is gone.
func TestClaimActionRefusesAPull(t *testing.T) {
	mallory := githubtest.User{Login: "mallory", Type: "User"}
	const tracks = `,"track_pull_requests":true`
	for name, tc := range map[string]struct {
		extra  string
		routes []domain.Route
		author githubtest.User
		set    func(*githubtest.Server, int)
		code   string
		says   []string
		// admit and with are the entry and routes that take the same PR
		// (nil with: none do).
		admit string
		with  []domain.Route
	}{
		"a fork":        {extra: tracks, routes: []domain.Route{pullsRoute("reviews", "")}, set: func(s *githubtest.Server, n int) { s.SetHeadRepo(n, "alice/widgets") }, code: "not_claimable", says: []string{"fork", "admit.forks is off"}, admit: tracks + `,"admit":{"forks":true}`, with: []domain.Route{pullsRoute("reviews", "")}},
		"a draft":       {extra: tracks, routes: []domain.Route{pullsRoute("reviews", "")}, set: func(s *githubtest.Server, n int) { s.SetDraft(n, true) }, code: "not_claimable", says: []string{"draft", "marked ready"}, admit: tracks, with: []domain.Route{pullsRoute("reviews", `,"drafts":true`)}},
		"closed":        {extra: tracks, routes: []domain.Route{pullsRoute("reviews", "")}, set: func(s *githubtest.Server, n int) { s.CloseIssue(n, "") }, code: "not_claimable", says: []string{"the PR is closed"}},
		"merged":        {extra: tracks, routes: []domain.Route{pullsRoute("reviews", "")}, set: func(s *githubtest.Server, n int) { s.MergePull(n) }, code: "not_claimable", says: []string{"the PR is merged"}},
		"a stranger's":  {extra: tracks, routes: []domain.Route{pullsRoute("reviews", "")}, author: mallory, set: func(s *githubtest.Server, n int) { s.SetAssociation(n, "NONE") }, code: "not_claimable", says: []string{"mallory is NONE", "admit.authors"}, admit: tracks, with: []domain.Route{pullsRoute("reviews", `,"authors":["mallory"]`)}},
		"no route":      {extra: tracks, routes: []domain.Route{issuesRoute}, code: "no_route", says: []string{"is a PR", `"claim": "pull_requests"`}, admit: tracks, with: []domain.Route{issuesRoute, pullsRoute("reviews", "")}},
		"untracked":     {routes: []domain.Route{pullsRoute("reviews", "")}, code: "not_claimable", says: []string{"track_pull_requests"}, admit: tracks, with: []domain.Route{pullsRoute("reviews", "")}},
		"by two routes": {extra: tracks, routes: []domain.Route{pullsRoute("deps", `,"authors":["dependabot[bot]"]`), pullsRoute("reviews", "")}, set: func(s *githubtest.Server, n int) { s.SetHeadRepo(n, "alice/widgets") }, code: "not_claimable", says: []string{"route deps: the PR is by alice", "route reviews: the PR comes from a fork"}},
	} {
		t.Run(name, func(t *testing.T) {
			open := func(extra string, routes []domain.Route) (gh.Actions, int) {
				a, f, _ := claimer(t, extra, routes...)
				author := tc.author
				if author.Login == "" {
					author = alice
				}
				n := f.fake.OpenPull("Steady the header", "", "header", "s1", author)
				if tc.set != nil {
					tc.set(f.fake, n)
				}
				return a, n
			}
			a, n := open(tc.extra, tc.routes)
			_, err := claim(a, n)
			refusedAs(t, err, tc.code, append(tc.says, repo+"#"+strconv.Itoa(n))...)
			if tc.with == nil {
				return
			}
			a, n = open(tc.admit, tc.with)
			if plan, err := claim(a, n); err != nil || plan.Event.CorrelationKey.ExternalID != gh.PullRequestKey(n) {
				t.Fatalf("still refused: %+v %v", plan, err)
			}
		})
	}
}

// A PR with Work of its own is not claimed again until that Work has finished.
// Work on the issue the PR belongs to doesn't count.
func TestClaimActionRefusesAnOwnedPull(t *testing.T) {
	a, f, store := claimer(t, `,"track_pull_requests":true`, pullsRoute("reviews", ""))
	n := f.fake.OpenPull("Steady the header", "", "header", "s1", alice)
	store.owned[domain.CorrelationKey{Source: ns, ExternalID: gh.PullKey(n)}] = domain.Work{ID: "builder", State: domain.WorkRunning}
	if _, err := claim(a, n); err != nil {
		t.Fatalf("the builder's Work kept the PR from a reviewer: %v", err)
	}
	store.owned[domain.CorrelationKey{Source: ns, ExternalID: gh.PullRequestKey(n)}] = domain.Work{ID: "reviewer", ScopeID: "eng", State: domain.WorkWaiting}
	_, err := claim(a, n)
	refusedAs(t, err, "already_claimed", "reviewer", "waiting")
	store.owned[domain.CorrelationKey{Source: ns, ExternalID: gh.PullRequestKey(n)}] = domain.Work{ID: "reviewer", ScopeID: "eng", State: domain.WorkCompleted}
	if _, err := claim(a, n); err != nil {
		t.Fatalf("a finished reviewer kept the PR from another: %v", err)
	}
}

// A number that is nothing, an issue where only PRs are read, and an answer
// GitHub can't give now are each refused as what they are.
func TestClaimActionRefusesWhatItCannotRead(t *testing.T) {
	a, f, _ := claimer(t, `,"track_pull_requests":true,"track_issues":false`, pullsRoute("reviews", ""))
	_, err := claim(a, 99)
	refusedAs(t, err, "not_found", repo, "#99")
	issue := f.fake.OpenIssue("Header wobbles", "", alice)
	_, err = claim(a, issue)
	refusedAs(t, err, "not_claimable", "is an issue", "track_issues")

	// Whether bob may be admitted hangs on a read that fails for now, so he
	// isn't taken for a stranger.
	n := f.fake.OpenPull("Steady the header", "", "header", "s1", githubtest.User{Login: "bob", Type: "User"})
	f.fake.SetAssociation(n, "CONTRIBUTOR")
	f.fake.SetCollaborator("bob", "write")
	f.fake.FailNext("/repos/"+repo+"/collaborators/bob/permission", 1)
	_, err = claim(a, n)
	refusedAs(t, err, "github_unavailable", "try again")
	if _, err = claim(a, n); err != nil {
		t.Fatalf("bob, who can push, is still refused: %v", err)
	}
	f.fake.RateLimitPrimary(f.now.Add(time.Hour))
	_, err = claim(a, n)
	refusedAs(t, err, "github_rate_limited", "try again after")
}

// A route takes a claimed PR only from the claim action, on the rules it has
// for one it observes, and its agent reads the PR as it would have then.
func TestRouteManualClaimOfAPull(t *testing.T) {
	scope := scopeWith(t, `{"namespace":"`+ns+`","scope":"eng","repo":"`+repo+`","track_pull_requests":true}`)
	const pulls = `{"claim":"pull_requests"}`
	pull := gh.PullPayload{Repo: repo, Number: 7, Title: "Steady the header", State: "open", HeadSHA: "a1b2c3d4", Author: "alice", AuthorAssociation: "MEMBER"}
	claimed := func(p gh.PullPayload) domain.AcceptedEvent {
		e := event(gh.TypeClaimRequested, gh.PullRequestKey(7), gh.SchemaPull, p)
		e.Event.Source = extension.ActionSource
		return e
	}
	d := matchRoute(t, scope, pulls, claimed(pull), nil)
	if !d.Match || d.Kind != gh.WorkKindPull || d.Display == nil || d.Display.Ref != "#7" || d.Display.Title != pull.Title {
		t.Fatalf("claimed PR: %+v", d)
	}
	if d := match(t, scope, claimed(pull), nil); d.Match || !strings.Contains(d.Reason, "pull_requests route") {
		t.Fatalf("an issues route took a claimed PR: %+v", d)
	}
	if d := matchRoute(t, scope, pulls, claimed(pull), &domain.Work{ID: "w", Kind: gh.WorkKindPull}); d.Match {
		t.Fatalf("a claim fed existing Work: %+v", d)
	}
	prKey := domain.CorrelationKey{Source: ns, ExternalID: gh.PullRequestKey(7)}
	done := &domain.Work{ID: "w", Kind: gh.WorkKindPull, State: domain.WorkCompleted, CorrelationKeys: []domain.CorrelationKey{prKey}}
	again := matchRoute(t, scope, pulls, claimed(pull), done)
	if !again.Match || !again.Successor || again.Kind != gh.WorkKindPull || again.Deliver != extension.DeliverRoute || len(again.AttachKeys) != 1 || again.AttachKeys[0].ExternalID != prKey.ExternalID+"/claim/2" ||
		again.Display == nil || again.Display.Title != pull.Title || string(again.Context.Data) != string(d.Context.Data) {
		t.Fatalf("a PR claimed again after its Work finished: %+v", again)
	}
	if d := matchRoute(t, scope, pulls, event(gh.TypePullOpen, prKey.ExternalID, gh.SchemaPull, pull), done); d.Successor {
		t.Fatalf("a push succeeded finished Work: %+v", d)
	}
	fork, draft := pull, pull
	fork.Fork, draft.Draft = true, true
	for name, p := range map[string]gh.PullPayload{"fork": fork, "draft": draft} {
		for _, w := range []*domain.Work{nil, done} {
			if d := matchRoute(t, scope, pulls, claimed(p), w); d.Match {
				t.Fatalf("a claimed %s was taken: %+v", name, d)
			}
		}
	}
	for _, source := range []string{"execution/x", "core.manual", ns} {
		forged := claimed(pull)
		forged.Event.Source = source
		if matchRoute(t, scope, pulls, forged, nil).Match {
			t.Fatalf("a claim from %s matched", source)
		}
	}

	// The state it was claimed in is no news when an observation brings it
	// later, and any other is. Work the route started has no such state.
	for _, route := range []string{pulls, `{"claim":"pull_requests","authors":["alice"]}`} {
		d := matchRoute(t, scope, route, claimed(pull), nil)
		w := &domain.Work{ID: "w", Kind: gh.WorkKindPull, Context: d.Context}
		pushed := pull
		pushed.HeadSHA = "e5f6"
		same, news := event(gh.TypePullOpen, gh.PullRequestKey(7), gh.SchemaPull, pull), event(gh.TypePullOpen, gh.PullRequestKey(7), gh.SchemaPull, pushed)
		if d := matchRoute(t, scope, route, same, w); !d.Match || d.Deliver != extension.DeliverNone {
			t.Fatalf("the claimed state was news: %+v", d)
		}
		if d := matchRoute(t, scope, route, news, w); !d.Match || d.Deliver == extension.DeliverNone {
			t.Fatalf("a push was not news: %+v", d)
		}
		if d := matchRoute(t, scope, route, same, &domain.Work{ID: "w", Kind: gh.WorkKindPull}); !d.Match || d.Deliver == extension.DeliverNone {
			t.Fatalf("news of a PR nobody claimed: %+v", d)
		}
	}

	text, ok := gh.RenderEvent(claimed(pull).Event, nil)
	opened, _ := gh.RenderEvent(event(gh.TypePullOpen, gh.PullRequestKey(7), gh.SchemaPull, pull).Event, nil)
	if !ok || !strings.Contains(text, "gave you PR #7") || !strings.HasSuffix(text, opened) {
		t.Fatalf("render: %q", text)
	}
	data, _ := json.Marshal(pull)
	if d, ok := gh.DescribeEvent(domain.Work{ID: "w", Kind: gh.WorkKindPull}, domain.Event{Type: gh.TypeClaimRequested, Data: domain.Payload{Schema: gh.SchemaPull, Data: data}}, nil); !ok || d.Summary != "claimed PR #7 by hand" {
		t.Fatalf("description: %+v", d)
	}
}
