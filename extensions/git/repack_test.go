//go:build !windows

package git

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// aroundClone has the provider run during in place of each `git clone`, with
// $git the real one, $src the checkout, $dst the clone and $n how many clones
// there have been, this one included. It returns how to read that count.
func (f *fixture) aroundClone(during string) func() int {
	f.t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		f.t.Fatal(err)
	}
	count := filepath.Join(f.dir, "clones")
	wrapper := filepath.Join(f.dir, "git-around-clone")
	writeProgram(f.t, wrapper, fmt.Sprintf(`#!/bin/sh
git='%s' src='%s' count='%s'
case " $* " in *" clone "*) ;; *) exec "$git" "$@";; esac
echo >> "$count"
n=$(grep -c '' "$count")
for dst; do :; done
%s
`, git, f.root, count, during))
	f.provider.o.Git = wrapper
	return func() int {
		b, _ := os.ReadFile(count)
		return strings.Count(string(b), "\n")
	}
}

// repackedAway is a clone whose copy came to the objects in $lost, paths under
// .git/objects, after a repack of the checkout had deleted them, and had
// listed the packs before the new one was there.
const repackedAway = `
"$git" "$@" || exit
for o in $lost; do rm -f "$dst/.git/objects/$o"; done
"$git" -C "$src" repack -a -d -q
`

func loosePath(object string) string { return object[:2] + "/" + object[2:] }

// A repack of the checkout that deletes objects while they are copied costs
// the clone another try, and the workspace is made whole: when git fails to
// copy a file, when the fetch after it finds commits gone, and when git notices
// nothing because what is gone is only in a branch's history.
func TestCloneIsMadeAgainWhenTheCheckoutIsRepackedUnderIt(t *testing.T) {
	for name, tc := range map[string]struct {
		lost []string
		then string
	}{
		"the copy fails":             {then: `rm -rf "$dst"; echo "fatal: failed to copy file to '$dst/x': No such file or directory" >&2; exit 128`},
		"the fetch finds them gone":  {lost: []string{"origin/main", "main", "main~1:a.txt"}},
		"only an old commit is gone": {lost: []string{"main~1"}},
		"only an old file is gone":   {lost: []string{"main~1:a.txt"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			for _, body := range []string{"only then", "now"} {
				write(t, f.root, "a.txt", body)
				runGit(t, f.root, "commit", "-qam", body)
			}
			runGit(t, f.root, "push", "-q", "origin", "main")
			// The checkout's main is behind the remote's, as an operator's is.
			f.push("c.txt", "v1")
			runGit(t, f.root, "fetch", "-q", "origin")
			runGit(t, f.root, "commit-graph", "write", "--reachable")
			var lost []string
			for _, rev := range tc.lost {
				at := loosePath(runGit(t, f.root, "rev-parse", rev))
				if !exists(filepath.Join(f.root, ".git", "objects", at)) {
					t.Fatalf("fixture: %s is not a loose object", rev)
				}
				lost = append(lost, at)
			}
			clones := f.aroundClone(`[ "$n" = 1 ] || exec "$git" "$@"` + "\nlost='" + strings.Join(lost, " ") + "'" + repackedAway + tc.then)
			var log strings.Builder
			r, err := f.acquire(owner("1", "x1"), cfg(map[string]any{"mode": "clone"}), "", &log)
			if err != nil {
				t.Fatal(err)
			}
			if clones() != 2 || !strings.Contains(log.String(), "the clone is made again") {
				t.Fatalf("%d clones, want 2; log: %s", clones(), log.String())
			}
			runGit(t, r.Dir, "fsck", "--full", "--strict")
			if got := runGit(t, r.Dir, "rev-parse", "HEAD"); got != runGit(t, f.root, "rev-parse", "origin/main") {
				t.Fatalf("the clone is at %s, not at the checkout's origin/main", got)
			}
			runGit(t, r.Dir, "cat-file", "-e", "HEAD~2:a.txt")
		})
	}
}

// A repack that leaves the copy whole costs no second try.
func TestCloneIsKeptWhenARepackCostItNothing(t *testing.T) {
	f := newFixture(t)
	clones := f.aroundClone("lost=" + repackedAway)
	r, err := f.acquire(owner("1", "x1"), cfg(map[string]any{"mode": "clone"}), "", nil)
	if err != nil || clones() != 1 {
		t.Fatalf("%d clones, want 1: %v", clones(), err)
	}
	runGit(t, r.Dir, "fsck", "--full", "--strict")
}

// A checkout whose objects never stay put fails the run in the end, with what
// git said.
func TestCloneGivesUpOnACheckoutThatKeepsMoving(t *testing.T) {
	f := newFixture(t)
	clones := f.aroundClone(`rm -rf "$dst"; echo "fatal: failed to copy file to '$dst/x': No such file or directory" >&2; exit 128`)
	_, err := f.acquire(owner("1", "x1"), cfg(map[string]any{"mode": "clone"}), "", nil)
	if err == nil || !strings.Contains(err.Error(), "failed to copy file") || clones() != cloneTries {
		t.Fatalf("%d clones, want %d: %v", clones(), cloneTries, err)
	}
}

// A checkout that has lost an object itself fails at the first try, with git's
// own error.
func TestCloneOfACheckoutThatLostAnObjectFails(t *testing.T) {
	f := newFixture(t)
	tip := runGit(t, f.root, "rev-parse", "HEAD")
	tree := runGit(t, f.root, "rev-parse", "HEAD^{tree}")
	// The remote can't give it back.
	runGit(t, f.root, "remote", "set-url", "origin", filepath.Join(f.dir, "nowhere.git"))
	if err := os.Remove(filepath.Join(f.root, ".git", "objects", loosePath(tree))); err != nil {
		t.Fatal(err)
	}
	clones := f.aroundClone(`exec "$git" "$@"`)
	_, err := f.acquire(owner("1", "x1"), cfg(map[string]any{"mode": "clone"}), "", nil)
	if err == nil || clones() != 1 {
		t.Fatalf("%d clones, want 1 that fails: %v", clones(), err)
	}
	// Which of the two git names depends on how it came to miss the tree.
	if !strings.Contains(err.Error(), tree) && !strings.Contains(err.Error(), tip) {
		t.Fatalf("the error names neither the lost tree %s nor its commit %s: %v", tree, tip, err)
	}
}

// The repack that the provider's own fetch sets off in the checkout runs in the
// foreground, and so is over before anything is copied from it.
func TestMaintenanceOfTheCheckoutIsOverBeforeItIsCloned(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"c.txt", "d.txt", "e.txt"} {
		f.push(name, "v1")
		runGit(t, f.root, "-c", "gc.auto=0", "-c", "fetch.unpackLimit=1", "fetch", "-q", "origin")
	}
	f.push("f.txt", "v1")
	// Whatever strategy this git takes by default, it is gc that runs.
	for key, value := range map[string]string{"gc.autoPackLimit": "1", "fetch.unpackLimit": "1", "maintenance.gc.enabled": "true"} {
		runGit(t, f.root, "config", key, value)
	}
	// Git asks this hook before the repack. One in the background can also be
	// over in time, so what tells them apart is the config it runs with.
	detach := filepath.Join(f.dir, "detach")
	writeProgram(t, filepath.Join(f.root, ".git", "hooks", "pre-auto-gc"), "#!/bin/sh\nfor k in gc maintenance; do git config --get $k.autoDetach; done > '"+detach+"'\n:\n")
	packs := filepath.Join(f.dir, "packs")
	f.aroundClone(`ls "$src"/.git/objects/pack/*.pack > '` + packs + `'; exec "$git" "$@"`)
	if _, err := f.acquire(owner("1", "x1"), cfg(map[string]any{"mode": "clone"}), "", nil); err != nil {
		t.Fatal(err)
	}
	if got := read(t, detach); got != "false\nfalse\n" {
		t.Fatalf("the repack may run in the background: autoDetach is %q", got)
	}
	if got := strings.Fields(read(t, packs)); len(got) != 1 {
		t.Fatalf("the checkout had %d packs when it was cloned, want the 1 that gc leaves: %v", len(got), got)
	}
}
