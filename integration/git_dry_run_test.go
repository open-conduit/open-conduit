package integration_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	gh "github.com/open-conduit/open-conduit/extensions/github"
)

// TestGitPushInADryRun: in a dry run git clones and fetches as ever, and a
// push fails saying it is a dry run, with nothing sent to GitHub. As the bot
// App the host refuses it in the git transport; on a connection that leaves
// git the owner's, where git signs in with the run's GH_TOKEN, the run's git
// config does. The negative control is the same git without the dry run,
// whose push lands.
func TestGitPushInADryRun(t *testing.T) {
	if builtToolbelt() == "" {
		t.Skip("cmd/os can't be built here")
	}
	for _, mode := range []struct {
		name, entry string
		dry         bool
	}{
		{"dry run", `,"projection":{"dry_run":true}`, true},
		{"live", "", false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			root, err := os.MkdirTemp("/tmp", "ocgd")
			if err != nil {
				t.Fatal(err)
			}
			root, _ = filepath.EvalSymlinks(root)
			t.Cleanup(func() { _ = os.RemoveAll(root) })
			l := newGitBotLabWith(t, root, mode.entry)
			// GitHub's repository has a commit to clone.
			seed := filepath.Join(root, "seed")
			l.workspace(seed)
			bare := filepath.Join(l.bare, "octo", "widgets.git")
			if out, err := exec.Command("git", "-C", seed, "push", "-q", bare, "HEAD:refs/heads/main").CombinedOutput(); err != nil {
				t.Fatalf("seeding: %v %s", err, out)
			}
			for _, c := range []struct {
				name    string
				tools   *gh.Tools
				token   string
				refusal string
			}{
				{"app", l.tools, "", "os: the push was refused: this is a dry run"},
				{"token", l.ownerTools, "pat", "Open Conduit refused the push: this is a dry run"},
			} {
				t.Run(c.name, func(t *testing.T) {
					git := l.gitIn(t, c.tools, c.name, c.token)
					ws := filepath.Join(root, "ws-"+c.name)
					if out, err := git("clone", "-q", "-b", "main", l.remote, ws); err != nil {
						t.Fatalf("clone: %v\n%s", err, out)
					}
					if out, err := git("-C", ws, "commit", "-q", "--allow-empty", "-m", "work"); err != nil {
						t.Fatalf("commit: %v\n%s", err, out)
					}
					before := l.packs.Load()
					out, err := git("-C", ws, "push", "origin", "HEAD:refs/heads/"+c.name)
					sent, landed := l.packs.Load()-before, l.pushed(c.name) != ""
					if mode.dry && (err == nil || sent != 0 || landed || !strings.Contains(out, c.refusal)) {
						t.Errorf("push: %v, %d packs sent, on GitHub %v, want it refused with %q\n%s", err, sent, landed, c.refusal, out)
					}
					if !mode.dry && (err != nil || !landed) {
						t.Errorf("push without a dry run: %v, on GitHub %v\n%s", err, landed, out)
					}
					if out, err := git("-C", ws, "fetch", "origin"); err != nil {
						t.Errorf("fetch: %v\n%s", err, out)
					}
				})
			}
		})
	}
}

// gitIn is git as an execution's run has it: the environment layer tools
// give it, its toolbelt, and GH_TOKEN set to token (when not ""). The
// operator's git config isn't there, as in a container.
func (l *gitBotLab) gitIn(t *testing.T, tools *gh.Tools, name, token string) func(args ...string) (string, error) {
	t.Helper()
	id := domain.ID("dry-" + name)
	belt := "belt-" + string(id)
	endpoint, tokenFile, err := l.endpoints.Serve(context.Background(), id, belt)
	if err != nil {
		t.Fatal(err)
	}
	layer, err := tools.RunEnvironment(context.Background(), extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: l.work.ScopeID, WorkID: l.work.ID, ExecutionID: id}, Operations: l.authority(id).Operations})
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{
		"PATH": l.bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME": l.root,
		"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1", "GIT_TERMINAL_PROMPT": "0", "GIT_SSL_NO_VERIFY": "1",
		"OS_ENDPOINT": endpoint, "OS_TOKEN_FILE": tokenFile,
		"GIT_AUTHOR_NAME": "agent", "GIT_AUTHOR_EMAIL": "agent@example.test", "GIT_COMMITTER_NAME": "agent", "GIT_COMMITTER_EMAIL": "agent@example.test",
	}
	if token != "" {
		vars["GH_TOKEN"] = token
	}
	extension.ApplyEnv(vars, layer)
	var env []string
	for k, v := range vars {
		env = append(env, k+"="+v)
	}
	return func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = l.root, env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
}
