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

var completed = extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, ExecutionSucceeded: true, WorkDone: true, WorkSucceeded: true}

// commitTo commits a file of that name in dir and returns the commit.
func commitTo(t *testing.T, dir, name string) string {
	t.Helper()
	write(t, dir, name, name)
	runGit(t, dir, "add", name)
	runGit(t, dir, "commit", "-qm", name)
	return runGit(t, dir, "rev-parse", "HEAD")
}

// branches lists the checkout's branches, each with its commit.
func (f *fixture) branches() map[string]string {
	f.t.Helper()
	out := map[string]string{}
	for _, line := range strings.Split(runGit(f.t, f.root, "for-each-ref", "--format=%(refname:lstrip=2) %(objectname)", "refs/heads"), "\n") {
		name, commit, _ := strings.Cut(line, " ")
		out[name] = commit
	}
	return out
}

// wantBranches checks the checkout has the branches it had before and those
// added, and no other.
func (f *fixture) wantBranches(before, added map[string]string) {
	f.t.Helper()
	got := f.branches()
	for _, want := range []map[string]string{before, added} {
		for name, commit := range want {
			if got[name] != commit {
				f.t.Errorf("the checkout's %s is at %q, want %s", name, got[name], commit)
			}
			delete(got, name)
		}
	}
	if len(got) != 0 {
		f.t.Errorf("branches nobody asked for: %v", got)
	}
}

// A finished clone leaves the commits no remote has in the checkout, from
// each of its branches and a detached HEAD, and never moves a branch the
// checkout has. What is pushed, or on another branch that is saved, adds
// nothing.
func TestCloneRemovalSavesEveryBranch(t *testing.T) {
	f := newFixture(t)
	runGit(t, f.root, "branch", "experiment")
	before := f.branches()
	r, err := f.acquire(owner("w", "x"), cfg(map[string]any{"mode": "clone"}), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	commitTo(t, r.Dir, "own")
	runGit(t, r.Dir, "branch", "earlier")
	own := commitTo(t, r.Dir, "own-2")
	runGit(t, r.Dir, "switch", "-qc", "experiment", "origin/main")
	experiment := commitTo(t, r.Dir, "experiment")
	runGit(t, r.Dir, "switch", "-qc", "main", "origin/main")
	main := commitTo(t, r.Dir, "main")
	runGit(t, r.Dir, "switch", "-qc", "pushed", "origin/main")
	commitTo(t, r.Dir, "pushed")
	runGit(t, r.Dir, "push", "-q", "origin", "pushed")
	runGit(t, r.Dir, "switch", "-q", "--detach", "experiment")
	detached := commitTo(t, r.Dir, "detached")

	f.set("x", completed)
	if report := f.reconcile(); report.Removed != 1 || exists(r.Dir) {
		t.Fatalf("after the Work completed: %+v", report)
	}
	f.wantBranches(before, map[string]string{
		"agent/work-w": own, "experiment-" + r.Ref: experiment, "main-" + r.Ref: main, "detached-" + r.Ref: detached,
	})
}

// A clone with nothing of its own to save is removed at once and adds no
// branch to the checkout: all pushed, or, with no remote to push to, only what
// the checkout gave it.
func TestCloneRemovalAddsNothingWhenAllIsSaved(t *testing.T) {
	t.Run("pushed", func(t *testing.T) {
		f := newFixture(t)
		before := f.branches()
		r, err := f.acquire(owner("w", "x"), cfg(map[string]any{"mode": "clone"}), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		commitTo(t, r.Dir, "own")
		runGit(t, r.Dir, "switch", "-qc", "experiment")
		commitTo(t, r.Dir, "experiment")
		runGit(t, r.Dir, "push", "-q", "origin", "--all")
		runGit(t, r.Dir, "switch", "-q", "--detach")
		f.set("x", completed)
		if report := f.reconcile(); report.Removed != 1 || exists(r.Dir) {
			t.Fatalf("after the Work completed: %+v", report)
		}
		f.wantBranches(before, nil)
	})
	t.Run("no remote", func(t *testing.T) {
		f := newFixture(t)
		runGit(t, f.root, "tag", "v1", commitTo(t, f.root, "tagged"))
		runGit(t, f.root, "reset", "-q", "--hard", "HEAD~1")
		runGit(t, f.root, "remote", "remove", "origin")
		before := f.branches()
		r, err := f.acquire(owner("w", "x"), cfg(map[string]any{"mode": "clone"}), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		runGit(t, r.Dir, "show-ref", "--verify", "-q", "refs/heads/main")
		runGit(t, r.Dir, "switch", "-q", "--detach", "v1")
		f.set("x", completed)
		if report := f.reconcile(); report.Removed != 1 || exists(r.Dir) {
			t.Fatalf("after the Work completed: %+v", report)
		}
		// The Work's own branch is saved whenever no remote has it.
		f.wantBranches(before, map[string]string{"agent/work-w": before["main"]})
	})
}

// A clone whose other branch can't be saved stays, and goes once it can be.
func TestCloneStaysWhenABranchCannotBeSaved(t *testing.T) {
	f := newFixture(t)
	r, err := f.acquire(owner("w", "x"), cfg(map[string]any{"mode": "clone"}), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, r.Dir, "switch", "-qc", "topic/try")
	try := commitTo(t, r.Dir, "try")
	runGit(t, r.Dir, "switch", "-q", "agent/work-w")
	// A branch topic leaves no room for one under topic/.
	runGit(t, f.root, "branch", "topic")
	f.set("x", completed)
	report, err := f.provider.Reconcile(t.Context(), func(context.Context, extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
		return completed, nil
	})
	if err == nil || report.Removed != 0 || len(report.Attention) != 1 || report.Attention[0].Code != "cleanup_failed" || runGit(t, r.Dir, "rev-parse", "topic/try") != try {
		t.Fatalf("a branch that couldn't be saved: %+v, %v", report, err)
	}
	runGit(t, f.root, "branch", "-D", "topic")
	if report := f.reconcile(); report.Removed != 1 || exists(r.Dir) || f.branches()["topic/try-"+r.Ref] != try {
		t.Fatalf("once it could be: %+v, branches %v", report, f.branches())
	}
}

// A worktree shares its branches with the checkout, so only commits on a
// detached HEAD go with it: they are kept on a branch. One on a branch, or
// detached where a branch or a remote is, adds nothing.
func TestWorktreeRemovalSavesADetachedHead(t *testing.T) {
	for _, mode := range []string{extension.ResourceWork, extension.ResourceFresh} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			acquire := func(work string) extension.Resource {
				t.Helper()
				r, err := f.acquire(owner(work, "x-"+work), cfg(nil), mode, nil)
				if err != nil {
					t.Fatal(err)
				}
				f.set("x-"+work, completed)
				return r
			}
			lost, clean, broken, gone := acquire("lost"), acquire("clean"), acquire("broken"), acquire("gone")
			for _, r := range []extension.Resource{lost, clean, broken, gone} {
				runGit(t, r.Dir, "switch", "-q", "--detach")
			}
			detached := commitTo(t, lost.Dir, "detached")
			// The checkout still knows the HEAD of one whose link to it, or
			// whose directory, is gone.
			unlinked, deleted := commitTo(t, broken.Dir, "unlinked"), commitTo(t, gone.Dir, "deleted")
			if err := os.Remove(filepath.Join(broken.Dir, ".git")); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(gone.Dir); err != nil {
				t.Fatal(err)
			}
			before := f.branches()
			if report := f.reconcile(); report.Removed != 4 || exists(lost.Dir) || exists(clean.Dir) || exists(broken.Dir) {
				t.Fatalf("after the Work completed: %+v", report)
			}
			f.wantBranches(before, map[string]string{"detached-" + lost.Ref: detached, "detached-" + broken.Ref: unlinked, "detached-" + gone.Ref: deleted})
			if list := runGit(t, f.root, "worktree", "list"); strings.Contains(list, mode+"-") {
				t.Fatalf("worktrees still registered: %s", list)
			}
		})
	}
}

// The sweep and the report before a move count commits on any branch of a
// clone, which goes with it. A worktree's other branches are the checkout's.
func TestSweepKeepsACloneWithAnUnpushedBranch(t *testing.T) {
	f := newFixture(t)
	finished := extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, WorkDone: true}
	acquire := func(work, mode string) extension.Resource {
		t.Helper()
		r, err := f.acquire(owner(work, "x-"+work), cfg(nil), mode, nil)
		if err != nil {
			t.Fatal(err)
		}
		f.set("x-"+work, finished)
		return r
	}
	side, clean, tree := acquire("side", ModeClone), acquire("clean", ModeClone), acquire("tree", extension.ResourceWork)
	for _, r := range []extension.Resource{side, tree} {
		runGit(t, r.Dir, "switch", "-qc", "try-"+r.Ref)
		commitTo(t, r.Dir, "try")
		runGit(t, r.Dir, "switch", "-q", "-")
	}
	f.reconcile()
	found, err := f.provider.Unsaved(t.Context())
	if err != nil || len(found) != 1 || found[0].Ref != side.Ref || found[0].Kept != keptUnpushed {
		t.Fatalf("unsaved %+v, %v", found, err)
	}
	report := f.sweep()
	if got, want := spares(report.Kept), spares([]extension.ResourceSpare{{Ref: side.Ref, Spare: spareFinished, Kept: keptUnpushed}}); got != want {
		t.Fatalf("kept:\n got %s\nwant %s", got, want)
	}
	if !exists(side.Dir) || exists(clean.Dir) || exists(tree.Dir) {
		t.Fatalf("the sweep took the wrong workspaces: %+v", report)
	}
}

// At a site no checkout can take a branch, so a clone with a commit no remote
// has on any of them is retained, HEAD pushed or not yet born. One whose
// branches are all pushed goes at once.
func TestCloneAtSiteWithAnUnpushedBranchIsRetained(t *testing.T) {
	f := newSiteFixture(t)
	acquire := func(work string) extension.Resource {
		t.Helper()
		r, err := f.acquireAt("ssh/one", owner(work, "x-"+work), repoCfg(f.origin, nil), extension.ResourceRequest{})
		if err != nil {
			t.Fatal(err)
		}
		f.set("x-"+work, completed)
		return r
	}
	side, unborn, pushed := acquire("side"), acquire("unborn"), acquire("pushed")
	for _, r := range []extension.Resource{side, unborn, pushed} {
		runGit(t, r.Dir, "switch", "-qc", "experiment-"+r.Ref)
		commitTo(t, r.Dir, "experiment")
	}
	runGit(t, side.Dir, "switch", "-q", "-")
	runGit(t, unborn.Dir, "switch", "-q", "--orphan", "empty")
	runGit(t, pushed.Dir, "push", "-q", "origin", "--all")
	runGit(t, pushed.Dir, "switch", "-q", "-")

	report := f.reconcile()
	if report.Removed != 1 || report.Retained != 2 || !exists(side.Dir) || !exists(unborn.Dir) || exists(pushed.Dir) {
		t.Fatalf("after the Works completed: %+v", report)
	}
	for _, a := range report.Attention {
		if a.Code != keptUnpushed {
			t.Errorf("retained as %q, want %s", a.Code, keptUnpushed)
		}
	}
	f.advance(25 * time.Hour)
	if report := f.reconcile(); report.Removed != 2 || exists(side.Dir) || exists(unborn.Dir) {
		t.Fatalf("retention over: %+v", report)
	}
}
