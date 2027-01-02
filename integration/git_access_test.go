package integration_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
)

// TestGitAccess: with github.git.read for the Work's own repository and
// github.git.credential for another, in the binding's access, plain git in one
// run clones both, pushes to the second and is refused a push to the first,
// each with a token for that repository alone whose permissions say the same. A
// third private repository, which the list leaves out, isn't cloned. It is the
// same for an issue's Work and a chat's. Bindings with no access, beside it in
// the scope and in another scope on the same repository, can't clone what it
// lists.
func TestGitAccess(t *testing.T) {
	if builtToolbelt() == "" {
		t.Skip("cmd/os can't be built here")
	}
	for name, work := range map[string]domain.Work{
		"an issue's": {ID: "work", ScopeID: "scope", CorrelationKeys: []domain.CorrelationKey{{Source: gitBotNS, ExternalID: gh.IssueKey(3, "")}}},
		"a chat's":   {ID: "work", ScopeID: "scope", CorrelationKeys: []domain.CorrelationKey{{Source: "slack/T1", ExternalID: "C1/1.0"}}},
	} {
		t.Run(name, func(t *testing.T) {
			root, err := os.MkdirTemp("/tmp", "ocga")
			if err != nil {
				t.Fatal(err)
			}
			root, _ = filepath.EvalSymlinks(root)
			t.Cleanup(func() { _ = os.RemoveAll(root) })
			l := newGitBotLabAt(t, root, "", "", work)
			const execution domain.ID = "access-1"
			l.connections.Store(execution, "github-reviewer") // App 44, as the binding's own
			l.access.Store(execution, json.RawMessage(`{"repos":[{"repo":"octo/widgets","operations":["github.git.read"]},{"repo":"octo/shared","operations":["github.git.credential"]}]}`))
			web := strings.TrimSuffix(l.remote, "octo/widgets.git")
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			run := func(env []string, args ...string) (string, error) {
				cmd := exec.CommandContext(ctx, "git", args...)
				cmd.Env = env
				out, err := cmd.CombinedOutput()
				return string(out), err
			}
			setup := append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
			seed := filepath.Join(root, "seed")
			l.workspace(seed)
			for _, repo := range []string{"widgets", "shared", "other"} {
				bare := filepath.Join(l.bare, "octo", repo+".git")
				for _, args := range [][]string{{"init", "-q", "--bare", bare}, {"-C", seed, "push", "-q", bare, "HEAD:refs/heads/main"}, {"-C", bare, "symbolic-ref", "HEAD", "refs/heads/main"}} {
					if out, err := run(setup, args...); err != nil {
						t.Fatalf("git %v: %v %s", args, err, out)
					}
				}
			}
			l.fake.InstallOn("octo/shared")
			l.fake.InstallOn("octo/other")

			env := gitAccessEnv(ctx, t, l, execution)
			landed := func(repo string) bool {
				return exec.Command("git", "--git-dir", filepath.Join(l.bare, "octo", repo+".git"), "rev-parse", "-q", "--verify", "refs/heads/pushed").Run() == nil
			}
			for repo, pushes := range map[string]bool{"widgets": false, "shared": true} {
				ws := filepath.Join(root, "ws-"+repo)
				if out, err := run(env, "clone", "-q", web+"octo/"+repo+".git", ws); err != nil {
					t.Fatalf("cloning %s: %v\n%s", repo, err, out)
				}
				out, err := run(env, "-C", ws, "push", "origin", "HEAD:refs/heads/pushed")
				if (err == nil) != pushes || landed(repo) != pushes || !pushes && !strings.Contains(out, "may read octo/"+repo+" and not push to it") {
					t.Errorf("pushing to %s: %v, on GitHub %v, want %v\n%s", repo, err, landed(repo), pushes, out)
				}
			}
			if n := l.packs.Load(); n != 1 {
				t.Errorf("%d pushes were sent to GitHub, want the one", n)
			}
			if out, err := run(env, "clone", "-q", web+"octo/other.git", filepath.Join(root, "ws-other")); err == nil || !strings.Contains(out, "octo/other isn't a repository this run may use") {
				t.Errorf("cloning one left out: %v\n%s", err, out)
			}

			got := map[string]string{}
			for _, token := range l.fake.InstallationTokens() {
				if scope, _ := l.fake.Scope(token); scope.Permissions != nil {
					slices.Sort(scope.Repositories)
					got[strings.Join(scope.Repositories, ",")] += scope.Permissions["contents"]
				}
			}
			if len(got) != 2 || got["widgets"] != "read" || got["shared"] != "write" {
				t.Errorf("git's tokens, by repository: %v", got)
			}

			// The same scope's binding with no access, and another scope's.
			neighbours := map[string]*gitBotLab{"the same scope": l}
			elsewhere := filepath.Join(root, "elsewhere")
			other := newGitBotLabAt(t, elsewhere, "", "example.com", domain.Work{ID: "work", ScopeID: "elsewhere", CorrelationKeys: []domain.CorrelationKey{{Source: "slack/T1", ExternalID: "C2/1.0"}}})
			other.resource = &extension.BindingResource{Provider: "git", Config: json.RawMessage(`{"repository":"` + other.remote + `","mode":"clone"}`)}
			other.connections.Store(domain.ID("plain-1"), "github")
			if out, err := run(setup, "-C", seed, "push", "-q", filepath.Join(other.bare, "octo", "widgets.git"), "HEAD:refs/heads/main"); err != nil {
				t.Fatalf("seeding widgets: %v %s", err, out)
			}
			if out, err := run(setup, "clone", "-q", "--bare", filepath.Join(l.bare, "octo", "shared.git"), filepath.Join(other.bare, "octo", "shared.git")); err != nil {
				t.Fatalf("seeding shared: %v %s", err, out)
			}
			other.fake.InstallOn("octo/shared")
			neighbours["another scope"] = other
			for where, n := range neighbours {
				env := gitAccessEnv(ctx, t, n, "plain-1")
				if n != l {
					env = append(env, "HTTPS_PROXY="+throughProxy(t, n.listener))
				}
				web := strings.TrimSuffix(n.remote, "octo/widgets.git")
				if out, err := run(env, "clone", "-q", web+"octo/widgets.git", filepath.Join(n.root, "plain-widgets")); err != nil {
					t.Errorf("in %s, cloning its own: %v\n%s", where, err, out)
				}
				if out, err := run(env, "clone", "-q", web+"octo/shared.git", filepath.Join(n.root, "plain-shared")); err == nil {
					t.Errorf("in %s, a binding without access cloned what another's lists\n%s", where, out)
				}
			}
		})
	}
}

// gitAccessEnv is the environment of a run of exec's whose git l's host signs
// in, as its binding has it.
func gitAccessEnv(ctx context.Context, t *testing.T, l *gitBotLab, exec domain.ID) []string {
	t.Helper()
	endpoint, tokenFile, err := l.endpoints.Serve(ctx, exec, "belt-"+string(exec))
	if err != nil {
		t.Fatal(err)
	}
	a := l.authority(exec)
	layer, err := l.tools.RunEnvironment(ctx, extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: a.ScopeID, WorkID: a.WorkID, ExecutionID: exec}, Connection: a.Connection, Resource: a.Resource, Operations: a.Operations, Access: a.Access})
	if err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + l.bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + l.root, "GIT_CONFIG_GLOBAL=" + l.gitconfig, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_SSL_NO_VERIFY=1", "OS_ENDPOINT=" + endpoint, "OS_TOKEN_FILE=" + tokenFile}
	for k, v := range layer {
		env = append(env, k+"="+v)
	}
	return env
}
