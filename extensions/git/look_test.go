package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

func look(p *Provider, r extension.ResourceRefresh) (extension.ResourceVersion, error) {
	r.Look = true
	return p.Refresh(context.Background(), r)
}

// A workspace just made or caught up names the newest commit itself, since git
// has just fetched it: its own on a new branch, and the base branch's on one
// that was pushed before that moved on. A reused one doesn't know, so the host
// has to ask.
func TestAcquireNamesTheLatestItFetched(t *testing.T) {
	for _, mode := range []string{extension.ResourceShared, extension.ResourceWork, ModeClone, extension.ResourceFresh} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			want := runGit(t, f.other, "rev-parse", "HEAD")
			r, err := f.acquire(owner("w", "x1"), cfg(nil), mode, nil)
			if err != nil || r.Snapshot != want || r.Latest != want {
				t.Fatalf("made at %q, latest %q, %v, want %s", r.Snapshot, r.Latest, err, want)
			}
			if mode == extension.ResourceShared {
				return
			}
			if r, err = f.acquire(owner("w", "x1"), cfg(nil), mode, nil); err != nil || r.Latest != "" {
				t.Fatalf("reused, latest %q, %v", r.Latest, err)
			}
		})
	}
	old := func(f *fixture) (was, now string) {
		was = runGit(t, f.other, "rev-parse", "HEAD")
		runGit(t, f.other, "push", "-q", "origin", "HEAD:refs/heads/agent/work-old")
		f.push("new.txt", "v2")
		return was, runGit(t, f.other, "rev-parse", "HEAD")
	}
	for _, mode := range []string{extension.ResourceWork, ModeClone} {
		t.Run("old branch/"+mode, func(t *testing.T) {
			f := newFixture(t)
			was, now := old(f)
			r, err := f.acquire(owner("old", "x1"), cfg(nil), mode, nil)
			if err != nil || r.Snapshot != was || r.Latest != now {
				t.Fatalf("at %q, latest %q, %v, want %s and %s", r.Snapshot, r.Latest, err, was, now)
			}
		})
	}
	t.Run("old branch/site", func(t *testing.T) {
		f := newSiteFixture(t)
		was, now := old(f.fixture)
		r, err := f.acquireAt("ssh/one", owner("old", "x1"), repoCfg(f.origin, nil), extension.ResourceRequest{})
		if err != nil || r.Snapshot != was || r.Latest != now {
			t.Fatalf("at %q, latest %q, %v, want %s and %s", r.Snapshot, r.Latest, err, was, now)
		}
		if r, err = f.acquireAt("ssh/one", owner("old", "x2"), repoCfg(f.origin, nil), extension.ResourceRequest{}); err != nil || r.Latest != "" {
			t.Fatalf("reused, latest %q, %v", r.Latest, err)
		}
	})
}

// A look names the newest commit and fetches nothing: the checkout and the
// workspace have no more objects or refs after it than before.
func TestLookFetchesNothing(t *testing.T) {
	f := newFixture(t)
	o := owner("w", "x1")
	r, err := f.acquire(o, cfg(nil), extension.ResourceWork, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.push("new.txt", "v2")
	want := runGit(t, f.other, "rev-parse", "HEAD")
	known := func() string { return runGit(t, f.root, "for-each-ref") + runGit(t, f.root, "count-objects", "-v") }
	before := known()
	v, err := look(f.provider, extension.ResourceRefresh{Owner: o, Config: cfg(nil), Ref: r.Ref})
	if err != nil || v.Snapshot != r.Snapshot || v.Latest != want || !strings.HasPrefix(v.Next, "Run `git fetch origin main`, then") {
		t.Fatalf("look = %+v, %v, want the latest %s", v, err, want)
	}
	if after := known(); after != before {
		t.Fatalf("the look fetched:\n%s\nwas\n%s", after, before)
	}
}

// A remote that never answers costs a launch the look's own bound, even when
// the transport git started goes on holding its output open, and the answer
// still says which version the workspace holds.
func TestLookGivesUpOnASilentRemote(t *testing.T) {
	f := newFixture(t)
	o := owner("w", "x1")
	r, err := f.acquire(o, cfg(nil), extension.ResourceWork, nil)
	if err != nil {
		t.Fatal(err)
	}
	asked, release := filepath.Join(f.dir, "asked"), filepath.Join(f.dir, "release")
	// The look leaves the transport running, so the test has to see it out: the
	// folder release is in goes as soon as the cleanup returns. A test binary
	// that dies runs no cleanup, so the script also ends without its process.
	writeProgram(t, filepath.Join(f.dir, "silent"), fmt.Sprintf("#!/bin/sh\ntrap '' TERM\ntouch %s\nwhile [ ! -e %s ] && kill -0 %d 2>/dev/null; do sleep 0.05; done\n", asked, release, os.Getpid()))
	t.Cleanup(func() {
		write(t, f.dir, "release", "")
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			left := pgrep(f.dir + string(filepath.Separator))
			if len(left) == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("the silent remote is still running: %v", left)
				return
			}
		}
	})
	runGit(t, f.root, "config", "remote.origin.uploadpack", filepath.Join(f.dir, "silent"))
	f.provider.lookBound = func(ctx context.Context) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(ctx)
		go func() {
			for !exists(asked) && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
			cancel()
		}()
		return ctx, cancel
	}
	v, err := look(f.provider, extension.ResourceRefresh{Owner: o, Config: cfg(nil), Ref: r.Ref})
	if err != nil || v.Snapshot != r.Snapshot || v.Latest != "" || !strings.Contains(v.Next, "couldn't be looked for") {
		t.Fatalf("look = %+v, %v", v, err)
	}
}

// At a launch's site the look is one command there. It asks the config's
// repository and not the clone's remote, which the agent can point elsewhere,
// and runs none of the clone's config. Without the launch's site it can't look.
func TestLookAtASite(t *testing.T) {
	f := newSiteFixture(t)
	o, c, site := owner("W1", "x1"), repoCfg(f.origin, nil), f.sites["ssh/one"]
	r, err := f.acquireAt("ssh/one", o, c, extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	was := runGit(t, r.Dir, "rev-parse", "HEAD")
	f.push("new.txt", "v2")
	now := runGit(t, f.other, "rev-parse", "HEAD")
	ran := filepath.Join(f.dir, "ran")
	writeProgram(t, filepath.Join(f.dir, "planted"), "#!/bin/sh\ntouch "+ran+"\nexec git-upload-pack \"$@\"\n")
	runGit(t, r.Dir, "config", "remote.origin.url", filepath.Join(f.dir, "nowhere"))
	runGit(t, r.Dir, "config", "remote.origin.uploadpack", filepath.Join(f.dir, "planted"))
	runGit(t, r.Dir, "config", "core.fsmonitor", filepath.Join(f.dir, "planted"))
	ask := func(at extension.Site) (extension.ResourceVersion, int, error) {
		site.mu.Lock()
		n := len(site.argv)
		site.mu.Unlock()
		v, err := look(f.provider, extension.ResourceRefresh{Owner: o, Config: c, Ref: r.Ref, Site: at})
		site.mu.Lock()
		defer site.mu.Unlock()
		return v, len(site.argv) - n, err
	}
	v, n, err := ask(site)
	if err != nil || v.Snapshot != was || v.Latest != now || n != 1 || !strings.HasPrefix(v.Next, "Run `git fetch origin main`, then") {
		t.Fatalf("look = %+v in %d commands, %v, want %s behind %s", v, n, err, was, now)
	}
	if exists(ran) {
		t.Fatal("the look ran a program the clone's config names")
	}
	runGit(t, r.Dir, "config", "--unset", "core.fsmonitor")
	runGit(t, r.Dir, "fetch", "-q", f.origin, "main:refs/remotes/origin/main")
	runGit(t, r.Dir, "merge", "-q", "origin/main")
	if v, _, err = ask(site); err != nil || v.Snapshot != now || v.Latest != now || v.Next != "" {
		t.Fatalf("look at an up-to-date clone = %+v, %v", v, err)
	}
	if v, _, err = ask(nil); err != nil || v.Snapshot != now || v.Latest != "" {
		t.Fatalf("look without the launch's site = %+v, %v", v, err)
	}
	if err := os.Rename(f.origin, f.origin+".away"); err != nil {
		t.Fatal(err)
	}
	var refused *extension.OperationError
	if v, _, err = ask(site); !errors.As(err, &refused) || refused.Code != "look_failed" {
		t.Fatalf("look with the repository away = %+v, %v", v, err)
	}
}
