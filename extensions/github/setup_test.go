package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
)

// host is a minimal non-interactive setup host.
type host struct{ cwd string }

func (h host) Printf(string, ...any)                                {}
func (h host) Prompt(string, extension.Prompt) (string, error)      { return "", extension.ErrSetupNoInput }
func (h host) Choose(string, []string) (int, error)                 { return -1, extension.ErrSetupNoInput }
func (h host) OpenURL(string) error                                 { return nil }
func (h host) StoreSecret(name, _ string) (string, error)           { return "keyring:" + name, nil }
func (h host) LookPath(string) (string, bool)                       { return "", false }
func (h host) Run(context.Context, string, string, ...string) error { return errors.New("no commands") }
func (h host) Config() []byte                                       { return nil }
func (h host) Cwd() string                                          { return h.cwd }
func (h host) StateDir() string                                     { return h.cwd }
func (h host) DryRun() bool                                         { return true }

type scopeShape struct {
	ID       string           `json:"id"`
	Bindings []map[string]any `json:"bindings"`
	Routes   []map[string]any `json:"routes"`
}

func TestGitHubScopeConfig(t *testing.T) {
	ws := gh.GitHubScope{Repo: "acme/web", Scope: "web", Connection: "github", Token: "cmd:gh auth token", Checkout: "/src/web", Holds: true}
	r, err := ws.Result()
	if err != nil {
		t.Fatal(err)
	}
	var s scopeShape
	if err = json.Unmarshal(r.Scope, &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Bindings) != 2 || s.Bindings[0]["resource"] == nil || len(s.Routes) != 2 || s.Routes[0]["handler"] != "github-hold" {
		t.Fatalf("scope: %+v", s)
	}
	if !strings.Contains(string(r.Scope), `"@`+gh.ToolsetWorkspace+`"`) {
		t.Fatalf("a workspace binding is not granted the workspace toolset: %s", r.Scope)
	}
	if s.Bindings[0]["config"].(map[string]any)["playbook"] != gh.Playbook {
		t.Fatalf("the agent binding names no playbook: %+v", s.Bindings[0])
	}
	if len(r.Connections) != 1 || !strings.Contains(string(r.Connections[0]), `"cmd:gh auth token"`) {
		t.Fatalf("connection: %s", r.Connections)
	}
	free := gh.GitHubScope{Repo: "acme/support", Scope: "support", Connection: "github", Token: "env:GH"}
	if r, err = free.Result(); err != nil {
		t.Fatal(err)
	}
	s = scopeShape{}
	if err = json.Unmarshal(r.Scope, &s); err != nil {
		t.Fatal(err)
	}
	if b := s.Bindings[0]; b["resource"] != nil || b["requires"].(map[string]any)["workspace"] != false {
		t.Fatalf("workspace-free binding: %+v", b)
	}
	if strings.Contains(string(r.Scope), `"@`+gh.ToolsetWorkspace+`"`) {
		t.Fatalf("a workspace-free binding is granted the workspace toolset: %s", r.Scope)
	}
	if !strings.Contains(strings.Join(r.Summary, "\n"), "workspace-free") {
		t.Fatalf("summary: %v", r.Summary)
	}
	// Next says what the daemon will start, and what the agent can reach,
	// before the step that starts it; then the quick start's steps in order.
	inOrder(t, r.Next, "every open issue opened by the repository's owner, members or collaborators", "--require LABEL --force", "serve --dry-run", "no sandbox",
		"service install", "doctor --check-secrets", "claim support#N", "tui", "scopes reconcile support", "backlog, human or milestone")
	// --require LABEL picks up only the issues labelled with it.
	opt := gh.GitHubScope{Repo: "acme/support", Scope: "support", Connection: "github", Token: "env:GH", Require: "agent"}
	if r, err = opt.Result(); err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Extensions []struct {
			Config json.RawMessage `json:"config"`
		} `json:"extensions"`
	}
	if err = json.Unmarshal(r.Scope, &cfg); err != nil || len(cfg.Extensions) != 1 {
		t.Fatalf("scope %s: %v", r.Scope, err)
	}
	settings, err := gh.ParseExtension(cfg.Extensions[0].Config, nil)
	if err != nil || len(settings.Labels.Require) != 1 || settings.Labels.Require[0] != "agent" {
		t.Fatalf("require: %+v %v", settings.Labels, err)
	}
	inOrder(t, r.Next, "every open issue labelled agent opened by", "no sandbox", "service install", "claim support#N", "An issue you label agent is seen")
	if strings.Contains(strings.Join(r.Next, "\n"), "--require") {
		t.Fatalf("next suggests --require to a scope that has it: %v", r.Next)
	}
}

// inOrder fails unless lines say each of wants, in that order.
func inOrder(t *testing.T, lines []string, wants ...string) {
	t.Helper()
	text := strings.Join(lines, "\n")
	rest := text
	for _, want := range wants {
		_, after, ok := strings.Cut(rest, want)
		if !ok {
			t.Fatalf("lacks %q, or has it out of order:\n%s", want, text)
		}
		rest = after
	}
}

func TestGitHubSetupFlags(t *testing.T) {
	setup := gh.Setup{}
	if setup.SetupInfo().Type != "github" {
		t.Fatal(setup.SetupInfo())
	}
	h := host{cwd: t.TempDir()}
	for _, args := range [][]string{{"--token", "ghp_literal"}, {"--repo", "acme/web", "--token", "ghp_literal"}, {"--repo", "acme/web", "--scope", "Bad"}, {"--repo", "acme/web", "extra"}, {"--repo", "acme/web", "--executor", "aider"}} {
		if _, err := setup.Setup(context.Background(), h, args); !errors.Is(err, extension.ErrSetupUsage) {
			t.Errorf("%v: %v", args, err)
		}
	}
	r, err := setup.Setup(context.Background(), h, []string{"--repo", "acme/My.Repo", "--no-workspace", "--holds"})
	if err != nil {
		t.Fatal(err)
	}
	var s scopeShape
	if err = json.Unmarshal(r.Scope, &s); err != nil || s.ID != "my-repo" || len(s.Routes) != 2 || s.Bindings[0]["executor"] != "claude-code" {
		t.Fatalf("%v %s", err, r.Scope)
	}
	// --executor: the same binding on another agent's executor, its
	// playbook from the host's directory, so nothing else changes.
	for _, executor := range []string{"codex", "antigravity"} {
		if r, err = setup.Setup(context.Background(), h, []string{"--repo", "acme/web", "--no-workspace", "--executor", executor}); err != nil {
			t.Fatal(err)
		}
		s = scopeShape{}
		if err = json.Unmarshal(r.Scope, &s); err != nil || s.Bindings[0]["executor"] != executor || s.Bindings[0]["config"].(map[string]any)["playbook"] != gh.Playbook {
			t.Fatalf("%v %s", err, r.Scope)
		}
		if !strings.Contains(strings.Join(r.Summary, "\n"), "agent      "+executor) {
			t.Fatalf("summary: %v", r.Summary)
		}
	}
}

// TestGitHubSetupBroker: --broker writes a connection whose App calls go to
// the operator's broker, signed with the daemon's own key, and git works
// as the App's bot; the three flags go together and never with --token
// (#742).
func TestGitHubSetupBroker(t *testing.T) {
	setup := gh.Setup{}
	h := host{cwd: t.TempDir()}
	base := []string{"--repo", "acme/web", "--no-workspace"}
	for _, extra := range [][]string{
		{"--broker", "https://broker.example"},
		{"--broker", "https://broker.example", "--broker-id", "team-a"},
		{"--broker", "https://broker.example", "--broker-id", "team-a", "--broker-key", "-----BEGIN RSA PRIVATE KEY-----"},
		{"--broker", "https://broker.example", "--broker-id", "team-a", "--broker-key", "keyring:oc", "--token", "env:GH"},
		{"--broker", "ftp://broker.example", "--broker-id", "team-a", "--broker-key", "keyring:oc"},
		{"--broker", "https://broker.example", "--broker-id", "team a", "--broker-key", "keyring:oc"},
	} {
		if _, err := setup.Setup(context.Background(), h, append(append([]string{}, base...), extra...)); !errors.Is(err, extension.ErrSetupUsage) {
			t.Errorf("%v: %v, want a usage error", extra, err)
		}
	}
	r, err := setup.Setup(context.Background(), h, append(base, "--broker", "https://broker.example/", "--broker-id", "team-a", "--broker-key", "keyring:oc-broker"))
	if err != nil {
		t.Fatal(err)
	}
	var conn struct {
		Config     json.RawMessage   `json:"config"`
		SecretRefs map[string]string `json:"secret_refs"`
	}
	if len(r.Connections) != 1 || json.Unmarshal(r.Connections[0], &conn) != nil {
		t.Fatalf("connections: %s", r.Connections)
	}
	cfg, err := gh.ParseConnection(conn.Config)
	if err != nil || cfg.Auth != "app" || cfg.AppID != "team-a" || cfg.AppAPIURL != "https://broker.example" || cfg.Git != gh.GitBot {
		t.Fatalf("connection config %+v %v", cfg, err)
	}
	if len(conn.SecretRefs) != 1 || conn.SecretRefs[gh.SecretAppPrivateKey] != "keyring:oc-broker" {
		t.Fatalf("secret refs %v", conn.SecretRefs)
	}
	if summary := strings.Join(r.Summary, "\n"); !strings.Contains(summary, "App team-a via broker https://broker.example") || strings.Contains(summary, "oc-broker") {
		t.Fatalf("summary: %s", summary)
	}
}
