package git

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// fakeSite runs a site's commands on this machine, with an environment of
// only what the command sets, a PATH and HOME, as a provider's SiteRun
// does. down makes it unreachable.
type fakeSite struct {
	id   string
	home string
	// bin is a directory of programs that come before the machine's.
	bin  string
	mu   sync.Mutex
	down bool
	gone bool
	// hang makes every command wait until it is cancelled, calling onHang
	// first when it is set.
	hang   bool
	onHang func()
	argv   [][]string
	envs   [][]string
}

func (s *fakeSite) ID() string { return s.id }

func (s *fakeSite) Run(ctx context.Context, cmd extension.SiteCommand) (extension.SiteResult, error) {
	s.mu.Lock()
	down, gone, hang, onHang := s.down, s.gone, s.hang, s.onHang
	s.argv, s.envs = append(s.argv, cmd.Argv), append(s.envs, cmd.Env)
	s.mu.Unlock()
	if hang {
		if onHang != nil {
			onHang()
		}
		<-ctx.Done()
		return extension.SiteResult{}, errors.Join(extension.ErrSiteUnavailable, ctx.Err())
	}
	if gone {
		return extension.SiteResult{}, extension.ErrSiteGone
	}
	if down {
		return extension.SiteResult{}, extension.ErrSiteUnavailable
	}
	// The site's disk is the fixture's, not the machine running the test:
	// 1 TiB with half free, in KiB.
	if len(cmd.Argv) > 2 && cmd.Argv[2] == siteScriptDisk {
		return extension.SiteResult{Stdout: []byte("1073741824 536870912\n")}, nil
	}
	c := exec.CommandContext(ctx, cmd.Argv[0], cmd.Argv[1:]...)
	c.Dir = cmd.Dir
	path := os.Getenv("PATH")
	if s.bin != "" {
		path = s.bin + string(os.PathListSeparator) + path
	}
	c.Env = append([]string{"PATH=" + path, "HOME=" + s.home,
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t"}, cmd.Env...)
	var stdout, stderr bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = bytes.NewReader(cmd.Stdin), &stdout, &stderr
	err := c.Run()
	var exit *exec.ExitError
	// A command its context ended didn't run and fail, so as at a real
	// site it is unavailable rather than a result with an exit code.
	if err != nil && (ctx.Err() != nil || !errors.As(err, &exit)) {
		return extension.SiteResult{}, errors.Join(extension.ErrSiteUnavailable, err)
	}
	return extension.SiteResult{ExitCode: c.ProcessState.ExitCode(), Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
}

func (s *fakeSite) runs() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.argv)
}

func (s *fakeSite) setDown(down bool) {
	s.mu.Lock()
	s.down = down
	s.mu.Unlock()
}

func (s *fakeSite) setGone() {
	s.mu.Lock()
	s.gone = true
	s.mu.Unlock()
}

// siteFixture is the fixture's origin with a provider that has no git of
// its own (any host-side git fails), so everything it does at the site is
// done through the site, and no checkout.
type siteFixture struct {
	*fixture
	sites map[string]*fakeSite
}

func newSiteFixture(t *testing.T) *siteFixture {
	f := newFixture(t)
	p, err := New(Options{StateDir: filepath.Join(f.dir, "state"), Git: filepath.Join(f.dir, "no-git-on-the-host"), Now: func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.clock
	}})
	if err != nil {
		t.Fatal(err)
	}
	f.provider = p
	sf := &siteFixture{fixture: f, sites: map[string]*fakeSite{}}
	for _, id := range []string{"ssh/one", "ssh/two"} {
		sf.sites[id] = &fakeSite{id: id, home: t.TempDir()}
	}
	p.UseSites(func(_ context.Context, id string) (extension.Site, error) {
		if s, ok := sf.sites[id]; ok {
			return s, nil
		}
		return nil, extension.ErrSiteUnavailable
	})
	return sf
}

func repoCfg(origin string, extra map[string]any) domain.Payload {
	m := map[string]any{"repository": "file://" + origin}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return domain.Payload{Schema: "core.config.resource.v1", Data: b}
}

func (f *siteFixture) acquireAt(site string, o extension.ResourceOwner, config domain.Payload, req extension.ResourceRequest) (extension.Resource, error) {
	var s extension.Site
	if site != "" {
		s = f.sites[site]
	}
	return extension.BindResourcesAt(f.provider, o, config, nil, s).Acquire(context.Background(), req)
}

func TestRepositoryConfig(t *testing.T) {
	for _, tc := range []struct {
		config string
		ok     bool
	}{
		{`{"repository":"https://github.com/o/r"}`, true},
		{`{"repository":"git@github.com:o/r.git"}`, true},
		{`{"repository":"ssh://git@github.com/o/r.git","mode":"clone","setup":"make"}`, true},
		{`{"repository":"https://x-access-token:secret@github.com/o/r"}`, false},
		{`{"repository":"ssh://u:secret@host/r"}`, false},
		{`{"repository":"-uhelper"}`, false},
		{`{"repository":"https://github.com/o/r","checkout":"/srv/r"}`, false},
		{`{"repository":"https://github.com/o/r","mode":"work"}`, false},
		{`{"repository":"https://github.com/o/r","copy":[".env"]}`, false},
		{`{"repository":"https://github.com/o/r","dotenv":true}`, false},
		{`{"repository":"https://github.com/o/r","clone_filter":"blob:none"}`, true},
		{`{"repository":"https://github.com/o/r","clone_filter":"blob:limit=1m"}`, true},
		{`{"repository":"https://github.com/o/r","clone_filter":"tree:0"}`, true},
		{`{"repository":"https://github.com/o/r","clone_filter":"tree:2"}`, false},
		{`{"repository":"https://github.com/o/r","clone_filter":"blob:none --upload-pack=x"}`, false},
		{`{"checkout":"/srv/r","mode":"clone","clone_filter":"blob:none"}`, false},
		{`{}`, false},
	} {
		if err := ValidateConfig(json.RawMessage(tc.config)); (err == nil) != tc.ok {
			t.Errorf("%s: %v, want ok %v", tc.config, err, tc.ok)
		}
	}
	raw := json.RawMessage(`{"repository":"https://github.com/o/r","setup":"make deps"}`)
	if ModeDefault(raw) != ModeClone || !NeedsSite(raw) || NeedsSite(json.RawMessage(`{"checkout":"/srv/r","mode":"clone"}`)) {
		t.Error("a repository config defaults to clone and needs a site; a checkout doesn't")
	}
	// Setup at the site runs inside the boundary, so a sandboxed binding
	// may have it; a checkout's still may not.
	if err := ValidateSandbox(raw, ""); err != nil {
		t.Errorf("repository with setup refused for a sandbox: %v", err)
	}
	if err := ValidateSandbox(json.RawMessage(`{"checkout":"/srv/r","mode":"clone","setup":"make"}`), ""); !errors.Is(err, ErrSandboxSetup) {
		t.Errorf("checkout with setup: %v, want ErrSandboxSetup", err)
	}
}

// A repository config's workspace is a clone made at the site, reused
// there by the Work's next attempt with its edits and commits, and never
// made on the host: the provider has no git there.
func TestCloneAtSite(t *testing.T) {
	f := newSiteFixture(t)
	runGit(t, f.root, "checkout", "-q", "-b", "agent/work-W1")
	write(t, f.root, "branch.txt", "remote branch")
	runGit(t, f.root, "add", "branch.txt")
	runGit(t, f.root, "commit", "-qm", "on the branch")
	runGit(t, f.root, "push", "-q", "origin", "agent/work-W1")
	c := repoCfg(f.origin, nil)
	var log strings.Builder
	req := extension.ResourceRequest{Log: &log, Sandboxed: true, Files: []string{"branch.txt", "missing.md", "../escape"}}

	if _, err := f.acquireAt("", owner("W1", "x1"), c, req); !errors.Is(err, extension.ErrUnsupported) {
		t.Fatalf("a repository acquired with no site: %v, want unsupported", err)
	}
	r, err := f.acquireAt("ssh/one", owner("W1", "x1"), c, req)
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	w := syncOf(t, r)
	if r.Site != "ssh/one" || w.Mode != ModeClone || w.Branch != "agent/work-W1" || w.Reused || w.Head == "" {
		t.Fatalf("resource %+v, workspace %+v", r, w)
	}
	if r.Dir != filepath.Join(f.dir, "state", "workspaces", r.Ref) || r.Summary != "clone on branch agent/work-W1 at ssh/one" {
		t.Fatalf("dir %s, summary %q", r.Dir, r.Summary)
	}
	if got := r.Files; len(got) != 1 || got["branch.txt"] != "remote branch" {
		t.Fatalf("files read at the site: %v", got)
	}
	if r.Sandbox == nil || len(r.Sandbox.Write) != 1 || r.Sandbox.Write[0] != r.Dir || len(r.Sandbox.ReadOnly) != 3 {
		t.Fatalf("sandbox needs %+v", r.Sandbox)
	}
	// It follows the remote's branch of the Work's name, its remote is the
	// repository and its hooks and info directories exist for the sandbox.
	if runGit(t, r.Dir, "rev-parse", "--abbrev-ref", "@{upstream}") != "origin/agent/work-W1" || runGit(t, r.Dir, "remote", "get-url", "origin") != "file://"+f.origin {
		t.Fatal("the clone doesn't track the remote branch")
	}
	for _, d := range []string{"hooks", "info"} {
		if !exists(filepath.Join(r.Dir, ".git", d)) {
			t.Fatalf(".git/%s missing", d)
		}
	}
	if strings.Contains(runGit(t, r.Dir, "branch", "--list"), " main") {
		t.Fatal("the clone kept the remote's default branch")
	}

	// An edit and a commit stay for the next attempt at the same site.
	write(t, r.Dir, "work.txt", "committed")
	runGit(t, r.Dir, "add", "work.txt")
	runGit(t, r.Dir, "commit", "-qm", "work")
	write(t, r.Dir, "a.txt", "editing")
	log.Reset()
	again, err := f.acquireAt("ssh/one", owner("W1", "x2"), c, extension.ResourceRequest{Log: &log, Sandboxed: true})
	if err != nil {
		t.Fatal(err)
	}
	if aw := syncOf(t, again); again.Ref != r.Ref || !aw.Reused || aw.Dirty != 1 || !strings.Contains(log.String(), "reusing") {
		t.Fatalf("reuse: %+v %s", aw, log.String())
	}
	if read(t, filepath.Join(r.Dir, "a.txt")) != "editing" || runGit(t, r.Dir, "log", "-1", "--format=%s") != "work" {
		t.Fatal("reuse reset the clone")
	}
	// Lookup names the site; the launch placed there checks it.
	got, err := extension.BindResources(f.provider, owner("W1", "x3"), c).Lookup(context.Background(), r.Ref)
	if err != nil || got.Site != "ssh/one" || got.Dir != r.Dir {
		t.Fatalf("lookup: %+v %v", got, err)
	}
}

// missing is how many of the objects the clone at dir reaches it doesn't
// have.
func missing(t *testing.T, dir string) int {
	t.Helper()
	return strings.Count("\n"+runGit(t, dir, "rev-list", "--objects", "--all", "--missing=print"), "\n?")
}

// With clone_filter, a clone leaves out what the checkout doesn't need, and
// git in it fetches that when a command does. The provider's own look at it
// needs none of it, so it works with the repository out of reach, and never
// runs what the clone's config says serves it.
func TestPartialCloneAtSite(t *testing.T) {
	for _, filter := range []string{"blob:none", "blob:limit=1", "tree:0"} {
		t.Run(filter, func(t *testing.T) {
			f := newSiteFixture(t)
			lines := strings.Repeat("a line of the file\n", 50)
			write(t, f.root, "a.txt", lines+"v2\n")
			runGit(t, f.root, "commit", "-qam", "two")
			write(t, f.root, "a.txt", lines+"v3\n")
			runGit(t, f.root, "commit", "-qam", "three")
			runGit(t, f.root, "push", "-q", "origin", "main")
			runGit(t, f.origin, "config", "uploadpack.allowFilter", "true")
			c := repoCfg(f.origin, map[string]any{"clone_filter": filter})
			var log strings.Builder
			r, err := f.acquireAt("ssh/one", owner("W1", "x1"), c, extension.ResourceRequest{Log: &log, Sandboxed: true})
			if err != nil {
				t.Fatalf("%v\n%s", err, log.String())
			}
			if read(t, filepath.Join(r.Dir, "a.txt")) != lines+"v3\n" || missing(t, r.Dir) == 0 || !strings.Contains(log.String(), filter) {
				t.Fatalf("a partial clone with its files, and %d objects left out:\n%s", missing(t, r.Dir), log.String())
			}
			if runGit(t, r.Dir, "rev-list", "--count", "HEAD") != "3" {
				t.Fatal("the clone lacks the commit history")
			}

			// A rename staged against a commit whose contents aren't here.
			runGit(t, r.Dir, "reset", "-q", "--soft", "HEAD~1")
			runGit(t, r.Dir, "mv", "a.txt", "renamed.txt")
			away, ran := f.origin+"-away", filepath.Join(f.dir, "ran")
			writeProgram(t, filepath.Join(f.dir, "upload-pack"), "#!/bin/sh\ntouch "+ran+"\nexec git-upload-pack \"$@\"\n")
			runGit(t, r.Dir, "config", "remote.origin.uploadpack", filepath.Join(f.dir, "upload-pack"))
			if err := os.Rename(f.origin, away); err != nil {
				t.Fatal(err)
			}
			site := f.sites["ssh/one"]
			for _, bin := range []string{"", filepath.Dir(oldGit(t, filepath.Join(f.dir, "old")))} {
				site.bin = bin
				got, err := f.provider.info(context.Background(), site, lease{Path: r.Dir, Remote: "origin", Base: "main"})
				if err != nil || !got.valid || exists(ran) {
					t.Fatalf("git in %q: info %+v, %v; ran the clone's upload-pack %v", bin, got, err, exists(ran))
				}
				// Directory listings are left out too with tree:0, so there it
				// can't say, and the clone is kept as one it can't read.
				if want := (siteInfo{head: got.head, snapshot: runGit(t, r.Dir, "rev-parse", "HEAD"), upstream: runGit(t, r.Dir, "rev-parse", "origin/main"), branch: "agent/work-W1", dirty: 2, valid: true}); filter != "tree:0" && got != want {
					t.Fatalf("git in %q: info %+v, want %+v", bin, got, want)
				}
				if got.kept() == "" {
					t.Fatal("a clone with a staged rename would be removed")
				}
			}
			site.bin = ""
			if err := os.Rename(away, f.origin); err != nil {
				t.Fatal(err)
			}
			runGit(t, r.Dir, "config", "--unset", "remote.origin.uploadpack")

			// The run's git fetches what a command needs, and the clone's
			// config, which a sandbox keeps read-only, stays as it was.
			runGit(t, r.Dir, "reset", "-q", "--hard", "origin/main")
			before := read(t, filepath.Join(r.Dir, ".git", "config"))
			if out := runGit(t, r.Dir, "log", "-p", "--format=%s"); !strings.Contains(out, "+v2") {
				t.Fatalf("log -p: %s", out)
			}
			if missing(t, r.Dir) != 0 || read(t, filepath.Join(r.Dir, ".git", "config")) != before {
				t.Fatalf("%d objects still left out; config\n%s", missing(t, r.Dir), read(t, filepath.Join(r.Dir, ".git", "config")))
			}
		})
	}
}

// A repository whose server can't filter is cloned whole.
func TestPartialCloneFromAServerThatCannotFilter(t *testing.T) {
	f := newSiteFixture(t)
	r, err := f.acquireAt("ssh/one", owner("W1", "x1"), repoCfg(f.origin, map[string]any{"clone_filter": "blob:none"}), extension.ResourceRequest{})
	if err != nil || missing(t, r.Dir) != 0 {
		t.Fatalf("%v; %d objects left out", err, missing(t, r.Dir))
	}
}

// A clone at a site its Git host didn't answer is an outage of that host too,
// and a site that didn't answer is still the site's.
func TestGitHostOutageAtSite(t *testing.T) {
	for name, c := range refusals {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSiteFixture(t)
			h := f.serve()
			config, _ := json.Marshal(map[string]any{"repository": h.URL + "/origin.git"})
			at := domain.Payload{Schema: "core.config.resource.v1", Data: config}
			h.status.Store(c.status)
			_, err := f.acquireAt("ssh/one", owner("W1", "x1"), at, extension.ResourceRequest{})
			outageOf(t, err, h.URL, c.outage)
			h.status.Store(0)
			if _, err = f.acquireAt("ssh/one", owner("W1", "x1"), at, extension.ResourceRequest{}); err != nil {
				t.Fatalf("once it answers: %v", err)
			}
			f.sites["ssh/two"].setDown(true)
			_, err = f.acquireAt("ssh/two", owner("W2", "x2"), at, extension.ResourceRequest{})
			if !errors.Is(err, extension.ErrSiteUnavailable) {
				t.Fatalf("a site that is down: %v", err)
			}
			outageOf(t, err, h.URL, false)
		})
	}
}

// A clone made before its repository was renamed follows the config's new
// URL at the Work's next run, which pushes the same branch there.
func TestCloneFollowsRenamedRepository(t *testing.T) {
	f := newSiteFixture(t)
	acquire := func(execution, origin string) (extension.Resource, string) {
		t.Helper()
		var log strings.Builder
		r, err := f.acquireAt("ssh/one", owner("W1", execution), repoCfg(origin, nil), extension.ResourceRequest{Log: &log, Sandboxed: true})
		if err != nil {
			t.Fatalf("%v\n%s", err, log.String())
		}
		return r, log.String()
	}
	r, _ := acquire("x1", f.origin)
	write(t, r.Dir, "work.txt", "committed")
	runGit(t, r.Dir, "add", "work.txt")
	runGit(t, r.Dir, "commit", "-qm", "work")
	write(t, r.Dir, "a.txt", "editing")
	head, branch := runGit(t, r.Dir, "rev-parse", "HEAD"), syncOf(t, r).Branch

	renamed := f.origin + "-renamed"
	if err := os.Rename(f.origin, renamed); err != nil {
		t.Fatal(err)
	}
	again, log := acquire("x2", renamed)
	if w := syncOf(t, again); again.Ref != r.Ref || !w.Reused || w.Branch != branch || w.Dirty != 1 {
		t.Fatalf("reuse: %+v", w)
	}
	if !strings.Contains(log, "pointed the clone's remote origin at it") {
		t.Fatalf("the run's log doesn't say the remote moved:\n%s", log)
	}
	if runGit(t, r.Dir, "rev-parse", "HEAD") != head || read(t, filepath.Join(r.Dir, "a.txt")) != "editing" {
		t.Fatal("following the rename changed the clone's commits or edits")
	}
	runGit(t, r.Dir, "push", "-q", "origin", "HEAD")
	if got := runGit(t, renamed, "rev-parse", "refs/heads/"+branch); got != head {
		t.Fatalf("the renamed repository has %s at %s, want %s", got, branch, head)
	}
	if _, log := acquire("x3", renamed); strings.Contains(log, "repository is now") {
		t.Fatalf("the rename was handled again:\n%s", log)
	}
}

// A remote someone changed in the clone is left as it is.
func TestRenamedRepositoryLeavesAChangedRemote(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"another URL", []string{"remote", "set-url", "origin", "file:///srv/fork"}},
		{"a push URL", []string{"remote", "set-url", "--push", "origin", "file:///srv/fork"}},
		{"a second URL", []string{"remote", "set-url", "--add", "origin", "file:///srv/fork"}},
		{"removed", []string{"remote", "remove", "origin"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSiteFixture(t)
			r, err := f.acquireAt("ssh/one", owner("W1", "x1"), repoCfg(f.origin, nil), extension.ResourceRequest{})
			if err != nil {
				t.Fatal(err)
			}
			runGit(t, r.Dir, tc.args...)
			before := read(t, filepath.Join(r.Dir, ".git", "config"))
			var log strings.Builder
			if _, err := f.acquireAt("ssh/one", owner("W1", "x2"), repoCfg(f.origin+"-renamed", nil), extension.ResourceRequest{Log: &log}); err != nil {
				t.Fatal(err)
			}
			if after := read(t, filepath.Join(r.Dir, ".git", "config")); after != before {
				t.Fatalf("the clone's config changed:\n%s\nwas\n%s", after, before)
			}
			if !strings.Contains(log.String(), "left it as it is") {
				t.Fatalf("the run's log doesn't say the remote was left:\n%s", log.String())
			}
		})
	}
}

// A new branch starts at the remote's HEAD and is set to push to its own
// name; setup runs at the site once per change of its inputs.
func TestSetupAtSite(t *testing.T) {
	f := newSiteFixture(t)
	write(t, f.root, "deps.lock", "v1")
	runGit(t, f.root, "add", "deps.lock")
	runGit(t, f.root, "commit", "-qm", "lock")
	runGit(t, f.root, "push", "-q", "origin", "main")
	c := repoCfg(f.origin, map[string]any{"setup": `echo ran >> setup.log; test "$GIT_CONFIG_VALUE_0" = false`, "setup_when": []string{"deps.lock"}})
	var log strings.Builder
	var steps []string
	said := func(step string) { steps = append(steps, step) }
	r, err := f.acquireAt("ssh/one", owner("W2", "x1"), c, extension.ResourceRequest{Log: &log, Sandboxed: true, Step: said})
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	if w := syncOf(t, r); !w.SetupRan || w.Base != "main" || read(t, filepath.Join(r.Dir, "setup.log")) != "ran\n" {
		t.Fatalf("setup: %+v %s", w, log.String())
	}
	if runGit(t, r.Dir, "config", "branch.agent/work-W2.merge") != "refs/heads/agent/work-W2" {
		t.Fatal("a new branch has no upstream of its own name")
	}
	if !slices.Equal(steps, []string{"cloning the repository", "running setup"}) {
		t.Fatalf("steps %q", steps)
	}
	steps = nil
	r2, err := f.acquireAt("ssh/one", owner("W2", "x2"), c, extension.ResourceRequest{Sandboxed: true, Step: said})
	if err != nil || syncOf(t, r2).SetupRan {
		t.Fatalf("setup ran again with nothing changed: %v", err)
	}
	if len(steps) != 0 {
		t.Fatalf("a reused clone with nothing to set up said %q", steps)
	}
	write(t, r.Dir, "deps.lock", "v2")
	r3, err := f.acquireAt("ssh/one", owner("W2", "x3"), c, extension.ResourceRequest{Sandboxed: true})
	if err != nil || !syncOf(t, r3).SetupRan || read(t, filepath.Join(r.Dir, "setup.log")) != "ran\nran\n" {
		t.Fatalf("setup didn't run after its input changed: %v", err)
	}

	failing := repoCfg(f.origin, map[string]any{"setup": "exit 3"})
	if _, err := f.acquireAt("ssh/one", owner("W3", "x1"), failing, extension.ResourceRequest{Sandboxed: true}); !errors.Is(err, extension.ErrResourceSetup) {
		t.Fatalf("failing setup: %v, want ErrResourceSetup", err)
	}
}

// When the Work completes, its workspace at the site goes unless it holds
// what no remote has: then it is kept for retain_failed_seconds as
// unpushed or uncommitted, and removed after. An unreachable site is
// retried.
func TestReconcileAtSite(t *testing.T) {
	f := newSiteFixture(t)
	c := repoCfg(f.origin, nil)
	done := extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, ExecutionSucceeded: true, WorkDone: true, WorkSucceeded: true}

	clean, err := f.acquireAt("ssh/one", owner("W1", "x1"), c, extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	unpushed, err := f.acquireAt("ssh/one", owner("W2", "y1"), c, extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	write(t, unpushed.Dir, "work.txt", "x")
	runGit(t, unpushed.Dir, "add", "work.txt")
	runGit(t, unpushed.Dir, "commit", "-qm", "unpushed")
	f.set("x1", done)
	f.set("y1", done)

	f.sites["ssh/one"].setDown(true)
	if _, err := f.provider.Reconcile(context.Background(), f.status1); err == nil {
		t.Fatal("reconcile with the site down reported no error")
	}
	if !exists(clean.Dir) || !exists(unpushed.Dir) {
		t.Fatal("a workspace went while its site was down")
	}
	// While it backs off, the down site isn't tried again, so it holds up
	// no other lease.
	tries := f.sites["ssh/one"].runs()
	if report := f.reconcile(); f.sites["ssh/one"].runs() != tries || len(report.Attention) != 2 {
		t.Fatalf("the site was tried again within its backoff: %+v", report)
	}
	f.sites["ssh/one"].setDown(false)
	f.advance(2 * time.Minute)
	report := f.reconcile()
	if exists(clean.Dir) || !exists(unpushed.Dir) || report.Removed != 1 || report.Retained != 1 {
		t.Fatalf("report %+v: clean %v, unpushed %v", report, exists(clean.Dir), exists(unpushed.Dir))
	}
	if a := report.Attention; len(a) != 1 || a[0].Code != keptUnpushed {
		t.Fatalf("attention %+v", a)
	}
	f.advance(25 * time.Hour)
	if report := f.reconcile(); exists(unpushed.Dir) || report.Removed != 1 {
		t.Fatalf("retention over: %+v, still there %v", report, exists(unpushed.Dir))
	}
	if all, _ := f.provider.leases(); len(all) != 0 {
		t.Fatalf("leases left: %+v", all)
	}
}

// With retain_failed_seconds 0 a failed Work's clone at a site goes at once, but
// one with commits no remote has is still kept a day.
func TestFailedRunIsNotKeptAtSite(t *testing.T) {
	f := newSiteFixture(t)
	c := repoCfg(f.origin, map[string]any{"retain_failed_seconds": 0})
	clean, err := f.acquireAt("ssh/one", owner("W1", "x1"), c, extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	unpushed, err := f.acquireAt("ssh/one", owner("W2", "y1"), c, extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	write(t, unpushed.Dir, "work.txt", "x")
	runGit(t, unpushed.Dir, "add", "work.txt")
	runGit(t, unpushed.Dir, "commit", "-qm", "unpushed")
	failed := extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, WorkDone: true}
	f.set("x1", failed)
	f.set("y1", failed)
	f.reconcile()
	if f.reconcile(); exists(clean.Dir) || !exists(unpushed.Dir) {
		t.Fatalf("after the runs: clean %v, unpushed %v", exists(clean.Dir), exists(unpushed.Dir))
	}
	f.advance(25 * time.Hour)
	if report := f.reconcile(); exists(unpushed.Dir) || report.Removed != 1 {
		t.Fatalf("a day later: %+v", report)
	}
}

// A Work placed at another site gets a new clone there. The one it had
// is removed when it holds nothing a remote lacks; otherwise it keeps a
// lease of its own, which Reconcile reports and removes as any workspace
// at a site, and which the Work takes back if it returns there first.
func TestWorkMovesSite(t *testing.T) {
	f := newSiteFixture(t)
	// The two sites share this machine's disk, so the first site's clone
	// is moved aside while the second makes its own at the same path, and
	// swapped back when the first is asked again.
	c := repoCfg(f.origin, nil)
	r, err := f.acquireAt("ssh/one", owner("W1", "x1"), c, extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	write(t, r.Dir, "edit.txt", "x")
	aside := r.Dir + ".one"
	var log strings.Builder
	f.sites["ssh/one"].setDown(true)
	moved, err := f.acquireAtAside("ssh/two", owner("W1", "x2"), c, &log, r.Dir, aside)
	if err != nil {
		t.Fatal(err)
	}
	if moved.Site != "ssh/two" || moved.Ref != r.Ref || syncOf(t, moved).Reused || !strings.Contains(log.String(), "couldn't be reached and is left there") {
		t.Fatalf("moved: %+v\n%s", moved, log.String())
	}
	left, ok, err := f.provider.load(leftRef(r.Ref, "ssh/one"))
	if err != nil || !ok || left.Site != "ssh/one" || left.State != stateCleanupFailed || left.Path != r.Dir {
		t.Fatalf("the left workspace's lease: %+v %v %v", left, ok, err)
	}
	// Once its site answers, Reconcile finds the edit and retains it.
	f.sites["ssh/one"].setDown(false)
	f.advance(2 * time.Minute)
	swap(t, r.Dir, aside)
	report := f.reconcile()
	if a := report.Attention; report.Retained != 1 || len(a) != 1 || a[0].Ref != left.Ref || a[0].Code != keptUncommitted {
		t.Fatalf("report %+v", report)
	}
	// Back at the first site, the Work takes its clone back with the edit.
	log.Reset()
	back, err := f.acquireAt("ssh/one", owner("W1", "x3"), c, extension.ResourceRequest{Log: &log})
	if err != nil {
		t.Fatal(err)
	}
	if back.Site != "ssh/one" || !syncOf(t, back).Reused || read(t, filepath.Join(r.Dir, "edit.txt")) != "x" || !strings.Contains(log.String(), "took back") {
		t.Fatalf("back: %+v\n%s", back, log.String())
	}
	if _, ok, _ := f.provider.load(leftRef(r.Ref, "ssh/one")); ok {
		t.Fatal("the left lease outlived being taken back")
	}
}

// acquireAtAside acquires at site with the clone at path moved to aside
// for the call and its own moved back after: two sites on one disk.
func (f *siteFixture) acquireAtAside(site string, o extension.ResourceOwner, config domain.Payload, log *strings.Builder, path, aside string) (extension.Resource, error) {
	if err := os.Rename(path, aside); err != nil {
		f.t.Fatal(err)
	}
	return f.acquireAt(site, o, config, extension.ResourceRequest{Log: log})
}

// swap exchanges the directories at a and b.
func swap(t *testing.T, a, b string) {
	t.Helper()
	tmp := a + ".swap"
	for _, m := range [][2]string{{a, tmp}, {b, a}, {tmp, b}} {
		if err := os.Rename(m[0], m[1]); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *siteFixture) status1(_ context.Context, o extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status[o.ExecutionID], nil
}

// A site that hangs costs Reconcile one bounded wait, then backs off, and
// holds up no other lease.
//
// The lease's deadline is the test's to end, the moment the site hangs, so
// nothing waits on real time. Leases are reconciled in an order their
// owners decide, so the two owners take a turn at the hanging site: in one
// case or the other the hanging lease goes first, and a budget shared
// between leases would be spent before the healthy one's turn.
func TestReconcileAtAHangingSite(t *testing.T) {
	for _, tc := range []struct{ name, stuckWork, fineWork string }{
		{"W1 hangs", "W1", "W2"},
		{"W2 hangs", "W2", "W1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSiteFixture(t)
			c := repoCfg(f.origin, nil)
			done := extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, ExecutionSucceeded: true, WorkDone: true, WorkSucceeded: true}
			stuck, err := f.acquireAt("ssh/one", owner(tc.stuckWork, "x1"), c, extension.ResourceRequest{})
			if err != nil {
				t.Fatal(err)
			}
			fine, err := f.acquireAt("ssh/two", owner(tc.fineWork, "y1"), c, extension.ResourceRequest{})
			if err != nil {
				t.Fatal(err)
			}
			f.set("x1", done)
			f.set("y1", done)
			// Reconcile takes leases one at a time, so expire is the bound
			// of the lease now running.
			var expire context.CancelFunc
			f.provider.reconcileBound = func(ctx context.Context) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(ctx)
				expire = cancel
				return ctx, cancel
			}
			site := f.sites["ssh/one"]
			site.mu.Lock()
			site.hang, site.onHang = true, func() { expire() }
			site.mu.Unlock()
			report, _ := f.provider.Reconcile(context.Background(), f.status1)
			if exists(fine.Dir) || report.Removed != 1 || !exists(stuck.Dir) {
				t.Fatalf("report %+v: the other site's clone stayed %v", report, exists(fine.Dir))
			}
			tries := site.runs()
			if _, err := f.provider.Reconcile(context.Background(), f.status1); err != nil || site.runs() != tries {
				t.Fatalf("the hanging site was tried again within its backoff: %v", err)
			}
		})
	}
}

// Without a test's bound, a lease's site commands have siteReconcileTimeout.
func TestReconcileBoundIsTheTimeout(t *testing.T) {
	ctx, cancel := (&Provider{}).boundReconcile(context.Background())
	defer cancel()
	left := time.Until(mustDeadline(t, ctx))
	if left <= 0 || left > siteReconcileTimeout {
		t.Fatalf("a lease's bound has %s left, want at most %s", left, siteReconcileTimeout)
	}
}

func mustDeadline(t *testing.T, ctx context.Context) time.Time {
	t.Helper()
	d, ok := ctx.Deadline()
	if !ok {
		t.Fatal("a lease's site commands have no deadline")
	}
	return d
}

// killSiteGit puts a git before the site's own. The function it returns makes
// that git's nth command from then on be killed; with 0, none starts.
func killSiteGit(t *testing.T, f *siteFixture) func(n int) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin, count := filepath.Join(f.dir, "bin"), filepath.Join(f.dir, "count")
	t.Setenv("PATH", bin+string(filepath.ListSeparator)+os.Getenv("PATH"))
	return func(n int) {
		t.Helper()
		script := "#!/bin/sh\nexit 127\n"
		if n > 0 {
			script = fmt.Sprintf("#!/bin/sh\necho x >> %s\n[ $(wc -l < %s) -eq %d ] && kill -9 $$\nexec %s \"$@\"\n", count, count, n, real)
		}
		_ = os.Remove(count)
		if err := os.RemoveAll(filepath.Join(bin, "git")); err != nil {
			t.Fatal(err)
		}
		writeProgram(t, filepath.Join(bin, "git"), script)
	}
}

// Whatever git command of reading a clone at a site is killed, or git not
// being there at all, the clone's work is never read as nothing: it is
// neither removed with it nor made again over it.
func TestSiteSurvivesGitNotAnswering(t *testing.T) {
	f := newSiteFixture(t)
	o := owner("W1", "x1")
	r, err := f.acquireAt("ssh/one", o, repoCfg(f.origin, nil), extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	write(t, r.Dir, "work.txt", "x")
	runGit(t, r.Dir, "add", "work.txt")
	runGit(t, r.Dir, "commit", "-qm", "unpushed")
	l, _, err := f.provider.load(r.Ref)
	if err != nil {
		t.Fatal(err)
	}
	kill := killSiteGit(t, f)
	for n := 0; n <= 5; n++ {
		kill(n)
		kept, err := f.provider.removeAtSite(context.Background(), &l, false)
		if err == nil && kept == "" || !exists(filepath.Join(r.Dir, "work.txt")) {
			t.Fatalf("git command %d killed: kept %q, %v", n, kept, err)
		}
	}
}

// A remote someone changed stays theirs when git can't say what it is, and
// the rename is tried again at the next acquisition.
func TestRenamedRepositorySurvivesGitNotAnswering(t *testing.T) {
	f := newSiteFixture(t)
	r, err := f.acquireAt("ssh/one", owner("W1", "x1"), repoCfg(f.origin, nil), extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, r.Dir, "remote", "set-url", "--push", "origin", "file:///srv/fork")
	before := read(t, filepath.Join(r.Dir, ".git", "config"))
	l, _, err := f.provider.load(r.Ref)
	if err != nil {
		t.Fatal(err)
	}
	c, was := Config{Repository: "file://" + f.origin + "-renamed"}, l.Repository
	kill := killSiteGit(t, f)
	for n := 0; n <= 3; n++ {
		kill(n)
		var log strings.Builder
		if err := f.provider.repointAtSite(context.Background(), c, f.sites["ssh/one"], &l, &log); err != nil {
			t.Fatal(err)
		}
		if after := read(t, filepath.Join(r.Dir, ".git", "config")); after != before || l.Repository != was {
			t.Fatalf("git command %d killed: the lease records %s, the clone's config is\n%s", n, l.Repository, after)
		}
		if !strings.Contains(log.String(), "couldn't point the remote") {
			t.Fatalf("git command %d killed: %s", n, log.String())
		}
	}
}

// What is at a clone's path at a site but isn't the clone any more is kept
// under a lease of its own until its retention is over.
func TestBrokenCloneAtSiteIsSetAside(t *testing.T) {
	f := newSiteFixture(t)
	c, o := repoCfg(f.origin, nil), owner("W1", "x1")
	r, err := f.acquireAt("ssh/one", o, c, extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	write(t, r.Dir, "a.txt", "editing")
	write(t, r.Dir, ".git/commondir", "elsewhere")
	again, err := f.acquireAt("ssh/one", o, c, extension.ResourceRequest{})
	if err != nil || !again.Created || again.Dir != r.Dir || read(t, filepath.Join(r.Dir, "a.txt")) != "v1" {
		t.Fatalf("made again: %+v, %v", again, err)
	}
	f.set("x1", extension.ResourceOwnerStatus{Known: true})
	a := f.reconcile().Attention
	if len(a) != 1 || a[0].Code != "set_aside" || a[0].RetainUntil.IsZero() {
		t.Fatalf("attention %+v", a)
	}
	kept := filepath.Join(f.provider.o.StateDir, "workspaces", a[0].Ref)
	if read(t, filepath.Join(kept, "a.txt")) != "editing" {
		t.Fatal("the edit wasn't kept")
	}
	f.advance(25 * time.Hour)
	if f.reconcile(); exists(kept) || !exists(r.Dir) {
		t.Fatal("retention over removed the wrong clone")
	}
}

// A finished Work's directory that isn't its clone any more may still hold
// work, so it is kept, and tracked, until its retention is over.
func TestBrokenCloneAtSiteIsRetained(t *testing.T) {
	f := newSiteFixture(t)
	r, err := f.acquireAt("ssh/one", owner("W1", "x1"), repoCfg(f.origin, nil), extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	write(t, r.Dir, ".git/commondir", "elsewhere")
	f.set("x1", extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, ExecutionSucceeded: true, WorkDone: true, WorkSucceeded: true})
	for range 2 {
		a := f.reconcile().Attention
		if len(a) != 1 || a[0].Ref != r.Ref || a[0].State != stateRetained || a[0].Code != keptUnreadable || !exists(r.Dir) {
			t.Fatalf("attention %+v", a)
		}
	}
	f.advance(25 * time.Hour)
	f.reconcile()
	if _, ok, _ := f.provider.load(r.Ref); ok || exists(r.Dir) {
		t.Fatal("still there after its retention")
	}
}
