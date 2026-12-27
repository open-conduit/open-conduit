package integration_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/extensiontest"
)

// TestDaemonSetupSessionSeesWhatARepositoryIsWrittenIn (#1868): a setup
// session whose scope is authorized for no connection finds github.repository
// in setup.read, with its argument, and learns through it what the repository
// of another scope's entry is written in. One no entry names is invalid_input,
// and GitHub isn't asked for it.
func TestDaemonSetupSessionSeesWhatARepositoryIsWrittenIn(t *testing.T) {
	if testing.Short() {
		t.Skip("daemon with installed packages")
	}
	chatPkg, _ := hostPackage(t, t.TempDir(), "chat-completions")
	githubPkg, _ := hostPackage(t, t.TempDir(), "github")
	fake := githubtest.New("octo/widgets", "tok")
	t.Cleanup(fake.Close)
	text := "what is in a file"
	fake.AddCommit("main", githubtest.Commit{SHA: "c1", Files: map[string]*string{"Gemfile": &text, "lib/widgets.rb": &text}})
	fake.SetLanguages(map[string]int64{"HTML": 100, "Ruby": 300})

	model := newSetupModel(t)
	cfg, _ := json.Marshal(map[string]any{
		"version": 1, "settings": map[string]any{},
		"connections": []any{map[string]any{"id": "github", "type": "github", "config": map[string]any{"api_url": fake.URL},
			"secret_refs": map[string]any{"token": "env:OC_TEST_GITHUB_TOKEN"}}},
		"scopes": []any{model.scope(), map[string]any{
			"id": "eng", "name": "Engineering",
			"authorization": map[string]any{"connections": []string{"github"}, "operations": []any{}, "read_scopes": []any{}},
			"extensions": []any{map[string]any{"name": "widgets", "type": "github", "connection": "github", "secret_names": []any{},
				"config": map[string]any{"namespace": "github/github.com/octo/widgets", "scope": "eng", "repo": "octo/widgets"}}},
			"routes": []any{}, "bindings": []any{},
		}},
	})
	d := extensiontest.Daemon(t, extensiontest.Package(setupPackage(t)), extensiontest.Package(chatPkg), extensiontest.Package(githubPkg),
		extensiontest.Options{Config: cfg, Env: []string{"OC_TEST_GITHUB_TOKEN=tok"}})

	probe := func(id, repo string) string {
		return setupCall(id, "setup_probe", map[string]any{"probe": "github.repository", "args": map[string]any{"repo": repo}, "why": "see what it is written in"})
	}
	results := model.session(d, setupCall("read", "setup_read", map[string]any{}), probe("widgets", "octo/widgets"), probe("gadgets", "octo/gadgets"))

	var read struct {
		Probes []struct {
			Name string
			Args []struct {
				Name     string
				Required bool
			}
		}
	}
	if err := json.Unmarshal([]byte(results["read"]), &read); err != nil {
		t.Fatalf("setup.read: %v: %s", err, results["read"])
	}
	listed := false
	for _, p := range read.Probes {
		if p.Name == "github.repository" {
			listed = len(p.Args) == 1 && p.Args[0].Name == "repo" && p.Args[0].Required
		}
	}
	if !listed {
		t.Errorf("setup.read lists %+v", read.Probes)
	}
	var got struct{ Result json.RawMessage }
	if err := json.Unmarshal([]byte(results["widgets"]), &got); err != nil {
		t.Fatalf("setup.probe: %v: %s", err, results["widgets"])
	}
	var answer any
	_ = json.Unmarshal(got.Result, &answer)
	flat, _ := json.Marshal(answer) // its fields in order
	if want := `{"default_branch":"main","directories":["lib"],"files":["Gemfile"],"languages":[{"name":"Ruby","percent":75},{"name":"HTML","percent":25}]}`; string(flat) != want {
		t.Errorf("octo/widgets: %s, want %s", results["widgets"], want)
	}
	if !strings.Contains(results["gadgets"], `"code":"invalid_input"`) || !strings.Contains(results["gadgets"], "runs no github entry") {
		t.Errorf("a repository no entry names: %s", results["gadgets"])
	}
	if slices.ContainsFunc(fake.Requests(), func(r string) bool { return strings.Contains(r, "gadgets") }) {
		t.Errorf("GitHub was asked for a repository no entry names: %q", fake.Requests())
	}
}
