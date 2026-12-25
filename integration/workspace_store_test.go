package integration_test

// A second Work's clone at a machine starts from what the first one's
// fetched (#1299), through the providers the host composes: the SSH
// provider's store is a second account on the remote, the git provider keeps
// its copy of the repository there, and the repository is served over HTTP
// to whoever signs in, as the run's environment layer does.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/git"
	"github.com/open-conduit/open-conduit/extensions/ssh"
)

// StoreRun is the provider's, with the paths the command at the site names
// under the remote's root, as SiteRun has them.
func (r rootedPlacer) StoreRun(ctx context.Context, placement string, cmd extension.StoreCommand) (extension.StoreResult, error) {
	if cmd.To != nil {
		to := *cmd.To
		to.Argv = append([]string(nil), to.Argv...)
		for i, a := range to.Argv {
			if strings.HasPrefix(a, r.state+"/") {
				to.Argv[i] = r.root + a
			}
		}
		cmd.To = &to
	}
	return r.Provider.StoreRun(ctx, placement, cmd)
}

// keepStore gives the machine a second account, keeper, whose home is closed
// while a command of the run's account runs, but for one that runs beside a
// command of keeper's and takes what it gives.
func (m *siteMachine) keepStore(t *testing.T, tmp, name string) string {
	t.Helper()
	keeper, bin := filepath.Join(tmp, name, "keeper"), filepath.Join(tmp, name, "bin")
	if err := os.Mkdir(keeper, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(keeper, 0o700) })
	for _, d := range []string{tmp, filepath.Dir(keeper)} {
		if err := os.Chmod(d, 0o700); err != nil { // whatever the umask
			t.Fatal(err)
		}
	}
	inner := filepath.Join(bin, "ssh-one-account")
	if err := os.Rename(filepath.Join(bin, "ssh"), inner); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(bin, "ssh"), `#!/bin/sh
case " $* " in *" -l keeper "*) ;; */var/tmp/open-conduit-*) exec `+shQuote(inner)+` "$@";; *)
  chmod 000 `+shQuote(keeper)+`
  `+shQuote(inner)+` "$@"; code=$?
  chmod 700 `+shQuote(keeper)+`; exit $code;;
esac
while [ $# -gt 0 ]; do
  case $1 in -o|-p|-i|-l|-R) shift 2;; -T) shift;; *) break;; esac
done
shift
cd `+shQuote(keeper)+` || exit 255
export HOME=`+shQuote(keeper)+` PATH=`+shQuote(bin+":/usr/bin:/bin:/usr/sbin:/sbin")+`
exec /bin/sh -c "$*"
`, 0o700)
	writeFile(t, filepath.Join(bin, "id"), "#!/bin/sh\ncase $HOME in "+shQuote(keeper)+") echo 1002;; *) echo 1001;; esac\n", 0o700)
	writeFile(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nexit 1\n", 0o700)
	m.settings.StoreUser = "keeper"
	return keeper
}

func TestSecondWorkStartsFromTheStore(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	if os.Getuid() == 0 {
		t.Skip("root can use a directory closed to its owner")
	}
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	origin, seed := filepath.Join(tmp, "origin.git"), filepath.Join(tmp, "seed")
	gitIn(t, tmp, "init", "-q", "--bare", "-b", "main", origin)
	gitIn(t, tmp, "clone", "-q", origin, seed)
	gitIn(t, seed, "checkout", "-q", "-B", "main")
	push := func(text string) string {
		writeFile(t, filepath.Join(seed, "README"), text, 0o644)
		gitIn(t, seed, "add", ".")
		gitIn(t, seed, "commit", "-qm", text)
		gitIn(t, seed, "push", "-q", "origin", "main")
		return gitIn(t, seed, "rev-parse", "HEAD")
	}
	push("one")
	backend := &cgi.Handler{Path: gitPath(t), Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + tmp, "GIT_HTTP_EXPORT_ALL=1"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, password, _ := r.BasicAuth(); password != "let me in" {
			http.Error(w, "who are you?", http.StatusForbidden)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	state := filepath.Join(tmp, "state")
	p, err := git.New(git.Options{StateDir: filepath.Join(state, "resources", "git"), Git: filepath.Join(tmp, "no-git-on-the-host")})
	if err != nil {
		t.Fatal(err)
	}
	m := newSiteMachine(t, tmp, "runner", state)
	keeper := m.keepStore(t, tmp, "runner")
	raw, _ := json.Marshal(map[string]string{"repository": server.URL + "/origin.git"})
	config := domain.Payload{Schema: "core.config.resource.v1", Data: raw}
	// acquire is one Work's first attempt, in a scope, as the host binds it.
	acquire := func(scope, work, password string) (extension.Resource, string, error) {
		owner := extension.ResourceOwner{ScopeID: domain.ID(scope), WorkID: domain.ID(work), ExecutionID: domain.ID("x-" + work)}
		c := extension.BindContainer(extension.ContainerBinding{Provider: m.placer, Name: ssh.Type, Owner: owner, Config: m.config(t), Host: "host-a", Segment: 1,
			Env: map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "http.extraHeader",
				"GIT_CONFIG_VALUE_0": "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("run:"+password))},
			AtSite: func(site extension.Site) extension.ResourceBroker {
				at := site.(extension.PlacedSite)
				at.StoreFor = "git"
				return extension.BindResourcesAt(p, owner, config, nil, at)
			}})
		var log strings.Builder
		res, err := c.Resources(extension.BindResources(p, owner, config)).Acquire(t.Context(), extension.ResourceRequest{Log: &log})
		return res, log.String(), err
	}
	kept := func() int {
		dirs, err := filepath.Glob(filepath.Join(keeper, ".open-conduit", "store", "*", "repo.git"))
		if err != nil {
			t.Fatal(err)
		}
		return len(dirs)
	}

	if _, log, err := acquire("s", "first", "let me in"); err != nil || kept() != 1 {
		t.Fatalf("the first Work: %v, %d copies kept\n%s", err, kept(), log)
	}
	latest := push("two")
	res, log, err := acquire("s", "second", "let me in")
	if err != nil || !strings.Contains(res.Summary, "from a kept copy") || !strings.Contains(log, "started from the copy") {
		t.Fatalf("the second Work: %q %v\n%s", res.Summary, err, log)
	}
	if got := gitIn(t, m.root+res.Dir, "rev-parse", "HEAD"); got != latest || readFile(t, filepath.Join(m.root+res.Dir, "README")) != "two" {
		t.Fatalf("the second Work is at %s, want the latest commit %s", got, latest)
	}
	gitIn(t, m.root+res.Dir, "fsck", "--connectivity-only")

	// A run the repository refuses gets nothing, copy or no copy.
	if res, log, err := acquire("s", "stranger", "a guess"); err == nil {
		t.Fatalf("a run the repository refuses has %+v\n%s", res, log)
	}
	// Another scope has a copy of its own.
	if _, log, err := acquire("s2", "third", "let me in"); err != nil || kept() != 2 {
		t.Fatalf("another scope's Work: %v, %d copies kept\n%s", err, kept(), log)
	}
	left, _ := filepath.Glob(filepath.Join(m.root, "var", "tmp", "*"))
	if len(left) != 0 {
		t.Errorf("handing the copy over left %v", left)
	}
}

func gitPath(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	return path
}
