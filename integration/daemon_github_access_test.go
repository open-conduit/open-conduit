package integration_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// TestDaemonGitHubAccess: the daemon gives a binding's access.github to every
// call its run makes, as the config is then. The run's comment is refused while
// its access doesn't allow one, and posted once an apply, with the run going
// on, allows it. Negative control: a binding beside it on the same repository,
// with no access, comments throughout.
func TestDaemonGitHubAccess(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	held := fake.OpenIssue("Held to its access", "", githubtest.User{Login: "alice", Type: "User"})
	plain := fake.OpenIssue("With no access", "", githubtest.User{Login: "bob", Type: "User"})
	d := newDrill(t)
	refused, allowed := filepath.Join(d.root, "refused"), filepath.Join(d.root, "allowed")
	config := func(ops ...string) []byte {
		var cfg map[string]any
		if err := json.Unmarshal(githubDaemonConfig(fake.URL), &cfg); err != nil {
			t.Fatal(err)
		}
		scope := cfg["scopes"].([]any)[0].(map[string]any)
		granted := []string{"read_context", "declare_outcome", "github.issue.comment", "github.issue.view"}
		scope["authorization"].(map[string]any)["operations"] = granted
		binding := func(name, script string) map[string]any {
			return map[string]any{"name": name, "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": granted, "secret_names": []any{},
				"config": map[string]any{"command": script + ` && os outcome completed --summary done --request-id done >/dev/null`}}
		}
		comment := func(body string) string {
			return `os call github.issue.comment --data '{"body":"` + body + `"}'`
		}
		run := binding("held", comment("too early")+` > `+refused+`.tmp 2>&1; mv `+refused+`.tmp `+refused+`; while ! [ -e `+allowed+` ]; do sleep 0.1; done; `+comment("allowed now")+` >/dev/null`)
		run["access"] = map[string]any{"github": map[string]any{"repos": []any{map[string]any{"repo": "octo/widgets", "operations": ops}}}}
		scope["bindings"] = []any{run, binding("plain", comment("no list")+` >/dev/null`)}
		route := func(name, author string) map[string]any {
			return map[string]any{"name": name, "handler": "github", "binding": name, "active_policy": "queue", "config": map[string]any{"authors": []string{author}}}
		}
		scope["routes"] = []any{route("held", "alice"), route("plain", "bob")}
		b, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	said := func(n int, body string) bool {
		return slices.ContainsFunc(fake.Comments(n), func(c githubtest.Comment) bool { return strings.Contains(c.Body, body) })
	}
	if err := os.WriteFile(d.config, config("github.issue.view"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	d.until("the first call's answer, and the other binding's comment", 30*time.Second, func() bool {
		_, err := os.Stat(refused)
		return err == nil && said(plain, "no list")
	})
	if out := readFile(t, refused); !strings.Contains(out, "github.issue.comment isn't allowed in octo/widgets") || said(held, "too early") {
		t.Fatalf("a comment its access doesn't allow: %s", out)
	}

	ctx := context.Background()
	current, err := d.c.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}
	next := config("github.issue.view", "github.issue.comment")
	v, err := d.c.ValidateConfig(ctx, json.RawMessage(next))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.c.ApplyConfigText(ctx, next, v.CandidateHash, current.Generation, "access"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(allowed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.until("the same run's comment", 30*time.Second, func() bool { return said(held, "allowed now") })
}
