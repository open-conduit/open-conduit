package localfs

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// scratch makes a scratch directory in dir holding a copy of n bytes.
func scratch(t *testing.T, dir, prefix string, n int) *Scratch {
	t.Helper()
	s, err := NewScratch(dir, prefix)
	if err != nil {
		t.Fatal(err)
	}
	fill(t, filepath.Join(s.Path, "state"), n)
	return s
}

func fill(t *testing.T, dir string, n int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "conduit.db"), make([]byte, n), 0o600); err != nil {
		t.Fatal(err)
	}
}

// die ends the hold on s as the kernel does when its process exits.
func (s *Scratch) die() { s.lock.Close() }

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func paths(ls []Leftover) []string {
	var out []string
	for _, l := range ls {
		out = append(out, l.Path)
	}
	slices.Sort(out)
	return out
}

func TestClearLeftoversOnlyRemovesTheDead(t *testing.T) {
	dir := t.TempDir()
	var dead []string
	for _, prefix := range scratchPrefixes {
		s := scratch(t, dir, prefix, 1000)
		s.die()
		dead = append(dead, s.Path)
	}
	slices.Sort(dead)

	live := scratch(t, dir, VerifyScratch, 10)
	defer live.Remove()
	// Published under a name of ours: no longer scratch.
	published := scratch(t, dir, StageScratch, 10)
	if err := published.Unmark(); err != nil {
		t.Fatal(err)
	}
	published.die()
	kept := []string{live.Path, published.Path}
	// Not ours, however like ours the name is.
	for _, name := range []string{"oc-verify-580036093", "oc-verify-mine", "oc-verify", "my-oc-verify-1"} {
		fill(t, filepath.Join(dir, name), 10)
		kept = append(kept, filepath.Join(dir, name))
	}
	file := filepath.Join(dir, "oc-verify-2")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	elsewhere := scratch(t, t.TempDir(), VerifyScratch, 10)
	elsewhere.die()
	link := filepath.Join(dir, "oc-verify-3")
	if err := os.Symlink(elsewhere.Path, link); err != nil {
		t.Fatal(err)
	}
	kept = append(kept, file, link, elsewhere.Path)

	found, err := Leftovers(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Reported and never removed: the names an older version's had.
	unmarked := []string{filepath.Join(dir, "oc-verify-580036093"), published.Path}
	want := slices.Concat(dead, unmarked)
	slices.Sort(want)
	if got := paths(found); !slices.Equal(got, want) {
		t.Fatalf("Leftovers = %v, want %v", got, want)
	}
	for _, l := range found {
		if l.Unmarked != slices.Contains(unmarked, l.Path) {
			t.Errorf("%s: unmarked = %v", l.Path, l.Unmarked)
		}
	}

	cleared, err := ClearLeftovers(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(cleared); !slices.Equal(got, dead) {
		t.Fatalf("cleared %v, want %v", got, dead)
	}
	for _, l := range cleared {
		if exists(l.Path) || l.Bytes != 1000 {
			t.Errorf("%s: still there %v, %d bytes", l.Path, exists(l.Path), l.Bytes)
		}
	}
	for _, p := range kept {
		if !exists(p) {
			t.Errorf("removed %s", p)
		}
	}
	if !InUse(live.Path) || InUse(published.Path) || InUse(elsewhere.Path) {
		t.Error("InUse is true of a live directory alone")
	}
	if again, err := ClearLeftovers(dir); err != nil || len(again) != 0 {
		t.Fatalf("a second clear = %v, %v", again, err)
	}
}

// A removal that was itself stopped leaves the mark, so the next finishes it.
func TestAStoppedRemovalStaysALeftover(t *testing.T) {
	dir := t.TempDir()
	s := scratch(t, dir, VerifyScratch, 10)
	stuck := filepath.Join(s.Path, "state")
	if err := os.Chmod(stuck, 0o500); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() == 0 {
		t.Skip("root removes anything")
	}
	if err := s.Remove(); err == nil {
		t.Fatal("removed a file from a read-only directory")
	}
	if cleared, err := ClearLeftovers(dir); err == nil || len(cleared) != 0 {
		t.Fatalf("clear = %v, %v", cleared, err)
	}
	if err := os.Chmod(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	if cleared, err := ClearLeftovers(dir); err != nil || len(cleared) != 1 || exists(s.Path) {
		t.Fatalf("clear = %v, %v", cleared, err)
	}
}

// Locks on a network filesystem prove nothing, so nothing there is marked or
// taken for a leftover, and the directory works the same.
func TestScratchOnANetworkFilesystem(t *testing.T) {
	dir := t.TempDir()
	dead := scratch(t, dir, StageScratch, 10)
	dead.die()
	defer SwapProbe(func(string) (Info, error) { return Info{Name: "nfs", Network: true}, nil })()
	s := scratch(t, dir, StageScratch, 10)
	if exists(filepath.Join(s.Path, scratchMark)) {
		t.Error("marked on a network filesystem")
	}
	if found, err := ClearLeftovers(dir); err != nil || len(found) != 0 {
		t.Fatalf("clear = %v, %v", found, err)
	}
	if err := s.Unmark(); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(); err != nil || exists(s.Path) || !exists(dead.Path) {
		t.Fatalf("Remove: %v", err)
	}
}

func TestLeftoversOfAnAbsentDirectory(t *testing.T) {
	if found, err := ClearLeftovers(filepath.Join(t.TempDir(), "absent")); err != nil || len(found) != 0 {
		t.Fatalf("clear = %v, %v", found, err)
	}
}
