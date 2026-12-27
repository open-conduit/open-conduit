package integration_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// lists applies a config in which the lab's entry has read_repos repos.
func (l *gitBotLab) lists(repos ...string) {
	type x = map[string]any
	data, _ := json.Marshal(x{"extensions": []x{{"type": gh.Type, "config": x{"namespace": gitBotNS, "scope": "scope", "repo": "octo/widgets", "read_repos": repos}}}})
	l.scope.Store(&domain.Scope{ID: "scope", Config: domain.Payload{Data: data}})
}

// asked is how often GitHub's git service was asked for something of repo.
func (l *gitBotLab) asked(repo, service string) (n int) {
	l.gitAsked.Lock()
	defer l.gitAsked.Unlock()
	for _, r := range l.gitAsked.requests {
		if strings.HasPrefix(r, "/"+repo+".git/") && strings.Contains(r, service) {
			n++
		}
	}
	return n
}

// TestGitBotReadsListedRepositories: in one run of an issue's Work on
// octo/widgets, whose entry's read_repos lists octo/shared, plain git clones
// octo/shared and updates submodules of it, by its https address and its SSH
// one, with a token for that repository alone that can only read, revoked when
// the run ends. A push to it is refused by the host and never reaches GitHub.
// A private repository that isn't listed gets nothing, and git's error says
// how to list it; a public one is cloned in silence. An SSH address of
// octo/shared-tools, which isn't octo/shared, still goes over SSH. Once
// octo/shared is off the list, the same run's next fetch is refused.
//
// The same holds of a Slack thread's Work in another scope, whose binding
// grants octo/widgets on the entry's connection and which has no entry.
func TestGitBotReadsListedRepositories(t *testing.T) {
	t.Run("the entry's scope", func(t *testing.T) {
		readsListed(t, "the github entry for octo/widgets", func(root string) *gitBotLab { return newGitBotLab(t, root) })
	})
	t.Run("a binding's grant in another scope", func(t *testing.T) {
		readsListed(t, "the github entry for octo/widgets in project scope", func(root string) *gitBotLab {
			l := newGitBotLabAt(t, root, "", "example.com", domain.Work{ID: "work", ScopeID: "chat", CorrelationKeys: []domain.CorrelationKey{{Source: "slack/T1", ExternalID: "C1/1.0"}}})
			l.connections.Store(readRun, "github")
			l.resource = &extension.BindingResource{Provider: "git", Config: json.RawMessage(`{"repository":"` + l.remote + `","mode":"clone"}`)}
			return l
		})
	})
}

// readRun is the execution readsListed runs git in.
const readRun domain.ID = "read-1"

// throughProxy is the address of a proxy that takes every connection to
// address, so that git finds a lab's GitHub at a host that isn't loopback, and
// nothing else.
func throughProxy(t *testing.T, address string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		to, err := net.Dial("tcp", address)
		if err != nil || r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer to.Close()
		w.WriteHeader(http.StatusOK)
		from, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer from.Close()
		go func() {
			_, _ = io.Copy(to, buffered)
			_ = to.Close()
		}()
		_, _ = io.Copy(from, to)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// readsListed is TestGitBotReadsListedRepositories in one lab, where a
// repository is to be listed on entry.
func readsListed(t *testing.T, entry string, lab func(root string) *gitBotLab) {
	root, err := os.MkdirTemp("/tmp", "ocgr")
	if err != nil {
		t.Fatal(err)
	}
	root, _ = filepath.EvalSymlinks(root)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	l := lab(root)
	if builtToolbelt() == "" {
		t.Skip("cmd/os can't be built here")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	run := func(env []string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	setup := append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	must := func(env []string, args ...string) string {
		t.Helper()
		out, err := run(env, args...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return out
	}

	// GitHub: each repository has a file named after it, and octo/widgets two
	// submodules of octo/shared, one by each kind of address.
	web := strings.TrimSuffix(l.remote, "octo/widgets.git")
	at, err := url.Parse(web)
	if err != nil {
		t.Fatal(err)
	}
	host := at.Hostname()
	ssh := "git@" + host + ":"
	proxy := ""
	switch host {
	case "127.0.0.1":
	case "example.com":
		proxy = throughProxy(t, l.listener)
	default:
		t.Fatalf("GitHub is at %s", web)
	}
	heads := map[string]string{}
	for _, name := range []string{"shared", "shared-tools", "other", "open", "widgets"} {
		seed, bare := filepath.Join(root, "seed-"+name), filepath.Join(l.bare, "octo", name+".git")
		must(setup, "init", "-q", "-b", "main", seed)
		if err := os.WriteFile(filepath.Join(seed, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if name == "widgets" {
			modules := "[submodule \"by-https\"]\n\tpath = by-https\n\turl = " + web + "octo/shared.git\n[submodule \"by-ssh\"]\n\tpath = by-ssh\n\turl = " + ssh + "octo/shared.git\n"
			if err := os.WriteFile(filepath.Join(seed, ".gitmodules"), []byte(modules), 0o600); err != nil {
				t.Fatal(err)
			}
		} else {
			must(setup, "init", "-q", "--bare", bare)
		}
		must(setup, "-C", seed, "add", ".")
		if name == "widgets" {
			// After the add, which would unstage what isn't checked out.
			for _, path := range []string{"by-https", "by-ssh"} {
				must(setup, "-C", seed, "update-index", "--add", "--cacheinfo", "160000,"+heads["shared"]+","+path)
			}
		}
		must(setup, "-C", seed, "commit", "-qm", name)
		must(setup, "-C", seed, "push", "-q", bare, "main")
		must(setup, "-C", bare, "symbolic-ref", "HEAD", "refs/heads/main")
		heads[name] = must(setup, "-C", seed, "rev-parse", "HEAD")
	}
	l.fake.InstallOn("octo/shared")
	l.fake.SetGitPublic("octo/open")
	l.lists("octo/shared")

	// The run: its toolbelt, the layer the extension gives it, and an ssh that
	// serves GitHub's repositories and notes what it was asked.
	const execution = readRun
	sshLog := filepath.Join(root, "ssh.log")
	fakeSSH := filepath.Join(root, "bin", "fake-ssh")
	if err := os.WriteFile(fakeSSH, []byte("#!/bin/sh\necho \"$*\" >> '"+sshLog+"'\ncd '"+l.bare+"' && eval \"$2\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	endpoint, tokenFile, err := l.endpoints.Serve(ctx, execution, "belt-"+string(execution))
	if err != nil {
		t.Fatal(err)
	}
	layer, err := l.tools.RunEnvironment(ctx, extension.RunEnvironmentRequest{Owner: extension.ResourceOwner{ScopeID: l.work.ScopeID, WorkID: l.work.ID, ExecutionID: execution}, Connection: l.authority(execution).Connection, Resource: l.resource})
	if err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + l.bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + root, "GIT_CONFIG_GLOBAL=" + l.gitconfig, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_SSL_NO_VERIFY=1", "GIT_SSH_COMMAND=" + fakeSSH, "OS_ENDPOINT=" + endpoint, "OS_TOKEN_FILE=" + tokenFile, "https_proxy=" + proxy}
	for k, v := range layer {
		env = append(env, k+"="+v)
	}
	overSSH := func() string { b, _ := os.ReadFile(sshLog); return string(b) }
	has := func(path string) {
		t.Helper()
		if _, err := os.Stat(filepath.Join(root, path)); err != nil {
			t.Errorf("not fetched: %v", err)
		}
	}

	// Listed: both addresses, and submodules by both.
	for name, address := range map[string]string{"https": web + "octo/shared.git", "scp": ssh + "octo/shared.git", "ssh": "ssh://git@" + host + "/octo/shared"} {
		if out := must(env, "clone", "-q", address, filepath.Join(root, "clone-"+name)); out != "" {
			t.Errorf("cloning %s: %s", address, out)
		}
		has("clone-" + name + "/shared")
	}
	ws := filepath.Join(root, "ws")
	must(env, "clone", "-q", l.remote, ws)
	must(env, "-C", ws, "submodule", "update", "--init")
	has("ws/by-https/shared")
	has("ws/by-ssh/shared")
	if got := overSSH(); got != "" {
		t.Errorf("a listed repository was reached over SSH: %s", got)
	}
	var reads []string
	for _, tok := range l.fake.InstallationTokens() {
		if scope, _ := l.fake.Scope(tok); slices.Contains(scope.Repositories, "shared") {
			reads = append(reads, tok)
			if len(scope.Repositories) != 1 || len(scope.Permissions) != 1 || scope.Permissions["contents"] != "read" {
				t.Errorf("a token for octo/shared was minted for %+v", scope)
			}
		}
	}
	if len(reads) != 1 {
		t.Errorf("%d tokens for octo/shared, want one for the run", len(reads))
	}

	// Read means read.
	for _, clone := range []string{"clone-https", "clone-scp"} {
		out, err := run(env, "-C", filepath.Join(root, clone), "push", "origin", "HEAD:refs/heads/pushed")
		if err == nil || !strings.Contains(out, "os: the push was refused: octo/shared is only for reading here") {
			t.Errorf("push from %s: %v\n%s", clone, err, out)
		}
	}
	if n := l.asked("octo/shared", "git-receive-pack"); n != 0 || l.packs.Load() != 0 {
		t.Errorf("GitHub was asked for %d pushes to octo/shared", n)
	}
	// Negative control: the Work's own repository still takes one.
	must(env, "-C", ws, "push", "-q", "origin", "HEAD:refs/heads/mine")

	// Not listed.
	const hint = "isn't a repository this run may use. If it is private, an operator can let the run read it"
	for _, name := range []string{"octo/other", "octo/shared-tools"} {
		out, err := run(env, "clone", "-q", web+name+".git", filepath.Join(root, "none"))
		if err == nil || !strings.Contains(out, "os: "+name+" "+hint) || !strings.HasSuffix(out, "add "+name+" to read_repos on "+entry) {
			t.Errorf("cloning %s: %v\n%s", name, err, out)
		}
	}
	if out := must(env, "clone", "-q", web+"octo/open.git", filepath.Join(root, "clone-open")); out != "" {
		t.Errorf("cloning a public repository said: %s", out)
	}
	before := l.asked("octo/shared-tools", "")
	if out := must(env, "clone", "-q", ssh+"octo/shared-tools.git", filepath.Join(root, "clone-tools")); out != "" {
		t.Errorf("cloning octo/shared-tools over SSH said: %s", out)
	}
	has("clone-tools/shared-tools")
	if got := overSSH(); got != "git@"+host+" git-upload-pack 'octo/shared-tools.git'\n" || l.asked("octo/shared-tools", "") != before {
		t.Errorf("octo/shared-tools' SSH address went to %q", got)
	}

	// Taken off the list, in the same run.
	l.lists()
	must(env, "-C", ws, "fetch", "-q", "origin")
	out, err := run(env, "-C", filepath.Join(root, "clone-https"), "fetch", "origin")
	if err == nil || !strings.Contains(out, "os: octo/shared "+hint) {
		t.Errorf("a fetch once off the list: %v\n%s", err, out)
	}

	if err := l.tools.RevokeGitTokens(ctx, execution); err != nil {
		t.Fatal(err)
	}
	for _, tok := range reads {
		if _, live := l.fake.Scope(tok); live {
			t.Error("octo/shared's token outlived the run")
		}
	}
}
