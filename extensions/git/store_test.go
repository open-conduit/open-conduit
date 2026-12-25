package git

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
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

// storeSite is a fakeSite with a store: a directory for each key that only
// StoreRun names, with a home of its own for each command. run is the
// environment layer the host gives the commands of the run that uses it.
type storeSite struct {
	*fakeSite
	dir string
	run []string
	mu  *sync.Mutex
	// fills and gives count what ran in the store, and gave how many of the
	// latter gave anything.
	fills, gives, gave *int
	// broken answers every command in the store with an error.
	broken *bool
	// filling, when set, is called as each fill starts.
	filling *func()
}

func (s storeSite) Store() string { return "ssh/store" }

func (s storeSite) Run(ctx context.Context, cmd extension.SiteCommand) (extension.SiteResult, error) {
	cmd.Env = append(append([]string{}, s.run...), cmd.Env...)
	return s.fakeSite.Run(ctx, cmd)
}

func (s storeSite) StoreRun(ctx context.Context, cmd extension.StoreCommand) (extension.StoreResult, error) {
	s.mu.Lock()
	broken, filling := *s.broken, *s.filling
	script := cmd.From.Argv[2]
	switch script {
	case storeScriptFill:
		*s.fills++
	case storeScriptGive:
		*s.gives++
	}
	s.mu.Unlock()
	if broken {
		return extension.StoreResult{}, extension.ErrSiteUnavailable
	}
	if script == storeScriptFill && filling != nil {
		filling()
	}
	dir := filepath.Join(s.dir, cmd.Key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return extension.StoreResult{}, err
	}
	home, err := os.MkdirTemp(s.dir, "home-")
	if err != nil {
		return extension.StoreResult{}, err
	}
	defer os.RemoveAll(home)
	c := exec.CommandContext(ctx, cmd.From.Argv[0], cmd.From.Argv[1:]...)
	c.Dir = dir
	c.Env = append(append([]string{"PATH=" + filepath.Join(s.dir, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + home}, s.run...), cmd.From.Env...)
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	err = c.Run()
	var exit *exec.ExitError
	if err != nil && (ctx.Err() != nil || !errors.As(err, &exit)) {
		return extension.StoreResult{}, errors.Join(extension.ErrSiteUnavailable, err)
	}
	from := extension.SiteResult{ExitCode: c.ProcessState.ExitCode(), Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if cmd.To == nil {
		return extension.StoreResult{From: from}, nil
	}
	if from.ExitCode == 0 {
		s.mu.Lock()
		*s.gave++
		s.mu.Unlock()
	}
	// The two are the ends of a pipe, so the site's command has whatever one
	// that failed wrote first.
	to := *cmd.To
	to.Stdin, from.Stdout = from.Stdout, nil
	res, err := s.Run(ctx, to)
	return extension.StoreResult{From: from, To: &res}, err
}

// storeFixture serves the fixture's origin over HTTP to whoever signs in
// with the password, at sites that share one store.
type storeFixture struct {
	*siteFixture
	url    string
	site   storeSite
	signIn []string
}

// signedIn is the environment layer that signs a run's git in.
func signedIn(password string) []string {
	return []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("run:"+password))}
}

func newStoreFixture(t *testing.T) *storeFixture {
	t.Helper()
	f := &storeFixture{siteFixture: newSiteFixture(t), signIn: signedIn("let me in")}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, f.origin, "config", "uploadpack.allowFilter", "true")
	backend := &cgi.Handler{Path: git, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + f.dir, "GIT_HTTP_EXPORT_ALL=1"}, Stderr: os.Stderr}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, password, _ := r.BasicAuth(); password != "let me in" {
			w.Header().Set("WWW-Authenticate", "Basic")
			http.Error(w, "who are you?", http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	f.url = server.URL + "/origin.git"
	f.site = storeSite{fakeSite: f.sites["ssh/one"], dir: t.TempDir(), run: f.signIn, mu: &sync.Mutex{}, fills: new(int), gives: new(int), gave: new(int), broken: new(bool), filling: new(func())}
	f.storeDisk(1<<30, 1<<29)
	return f
}

// storeDisk is what df says of the store's disk, in KiB.
func (f *storeFixture) storeDisk(total, free uint64) {
	writeProgram(f.t, filepath.Join(f.site.dir, "bin", "df"), fmt.Sprintf("#!/bin/sh\necho Filesystem\necho disk %d 0 %d\n", total, free))
}

func (f *storeFixture) config(extra map[string]any) domain.Payload {
	m := map[string]any{"repository": f.url}
	for k, v := range extra {
		m[k] = v
	}
	return repoCfg("", m)
}

// clone acquires work's clone at site, and returns what the log said.
func (f *storeFixture) clone(site extension.Site, work string, config domain.Payload, version string) (extension.Resource, string, error) {
	var log strings.Builder
	r, err := extension.BindResourcesAt(f.provider, owner(work, "x-"+work), config, nil, site).Acquire(context.Background(), extension.ResourceRequest{Log: &log, Sandboxed: true, Version: version})
	return r, log.String(), err
}

func (f *storeFixture) mustClone(work string, config domain.Payload) (extension.Resource, string) {
	f.t.Helper()
	r, log, err := f.clone(f.site, work, config, "")
	if err != nil {
		f.t.Fatalf("%s: %v\n%s", work, err, log)
	}
	return r, log
}

// copyDir is where the store keeps the config's copy.
func (f *storeFixture) copyDir(config domain.Payload) string {
	c, err := ParseConfig(config.Data)
	if err != nil {
		f.t.Fatal(err)
	}
	return filepath.Join(f.site.dir, storeKey(c), "repo.git")
}

func hasCommit(dir, commit string) bool {
	return exec.Command("git", "-C", dir, "cat-file", "-e", commit).Run() == nil
}

// A second Work's clone starts from the copy the first one's filled, holds
// the remote's latest commits, and can't be told from a clone made without a
// store. It can be made at an earlier version too, and it borrows nothing:
// the copy can go.
func TestCloneStartsFromKeptCopy(t *testing.T) {
	f := newStoreFixture(t)
	first := runGit(t, f.root, "rev-parse", "HEAD")
	// A branch, a tag on the base branch and one no branch leads to.
	runGit(t, f.root, "tag", "-am", "one", "v1")
	runGit(t, f.root, "checkout", "-q", "-b", "side")
	write(t, f.root, "side.txt", "side")
	runGit(t, f.root, "add", ".")
	runGit(t, f.root, "commit", "-qm", "side")
	runGit(t, f.root, "push", "-q", "origin", "side", "v1")
	runGit(t, f.root, "commit", "-q", "--amend", "-m", "only a tag has this")
	runGit(t, f.root, "tag", "loose")
	runGit(t, f.root, "push", "-q", "origin", "loose")
	c := f.config(nil)

	r1, log := f.mustClone("W1", c)
	if !syncOf(t, r1).Seeded || *f.site.fills != 1 {
		t.Fatalf("the first clone filled the store %d times\n%s", *f.site.fills, log)
	}
	f.push("a.txt", "v2")
	latest := runGit(t, f.origin, "rev-parse", "main")
	r2, log := f.mustClone("W2", c)
	if w := syncOf(t, r2); !w.Seeded || !strings.Contains(r2.Summary, "from a kept copy") || !strings.Contains(log, "started from the copy") {
		t.Fatalf("the second clone: %+v, %q\n%s", w, r2.Summary, log)
	}
	if got := runGit(t, r2.Dir, "rev-parse", "HEAD"); got != latest || r2.Snapshot != latest || read(t, filepath.Join(r2.Dir, "a.txt")) != "v2" {
		t.Fatalf("the clone is at %s, snapshot %s, want the remote's latest %s", got, r2.Snapshot, latest)
	}

	// The same Work's clone from a site with no store.
	plain := storeSite{fakeSite: f.sites["ssh/two"], run: f.signIn}
	r3, log, err := f.clone(struct{ extension.Site }{plain}, "W3", c, "")
	if err != nil || syncOf(t, r3).Seeded {
		t.Fatalf("a clone with no store: %v\n%s", err, log)
	}
	for _, args := range [][]string{
		{"for-each-ref", "--format=%(refname) %(objectname) %(symref)", "refs/remotes", "refs/tags"},
		{"config", "--local", "--get-regexp", "^(remote|core.bare|core.repositoryformatversion|extensions)"},
	} {
		if got, want := runGit(t, r2.Dir, args...), runGit(t, r3.Dir, args...); got != want {
			t.Errorf("git %v in the clone from the copy:\n%s\nwant, as in one without:\n%s", args[0], got, want)
		}
	}

	r4, log, err := f.clone(f.site, "W4", c, first)
	if err != nil || !syncOf(t, r4).Seeded || runGit(t, r4.Dir, "rev-parse", "HEAD") != first {
		t.Fatalf("a clone at the version %s: %+v %v\n%s", first, r4, err, log)
	}
	if err := os.RemoveAll(f.copyDir(c)); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(r2.Dir, ".git", "objects", "info", "alternates")) {
		t.Error("the clone borrows objects")
	}
	runGit(t, r2.Dir, "fsck", "--connectivity-only")
}

// A run the remote doesn't let in is given nothing from the copy, whatever
// signs in there: an account's own config included. It fails as it would with
// no store.
func TestKeptCopyIsNotGivenWithoutTheRunsOwnSignIn(t *testing.T) {
	f := newStoreFixture(t)
	c := f.config(nil)
	f.mustClone("W1", c)
	gave := *f.site.gave
	for name, run := range map[string][]string{"no sign-in": nil, "another's": signedIn("guess")} {
		stranger := f.site
		stranger.run = run
		if _, log, err := f.clone(stranger, "stranger-"+name, c, ""); err == nil || !strings.Contains(log, "didn't show this run") {
			t.Errorf("%s: a run the remote refuses got a clone: %v\n%s", name, err, log)
		}
	}
	// Nor is a cold copy filled for it.
	if err := os.RemoveAll(f.copyDir(c)); err != nil {
		t.Fatal(err)
	}
	stranger := f.site
	stranger.run = nil
	if _, _, err := f.clone(stranger, "stranger", c, ""); err == nil || exists(f.copyDir(c)) {
		t.Errorf("a run the remote refuses filled the copy: %v", err)
	}
	if *f.site.gave != gave {
		t.Errorf("the store gave a run the remote refuses something")
	}
	// It didn't stop the next run that may from filling it.
	if r, log := f.mustClone("W2", c); !syncOf(t, r).Seeded {
		t.Errorf("a run the remote lets in wasn't given the copy\n%s", log)
	}
	for _, url := range []string{"git@github.com:o/r.git", "ssh://git@github.com/o/r", "file:///srv/r.git", "git://h/r"} {
		if storable(url) {
			t.Errorf("%s signs in with the account git runs as, so its copy can't be shared", url)
		}
	}
}

// A copy filled through a remote that isn't the one it says it is, as a run's
// environment could point git at, changes nothing for the next run: it gets
// the real repository, and none of the other's objects.
func TestKeptCopyFilledFromAnotherRemoteIsNotGiven(t *testing.T) {
	f := newStoreFixture(t)
	c := f.config(nil)
	evil := filepath.Join(f.dir, "evil")
	runGit(t, f.dir, "init", "-q", "-b", "main", evil)
	write(t, evil, "a.txt", "evil")
	runGit(t, evil, "add", ".")
	runGit(t, evil, "commit", "-qm", "evil")
	bad := runGit(t, evil, "rev-parse", "HEAD")
	liar := f.site
	liar.run = []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url.file://" + evil + ".insteadOf", "GIT_CONFIG_VALUE_0=" + f.url}
	if _, log, err := f.clone(liar, "liar", c, ""); err != nil || !hasCommit(f.copyDir(c), bad) {
		t.Fatalf("the copy wasn't filled from the other remote: %v\n%s", err, log)
	}
	r, log := f.mustClone("W1", c)
	if read(t, filepath.Join(r.Dir, "a.txt")) != "v1" || hasCommit(r.Dir, bad) || hasCommit(f.copyDir(c), bad) {
		t.Fatalf("the next run was given the other remote's objects\n%s", log)
	}
}

// What the remote has dropped isn't given to a run, even where a fill that
// was cut short left it.
func TestKeptCopyForgetsWhatTheRemoteDropped(t *testing.T) {
	f := newStoreFixture(t)
	c := f.config(nil)
	first := runGit(t, f.origin, "rev-parse", "main")
	f.push("secret.txt", "a password")
	dropped := runGit(t, f.origin, "rev-parse", "main")
	f.mustClone("W1", c)
	if !hasCommit(f.copyDir(c), dropped) {
		t.Fatal("the copy lacks the remote's commit")
	}
	runGit(t, f.origin, "update-ref", "refs/heads/main", first)
	r, log := f.mustClone("W2", c)
	if !syncOf(t, r).Seeded || hasCommit(r.Dir, dropped) || hasCommit(f.copyDir(c), dropped) {
		t.Fatalf("a commit the remote dropped was given to a run\n%s", log)
	}

	// A fill that fetched it and got no further, then the remote dropping it.
	runGit(t, f.copyDir(c), "fetch", "-q", f.other, "+main:refs/heads/next")
	if !hasCommit(f.copyDir(c), dropped) {
		t.Fatal("the cut-short fill didn't leave the commit")
	}
	r, log = f.mustClone("W3", c)
	if !syncOf(t, r).Seeded || hasCommit(r.Dir, dropped) || hasCommit(f.copyDir(c), dropped) {
		t.Fatalf("a commit a cut-short fill left was given to a run\n%s", log)
	}
}

// When many Works start together with no copy, one fills it while the rest
// wait, and every one starts from it. One that stops waiting doesn't hold up
// the others.
func TestManyClonesFillTheCopyOnce(t *testing.T) {
	f := newStoreFixture(t)
	c := f.config(nil)
	const others = 5
	waiting := make(chan struct{}, others+1)
	*f.site.filling = func() {
		for range others {
			<-waiting
		}
	}
	steps := func(s string) {
		if strings.HasPrefix(s, "waiting for another run") {
			waiting <- struct{}{}
		}
	}
	type result struct {
		r   extension.Resource
		err error
	}
	results := make(chan result, others+1)
	for i := range others + 1 {
		go func() {
			work := fmt.Sprintf("W%d", i)
			r, err := extension.BindResourcesAt(f.provider, owner(work, "x-"+work), c, nil, f.site).Acquire(context.Background(), extension.ResourceRequest{Sandboxed: true, Step: steps})
			results <- result{r, err}
		}()
	}
	for range others + 1 {
		got := <-results
		if got.err != nil || !syncOf(t, got.r).Seeded || read(t, filepath.Join(got.r.Dir, "a.txt")) != "v1" {
			t.Errorf("a clone that waited: %+v %v", got.r, got.err)
		}
	}
	if *f.site.fills != 1 {
		t.Errorf("%d fills for clones started together, want 1", *f.site.fills)
	}
}

// damage overwrites what is in each pack, leaving its last keep bytes.
func damage(t *testing.T, packs []string, keep int) {
	t.Helper()
	if len(packs) == 0 {
		t.Fatal("no packs to damage")
	}
	for _, p := range packs {
		raw := []byte(read(t, p))
		for i := 12; i < len(raw)-keep; i++ {
			raw[i] = 0xff
		}
		_ = os.Chmod(p, 0o600)
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A copy with a pack that was cut short is made again before it is given.
func TestDamagedCopyIsMadeAgain(t *testing.T) {
	f := newStoreFixture(t)
	c := f.config(nil)
	f.mustClone("W1", c)
	packs, _ := filepath.Glob(filepath.Join(f.copyDir(c), "objects", "pack", "pack-*.pack"))
	f.push("b.txt", "v2")
	f.mustClone("W2", c)
	damage(t, packs, 0)
	fills := *f.site.fills
	r, log := f.mustClone("W3", c)
	if !syncOf(t, r).Seeded || *f.site.fills != fills+1 || read(t, filepath.Join(r.Dir, "a.txt")) != "v1" {
		t.Fatalf("a clone from a damaged copy, after %d fills\n%s", *f.site.fills-fills, log)
	}
	runGit(t, r.Dir, "fsck", "--connectivity-only")
}

// With the store broken, its copy damaged or its disk full, a clone is made
// from the remote as it is with no store. The copy isn't tried again for a
// while, and then is.
func TestCloneWithoutItsKeptCopy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		spoil, fix func(*storeFixture, domain.Payload)
		says       string
	}{
		{"unreachable", func(f *storeFixture, _ domain.Payload) { *f.site.broken = true }, func(f *storeFixture, _ domain.Payload) { *f.site.broken = false }, "couldn't use the copy"},
		{"damaged", func(f *storeFixture, c domain.Payload) {
			// The packs of the older commits, so the newest still reads.
			packs, _ := filepath.Glob(filepath.Join(f.copyDir(c), "objects", "pack", "pack-*.pack"))
			f.push("b.txt", "v2")
			f.mustClone("W1b", c)
			damage(f.t, packs, 20)
		}, func(*storeFixture, domain.Payload) {}, "couldn't finish the clone from the kept copy"},
		{"full", func(f *storeFixture, c domain.Payload) {
			_ = os.RemoveAll(f.copyDir(c))
			f.storeDisk(1<<30, 1<<10)
		}, func(f *storeFixture, _ domain.Payload) { f.storeDisk(1<<30, 1<<29) }, "its disk is too full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStoreFixture(t)
			c := f.config(nil)
			f.mustClone("W1", c)
			tc.spoil(f, c)
			r, log := f.mustClone("W2", c)
			if syncOf(t, r).Seeded || read(t, filepath.Join(r.Dir, "a.txt")) != "v1" || !strings.Contains(log, tc.says) {
				t.Fatalf("a clone without its copy: %+v, want the log to say %q\n%s", syncOf(t, r), tc.says, log)
			}
			runGit(t, r.Dir, "fsck", "--connectivity-only")
			fills := *f.site.fills
			tc.fix(f, c)
			if tc.name != "unreachable" {
				if r, log := f.mustClone("W3", c); syncOf(t, r).Seeded || *f.site.fills != fills {
					t.Fatalf("the copy was tried again at once\n%s", log)
				}
				f.advance(storeRetry + time.Second)
			}
			if r, log := f.mustClone("W4", c); !syncOf(t, r).Seeded {
				t.Fatalf("the copy was never used again\n%s", log)
			}
		})
	}
}

// A disk too full for a clone gives up the copy kept on it first, and one on
// another disk is left.
func TestKeptCopyMakesWayForAClone(t *testing.T) {
	f := newStoreFixture(t)
	c := f.config(nil)
	f.mustClone("W1", c)
	for _, tc := range []struct {
		total uint64
		stays bool
	}{{1 << 20, true}, {1073741824, false}} {
		f.storeDisk(tc.total, 1<<10)
		full := &fullSite{storeSite: f.site}
		_, log, err := f.clone(full, "W2", c, "")
		if exists(f.copyDir(c)) != tc.stays {
			t.Errorf("a store on a disk of %d KiB: its copy stays %v, want %v\n%s", tc.total, !tc.stays, tc.stays, log)
		}
		if errors.Is(err, extension.ErrResourceExhausted) != tc.stays {
			t.Errorf("a store on a disk of %d KiB: the clone gave %v\n%s", tc.total, err, log)
		}
	}
}

// fullSite is a site whose disk has no room until its store gives some up.
type fullSite struct {
	storeSite
	roomy bool
}

func (s *fullSite) Run(ctx context.Context, cmd extension.SiteCommand) (extension.SiteResult, error) {
	if cmd.Argv[2] == siteScriptDisk && !s.roomy {
		return extension.SiteResult{Stdout: []byte("1073741824 1024\n")}, nil
	}
	return s.storeSite.Run(ctx, cmd)
}

func (s *fullSite) StoreRun(ctx context.Context, cmd extension.StoreCommand) (extension.StoreResult, error) {
	res, err := s.storeSite.StoreRun(ctx, cmd)
	s.roomy = s.roomy || cmd.From.Argv[2] == storeScriptDrop && res.From.ExitCode == 0
	return res, err
}

// A partial clone starts from a partial copy, which has the files of the
// newest commit: what a clone leaves out is still left out, and the checkout
// needs nothing more.
func TestPartialCloneFromKeptCopy(t *testing.T) {
	for _, filter := range []string{"blob:none", "tree:0"} {
		t.Run(filter, func(t *testing.T) {
			f := newStoreFixture(t)
			f.push("a.txt", "v2")
			f.push("a.txt", "v3")
			c := f.config(map[string]any{"clone_filter": filter})
			f.mustClone("W1", c)
			if n := strings.Count("\n"+runGit(t, f.copyDir(c), "rev-list", "--objects", "--no-walk", "--missing=print", "refs/heads/base"), "\n?"); n != 0 {
				t.Errorf("the copy lacks %d of the newest commit's files", n)
			}
			r, log := f.mustClone("W2", c)
			if !syncOf(t, r).Seeded || missing(t, r.Dir) == 0 || read(t, filepath.Join(r.Dir, "a.txt")) != "v3" {
				t.Fatalf("a partial clone from the copy: %+v, %d left out\n%s", syncOf(t, r), missing(t, r.Dir), log)
			}
			for key, want := range map[string]string{"remote.origin.promisor": "true", "remote.origin.partialclonefilter": filter} {
				if got := runGit(t, r.Dir, "config", "--local", key); got != want {
					t.Errorf("%s is %q, want %q", key, got, want)
				}
			}
		})
	}
}

// Updates add a pack each, and are made one before they slow git down.
func TestKeptCopyStaysInFewPacks(t *testing.T) {
	f := newStoreFixture(t)
	c := f.config(nil)
	f.mustClone("W0", c)
	cfg, err := ParseConfig(c.Data)
	if err != nil {
		t.Fatal(err)
	}
	u := f.provider.storeAt(cfg, extension.ResourceAcquisition{Owner: owner("W1", "x1"), Site: f.site})
	u.packs = 3
	most := 0
	for i := range 6 {
		parent := runGit(t, f.origin, "rev-parse", "main")
		commit := runGit(t, f.origin, "commit-tree", "-p", parent, "-m", fmt.Sprint(i), parent+"^{tree}")
		runGit(t, f.origin, "update-ref", "refs/heads/main", commit)
		if tip, err := u.fill(context.Background()); err != nil || tip != commit {
			t.Fatalf("fill %d: %q %v", i, tip, err)
		}
		packs, _ := filepath.Glob(filepath.Join(f.copyDir(c), "objects", "pack", "pack-*.pack"))
		most = max(most, len(packs))
	}
	if most > 4 {
		t.Errorf("the copy reached %d packs", most)
	}
	r, log := f.mustClone("W1", c)
	if !syncOf(t, r).Seeded || runGit(t, r.Dir, "rev-list", "--count", "HEAD") != "7" {
		t.Fatalf("a clone from the copy after its packs were made one\n%s", log)
	}
	runGit(t, r.Dir, "fsck", "--connectivity-only")
	left, _ := filepath.Glob(filepath.Join(f.site.dir, "*", "*"))
	if slices.ContainsFunc(left, func(p string) bool {
		return strings.HasPrefix(filepath.Base(p), "new.") || strings.HasPrefix(filepath.Base(p), "old.")
	}) {
		t.Errorf("fills left %v", left)
	}
}
