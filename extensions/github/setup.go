package github

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
)

// Setup (03-05, moved behind the generic extension.Setup hook in 04-02):
// `open-conduit init github` adds one scope for a repository. It detects the
// origin remote and adds an optional git work resource, the agent binding with
// the GitHub tools, the github route and, with --holds, the github-hold binding
// and route.

// AgentOperations are what an agent binding is granted for a GitHub scope:
// the author toolset, so the scope gets every operation a later release
// adds to the role. HoldOperations are the github-hold binding's.
// WorkspaceOperations are added for a binding with a git workspace: git
// itself needs them, through the git transport a connection with git "bot"
// installs, so the owner never has to know to grant them.
var (
	AgentOperations     = []string{"@" + ToolsetAuthor}
	HoldOperations      = []string{"@" + ToolsetHold}
	WorkspaceOperations = []string{"@" + ToolsetWorkspace}
)

// Playbook is the skill the agent binding `init github` writes starts its
// turns on: working a GitHub issue.
const Playbook = "work-issue"

var (
	remotePattern = regexp.MustCompile(`github\.com[:/]([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(?:\.git)?/?$`)
	// RefPattern is a secret reference (never a secret value).
	RefPattern = regexp.MustCompile(`^(stored:[a-z][a-z0-9_-]{0,62}|keyring:[a-z][a-z0-9_-]{0,62}|file:[a-z][a-z0-9_-]{0,62}|env:[A-Za-z_][A-Za-z0-9_]*|cmd:[^\r\n]+)$`)
)

// GitHubRepo reads a checkout's GitHub repository from its origin remote
// ok is false when there is none.
func GitHubRepo(dir string) (string, bool) {
	out, err := exec.Command("git", "-C", dir, "remote", "get-url", "origin").Output()
	if err != nil {
		return "", false
	}
	m := remotePattern.FindStringSubmatch(strings.TrimSpace(string(out)))
	if m == nil {
		return "", false
	}
	return m[1], true
}

// ScopeID derives a scope id from a repository name.
func ScopeID(repo string) string {
	name := strings.ToLower(repo[strings.LastIndex(repo, "/")+1:])
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	id := strings.Trim(b.String(), "-")
	if id == "" || id[0] < 'a' || id[0] > 'z' {
		id = "repo-" + id
	}
	if len(id) > 63 {
		id = id[:63]
	}
	return id
}

// GitHubScope is what `init github` adds for one repository.
type GitHubScope struct {
	Repo, Scope, Connection, Token string
	// Executor is the agent binding's executor, one of AgentExecutors:
	// claude-code (the default), codex or antigravity.
	Executor string
	Checkout string // empty: workspace-free scope
	Holds    bool
	// Require is the labels.require label: only issues carrying it are
	// picked up (empty: every admitted issue).
	Require string
	// Broker, BrokerID and BrokerKey make the connection a brokered App
	// instead of a token: its App calls go to the broker at Broker
	// (app_api_url), which knows the daemon as BrokerID (app_id) and has
	// registered the key the reference BrokerKey resolves to. Git works as
	// the App's bot.
	Broker, BrokerID, BrokerKey string
}

func obj(kv ...any) map[string]any {
	m := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}
	return m
}

// ScopeConfig is the scope JSON for g: an agent binding on claude-code (or
// g.Executor) with
// the GitHub tools, a git work resource when a checkout is given, and
// optionally the hold route and binding.
func (g GitHubScope) ScopeConfig() map[string]any {
	ops := append([]string{}, AgentOperations...)
	if g.Checkout != "" {
		ops = append(ops, WorkspaceOperations...)
	}
	authOps := append([]string{"emit"}, ops...)
	requires := obj("toolbelt", "mcp", "inject", true, "resume", true, "workspace", g.Checkout != "")
	agent := obj("name", "agent", "executor", g.executor(), "connection", g.Connection, "requires", requires,
		"operations", ops, "secret_names", []string{},
		"config", obj("playbook", Playbook))
	if g.Checkout != "" {
		agent["config"] = obj("playbook", Playbook, "branch", "agent/issue-{number}")
		agent["resource"] = obj("provider", "git", "config", obj("checkout", g.Checkout, "mode", "work"))
	}
	bindings := []any{agent}
	routes := []any{}
	if g.Holds {
		authOps = append(authOps, HoldOperations...)
		bindings = append(bindings, obj("name", "hold", "executor", HoldExecutor, "connection", g.Connection,
			"requires", obj("toolbelt", "sdk"), "operations", HoldOperations, "secret_names", []string{}, "config", obj()))
		routes = append(routes, obj("name", "held", "handler", HoldHandler, "binding", "hold", "active_policy", "queue", "config", obj()))
	}
	routes = append(routes, obj("name", "issues", "handler", Type, "binding", "agent", "active_policy", "inject", "config", obj()))
	host := "github.com"
	entry := obj("namespace", "github/"+host+"/"+g.Repo, "scope", g.Scope, "repo", g.Repo)
	if g.Require != "" {
		entry["labels"] = obj("require", []string{g.Require})
	}
	return obj("id", g.Scope, "name", g.Repo,
		"authorization", obj("connections", []string{g.Connection}, "read_scopes", []string{}, "operations", authOps),
		"bindings", bindings, "routes", routes,
		"extensions", []any{obj("name", g.Scope, "type", Type, "connection", g.Connection, "secret_names", []string{},
			"config", entry)},
		"secret_refs", obj())
}

// executor is the agent binding's executor (claude-code by default).
func (g GitHubScope) executor() string {
	if g.Executor == "" {
		return AgentExecutors[0]
	}
	return g.Executor
}

// ConnectionConfig is the connection JSON g adds when none with its id exists.
func (g GitHubScope) ConnectionConfig() map[string]any {
	if g.Broker != "" {
		return obj("id", g.Connection, "type", Type,
			"config", obj("auth", "app", "app_id", g.BrokerID, "app_api_url", g.Broker, "git", GitBot),
			"secret_refs", obj(SecretAppPrivateKey, g.BrokerKey))
	}
	return obj("id", g.Connection, "type", Type, "config", obj(), "secret_refs", obj(SecretToken, g.Token))
}

// credential is the summary's account of the connection's sign-in.
func (g GitHubScope) credential() string {
	if g.Broker != "" {
		scheme, _, _ := strings.Cut(g.BrokerKey, ":")
		return fmt.Sprintf("credential %s connection, App %s via broker %s, key %s:… (git works as the App's bot)", g.Connection, g.BrokerID, g.Broker, scheme)
	}
	scheme, _, _ := strings.Cut(g.Token, ":")
	return fmt.Sprintf("credential %s connection, token %s:…", g.Connection, scheme)
}

// Result is the setup result for g.
func (g GitHubScope) Result() (extension.SetupResult, error) {
	conn, err := json.Marshal(g.ConnectionConfig())
	if err != nil {
		return extension.SetupResult{}, err
	}
	scope, err := json.Marshal(g.ScopeConfig())
	if err != nil {
		return extension.SetupResult{}, err
	}
	workspace := "none (workspace-free; turns run in a private directory)"
	if g.Checkout != "" {
		workspace = g.Checkout + " (a worktree per issue)"
	}
	return extension.SetupResult{
		Connections: []json.RawMessage{conn},
		Scope:       scope,
		Summary: []string{"scope      " + g.Scope, "repository " + g.Repo,
			g.credential(),
			"workspace  " + workspace, fmt.Sprintf("holds      %t", g.Holds), "picks up   " + g.admitted(), "agent      " + g.executor()},
		Next: g.next(),
	}, nil
}

// next is the way from a saved scope to an agent working one issue the
// owner chose: the same steps, in the same order, as the quick start and the
// README's "Get going". What the daemon does on its own comes before the
// step that starts it.
func (g GitHubScope) next() []string {
	lines := []string{"Once the daemon runs, it starts an agent on " + g.admitted() + "."}
	pick := "An issue you label " + g.Require
	if g.Require == "" {
		lines = append(lines, "To start with only the issues you label, rerun with --require LABEL --force. To see what it would start, run open-conduit serve --dry-run.")
		pick = "A new issue"
	}
	lines = append(lines, "The agent runs as you, with no sandbox: it can read, change and run whatever you can.", "")
	steps := [][2]string{
		{"service install", "run the daemon in the background"},
		{"doctor --check-secrets", "check the GitHub login, the checkout and the agent's CLI"},
		{"claim " + g.Scope + "#N", "start an agent on issue N now, whatever its labels"},
		{"tui", "watch it work"},
	}
	width := 0
	for _, step := range steps {
		width = max(width, len(step[0]))
	}
	for _, step := range steps {
		lines = append(lines, fmt.Sprintf("open-conduit %-*s  %s", width, step[0], step[1]))
	}
	return append(lines, "",
		pick+" is seen within about a minute, or at once after open-conduit scopes reconcile "+g.Scope+" (settings.webhooks makes that seconds).",
		"Nobody else's issues are picked up, and no PRs (the entry's admit.authors widens whose). Label an issue backlog, human or milestone to keep it back.")
}

// admitted names the issues the scope starts Work for.
func (g GitHubScope) admitted() string {
	which := "every open issue"
	if g.Require != "" {
		which = "every open issue labelled " + g.Require
	}
	return which + " opened by the repository's owner, members or collaborators"
}

// Setup is the GitHub extension's `init github`.
type Setup struct{}

func (Setup) SetupInfo() extension.SetupInfo {
	return extension.SetupInfo{Type: Type, Summary: "add a scope that works a GitHub repository's issues",
		Usage: setupSynopsis, Flags: extension.SetupFlags(new(setupFlags).set(), setupSynopsis)}
}

const setupSynopsis = "[--repo OWNER/NAME] [--require LABEL] [--checkout DIR | --no-workspace] [--executor claude-code|codex|antigravity] [--holds] [--scope ID] [--token REF | --broker URL --broker-id ID --broker-key REF] [--connection ID]"

// setupFlags are init github's flags as given.
type setupFlags struct {
	repo, require, checkout, executor, scope, token, broker, brokerID, brokerKey, connection string
	noWorkspace, holds                                                                       bool
}

// set is the FlagSet that reads f, with each flag's help.
func (f *setupFlags) set() *flag.FlagSet {
	fs := flag.NewFlagSet("init github", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&f.repo, "repo", "", "work the issues of `OWNER/NAME`; left out, of the GitHub checkout you run this in")
	fs.StringVar(&f.require, "require", "", "start an agent only on issues labelled `LABEL`, such as agent; left out, on every open issue the repository's owner, members or collaborators opened")
	fs.StringVar(&f.checkout, "checkout", "", "work each issue in a worktree of its own, made from your clone in `DIR`; left out, from the current directory when it is a clone of the repository")
	fs.BoolVar(&f.noWorkspace, "no-workspace", false, "use no clone: agents get the GitHub tools and an empty directory")
	fs.StringVar(&f.executor, "executor", AgentExecutors[0], "have `AGENT` do the work: claude-code, codex or antigravity")
	fs.BoolVar(&f.holds, "holds", false, "let an issue labelled scheduled wait for the time, pull request or issue it names before an agent starts on it")
	fs.StringVar(&f.scope, "scope", "", "the `ID` to give the scope this adds; left out, it is the repository's name")
	fs.StringVar(&f.token, "token", "", "where to read the GitHub token, never the token itself: a `REF` such as env:GITHUB_TOKEN or keyring:NAME; left out, it is the gh CLI's login")
	fs.StringVar(&f.broker, "broker", "", "sign in as a GitHub App whose key is held by the broker at `URL`, instead of with --token")
	fs.StringVar(&f.brokerID, "broker-id", "", "with --broker, the `ID` the broker knows this daemon by")
	fs.StringVar(&f.brokerKey, "broker-key", "", "with --broker, where to read the private key registered with it: a `REF`, as for --token")
	fs.StringVar(&f.connection, "connection", "", "the `ID` of the GitHub connection to add, or to use if the config has it; left out, it is github")
	return fs
}

func usage(msg string) error { return fmt.Errorf("%w: %s", extension.ErrSetupUsage, msg) }

func (Setup) Setup(_ context.Context, host extension.SetupHost, args []string) (extension.SetupResult, error) {
	var f setupFlags
	fs := f.set()
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		if errors.Is(err, flag.ErrHelp) {
			return extension.SetupResult{}, usage("init github " + setupSynopsis)
		}
		return extension.SetupResult{}, usage("invalid init github flags")
	}
	if !slices.Contains(AgentExecutors, f.executor) {
		return extension.SetupResult{}, usage("--executor is claude-code, codex or antigravity")
	}
	g := GitHubScope{Repo: f.repo, Scope: f.scope, Connection: f.connection, Token: f.token, Holds: f.holds, Require: strings.TrimSpace(f.require), Executor: f.executor,
		Broker: strings.TrimRight(f.broker, "/"), BrokerID: f.brokerID, BrokerKey: f.brokerKey}
	if len(g.Require) > 100 || strings.ContainsAny(g.Require, ",\r\n") {
		return extension.SetupResult{}, usage("--require takes one label name")
	}
	checkout := f.checkout
	if checkout != "" && !strings.HasPrefix(checkout, "/") {
		checkout = strings.TrimSuffix(host.Cwd(), "/") + "/" + checkout
	}
	if checkout == "" && !f.noWorkspace {
		// Found git: the current directory, when it is a GitHub checkout.
		if found, ok := GitHubRepo(host.Cwd()); ok && (g.Repo == "" || strings.EqualFold(found, g.Repo)) {
			checkout = host.Cwd()
			if g.Repo == "" {
				g.Repo = found
			}
		}
	} else if checkout != "" && g.Repo == "" {
		g.Repo, _ = GitHubRepo(checkout)
	}
	if f.noWorkspace {
		checkout = ""
	}
	g.Checkout = checkout
	if !repoPattern.MatchString(g.Repo) {
		return extension.SetupResult{}, usage("init github needs --repo OWNER/NAME (or run it in a GitHub checkout)")
	}
	if g.Scope == "" {
		g.Scope = ScopeID(g.Repo)
	}
	if g.Connection == "" {
		g.Connection = Type
	}
	if g.Broker != "" || g.BrokerID != "" || g.BrokerKey != "" {
		if err := g.checkBroker(); err != nil {
			return extension.SetupResult{}, err
		}
	} else if g.Token == "" {
		g.Token = "cmd:gh auth token"
	}
	if !idPattern.MatchString(g.Scope) || !idPattern.MatchString(g.Connection) {
		return extension.SetupResult{}, usage("--scope and --connection must match [a-z][a-z0-9_-]*")
	}
	if g.Broker == "" && !RefPattern.MatchString(g.Token) {
		return extension.SetupResult{}, usage("--token takes a reference (stored:NAME, keyring:NAME, file:NAME, env:VAR or cmd:COMMAND), never a token")
	}
	return g.Result()
}

// checkBroker checks the --broker flags: all three, no --token, and a
// connection the validator takes.
func (g GitHubScope) checkBroker() error {
	if g.Token != "" {
		return usage("--token and --broker are two ways to sign in: give one")
	}
	if g.Broker == "" || g.BrokerID == "" || g.BrokerKey == "" {
		return usage("a brokered App needs --broker URL, --broker-id ID and --broker-key REF")
	}
	if !RefPattern.MatchString(g.BrokerKey) {
		return usage("--broker-key takes a reference (stored:NAME, keyring:NAME, file:NAME, env:VAR or cmd:COMMAND), never a key")
	}
	data, err := json.Marshal(g.ConnectionConfig()["config"])
	if err != nil {
		return err
	}
	if _, err := ParseConnection(data); err != nil {
		return usage(strings.TrimPrefix(err.Error(), "github connection: "))
	}
	return nil
}
