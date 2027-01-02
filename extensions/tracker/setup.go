package tracker

import (
	"encoding/json"
	"flag"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
)

// Playbook is the tracker work-issue playbook skill (Claude Code plugin).
const Playbook = "work-tracker-issue"

// RefPattern is a secret reference (never a secret value).
var RefPattern = regexp.MustCompile(`^(stored:[a-z][a-z0-9_-]{0,62}|keyring:[a-z][a-z0-9_-]{0,62}|file:[a-z][a-z0-9_-]{0,62}|env:[A-Za-z_][A-Za-z0-9_]*|cmd:[^\r\n]+)$`)

// IDPattern is a config identifier (scope, connection).
var IDPattern = idPattern

// ScopeSpec is what a tracker setup adds: one scope working the entry's
// issues with an agent binding carrying the tracker's tools, an optional git
// work resource, the tracker route and the entry.
type ScopeSpec struct {
	Type, Scope, Name, Connection string
	// Executor is the agent binding's executor, one of AgentExecutors
	// (empty: the first).
	Executor string
	// ConnectionConfig is the connection's nonsecret config; Secrets maps
	// connection secret names to references.
	ConnectionConfig map[string]any
	Secrets          map[string]string
	// Entry is the tracker-specific entry config (namespace and scope are
	// filled in).
	Entry     map[string]any
	Namespace string
	// Checkout is a git checkout for a work resource ("" means workspace-free).
	Checkout string
	// CodeHost optionally adds a code host (GitHub or Bitbucket) to the
	// scope: its connection, entry, route and the agent's tools.
	CodeHost *CodeHost
	// Summary lines describe the choices.
	Summary []string
}

func obj(kv ...any) map[string]any {
	m := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}
	return m
}

// CodeHost is a code host entry a tracker setup adds beside the tracker.
type CodeHost struct {
	Type, Name, Connection string
	ConnectionConfig       map[string]any
	Secrets                map[string]string
	// Entry is the code host's entry config (scope is filled in).
	Entry      map[string]any
	Operations []string
	// WorkspaceOperations are granted besides when the agent has a git
	// workspace.
	WorkspaceOperations []string
}

// BitbucketOperations are the Bitbucket extension's tool operations (kept in
// step with extensions/bitbucket.Operations by an integration test; the
// tracker packages cannot import the code host).
var BitbucketOperations = []string{"bitbucket.context", "bitbucket.pr.list", "bitbucket.pr.view", "bitbucket.pr.create", "bitbucket.pr.comment", "bitbucket.pr.reply", "bitbucket.checks"}

// GitHubOperations and GitHubWorkspaceOperations are the GitHub extension's
// toolsets for Work tracked outside GitHub, and for its git (kept in step with
// extensions/github.ToolsetPulls and ToolsetWorkspace as BitbucketOperations
// are): a toolset brings the scope what a later release adds to it.
var (
	GitHubOperations          = []string{"@github.pulls"}
	GitHubWorkspaceOperations = []string{"@github.workspace"}
)

// AgentExecutors are the coding-agent executors an agent binding can name, the
// default first (kept in step with extensions/github.AgentExecutors as
// BitbucketOperations are).
var AgentExecutors = []string{"claude-code", "codex", "antigravity"}

// repoPattern is a repository as GitHub (owner/name) and Bitbucket
// (workspace/slug) name it.
var repoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// CodeHost is the code host the flags name for the scope whose tracker entry
// has the namespace trackerNS and reads keys, nil when they name none. refFor
// is the tracker's (Kind.RefFor).
func (f *SharedFlags) CodeHost(trackerNS string, keys []string, refFor func(key string) string) (*CodeHost, error) {
	switch {
	case f.GitHub != "" && f.Bitbucket != "":
		return nil, SetupUsage("--github and --bitbucket are two places for an issue's pull request: give one")
	case f.GitHub != "":
		return f.gitHub()
	case f.GitHubToken != "" || f.GitHubConnection != "":
		return nil, SetupUsage("--github-token and --github-connection go with --github OWNER/REPO")
	case f.Bitbucket != "":
		return f.bitbucket(trackerNS, keys, refFor("{key}"))
	}
	return nil, nil
}

// gitHub is the GitHub code host: an entry for the repository that leaves its
// issues alone. Its pull requests are the Work's that opened them, so it names
// no tracker. The namespace is the scope's own, since a scope that works the
// repository's issues (init github) has its plain one.
func (f *SharedFlags) gitHub() (*CodeHost, error) {
	if !repoPattern.MatchString(f.GitHub) {
		return nil, SetupUsage("--github takes OWNER/REPO")
	}
	h := &CodeHost{Type: "github", Name: "code", Connection: f.GitHubConnection, ConnectionConfig: map[string]any{}, Secrets: map[string]string{"token": f.GitHubToken},
		Entry:      map[string]any{"namespace": "github/github.com/" + f.GitHub + "/" + f.Scope, "repo": f.GitHub, "track_issues": false},
		Operations: GitHubOperations, WorkspaceOperations: GitHubWorkspaceOperations}
	if h.Connection == "" {
		h.Connection = "github"
	}
	if h.Secrets["token"] == "" {
		h.Secrets["token"] = "cmd:gh auth token"
	}
	if !RefPattern.MatchString(h.Secrets["token"]) {
		return nil, SetupUsage("--github-token takes a reference (stored:NAME, keyring:NAME, file:NAME, env:VAR or cmd:COMMAND), never a token")
	}
	if !IDPattern.MatchString(h.Connection) {
		return nil, SetupUsage("--github-connection must match [a-z][a-z0-9_-]*")
	}
	return h, nil
}

// bitbucket is the Bitbucket Cloud code host: its pull requests correlate with
// the tracker entry's issues by its key prefixes, and issueRef is how a pull
// request's body refers to one.
func (f *SharedFlags) bitbucket(trackerNS string, keys []string, issueRef string) (*CodeHost, error) {
	if !repoPattern.MatchString(f.Bitbucket) {
		return nil, SetupUsage("--bitbucket takes workspace/slug")
	}
	if f.BitbucketToken == "" || !RefPattern.MatchString(f.BitbucketToken) {
		return nil, SetupUsage("--bitbucket needs --bitbucket-token REF (stored:NAME, keyring:NAME, file:NAME, env:VAR or cmd:COMMAND)")
	}
	if f.BitbucketConnection != "" && !IDPattern.MatchString(f.BitbucketConnection) {
		return nil, SetupUsage("--bitbucket-connection must match [a-z][a-z0-9_-]*")
	}
	cfg := map[string]any{"username": f.BitbucketUsername}
	if f.BitbucketUsername == "" {
		cfg = map[string]any{"auth": "bearer"}
	}
	connection := f.BitbucketConnection
	if connection == "" {
		connection = "bitbucket"
	}
	return &CodeHost{Type: "bitbucket", Name: "code", Connection: connection, ConnectionConfig: cfg, Secrets: map[string]string{"token": f.BitbucketToken},
		Entry: map[string]any{"namespace": "bitbucket/" + strings.ToLower(f.Bitbucket), "repo": f.Bitbucket, "issue_ref": issueRef,
			"tracker": map[string]any{"namespace": trackerNS, "keys": keys}},
		Operations: BitbucketOperations}, nil
}

// executor is the agent binding's executor (claude-code by default).
func (g ScopeSpec) executor() string {
	if g.Executor == "" {
		return AgentExecutors[0]
	}
	return g.Executor
}

// ScopeConfig is the scope JSON.
func (g ScopeSpec) ScopeConfig() map[string]any {
	ops := AgentOperations(g.Type)
	connections := []string{g.Connection}
	if g.CodeHost != nil {
		ops = append(ops, g.CodeHost.Operations...)
		if g.Checkout != "" {
			ops = append(ops, g.CodeHost.WorkspaceOperations...)
		}
		connections = append(connections, g.CodeHost.Connection)
	}
	authOps := append([]string{"emit"}, ops...)
	requires := obj("toolbelt", "mcp", "inject", true, "resume", true, "workspace", g.Checkout != "")
	config := obj("playbook", Playbook, "args", "{key}")
	agent := obj("name", "agent", "executor", g.executor(), "connection", g.Connection, "requires", requires,
		"operations", ops, "secret_names", []string{},
		"config", config)
	if g.Checkout != "" {
		// The branch is the workspace's.
		config["branch"] = "agent/{key}"
		agent["resource"] = obj("provider", "git", "config", obj("checkout", g.Checkout, "mode", "work"))
	}
	entry := obj("namespace", g.Namespace, "scope", g.Scope)
	for k, v := range g.Entry {
		entry[k] = v
	}
	name := g.Name
	if name == "" {
		name = g.Scope
	}
	routes := []any{obj("name", "issues", "handler", g.Type, "binding", "agent", "active_policy", "inject", "config", obj())}
	extensions := []any{obj("name", g.Scope, "type", g.Type, "connection", g.Connection, "secret_names", []string{}, "config", entry)}
	if h := g.CodeHost; h != nil {
		code := obj("scope", g.Scope)
		for k, v := range h.Entry {
			code[k] = v
		}
		routes = append(routes, obj("name", "prs", "handler", h.Type, "binding", "agent", "active_policy", "inject", "config", obj()))
		extensions = append(extensions, obj("name", h.Name, "type", h.Type, "connection", h.Connection, "secret_names", []string{}, "config", code))
	}
	return obj("id", g.Scope, "name", name,
		"authorization", obj("connections", connections, "read_scopes", []string{}, "operations", authOps),
		"bindings", []any{agent}, "routes", routes, "extensions", extensions, "secret_refs", obj())
}

// Result is the setup result.
func (g ScopeSpec) Result() (extension.SetupResult, error) {
	cfg := g.ConnectionConfig
	if cfg == nil {
		cfg = obj()
	}
	refs := obj()
	for k, v := range g.Secrets {
		refs[k] = v
	}
	conn, err := json.Marshal(obj("id", g.Connection, "type", g.Type, "config", cfg, "secret_refs", refs))
	if err != nil {
		return extension.SetupResult{}, err
	}
	scope, err := json.Marshal(g.ScopeConfig())
	if err != nil {
		return extension.SetupResult{}, err
	}
	connections := []json.RawMessage{conn}
	if h := g.CodeHost; h != nil {
		hrefs := obj()
		for k, v := range h.Secrets {
			hrefs[k] = v
		}
		hc, err := json.Marshal(obj("id", h.Connection, "type", h.Type, "config", h.ConnectionConfig, "secret_refs", hrefs))
		if err != nil {
			return extension.SetupResult{}, err
		}
		connections = append(connections, hc)
	}
	workspace := "none (workspace-free; turns run in a private directory)"
	if g.Checkout != "" {
		workspace = g.Checkout + " (a worktree per issue)"
	}
	summary := append([]string{"scope      " + g.Scope, "namespace  " + g.Namespace}, g.Summary...)
	for name, ref := range g.Secrets {
		scheme, _, _ := strings.Cut(ref, ":")
		summary = append(summary, fmt.Sprintf("credential %s connection, %s %s:…", g.Connection, name, scheme))
	}
	summary = append(summary, "workspace  "+workspace)
	if h := g.CodeHost; h != nil {
		summary = append(summary, fmt.Sprintf("code host  %s %v (%s connection)", h.Type, h.Entry["repo"], h.Connection))
	}
	if x := g.executor(); x != AgentExecutors[0] {
		summary = append(summary, "agent      "+x)
	}
	return extension.SetupResult{
		Connections: connections,
		Scope:       scope,
		Summary:     summary,
		Next: []string{
			"open-conduit serve                 start the daemon (reconcile every 15 minutes; store settings.webhooks for webhooks)",
			"open-conduit doctor --check-secrets  check the credential privately and " + g.Type + " access",
			"open-conduit tui                   watch it work"},
	}, nil
}

// SharedFlags are the flags init linear and init jira share, as given.
type SharedFlags struct {
	Checkout, Executor, Scope, Token, Connection                      string
	GitHub, GitHubToken, GitHubConnection                             string
	Bitbucket, BitbucketUsername, BitbucketToken, BitbucketConnection string
	NoWorkspace                                                       bool
}

// Add defines f's flags on fs, with their help: connection is the default
// connection ID, service the tracker's name and scope what the scope's ID
// comes from.
func (f *SharedFlags) Add(fs *flag.FlagSet, connection, service, scope string) {
	fs.StringVar(&f.Checkout, "checkout", "", "work each issue in a worktree of its own, made from your clone in `DIR`")
	fs.BoolVar(&f.NoWorkspace, "no-workspace", false, "use no clone: agents get the tracker's tools and an empty directory, as they do without --checkout")
	fs.StringVar(&f.Executor, "executor", AgentExecutors[0], "have `AGENT` do the work: claude-code, codex or antigravity")
	fs.StringVar(&f.Scope, "scope", "", "the `ID` to give the scope this adds; left out, it is "+scope)
	fs.StringVar(&f.Token, "token", "", "where to read the "+service+" token, never the token itself: a `REF` such as env:NAME or keyring:NAME; left out, init asks for the token and stores it")
	fs.StringVar(&f.Connection, "connection", "", "the `ID` of the "+service+" connection to add, or to use if the config has it; left out, it is "+connection)
	fs.StringVar(&f.GitHub, "github", "", "have agents open pull requests on the GitHub repository `OWNER/REPO`; without it or --bitbucket they can't open any")
	fs.StringVar(&f.GitHubToken, "github-token", "", "with --github, where to read its token: a `REF`, as for --token; left out, it is the gh CLI's login")
	fs.StringVar(&f.GitHubConnection, "github-connection", "", "with --github, the `ID` of the GitHub connection to add, or to use if the config has it; left out, it is github")
	fs.StringVar(&f.Bitbucket, "bitbucket", "", "have agents open pull requests on the Bitbucket Cloud repository `WORKSPACE/SLUG` instead")
	fs.StringVar(&f.BitbucketUsername, "bitbucket-username", "", "with --bitbucket, the `EMAIL` of the account its API token belongs to; left out, the token is an access token")
	fs.StringVar(&f.BitbucketToken, "bitbucket-token", "", "with --bitbucket, where to read its token: a `REF`, as for --token")
	fs.StringVar(&f.BitbucketConnection, "bitbucket-connection", "", "with --bitbucket, the `ID` of its connection; left out, it is bitbucket")
}

// CheckExecutor refuses an --executor that isn't one of AgentExecutors. A setup
// calls it before it asks for anything, so a typo stores no token.
func (f *SharedFlags) CheckExecutor() error {
	if !slices.Contains(AgentExecutors, f.Executor) {
		return SetupUsage("--executor is claude-code, codex or antigravity")
	}
	return nil
}

// SetupUsage wraps an invalid-argument refusal for the host.
func SetupUsage(msg string) error { return fmt.Errorf("%w: %s", extension.ErrSetupUsage, msg) }
