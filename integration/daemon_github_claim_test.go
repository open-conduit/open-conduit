package integration_test

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// TestDaemonGitHubClaimInAScopeWithTwoEntries drives the composed daemon with
// a scope whose code repository keeps its issues in a shared tracker, and then
// tracks its own as well. The daemon runs the github extension as a package,
// whose claim is one action for the scope: `open-conduit claim` starts Work on
// the issue of the entry that tracks it, though the other's name comes first,
// and asks which repository was meant when both do.
func TestDaemonGitHubClaimInAScopeWithTwoEntries(t *testing.T) {
	const code, tracker = "acme/code", "acme/tracker"
	alice := githubtest.User{Login: "alice", Type: "User"}
	fakes := map[string]*githubtest.Server{}
	for _, repo := range []string{code, tracker} {
		fakes[repo] = githubtest.New(repo, "tok")
		defer fakes[repo].Close()
		// The backlog label keeps the route from starting them unasked.
		for range 2 {
			fakes[repo].OpenIssue("In "+repo, "", alice, "backlog")
		}
	}
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	config := func(codeTracksIssues bool) []byte {
		var cfg map[string]any
		if err := json.Unmarshal(githubDaemonConfig(fakes[tracker].URL), &cfg); err != nil {
			t.Fatal(err)
		}
		conn := func(id, repo string) any {
			return map[string]any{"id": id, "type": "github", "config": map[string]any{"api_url": fakes[repo].URL}, "secret_refs": map[string]any{"token": "env:OC_TEST_GITHUB_TOKEN"}}
		}
		entry := func(name, conn, repo string, more map[string]any) any {
			c := map[string]any{"namespace": "github/" + repo, "scope": "eng", "repo": repo}
			for k, v := range more {
				c[k] = v
			}
			return map[string]any{"name": name, "type": "github", "connection": conn, "secret_names": []any{}, "config": c}
		}
		cfg["connections"] = []any{conn("code", code), conn("tracker", tracker)}
		scope := cfg["scopes"].([]any)[0].(map[string]any)
		scope["authorization"].(map[string]any)["connections"] = []string{"code", "tracker"}
		scope["extensions"] = []any{
			entry("a-code", "code", code, map[string]any{"track_issues": codeTracksIssues, "tracker": map[string]any{"repo": tracker, "namespace": "github/" + tracker}}),
			entry("b-tracker", "tracker", tracker, nil),
		}
		b, _ := json.Marshal(cfg)
		return b
	}
	d := newDrill(t)
	write := func(codeTracksIssues bool) {
		t.Helper()
		if err := os.WriteFile(d.config, config(codeTracksIssues), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) (string, error) {
		out, err := exec.Command(daemonBinary(t), append([]string{"--data-dir", d.state}, args...)...).CombinedOutput()
		return string(out), err
	}
	claim := func(item string) (string, error) { return run("claim", item) }
	works := func() (keys []string) {
		page, err := d.c.Works(context.Background(), url.Values{"scope_id": {"eng"}})
		if err != nil {
			return nil
		}
		for _, w := range page.Items {
			for _, k := range w.CorrelationKeys {
				if strings.HasPrefix(k.ExternalID, "issue/") {
					keys = append(keys, k.Source+" "+k.ExternalID)
				}
			}
		}
		return keys
	}
	claimed := func(item, repo, issue string, n int) {
		t.Helper()
		if out, err := claim(item); err != nil || !strings.Contains(out, "claimed "+repo+"#"+issue) {
			t.Fatalf("claim %s: %v\n%s", item, err, out)
		}
		d.until("Work on "+repo+"#"+issue, 30*time.Second, func() bool {
			keys := works()
			return len(keys) == n && strings.Contains(strings.Join(keys, "\n"), "github/"+repo+" issue/"+issue)
		})
	}

	write(false)
	d.start("")
	acts, err := d.c.Actions(context.Background(), client.ActionTarget{ScopeID: "eng"})
	if err != nil || len(acts) != 1 || acts[0].ID != "claim" || acts[0].Label != "Claim an issue in "+tracker+" by hand" {
		t.Fatalf("offered %+v %v", acts, err)
	}
	claimed("1", tracker, "1", 1)

	// A registered entry takes track_issues at a restart.
	write(true)
	if out, err := run("config", "apply", d.config); err != nil {
		t.Fatalf("config apply: %v\n%s", err, out)
	}
	d.kill()
	d.start("")
	out, err := claim("2")
	if err == nil || !strings.Contains(out, "ambiguous") || !strings.Contains(out, code+"#2") || !strings.Contains(out, tracker+"#2") {
		t.Fatalf("claim 2: %v\n%s", err, out)
	}
	if got := works(); len(got) != 1 {
		t.Fatalf("a refused claim started Work: %v", got)
	}
	claimed(tracker+"#2", tracker, "2", 2)
	claimed("eng#"+code+"#2", code, "2", 3)
}
