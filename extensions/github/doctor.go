package github

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// The configuration checks: what the validator accepts but leaves GitHub
// work unable to proceed (github_capability), and bot pushes that would
// still use the operator's SSH key (git_bot). Both read only the host's
// view of the configuration and the machine, so doctor runs them without a
// daemon too.

// agentExecutor is the default executor whose bindings run the work-issue
// playbook; AgentExecutors are all that do.
const agentExecutor = "claude-code"

// AgentExecutors are the coding-agent executors an agent binding can name,
// the default first: Claude Code, the Codex CLI and the Antigravity CLI.
var AgentExecutors = []string{agentExecutor, "codex", "antigravity"}

// capabilityCheck reports, for each scope a GitHub entry claims issues for:
// no `github` route, an agent binding without the GitHub tools, scheduled
// issues with no hold route, and a hold route after the github route.
func capabilityCheck(_ context.Context, cfg protocol.CheckConfig) inproc.CheckResult {
	check := inproc.CheckResult{Name: "github_capability", Status: inproc.CheckOK, Code: "ok"}
	warn := func(code, item string) {
		if check.Status == inproc.CheckOK {
			check.Status, check.Code = inproc.CheckWarn, code
		}
		check.Items = append(check.Items, item)
	}
	info := func(item string) { check.Items = append(check.Items, item) }
	any := false
	for _, scope := range cfg.Scopes {
		id := scope.ID
		owns := false
		for _, x := range scope.Entries {
			if s, err := ParseExtension(x.Config, x.SecretNames); x.Type == Type && err == nil && s.Scope == id {
				owns = true
			}
		}
		if !owns {
			continue
		}
		any = true
		bindings := map[string]protocol.CheckBinding{}
		for _, b := range scope.Bindings {
			bindings[b.Name] = b
		}
		githubAt, holdAt := -1, -1
		for i, r := range scope.Routes {
			switch r.Handler {
			case Type:
				if githubAt < 0 {
					githubAt = i
				}
				b := bindings[r.Binding]
				if b.Toolbelt == extension.ToolbeltNone {
					warn("no_toolbelt", fmt.Sprintf("%s: route %s binds %s, whose executor has no toolbelt to report status", id, r.Name, r.Binding))
				}
				var missing []string
				for _, op := range []string{OpContext, "declare_outcome"} {
					if !slices.Contains(b.Operations, op) {
						missing = append(missing, op)
					}
				}
				if len(missing) > 0 && slices.Contains(AgentExecutors, b.Executor) {
					warn("agent_operations_missing", fmt.Sprintf("%s: binding %s lacks %s (the work-issue playbook needs them)", id, r.Binding, strings.Join(missing, ", ")))
				}
			case HoldHandler:
				if holdAt < 0 {
					holdAt = i
				}
				if bindings[r.Binding].Executor != HoldExecutor {
					warn("hold_binding", fmt.Sprintf("%s: route %s must bind a github-hold executor", id, r.Name))
				}
			}
		}
		switch {
		case githubAt < 0:
			warn("no_github_route", fmt.Sprintf("%s: no route uses handler github, so issues are never claimed", id))
		case holdAt < 0:
			info(fmt.Sprintf("%s: no github-hold route; issues labelled scheduled are not claimed", id))
		case holdAt > githubAt:
			warn("hold_route_order", fmt.Sprintf("%s: the github-hold route must come before the github route", id))
		default:
			info(fmt.Sprintf("%s: claims issues; scheduled issues are held", id))
		}
	}
	if !any {
		check.Status, check.Code = inproc.CheckInfo, "not_configured"
	}
	sort.Strings(check.Items)
	return check
}

// scpRemote is git's scp-like SSH syntax, [user@]host:path.
var scpRemote = regexp.MustCompile(`^(?:[^@/:]+@)?[^/:]+:`)

// sshRemote reports whether a remote URL is fetched and pushed over SSH,
// with the operator's own key rather than through the toolbelt.
func sshRemote(url string) bool {
	url = strings.TrimSpace(url)
	switch {
	case strings.HasPrefix(url, "ssh://"), strings.HasPrefix(url, "git+ssh://"), strings.HasPrefix(url, "ssh+git://"):
		return true
	case strings.Contains(url, "://"):
		return false
	}
	return scpRemote.MatchString(url)
}

// gitBotScope reports whether a scope's runs push and commit as a GitHub
// App: one of its GitHub entries is on a connection with git "bot".
func gitBotScope(cfg protocol.CheckConfig, scope protocol.CheckScope) bool {
	for _, x := range scope.Entries {
		if x.Type != Type {
			continue
		}
		for _, c := range cfg.Connections {
			if c.ID == x.Connection && c.Type == Type {
				if conn, err := ParseConnection(c.Config); err == nil && conn.Git == GitBot {
					return true
				}
			}
		}
	}
	return false
}

// gitWorkspace is the part of a `git` workspace's config the check reads.
type gitWorkspace struct {
	Checkout string `json:"checkout"`
	Remote   string `json:"remote"`
}

// gitBotCheck warns about every git workspace binding in a scope whose
// GitHub connection sets git "bot" when the binding isn't granted
// github.git.credential, the only sign-in git is left with, so every push
// is refused; or when the workspace's push remote is SSH: only HTTPS goes
// through the toolbelt's git transport, so its pushes would still use the
// operator's own SSH key. Relative checkouts resolve
// against cfg.Dir, the config file's directory.
//
// A binding that is to read and not push (readsOnly) is listed whatever its
// connection's git is, with a warning where its git couldn't be held to that
// (readOnlyGit). So is one with access.github whose git the host signs in and
// couldn't hold to what that lists.
func gitBotCheck(ctx context.Context, cfg protocol.CheckConfig) inproc.CheckResult {
	check := inproc.CheckResult{Name: "git_bot", Status: inproc.CheckOK, Code: "ok"}
	n := 0
	for _, scope := range cfg.Scopes {
		bot := gitBotScope(cfg, scope)
		for _, b := range scope.Bindings {
			if readsOnly(b.Operations) {
				n++
				item, code := readOnlyGit(ctx, cfg, scope, b)
				if code != "" {
					check.Status = inproc.CheckWarn
					if check.Code == "ok" || code == "not_read_only" {
						check.Code = code
					}
				}
				check.Items = append(check.Items, scope.ID+"/"+b.Name+": "+item)
				continue
			}
			if b.Access != nil && signsGitIn(b.Operations) {
				if _, why := gitSignsInAs(cfg, scope, b); why != "" {
					n++
					check.Status = inproc.CheckWarn
					if check.Code != "not_read_only" {
						check.Code = "access_not_held"
					}
					check.Items = append(check.Items, fmt.Sprintf("%s/%s: has access.github, but its runs don't start: %s", scope.ID, b.Name, why))
					continue
				}
			}
			if !bot || b.Resource == nil || b.Resource.Provider != "git" {
				continue
			}
			var res gitWorkspace
			if json.Unmarshal(b.Resource.Config, &res) != nil || res.Checkout == "" {
				continue
			}
			if res.Remote == "" {
				res.Remote = "origin"
			}
			n++
			name := scope.ID + "/" + b.Name
			if !slices.Contains(b.Operations, OpGitCredential) {
				// Every push fails: git's only helper is refused.
				check.Status = inproc.CheckWarn
				if check.Code != "not_read_only" && check.Code != "access_not_held" {
					check.Code = "git_credential_not_granted"
				}
				check.Items = append(check.Items, fmt.Sprintf("%s: not granted %s, so every push is refused; add it to the binding's operations and the scope's authorization.operations", name, OpGitCredential))
				continue
			}
			out, err := pushRemote(ctx, cfg, res)
			switch {
			case err != nil:
				check.Items = append(check.Items, fmt.Sprintf("%s: remote %s not readable", name, res.Remote))
			case sshRemote(out):
				if check.Code == "ok" {
					check.Code = "ssh_remote"
				}
				check.Status = inproc.CheckWarn
				check.Items = append(check.Items, fmt.Sprintf("%s: remote %s is SSH, so pushes use your own SSH key, not the bot; use its https:// URL", name, res.Remote))
			default:
				check.Items = append(check.Items, fmt.Sprintf("%s: pushes and commits as the GitHub App", name))
			}
		}
	}
	if n == 0 {
		check.Status, check.Code, check.Detail = inproc.CheckInfo, "not_configured", `no git workspace binding is in a scope whose GitHub connection sets git "bot"`
	}
	sort.Strings(check.Items)
	return check
}

// pushRemote is where a git workspace's checkout pushes to.
func pushRemote(ctx context.Context, cfg protocol.CheckConfig, res gitWorkspace) (string, error) {
	dir := res.Checkout
	if !filepath.IsAbs(dir) && cfg.Dir != "" {
		dir = filepath.Join(cfg.Dir, dir)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "remote", "get-url", "--push", res.Remote).Output()
	return strings.TrimSpace(string(out)), err
}

// gitSignsInAs are the connections the host signs b's git in on: its own
// `github` one, else each of the scope's entries'. why says why git wouldn't
// sign in with a token of a GitHub App's, which alone can be held to less than
// its owner has (Tools.RunEnvironment), or is "".
func gitSignsInAs(cfg protocol.CheckConfig, scope protocol.CheckScope, b protocol.CheckBinding) (uses []ConnectionConfig, why string) {
	conns := map[string]ConnectionConfig{}
	for _, c := range cfg.Connections {
		if conn, err := ParseConnection(c.Config); c.Type == Type && err == nil {
			conns[c.ID] = conn
		}
	}
	if own, ok := conns[b.Connection]; ok {
		uses = append(uses, own)
	} else {
		for _, x := range scope.Entries {
			if c, ok := conns[x.Connection]; ok && x.Type == Type {
				uses = append(uses, c)
			}
		}
	}
	switch {
	case len(uses) == 0:
		why = "it has no github connection to sign git in with; set the binding's connection"
	case slices.ContainsFunc(uses, func(c ConnectionConfig) bool { return c.Git != GitBot }):
		why = notReadOnly
	}
	return uses, why
}

// readOnlyGit says how b, which is granted github.git.read and not
// github.git.credential, reaches its repository, with a code when that isn't
// read-only: not_read_only when git wouldn't sign in with the token that can
// only read, whose runs are refused (Tools.RunEnvironment), and ssh_remote
// when its checkout's remote is an SSH address the host doesn't sign in to.
func readOnlyGit(ctx context.Context, cfg protocol.CheckConfig, scope protocol.CheckScope, b protocol.CheckBinding) (item, code string) {
	uses, why := gitSignsInAs(cfg, scope, b)
	if why != "" {
		return fmt.Sprintf("granted %s, but its runs don't start: %s", OpGitRead, why), "not_read_only"
	}
	var res gitWorkspace
	if b.Resource != nil && b.Resource.Provider == "git" && json.Unmarshal(b.Resource.Config, &res) == nil && res.Checkout != "" {
		if res.Remote == "" {
			res.Remote = "origin"
		}
		remote, err := pushRemote(ctx, cfg, res)
		if err != nil {
			return fmt.Sprintf("remote %s not readable", res.Remote), ""
		}
		if sshRemote(remote) {
			host, _, ok := extension.ParseGitSSHAddress(remote)
			if !ok || !slices.ContainsFunc(uses, func(c ConnectionConfig) bool { return strings.EqualFold(host, webHost(c.APIURL)) }) {
				return fmt.Sprintf("granted %s, but remote %s is an SSH address Open Conduit doesn't sign in to, so git uses your own SSH key, which may be able to push; use its https:// URL", OpGitRead, res.Remote), "ssh_remote"
			}
		}
	}
	return "reads as the GitHub App, with a token that can't push", ""
}

// accessCheck says, for each binding that can reach GitHub (it names a
// `github` connection or is granted a GitHub operation), which
// repositories its runs may use and where each comes from: an entry of its
// scope, or its own git resource on its `github` connection (granted.go).
// Those an entry's read_repos lists are named as read only, for a binding
// whose git signs in as the bot or that is granted an operation reading a
// repository without a checkout, where the entry's connection has an App: its
// scope's entries', and those of the entries elsewhere that register what its
// git resource grants (Tools.readLists).
// It warns about a binding whose git resource names a GitHub repository it
// can't use: one on another host than its connection's, or one with no
// `github` connection to act as and no entry registering it.
// A binding with access.github has what that lists and nothing else, and is
// warned about when its git resource clones a repository that isn't there.
func accessCheck(_ context.Context, cfg protocol.CheckConfig) inproc.CheckResult {
	check := inproc.CheckResult{Name: "github_access", Status: inproc.CheckOK, Code: "ok"}
	warn := func(code, item string) {
		if check.Status == inproc.CheckOK {
			check.Status, check.Code = inproc.CheckWarn, code
		}
		check.Items = append(check.Items, item)
	}
	hosts, bots, apps := map[string]string{}, map[string]bool{}, map[string]bool{}
	for _, c := range cfg.Connections {
		if c.Type != Type {
			continue
		}
		if conn, err := ParseConnection(c.Config); err == nil {
			hosts[c.ID], bots[c.ID], apps[c.ID] = webHost(conn.APIURL), conn.Git == GitBot, conn.Auth == "app" || conn.BotAppID != ""
		}
	}
	n := 0
	for _, scope := range cfg.Scopes {
		var entries []string
		for _, x := range scope.Entries {
			if s, err := ParseExtension(x.Config, x.SecretNames); x.Type == Type && err == nil && !slices.Contains(entries, s.Repo+" (entry "+x.Name+")") {
				entries = append(entries, s.Repo+" (entry "+x.Name+")")
			}
		}
		for _, b := range scope.Bindings {
			host, own := hosts[b.Connection]
			reaches := own || slices.ContainsFunc(b.Operations, func(op string) bool {
				return strings.HasPrefix(op, Type+".") || strings.HasPrefix(op, "@"+Type+".")
			})
			var resHost, resRepo string
			var cloned bool
			if b.Resource != nil {
				resHost, resRepo, cloned = ResourceRepository(b.Resource.Provider, b.Resource.Config)
			}
			if !reaches && !cloned && b.Access == nil {
				continue
			}
			name := scope.ID + "/" + b.Name
			if access, err := ParseAccess(b.Access); b.Access != nil && err == nil {
				n++
				granted := slices.Concat(b.Operations, b.OfferedOperations)
				if cloned && (resHost == "github.com" || slices.Contains(slices.Collect(maps.Values(hosts)), resHost)) && access.of(resRepo).gitOp(granted) == "" {
					warn("resource_not_allowed", fmt.Sprintf("%s: clones %s, but git may not use it: its access.github doesn't list it with %s or %s, one of which the binding is granted (a private repository won't clone)", name, resRepo, OpGitRead, OpGitCredential))
				}
				var repos []string
				for _, r := range access.Repos {
					repos = append(repos, r.Repo+" ("+strings.Join(r.Operations, ", ")+")")
					for _, op := range r.Operations {
						if !slices.Contains(granted, op) {
							warn("operation_not_granted", fmt.Sprintf("%s: its access.github allows %s in %s, but the binding isn't granted it, so its runs can't use it; add it to the binding's operations and the scope's authorization.operations", name, op, r.Repo))
						}
					}
				}
				if len(repos) == 0 {
					repos = []string{"no GitHub repository"}
				}
				sort.Strings(repos)
				check.Items = append(check.Items, name+": may use "+strings.Join(repos, ", ")+", and nothing else")
				continue
			}
			repos := slices.Clone(entries)
			registered := slices.ContainsFunc(entries, func(e string) bool { return strings.HasPrefix(strings.ToLower(e), strings.ToLower(resRepo)+" ") })
			granted := false
			switch {
			case !cloned || registered:
			case own && strings.EqualFold(host, resHost):
				granted = true
				repos = append(repos, resRepo+" (binding resource, as "+b.Connection+")")
			case own:
				warn("resource_other_host", fmt.Sprintf("%s: its git resource %s is on %s, but its connection %s reaches %s, so it gets no GitHub access to it", name, resRepo, resHost, b.Connection, host))
			case resHost == "github.com" || slices.Contains(slices.Collect(maps.Values(hosts)), resHost):
				warn("resource_no_connection", fmt.Sprintf("%s: clones %s but names no github connection and no entry registers it, so it gets no GitHub access to it (a private repository won't clone); set the binding's connection", name, resRepo))
			}
			if !reaches {
				continue
			}
			n++
			git := signsGitIn(b.Operations)
			reads := slices.ContainsFunc(b.Operations, func(op string) bool { return op == OpFileView || slices.Contains(repositoryOperations, op) })
			if git || reads {
				for _, in := range cfg.Scopes {
					for _, x := range in.Entries {
						s, err := ParseExtension(x.Config, x.SecretNames)
						if x.Type != Type || err != nil {
							continue
						}
						from := "entry " + x.Name
						switch {
						case in.ID == scope.ID && (git && (own && bots[b.Connection] || !own && bots[x.Connection]) || reads && apps[x.Connection]):
						case granted && x.Connection == b.Connection && strings.EqualFold(s.Repo, resRepo) && (git && bots[b.Connection] || reads && apps[b.Connection]):
							from += " in " + in.ID
						default:
							continue
						}
						for _, r := range s.ReadRepos {
							repos = append(repos, r+" (read only, "+from+")")
						}
					}
				}
			}
			if len(repos) == 0 {
				check.Items = append(check.Items, name+": may use no GitHub repository")
				continue
			}
			sort.Strings(repos)
			check.Items = append(check.Items, name+": may use "+strings.Join(repos, ", "))
		}
	}
	if n == 0 && check.Status == inproc.CheckOK {
		check.Status, check.Code = inproc.CheckInfo, "not_configured"
	}
	sort.Strings(check.Items)
	return check
}

// webHost is the web host of a GitHub API URL: github.com for
// api.github.com, else the URL's own host (an Enterprise server).
func webHost(api string) string {
	u, err := url.Parse(api)
	if err != nil {
		return ""
	}
	if u.Host == "api.github.com" {
		return "github.com"
	}
	return strings.ToLower(u.Hostname())
}
