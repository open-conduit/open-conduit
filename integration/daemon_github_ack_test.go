package integration_test

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

// TestDaemonGitHubAcknowledgementRouteStartsWork drives the composed daemon,
// where GitHub runs as a package: an outsider's issue starts acknowledgement
// Work on the route that claims it, which the host refuses of a package that
// doesn't declare the kind.
func TestDaemonGitHubAcknowledgementRouteStartsWork(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	fake.Advance(time.Since(fake.Now())) // an old issue isn't acknowledged
	n := fake.OpenIssue("Header wobbles", "", ghMallory)
	fake.SetAssociation(n, "NONE")
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	d := newDrill(t)
	var cfg map[string]any
	if err := json.Unmarshal(humanDaemonConfig(fake.URL, d.root), &cfg); err != nil {
		t.Fatal(err)
	}
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	scope["bindings"] = append(scope["bindings"].([]any), map[string]any{"name": "thanks", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"},
		"operations": []string{"read_context", "declare_outcome"}, "secret_names": []any{},
		"config": map[string]any{"command": `os outcome completed --summary thanked --request-id done >/dev/null`}})
	scope["routes"] = append(scope["routes"].([]any), map[string]any{"name": "acks", "handler": "github", "binding": "thanks", "active_policy": "queue",
		"config": map[string]any{"claim": "acknowledgements"}})
	entry := scope["extensions"].([]any)[0].(map[string]any)["config"].(map[string]any)
	entry["acknowledge_issues"] = true
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	var works []client.Work
	d.until("the acknowledgement Work completed", 30*time.Second, func() bool {
		page, err := d.c.Works(context.Background(), url.Values{"scope_id": {"eng"}})
		if err != nil {
			return false
		}
		works = page.Items
		return len(works) == 1 && works[0].Kind == gh.WorkKindAck && works[0].State == "completed"
	})
}
