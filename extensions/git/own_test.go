package git

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// notOwnLayouts are the ways a clone at dir stops being a repository of its
// own, each with a word of why. other is another repository.
var notOwnLayouts = map[string]struct {
	why   string
	alter func(t *testing.T, dir, other string)
}{
	"no .git": {"no .git", func(t *testing.T, dir, _ string) {
		rename(t, filepath.Join(dir, ".git"), filepath.Join(dir, "git-gone"))
	}},
	"a .git file": {"not a directory", func(t *testing.T, dir, other string) {
		rename(t, filepath.Join(dir, ".git"), filepath.Join(dir, "git-gone"))
		write(t, dir, ".git", "gitdir: "+filepath.Join(other, ".git")+"\n")
	}},
	"a .git link": {"not a directory", func(t *testing.T, dir, other string) {
		rename(t, filepath.Join(dir, ".git"), filepath.Join(dir, "git-gone"))
		link(t, filepath.Join(other, ".git"), filepath.Join(dir, ".git"))
	}},
	"a commondir file": {"commondir", func(t *testing.T, dir, other string) {
		write(t, dir, ".git/commondir", filepath.Join(other, ".git")+"\n")
	}},
	"alternates": {"alternates", func(t *testing.T, dir, other string) {
		write(t, dir, ".git/objects/info/alternates", filepath.Join(other, ".git", "objects")+"\n")
	}},
	"linked objects": {"link among its objects", func(t *testing.T, dir, other string) {
		objects := filepath.Join(dir, ".git", "objects")
		rename(t, objects, objects+"-gone")
		link(t, filepath.Join(other, ".git", "objects"), objects)
	}},
	"a linked object directory": {"link among its objects", func(t *testing.T, dir, other string) {
		link(t, filepath.Join(other, ".git", "objects", "pack"), filepath.Join(dir, ".git", "objects", "zz"))
	}},
	// Refused on every disk, though only one that ignores letter case takes
	// them for the names git asks for.
	"a commondir file in another case": {"commondir", func(t *testing.T, dir, other string) {
		write(t, dir, ".git/CommonDir", filepath.Join(other, ".git")+"\n")
	}},
	"alternates in another case": {"alternates", func(t *testing.T, dir, other string) {
		write(t, dir, ".git/objects/info/Alternates", filepath.Join(other, ".git", "objects")+"\n")
	}},
	"alternates in a directory in another case": {"alternates", func(t *testing.T, dir, other string) {
		if err := os.RemoveAll(filepath.Join(dir, ".git", "objects", "info")); err != nil {
			t.Fatal(err)
		}
		write(t, dir, ".git/objects/INFO/alternates", filepath.Join(other, ".git", "objects")+"\n")
	}},
	"a linked branch": {"link among its refs", func(t *testing.T, dir, other string) {
		link(t, filepath.Join(other, ".git", "refs", "heads", "main"), filepath.Join(dir, ".git", "refs", "heads", "theirs"))
	}},
	"linked refs": {"link among its refs", func(t *testing.T, dir, other string) {
		refs := filepath.Join(dir, ".git", "refs")
		rename(t, refs, refs+"-gone")
		link(t, filepath.Join(other, ".git", "refs"), refs)
	}},
	"a link in a reftable": {"link among its refs", func(t *testing.T, dir, other string) {
		if err := os.Mkdir(filepath.Join(dir, ".git", "reftable"), 0o755); err != nil {
			t.Fatal(err)
		}
		link(t, filepath.Join(other, ".git", "HEAD"), filepath.Join(dir, ".git", "reftable", "tables.list"))
	}},
	"a linked packed-refs": {"link for its packed-refs", func(t *testing.T, dir, other string) {
		runGit(t, other, "pack-refs", "--all")
		_ = os.Remove(filepath.Join(dir, ".git", "packed-refs"))
		link(t, filepath.Join(other, ".git", "packed-refs"), filepath.Join(dir, ".git", "packed-refs"))
	}},
	"a linked HEAD": {"link for its HEAD", func(t *testing.T, dir, other string) {
		rename(t, filepath.Join(dir, ".git", "HEAD"), filepath.Join(dir, ".git", "HEAD-gone"))
		link(t, filepath.Join(other, ".git", "HEAD"), filepath.Join(dir, ".git", "HEAD"))
	}},
	"a link in the clone's place": {"it is a link", func(t *testing.T, dir, other string) {
		rename(t, dir, dir+"-gone")
		link(t, other, dir)
	}},
}

func rename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

func link(t *testing.T, to, at string) {
	t.Helper()
	if err := os.Symlink(to, at); err != nil {
		t.Fatal(err)
	}
}

// logged has the provider's log written to the builder it returns.
func (f *fixture) logged() *strings.Builder {
	var log strings.Builder
	f.provider.o.Log = func(msg string) { log.WriteString(msg + "\n") }
	return &log
}

// eachLayout runs run for each layout, with a clone that has a commit no
// remote has and is then altered, and the checkout's branches before.
func eachLayout(t *testing.T, run func(t *testing.T, f *fixture, r extension.Resource, why string, before map[string]string)) {
	for name, layout := range notOwnLayouts {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			commitTo(t, f.other, "theirs")
			r, err := f.acquire(owner("w", "x"), cfg(map[string]any{"mode": "clone", "retain_failed_seconds": 3600}), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			commitTo(t, r.Dir, "own")
			before := f.branches()
			layout.alter(t, r.Dir, f.other)
			run(t, f, r, layout.why, before)
		})
	}
}

// wantKept checks the pass reported the clone, and only it, as kept because it
// isn't a repository of its own.
func wantKept(t *testing.T, report extension.ResourceReport, r extension.Resource) {
	t.Helper()
	a := report.Attention
	if len(a) != 1 || a[0].Ref != r.Ref || a[0].State != stateRetained || a[0].Code != keptNotOwn || a[0].RetainUntil.IsZero() || !exists(r.Dir) {
		t.Fatalf("want the clone kept as %s: %+v", keptNotOwn, report)
	}
}

// A finished Work's clone that is no longer a repository of its own is kept
// for its retention time, reported with where it is and why, and then removed.
// Nothing is saved from it at any point.
func TestNotOwnCloneIsKeptThenRemovedUnsaved(t *testing.T) {
	eachLayout(t, func(t *testing.T, f *fixture, r extension.Resource, why string, before map[string]string) {
		log := f.logged()
		f.set("x", completed)
		for range 2 {
			wantKept(t, f.reconcile(), r)
			f.wantBranches(before, nil)
		}
		if got := log.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, r.Dir) || !strings.Contains(got, "work w ") || !strings.Contains(got, why) {
			t.Fatalf("want one line with the clone's Work, path and %q, got %q", why, got)
		}
		f.advance(2 * time.Hour)
		if report := f.reconcile(); report.Removed != 1 || len(report.Attention) != 0 || exists(r.Dir) || f.leaseFiles() != 0 {
			t.Fatalf("retention over: %+v", report)
		}
		f.wantBranches(before, nil)
		if !exists(filepath.Join(f.other, "theirs")) || hasCommit(f.root, runGit(t, f.other, "rev-parse", "HEAD")) {
			t.Fatal("the other repository lost a file, or its commit is in the checkout")
		}
	})
}

// The Work's next run doesn't go on in such a clone: it is set aside, with the
// reason in the run's log.
func TestNotOwnCloneIsNotReused(t *testing.T) {
	eachLayout(t, func(t *testing.T, f *fixture, r extension.Resource, why string, before map[string]string) {
		var log strings.Builder
		again, err := f.acquire(owner("w", "x2"), cfg(map[string]any{"mode": "clone"}), "", &log)
		if err != nil || !again.Created || again.Dir != r.Dir {
			t.Fatalf("made again: %+v, %v", again, err)
		}
		aside, err := f.provider.setAsides()
		if err != nil || len(aside) != 1 || !strings.Contains(log.String(), aside[0].path) || !strings.Contains(log.String(), why) {
			t.Fatalf("set aside %+v, %v; log %s", aside, err, log.String())
		}
		f.wantBranches(before, nil)
	})
}

// Nor does the sweep save from one or remove it, or call it unreadable.
func TestSweepKeepsANotOwnClone(t *testing.T) {
	eachLayout(t, func(t *testing.T, f *fixture, r extension.Resource, _ string, before map[string]string) {
		f.set("x", extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, WorkDone: true})
		if got, want := spares(f.sweep().Kept), spares([]extension.ResourceSpare{{Ref: r.Ref, Spare: spareFinished, Kept: keptNotOwn}}); got != want || !exists(r.Dir) {
			t.Fatalf("kept %s, want %s", got, want)
		}
		if found, err := f.provider.Unsaved(t.Context()); err != nil || len(found) != 1 || found[0].Kept != keptNotOwn {
			t.Fatalf("unsaved %+v, %v", found, err)
		}
		f.wantBranches(before, nil)
	})
}

// A failed Work's clone is reported as what it is from the start of its
// retention. One that is altered during it has a retention of its own first,
// so no clone goes unsaved without having been reported.
func TestFailedWorksNotOwnCloneIsReported(t *testing.T) {
	eachLayout(t, func(t *testing.T, f *fixture, r extension.Resource, _ string, before map[string]string) {
		f.set("x", extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, WorkDone: true})
		wantKept(t, f.reconcile(), r)
		f.advance(2 * time.Hour)
		if report := f.reconcile(); report.Removed != 1 || exists(r.Dir) {
			t.Fatalf("retention over: %+v", report)
		}
		f.wantBranches(before, nil)
	})
	t.Run("altered while retained", func(t *testing.T) {
		f := newFixture(t)
		r, err := f.acquire(owner("w", "x"), cfg(map[string]any{"mode": "clone", "retain_failed_seconds": 3600}), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		own := commitTo(t, r.Dir, "own")
		before := f.branches()
		f.set("x", extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, WorkDone: true})
		if a := f.reconcile().Attention; len(a) != 1 || a[0].Code != "failed_work" {
			t.Fatalf("attention %+v", a)
		}
		write(t, r.Dir, ".git/commondir", filepath.Join(f.other, ".git"))
		f.advance(2 * time.Hour)
		wantKept(t, f.reconcile(), r)
		f.wantBranches(before, nil)
		// Put right by an operator meanwhile, it is saved like any other.
		if err := os.Remove(filepath.Join(r.Dir, ".git", "commondir")); err != nil {
			t.Fatal(err)
		}
		f.advance(2 * time.Hour)
		if report := f.reconcile(); report.Removed != 1 || exists(r.Dir) {
			t.Fatalf("put right: %+v", report)
		}
		f.wantBranches(before, map[string]string{"agent/work-w": own})
	})
}

// A clone whose commits were saved but whose directory couldn't all be deleted
// is deleted by a later pass, whatever is left of its .git.
func TestSavedCloneIsRemovedAfterAFailedRemoval(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root deletes from a read-only directory")
	}
	f := newFixture(t)
	r, err := f.acquire(owner("w", "x"), cfg(map[string]any{"mode": "clone"}), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	own := commitTo(t, r.Dir, "own")
	before := f.branches()
	stuck := filepath.Join(r.Dir, "stuck")
	write(t, stuck, "file", "x")
	if err := os.Chmod(stuck, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stuck, 0o700) })
	status := func(context.Context, extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
		return completed, nil
	}
	report, err := f.provider.Reconcile(t.Context(), status)
	if err == nil || len(report.Attention) != 1 || report.Attention[0].Code != "cleanup_failed" || exists(filepath.Join(r.Dir, ".git")) {
		t.Fatalf("a directory that couldn't be deleted: %+v, %v", report, err)
	}
	if err := os.Chmod(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	if report := f.reconcile(); report.Removed != 1 || exists(r.Dir) {
		t.Fatalf("once it could be: %+v", report)
	}
	f.wantBranches(before, map[string]string{"agent/work-w": own})
}

// The check says the same of a clone on the host (notOwn) and at a site
// (siteOwn), so a layout one refuses is not taken by the other.
func TestCloneLayoutIsCheckedAlikeAtASite(t *testing.T) {
	check := func(t *testing.T, alter func(t *testing.T, dir, other string)) (here string, there siteInfo) {
		t.Helper()
		f := newSiteFixture(t)
		r, err := f.acquireAt("ssh/one", owner("w", "x"), repoCfg(f.origin, nil), extension.ResourceRequest{})
		if err != nil {
			t.Fatal(err)
		}
		alter(t, r.Dir, f.other)
		l, _, err := f.provider.load(r.Ref)
		if err != nil {
			t.Fatal(err)
		}
		if there, err = f.provider.info(t.Context(), f.sites["ssh/one"], l); err != nil {
			t.Fatal(err)
		}
		// The fixture's sites are on this disk.
		if here, err = notOwn(r.Dir); err != nil {
			t.Fatal(err)
		}
		return here, there
	}
	for name, layout := range notOwnLayouts {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if here, there := check(t, layout.alter); here == "" || there.valid || !there.unreadable {
				t.Fatalf("on the host %q, at the site %+v; want both to refuse it", here, there)
			}
		})
	}
	for name, alter := range map[string]func(t *testing.T, dir, other string){
		"as made": func(*testing.T, string, string) {},
		"packed":  func(t *testing.T, dir, _ string) { runGit(t, dir, "gc", "-q") },
		"links elsewhere": func(t *testing.T, dir, other string) {
			link(t, other, filepath.Join(dir, "link"))
			link(t, "/bin/true", filepath.Join(dir, ".git", "hooks", "pre-commit"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if here, there := check(t, alter); here != "" || !there.valid || there.unreadable {
				t.Fatalf("on the host %q, at the site %+v; want both to take it", here, there)
			}
		})
	}
}

// A clone whose directory is gone is made again, not left for every run of the
// Work to fail on.
func TestCloneThatIsGoneIsMadeAgain(t *testing.T) {
	f := newFixture(t)
	c := cfg(map[string]any{"mode": "clone"})
	r, err := f.acquire(owner("w", "x"), c, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(r.Dir); err != nil {
		t.Fatal(err)
	}
	again, err := f.acquire(owner("w", "x2"), c, "", nil)
	if err != nil || !again.Created || again.Dir != r.Dir || read(t, filepath.Join(r.Dir, "a.txt")) != "v1" {
		t.Fatalf("made again: %+v, %v", again, err)
	}
}
