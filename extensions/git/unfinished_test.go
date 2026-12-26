//go:build !windows

package git

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// halfway is a cut made while git was writing a checkout's files.
const halfway = "halfway through a checkout"

// cutter keeps copies of the disk (the state directory, which the fixture's
// sites share, and the checkout) as a daemon that ends without warning leaves
// it: before each git command, and as git writes each file of a checkout.
type cutter struct {
	*fixture
	// bin has a git that makes the cuts, for a site.
	bin, git string
}

func newCutter(t *testing.T, f *fixture) *cutter {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	c := &cutter{fixture: f, bin: filepath.Join(f.dir, "cutting"), git: f.provider.o.Git}
	if err := os.Mkdir(filepath.Join(f.dir, "cuts"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeProgram(t, filepath.Join(f.dir, "cut"), fmt.Sprintf(`#!/bin/sh
cd %s || exit 1
n=$(ls cuts | wc -l | tr -d ' ')
mkdir made && cp -Rp state repo made/ && printf %%s "$*" > made/at && mv made "cuts/$n"
`, f.dir))
	// With a file named full there, the checkout then fails, as on a full disk.
	writeProgram(t, filepath.Join(f.dir, "smudge"), fmt.Sprintf("#!/bin/sh\n%s/cut '%s' </dev/null\n[ ! -e %s/full ] || exit 1\nexec cat\n", f.dir, halfway, f.dir))
	write(t, f.dir, "attributes", "*.txt filter=cut\n")
	write(t, f.dir, "gitconfig", fmt.Sprintf("[core]\n\tattributesFile = %s/attributes\n[filter \"cut\"]\n\tsmudge = %s/smudge\n\tclean = cat\n\trequired = true\n", f.dir, f.dir))
	writeProgram(t, filepath.Join(c.bin, "git"), fmt.Sprintf("#!/bin/sh\ncase \" $* \" in *' config '*) ;; *) %s/cut \"before git $*\" </dev/null;; esac\nGIT_CONFIG_GLOBAL=%s/gitconfig exec %s \"$@\"\n", f.dir, f.dir, real))
	f.provider.stopWithin = func(string) {}
	return c
}

// cut keeps the disk as it is now.
func (c *cutter) cut(at string) {
	c.t.Helper()
	if out, err := exec.Command(filepath.Join(c.dir, "cut"), at).CombinedOutput(); err != nil {
		c.t.Fatalf("%v %s", err, out)
	}
}

// cuts says where each was made, in order.
func (c *cutter) cuts() []string {
	c.t.Helper()
	entries, err := os.ReadDir(filepath.Join(c.dir, "cuts"))
	if err != nil {
		c.t.Fatal(err)
	}
	var at []string
	for n := range entries {
		at = append(at, read(c.t, filepath.Join(c.dir, "cuts", strconv.Itoa(n), "at")))
	}
	return at
}

// restart puts the disk back as the nth cut has it, or only the parts of it
// named, and starts a provider there.
func (c *cutter) restart(n int, only ...string) {
	c.t.Helper()
	if len(only) == 0 {
		only = []string{"state", "repo"}
	}
	for _, name := range only {
		if err := os.RemoveAll(filepath.Join(c.dir, name)); err != nil {
			c.t.Fatal(err)
		}
		if out, err := exec.Command("cp", "-Rp", filepath.Join(c.dir, "cuts", strconv.Itoa(n), name), c.dir).CombinedOutput(); err != nil {
			c.t.Fatalf("%v %s", err, out)
		}
	}
	was := c.provider
	o := was.o
	o.Git = c.git
	p, err := New(o)
	if err != nil {
		c.t.Fatal(err)
	}
	p.sites, p.stopWithin = was.sites, func(string) {}
	c.provider = p
}

// ledger changes a lease's record.
func (f *fixture) ledger(ref string, change func(map[string]any)) {
	f.t.Helper()
	path := f.provider.leasePath(ref)
	var l map[string]any
	if err := json.Unmarshal([]byte(read(f.t, path)), &l); err != nil {
		f.t.Fatal(err)
	}
	change(l)
	b, _ := json.Marshal(l)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// wantWhole checks the workspace at dir has every file and every object, and
// nothing is changed in it.
func wantWhole(t *testing.T, when, dir string) {
	t.Helper()
	for name, want := range map[string]string{"a.txt": "v1", "b.txt": "v1", "lock.txt": "l1"} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != want {
			t.Fatalf("%s: %s is %q, %v", when, name, b, err)
		}
	}
	if out := runGit(t, dir, "status", "--porcelain"); out != "" {
		t.Fatalf("%s: the workspace isn't as it was checked out:\n%s", when, out)
	}
	runGit(t, dir, "fsck", "--connectivity-only")
}

// beside lists what is in the workspaces directory for ref, itself included.
func (f *fixture) beside(ref string) []string {
	f.t.Helper()
	found, err := filepath.Glob(filepath.Join(f.dir, "state", "workspaces", ref+"*"))
	if err != nil {
		f.t.Fatal(err)
	}
	return found
}

// Wherever the daemon ends while it makes a workspace, the next acquisition gets
// a whole one, whether or not a pass comes first. What was left is cleared, not
// set aside: no run ever had it. For the same reason one that was whole counts as
// made for the run that gets it.
func TestHalfMadeWorkspaceIsNeverReused(t *testing.T) {
	for _, mode := range []string{extension.ResourceWork, ModeClone, extension.ResourceFresh} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c := newCutter(t, newFixture(t))
			o := owner("w", "x")
			c.provider.o.Git = filepath.Join(c.bin, "git")
			r, err := c.acquire(o, cfg(nil), mode, nil)
			if err != nil {
				t.Fatal(err)
			}
			half := 0
			for n, at := range c.cuts() {
				c.restart(n)
				if !exists(r.Dir) {
					continue
				}
				when := fmt.Sprintf("cut %d, %s", n, at)
				if at == halfway {
					half++
					if exists(filepath.Join(r.Dir, "lock.txt")) {
						t.Fatalf("%s: the checkout was whole", when)
					}
					if half%2 == 0 {
						when += ", after a pass"
						if report := c.reconcile(); report.Removed != 1 || len(report.Attention) != 0 || exists(r.Dir) {
							t.Fatalf("%s: %+v", when, report)
						}
					}
				}
				var log strings.Builder
				again, err := c.acquire(o, cfg(nil), mode, &log)
				if err != nil {
					t.Fatalf("%s: %v\n%s", when, err, log.String())
				}
				if again.Dir != r.Dir || !again.Created {
					t.Fatalf("%s: %+v", when, again)
				}
				wantWhole(t, when, again.Dir)
				if exists(c.provider.asideDir()) {
					t.Fatalf("%s: set aside:\n%s", when, log.String())
				}
				if list := runGit(t, c.root, "worktree", "list", "--porcelain"); strings.Contains(list, "locked") {
					t.Fatalf("%s: the worktree is still locked:\n%s", when, list)
				}
			}
			if half < 3 {
				t.Fatalf("%d cuts halfway through the checkout", half)
			}
		})
	}
}

// A daemon that ends while it clears away a workspace it couldn't finish leaves
// one git still finds a repository in, and it isn't reused either.
func TestHalfClearedWorkspaceIsNeverReused(t *testing.T) {
	c := newCutter(t, newFixture(t))
	o := owner("w", "x")
	c.provider.o.Git = filepath.Join(c.bin, "git")
	write(t, c.dir, "full", "")
	path := filepath.Join(c.dir, "state", "workspaces", refFor(ModeClone, o))
	c.provider.stopWithin = func(dir string) {
		// The delete is under way: as in #1787, with the config, the index and
		// most of the objects gone.
		objects, _ := filepath.Glob(filepath.Join(dir, ".git", "objects", "??"))
		for _, gone := range append(objects, filepath.Join(dir, ".git", "config"), filepath.Join(dir, ".git", "index")) {
			if err := os.RemoveAll(gone); err != nil {
				t.Fatal(err)
			}
		}
		c.cut("while clearing")
	}
	if _, err := c.acquire(o, cfg(nil), ModeClone, nil); err == nil || exists(path) || c.leaseFiles() != 0 {
		t.Fatalf("a checkout that failed: %v", err)
	}
	cuts := c.cuts()
	if cuts[len(cuts)-1] != "while clearing" {
		t.Fatalf("cuts %q", cuts)
	}
	for _, pass := range []bool{false, true} {
		c.restart(len(cuts) - 1)
		runGit(t, path, "rev-parse", "--show-toplevel")
		if pass {
			if report := c.reconcile(); report.Removed != 1 || len(report.Attention) != 0 {
				t.Fatalf("the pass: %+v", report)
			}
		}
		r, err := c.acquire(o, cfg(nil), ModeClone, nil)
		if err != nil || r.Dir != path || !r.Created {
			t.Fatalf("pass first %v: %+v, %v", pass, r, err)
		}
		wantWhole(t, fmt.Sprintf("pass first %v", pass), r.Dir)
		if exists(c.provider.asideDir()) {
			t.Fatal("set aside")
		}
	}
}

// A daemon from before the ledger said what was unfinished left a lease that may
// be of a workspace it was making, or of one it had taken over with an agent's
// work in it. What is there isn't reused, and isn't deleted.
func TestUnfinishedLeaseOfAnOlderDaemonIsSetAside(t *testing.T) {
	for _, mode := range []string{extension.ResourceWork, ModeClone, extension.ResourceFresh} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c := newCutter(t, newFixture(t))
			o := owner("w", "x")
			c.provider.o.Git = filepath.Join(c.bin, "git")
			r, err := c.acquire(o, cfg(nil), mode, nil)
			if err != nil {
				t.Fatal(err)
			}
			for n, at := range c.cuts() {
				if at != halfway {
					continue
				}
				c.restart(n)
				c.ledger(r.Ref, func(l map[string]any) { delete(l, "partial"); l["state"] = "acquiring" })
				write(t, r.Dir, "work.txt", "an agent's")
				if record := filepath.Join(c.root, ".git", "worktrees", r.Ref, "HEAD"); mode == extension.ResourceFresh {
					// Git had yet to say which commit it is at.
					if err := os.WriteFile(record, []byte(strings.Repeat("0", 40)+"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if report := c.reconcile(); report.Removed != 0 || !exists(r.Dir) {
					t.Fatalf("a pass removed it: %+v", report)
				}
				again, err := c.acquire(o, cfg(nil), mode, nil)
				if err != nil || !again.Created {
					t.Fatalf("%+v, %v", again, err)
				}
				wantWhole(t, at, again.Dir)
				aside, err := c.provider.setAsides()
				if err != nil || len(aside) != 1 || read(t, filepath.Join(aside[0].path, "work.txt")) != "an agent's" {
					t.Fatalf("set aside %+v, %v", aside, err)
				}
				return
			}
			t.Fatal("no cut halfway through the checkout")
		})
	}
}

// A finished Work's workspace whose removal was cut off isn't given to a run
// that goes on in the Work, nor deleted by it. A pass that comes first finishes
// the removal: the commits were saved before it began.
func TestHalfRemovedWorkspaceIsNeverReused(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root deletes from a read-only directory")
	}
	for _, mode := range []string{extension.ResourceWork, ModeClone} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c := newCutter(t, newFixture(t))
			o := owner("w1", "x1")
			r, err := c.acquire(o, cfg(nil), mode, nil)
			if err != nil {
				t.Fatal(err)
			}
			own := commitTo(t, r.Dir, "own")
			c.cut("before the removal")
			stuck := filepath.Join(r.Dir, "stuck")
			write(t, stuck, "file", "x")
			if err := os.Chmod(stuck, 0o500); err != nil {
				t.Fatal(err)
			}
			report, err := c.provider.Reconcile(t.Context(), answer(completed, nil))
			if err == nil || len(report.Attention) != 1 || report.Attention[0].Code != "cleanup_failed" {
				t.Fatalf("a directory that couldn't be deleted: %+v, %v", report, err)
			}
			if err := os.Chmod(stuck, 0o700); err != nil {
				t.Fatal(err)
			}
			// The same removal cut off instead of failing: the record is as it
			// was when the delete began, and only some files are gone.
			record := read(t, c.provider.leasePath(r.Ref))
			c.restart(0, "state")
			if err := os.WriteFile(c.provider.leasePath(r.Ref), []byte(record), 0o600); err != nil {
				t.Fatal(err)
			}
			c.ledger(r.Ref, func(l map[string]any) {
				l["state"] = "active"
				delete(l, "code")
				delete(l, "cleanup_attempts")
			})
			if err := os.Remove(filepath.Join(r.Dir, "b.txt")); err != nil {
				t.Fatal(err)
			}
			if mode == ModeClone {
				if err := os.RemoveAll(filepath.Join(r.Dir, ".git", "config")); err != nil {
					t.Fatal(err)
				}
			}
			c.cut("during the removal")

			again, err := c.acquire(o, cfg(nil), mode, nil)
			if err != nil || !again.Created || runGit(t, again.Dir, "rev-parse", "HEAD") != own {
				t.Fatalf("%+v, %v", again, err)
			}
			wantWhole(t, "during the removal", again.Dir)
			if aside, err := c.provider.setAsides(); err != nil || len(aside) != 1 {
				t.Fatalf("set aside %+v, %v", aside, err)
			}

			c.restart(1)
			if report := c.reconcile(); report.Removed != 1 || len(report.Attention) != 0 || exists(r.Dir) || c.leaseFiles() != 0 {
				t.Fatalf("a pass first: %+v", report)
			}
			if runGit(t, c.root, "rev-parse", "agent/work-w1") != own {
				t.Fatal("the commit went with the workspace")
			}
		})
	}
}

// A workspace whose setup was cut off is whole, so it is reused with what is in
// it, and setup runs again from the start: whether the daemon was killed or
// stopped, and though setup once succeeded with the inputs it now has.
func TestSetupThatWasCutOffRunsAgain(t *testing.T) {
	type try func(ctx context.Context) (extension.Resource, error)
	run := func(t *testing.T, c *cutter, config func(map[string]any) try) {
		started, release := filepath.Join(c.dir, "started"), filepath.Join(c.dir, "release")
		// It is killed as made.txt is half done, and stopped where it waits.
		setup := fmt.Sprintf("echo half > made.txt; %s/cut setup; touch %s; [ -e %s ] || exec sleep 60; echo whole > made.txt; echo ran >> setup.log", c.dir, started, release)
		acquire := config(map[string]any{"setup": setup, "setup_when": []string{"lock.txt"}})
		write(t, c.dir, "release", "")
		r, err := acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		again := func(when string, ran int, created bool) {
			t.Helper()
			got, err := acquire(t.Context())
			if err != nil || got.Dir != r.Dir || got.Created != created || !syncOf(t, got).SetupRan {
				t.Fatalf("%s: %+v, %v", when, got, err)
			}
			if made, log := read(t, filepath.Join(r.Dir, "made.txt")), read(t, filepath.Join(r.Dir, "setup.log")); made != "whole\n" || strings.Count(log, "ran") != ran {
				t.Fatalf("%s: made %q, log %q", when, made, log)
			}
		}
		c.restart(0)
		if read(t, filepath.Join(r.Dir, "made.txt")) != "half\n" || exists(filepath.Join(r.Dir, "setup.log")) {
			t.Fatal("the cut isn't halfway through setup")
		}
		again("killed", 1, true) // No run was given it yet.

		// Stopped, once its input had changed. Then the input changes back.
		write(t, r.Dir, "lock.txt", "l2")
		for _, name := range []string{started, release} {
			if err := os.Remove(name); err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			for !exists(started) && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
			cancel()
		}()
		if _, err := acquire(ctx); !errors.Is(err, context.Canceled) || errors.Is(err, extension.ErrResourceSetup) {
			t.Fatalf("setup that was stopped: %v, want it cut off and not failed", err)
		}
		write(t, c.dir, "release", "")
		write(t, r.Dir, "lock.txt", "l1")
		again("stopped", 2, false)
	}
	t.Run("host", func(t *testing.T) {
		t.Parallel()
		c := newCutter(t, newFixture(t))
		run(t, c, func(extra map[string]any) try {
			return func(ctx context.Context) (extension.Resource, error) {
				return extension.BindResources(c.provider, owner("w", "x"), cfg(extra)).Acquire(ctx, extension.ResourceRequest{Mode: extension.ResourceWork})
			}
		})
	})
	t.Run("site", func(t *testing.T) {
		t.Parallel()
		f := newSiteFixture(t)
		run(t, newCutter(t, f.fixture), func(extra map[string]any) try {
			return func(ctx context.Context) (extension.Resource, error) {
				return extension.BindResourcesAt(f.provider, owner("w", "x"), repoCfg(f.origin, extra), nil, f.sites["ssh/one"]).Acquire(ctx, extension.ResourceRequest{})
			}
		})
	})
}

// A workspace taken over from another Work has its agent's work in it, so a
// daemon that ends before the run gets it leaves it to be reused, not cleared.
func TestTakeOverCutOffKeepsTheWork(t *testing.T) {
	for _, mode := range []string{extension.ResourceWork, ModeClone} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c := newCutter(t, newFixture(t))
			branch := extension.ResourceRequest{Mode: mode, Params: branchParams("agent/one")}
			old, err := extension.BindResources(c.provider, owner("a", "xa"), cfg(nil)).Acquire(t.Context(), branch)
			if err != nil {
				t.Fatal(err)
			}
			commit := unsaved(t, old.Dir)
			c.set("xa", extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, WorkDone: true})
			c.reconcile()
			c.provider.o.Git = filepath.Join(c.bin, "git")
			got, err := extension.BindResources(c.provider, owner("b", "xb"), cfg(nil)).Acquire(t.Context(), branch)
			if err != nil || !holds(t, got.Dir, commit) {
				t.Fatalf("%+v, %v", got, err)
			}
			taken := 0
			for n, at := range c.cuts() {
				c.restart(n)
				if !exists(got.Dir) {
					continue
				}
				taken++
				c.reconcile()
				again, err := extension.BindResources(c.provider, owner("b", "xb"), cfg(nil)).Acquire(t.Context(), branch)
				if err != nil || again.Created || !holds(t, again.Dir, commit) {
					t.Fatalf("cut %d, %s: %+v, %v", n, at, again, err)
				}
			}
			if taken == 0 {
				t.Fatal("no cut after the workspace was moved")
			}
		})
	}
}

// At a site too, wherever the daemon ends while a clone is made, the next
// acquisition there gets a whole one, and nothing is left beside it.
func TestHalfMadeCloneAtSiteIsNeverReused(t *testing.T) {
	f := newSiteFixture(t)
	c := newCutter(t, f.fixture)
	site, o, config := f.sites["ssh/one"], owner("w", "x"), repoCfg(f.origin, nil)
	site.bin = c.bin
	r, err := f.acquireAt("ssh/one", o, config, extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	site.bin = ""
	half := 0
	for n, at := range c.cuts() {
		c.restart(n)
		if len(f.beside(r.Ref)) == 0 {
			continue
		}
		when := fmt.Sprintf("cut %d, %s", n, at)
		if at == halfway {
			half++
			if half%2 == 0 {
				when += ", after a pass"
				if report := f.reconcile(); report.Removed != 1 || len(report.Attention) != 0 || len(f.beside(r.Ref)) != 0 {
					t.Fatalf("%s: %+v", when, report)
				}
			}
		}
		var log strings.Builder
		again, err := f.acquireAt("ssh/one", o, config, extension.ResourceRequest{Log: &log})
		if err != nil {
			t.Fatalf("%s: %v\n%s", when, err, log.String())
		}
		if again.Dir != r.Dir || !again.Created {
			t.Fatalf("%s: %+v", when, again)
		}
		wantWhole(t, when, again.Dir)
		if left := f.beside(r.Ref); len(left) != 1 {
			t.Fatalf("%s: left %q", when, left)
		}
	}
	if half < 3 {
		t.Fatalf("%d cuts halfway through the checkout", half)
	}
}

// What a daemon from before the ledger said what was unfinished left at a site,
// having been stopped or killed while it cloned there, is set aside.
func TestUnfinishedLeaseOfAnOlderDaemonAtSite(t *testing.T) {
	for _, state := range []string{"acquiring", "cleanup_failed"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			f := newSiteFixture(t)
			c := newCutter(t, f.fixture)
			site, o, config := f.sites["ssh/one"], owner("w", "x"), repoCfg(f.origin, nil)
			site.bin = c.bin
			r, err := f.acquireAt("ssh/one", o, config, extension.ResourceRequest{})
			if err != nil {
				t.Fatal(err)
			}
			site.bin = ""
			for n, at := range c.cuts() {
				if at != halfway {
					continue
				}
				c.restart(n)
				if left := f.beside(r.Ref); left[0] != r.Dir {
					rename(t, left[0], r.Dir) // It cloned at the path itself.
				}
				f.ledger(r.Ref, func(l map[string]any) { delete(l, "partial"); l["state"] = state })
				again, err := f.acquireAt("ssh/one", o, config, extension.ResourceRequest{})
				if err != nil || !again.Created {
					t.Fatalf("%+v, %v", again, err)
				}
				wantWhole(t, state, again.Dir)
				if a := f.reconcile().Attention; len(a) != 1 || a[0].Code != "set_aside" {
					t.Fatalf("attention %+v", a)
				}
				return
			}
			t.Fatal("no cut halfway through the checkout")
		})
	}
}

// A daemon told to stop while a site clones for it still clears the clone away.
func TestStoppedCloneAtSiteIsCleared(t *testing.T) {
	f := newSiteFixture(t)
	c := newCutter(t, f.fixture)
	site, o, config := f.sites["ssh/one"], owner("w", "x"), repoCfg(f.origin, nil)
	site.bin = c.bin
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		// The third file of the checkout: a cut is moved into place whole.
		for at := []string(nil); strings.Count(strings.Join(at, "\n"), halfway) == 0 && ctx.Err() == nil; time.Sleep(time.Millisecond) {
			entries, _ := os.ReadDir(filepath.Join(f.dir, "cuts"))
			at = nil
			for _, e := range entries {
				b, _ := os.ReadFile(filepath.Join(f.dir, "cuts", e.Name(), "at"))
				at = append(at, string(b))
			}
		}
		cancel()
	}()
	if _, err := extension.BindResourcesAt(f.provider, o, config, nil, site).Acquire(ctx, extension.ResourceRequest{}); err == nil {
		t.Fatal("a clone the daemon stopped was handed out")
	}
	site.bin = ""
	if left := f.beside(refFor(ModeClone, o)); len(left) != 0 || f.leaseFiles() != 0 {
		t.Fatalf("left %q and %d leases", left, f.leaseFiles())
	}
	r, err := f.acquireAt("ssh/one", o, config, extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	wantWhole(t, "stopped", r.Dir)
}

// lateSite is a site that goes on with the first clone after the daemon that
// asked for it has lost it, as sshd does with a command whose client is killed.
type lateSite struct {
	*fakeSite
	late func() (extension.SiteResult, error)
}

func (s *lateSite) Run(ctx context.Context, cmd extension.SiteCommand) (extension.SiteResult, error) {
	if s.late == nil && cmd.Argv[2] == siteScriptCreate {
		s.late = func() (extension.SiteResult, error) { return s.fakeSite.Run(context.Background(), cmd) }
		return extension.SiteResult{}, extension.ErrSiteUnavailable
	}
	return s.fakeSite.Run(ctx, cmd)
}

// A clone the site goes on making for a daemon that has gone never touches the
// one a later run works in, and goes with that when the Work is done.
func TestCloneMadeLateAtSiteLeavesTheRunsAlone(t *testing.T) {
	f := newSiteFixture(t)
	site, o, config := &lateSite{fakeSite: f.sites["ssh/one"]}, owner("w", "x"), repoCfg(f.origin, nil)
	acquire := func() (extension.Resource, error) {
		return extension.BindResourcesAt(f.provider, o, config, nil, site).Acquire(t.Context(), extension.ResourceRequest{})
	}
	if _, err := acquire(); !errors.Is(err, extension.ErrSiteUnavailable) {
		t.Fatalf("a clone that was lost: %v", err)
	}
	r, err := acquire()
	if err != nil {
		t.Fatal(err)
	}
	write(t, r.Dir, "edit.txt", "x")
	if res, err := site.late(); err != nil || res.ExitCode == 0 {
		t.Fatalf("the late clone: %+v, %v", res, err)
	}
	if read(t, filepath.Join(r.Dir, "edit.txt")) != "x" {
		t.Fatal("the late clone replaced the run's")
	}
	if err := os.Remove(filepath.Join(r.Dir, "edit.txt")); err != nil {
		t.Fatal(err)
	}
	wantWhole(t, "after the late clone", r.Dir)
	f.set("x", completed)
	if report := f.reconcile(); report.Removed != 1 || len(f.beside(r.Ref)) != 0 {
		t.Fatalf("report %+v, left %q", report, f.beside(r.Ref))
	}
}

// A removal at a site that is cut off leaves nothing where the workspace was, so
// a run that goes on in the Work gets a whole one, and the rest goes later.
func TestHalfRemovedCloneAtSiteIsNeverReused(t *testing.T) {
	f := newSiteFixture(t)
	site, o, config := f.sites["ssh/one"], owner("w1", "x1"), repoCfg(f.origin, nil)
	r, err := f.acquireAt("ssh/one", o, config, extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	site.bin = filepath.Join(f.dir, "bin")
	writeProgram(t, filepath.Join(site.bin, "rm"), "#!/bin/sh\nfor d; do [ ! -d \"$d\" ] || /bin/rm -f \"$d/.git/index\"; done\nexit 1\n")
	report, err := f.provider.Reconcile(t.Context(), answer(completed, nil))
	if err == nil || len(report.Attention) != 1 || report.Attention[0].Code != "cleanup_failed" || len(f.beside(r.Ref)) != 1 {
		t.Fatalf("a removal that got partway: %+v, %v, left %q", report, err, f.beside(r.Ref))
	}
	site.bin = ""
	again, err := f.acquireAt("ssh/one", o, config, extension.ResourceRequest{})
	if err != nil || !again.Created {
		t.Fatalf("%+v, %v", again, err)
	}
	wantWhole(t, "after a removal that got partway", again.Dir)
	f.set("x1", completed)
	if report := f.reconcile(); report.Removed != 1 || len(f.beside(r.Ref)) != 0 {
		t.Fatalf("report %+v, left %q", report, f.beside(r.Ref))
	}
}
