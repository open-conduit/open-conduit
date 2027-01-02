package integration_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

// TestGitReadOnlyClone: a run granted github.git.read clones its private
// repository and fetches from it with plain git, and its push is refused,
// saying why, with nothing sent to GitHub. What holds it to that isn't the
// host alone: with the run's own token and no Open Conduit between, GitHub
// still serves the fetch and refuses the push. A run granted
// github.git.credential is the negative control: it pushes, and so does its
// token.
func TestGitReadOnlyClone(t *testing.T) {
	if builtToolbelt() == "" {
		t.Skip("cmd/os can't be built here")
	}
	for _, c := range []struct {
		name   string
		pushes bool
	}{{"reader", false}, {"author", true}} {
		t.Run(c.name, func(t *testing.T) {
			root, err := os.MkdirTemp("/tmp", "ocgo")
			if err != nil {
				t.Fatal(err)
			}
			root, _ = filepath.EvalSymlinks(root)
			t.Cleanup(func() { _ = os.RemoveAll(root) })
			l := newGitBotLab(t, root)
			if !c.pushes {
				l.reads.Store(domain.ID("dry-"+c.name), true)
			}
			seed := filepath.Join(root, "seed")
			l.workspace(seed)
			if out, err := exec.Command("git", "-C", seed, "push", "-q", filepath.Join(l.bare, "octo", "widgets.git"), "HEAD:refs/heads/main").CombinedOutput(); err != nil {
				t.Fatalf("seeding: %v %s", err, out)
			}

			git := l.gitIn(t, l.tools, c.name, "")
			ws := filepath.Join(root, "ws")
			for _, args := range [][]string{{"clone", "-q", "-b", "main", l.remote, ws}, {"-C", ws, "fetch", "origin"}, {"-C", ws, "commit", "-q", "--allow-empty", "-m", "work"}} {
				if out, err := git(args...); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			out, err := git("-C", ws, "push", "origin", "HEAD:refs/heads/through-host")
			if landed := l.pushed("through-host") != ""; landed != c.pushes || (err == nil) != c.pushes {
				t.Errorf("push: %v, on GitHub %v, want it there: %v\n%s", err, landed, c.pushes, out)
			}
			if !c.pushes && (l.packs.Load() != 0 || !strings.Contains(out, "may read octo/widgets and not push to it")) {
				t.Errorf("%d packs sent to GitHub, and the run was told:\n%s", l.packs.Load(), out)
			}

			tokens := l.fake.InstallationTokens()
			if len(tokens) == 0 {
				t.Fatal("the run was given no token")
			}
			for _, token := range tokens {
				scope, _ := l.fake.Scope(token)
				if scope.Permissions == nil {
					continue // The daemon's own, for the API.
				}
				if want := map[bool]string{true: "write", false: "read"}[c.pushes]; scope.Permissions["contents"] != want || !c.pushes && len(scope.Permissions) != 1 {
					t.Errorf("git's token has %v, want contents: %s", scope.Permissions, want)
				}
				direct := func(args ...string) (string, error) {
					cmd := exec.Command("git", append([]string{"-C", ws, "-c", "credential.helper=!f() { echo username=x-access-token; echo password=" + token + "; }; f"}, args...)...)
					cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_SSL_NO_VERIFY=1")
					out, err := cmd.CombinedOutput()
					return string(out), err
				}
				if out, err := direct("fetch", l.remote, "main"); err != nil {
					t.Errorf("GitHub refused the token a fetch: %v\n%s", err, out)
				}
				if out, err := direct("push", l.remote, "HEAD:refs/heads/direct"); (err == nil) != c.pushes || (l.pushed("direct") != "") != c.pushes {
					t.Errorf("GitHub's answer to the token's push: %v, want it taken: %v\n%s", err, c.pushes, out)
				}
			}
		})
	}
}
