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
	githubext "github.com/open-conduit/open-conduit/extensions/github/pkg"
	"github.com/open-conduit/open-conduit/extensions/jira"
	"github.com/open-conduit/open-conduit/extensions/linear"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// trGitHub is GitHub as the code host of a tracker's scope: the fake, and the
// scope's entry for its repository composed as bootstrap does.
type trGitHub struct {
	fake     *githubtest.Server
	entry    json.RawMessage
	source   string
	settings gh.Settings
	ingress  *gh.Ingress
	tools    *gh.Tools
}

func (g *trGitHub) open(e *trEnv) {
	t := e.t
	var err error
	if g.settings, err = gh.ParseExtension(g.entry, nil); err != nil {
		t.Fatal(err)
	}
	g.source = "github/" + e.f.scope + "/code"
	conn, err := gh.ParseConnection([]byte(`{"api_url":"` + g.fake.URL + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	client, err := gh.NewClient(conn, func(context.Context, string) (string, error) { return "tok", nil }, gh.ClientOptions{Now: e.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	g.ingress = gh.NewIngress(g.settings, client, e.clock.Now, gh.IngressOptions{Store: e.store})
	projector, err := gh.NewProjector(gh.ProjectorOptions{Store: e.store, Client: client, Settings: g.settings, Now: e.clock.Now, Scope: domain.ID(e.f.scope)})
	if err != nil {
		t.Fatal(err)
	}
	// As the host accepts an extension's own Event (inproc.Host).
	own := func(ctx context.Context, scope, cause domain.ID, ev domain.Event) error {
		ev.ID = domain.ID(protocol.EmittedEventID(ev.Source, ev.DeliveryID))
		return e.store.Transact(ctx, storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
			_, _, err := runtime.AcceptDerivedInTx(tx, e.clock.Now(), runtime.CausalLimits{}, scope, cause, ev)
			return err
		})
	}
	// The tools read the store over the protocol, as in the extension's own
	// process, which sees its scopes' Work and Events alone.
	svc, err := extproc.NewService(githubext.Manifest(), extproc.Deps{Store: e.store, Now: e.clock.Now, Scopes: func() []domain.ID { return []domain.ID{domain.ID(e.f.scope)} }})
	if err != nil {
		t.Fatal(err)
	}
	store := storage.Retry(sdk.NewStore(pipeHandler(t, svc.Handle)), storage.DefaultRetry)
	if g.tools, err = gh.NewTools(gh.ToolsOptions{Store: store, Now: e.clock.Now, Own: own, Pending: hostPending(e.store, e.clock.Now), Sources: func() []gh.Source {
		return []gh.Source{{Settings: g.settings, Connection: gh.Type, Client: client, Projector: projector}}
	}}); err != nil {
		t.Fatal(err)
	}
}

// pull calls a GitHub operation as the agent of w's attempt x, whose binding
// names the tracker's connection.
func (e *trEnv) pull(w domain.Work, x domain.ID, op string, input map[string]any) (map[string]any, error) {
	e.t.Helper()
	if !slices.ContainsFunc(gh.Toolsets(), func(ts extension.Toolset) bool {
		return ts.Name == gh.ToolsetPulls && slices.Contains(ts.Names(), op)
	}) {
		e.t.Fatalf("setup doesn't grant the agent %s", op)
	}
	return e.code(w, x, op, input)
}

// code is pull for an operation that setup doesn't grant, but an operator may.
func (e *trEnv) code(w domain.Work, x domain.ID, op string, input map[string]any) (map[string]any, error) {
	e.t.Helper()
	data, _ := json.Marshal(input)
	for _, o := range e.gh.tools.Registration().Operations {
		if o.Name != op {
			continue
		}
		out, err := o.Handler(context.Background(), extension.Authority{ScopeID: w.ScopeID, WorkID: w.ID, ExecutionID: x, Connection: e.f.typ}, domain.Payload{Data: data})
		if err != nil {
			return nil, err
		}
		var m map[string]any
		_ = json.Unmarshal(out.Data, &m)
		e.route()
		return m, nil
	}
	e.t.Fatalf("no operation %s", op)
	return nil, nil
}

func (e *trEnv) mustPull(w domain.Work, x domain.ID, op string, input map[string]any) map[string]any {
	e.t.Helper()
	out, err := e.pull(w, x, op, input)
	if err != nil {
		e.t.Fatalf("%s: %v", op, err)
	}
	return out
}

// syncCode reads what happened on GitHub since, and routes it.
func (e *trEnv) syncCode() {
	e.t.Helper()
	e.clock.Add(time.Minute)
	e.reconcile(e.gh.source)
	e.route()
}

// githubHost is the GitHub entry and route that init linear and init jira write
// for --github, in the fake's scope.
func githubHost(t *testing.T, f *trackerFake) (json.RawMessage, domain.Route) {
	t.Helper()
	setups := map[string]extension.Setup{linear.Type: linear.Setup{}, jira.Type: jira.Setup{}}
	args := map[string][]string{linear.Type: {"--teams", "ENG"}, jira.Type: {"--site", "https://acme.atlassian.net", "--projects", "PROJ", "--email", "me@example.com"}}[f.typ]
	r, err := setups[f.typ].Setup(context.Background(), &setupHost{cwd: t.TempDir()}, append(args, "--scope", f.scope, "--token", "env:TRACKER", "--no-workspace", "--github", ghRepo))
	if err != nil {
		t.Fatal(err)
	}
	var scope struct {
		Extensions []struct {
			Type   string
			Config json.RawMessage
		}
		Routes []struct{ Name, Handler, Binding string }
	}
	if err := json.Unmarshal(r.Scope, &scope); err != nil {
		t.Fatal(err)
	}
	for i, x := range scope.Extensions {
		if x.Type == gh.Type {
			route := scope.Routes[i]
			return x.Config, domain.Route{Name: route.Name, Handler: route.Handler, Binding: route.Binding, ActivePolicy: "queue"}
		}
	}
	t.Fatalf("setup wrote no github entry: %s", r.Scope)
	return nil, domain.Route{}
}

func eachTrackerOnGitHub(t *testing.T, run func(t *testing.T, e *trEnv)) {
	for name, fake := range trackerKinds() {
		t.Run(name, func(t *testing.T) { run(t, newTrackerEnvOn(t, fake, false, githubHost)) })
	}
}

// A Linear or Jira issue ends in a pull request on GitHub: its agent opens one
// from the issue's branch, and a failed check, a review, a comment and the
// merge each resume that same Work, whose state the issue goes on showing.
func TestTrackerIssueEndsInAPullRequestOnGitHub(t *testing.T) {
	bob := githubtest.User{Login: "bob", Type: "User"}
	eachTrackerOnGitHub(t, func(t *testing.T, e *trEnv) {
		f := e.f
		f.addIssue(f.key1, "Header wobbles", f.open)
		e.sync()
		w, ok := e.workFor("issue/" + f.key1)
		if !ok {
			t.Fatal("no Work")
		}
		x := e.startAttempt(w.ID)
		about := e.tool(w, x, ".context", nil)
		branch := about["branch"].(string)
		if branch != "agent/issue/"+f.key1 {
			t.Fatalf("branch %s", branch)
		}
		// The host asks for the branch, which it doesn't know.
		_, err := e.pull(w, x, gh.OpPRCreate, map[string]any{"title": "Steady the header", "body": "Pins it."})
		refused(t, err, "head_required")
		out := e.mustPull(w, x, gh.OpPRCreate, map[string]any{"title": "Steady the header", "body": "Pins it.", "head": branch, "draft": true})
		pr := int(out["number"].(float64))
		if out["state"] != "open" || out["repo"] != ghRepo || out["note"] != nil {
			t.Fatalf("create: %v", out)
		}
		// The host names the ticket in the words its tracker links by, once,
		// and an edit that leaves it out doesn't lose it.
		ref := map[string]string{"linear": "Closes " + f.key1, "jira": f.key1}[f.typ]
		names := func(want string) {
			t.Helper()
			body, _, _ := strings.Cut(e.gh.fake.Issue(pr).Body, "\n\n<!--")
			if want += pullByConduit; body != want {
				t.Fatalf("the pull request says %q, want %q", body, want)
			}
		}
		names("Pins it.\n\n" + ref)
		e.mustPull(w, x, gh.OpPREdit, map[string]any{"number": pr, "body": "Pins it, and the logo.", "draft": false})
		names("Pins it, and the logo.\n\n" + ref)
		e.mustPull(w, x, gh.OpPREdit, map[string]any{"number": pr, "body": "Part of " + f.key1 + "."})
		names("Part of " + f.key1 + ".")
		e.finishAttempt(x, domain.WorkReady, &domain.TurnDeclaration{Status: "review"})
		e.converge()
		if labels, status, _ := f.snapshot(f.key1); !slices.Contains(labels, "ready-for-review") || status != f.review {
			t.Fatalf("after the turn: %v in %s", labels, status)
		}

		resumed := func(what, want string) {
			t.Helper()
			e.syncCode()
			if got := e.queued(w.ID); !slices.Equal(got, []string{want}) {
				t.Fatalf("%s: %v queued, want %s", what, got, want)
			}
			e.handBack(w, domain.WorkReady)
		}
		e.gh.fake.SetCheck(e.gh.fake.Pull(pr).HeadSHA, "ci", "completed", "failure")
		resumed("a failed check", gh.TypeChecksFailed)
		if out := e.mustPull(w, x, gh.OpChecks, map[string]any{"number": pr}); !strings.Contains(string(mustJSON(out)), "failure") {
			t.Fatalf("checks: %v", out)
		}
		e.gh.fake.AddReview(pr, bob, "CHANGES_REQUESTED", "Name the offset.")
		resumed("a review", gh.TypeCommentHuman)
		e.gh.fake.AddReviewComment(pr, bob, "This one.", "header.go", 12)
		resumed("an inline comment", gh.TypeCommentHuman)
		e.gh.fake.AddComment(pr, bob, "And the footer?")
		resumed("a comment", gh.TypeCommentHuman)

		e.gh.fake.MergePull(pr)
		e.syncCode()
		if got := e.queued(w.ID); !slices.Equal(got, []string{gh.TypePullMerged}) {
			t.Fatalf("the merge: %v queued", got)
		}
		e.finishAttempt(e.startAttempt(w.ID), domain.WorkReady, &domain.TurnDeclaration{Status: "done"})
		e.converge()
		if labels, status, _ := f.snapshot(f.key1); !slices.Contains(labels, "might-be-done") || status != f.done {
			t.Fatalf("after the merge: %v in %s", labels, status)
		}
		if n := e.works(); n != 1 {
			t.Fatalf("%d Works, want the issue's alone", n)
		}
	})
}

// The scope takes nothing else from the repository: a pull request someone
// else opened is no news to the issue's Work, and an issue opened there starts
// no Work, whether a scan or a webhook brings it.
func TestTrackerScopeTakesOnlyItsOwnPullRequestsFromGitHub(t *testing.T) {
	bob := githubtest.User{Login: "bob", Type: "User"}
	eachTrackerOnGitHub(t, func(t *testing.T, e *trEnv) {
		f, fake := e.f, e.gh.fake
		f.addIssue(f.key1, "Header wobbles", f.open)
		e.sync()
		w, _ := e.workFor("issue/" + f.key1)
		x := e.startAttempt(w.ID)
		e.mustPull(w, x, gh.OpPRCreate, map[string]any{"title": "Steady the header", "body": "Pins it.", "head": "agent/issue/" + f.key1})
		e.finishAttempt(x, domain.WorkReady, nil)
		e.syncCode()
		quiet := func(what string) {
			t.Helper()
			e.syncCode()
			if got := e.queued(w.ID); len(got) != 0 {
				t.Fatalf("%s reached the issue's Work: %v", what, got)
			}
			if n := e.works(); n != 1 {
				t.Fatalf("%s started Work: %d Works", what, n)
			}
		}
		quiet("the pull request it opened itself")

		// Naming the ticket doesn't make it the ticket's.
		other := fake.OpenPull("Mine", "Closes "+f.key1, "bob/header", "b0b0", bob)
		quiet("someone else's pull request")
		fake.SetCheck("b0b0", "ci", "completed", "failure")
		fake.AddComment(other, bob, "What do you think?")
		quiet("its news")
		_, err := e.pull(w, x, gh.OpPREdit, map[string]any{"number": other, "title": "Ours"})
		refused(t, err, "not_own_pull_request")
		fake.MergePull(other)
		quiet("its merge")

		n := fake.OpenIssue("Footer too", "", ghAlice)
		quiet("a GitHub issue")
		hook := fake.IssuesHook("opened", n)
		d, err := gh.VerifyDelivery(ghSecret, githubtest.Sign(ghSecret, "issues", "d1", hook), hook, e.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.ingress.Push(context.Background(), e.gh.source, d); err != nil {
			t.Fatal(err)
		}
		quiet("a GitHub issue's webhook")
	})
}

// The pull request the ended Work opened is the new Work's when the issue is
// claimed again: it finds it, opens no second one, edits it and hears its news.
func TestTrackerIssueClaimedAgainKeepsItsGitHubPullRequest(t *testing.T) {
	eachTrackerOnGitHub(t, func(t *testing.T, e *trEnv) {
		f := e.f
		f.addIssue(f.key1, "Header wobbles", f.open)
		e.sync()
		first, _ := e.workFor("issue/" + f.key1)
		x := e.startAttempt(first.ID)
		open := map[string]any{"title": "Steady the header", "body": "Pins it.", "head": "agent/issue/" + f.key1}
		pr := e.mustPull(first, x, gh.OpPRCreate, open)["number"].(float64)
		e.finishAttempt(x, domain.WorkReady, nil)
		e.cancelWork(first.ID)

		w := e.claimAgain(f.key1, "issue/"+f.key1+"/claim/2")
		x = e.startAttempt(w.ID)
		if out := e.mustPull(w, x, gh.OpPRList, map[string]any{}); len(out["prs"].([]any)) != 1 {
			t.Fatalf("the new Work lists %v", out)
		}
		if out := e.mustPull(w, x, gh.OpPRCreate, open); out["number"] != pr {
			t.Fatalf("the new Work was not given the open PR: %v", out)
		}
		if out := e.mustPull(w, x, gh.OpPREdit, map[string]any{"number": pr, "title": "Pin the header"}); out["state"] != "edited" {
			t.Fatalf("edit: %v", out)
		}
		e.finishAttempt(x, domain.WorkReady, nil)
		e.gh.fake.MergePull(int(pr))
		e.syncCode()
		if got := e.queued(w.ID); !slices.Equal(got, []string{gh.TypePullMerged}) {
			t.Fatalf("the new Work has %v queued, want the merge", got)
		}
	})
}

// A merge of the pull request the ended Work opened waits for the new Work
// when the issue is claimed again: while it has input to read or is mid-turn,
// and until it hands back. The condition the refusal names is on that Work.
func TestTrackerIssueClaimedAgainHoldsTheMerge(t *testing.T) {
	eachTrackerOnGitHub(t, func(t *testing.T, e *trEnv) {
		f := e.f
		f.addIssue(f.key1, "Header wobbles", f.open)
		f.addIssue(f.key2, "Merge what is ready", f.open)
		e.sync()
		first, _ := e.workFor("issue/" + f.key1)
		x := e.startAttempt(first.ID)
		out := e.mustPull(first, x, gh.OpPRCreate, map[string]any{"title": "Steady the header", "body": "Pins it.", "head": "agent/issue/" + f.key1})
		pr := int(out["number"].(float64))
		yes := true
		e.gh.fake.SetMergeable(pr, &yes)
		e.finishAttempt(x, domain.WorkReady, &domain.TurnDeclaration{Status: "review"})
		e.cancelWork(first.ID)

		merger, ok := e.workFor("issue/" + f.key2)
		if !ok {
			t.Fatal("no Work to merge from")
		}
		m := e.startAttempt(merger.ID)
		merge := func() error {
			_, err := e.code(merger, m, gh.OpPRMerge, map[string]any{"number": pr, "head": e.gh.fake.Pull(pr).HeadSHA})
			return err
		}
		w := e.claimAgain(f.key1, "issue/"+f.key1+"/claim/2")
		cond := "pr:" + f.scope + "/" + itoa(pr) + ":review"
		refusedSaying(t, merge(), "work_active", string(w.ID), "unread", `"`+cond+`"`)
		x = e.startAttempt(w.ID)
		refusedSaying(t, merge(), "work_active", string(w.ID), "working on a turn", `"`+cond+`"`)

		var plan extension.WaitPlan
		for _, o := range e.gh.tools.Registration().Operations {
			if o.Name == gh.OpWait {
				var err error
				if plan, err = o.Wait(context.Background(), extension.Authority{ScopeID: merger.ScopeID, WorkID: merger.ID, ExecutionID: m, Connection: f.typ},
					domain.Payload{Data: mustJSON(map[string]any{"conditions": []string{cond}, "reason": "The agent is at work."})}); err != nil {
					t.Fatal(err)
				}
			}
		}
		if !slices.ContainsFunc(plan.Dependencies, func(d extension.Dependency) bool { return d.Label == cond && d.SourceKey == w.CorrelationKeys[0] }) {
			t.Fatalf("the wait isn't on the new Work's turns: %+v", plan.Dependencies)
		}

		e.finishAttempt(x, domain.WorkReady, &domain.TurnDeclaration{Status: "review"})
		if err := merge(); err != nil {
			t.Fatalf("merge once the new Work handed back: %v", err)
		}
	})
}
