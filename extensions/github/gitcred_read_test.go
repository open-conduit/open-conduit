package github_test

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/protocol"
)

const (
	gitShared    = `{"protocol":"https","host":"github.com","path":"octo/shared.git"}`
	gitSharedSSH = `{"protocol":"ssh","host":"github.com","path":"octo/shared.git"}`
	gitOwn       = `{"protocol":"https","host":"github.com","path":"octo/widgets.git"}`
)

// ask is the credential exec is given for in, with what its token was minted
// for (the zero scope when there is none).
func (c credCall) ask(t *testing.T, fake *githubtest.Server, exec domain.ID, in string) (credential, githubtest.TokenScope) {
	t.Helper()
	out, err := c.do(exec, in)
	if err != nil {
		t.Fatalf("%s: %v", in, err)
	}
	cred := credentialOf(t, out)
	scope, live := fake.Scope(cred.Password)
	if live != (cred.Password != "") {
		t.Fatalf("%s: token %q, live %v", in, cred.Password, live)
	}
	return cred, scope
}

var readShared = githubtest.TokenScope{Repositories: []string{"shared"}, Permissions: map[string]string{"contents": "read"}}

func sameScope(a, b githubtest.TokenScope) bool {
	return slices.Equal(a.Repositories, b.Repositories) && maps.Equal(a.Permissions, b.Permissions)
}

// TestGitCredentialReadRepos: git gets a token for a repository the entry's
// read_repos lists that can read that one repository and nothing else,
// whatever the connection's git_permissions and the binding's operations add to
// the Work's own, and its pushes are refused with the reason. It is asked for
// no push first, reused while it lasts, and revoked with the run's others. An
// issue's Work, a PR's, a binding on its own App and Work with neither issue
// nor PR all read it.
func TestGitCredentialReadRepos(t *testing.T) {
	const auth = `{"auth":"app","app_id":"42","git":"bot","git_permissions":{"workflows":"write"}}`
	reviewer := map[string]string{"github-reviewer": `{"auth":"app","app_id":"44","git":"bot"}`}
	for _, c := range []struct {
		name, connection, app string
		keys                  []domain.CorrelationKey
	}{
		{"an issue's", "", "42", []domain.CorrelationKey{{Source: ns, ExternalID: gh.IssueKey(3, "")}}},
		{"a PR's", "", "42", []domain.CorrelationKey{{Source: ns, ExternalID: "pull_request/4"}}},
		{"a reviewer's own App", "github-reviewer", "44", []domain.CorrelationKey{{Source: ns, ExternalID: "pull_request/4"}}},
		{"a chat's", "", "42", []domain.CorrelationKey{{Source: "slack/T1", ExternalID: "C1/1.0"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fake, tools, call := gitCredLabFor(t, auth, reviewer, domain.Work{ID: "work/x", ScopeID: "eng", CorrelationKeys: c.keys})
			fake.SetInstallationPermissions(map[string]string{"contents": "write", "issues": "write", "pull_requests": "write", "workflows": "write"})
			fake.InstallOn("octo/shared")
			call = call.as(c.connection).granted(gh.OpIssueComment, gh.OpPRCreate, gh.OpGitCredential)
			call.lists(repo, "octo/shared")

			cred, scope := call.ask(t, fake, "x/1", gitShared)
			if !sameScope(scope, readShared) {
				t.Errorf("minted for %+v, want %+v", scope, readShared)
			}
			if app, _ := fake.TokenApp(cred.Password); app != c.app {
				t.Errorf("minted by App %s, want %s", app, c.app)
			}
			if !strings.Contains(cred.PushRefused, "octo/shared is only for reading") || cred.URL != "" {
				t.Errorf("credential %+v, want its pushes refused", cred)
			}
			if n := fake.GitPushChecks(); n != 0 {
				t.Errorf("GitHub was asked %d times whether the token may push", n)
			}
			// The SSH address is the same sign-in, over https.
			ssh, _ := call.ask(t, fake, "x/1", gitSharedSSH)
			if ssh.Password != cred.Password || ssh.URL != "https://github.com/octo/shared.git" || ssh.PushRefused == "" || fake.InstallationTokensIssued() != 1 {
				t.Errorf("over SSH %+v, with %d tokens minted", ssh, fake.InstallationTokensIssued())
			}
			// The Work's own repository is as it was: negative control for
			// the narrow scope.
			own, scope := call.ask(t, fake, "x/1", gitOwn)
			if scope.Permissions["contents"] != "write" || scope.Permissions["pull_requests"] != "write" || own.PushRefused != "" {
				t.Errorf("own repository: %+v minted for %+v", own, scope)
			}
			if err := tools.RevokeGitTokens(context.Background(), "x/1"); err != nil {
				t.Fatal(err)
			}
			for _, tok := range []string{cred.Password, own.Password} {
				if _, live := fake.Scope(tok); live {
					t.Error("a token outlived the run")
				}
			}
		})
	}
}

// TestGitCredentialUnlisted: a repository read_repos doesn't list gets no
// credential, by either address, and the reason names it and the setting. One
// whose name only begins like a listed one is not listed. Nor is one once it
// has been taken off the list: the same run's next ask gets nothing. Another
// host's gets no reason, being none of this extension's.
func TestGitCredentialUnlisted(t *testing.T) {
	fake, _, call := gitCredLab(t, `{"auth":"app","app_id":"42","git":"bot"}`)
	fake.InstallOn("octo/shared")
	fake.InstallOn("octo/shared-tools")
	none := func(in, path string) {
		t.Helper()
		cred, _ := call.ask(t, fake, "x/1", in)
		if cred.Password != "" || !strings.Contains(cred.NoCredential, path+" isn't a repository this run may use") || !strings.Contains(cred.NoCredential, "add "+path+" to read_repos on the github entry for octo/widgets") {
			t.Errorf("%s: %+v, want no credential, and how to get one", in, cred)
		}
	}
	call.lists(repo)
	none(gitShared, "octo/shared")
	none(gitSharedSSH, "octo/shared")
	call.lists(repo, "Octo/Shared")
	if cred, _ := call.ask(t, fake, "x/1", gitShared); cred.Password == "" {
		t.Fatalf("listed: %+v", cred)
	}
	none(`{"protocol":"https","host":"github.com","path":"octo/shared-tools.git"}`, "octo/shared-tools")
	none(`{"protocol":"ssh","host":"github.com","path":"octo/shared-tools.git"}`, "octo/shared-tools")
	call.lists(repo, "octo/other")
	none(gitShared, "octo/shared")
	none(gitSharedSSH, "octo/shared")
	for _, in := range []string{`{"protocol":"https","host":"evil.example","path":"octo/shared.git"}`, `{"protocol":"http","host":"github.com","path":"octo/other.git"}`, `{"protocol":"ssh","host":"evil.example","path":"octo/other.git"}`} {
		if cred, _ := call.ask(t, fake, "x/1", in); cred != (credential{}) {
			t.Errorf("%s: %+v, want nothing", in, cred)
		}
	}
	// An entry the scope no longer has lists nothing.
	call.lists("octo/gadgets", "octo/shared")
	if cred, _ := call.ask(t, fake, "x/1", gitShared); cred.Password != "" {
		t.Errorf("listed by another entry: %+v", cred)
	}
}

// TestGitCredentialOwnAndListed: the Work's own repository keeps its write
// access when read_repos lists it too, and its SSH address then signs in as
// well. Unlisted, that address is left to SSH, as before.
func TestGitCredentialOwnAndListed(t *testing.T) {
	fake, _, call := gitCredLab(t, `{"auth":"app","app_id":"42","git":"bot"}`)
	const overSSH = `{"protocol":"ssh","host":"github.com","path":"octo/widgets.git"}`
	if cred, _ := call.ask(t, fake, "x/1", overSSH); cred != (credential{}) {
		t.Errorf("own repository over SSH, unlisted: %+v", cred)
	}
	call.lists(repo, repo)
	for _, in := range []string{gitOwn, overSSH} {
		if cred, scope := call.ask(t, fake, "x/1", in); scope.Permissions["contents"] != "write" || cred.PushRefused != "" {
			t.Errorf("%s: %+v minted for %+v, want write", in, cred, scope)
		}
	}
}

// TestGitCredentialReadRepoNotInstalled: a listed repository the App isn't
// installed on gets no credential, since a public one needs none, and the
// reason says to install the App rather than to list what is listed.
func TestGitCredentialReadRepoNotInstalled(t *testing.T) {
	fake, _, call := gitCredLab(t, `{"auth":"app","app_id":"42","git":"bot"}`)
	call.lists(repo, "octo/shared")
	cred, _ := call.ask(t, fake, "x/1", gitShared)
	if cred.Password != "" || !strings.Contains(cred.NoCredential, "read_repos lists octo/shared, but GitHub gives App 42 no token") || !strings.Contains(cred.NoCredential, "install the App on it") {
		t.Fatalf("%+v", cred)
	}
	fake.InstallOn("octo/shared")
	if cred, _ := call.ask(t, fake, "x/1", gitShared); cred.Password == "" {
		t.Fatalf("once installed: %+v", cred)
	}
}

// TestRunEnvironmentReadRepos: a run's git config sends the SSH addresses of
// the listed repositories, and only those, through the transport.
func TestRunEnvironmentReadRepos(t *testing.T) {
	_, tools, call := gitCredLab(t, `{"auth":"app","app_id":"42","git":"bot"}`)
	rules := func() (out []string) {
		env, err := tools.RunEnvironment(context.Background(), extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: "eng", WorkID: call.work, ExecutionID: "x/1"}})
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range env {
			if strings.HasPrefix(k, "GIT_CONFIG_VALUE_") && strings.Contains(v, "git@") {
				out = append(out, v)
			}
		}
		slices.Sort(out)
		return out
	}
	if got := rules(); got != nil {
		t.Errorf("with nothing listed: %q", got)
	}
	call.lists(repo, "octo/shared", "octo/shared", "acme/base")
	if got, want := rules(), []string{"git@github.com:acme/base", "git@github.com:octo/shared", "ssh://git@github.com/acme/base", "ssh://git@github.com/octo/shared"}; !slices.Equal(got, want) {
		t.Errorf("rules for %q, want %q", got, want)
	}
}

// TestGrantedRepositoryReadRepos: Work whose repository only its binding
// grants reads what read_repos lists for that repository on the entry that
// registers it, in another scope, on the binding's connection: with a token for
// the listed repository alone that can only read, its pushes refused, revoked
// with the run, and refused at the next ask once it is off the list. Its SSH
// address goes through the transport. What isn't listed gets nothing, and the
// reason names the entry to add it to. Negative controls: a binding that grants
// another repository, or the same one on another connection, has nothing of the
// list, and nor has one whose repository no entry registers.
func TestGrantedRepositoryReadRepos(t *testing.T) {
	const hint = "octo/shared isn't a repository this run may use"
	l := newGrantLab(t)
	l.fake.InstallOn("octo/shared")
	web := binding{"github", "https://github.com/octo/widgets.git"}
	entry := func(repo string) gh.Source {
		s, err := gh.ParseExtension([]byte(`{"namespace":"github/github.com/`+repo+`","scope":"web","repo":"`+repo+`"}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		cfg, _ := gh.ParseConnection([]byte(`{"auth":"app","app_id":"42","git":"bot"}`))
		client, err := gh.NewClient(cfg, func(context.Context, string) (string, error) { return "", nil }, gh.ClientOptions{Now: l.fake.Now})
		if err != nil {
			t.Fatal(err)
		}
		return gh.Source{Settings: s, Connection: "github", Client: client}
	}
	var sources []gh.Source
	l.opts.Sources = func() []gh.Source { return sources }
	l = l.as(t, l.work)
	lists := func(repos ...string) {
		type x = map[string]any
		data, _ := json.Marshal(x{"extensions": []x{{"type": gh.Type, "config": x{"namespace": "github/github.com/" + repo, "scope": "web", "repo": repo, "read_repos": repos}}}})
		l.kv.scope = &domain.Scope{ID: "web", Config: domain.Payload{Data: data}}
	}
	ask := func(b binding, in string) credential {
		t.Helper()
		out, err := l.ops[gh.OpGitCredential].Handler(context.Background(), b.authority(l.work.ID, "x/1"), domain.Payload{Data: json.RawMessage(in)})
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		return credentialOf(t, out)
	}
	overSSH := func(b binding) (n int) {
		t.Helper()
		env, err := l.tools.RunEnvironment(context.Background(), extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: "eng", WorkID: l.work.ID, ExecutionID: "x/1"}, Connection: b.connection, Resource: b.authority(l.work.ID, "x/1").Resource})
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range env {
			if strings.HasSuffix(v, "git@github.com:octo/shared") || strings.HasSuffix(v, "git@github.com/octo/shared") {
				n++
			}
		}
		return n
	}
	none := func(name string, b binding, why string) {
		t.Helper()
		for _, in := range []string{gitShared, gitSharedSSH} {
			if cred := ask(b, in); cred.Password != "" || !strings.Contains(cred.NoCredential, hint) || !strings.Contains(cred.NoCredential, "add octo/shared to read_repos on "+why) {
				t.Errorf("%s, %s: %+v, want no credential, and to add it on %s", name, in, cred, why)
			}
		}
		if n := overSSH(b); n != 0 {
			t.Errorf("%s: %d of octo/shared's SSH addresses go through the transport", name, n)
		}
	}

	lists("octo/shared")
	none("no entry", web, "a github entry for octo/widgets on connection github (there is none)")

	sources = []gh.Source{entry("octo/gadgets"), entry(repo)}
	cred := ask(web, gitShared)
	if scope, _ := l.fake.Scope(cred.Password); !sameScope(scope, readShared) || !strings.Contains(cred.PushRefused, "octo/shared is only for reading") {
		t.Errorf("listed: %+v minted for %+v, want %+v and its pushes refused", cred, scope, readShared)
	}
	if ssh := ask(web, gitSharedSSH); ssh.Password != cred.Password || ssh.URL != "https://github.com/octo/shared.git" {
		t.Errorf("over SSH: %+v", ssh)
	}
	if n := overSSH(web); n != 2 {
		t.Errorf("%d of octo/shared's SSH addresses go through the transport, want both", n)
	}
	// Its own repository is still written to.
	if own := ask(web, gitOwn); own.Password == cred.Password || own.PushRefused != "" {
		t.Errorf("own repository: %+v", own)
	}

	none("another repository", binding{"github", "https://github.com/octo/tools.git"}, "a github entry for octo/tools on connection github (there is none)")
	none("another connection", binding{"github-other", web.repository}, "a github entry for octo/widgets on connection github-other (there is none)")

	lists()
	none("off the list", web, "the github entry for octo/widgets in project web")
	if err := l.tools.RevokeGitTokens(context.Background(), "x/1"); err != nil {
		t.Fatal(err)
	}
	if _, live := l.fake.Scope(cred.Password); live {
		t.Error("octo/shared's token outlived the run")
	}
}

// TestReadReposNeedNoRestart: a changed read_repos doesn't make the registered
// entry wait for a restart, since each use reads the stored config. Any other
// change still does: negative control.
func TestReadReposNeedNoRestart(t *testing.T) {
	fake, secrets := dryRunGitHub(t)
	x := gh.New()
	var reported string
	if err := x.Start(context.Background(), inproc.Host{Store: &kvStore{kv: map[string][]byte{}}, Now: fake.Now, Report: func(code string) { reported = code },
		Secrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) { return secrets, nil }}); err != nil {
		t.Fatal(err)
	}
	conn := &protocol.ConnectionEntry{ID: "github", Type: gh.Type, Config: json.RawMessage(`{"api_url":"` + fake.URL + `","auth":"app","app_id":"42","git":"bot"}`), Secrets: slices.Sorted(maps.Keys(secrets))}
	for _, c := range []struct{ more, want string }{
		{``, ""},
		{`,"read_repos":["octo/shared"]`, ""},
		{`,"read_repos":[]`, ""},
		{`,"read_repos":["octo/shared"],"base_branch":"dev"`, inproc.CodeRestartRequired},
	} {
		x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: "eng", Type: gh.Type, Name: "main", Connection: conn,
			Config: json.RawMessage(`{"namespace":"` + ns + `","scope":"eng","repo":"` + repo + `"` + c.more + `}`)}}})
		if reported != c.want {
			t.Errorf("after %q: reported %q, want %q", c.more, reported, c.want)
		}
	}
}
