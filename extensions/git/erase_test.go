package git

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// Erasing ended Work removes its workspaces in every mode, though their
// retention hasn't ended, they hold uncommitted files or nothing records them
// any more, and what was set aside of them. Other Work's stay, as does the
// shared checkout, and what was committed is on a branch there.
func TestEraseWork(t *testing.T) {
	f := newFixture(t)
	finished := extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, WorkDone: true}
	acquire := func(mode, work, execution string) string {
		t.Helper()
		r, err := f.acquire(owner(work, execution), cfg(map[string]any{"mode": mode, "retain_failed_seconds": 3600}), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		f.set(execution, finished)
		return r.Dir
	}
	var ours, theirs []string
	for _, mode := range []string{extension.ResourceWork, ModeClone, extension.ResourceFresh} {
		dir := acquire(mode, "w1", "x-"+mode)
		write(t, dir, "a.txt", "committed in "+mode)
		runGit(t, dir, "commit", "-qam", "from "+mode)
		write(t, dir, "note.txt", "zanzibar")
		ours, theirs = append(ours, dir), append(theirs, acquire(mode, "w2", "y-"+mode))
	}
	f.reconcile()
	for _, dir := range ours {
		if !exists(dir) {
			t.Fatalf("%s went before it was erased, so this shows nothing", dir)
		}
	}
	// One set aside, and one whose lease is gone.
	ref := filepath.Base(ours[0])
	aside := filepath.Join(f.provider.asideDir(), ref+"-1")
	write(t, mkdir(t, aside), "note.txt", "zanzibar")
	write(t, f.provider.asideDir(), ref+"-1.json", `{"ref":"`+ref+`","mode":"work"}`)
	other := filepath.Join(f.provider.asideDir(), filepath.Base(theirs[0])+"-1")
	write(t, mkdir(t, other), "note.txt", "theirs")
	if err := f.provider.drop(filepath.Base(ours[2])); err != nil {
		t.Fatal(err)
	}

	erased := extension.WorkErasure{Work: "w1", Scope: "eng", Executions: []domain.ID{"x-work", "x-clone", "x-fresh"}}
	for range 2 {
		if err := f.provider.EraseWork(context.Background(), erased); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range append(ours, aside, aside+".json", f.provider.leasePath(ref), f.provider.leasePath(filepath.Base(ours[1]))) {
		if exists(path) {
			t.Errorf("%s is still there", path)
		}
	}
	for _, path := range append(theirs, other, filepath.Join(f.root, "a.txt")) {
		if !exists(path) {
			t.Errorf("%s went with it", path)
		}
	}
	if log := runGit(t, f.root, "log", "--branches", "--format=%s"); !strings.Contains(log, "from work") || !strings.Contains(log, "from clone") {
		t.Errorf("what was committed isn't in the checkout:\n%s", log)
	}
	if left := runGit(t, f.root, "worktree", "list"); strings.Contains(left, ref) {
		t.Errorf("the checkout still lists the worktree:\n%s", left)
	}
}

func mkdir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}
