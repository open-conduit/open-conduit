package integration_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/extensions/jira/jiratest"
	"github.com/open-conduit/open-conduit/extensions/linear/lineartest"
	"github.com/open-conduit/open-conduit/extensions/tracker"
)

// TestDaemonIssuesSayTheirAgentStopped drives the composed daemon with agents
// that fail on every try, on GitHub, Linear and Jira: each issue ends with the
// help label, or in the status help names, and one comment, also across a
// restart. The first try's failure, whose retry is due a second later, is what
// the runtime tells the extensions apart from the last.
func TestDaemonIssuesSayTheirAgentStopped(t *testing.T) {
	gf := githubtest.New("octo/widgets", "tok")
	defer gf.Close()
	lf := lineartest.New("lin_api_t", "ENG")
	defer lf.Close()
	jf := jiratest.New("me@example.com", "jt")
	defer jf.Close()
	n := gf.OpenIssue("Header wobbles", "", githubtest.User{Login: "alice", Type: "User"})
	lf.AddIssue("ENG", 1, "Header wobbles", "Todo")
	jf.AddIssue("PROJ-1", "Fix login", "To Do")
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	t.Setenv("OC_TEST_LINEAR_TOKEN", "lin_api_t")
	t.Setenv("OC_TEST_JIRA_TOKEN", "jt")
	connection := func(typ string, config map[string]any, token string) map[string]any {
		return map[string]any{"id": typ, "type": typ, "config": config, "secret_refs": map[string]any{"token": "env:" + token}}
	}
	scope := func(typ string, entry map[string]any) map[string]any {
		entry["scope"] = typ
		return map[string]any{"id": typ, "name": typ, "secret_refs": map[string]any{},
			"authorization": map[string]any{"connections": []string{typ}, "operations": []string{}, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "run", "executor": "shell", "operations": []string{}, "secret_names": []any{},
				"config": map[string]any{"command": "echo '" + leaked + "' >&2; exit 3"}}},
			"routes":     []any{map[string]any{"name": "issues", "handler": typ, "binding": "run", "active_policy": "queue", "config": map[string]any{}}},
			"extensions": []any{map[string]any{"name": "entry", "type": typ, "connection": typ, "secret_names": []any{}, "config": entry}}}
	}
	help := map[string]any{"help": "In Review"}
	config, err := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{1}},
		"connections": []any{
			connection("github", map[string]any{"api_url": gf.URL}, "OC_TEST_GITHUB_TOKEN"),
			connection("linear", map[string]any{"api_url": lf.URL()}, "OC_TEST_LINEAR_TOKEN"),
			connection("jira", map[string]any{"base_url": jf.Server.URL, "email": "me@example.com"}, "OC_TEST_JIRA_TOKEN"),
		},
		"scopes": []any{
			scope("github", map[string]any{"namespace": "github/octo/widgets", "repo": "octo/widgets"}),
			scope("linear", map[string]any{"namespace": "linear/eng", "teams": []string{"ENG"}, "transitions": help}),
			scope("jira", map[string]any{"namespace": "jira/acme", "projects": []string{"PROJ"}, "transitions": help}),
		}})
	if err != nil {
		t.Fatal(err)
	}
	d := newDrill(t)
	if err := os.WriteFile(d.config, config, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	shown := func() (labels [3][]string, status [2]string, comments [3][]string) {
		labels[0] = gf.Labels(n)
		for _, c := range gf.Comments(n) {
			comments[0] = append(comments[0], c.Body)
		}
		var said []lineartest.Comment
		labels[1], status[0], said = lf.Snapshot("ENG-1")
		for _, c := range said {
			comments[1] = append(comments[1], c.Body)
		}
		var told []jiratest.Comment
		labels[2], status[1], told = jf.Snapshot("PROJ-1")
		for _, c := range told {
			comments[2] = append(comments[2], c.Body)
		}
		return labels, status, comments
	}
	check := func() bool {
		labels, status, comments := shown()
		for i := range labels {
			if !equal(labels[i], needsHelp...) || len(comments[i]) != 1 {
				return false
			}
		}
		return status == [2]string{"In Review", "In Review"}
	}
	d.until("each issue saying its agent stopped", 60*time.Second, check)
	_, _, comments := shown()
	for i, want := range []string{gh.StoppedNotice + gh.RetryNotice, tracker.StoppedNotice + tracker.RetryNotice, tracker.StoppedNotice + tracker.RetryNotice} {
		if !strings.HasPrefix(comments[i][0], want) || strings.Contains(comments[i][0], "corp.internal") {
			t.Fatalf("comment %q, want %q", comments[i][0], want)
		}
	}
	d.kill()
	d.start("")
	d.settle()
	if !check() {
		labels, status, comments := shown()
		t.Fatalf("after a restart: %v %v %q", labels, status, comments)
	}
}
