package github

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

func TestSSHRemote(t *testing.T) {
	for url, want := range map[string]bool{
		"git@github.com:octo/widgets.git":         true,
		"github.com:octo/widgets.git":             true,
		"ssh://git@github.com/octo/widgets.git":   true,
		"git+ssh://github.com/octo/widgets.git":   true,
		"https://github.com/octo/widgets.git":     false,
		"https://x@github.com/octo/widgets.git\n": false,
		"/srv/git/widgets.git":                    false,
		"file:///srv/git/widgets.git":             false,
	} {
		if got := sshRemote(url); got != want {
			t.Errorf("%q: ssh %v, want %v", url, got, want)
		}
	}
}

// TestCapabilityCheck: for a scope a GitHub entry claims issues for, the
// check warns about a missing github route, a route binding an executor
// with no toolbelt, an agent binding without the GitHub tools, a hold
// route on the wrong executor or after the github route, and says nothing
// of scopes without an entry.
func TestCapabilityCheck(t *testing.T) {
	entry := protocol.CheckEntry{Name: "widgets", Type: Type, Config: json.RawMessage(`{"namespace":"github/w","scope":"eng","repo":"octo/widgets"}`)}
	agent := protocol.CheckBinding{Name: "agent", Executor: agentExecutor, Toolbelt: "mcp", Operations: []string{OpContext, "declare_outcome"}}
	hold := protocol.CheckBinding{Name: "hold", Executor: HoldExecutor, Toolbelt: "none"}
	holdRoute := protocol.CheckRoute{Name: "held", Handler: HoldHandler, Binding: "hold"}
	githubRoute := protocol.CheckRoute{Name: "issues", Handler: Type, Binding: "agent"}
	scope := func(routes []protocol.CheckRoute, bindings ...protocol.CheckBinding) protocol.CheckConfig {
		return protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "eng", Entries: []protocol.CheckEntry{entry}, Routes: routes, Bindings: bindings}}}
	}
	for _, tc := range []struct {
		name, status, code string
		cfg                protocol.CheckConfig
	}{
		{"no entry", inproc.CheckInfo, "not_configured", protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "eng", Routes: []protocol.CheckRoute{githubRoute}, Bindings: []protocol.CheckBinding{agent}}}}},
		{"held and claimed", inproc.CheckOK, "ok", scope([]protocol.CheckRoute{holdRoute, githubRoute}, agent, hold)},
		{"no github route", inproc.CheckWarn, "no_github_route", scope(nil, agent)},
		{"no toolbelt", inproc.CheckWarn, "no_toolbelt", scope([]protocol.CheckRoute{githubRoute}, protocol.CheckBinding{Name: "agent", Executor: "shell", Toolbelt: "none"})},
		{"operations missing", inproc.CheckWarn, "agent_operations_missing", scope([]protocol.CheckRoute{githubRoute}, protocol.CheckBinding{Name: "agent", Executor: agentExecutor, Toolbelt: "mcp"})},
		{"hold binding", inproc.CheckWarn, "hold_binding", scope([]protocol.CheckRoute{{Name: "held", Handler: HoldHandler, Binding: "agent"}, githubRoute}, agent)},
		{"hold after github", inproc.CheckWarn, "hold_route_order", scope([]protocol.CheckRoute{githubRoute, holdRoute}, agent, hold)},
	} {
		if c := capabilityCheck(context.Background(), tc.cfg); c.Name != "github_capability" || c.Status != tc.status || c.Code != tc.code {
			t.Errorf("%s: %+v", tc.name, c)
		}
	}
	if c := capabilityCheck(context.Background(), scope([]protocol.CheckRoute{githubRoute}, agent)); len(c.Items) != 1 || !strings.Contains(c.Items[0], "no github-hold route") {
		t.Errorf("no hold route: %+v", c)
	}
}

// TestGitBotCheck: doctor warns about a git workspace binding in a scope
// whose GitHub connection sets git "bot" when its checkout pushes over
// SSH, where the operator's own key would push, and says nothing of scopes
// that leave git as the owner's. A binding not granted github.git.credential
// is warned about too: git has no other helper, so every push is refused.
func TestGitBotCheck(t *testing.T) {
	root := t.TempDir()
	repo := func(name, url string) {
		dir := filepath.Join(root, name)
		_ = os.MkdirAll(dir, 0o700)
		for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", url}} {
			cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
			cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
	}
	repo("ssh", "git@github.com:octo/widgets.git")
	repo("https", "https://github.com/octo/widgets.git")
	binding := func(name, checkout string) protocol.CheckBinding {
		res, _ := json.Marshal(map[string]any{"checkout": checkout})
		return protocol.CheckBinding{Name: name, Executor: agentExecutor, Operations: []string{OpGitCredential}, Resource: &protocol.CheckResource{Provider: "git", Config: res}}
	}
	view := func(dir, git string, bs ...protocol.CheckBinding) protocol.CheckConfig {
		conn, _ := json.Marshal(map[string]any{"auth": "app", "app_id": "42", "git": git})
		return protocol.CheckConfig{Dir: dir, Connections: []protocol.CheckConnection{{ID: "gh", Type: Type, Config: conn}},
			Scopes: []protocol.CheckScope{{ID: "eng", Bindings: bs, Entries: []protocol.CheckEntry{{Name: "widgets", Type: Type, Connection: "gh"}}}}}
	}
	if c := gitBotCheck(context.Background(), protocol.CheckConfig{}); c.Name != "git_bot" || c.Code != "not_configured" {
		t.Errorf("no configuration: %+v", c)
	}
	if c := gitBotCheck(context.Background(), view(root, "owner", binding("mine", "ssh"))); c.Code != "not_configured" {
		t.Errorf("without git bot: %+v", c)
	}
	c := gitBotCheck(context.Background(), view(root, "bot", binding("ok", "https")))
	if c.Status != inproc.CheckOK || len(c.Items) != 1 || !strings.Contains(c.Items[0], "eng/ok") {
		t.Errorf("an https remote: %+v", c)
	}
	c = gitBotCheck(context.Background(), view("", "bot", binding("ok", "https"), binding("ssh", filepath.Join(root, "ssh"))))
	if c.Status != inproc.CheckWarn || c.Code != "ssh_remote" || !strings.Contains(strings.Join(c.Items, "\n"), "eng/ssh: remote origin is SSH") {
		t.Errorf("an SSH remote: %+v", c)
	}
	ungranted := binding("push", "https")
	ungranted.Operations = nil
	c = gitBotCheck(context.Background(), view(root, "bot", binding("ssh", "ssh"), ungranted))
	if c.Status != inproc.CheckWarn || c.Code != "git_credential_not_granted" || !strings.Contains(strings.Join(c.Items, "\n"), "eng/push: not granted github.git.credential") {
		t.Errorf("not granted github.git.credential: %+v", c)
	}
}

// TestAccessCheck: the check lists, for each binding that reaches GitHub,
// the repositories it may use and where each comes from (an entry, or its
// own git resource on its github connection), and warns about a git
// resource on GitHub the binding can't use: on another host than its
// connection's, or with no github connection and no entry for it (#1101).
func TestAccessCheck(t *testing.T) {
	git := func(url string) *protocol.CheckResource {
		return &protocol.CheckResource{Provider: "git", Config: json.RawMessage(`{"repository":"` + url + `","mode":"clone"}`)}
	}
	conns := []protocol.CheckConnection{
		{ID: "github", Type: Type, Config: json.RawMessage(`{"auth":"app","app_id":"42"}`)},
		{ID: "ghe", Type: Type, Config: json.RawMessage(`{"api_url":"https://ghe.example/api/v3","auth":"app","app_id":"42"}`)},
	}
	entry := protocol.CheckEntry{Name: "widgets", Type: Type, Config: json.RawMessage(`{"namespace":"github/w","scope":"eng","repo":"octo/widgets"}`)}
	cfg := protocol.CheckConfig{Connections: conns, Scopes: []protocol.CheckScope{
		{ID: "eng", Entries: []protocol.CheckEntry{entry}, Bindings: []protocol.CheckBinding{
			{Name: "agent", Operations: []string{OpContext}},
			{Name: "both", Connection: "github", Resource: git("https://github.com/octo/gadgets.git")},
		}},
		{ID: "chat", Bindings: []protocol.CheckBinding{
			{Name: "answerer", Connection: "github", Resource: git("https://github.com/octo/web.git")},
			{Name: "elsewhere", Connection: "ghe", Resource: git("https://github.com/octo/web.git")},
			{Name: "plain", Resource: git("https://gitlab.com/octo/web.git")},
		}},
	}}
	c := accessCheck(context.Background(), cfg)
	want := []string{
		"chat/answerer: may use octo/web (binding resource, as github)",
		"chat/elsewhere: its git resource octo/web is on github.com, but its connection ghe reaches ghe.example, so it gets no GitHub access to it",
		"chat/elsewhere: may use no GitHub repository",
		"eng/agent: may use octo/widgets (entry widgets)",
		"eng/both: may use octo/gadgets (binding resource, as github), octo/widgets (entry widgets)",
	}
	if c.Name != "github_access" || c.Status != inproc.CheckWarn || c.Code != "resource_other_host" || strings.Join(c.Items, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s %s %s:\n%s", c.Name, c.Status, c.Code, strings.Join(c.Items, "\n"))
	}
	// What an entry lists for reading, only for a binding whose git signs in as
	// the bot, on its own connection or else the entry's.
	reads := protocol.CheckEntry{Name: "widgets", Type: Type, Connection: "bot", Config: json.RawMessage(`{"namespace":"github/w","scope":"eng","repo":"octo/widgets","read_repos":["octo/shared"]}`)}
	bots := protocol.CheckConfig{Connections: append(conns, protocol.CheckConnection{ID: "bot", Type: Type, Config: json.RawMessage(`{"auth":"app","app_id":"42","git":"bot"}`)}), Scopes: []protocol.CheckScope{
		{ID: "eng", Entries: []protocol.CheckEntry{reads}, Bindings: []protocol.CheckBinding{
			{Name: "coder", Operations: []string{OpGitCredential}},
			{Name: "owner", Connection: "github", Operations: []string{OpGitCredential}},
			{Name: "ungranted", Operations: []string{OpContext}},
		}}}}
	if got, want := strings.Join(accessCheck(context.Background(), bots).Items, "\n"), "eng/coder: may use octo/shared (read only, entry widgets), octo/widgets (entry widgets)\neng/owner: may use octo/widgets (entry widgets)\neng/ungranted: may use octo/widgets (entry widgets)"; got != want {
		t.Fatalf("read_repos:\n%s", got)
	}
	// And for a binding elsewhere whose git resource grants the entry's
	// repository on its connection: not another repository, nor on another one.
	bots.Connections = append(bots.Connections, protocol.CheckConnection{ID: "bot2", Type: Type, Config: json.RawMessage(`{"auth":"app","app_id":"42","git":"bot"}`)})
	bots.Scopes = []protocol.CheckScope{{ID: "eng", Entries: []protocol.CheckEntry{reads}}, {ID: "chat", Bindings: []protocol.CheckBinding{
		{Name: "coder", Connection: "bot", Operations: []string{OpGitCredential}, Resource: git("https://github.com/octo/widgets.git")},
		{Name: "gadgets", Connection: "bot", Operations: []string{OpGitCredential}, Resource: git("https://github.com/octo/gadgets.git")},
		{Name: "other", Connection: "bot2", Operations: []string{OpGitCredential}, Resource: git("https://github.com/octo/widgets.git")},
	}}}
	if got, want := strings.Join(accessCheck(context.Background(), bots).Items, "\n"), "chat/coder: may use octo/shared (read only, entry widgets in eng), octo/widgets (binding resource, as bot)\nchat/gadgets: may use octo/gadgets (binding resource, as bot)\nchat/other: may use octo/widgets (binding resource, as bot2)"; got != want {
		t.Fatalf("read_repos of an entry elsewhere:\n%s", got)
	}
	// Nor does one need git's credential to read them, only an operation that
	// reads a repository without a checkout and an App on the entry's
	// connection, whatever its git and the binding's own connection.
	bots.Connections = []protocol.CheckConnection{{ID: "bot", Type: Type, Config: json.RawMessage(`{"auth":"app","app_id":"42"}`)}, {ID: "own", Type: Type, Config: json.RawMessage(`{}`)}}
	bots.Scopes = []protocol.CheckScope{{ID: "eng", Entries: []protocol.CheckEntry{reads}, Bindings: []protocol.CheckBinding{
		{Name: "reviewer", Connection: "own", Operations: []string{OpPRView, OpFileView}},
		{Name: "lister", Operations: []string{OpBranchList}},
		{Name: "commenter", Connection: "bot", Operations: []string{OpPRComment, OpGitCredential}},
	}}, {ID: "chat", Bindings: []protocol.CheckBinding{
		{Name: "asker", Connection: "bot", Operations: []string{OpFileView}, Resource: git("https://github.com/octo/widgets.git")},
	}}}
	if got, want := strings.Join(accessCheck(context.Background(), bots).Items, "\n"), "chat/asker: may use octo/shared (read only, entry widgets in eng), octo/widgets (binding resource, as bot)\neng/commenter: may use octo/widgets (entry widgets)\neng/lister: may use octo/shared (read only, entry widgets), octo/widgets (entry widgets)\neng/reviewer: may use octo/shared (read only, entry widgets), octo/widgets (entry widgets)"; got != want {
		t.Fatalf("read_repos without git:\n%s", got)
	}
	bots.Connections[0].Config = json.RawMessage(`{}`)
	if got := strings.Join(accessCheck(context.Background(), bots).Items, "\n"); strings.Contains(got, "octo/shared") {
		t.Fatalf("read_repos without an App:\n%s", got)
	}
	// A git resource on GitHub with no github connection to act as.
	cfg.Scopes = []protocol.CheckScope{{ID: "chat", Bindings: []protocol.CheckBinding{{Name: "cloner", Resource: git("git@github.com:octo/web.git")}}}}
	if c := accessCheck(context.Background(), cfg); c.Code != "resource_no_connection" || len(c.Items) != 1 || !strings.Contains(c.Items[0], "chat/cloner: clones octo/web") {
		t.Fatalf("no connection: %+v", c)
	}
	// Nothing reaches GitHub.
	cfg.Scopes = []protocol.CheckScope{{ID: "chat", Bindings: []protocol.CheckBinding{{Name: "plain", Resource: git("https://gitlab.com/octo/web.git")}}}}
	if c := accessCheck(context.Background(), cfg); c.Status != inproc.CheckInfo || c.Code != "not_configured" || len(c.Items) != 0 {
		t.Fatalf("no GitHub binding: %+v", c)
	}
}

// TestReadOnlyGitCheck: doctor says of a binding granted github.git.read
// whether its git is held to reading, whatever its connection's git: not
// without git "bot", where a token or the operator's login could push, nor with
// no github connection at all, nor over an SSH address the host doesn't sign
// in to. One granted github.git.credential as well pushes, and is checked as
// before.
func TestReadOnlyGitCheck(t *testing.T) {
	dir := t.TempDir()
	for name, url := range map[string]string{"https": "https://github.com/octo/widgets.git", "ssh": "git@github.com:octo/widgets.git", "alias": "git@work:octo/widgets.git"} {
		for _, args := range [][]string{{"init", "-q", filepath.Join(dir, name)}, {"-C", filepath.Join(dir, name), "remote", "add", "origin", url}} {
			cmd := exec.Command("git", args...)
			cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
	}
	conns := []protocol.CheckConnection{
		{ID: "bot", Type: Type, Config: json.RawMessage(`{"auth":"app","app_id":"42","git":"bot"}`)},
		{ID: "app", Type: Type, Config: json.RawMessage(`{"auth":"app","app_id":"42"}`)},
		{ID: "token", Type: Type, Config: json.RawMessage(`{"auth":"token"}`)},
	}
	for _, c := range []struct {
		name, entry, own, checkout string
		more                       []string
		status, code, item         string
	}{
		{"the entry's App", "bot", "", "https", nil, inproc.CheckOK, "ok", "with a token that can't push"},
		{"no workspace", "bot", "", "", nil, inproc.CheckOK, "ok", "with a token that can't push"},
		{"its own App", "token", "bot", "https", nil, inproc.CheckOK, "ok", "with a token that can't push"},
		{"GitHub over SSH", "bot", "", "ssh", nil, inproc.CheckOK, "ok", "with a token that can't push"},
		{"another SSH host", "bot", "", "alias", nil, inproc.CheckWarn, "ssh_remote", "your own SSH key, which may be able to push"},
		{"a personal token", "token", "", "https", nil, inproc.CheckWarn, "not_read_only", "its runs don't start"},
		{"its own personal token", "bot", "token", "https", nil, inproc.CheckWarn, "not_read_only", "its runs don't start"},
		{"an App, git the owner's", "app", "", "", nil, inproc.CheckWarn, "not_read_only", "its runs don't start"},
		{"no connection", "", "", "", nil, inproc.CheckWarn, "not_read_only", "no github connection"},
		{"granted both", "bot", "", "https", []string{OpGitCredential}, inproc.CheckOK, "ok", "pushes and commits as the GitHub App"},
	} {
		b := protocol.CheckBinding{Name: "reader", Connection: c.own, Operations: append([]string{OpGitRead}, c.more...)}
		if c.checkout != "" {
			b.Resource = &protocol.CheckResource{Provider: "git", Config: json.RawMessage(`{"checkout":"` + c.checkout + `"}`)}
		}
		scope := protocol.CheckScope{ID: "eng", Bindings: []protocol.CheckBinding{b}}
		if c.entry != "" {
			scope.Entries = []protocol.CheckEntry{{Name: "widgets", Type: Type, Connection: c.entry}}
		}
		got := gitBotCheck(context.Background(), protocol.CheckConfig{Dir: dir, Connections: conns, Scopes: []protocol.CheckScope{scope}})
		if got.Status != c.status || got.Code != c.code || len(got.Items) != 1 || !strings.HasPrefix(got.Items[0], "eng/reader: ") || !strings.Contains(got.Items[0], c.item) {
			t.Errorf("%s: %+v, want %s %s and %q", c.name, got, c.status, c.code, c.item)
		}
	}
}

// TestAccessCheckAccess: a binding with access.github is shown what that allows
// and nothing its scope has, and is warned about an operation it isn't granted,
// a git resource git may not use, and git the host couldn't hold to the list.
func TestAccessCheckAccess(t *testing.T) {
	cfg := func(access, repository, connection string, ops ...string) protocol.CheckConfig {
		return protocol.CheckConfig{Connections: []protocol.CheckConnection{{ID: "bot", Type: Type, Config: json.RawMessage(`{"auth":"app","app_id":"42","git":"bot"}`)}, {ID: "token", Type: Type, Config: json.RawMessage(`{"auth":"token"}`)}},
			Scopes: []protocol.CheckScope{{ID: "eng", Entries: []protocol.CheckEntry{{Name: "widgets", Type: Type, Connection: connection, Config: json.RawMessage(`{"namespace":"github/w","scope":"eng","repo":"octo/widgets","read_repos":["octo/shared"]}`)}},
				Bindings: []protocol.CheckBinding{{Name: "coder", Connection: connection, Operations: ops, Access: json.RawMessage(access), Resource: &protocol.CheckResource{Provider: "git", Config: json.RawMessage(`{"repository":"https://github.com/` + repository + `.git"}`)}}}}}}
	}
	const reads = `{"repos":[{"repo":"octo/web","operations":["github.git.read"]}]}`
	for _, c := range []struct {
		name, code, item string
		cfg              protocol.CheckConfig
	}{
		{"held", "ok", "eng/coder: may use octo/web (github.git.read), and nothing else", cfg(reads, "octo/web", "bot", OpGitRead)},
		{"none", "ok", "eng/coder: may use no GitHub repository, and nothing else", cfg(`{"repos":[]}`, "other", "bot", OpGitRead)},
		{"not granted", "operation_not_granted", "allows github.git.read in octo/web, but the binding isn't granted it", cfg(reads, "octo/other.x/y", "bot", OpPRView)},
		{"another clone", "resource_not_allowed", "clones octo/widgets, but git may not use it", cfg(reads, "octo/widgets", "bot", OpGitRead)},
	} {
		got := accessCheck(context.Background(), c.cfg)
		if items := strings.Join(got.Items, "\n"); got.Code != c.code || !strings.Contains(items, c.item) || strings.Contains(items, "octo/shared") {
			t.Errorf("%s: %s\n%s", c.name, got.Code, items)
		}
	}
	// What one of its grants adds is no operation its runs can't use.
	offered := cfg(reads, "octo/web", "bot", OpPRView)
	offered.Scopes[0].Bindings[0].OfferedOperations = []string{OpGitRead}
	if got := accessCheck(context.Background(), offered); got.Code != "ok" {
		t.Errorf("an operation a grant adds: %+v", got)
	}
	if got := gitBotCheck(context.Background(), cfg(reads, "octo/web", "token", OpGitRead, OpGitCredential)); got.Code != "access_not_held" || len(got.Items) != 1 || !strings.Contains(got.Items[0], "its runs don't start") {
		t.Errorf("a token's git: %+v", got)
	}
}

func TestParseAccess(t *testing.T) {
	for _, c := range []struct{ config, path, code string }{
		{`{"repos":[]}`, "", ""},
		{`{"repos":[{"repo":"acme/web","operations":["github.git.credential","github.pr.create"]},{"repo":"acme/shared","operations":["github.git.read"]}]}`, "", ""},
		{`{}`, "/repos", "missing_field"},
		{`{"repos":[{"repo":"web","operations":["github.git.read"]}]}`, "/repos/0/repo", "invalid_repo"},
		{`{"repos":[{"repo":"acme/web","operations":["github.git.read"]},{"repo":"Acme/Web","operations":["github.git.read"]}]}`, "/repos/1/repo", "duplicate_repo"},
		{`{"repos":[{"repo":"acme/web","operations":[]}]}`, "/repos/0/operations", "no_operations"},
		{`{"repos":[{"repo":"acme/web","operations":["github.git.read","@github.nobody"]}]}`, "/repos/0/operations/1", "unknown_operation"},
		{`{"repos":[{"repo":"acme/web","operations":["github.workflow.run"],"workflows":["release"]}]}`, "/repos/0/workflows/0", "invalid_workflow"},
		{`{"repos":[{"repo":"acme/web","operations":["@github.author"],"workflows":["release.yml"]}]}`, "/repos/0/workflows", "no_operation"},
	} {
		_, err := ParseAccess(json.RawMessage(c.config))
		ds := extension.ConfigDiagnostics(err)
		if c.code == "" {
			if err != nil {
				t.Errorf("%s: %v", c.config, err)
			}
			continue
		}
		if len(ds) != 1 || ds[0].Path != c.path || ds[0].Code != c.code {
			t.Errorf("%s: %v, want %s at %s", c.config, err, c.code, c.path)
		}
	}
}
