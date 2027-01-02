package github_test

import (
	"context"
	"errors"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
)

var readOwn = githubtest.TokenScope{Repositories: []string{"widgets"}, Permissions: map[string]string{"contents": "read"}}

// reading is c calling github.git.read, as an execution granted it and ops.
func (c credCall) reading(t *testing.T, tools *gh.Tools, ops ...string) credCall {
	t.Helper()
	all := tools.Registration().Operations
	i := slices.IndexFunc(all, func(o extension.Operation) bool { return o.Name == gh.OpGitRead })
	if i < 0 || all[i].Serves != extension.CapabilityGitCredential || !all[i].ReadOnly {
		t.Fatalf("%s isn't a read-only operation serving %s", gh.OpGitRead, extension.CapabilityGitCredential)
	}
	c.op = all[i]
	return c.granted(append(ops, gh.OpGitRead)...)
}

// TestGitRead: github.git.read answers with a token for the Work's repository
// that has contents: read and nothing else, whatever the connection's
// git_permissions and the binding's other operations would add, and GitHub's
// git service takes it for a fetch and refuses it for a push. The same call
// for github.git.credential is the negative control: GitHub takes its token
// for both.
func TestGitRead(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	fake, tools, call := gitCredLab(t, `{"auth":"app","app_id":"42","git":"bot","git_permissions":{"workflows":"write"}}`)
	fake.SetInstallationPermissions(map[string]string{"contents": "write", "issues": "write", "pull_requests": "write", "workflows": "write"})
	root := t.TempDir()
	if out, err := exec.Command(git, "init", "-q", "--bare", filepath.Join(root, "octo", "widgets.git")).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	h := fake.GitHandler(root, git)
	status := func(token, service string) int {
		r, _ := http.NewRequest(http.MethodGet, "https://github.com/octo/widgets.git/info/refs?service="+service, nil)
		r.SetBasicAuth("x-access-token", token)
		w := &recorder{h: http.Header{}, code: http.StatusOK}
		h.ServeHTTP(w, r)
		return w.code
	}

	read := call.reading(t, tools, gh.OpIssueComment, gh.OpPRCreate)
	cred, scope := read.ask(t, fake, "x/1", gitOwn)
	if !sameScope(scope, readOwn) {
		t.Fatalf("minted for %+v, want %+v", scope, readOwn)
	}
	if !strings.Contains(cred.PushRefused, "may read octo/widgets and not push") || !strings.Contains(cred.PushRefused, gh.OpGitCredential) {
		t.Errorf("push refused with %q", cred.PushRefused)
	}
	if n := fake.GitPushChecks(); n != 0 {
		t.Errorf("GitHub was asked %d times whether the token may push", n)
	}
	if fetch, push := status(cred.Password, "git-upload-pack"), status(cred.Password, "git-receive-pack"); fetch != http.StatusOK || push != http.StatusUnauthorized {
		t.Errorf("GitHub answers a fetch %d and a push %d", fetch, push)
	}
	// Its SSH address is the same sign-in, over https.
	if ssh, _ := read.ask(t, fake, "x/1", `{"protocol":"ssh","host":"github.com","path":"octo/widgets.git"}`); ssh.Password != cred.Password || ssh.URL != "https://github.com/octo/widgets.git" || ssh.PushRefused == "" {
		t.Errorf("over SSH: %+v", ssh)
	}

	write, scope := call.granted(gh.OpIssueComment, gh.OpPRCreate, gh.OpGitCredential).ask(t, fake, "x/2", gitOwn)
	if scope.Permissions["contents"] != "write" || scope.Permissions["workflows"] != "write" || write.PushRefused != "" {
		t.Errorf("%s: %+v minted for %+v", gh.OpGitCredential, write, scope)
	}
	if fetch, push := status(write.Password, "git-upload-pack"), status(write.Password, "git-receive-pack"); fetch != http.StatusOK || push != http.StatusOK {
		t.Errorf("negative control: GitHub answers a fetch %d and a push %d", fetch, push)
	}

	if err := tools.RevokeGitTokens(context.Background(), "x/1"); err != nil {
		t.Fatal(err)
	}
	if _, live := fake.Scope(cred.Password); live {
		t.Error("the token outlived the run")
	}
}

// TestGitReadBesideGitCredential: a binding granted both pushes, and through
// github.git.credential alone, so a gate on that operation isn't got round:
// github.git.read answers nothing, whichever the host asks first.
func TestGitReadBesideGitCredential(t *testing.T) {
	fake, tools, call := gitCredLab(t, `{"auth":"app","app_id":"42","git":"bot"}`)
	if cred, _ := call.reading(t, tools, gh.OpGitCredential).ask(t, fake, "x/1", gitOwn); cred != (credential{}) {
		t.Errorf("%+v, want no answer", cred)
	}
	if fake.InstallationTokensIssued() != 0 {
		t.Error("a token was minted")
	}
}

// TestGitReadReadRepos: the repositories read_repos lists are read as with
// github.git.credential, and one it doesn't list gets nothing.
func TestGitReadReadRepos(t *testing.T) {
	fake, tools, call := gitCredLab(t, `{"auth":"app","app_id":"42","git":"bot"}`)
	fake.InstallOn("octo/shared")
	read := call.reading(t, tools)
	call.lists(repo)
	if cred, _ := read.ask(t, fake, "x/1", gitShared); cred.Password != "" || cred.NoCredential == "" {
		t.Errorf("unlisted: %+v", cred)
	}
	call.lists(repo, "octo/shared")
	if cred, scope := read.ask(t, fake, "x/1", gitShared); !sameScope(scope, readShared) || cred.PushRefused == "" {
		t.Errorf("listed: %+v minted for %+v", cred, scope)
	}
}

// TestGitReadStaticToken: a connection that signs in with a token has none to
// narrow, so github.git.read is refused there and hands nothing out.
func TestGitReadStaticToken(t *testing.T) {
	_, tools, call := gitCredLab(t, `{}`)
	_, err := call.reading(t, tools).do("x/1", gitOwn)
	var op *extension.OperationError
	if !errors.As(err, &op) || op.Code != "github_static_token" {
		t.Fatalf("token connection: %v", err)
	}
}

// TestRunEnvironmentGitRead: a run that may read and not push doesn't start
// where its git wouldn't sign in with the token that holds it to that: on a
// personal token, with an App whose connection leaves git the owner's, and for
// Work that is for none of its scope's several repositories. With git "bot" it
// starts, its own repository's SSH address going through the host. Negative
// controls: the same runs start when they are granted github.git.credential
// too, or neither.
func TestRunEnvironmentGitRead(t *testing.T) {
	issue := domain.Work{ID: "work/3", ScopeID: "eng", CorrelationKeys: []domain.CorrelationKey{{Source: ns, ExternalID: gh.IssueKey(3, "")}}}
	thread := domain.Work{ID: "work/thread", Kind: "slack.conversation", ScopeID: "eng"}
	for _, c := range []struct {
		name, auth, connection string
		work                   domain.Work
		extra                  []string
		refused                string
	}{
		{"App, git the bot's", `{"auth":"app","app_id":"42","git":"bot"}`, "", issue, nil, ""},
		{"its own App", `{}`, "reader", issue, nil, ""},
		{"a personal token", `{}`, "", issue, nil, `git isn't "bot"`},
		{"its own personal token", `{"auth":"app","app_id":"42","git":"bot"}`, "person", issue, nil, `git isn't "bot"`},
		{"App, git the owner's", `{"auth":"app","app_id":"42"}`, "", issue, nil, `git isn't "bot"`},
		{"no one repository", `{"auth":"app","app_id":"42","git":"bot"}`, "", thread, []string{"octo/gadgets"}, "needs one repository"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, tools, _ := gitCredLabFor(t, c.auth, map[string]string{"reader": `{"auth":"app","app_id":"43","git":"bot"}`, "person": `{}`}, c.work, c.extra...)
			layer := func(ops ...string) (map[string]string, error) {
				return tools.RunEnvironment(context.Background(), extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: "eng", WorkID: c.work.ID, ExecutionID: "x/1"}, Connection: c.connection, Binding: "reader", Operations: ops})
			}
			env, err := layer(gh.OpIssueView, gh.OpGitRead)
			if c.refused != "" {
				if err == nil || !strings.Contains(err.Error(), c.refused) || !strings.Contains(err.Error(), "binding reader is granted github.git.read") {
					t.Errorf("layer %v, error %v, want it refused with %q", env, err, c.refused)
				}
			} else if err != nil || !hasValue(env, "git@github.com:octo/widgets") || !hasValue(env, "https://github.com/") {
				t.Errorf("layer %v, %v, want git through the host by both addresses", env, err)
			}
			for _, ops := range [][]string{{gh.OpGitRead, gh.OpGitCredential}, {gh.OpIssueView}} {
				if env, err := layer(ops...); err != nil || hasValue(env, "git@github.com:octo/widgets") {
					t.Errorf("negative control, granted %q: %v %v", ops, env, err)
				}
			}
		})
	}
}

func hasValue(env map[string]string, value string) bool {
	for _, v := range env {
		if v == value {
			return true
		}
	}
	return false
}
