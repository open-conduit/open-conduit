package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// On a disk that ignores letter case, git takes objects/INFO/Alternates for
// the file that says which repository to borrow from. The commits it borrows
// don't reach the checkout. The macOS CI job runs this, and must not skip it.
func TestCloneBorrowingInAnotherCaseIsNotSavedOnADiskThatIgnoresCase(t *testing.T) {
	f := newFixture(t)
	if !exists(filepath.Join(f.dir, "REPO")) {
		if runtime.GOOS == "darwin" && os.Getenv("OPEN_CONDUIT_SANDBOX_TESTS") == "1" {
			t.Fatal("this test needs a disk that ignores letter case")
		}
		t.Skip("this disk tells letter case apart; the macOS CI job runs this test")
	}
	theirs := commitTo(t, f.other, "theirs")
	r, err := f.acquire(owner("w", "x"), cfg(map[string]any{"mode": "clone", "retain_failed_seconds": 3600}), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	before := f.branches()
	if err := os.RemoveAll(filepath.Join(r.Dir, ".git", "objects", "info")); err != nil {
		t.Fatal(err)
	}
	write(t, r.Dir, ".git/objects/INFO/Alternates", filepath.Join(f.other, ".git", "objects")+"\n")
	// Git does borrow through it here: it has the other repository's commit.
	runGit(t, r.Dir, "branch", "borrowed", theirs)
	f.set("x", completed)
	wantKept(t, f.reconcile(), r)
	f.advance(2 * time.Hour)
	if report := f.reconcile(); report.Removed != 1 || exists(r.Dir) {
		t.Fatalf("retention over: %+v", report)
	}
	f.wantBranches(before, nil)
	if hasCommit(f.root, theirs) {
		t.Fatal("the checkout has a commit of the other repository")
	}
}

// A Mac's older disks also ignore characters that don't show, and any Mac's
// takes a long s for an s.
func TestSameName(t *testing.T) {
	for name, want := range map[string]bool{
		"alternates": true, "ALTERNATES": true, "alternate\u017f": true, "alter\u200cnates": true, "\ufeffAlternates": true,
		"alternate": false, "http-alternates": false, "alternates ": false,
	} {
		if got := sameName(name, "alternates"); got != want {
			t.Errorf("%q: %v, want %v", name, got, want)
		}
	}
}

// Removing a link in a clone's place removes the link: what runs where it
// leads goes on, and what is there stays.
func TestRemovingALinkedCloneLeavesWhereItLeads(t *testing.T) {
	f := newFixture(t)
	r, err := f.acquire(owner("w", "x"), cfg(map[string]any{"mode": "clone", "retain_failed_seconds": 3600}), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	rename(t, r.Dir, r.Dir+"-gone")
	link(t, f.other, r.Dir)
	var stopped []string
	f.provider.stopWithin = func(path string) { stopped = append(stopped, path) }
	f.set("x", completed)
	wantKept(t, f.reconcile(), r)
	f.advance(2 * time.Hour)
	if report := f.reconcile(); report.Removed != 1 || exists(r.Dir) || !exists(filepath.Join(f.other, "a.txt")) {
		t.Fatalf("retention over: %+v", report)
	}
	if len(stopped) != 0 {
		t.Fatalf("stopped what runs from %v", stopped)
	}
}

// object is the path in the clone at dir of the file that holds one of its
// objects, which can then be written.
func object(t *testing.T, dir, name string) string {
	t.Helper()
	id := runGit(t, dir, "rev-parse", name)
	path := filepath.Join(".git", "objects", id[:2], id[2:])
	if err := os.Chmod(filepath.Join(dir, path), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// pack is the clone's one pack, or its index, which can then be written.
func pack(t *testing.T, dir, ext string) string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(dir, ".git", "objects", "pack", "*."+ext))
	if err != nil || len(found) != 1 {
		t.Fatalf("packs %v, %v", found, err)
	}
	if err := os.Chmod(found[0], 0o600); err != nil {
		t.Fatal(err)
	}
	return found[0]
}

// empty leaves a file of the clone's at dir with nothing in the object that
// holds it, as a machine that lost power may.
func empty(t *testing.T, dir, file string) {
	t.Helper()
	write(t, dir, object(t, dir, file), "")
}

const noCommit = "1234567890123456789012345678901234567890"

// What git can read of a broken clone is saved. The clone is then kept for its
// retention time, reported once with its Work and what git said, and removed.
func TestUnreadableCloneIsSavedInPartThenRemoved(t *testing.T) {
	for name, broken := range map[string]struct {
		why       string
		own, side bool // Which branches can still be saved.
		alter     func(t *testing.T, dir string)
	}{
		"another branch's commit is gone": {"bad object", true, true, func(t *testing.T, dir string) {
			write(t, dir, ".git/refs/heads/gone", noCommit+"\n")
		}},
		"another branch is garbage": {"ignoring broken ref refs/heads/bad", true, true, func(t *testing.T, dir string) {
			write(t, dir, ".git/refs/heads/bad", "rubbish\n")
		}},
		"the Work's branch's commit is gone": {"refs/heads/agent/work-w", false, true, func(t *testing.T, dir string) {
			write(t, dir, ".git/refs/heads/agent/work-w", noCommit+"\n")
		}},
		"a file of the Work's branch is empty": {"is empty", false, true, func(t *testing.T, dir string) {
			empty(t, dir, "agent/work-w:own")
		}},
		"a file of another branch is empty": {"is empty", true, false, func(t *testing.T, dir string) {
			empty(t, dir, "side:side")
		}},
		"a commit of another branch is corrupt": {"git bundle", true, false, func(t *testing.T, dir string) {
			write(t, dir, object(t, dir, "side"), "not a commit")
		}},
		"the pack is cut short": {"does not match index", false, false, func(t *testing.T, dir string) {
			runGit(t, dir, "gc", "-q")
			path := pack(t, dir, "pack")
			if err := os.Truncate(path, 200); err != nil {
				t.Fatal(err)
			}
		}},
		// The branches are all there, and need only a HEAD for git to see them.
		"no HEAD": {"no HEAD", true, true, func(t *testing.T, dir string) {
			rename(t, filepath.Join(dir, ".git", "HEAD"), filepath.Join(dir, ".git", "HEAD-gone"))
		}},
		"an empty HEAD": {"no HEAD", true, true, func(t *testing.T, dir string) {
			write(t, dir, ".git/HEAD", "")
		}},
		"no objects": {"no objects", false, false, func(t *testing.T, dir string) {
			rename(t, filepath.Join(dir, ".git", "objects"), filepath.Join(dir, "gone"))
		}},
		"no refs": {"no refs", false, false, func(t *testing.T, dir string) {
			rename(t, filepath.Join(dir, ".git", "refs"), filepath.Join(dir, "gone"))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			r, err := f.acquire(owner("w", "x"), cfg(map[string]any{"mode": "clone", "retain_failed_seconds": 3600}), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			own := commitTo(t, r.Dir, "own")
			runGit(t, r.Dir, "switch", "-qc", "side", "origin/main")
			side := commitTo(t, r.Dir, "side")
			runGit(t, r.Dir, "switch", "-q", "agent/work-w")
			before, saved := f.branches(), map[string]string{}
			if broken.own {
				saved["agent/work-w"] = own
			}
			if broken.side {
				saved["side-"+r.Ref] = side
			}
			broken.alter(t, r.Dir)
			log := f.logged()
			f.set("x", completed)
			for range 2 {
				report := f.reconcile()
				if a := report.Attention; len(a) != 1 || a[0].Ref != r.Ref || a[0].State != stateRetained || a[0].Code != keptUnreadable || a[0].RetainUntil.IsZero() || !exists(r.Dir) {
					t.Fatalf("want the clone kept as %s: %+v", keptUnreadable, report)
				}
				f.wantBranches(before, saved)
			}
			f.advance(2 * time.Hour)
			if report := f.reconcile(); report.Removed != 1 || len(report.Attention) != 0 || exists(r.Dir) || f.leaseFiles() != 0 {
				t.Fatalf("retention over: %+v", report)
			}
			f.wantBranches(before, saved)
			if got := log.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, r.Dir) || !strings.Contains(got, "work w ") || !strings.Contains(got, broken.why) {
				t.Fatalf("want one line with the clone's Work, path and %q, got %q", broken.why, got)
			}
		})
	}
}

// A remote-tracking branch git can't read costs none of the clone's commits,
// though git can't count what the remote has without it.
func TestCloneWithABrokenRemoteBranchIsSavedWhole(t *testing.T) {
	f := newFixture(t)
	r, err := f.acquire(owner("w", "x"), cfg(map[string]any{"mode": "clone"}), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	own := commitTo(t, r.Dir, "own")
	runGit(t, r.Dir, "switch", "-q", "--detach")
	detached := commitTo(t, r.Dir, "detached")
	before := f.branches()
	write(t, r.Dir, ".git/refs/remotes/origin/gone", noCommit+"\n")
	f.set("x", completed)
	if report := f.reconcile(); report.Removed != 1 || exists(r.Dir) {
		t.Fatalf("after the Work completed: %+v", report)
	}
	f.wantBranches(before, map[string]string{"agent/work-w": own, "detached-" + r.Ref: detached})
}

// While the checkout won't take a branch the clone can give, the clone stays
// however long that lasts, even with another branch that is past saving.
func TestCloneStaysWhileTheCheckoutRefusesABranch(t *testing.T) {
	f := newFixture(t)
	r, err := f.acquire(owner("w", "x"), cfg(map[string]any{"mode": "clone", "retain_failed_seconds": 3600}), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, r.Dir, "switch", "-qc", "topic/try")
	try := commitTo(t, r.Dir, "try")
	runGit(t, r.Dir, "switch", "-q", "agent/work-w")
	write(t, r.Dir, ".git/refs/heads/gone", noCommit+"\n")
	// A branch topic leaves no room for one under topic/.
	runGit(t, f.root, "branch", "topic")
	for range 3 {
		report, err := f.provider.Reconcile(t.Context(), func(context.Context, extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
			return completed, nil
		})
		if err == nil || len(report.Attention) != 1 || report.Attention[0].Code != "cleanup_failed" || runGit(t, r.Dir, "rev-parse", "topic/try") != try {
			t.Fatalf("a branch the checkout refused: %+v, %v", report, err)
		}
		f.advance(48 * time.Hour)
	}
	runGit(t, f.root, "branch", "-D", "topic")
	f.set("x", completed)
	if a := f.reconcile().Attention; len(a) != 1 || a[0].Code != keptUnreadable || f.branches()["topic/try-"+r.Ref] != try {
		t.Fatalf("once it took it: %+v, branches %v", a, f.branches())
	}
}

// Git that works nowhere, here for a mistake in the operator's own config, says
// nothing about the clone, which stays however long that lasts.
func TestCloneStaysWhileGitWorksNowhere(t *testing.T) {
	f := newFixture(t)
	r, err := f.acquire(owner("w", "x"), cfg(map[string]any{"mode": "clone", "retain_failed_seconds": 3600}), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	own := commitTo(t, r.Dir, "own")
	before := f.branches()
	write(t, f.dir, "gitconfig", "[user\n")
	f.provider.o.Environ = func() []string {
		return append(os.Environ(), "GIT_CONFIG_GLOBAL="+filepath.Join(f.dir, "gitconfig"))
	}
	for range 3 {
		report, err := f.provider.Reconcile(t.Context(), func(context.Context, extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
			return completed, nil
		})
		if err == nil || len(report.Attention) != 1 || report.Attention[0].Code != "cleanup_failed" || !exists(r.Dir) {
			t.Fatalf("git that works nowhere: %+v, %v", report, err)
		}
		f.advance(48 * time.Hour)
	}
	write(t, f.dir, "gitconfig", "")
	f.set("x", completed)
	if report := f.reconcile(); report.Removed != 1 || exists(r.Dir) {
		t.Fatalf("once it works: %+v", report)
	}
	f.wantBranches(before, map[string]string{"agent/work-w": own})
}

// A clone whose commits are whole stays however long this git can't read it, and
// they are saved once it can.
func TestIntactCloneStaysWhileGitCannotReadIt(t *testing.T) {
	setting := func(key, value string) func(*testing.T, string) func() {
		return func(t *testing.T, dir string) func() {
			config := filepath.Join(dir, ".git", "config")
			was := read(t, config)
			runGit(t, filepath.Dir(dir), "config", "--file", config, "core.repositoryformatversion", "1")
			runGit(t, filepath.Dir(dir), "config", "--file", config, key, value)
			return func() { write(t, dir, ".git/config", was) }
		}
	}
	locked := func(find func(t *testing.T, dir string) string) func(*testing.T, string) func() {
		return func(t *testing.T, dir string) func() {
			if os.Geteuid() == 0 {
				t.Skip("root opens a locked file")
			}
			path := find(t, dir)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			unlock := func() { _ = os.Chmod(path, info.Mode().Perm()) }
			t.Cleanup(unlock)
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			return unlock
		}
	}
	for name, alter := range map[string]func(t *testing.T, dir string) (putRight func()){
		"an extension it doesn't know": setting("extensions.madeUp", "true"),
		"a later format":               setting("core.repositoryformatversion", "9"),
		"a later pack index": func(t *testing.T, dir string) func() {
			runGit(t, dir, "gc", "-q")
			path := pack(t, dir, "idx")
			was := read(t, path)
			if err := os.WriteFile(path, []byte(was[:7]+"\x09"+was[8:]), 0o600); err != nil {
				t.Fatal(err)
			}
			return func() { _ = os.WriteFile(path, []byte(was), 0o600) }
		},
		"a locked pack": locked(func(t *testing.T, dir string) string {
			runGit(t, dir, "gc", "-q")
			return pack(t, dir, "pack")
		}),
		"a locked commit": locked(func(t *testing.T, dir string) string { return filepath.Join(dir, object(t, dir, "HEAD")) }),
		"a locked branch": locked(func(t *testing.T, dir string) string {
			return filepath.Join(dir, ".git", "refs", "heads", "agent", "work-w")
		}),
		"locked branches": locked(func(t *testing.T, dir string) string { return filepath.Join(dir, ".git", "refs", "heads") }),
		"a locked HEAD":   locked(func(t *testing.T, dir string) string { return filepath.Join(dir, ".git", "HEAD") }),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			r, err := f.acquire(owner("w", "x"), cfg(map[string]any{"mode": "clone", "retain_failed_seconds": 3600}), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			own := commitTo(t, r.Dir, "own")
			before := f.branches()
			putRight := alter(t, r.Dir)
			for range 3 {
				report, err := f.provider.Reconcile(t.Context(), func(context.Context, extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
					return completed, nil
				})
				if err == nil || len(report.Attention) != 1 || report.Attention[0].Code != "cleanup_failed" || !exists(r.Dir) {
					t.Fatalf("a clone git can't read: %+v, %v", report, err)
				}
				f.advance(48 * time.Hour)
			}
			putRight()
			f.set("x", completed)
			if report := f.reconcile(); report.Removed != 1 || exists(r.Dir) {
				t.Fatalf("once it can: %+v", report)
			}
			f.wantBranches(before, map[string]string{"agent/work-w": own})
		})
	}
}

// Commits are past saving only when all that git says is that they are missing
// or damaged.
func TestDamaged(t *testing.T) {
	const locked = "error: unable to open loose object 6ae5d4: Permission denied\n"
	for said, want := range map[string]bool{
		"fatal: bad object refs/heads/gone": true,
		"error: object file .git/objects/97/5f is empty\nfatal: unable to read 975f\nerror: pack-objects died\n": true,
		"":                         false,
		"error: pack-objects died": false,
		"error: git died of signal 9\nerror: pack-objects died":           false,
		locked + "fatal: bad object refs/heads/main":                      false,
		"fatal: bad object refs/heads/main\n" + locked:                    false,
		"fatal: Out of memory, malloc failed (tried to allocate 5 bytes)": false,
		"fatal: not a git repository: '.git'":                             false,
		"fatal: unknown repository extension found:\n\tmadeup":            false,
	} {
		if got := damaged(said); got != want {
			t.Errorf("%q: %v, want %v", said, got, want)
		}
		var e *unsavableError
		if errors.As(unreadable(&gitError{msg: said, said: said, code: -1, cause: context.Canceled}), &e) {
			t.Errorf("%q: git gave no answer, so it says nothing of the clone", said)
		}
	}
}

// The program that gives a clone's commits to the checkout is the provider's
// own git, wherever that is, and never one found by its name on PATH.
func TestCloneIsServedByTheProvidersOwnGit(t *testing.T) {
	f := newFixture(t)
	r, err := f.acquire(owner("w", "x"), cfg(map[string]any{"mode": "clone"}), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	own := commitTo(t, r.Dir, "own")
	before := f.branches()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	// A shell starts it, so its path needs quoting.
	f.provider.o.Git = filepath.Join(f.dir, "it's here", "git")
	writeProgram(t, f.provider.o.Git, "#!/bin/sh\nexec "+git+" \"$@\"\n")
	marker, planted, none := filepath.Join(f.dir, "ran"), filepath.Join(f.dir, "planted"), filepath.Join(f.dir, "none")
	writeProgram(t, filepath.Join(planted, "git-upload-pack"), "#!/bin/sh\ntouch "+marker+"\nexit 1\n")
	if err := os.Mkdir(none, 0o755); err != nil {
		t.Fatal(err)
	}
	// Git looks among its own programs before PATH, so it has none there.
	f.provider.o.Environ = func() []string {
		return append(os.Environ(), "GIT_EXEC_PATH="+none, "PATH="+planted+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	f.set("x", completed)
	report := f.reconcile()
	if exists(marker) {
		t.Fatal("the git-upload-pack on PATH ran")
	}
	if report.Removed != 1 || exists(r.Dir) {
		t.Fatalf("after the Work completed: %+v", report)
	}
	f.wantBranches(before, map[string]string{"agent/work-w": own})
}
