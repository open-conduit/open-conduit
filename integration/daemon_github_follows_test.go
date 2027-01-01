package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// githubFollowsConfig is a generation whose github entry has settings besides
// its own, and whose scope routes pull requests whether or not the entry
// tracks them.
func githubFollowsConfig(t *testing.T, apiURL string, settings map[string]any) []byte {
	t.Helper()
	var cfg map[string]any
	if err := json.Unmarshal(githubDaemonConfig(apiURL), &cfg); err != nil {
		t.Fatal(err)
	}
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	scope["secret_refs"] = map[string]any{"hook": "env:OC_TEST_HOOK_SECRET"}
	scope["routes"] = append(scope["routes"].([]any), map[string]any{"name": "pulls", "handler": "github", "binding": "run", "active_policy": "queue", "config": map[string]any{"claim": "pull_requests"}})
	entry := scope["extensions"].([]any)[0].(map[string]any)
	entry["secret_names"] = []string{"hook"}
	own := entry["config"].(map[string]any)
	own["webhook_secret"] = "hook"
	for k, v := range settings {
		own[k] = v
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestDaemonGitHubEntryFollowsItsConfig applies changes to a registered github
// entry's track_pull_requests, labels and reconcile_seconds, with the daemon
// running throughout (#2024). Each is used at once: by the routes, by what the
// entry observes and by the labels it writes. None asks for a restart, and a
// change to another setting still does.
func TestDaemonGitHubEntryFollowsItsConfig(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	t.Setenv("OC_TEST_HOOK_SECRET", "hook-secret")
	alice := githubtest.User{Login: "alice", Type: "User"}
	config := func(settings map[string]any) []byte { return githubFollowsConfig(t, fake.URL, settings) }
	d := newDrill(t)
	if err := os.WriteFile(d.config, config(map[string]any{"reconcile_seconds": 3600}), 0o600); err != nil {
		t.Fatal(err)
	}
	already := fake.OpenPull("Open before the apply", "", "old", "sha-old", alice)
	d.extra = []string{"--webhook-addr", "127.0.0.1:0"}
	d.start("")
	ctx := context.Background()
	doctor := func(name string) (client.Check, string) {
		r, err := d.c.Doctor(ctx, false)
		if err != nil {
			return client.Check{}, ""
		}
		c := check(r, name)
		return c, strings.Join(c.Items, "\n")
	}
	var addr string
	d.until("the entry's first scan", 30*time.Second, func() bool {
		c, _ := doctor("webhooks")
		m := listenerAddr.FindStringSubmatch(c.Detail)
		_, lag := doctor("reconcile_lag")
		if m == nil || !strings.Contains(lag, ": reconciled") || !strings.Contains(lag, "every 1h0m0s") {
			return false
		}
		addr = m[1]
		return true
	})
	deliveries := 0
	post := func(event string, body []byte) {
		t.Helper()
		deliveries++
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/github/eng/widgets", bytes.NewReader(body))
		req.Header = githubtest.Sign("hook-secret", event, fmt.Sprint("follows-", deliveries), body)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusAccepted {
			t.Fatalf("%s delivery: %d", event, res.StatusCode)
		}
	}
	apply := func(settings map[string]any) {
		t.Helper()
		next := config(settings)
		current, err := d.c.Config(ctx)
		if err != nil {
			t.Fatal(err)
		}
		v, err := d.c.ValidateConfig(ctx, json.RawMessage(next))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = d.c.ApplyConfigText(ctx, next, v.CandidateHash, current.Generation, "follows-"+current.Generation); err != nil {
			t.Fatal(err)
		}
	}
	// keys are the items that have Work of kind.
	keys := func(kind string) []string {
		page, err := d.c.Works(ctx, url.Values{"scope_id": {"eng"}, "kind": {kind}, "limit": {"200"}})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, w := range page.Items {
			for _, k := range w.CorrelationKeys {
				out = append(out, k.ExternalID)
			}
		}
		return out
	}
	opened := func(title string) int {
		n := fake.OpenPull(title, "", "branch-"+title, "sha-"+title, alice)
		post("pull_request", fake.PullHook("opened", n))
		return n
	}
	// worked opens an issue and waits for its Work to end with label. What was
	// delivered before it has been routed by then.
	worked := func(title, label string, labels ...string) {
		t.Helper()
		n := fake.OpenIssue(title, "", alice, labels...)
		post("issues", fake.IssuesHook("labeled", n))
		d.until("the issue "+title+" to be labelled "+label, 30*time.Second, func() bool { return equal(fake.Labels(n), append([]string{label}, labels...)...) })
	}
	follows := func(when string) {
		t.Helper()
		if c, items := doctor("github"); strings.Contains(items, "restart_required") || c.Code == "restart_required" || d.extensionLogged("github", "restart_required") {
			t.Fatalf("%s: a restart is asked for: %s\n%s", when, c.Code, items)
		}
	}

	opened("untracked")
	worked("first", "might-be-done")
	if got := keys(gh.WorkKindPull); len(got) != 0 {
		t.Fatalf("an entry that tracks no pull requests started Work for %v", got)
	}

	// Tracking on, and the next delivery starts Work: for its own PR, and not
	// for the ones open already.
	apply(map[string]any{"reconcile_seconds": 3600, "track_pull_requests": true})
	tracked := gh.PullRequestKey(opened("tracked"))
	d.until("the tracked PR's Work", 30*time.Second, func() bool { return len(keys(gh.WorkKindPull)) > 0 })
	follows("tracking on")

	// The labels, for the route, the normalizer and the projector alike.
	labels := map[string]any{"require": []string{"zz-go"}, "done": "shipped"}
	apply(map[string]any{"reconcile_seconds": 3600, "track_pull_requests": true, "labels": labels})
	unasked := fake.OpenIssue("unasked", "", alice)
	post("issues", fake.IssuesHook("opened", unasked))
	worked("asked", "shipped", "zz-go")
	if got := fake.Labels(unasked); len(got) != 0 {
		t.Fatalf("an issue without the required label was worked: %v", got)
	}
	follows("other labels")

	// The interval, without a scan in between that could bring the rest.
	apply(map[string]any{"reconcile_seconds": 1800, "track_pull_requests": true, "labels": labels})
	d.until("the new interval", 30*time.Second, func() bool {
		_, lag := doctor("reconcile_lag")
		return strings.Contains(lag, "every 30m0s")
	})
	follows("another interval")

	// Tracking off, and the next PR starts none.
	apply(map[string]any{"reconcile_seconds": 1800, "labels": labels})
	opened("untracked-again")
	worked("last", "shipped", "zz-go")
	if got := keys(gh.WorkKindPull); !equal(got, tracked) {
		t.Fatalf("Work for pull requests %v, want only %s (PR %d was open before)", got, tracked, already)
	}
	follows("tracking off")

	apply(map[string]any{"reconcile_seconds": 1800, "labels": labels, "base_branch": "trunk"})
	d.until("another setting to ask for a restart", 30*time.Second, func() bool {
		c, _ := doctor("github")
		return c.Code == "restart_required"
	})
}

// TestDaemonGitHubTrackingStartsWhatARestartDoes turns track_pull_requests on
// for a repository whose pull requests were open and scanned already, once
// with the daemon running on and once with a restart after the apply, as it
// took before (#2024). The scans that follow start the same Work for them.
func TestDaemonGitHubTrackingStartsWhatARestartDoes(t *testing.T) {
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	t.Setenv("OC_TEST_HOOK_SECRET", "hook-secret")
	ctx := context.Background()
	alice := githubtest.User{Login: "alice", Type: "User"}
	// started is the pull requests that have Work once two scans have
	// followed the apply.
	started := func(t *testing.T, restart bool) (out []string) {
		fake := githubtest.New("octo/widgets", "tok")
		defer fake.Close()
		for _, title := range []string{"one", "two", "draft", "outsider", "closed"} {
			n := fake.OpenPull(title, "", "branch-"+title, "sha-"+title, alice)
			switch title {
			case "draft":
				fake.SetDraft(n, true)
			case "outsider":
				fake.SetAssociation(n, "NONE")
			case "closed":
				fake.CloseIssue(n, "")
			}
		}
		d := newDrill(t)
		if err := os.WriteFile(d.config, githubFollowsConfig(t, fake.URL, map[string]any{"reconcile_seconds": 3600}), 0o600); err != nil {
			t.Fatal(err)
		}
		d.start("")
		pulls := func() []string {
			page, err := d.c.Works(ctx, url.Values{"scope_id": {"eng"}, "kind": {gh.WorkKindPull}, "limit": {"200"}})
			if err != nil {
				t.Fatal(err)
			}
			var keys []string
			for _, w := range page.Items {
				for _, k := range w.CorrelationKeys {
					keys = append(keys, k.ExternalID)
				}
			}
			slices.Sort(keys)
			return keys
		}
		// scan has the repository read, and waits for the Work of an issue
		// only that scan can bring to end.
		scan := func(title string) {
			t.Helper()
			n := fake.OpenIssue(title, "", alice)
			s, err := d.c.Scope(ctx, "eng")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = d.c.ReconcileScope(ctx, "eng", s.Revision, title); err != nil {
				t.Fatal(err)
			}
			d.until("the scan that finds "+title, 30*time.Second, func() bool { return equal(fake.Labels(n), "might-be-done") })
		}
		scan("untracked")
		if got := pulls(); len(got) != 0 {
			t.Fatalf("Work for %v before the entry tracked pull requests", got)
		}
		next := githubFollowsConfig(t, fake.URL, map[string]any{"reconcile_seconds": 3600, "track_pull_requests": true})
		current, err := d.c.Config(ctx)
		if err != nil {
			t.Fatal(err)
		}
		v, err := d.c.ValidateConfig(ctx, json.RawMessage(next))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = d.c.ApplyConfigText(ctx, next, v.CandidateHash, current.Generation, "track"); err != nil {
			t.Fatal(err)
		}
		if restart {
			d.kill()
			d.start("")
		}
		// The second scan's issue is routed after all the first scan found.
		scan("tracked")
		scan("tracked-again")
		return pulls()
	}
	got := map[bool][]string{}
	for _, restart := range []bool{true, false} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) { got[restart] = started(t, restart) })
	}
	if want := []string{gh.PullRequestKey(1), gh.PullRequestKey(2)}; !slices.Equal(got[true], want) || !slices.Equal(got[false], got[true]) {
		t.Fatalf("Work for pull requests open already: %v with a restart, %v without; want %v for both", got[true], got[false], want)
	}
}
