package github

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// What the daemon reads by itself waits for less than a fifth of an
// allowance, less strictly the sooner the counter starts again.
func TestLittleAllowanceIsKeptForWhatCantWait(t *testing.T) {
	now := time.Date(2026, 12, 25, 20, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		limit, left int
		reset, wait time.Duration // from now
	}{
		{"plenty", 5000, 4000, 30 * time.Minute, 0},
		{"half an hour to go, and half the fifth", 5000, 500, 30 * time.Minute, 0},
		{"half an hour to go, and less", 5000, 250, 30 * time.Minute, 15 * time.Minute},
		{"a window just begun, and just under the fifth", 5000, 999, time.Hour, 3600 * time.Millisecond},
		{"little, with a minute to go", 5000, 20, time.Minute, 0},
		{"nothing", 5000, 0, 20 * time.Minute, 20 * time.Minute},
		{"nothing, with a minute to go", 5000, 0, time.Minute, time.Minute},
		{"a limit GitHub doesn't give, with some left", 0, 3, 30 * time.Minute, 0},
		{"a limit GitHub doesn't give, with none", 0, 0, 30 * time.Minute, 30 * time.Minute},
	} {
		at := allowance{resource: "core", limit: tc.limit, left: tc.left, reset: now.Add(tc.reset)}.spare(now)
		var wait time.Duration
		if !at.IsZero() {
			wait = at.Sub(now)
		}
		if (wait - tc.wait).Abs() > time.Millisecond {
			t.Errorf("%s: waits %s, want %s", tc.name, wait, tc.wait)
		}
	}
	if at := (allowance{resource: "graphql", limit: 5000, reset: now.Add(time.Hour)}).spare(now); !at.IsZero() {
		t.Errorf("a spent GraphQL allowance holds reads back until %s", at)
	}
}

func TestEndpointLeavesOutWhatIsParticular(t *testing.T) {
	for in, want := range map[string]string{
		"/repos/o/r": "repository",
		"/repos/o/r/commits/abc123/check-runs?a=b":  "commits/*/check-runs",
		"/repos/o/r/commits/abc123":                 "commits/*",
		"/repos/o/r/pulls?state=open":               "pulls",
		"/repos/o/r/pulls/12":                       "pulls/*",
		"/repos/o/r/issues/comments/99/reactions":   "issues/comments/*/reactions",
		"/repos/o/r/actions/runs/7/attempts/2/jobs": "actions/runs/*/attempts/*/jobs",
		"/repos/o/r/contents/src/issues/secret.go":  "contents",
		"/repos/o/r/branches/pulls":                 "branches",
		"/api/v3/repos/o/r/hooks/5/deliveries":      "hooks/*/deliveries",
		"/graphql":                                  "graphql",
		"/users/alice/installation":                 "users/*/installation",
	} {
		u, err := url.Parse("https://api.github.com" + in)
		if err != nil {
			t.Fatal(err)
		}
		if got := endpoint(u); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

// GitHub can count one token's requests on two counters. When one is spent,
// what is known to be on the other still goes out (#1598).
func TestASpentCounterStopsOnlyWhatItCounts(t *testing.T) {
	ctx, alice := context.Background(), githubtest.User{Login: "alice", Type: "User"}
	const repo = "octo/widgets"
	for _, tc := range []struct {
		name string
		// apart is how long after the first counter the second starts again.
		apart time.Duration
		// pull is whether pull requests are read before the first is spent.
		pull    bool
		stopped bool
	}{
		{"on another counter", 20 * time.Minute, true, false},
		{"not known to be", 20 * time.Minute, false, true},
		{"on what may be the same one", 10 * time.Second, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := githubtest.New(repo, "tok")
			defer fake.Close()
			n, pr := fake.OpenIssue("One", "", alice), fake.OpenPull("Two", "", "two", "h1", alice)
			c := &clock{t: time.Date(2026, 12, 25, 20, 30, 0, 0, time.UTC)}
			reset := c.now().Add(30 * time.Minute)
			spent := &githubtest.Counter{Paths: []string{"/issues"}, Limit: 100, Used: 98, Reset: reset}
			fake.CountRequests(spent, &githubtest.Counter{Limit: 100, Used: 10, Reset: reset.Add(tc.apart)})
			client := tokenClient(t, fake, c, "tok")
			if tc.pull {
				if _, err := client.Pull(ctx, repo, pr); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := client.Issue(ctx, repo, n); err != nil {
				t.Fatal(err)
			}
			fake.SetLabels(n, "bug")
			if _, err := client.Issue(ctx, repo, n); err != nil {
				t.Fatalf("the last request the counter has: %v", err)
			}
			made := len(fake.Requests())
			var limit *RateLimitError
			if _, err := client.Issue(ctx, repo, n); !errors.As(err, &limit) || !limit.Until.Equal(reset) || len(fake.Requests()) != made {
				t.Fatalf("with none left: %v, after %d more requests", err, len(fake.Requests())-made)
			}
			if _, err := client.Pull(ctx, repo, pr); errors.As(err, &limit) != tc.stopped || !tc.stopped && err != nil {
				t.Fatalf("the pull request: %v, want stopped %v", err, tc.stopped)
			}
			if until, paused := client.PausedUntil(); !paused || !until.Equal(reset) {
				t.Fatalf("doctor says paused %v until %s", paused, until)
			}
			c.add(30 * time.Minute)
			spent.Used = 0
			if _, err := client.Issue(ctx, repo, n); err != nil {
				t.Fatalf("once it starts again: %v", err)
			}
		})
	}
}

// Whether a standing hook is still right is read later when little of the
// allowance is left, but one that must move to a new URL is moved, and one
// whose secret changed is given the new one.
func TestCheckingAHookWaitsForTheAllowance(t *testing.T) {
	const repo = "octo/widgets"
	fake := githubtest.New(repo, "tok")
	defer fake.Close()
	c := &clock{t: time.Date(2026, 12, 25, 20, 30, 0, 0, time.UTC)}
	client := tokenClient(t, fake, c, "tok")
	x := New()
	secret := "hook-secret"
	x.host = inproc.Host{Now: c.now, Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
		return map[string]string{"hook": secret}, nil
	}}
	s := Settings{Namespace: "github/eng/widgets", Repo: repo, WebhookSecret: "hook", ManageWebhook: true}
	x.own.entries[s.Namespace] = &entry{name: "github/eng/widgets", scope: "eng", client: client, ingress: NewIngress(s, client, c.now, IngressOptions{})}
	pass := func() (read bool) {
		t.Helper()
		made := len(fake.Requests())
		if err := x.manageHooks(context.Background()); err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(fake.Requests()[made:], func(r string) bool { return strings.HasPrefix(r, "GET /repos/"+repo+"/hooks/") })
	}
	counter := &githubtest.Counter{Limit: 5000, Used: 5, Reset: c.now().Add(time.Hour)}
	fake.CountRequests(counter)
	x.own.public = "https://a.example"
	pass()
	c.add(hookCheckEvery)
	if !pass() {
		t.Fatal("a hook wasn't checked with plenty left")
	}
	counter.Used = 4900
	if _, err := client.Pull(context.Background(), repo, 1); err == nil { // tells how little is left
		t.Fatal("read a pull request that isn't there")
	}
	c.add(hookCheckEvery)
	if pass() {
		t.Fatal("a hook was checked with little left")
	}
	if items, _ := client.tr.budgets.spending(c.now()); len(items) != 1 || !strings.Contains(items[0], string(forHooks)+" ") {
		t.Fatalf("doctor doesn't say what the hooks cost: %q", items)
	}
	secret = "rotated"
	pass()
	if h := fake.Hooks()[0]; h.Secret != "rotated" {
		t.Fatalf("the hook kept the old secret: %+v", h)
	}
	x.own.public = "https://b.example"
	pass()
	if h := fake.Hooks()[0]; h.URL != "https://b.example/github/eng/widgets" {
		t.Fatalf("the hook wasn't moved: %+v", h)
	}
	c.add(time.Hour)
	counter.Used = 0
	if !pass() {
		t.Fatal("a hook wasn't checked once the counter started again")
	}
}

// The counters of credentials no longer used don't pile up.
func TestAllowancesAreBounded(t *testing.T) {
	b, now := NewBudgets(), time.Date(2026, 12, 25, 20, 30, 0, 0, time.UTC)
	add := func(name string, n int, reset time.Time) {
		for i := range n {
			b.note(name+string(rune('a'+i%26))+time.Duration(i).String(), asked{endpoint: "pulls"}, allowance{resource: "core", limit: 5000, left: 1, reset: reset}, now)
		}
	}
	add("old", maxAllowances-1, now.Add(-time.Minute))
	add("live", 2, now.Add(time.Hour))
	if n := len(b.allowances); n != 2 || len(b.spent) != 2 {
		t.Fatalf("%d budgets kept once the rest had started again, want 2", n)
	}
	add("many", 3*maxAllowances, now.Add(time.Hour))
	if n := max(len(b.allowances), len(b.spent)); n > maxAllowances {
		t.Fatalf("%d budgets kept", n)
	}
}

// What doctor says of a budget: a line for each counter of the hour, the
// fullest first, with the daemon's own requests by purpose and endpoint.
func TestSpendingTellsCountersApart(t *testing.T) {
	b, began := NewBudgets(), time.Date(2026, 12, 25, 20, 30, 0, 0, time.UTC)
	now := began
	answer := func(budget, connection string, p purpose, endpoint string, counted bool, a allowance) {
		b.note(budget, asked{endpoint: endpoint, connection: connection, purpose: p, counted: counted}, a, now)
	}
	core := func(left int, reset time.Duration) allowance {
		return allowance{resource: "core", limit: 5000, left: left, reset: began.Add(reset)}
	}
	answer("t", "alex", forScans, "issues", true, core(4999, time.Hour))
	now = began.Add(time.Hour) // the first counter's hour is over
	for i := range 4 {
		answer("t", "alex", forWebhooks, "commits/*/check-runs", true, core(100-i, 90*time.Minute))
	}
	answer("t", "reviewer", forScans, "pulls", true, core(80, 90*time.Minute+time.Second))
	answer("t", "alex", forAgents, "hooks", true, core(79, 90*time.Minute))
	answer("t", "alex", forAgents, "hooks", false, core(79, 90*time.Minute))
	answer("t", "reviewer", forScans, "issues", true, core(81, 90*time.Minute)) // an answer that came late
	answer("t", "alex", forAgents, "commits", true, core(3692, 100*time.Minute))
	answer("t", "alex", forAgents, "graphql", true, allowance{resource: "graphql", limit: 5000, left: 4990, reset: began.Add(110 * time.Minute)})
	answer("installation https://api.github.com 77", "bot", forPosts, "issues/*/comments", false, core(4000, 95*time.Minute))
	// None of these is a counter with an hour of its own to tell of.
	answer("t", "alex", forScans, "issues", false, core(5000, 97*time.Minute))
	answer("t", "alex", forScans, "issues", false, core(5000, 99*time.Minute))
	answer("t", "alex", forAgents, "search/*", true, allowance{resource: "search", limit: 30, left: 1, reset: now.Add(time.Minute)})
	answer("t", "alex", forAgents, "issues", true, allowance{resource: "core", reset: began.Add(80 * time.Minute)})

	items, low := b.spending(now)
	want := []string{
		"alex, reviewer (token): 4921 of 5000 used (98%) until 2026-12-25T22:00:00Z; this daemon made 7 of the requests, for webhooks 4, scans 2, agents' tools 1; most to commits/*/check-runs 4, hooks 1, issues 1",
		"alex (token): 1308 of 5000 used (26%) until 2026-12-25T22:10:00Z; this daemon made 1 of the requests, for agents' tools 1; most to commits 1",
		"bot (App installation 77): 1000 of 5000 used (20%) until 2026-12-25T22:05:00Z; this daemon made none of the requests",
		"alex (token) GraphQL: 10 of 5000 used (0%) until 2026-12-25T22:20:00Z; this daemon made 1 of the requests, for agents' tools 1; most to graphql 1",
	}
	if !low || !slices.Equal(items, want) {
		t.Fatalf("low %v:\n%s\nwant:\n%s", low, strings.Join(items, "\n"), strings.Join(want, "\n"))
	}
	if items, low = b.spending(began.Add(2 * time.Hour)); low || len(items) != 0 {
		t.Fatalf("once every counter started again: %v %q", low, items)
	}
}

func TestAllowanceIsLowFromFourFifths(t *testing.T) {
	for used, want := range map[int]bool{0: false, 3999: false, 4000: true, 5000: true} {
		if got := (allowance{limit: 5000, left: 5000 - used}).low(); got != want {
			t.Errorf("%d of 5000 used: low %v", used, got)
		}
	}
}

// The daemon's own passes are told apart from what agents and webhooks ask,
// and what sets out first answers for what it sets off.
func TestPassesSayWhatTheySpendFor(t *testing.T) {
	x := New()
	x.own.entries["a"] = &entry{name: "github/eng/a"}
	var of purpose
	x.own.converge = func(ctx context.Context, _ *entry, _ int) (ProjectionResult, error) {
		of = purposeOf(ctx)
		return ProjectionResult{}, nil
	}
	_ = x.project(context.Background())
	if of != forPosts {
		t.Errorf("a projection pass is for %q", of)
	}
	_ = x.project(spendFor(context.Background(), forAgents))
	if of != forAgents {
		t.Errorf("a projection an agent set off is for %q", of)
	}
	if p := purposeOf(context.Background()); p != forRest {
		t.Errorf("what nothing claims is for %q", p)
	}
}

// JWTs, each a budget of its own, don't push out what is known of the budgets
// that last, and neither a request refused for a limit nor a token's own
// revocation is one the daemon made.
func TestOnlyWhatGitHubCountsIsSpent(t *testing.T) {
	ctx, now := context.Background(), time.Date(2026, 12, 25, 20, 30, 0, 0, time.UTC)
	header := http.Header{}
	header.Set("X-RateLimit-Limit", "5000")
	header.Set("X-RateLimit-Remaining", "4000")
	header.Set("X-RateLimit-Reset", strconv.FormatInt(now.Add(time.Hour).Unix(), 10))
	header.Set("X-RateLimit-Resource", "core")
	status := http.StatusOK
	tr := newTransport(answering(func(r *http.Request) *http.Response {
		return &http.Response{StatusCode: status, Header: header.Clone(), Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}
	}), "api.github.com", func() time.Time { return now }, nil)
	tr.connection = "alex"
	ask := func(method, url, token string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if res, err := tr.RoundTrip(req); err == nil {
			res.Body.Close()
		}
	}
	send := func(url, token string) { t.Helper(); ask(http.MethodGet, url, token) }
	send("https://api.github.com/repos/o/r/issues", "tok")
	ask(http.MethodDelete, "https://api.github.com/installation/token", "tok")
	for i := range 2 * maxAllowances {
		send("https://api.github.com/repos/o/r/installation", jwtHeader+"."+strconv.Itoa(i)+".s")
	}
	send("https://api.github.com/repos/o/r/issues", "")     // nobody's allowance
	send("https://uploads.example/repos/o/r/issues", "tok") // not the API
	header.Set("X-RateLimit-Remaining", "0")
	status = http.StatusForbidden
	send("https://api.github.com/repos/o/r/issues", "tok")
	items, _ := tr.budgets.spending(now)
	if len(items) != 1 || !strings.Contains(items[0], "5000 of 5000 used (100%)") || !strings.Contains(items[0], "this daemon made 1 of the requests") {
		t.Fatalf("%q", items)
	}
}

// answering is a GitHub that answers as the func says.
type answering func(*http.Request) *http.Response

func (f answering) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }
