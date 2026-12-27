package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	bb "github.com/open-conduit/open-conduit/extensions/bitbucket"
	"github.com/open-conduit/open-conduit/extensions/claudecode"
	"github.com/open-conduit/open-conduit/extensions/codex"
	gitws "github.com/open-conduit/open-conduit/extensions/git"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/jira"
	"github.com/open-conduit/open-conduit/extensions/linear"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/internal/bootstrap"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/protocol/examples/runner"
)

// setupGuideExample is the guide's first JSON block, its example config.
func setupGuideExample(t *testing.T, guide string) string {
	t.Helper()
	const open, closing = "```json\n", "\n```\n"
	_, rest, ok := strings.Cut(guide, open)
	if !ok {
		t.Fatal("no example config in the guide")
	}
	example, _, ok := strings.Cut(rest, closing)
	if !ok {
		t.Fatal("the guide's example config is not closed")
	}
	return example
}

// The setup guide's example configuration is a valid Open Conduit config
// for the executors, handlers, operations and providers the daemon
// registers (bootstrap's registry), so an agent following it writes one
// that `config validate` accepts.
func TestSetupGuideExampleConfigValidates(t *testing.T) {
	g := setupPlaybook(t, "open-conduit")
	example := setupGuideExample(t, g)
	store, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	dir := filepath.Join(t.TempDir(), "claude")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	claude, err := claudecode.New(claudecode.Options{StateDir: dir, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	reg := config.Registry{
		Executors:      map[string]extension.Executor{"claude-code": claude, gh.HoldExecutor: gh.NewHoldExecutor()},
		Handlers:       map[string]bool{"manual": true, gh.Type: true, gh.HoldHandler: true},
		Extensions:     map[string]config.ExtensionType{gh.Type: {Ingress: true, Validate: gh.ValidateExtension}},
		Connections:    map[string]func(json.RawMessage) error{gh.Type: gh.ValidateConnection},
		Operations:     gh.Operations(),
		Resources:      map[string]bool{gitws.Type: true},
		ResourceConfig: map[string]func(json.RawMessage) error{gitws.Type: gitws.ValidateConfig},
	}
	if _, err := config.Validate([]byte(example), reg); err != nil {
		t.Fatalf("the setup guide's example config is invalid: %v", err)
	}
}

// The setup guide tells the owner which issues a new scope would pick up, and
// whose, before it has the agent write one. What it says is what the code
// does: the default labels and authors, and the fields the github extension's
// issues probe answers.
func TestSetupGuideSaysWhichIssuesArePickedUp(t *testing.T) {
	g := setupPlaybook(t, "open-conduit")
	item := func(start string) string {
		t.Helper()
		_, rest, ok := strings.Cut(g, "\n- "+start)
		if !ok {
			t.Fatalf("the guide has no item %q", start)
		}
		rest, _, _ = strings.Cut(rest, "\n")
		return rest
	}
	says := func(where, text string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s doesn't say %s: %s", where, want, text)
			}
		}
	}
	l := gh.DefaultLabels()
	skip := "(`" + strings.Join(l.Skip, "`, `") + "`)"
	says("What gets claimed", item("**What gets claimed.**"), "every skip label "+skip, "claimed label (`"+l.Claimed+"`)", "labelled `"+l.Scheduled+"`")
	says("the labels field", item("`labels`:"), "`skip[]` "+skip, "`"+l.Claimed+"`", "`"+l.Scheduled+"`", "`"+l.Help+"`", "`"+l.Review+"`", "`"+l.Done+"`")
	says("the admit.authors field", item("`admit.authors`:"), `["`+strings.Join(gh.DefaultAdmitAuthors, `", "`)+`"]`)
	if strings.Contains(g, "Open Supervisor") {
		t.Error("the guide names Open Supervisor, which its reader has never heard of")
	}

	before, _, ok := strings.Cut(g, "\n## Write the config\n")
	_, question, asked := strings.Cut(before, "**Which issues.**")
	if !ok || !asked {
		t.Fatal("the guide doesn't ask which issues to pick up before it writes the config")
	}
	says("the question", question, "every open issue", "`--require LABEL`", `"labels": {"require": ["LABEL"]}`, "the GitHub `issues` probe", "`truncated`")
	probes := gh.Probes{Gh: func(context.Context, ...string) ([]byte, error) { return []byte("[]"), nil }}.SetupProbes()
	i := slices.IndexFunc(probes, func(p extension.SetupProbe) bool { return p.Name == "issues" })
	if i < 0 {
		t.Fatal("the github extension has no issues probe")
	}
	for _, a := range probes[i].Args {
		says("the question", question, "`"+a.Name+"`")
	}
	res, err := probes[i].Run(context.Background(), map[string]string{"repo": "acme/web"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res.Output)
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) == 0 {
		t.Fatalf("the probe answered %s: %v", raw, err)
	}
	for field := range fields {
		says("the question", question, "`"+field+"`")
	}

	_, finish, ok := strings.Cut(g, "\n## Finish\n")
	if !ok {
		t.Fatal("the guide has no Finish section")
	}
	says("Finish", finish, "Don't start the daemon", "`open-conduit claim SCOPE#12`", "**Configuration** page", "`"+l.Claimed+"` label")
}

// The daemon's own offline validator (what `config check`, `init` and
// `config set` use) accepts the setup guide's example and every scope shape
// `init` writes: with a checkout, workspace-free, and with holds.
func TestOfflineValidationMatchesTheDaemonRegistry(t *testing.T) {
	releaseLayout(t)
	g := setupPlaybook(t, "open-conduit")
	if diags, err := bootstrap.ValidateConfig([]byte(setupGuideExample(t, g))); err != nil || len(diags) != 0 {
		t.Fatalf("setup guide example: %v %v", diags, err)
	}
	var doc []byte
	for _, s := range []gh.GitHubScope{
		{Repo: "acme/web", Scope: "web", Connection: "github", Token: "cmd:gh auth token", Checkout: t.TempDir(), Holds: true},
		{Repo: "acme/support", Scope: "support", Connection: "github", Token: "keyring:github"},
	} {
		r, err := s.Result()
		if err != nil {
			t.Fatal(err)
		}
		if doc, err = cli.MergeSetup(doc, r, false); err != nil {
			t.Fatal(err)
		}
	}
	if diags, err := bootstrap.ValidateConfig(doc); err != nil || len(diags) != 0 {
		t.Fatalf("init output: %v %v\n%s", diags, err, doc)
	}
	// What init grants covers what the agent's playbook uses, through the
	// toolset, so nothing is reported.
	if _, warnings, err := bootstrap.CheckConfigAt("", doc); err != nil || len(warnings) != 0 {
		t.Fatalf("init output warnings: %q %v", warnings, err)
	}
	// Negative control: denying an operation the playbook uses is.
	denied := strings.Replace(string(doc), `"@github.author"`, `"@github.author", "!github.pr.edit"`, 1)
	if _, warnings, err := bootstrap.CheckConfigAt("", []byte(denied)); err != nil || len(warnings) == 0 || !strings.Contains(strings.Join(warnings, "\n"), "uses github.pr.edit") {
		t.Fatalf("denied github.pr.edit not reported: %q %v", warnings, err)
	}
	bad := strings.Replace(string(doc), `"executor": "claude-code"`, `"executor": "nope"`, 1)
	if diags, err := bootstrap.ValidateConfig([]byte(bad)); err != nil || len(diags) == 0 {
		t.Fatalf("invalid executor accepted: %v %v", diags, err)
	}
}

// init slack's workspace-free scope (here from token references,
// so nothing is called) merges beside a GitHub scope and validates against
// the daemon registry, with no git resource or provider in it.
func TestSlackSetupScopeValidatesOffline(t *testing.T) {
	// Slack is a bundled package (#428): validate as the release's binary
	// would, with it beside it.
	releaseLayout(t)
	r, err := sl.Setup{}.Setup(context.Background(), nil, []string{"--bot-token", "keyring:slack-bot-token", "--app-token", "keyring:slack-app-token", "--team", "T0123", "--channel", "C0SUPPORT"})
	if err != nil {
		t.Fatal(err)
	}
	g, err := gh.GitHubScope{Repo: "acme/web", Scope: "web", Connection: "github", Token: "cmd:gh auth token"}.Result()
	if err != nil {
		t.Fatal(err)
	}
	doc, err := cli.MergeSetup(nil, g, false)
	if err != nil {
		t.Fatal(err)
	}
	if doc, err = cli.MergeSetup(doc, r, false); err != nil {
		t.Fatal(err)
	}
	if diags, err := bootstrap.ValidateConfig(doc); err != nil || len(diags) != 0 {
		t.Fatalf("init slack output: %v %v\n%s", diags, err, doc)
	}
	if strings.Contains(string(r.Scope), `"resource"`) || strings.Contains(string(r.Scope), "git") {
		t.Fatalf("init slack scope reaches a Git concept: %s", r.Scope)
	}
	// So does an HTTP app's (--receiver http): the connection holds the
	// signing secret, and no app-level token is named.
	r, err = sl.Setup{}.Setup(context.Background(), nil, []string{"--receiver", "http", "--public-url", "https://oc.example.com", "--bot-token", "keyring:slack-bot-token", "--signing-secret", "keyring:slack-signing-secret", "--team", "T0123", "--channel", "C0SUPPORT"})
	if err != nil {
		t.Fatal(err)
	}
	if doc, err = cli.MergeSetup(nil, r, false); err != nil {
		t.Fatal(err)
	}
	if diags, err := bootstrap.ValidateConfig(doc); err != nil || len(diags) != 0 || strings.Contains(string(doc), "app_token") || !strings.Contains(string(doc), `"receiver": "http"`) {
		t.Fatalf("init slack --receiver http output: %v %v\n%s", diags, err, doc)
	}
	// The setups come from the bundled packages (#477), each its own.
	releaseLayout(t)
	names := map[string]bool{}
	for _, s := range bootstrap.ExtensionOps("test", "abc", nil).Setups("", t.TempDir()) {
		if info := s.SetupInfo(); !info.FirstRun {
			names[info.Type] = true
		}
	}
	for _, want := range []string{"github", "slack", "linear", "jira"} {
		if !names[want] {
			t.Fatalf("bundled setups %v lack %s", names, want)
		}
	}
	// Every init setup has an adapters entry, so what init can add can
	// also be looked up with `adapters TYPE`.
	for typ := range names {
		catalog, _ := bootstrap.Adapters("")
		if !slices.ContainsFunc(catalog, func(a cli.Adapter) bool { return a.Type == typ }) {
			t.Errorf("init %s has no adapters entry", typ)
		}
	}
}

// The default configuration (init setup into an empty file) validates
// against the daemon registry with the setup package installed, so a daemon
// with no config file can start. Without the package there is none.
func TestDefaultConfigValidatesOffline(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if doc := bootstrap.DefaultConfig(path, filepath.Join(dir, "state")); doc != nil {
		t.Fatalf("a default config with no setup package: %s", doc)
	}
	placeSetup(t, dir)
	doc := bootstrap.DefaultConfig(path, filepath.Join(dir, "state"))
	// Its binding runs claude-code, a bundled package.
	releaseLayout(t)
	if diags, err := bootstrap.ValidateConfigAt(path, doc); doc == nil || err != nil || len(diags) != 0 {
		t.Fatalf("default config: %v %v\n%s", diags, err, doc)
	}
}

// init linear and init jira (06-01) write scopes, here with a Bitbucket code
// host and a checkout, that merge beside each other and validate against the
// daemon registry; the kit's Bitbucket operation list matches the extension.
func TestTrackerSetupScopesValidateOffline(t *testing.T) {
	// The trackers are bundled packages (#428): validate as the release's
	// binary would, with them beside it.
	releaseLayout(t)
	ctx := context.Background()
	lr, err := linear.Setup{}.Setup(ctx, nil, []string{"--teams", "eng,ops", "--token", "keyring:linear-token", "--no-workspace",
		"--bitbucket", "acme/app", "--bitbucket-username", "me@example.com", "--bitbucket-token", "keyring:bitbucket-token"})
	if err != nil {
		t.Fatal(err)
	}
	jr, err := jira.Setup{}.Setup(ctx, &setupHost{cwd: t.TempDir()}, []string{"--site", "https://acme.atlassian.net", "--projects", "PROJ", "--email", "me@example.com",
		"--token", "env:JIRA_TOKEN", "--checkout", t.TempDir(), "--jql", "component = Web", "--fields", "customfield_10010"})
	if err != nil {
		t.Fatal(err)
	}
	var doc []byte
	for _, r := range []extension.SetupResult{lr, jr} {
		if doc, err = cli.MergeSetup(doc, r, false); err != nil {
			t.Fatal(err)
		}
	}
	if diags, err := bootstrap.ValidateConfig(doc); err != nil || len(diags) != 0 {
		t.Fatalf("init linear/jira output: %v %v\n%s", diags, err, doc)
	}
	for _, want := range []string{`"handler": "linear"`, `"handler": "bitbucket"`, `"handler": "jira"`, `"playbook": "work-tracker-issue"`, `"issue_ref": "Closes {key}"`} {
		if !strings.Contains(string(doc), want) {
			t.Errorf("setup output lacks %s", want)
		}
	}
	if strings.Join(tracker.BitbucketOperations, ",") != strings.Join(bb.Operations(), ",") {
		t.Fatal("the kit's Bitbucket operation list drifted from the extension's")
	}
	if _, err := (linear.Setup{}).Setup(ctx, nil, []string{"--teams", "ENG", "--token", "plain-secret"}); !errors.Is(err, extension.ErrSetupUsage) {
		t.Fatalf("a secret value as --token: %v", err)
	}
}

// init claude-code and init codex write a scope that needs no service, which
// is valid as it stands, and beside a config that has others.
func TestTaskSetupScopesValidateOffline(t *testing.T) {
	releaseLayout(t)
	for i, setup := range []extension.Setup{claudecode.Setup, codex.Setup} {
		r, err := setup.Setup(context.Background(), &setupHost{cwd: t.TempDir()}, nil)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := cli.MergeSetup(nil, r, false)
		if err != nil {
			t.Fatal(err)
		}
		if diags, err := bootstrap.ValidateConfig(doc); err != nil || len(diags) != 0 {
			t.Errorf("init %s output: %v %v\n%s", setup.SetupInfo().Type, diags, err, doc)
		}
		if _, err := cli.MergeSetup(doc, r, false); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Errorf("setup %d replaced a scope unasked: %v", i, err)
		}
	}
}

// init linear and init jira with --github write a scope whose agents open pull
// requests on GitHub: the repository's entry, which leaves its issues alone, a
// route for the pull requests' news and the GitHub extension's own toolsets. It
// validates against the daemon registry, warns of nothing the playbook uses and
// is refused, and goes beside a scope that works the same repository's issues.
func TestTrackerSetupOnGitHubValidatesOffline(t *testing.T) {
	releaseLayout(t)
	ctx, checkout := context.Background(), t.TempDir()
	type entry struct {
		Name, Type, Connection string
		Config                 struct {
			Namespace, Scope, Repo string
			TrackIssues            *bool `json:"track_issues"`
		}
	}
	type scope struct {
		ID       string
		Bindings []struct {
			Connection string
			Operations []string
		}
		Routes     []struct{ Name, Handler, Binding string }
		Extensions []entry
	}
	issues, err := gh.GitHubScope{Repo: "acme/web", Scope: "web", Connection: "github", Token: "env:GH_OWN"}.Result()
	if err != nil {
		t.Fatal(err)
	}
	linearArgs := []string{"--teams", "ENG", "--token", "keyring:linear-token", "--github", "acme/web"}
	jiraArgs := []string{"--site", "https://acme.atlassian.net", "--projects", "WEB", "--email", "me@acme.com", "--token", "keyring:jira-token", "--github", "acme/web", "--scope", "tickets"}
	for name, c := range map[string]struct {
		setup extension.Setup
		args  []string
	}{"linear": {linear.Setup{}, linearArgs}, "jira": {jira.Setup{}, jiraArgs}} {
		t.Run(name, func(t *testing.T) {
			run := func(more ...string) (extension.SetupResult, error) {
				return c.setup.Setup(ctx, &setupHost{cwd: t.TempDir()}, append(slices.Clone(c.args), more...))
			}
			r, err := run("--checkout", checkout)
			if err != nil {
				t.Fatal(err)
			}
			alone, err := cli.MergeSetup(nil, r, false)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(alone), `"token": "cmd:gh auth token"`) {
				t.Errorf("the credential isn't the gh login:\n%s", alone)
			}
			doc, err := cli.MergeSetup(nil, issues, false)
			if err != nil {
				t.Fatal(err)
			}
			if doc, err = cli.MergeSetup(doc, r, false); err != nil {
				t.Fatal(err)
			}
			for _, d := range [][]byte{alone, doc} {
				if diags, err := bootstrap.ValidateConfig(d); err != nil || len(diags) != 0 {
					t.Fatalf("init %s output: %v %v\n%s", name, diags, err, d)
				}
				if _, warnings, err := bootstrap.CheckConfigAt("", d); err != nil || len(warnings) != 0 {
					t.Fatalf("init %s output warnings: %q %v", name, warnings, err)
				}
			}
			// The connection the config has already is used as it is.
			if !strings.Contains(string(doc), "env:GH_OWN") || strings.Contains(string(doc), "gh auth token") {
				t.Errorf("the github connection was replaced:\n%s", doc)
			}

			var s scope
			if err := json.Unmarshal(r.Scope, &s); err != nil {
				t.Fatal(err)
			}
			if len(s.Extensions) != 2 || len(s.Routes) != 2 || s.Routes[1].Handler != gh.Type || s.Routes[1].Binding != "agent" || s.Bindings[0].Connection != name {
				t.Fatalf("scope: %+v", s)
			}
			code := s.Extensions[1]
			if code.Type != gh.Type || code.Connection != "github" || code.Config.Repo != "acme/web" || code.Config.Scope != s.ID || code.Config.TrackIssues == nil || *code.Config.TrackIssues {
				t.Errorf("entry: %+v", code)
			}
			var own scope
			if json.Unmarshal(issues.Scope, &own) != nil || code.Config.Namespace == own.Extensions[0].Config.Namespace {
				t.Errorf("two scopes share the namespace %s", code.Config.Namespace)
			}
			for _, op := range append(slices.Clone(tracker.GitHubOperations), tracker.GitHubWorkspaceOperations...) {
				if !slices.Contains(s.Bindings[0].Operations, op) {
					t.Errorf("the agent isn't granted %s: %v", op, s.Bindings[0].Operations)
				}
			}

			// With no checkout there is no git to sign in.
			if r, err = run("--no-workspace", "--github-connection", "code", "--github-token", "env:GH_BOT"); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(r.Scope), "@github.workspace") || !strings.Contains(string(r.Connections[1]), `"id":"code"`) || !strings.Contains(string(r.Connections[1]), "env:GH_BOT") {
				t.Errorf("without a checkout: %s %s", r.Scope, r.Connections[1])
			}

			for what, args := range map[string][]string{
				"two code hosts":     {"--bitbucket", "acme/web", "--bitbucket-token", "env:BB"},
				"a token":            {"--github-token", "ghp_secret"},
				"a connection":       {"--github-connection", "Git Hub"},
				"not a repository":   {"--github", "web"},
				"a token, no host":   {"--github", "", "--github-token", "env:GH_BOT"},
				"a connection alone": {"--github", "", "--github-connection", "code"},
			} {
				if _, err := run(args...); !errors.Is(err, extension.ErrSetupUsage) || strings.Contains(err.Error(), "ghp_secret") {
					t.Errorf("%s: %v", what, err)
				}
			}
		})
	}
	if !slices.Equal(tracker.GitHubOperations, []string{"@" + gh.ToolsetPulls}) || !slices.Equal(tracker.GitHubWorkspaceOperations, []string{"@" + gh.ToolsetWorkspace}) {
		t.Fatal("the kit's GitHub toolsets drifted from the extension's")
	}
}

// init linear and init jira take init github's --executor: the same help,
// values and default. Each agent it names gets a scope that passes config check
// and differs from the default's only in the binding's executor.
func TestTrackerSetupTakesAnExecutor(t *testing.T) {
	releaseLayout(t)
	if !slices.Equal(tracker.AgentExecutors, gh.AgentExecutors) {
		t.Fatalf("the kit's agent executors %v drifted from the GitHub extension's %v", tracker.AgentExecutors, gh.AgentExecutors)
	}
	help := func(s extension.Setup) extension.SetupFlag {
		for _, f := range s.SetupInfo().Flags {
			if f.Name == "executor" {
				return f
			}
		}
		t.Fatalf("init %s has no --executor", s.SetupInfo().Type)
		return extension.SetupFlag{}
	}
	for name, c := range map[string]struct {
		setup extension.Setup
		args  []string
	}{
		"linear": {linear.Setup{}, []string{"--teams", "ENG", "--token", "keyring:linear-token"}},
		"jira":   {jira.Setup{}, []string{"--site", "https://acme.atlassian.net", "--projects", "WEB", "--email", "me@acme.com", "--token", "keyring:jira-token"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got, want := help(c.setup), help(gh.Setup{}); got != want {
				t.Errorf("--executor is %+v, init github's is %+v", got, want)
			}
			args := append(slices.Clone(c.args), "--github", "acme/web", "--checkout", t.TempDir())
			run := func(more ...string) (extension.SetupResult, error) {
				return c.setup.Setup(context.Background(), &setupHost{cwd: t.TempDir()}, append(slices.Clone(args), more...))
			}
			plain, err := run()
			if err != nil {
				t.Fatal(err)
			}
			const binding = `"executor":"claude-code"`
			if strings.Count(string(plain.Scope), binding) != 1 {
				t.Fatalf("the default isn't claude-code: %s", plain.Scope)
			}
			for _, executor := range gh.AgentExecutors {
				r, err := run("--executor", executor)
				if err != nil {
					t.Fatal(err)
				}
				if want := strings.Replace(string(plain.Scope), binding, `"executor":"`+executor+`"`, 1); string(r.Scope) != want {
					t.Errorf("--executor %s wrote %s, want %s", executor, r.Scope, want)
				}
				doc, err := cli.MergeSetup(nil, r, false)
				if err != nil {
					t.Fatal(err)
				}
				if diags, warnings, err := bootstrap.CheckConfigAt("", doc); err != nil || len(diags) != 0 || len(warnings) != 0 {
					t.Errorf("--executor %s output: %v %q %v\n%s", executor, diags, warnings, err, doc)
				}
			}
			if _, err := run("--executor", "aider"); !errors.Is(err, extension.ErrSetupUsage) {
				t.Errorf("--executor aider: %v", err)
			}
		})
	}
}

type setupHost struct{ cwd string }

func (h *setupHost) Printf(string, ...any) {}
func (h *setupHost) Prompt(string, extension.Prompt) (string, error) {
	return "", extension.ErrSetupNoInput
}
func (h *setupHost) Choose(string, []string) (int, error)                 { return 0, extension.ErrSetupNoInput }
func (h *setupHost) OpenURL(string) error                                 { return nil }
func (h *setupHost) StoreSecret(name, _ string) (string, error)           { return "keyring:" + name, nil }
func (h *setupHost) LookPath(string) (string, bool)                       { return "", false }
func (h *setupHost) Run(context.Context, string, string, ...string) error { return nil }
func (h *setupHost) Config() []byte                                       { return nil }
func (h *setupHost) Cwd() string                                          { return h.cwd }
func (h *setupHost) StateDir() string                                     { return h.cwd }
func (h *setupHost) DryRun() bool                                         { return true }

// init --with claude asks the claude-code package for its interactive
// launch (#495): the setup playbook as its own plugin, and claude started
// on it, pre-allowing only the commands the host decided on.
func TestSetupCommand(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "claude")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state")
	placeSetup(t, dir) // installed beside config.json
	// The executors and the other setups the agent may dry-run come from
	// the bundled packages (#477).
	releaseLayout(t)
	for _, with := range []string{"claude", "claude-code"} {
		launch, err := bootstrap.SetupCommand(bootstrap.SetupOptions{Agent: with, ConfigPath: filepath.Join(dir, "config.json"), StateDir: state, Cwd: dir, Bin: "/opt/bin/open-conduit", Binary: fake,
			Environ: []string{"PATH=/usr/bin", "OS_TOKEN=leak", "OPEN_CONDUIT_CONFIG=/elsewhere"}})
		if err != nil {
			t.Fatal(err)
		}
		cmd := launch.Cmd
		if launch.Executor != "claude-code" || launch.Title != "Claude Code" || cmd.Dir != dir {
			t.Fatalf("--with %s launched %+v in %s", with, launch, cmd.Dir)
		}
		args := strings.Join(cmd.Args, " ")
		plugin := filepath.Join(state, "playbooks", "setup")
		if !strings.HasPrefix(args, fake+" /open-conduit:setup --plugin-dir "+plugin+" --allowedTools") || !strings.Contains(args, "Bash(/opt/bin/open-conduit config:*)") || !strings.Contains(args, "Bash(/opt/bin/open-conduit doctor:*)") || !strings.Contains(args, "Bash(/opt/bin/open-conduit init github --dry-run:*)") || strings.Contains(args, "init setup") || strings.Contains(args, "serve") {
			t.Fatalf("args: %s", args)
		}
		env := strings.Join(cmd.Env, "\n")
		if strings.Contains(env, "OS_TOKEN") || strings.Contains(env, "/elsewhere") || !strings.Contains(env, "OPEN_CONDUIT_CONFIG="+filepath.Join(dir, "config.json")) {
			t.Fatalf("env: %s", env)
		}
		skill, err := os.ReadFile(filepath.Join(plugin, "skills", "setup", "SKILL.md"))
		if err != nil || !strings.Contains(string(skill), "/opt/bin/open-conduit init") || strings.Contains(string(skill), "{{bin}}") {
			t.Fatalf("skill: %v", err)
		}
		if _, err := os.Stat(filepath.Join(plugin, "skills", "work-issue")); err == nil {
			t.Fatal("turn playbooks leaked into the setup plugin")
		}
	}
	// Negative control: an executor nobody offers a launch for is refused,
	// naming the ones that do.
	_, err := bootstrap.SetupCommand(bootstrap.SetupOptions{Agent: "aider", ConfigPath: filepath.Join(dir, "config.json"), StateDir: state, Binary: fake})
	if err == nil || !strings.Contains(err.Error(), "claude-code (or claude)") || !strings.Contains(err.Error(), "codex") || !strings.Contains(err.Error(), "antigravity (or agy)") {
		t.Fatalf("unknown agent: %v", err)
	}
}

// init --with codex asks the codex package: the Codex CLI with the setup
// guide as its first message (Codex loads no plugin skills), in its
// workspace-write sandbox asking before anything else, and with the same
// environment rules.
func TestSetupCommandCodex(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "codex")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state")
	placeSetup(t, dir)
	releaseLayout(t)
	launch, err := bootstrap.SetupCommand(bootstrap.SetupOptions{Agent: "codex", ConfigPath: filepath.Join(dir, "config.json"), StateDir: state, Cwd: dir, Bin: "/opt/bin/open-conduit", Binary: fake,
		Environ: []string{"PATH=/usr/bin", "OS_TOKEN=leak", "OPEN_CONDUIT_CONFIG=/elsewhere"}})
	if err != nil {
		t.Fatal(err)
	}
	cmd := launch.Cmd
	if launch.Title != "Codex" || len(cmd.Args) != 6 || cmd.Args[0] != fake || strings.Join(cmd.Args[1:5], " ") != "--sandbox workspace-write --ask-for-approval on-request" {
		t.Fatalf("launch: %s %q", launch.Title, cmd.Args)
	}
	guide := cmd.Args[5]
	if strings.HasPrefix(guide, "---") || !strings.Contains(guide, "/opt/bin/open-conduit init") || strings.Contains(guide, "{{bin}}") {
		t.Fatalf("guide: %.300s", guide)
	}
	env := strings.Join(cmd.Env, "\n")
	if strings.Contains(env, "OS_TOKEN") || strings.Contains(env, "/elsewhere") || !strings.Contains(env, "OPEN_CONDUIT_CONFIG="+filepath.Join(dir, "config.json")) {
		t.Fatalf("env: %s", env)
	}
	if _, err := os.Stat(filepath.Join(state, "playbooks", "setup")); err == nil {
		t.Fatal("a Claude Code plugin was written for codex")
	}
}

// init --with agy asks the antigravity package: the Antigravity CLI with the
// setup guide as its first message, in the mode its owner chose for it, and
// with the same environment rules.
func TestSetupCommandAntigravity(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "agy")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	placeSetup(t, dir)
	releaseLayout(t)
	launch, err := bootstrap.SetupCommand(bootstrap.SetupOptions{Agent: "agy", ConfigPath: filepath.Join(dir, "config.json"), StateDir: filepath.Join(dir, "state"), Cwd: dir, Bin: "/opt/bin/open-conduit", Binary: fake,
		Environ: []string{"PATH=/usr/bin", "OS_TOKEN=leak", "OPEN_CONDUIT_CONFIG=/elsewhere"}})
	if err != nil {
		t.Fatal(err)
	}
	cmd := launch.Cmd
	if launch.Title != "Antigravity" || len(cmd.Args) != 3 || cmd.Args[0] != fake || cmd.Args[1] != "--prompt-interactive" {
		t.Fatalf("launch: %s %q", launch.Title, cmd.Args)
	}
	if guide := cmd.Args[2]; strings.HasPrefix(guide, "---") || !strings.Contains(guide, "/opt/bin/open-conduit init") || strings.Contains(guide, "{{bin}}") {
		t.Fatalf("guide: %.300s", guide)
	}
	env := strings.Join(cmd.Env, "\n")
	if strings.Contains(env, "OS_TOKEN") || strings.Contains(env, "/elsewhere") || !strings.Contains(env, "OPEN_CONDUIT_CONFIG="+filepath.Join(dir, "config.json")) {
		t.Fatalf("env: %s", env)
	}
}

// init --with takes any installed executor that declares the interactive
// launch control, through the public contract alone (#495): the example
// runner, a shell rather than an agent, is launched with the environment
// it answers, still without the toolbelt credential. An executor that
// doesn't declare the control is refused.
func TestSetupCommandThroughTheContract(t *testing.T) {
	_, runnerBin := extensionBinaries(t)
	e := newExtEnv(t)
	cfgDir := filepath.Dir(e.root)
	placeSetup(t, cfgDir)
	e.install(runner.Manifest(), runnerBin)
	plain := runner.Manifest()
	plain.Name = "plain"
	plain.Provides.Executors[0].Name, plain.Provides.Executors[0].Controls.InteractiveLaunch = "plain", false
	plain.Provides.Checks = nil
	e.install(plain, runnerBin)
	state := filepath.Join(t.TempDir(), "state")
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	launch, err := bootstrap.SetupCommand(bootstrap.SetupOptions{Agent: "runner", ConfigPath: filepath.Join(cfgDir, "config.json"), StateDir: state, Cwd: cfgDir, Bin: "/opt/bin/open-conduit", Binary: sh,
		Environ: []string{"PATH=/usr/bin:/bin", "OS_TOKEN=leak"}})
	if err != nil {
		t.Fatal(err)
	}
	cmd := launch.Cmd
	book := filepath.Join(state, "playbooks", "setup", "playbook.md")
	if launch.Executor != "runner" || cmd.Args[0] != sh || cmd.Args[len(cmd.Args)-1] != book {
		t.Fatalf("launch: %+v %q", launch, cmd.Args)
	}
	if text, err := os.ReadFile(book); err != nil || !strings.Contains(string(text), "/opt/bin/open-conduit init") {
		t.Fatalf("playbook: %v", err)
	}
	env := strings.Join(cmd.Env, "\n")
	if strings.Contains(env, "OS_TOKEN") || !strings.Contains(env, "RUNNER_PLAYBOOK="+book) || !strings.Contains(env, "OPEN_CONDUIT_CONFIG="+filepath.Join(cfgDir, "config.json")) {
		t.Fatalf("env: %s", env)
	}
	_, err = bootstrap.SetupCommand(bootstrap.SetupOptions{Agent: "plain", ConfigPath: filepath.Join(cfgDir, "config.json"), StateDir: state, Binary: sh})
	if err == nil || !strings.Contains(err.Error(), "no setup agent \"plain\"") || !strings.Contains(err.Error(), "runner") {
		t.Fatalf("an executor without the control: %v", err)
	}
}
