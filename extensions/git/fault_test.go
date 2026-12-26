//go:build !windows

package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// faults are the ways a git command gives no answer.
var faults = []string{"killed", "killed-after", "cancelled", "not-started"}

// faulty makes the nth git command the provider runs from now give no
// answer: killed before it does anything, killed once it has, its context
// cancelled, or (from the nth on) git not starting.
type faulty struct {
	*fixture
	real string
	kind string
	left int
	hit  bool
	stop context.CancelFunc
}

func newFaulty(t *testing.T, kind string) *faulty {
	f := &faulty{fixture: newFixture(t), kind: kind}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	f.real = filepath.Join(f.dir, "git-wrapper")
	script := fmt.Sprintf("#!/bin/sh\ncase $FAULT in\nkilled) kill -9 $$;;\nkilled-after) FAULT= %s \"$@\" >/dev/null 2>&1; kill -9 $$;;\nesac\nexec %s \"$@\"\n", git, git)
	writeProgram(t, f.real, script)
	f.install()
	return f
}

// install puts the fault in the current provider. Every git command asks for
// its environment before it starts.
func (f *faulty) install() {
	f.provider.o.Git = f.real
	f.provider.stopWithin = func(string) {}
	f.provider.o.Environ = func() []string {
		env := os.Environ()
		if f.left == 0 {
			return env
		}
		if f.left--; f.left > 0 {
			return env
		}
		f.hit = true
		switch f.kind {
		case "cancelled":
			f.stop()
		case "not-started":
			f.provider.o.Git = filepath.Join(f.dir, "no-git")
		default:
			env = append(env, "FAULT="+f.kind)
		}
		return env
	}
}

// at runs do with the nth git command faulty and reports whether do ran that
// many.
func (f *faulty) at(n int, do func(context.Context)) bool {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.left, f.hit, f.stop = n, false, cancel
	do(ctx)
	f.left, f.provider.o.Git = 0, f.real
	return f.hit
}

// eachStep runs step for the first git command, the second and so on, until
// there is none left to fail.
func eachStep(t *testing.T, step func(n int) bool) {
	t.Helper()
	for n := 1; step(n); n++ {
		if n > 100 {
			t.Fatal("the steps never ended")
		}
	}
}

func eachFault(t *testing.T, kinds, modes []string, run func(t *testing.T, f *faulty, mode string)) {
	for _, mode := range modes {
		for _, kind := range kinds {
			t.Run(mode+"/"+kind, func(t *testing.T) {
				t.Parallel()
				run(t, newFaulty(t, kind), mode)
			})
		}
	}
}

func (f *faulty) try(ctx context.Context, o extension.ResourceOwner, mode, branch string) (extension.Resource, error) {
	r := extension.ResourceRequest{Mode: mode}
	if branch != "" {
		r.Params = branchParams(branch)
	}
	return extension.BindResources(f.provider, o, cfg(nil)).Acquire(ctx, r)
}

func (f *faulty) must(o extension.ResourceOwner, mode, branch string) extension.Resource {
	f.t.Helper()
	r, err := f.try(context.Background(), o, mode, branch)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// unsaved leaves an unpushed commit and an uncommitted edit in dir, and
// returns the commit.
func unsaved(t *testing.T, dir string) string {
	t.Helper()
	write(t, dir, "work.txt", "committed")
	runGit(t, dir, "add", "work.txt")
	runGit(t, dir, "commit", "-qm", "unpushed")
	write(t, dir, "a.txt", "editing")
	return runGit(t, dir, "rev-parse", "HEAD")
}

func holds(t *testing.T, dir, commit string) bool {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "a.txt"))
	return err == nil && string(b) == "editing" && runGit(t, dir, "rev-parse", "HEAD") == commit
}

// transient fails the test when an error says the acquisition can't succeed.
func transient(t *testing.T, n int, err error) {
	t.Helper()
	for _, permanent := range []error{extension.ErrInvalid, extension.ErrUnsupported, extension.ErrResourceSetup, extension.ErrResourceNotFound} {
		if errors.Is(err, permanent) {
			t.Fatalf("step %d: %v is not one to try again", n, err)
		}
	}
}

// Whatever git command of a reuse gives no answer, the workspace keeps its
// commit and its edit, the failure is one to try again, and trying again
// gets the same workspace.
func TestReuseSurvivesGitNotAnswering(t *testing.T) {
	for _, moved := range []bool{false, true} {
		kinds := faults
		if moved {
			kinds = faults[:1]
		}
		t.Run(fmt.Sprintf("moved=%v", moved), func(t *testing.T) {
			eachFault(t, kinds, []string{extension.ResourceWork, ModeClone, extension.ResourceFresh}, func(t *testing.T, f *faulty, mode string) {
				o := owner("w", "x")
				r := f.must(o, mode, "")
				commit := unsaved(t, r.Dir)
				if moved {
					f.moveState()
					f.install()
					r.Dir = filepath.Join(f.provider.o.StateDir, "workspaces", r.Ref)
					// Reattaching by Lookup and Reconcile must be as careful.
					f.at(1, func(ctx context.Context) {
						_, err := f.provider.Lookup(ctx, o, r.Ref)
						if err == nil {
							t.Fatal("a lookup git didn't answer found the workspace")
						}
						transient(t, 0, err)
					})
				}
				failures := 0
				eachStep(t, func(n int) bool {
					var again extension.Resource
					var err error
					hit := f.at(n, func(ctx context.Context) { again, err = f.try(ctx, o, mode, "") })
					if err != nil {
						failures++
						transient(t, n, err)
					} else if again.Dir != r.Dir || again.Created {
						t.Fatalf("step %d: got %+v", n, again)
					}
					if exists(f.provider.asideDir()) {
						t.Fatalf("step %d: the workspace was set aside", n)
					}
					if moved && n == 1 {
						r.Dir = filepath.Join(f.provider.o.StateDir, "workspaces", r.Ref)
					}
					if !moved && !holds(t, r.Dir, commit) {
						t.Fatalf("step %d: the work is gone (%v)", n, err)
					}
					return hit
				})
				if again := f.must(o, mode, ""); again.Dir != r.Dir || again.Created || !holds(t, r.Dir, commit) {
					t.Fatalf("trying again: %+v", again)
				}
				if failures == 0 {
					t.Fatal("no step failed")
				}
			})
		})
	}
}

// Whatever git command of a cleanup gives no answer, the commits of the Work's
// branch, of another and of a detached HEAD are kept: in the checkout, or in
// the workspace, which is cleaned up later.
func TestCleanupSurvivesGitNotAnswering(t *testing.T) {
	eachFault(t, faults, []string{extension.ResourceWork, ModeClone}, func(t *testing.T, f *faulty, mode string) {
		status := func(context.Context, extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
			return extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, ExecutionSucceeded: true, WorkDone: true, WorkSucceeded: true}, nil
		}
		var r extension.Resource
		var commit string
		var commits []string
		kept := 0
		eachStep(t, func(n int) bool {
			// One a failed cleanup kept is cleaned up again at the next step.
			if r.Dir == "" || !exists(r.Dir) {
				name := fmt.Sprintf("w%d", n)
				r = f.must(owner(name, "x-"+name), mode, "agent/"+name)
				own := unsaved(t, r.Dir)
				side := runGit(t, r.Dir, "commit-tree", "HEAD^{tree}", "-p", "origin/main", "-m", "side "+name)
				runGit(t, r.Dir, "branch", "side-"+name, side)
				runGit(t, r.Dir, "switch", "-q", "--detach")
				runGit(t, r.Dir, "commit", "-q", "--allow-empty", "-m", "detached "+name)
				commit = runGit(t, r.Dir, "rev-parse", "HEAD")
				commits = []string{own, side, commit}
			}
			hit := f.at(n, func(ctx context.Context) { _, _ = f.provider.Reconcile(ctx, status) })
			if exists(r.Dir) {
				kept++
				if !holds(t, r.Dir, commit) {
					t.Fatalf("step %d: the kept workspace lost its work", n)
				}
			} else {
				for i, c := range commits {
					if !hasCommit(f.root, c) || runGit(t, f.root, "branch", "--contains", c) == "" {
						t.Fatalf("step %d: the workspace went without commit %d", n, i)
					}
				}
			}
			return hit
		})
		if exists(r.Dir) || f.leaseFiles() != 0 {
			t.Fatal("cleaning up again left the workspace or its lease")
		}
		if kept == 0 {
			t.Fatal("no step kept the workspace")
		}
	})
}

// Whatever git command of a take-over gives no answer, the other Work's
// workspace keeps its commit and edit, and trying again takes it over.
func TestTakeOverSurvivesGitNotAnswering(t *testing.T) {
	eachFault(t, faults[:2], []string{extension.ResourceWork, ModeClone}, func(t *testing.T, f *faulty, mode string) {
		var old extension.Resource
		var branch, commit string
		eachStep(t, func(n int) bool {
			if old.Dir == "" || !exists(old.Dir) {
				branch = fmt.Sprintf("agent/%d", n)
				a := owner(fmt.Sprintf("a%d", n), fmt.Sprintf("xa%d", n))
				old = f.must(a, mode, branch)
				commit = unsaved(t, old.Dir)
				f.set(string(a.ExecutionID), extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, WorkDone: true})
				f.reconcile()
			}
			b := owner("b-"+strings.TrimPrefix(branch, "agent/"), "xb")
			var got extension.Resource
			var err error
			hit := f.at(n, func(ctx context.Context) { got, err = f.try(ctx, b, mode, branch) })
			transient(t, n, err)
			// Another creation's record-keeping in between takes nothing.
			runGit(t, f.root, "worktree", "prune")
			if err != nil && !exists(old.Dir) {
				got = f.must(b, mode, branch) // Taken over, but not handed out.
			} else if err != nil {
				got = old
			}
			if !holds(t, got.Dir, commit) || got.Dir != old.Dir && got.Created {
				t.Fatalf("step %d: after %v, %s lost the work", n, err, got.Dir)
			}
			return hit
		})
		if exists(old.Dir) {
			t.Fatal("trying again never took the workspace over")
		}
	})
}

// Whatever git command of a creation gives no answer, trying again makes a
// whole workspace on the branch the checkout has, with its commits.
func TestCreateSurvivesGitNotAnswering(t *testing.T) {
	create := func(t *testing.T, f *faulty, mode string) {
		commit := runGit(t, f.root, "commit-tree", "main^{tree}", "-p", "main", "-m", "saved")
		eachStep(t, func(n int) bool {
			branch := fmt.Sprintf("agent/%d", n)
			runGit(t, f.root, "update-ref", "refs/heads/"+branch, commit)
			o := owner(fmt.Sprintf("w%d", n), fmt.Sprintf("x%d", n))
			path := filepath.Join(f.provider.o.StateDir, "workspaces", refFor(mode, o))
			var err error
			hit := f.at(n, func(ctx context.Context) { _, err = f.try(ctx, o, mode, branch) })
			transient(t, n, err)
			if err != nil && !exists(path) {
				if !hit {
					t.Fatal(err)
				}
				return true
			}
			// Made, or made but not handed out: it is whole either way.
			r := f.must(o, mode, branch)
			if runGit(t, r.Dir, "rev-parse", branch) != commit || runGit(t, r.Dir, "status", "--porcelain") != "" || runGit(t, r.Dir, "remote", "get-url", "origin") != f.origin {
				t.Fatalf("step %d: after %v, the workspace isn't whole", n, err)
			}
			return hit
		})
	}
	eachFault(t, faults[:2], []string{extension.ResourceWork}, create)
	// A clone takes many more commands, each tried in turn.
	eachFault(t, faults[:1], []string{ModeClone}, create)
}

// A shared checkout git gives no answer about is tried again, not blamed on
// the binding.
func TestCheckoutGitNotAnswering(t *testing.T) {
	eachFault(t, faults, []string{extension.ResourceShared}, func(t *testing.T, f *faulty, mode string) {
		f.at(1, func(ctx context.Context) {
			_, err := f.try(ctx, owner("w", "x"), mode, "")
			if err == nil {
				t.Fatal("acquired a checkout git didn't answer about")
			}
			transient(t, 1, err)
		})
		for _, dir := range []string{"origin", "nowhere"} {
			write(t, f.dir, "origin/sub.txt", "not a repository")
			_, err := extension.BindResources(f.provider, owner("w", "x"), cfg(map[string]any{"checkout": dir})).Acquire(context.Background(), extension.ResourceRequest{Mode: mode})
			if !errors.Is(err, extension.ErrInvalid) {
				t.Fatalf("checkout %s: %v, want ErrInvalid", dir, err)
			}
		}
	})
}

// A directory git says isn't the lease's workspace any more is kept whole and
// reported, and a new workspace is made in its place.
func TestBrokenWorkspaceIsSetAside(t *testing.T) {
	for _, mode := range []string{extension.ResourceWork, ModeClone, extension.ResourceFresh} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			o := owner("w", "x")
			r, err := f.acquire(o, cfg(nil), mode, nil)
			if err != nil {
				t.Fatal(err)
			}
			commit := unsaved(t, r.Dir)
			if err := os.Rename(filepath.Join(r.Dir, ".git"), filepath.Join(r.Dir, "git-gone")); err != nil {
				t.Fatal(err)
			}
			var log strings.Builder
			again, err := f.acquire(o, cfg(nil), mode, &log)
			if err != nil {
				t.Fatal(err)
			}
			if again.Dir != r.Dir || !again.Created || read(t, filepath.Join(r.Dir, "a.txt")) != "v1" {
				t.Fatalf("made again: %+v", again)
			}
			aside, err := f.provider.setAsides()
			if err != nil || len(aside) != 1 || aside[0].ref != r.Ref || read(t, filepath.Join(aside[0].path, "a.txt")) != "editing" || !strings.Contains(log.String(), aside[0].path) {
				t.Fatalf("set aside %+v, %v; log %s", aside, err, log.String())
			}
			if !strings.Contains(read(t, aside[0].path+".json"), `"w"`) {
				t.Fatal("the record doesn't name the Work")
			}
			// The commit outlives a gc: on its branch, under a ref of its own
			// (a detached one) or in the clone's own repository.
			if mode == ModeClone {
				if err := os.Rename(filepath.Join(aside[0].path, "git-gone"), filepath.Join(aside[0].path, ".git")); err != nil {
					t.Fatal(err)
				}
				runGit(t, aside[0].path, "cat-file", "-e", commit)
			} else if refs := runGit(t, f.root, "for-each-ref", "--contains", commit); refs == "" {
				t.Fatal("no ref keeps the commit")
			}
			if a := f.reconcile().Attention; len(a) != 1 || a[0].Code != "set_aside" || a[0].Ref != r.Ref {
				t.Fatalf("attention %+v", a)
			}
			unsavedList, err := f.provider.Unsaved(context.Background())
			if err != nil || len(unsavedList) == 0 || unsavedList[len(unsavedList)-1].Kept != keptSetAside {
				t.Fatalf("unsaved %+v, %v", unsavedList, err)
			}
		})
	}
}
