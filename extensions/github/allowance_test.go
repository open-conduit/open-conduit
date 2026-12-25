package github

import (
	"context"
	"errors"
	"net/url"
	"slices"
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
// allowance is left, but one that must move to a new URL is moved.
func TestCheckingAHookWaitsForTheAllowance(t *testing.T) {
	const repo = "octo/widgets"
	fake := githubtest.New(repo, "tok")
	defer fake.Close()
	c := &clock{t: time.Date(2026, 12, 25, 20, 30, 0, 0, time.UTC)}
	client := tokenClient(t, fake, c, "tok")
	x := New()
	x.host = inproc.Host{Now: c.now, Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
		return map[string]string{"hook": "hook-secret"}, nil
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
			b.note(name+string(rune('a'+i%26))+time.Duration(i).String(), "pulls", allowance{resource: "core", limit: 5000, left: 1, reset: reset}, now)
		}
	}
	add("old", maxAllowances-1, now.Add(-time.Minute))
	add("live", 2, now.Add(time.Hour))
	if n := len(b.allowances); n != 2 {
		t.Fatalf("%d budgets kept once the rest had started again, want 2", n)
	}
	add("many", 3*maxAllowances, now.Add(time.Hour))
	if n := len(b.allowances); n > maxAllowances {
		t.Fatalf("%d budgets kept", n)
	}
}
