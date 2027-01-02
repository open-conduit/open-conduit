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

// names lists what is in dir.
func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// replacements put something else at path, where a scratch directory was.
// victim is a directory with a file in it that has to survive.
var replacements = map[string]func(path, victim string) error{
	"a directory":       func(path, victim string) error { return os.Rename(victim, path) },
	"an empty one":      func(path, _ string) error { return os.Mkdir(path, 0o700) },
	"a link":            func(path, victim string) error { return os.Symlink(victim, path) },
	"a link beside it":  func(path, victim string) error { return os.Symlink(filepath.Base(victim), path) },
	"a file":            func(path, _ string) error { return os.WriteFile(path, []byte("x"), 0o600) },
	"a link to nothing": func(path, _ string) error { return os.Symlink("absent", path) },
}

// Whatever takes a leftover's name once it has been checked, only what is in
// the directory that was checked is removed.
func TestAClearRemovesOnlyFromTheDirectoryItChecked(t *testing.T) {
	for name, replace := range replacements {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s := scratch(t, dir, VerifyScratch, 10)
			s.die()
			victim, moved := filepath.Join(dir, "victim"), filepath.Join(dir, "moved")
			fill(t, victim, 10)
			var there os.FileInfo
			calls := 0
			err := eachLeftover(dir, func(_ Leftover, d *scratchDir) error {
				calls++
				if err := os.Rename(s.Path, moved); err != nil {
					t.Fatal(err)
				}
				if err := replace(s.Path, victim); err != nil {
					t.Fatal(err)
				}
				there, _ = os.Lstat(s.Path)
				return d.remove()
			})
			if err == nil || calls != 1 {
				t.Errorf("%d leftovers, error %v; want the replacement reported", calls, err)
			}
			if now, err := os.Lstat(s.Path); err != nil || !os.SameFile(there, now) {
				t.Errorf("the replacement was removed: %v", err)
			}
			if !exists(filepath.Join(victim, "conduit.db")) && !exists(filepath.Join(s.Path, "conduit.db")) {
				t.Error("removed a file from a directory nobody checked")
			}
			if left := names(t, moved); len(left) != 0 {
				t.Errorf("the directory that was checked still holds %v", left)
			}
		})
	}
}

// The call that removes the name takes an empty directory and nothing else,
// even if the name changes hands after the last check.
func TestRemovingANameOnlyRemovesADirectory(t *testing.T) {
	dir := t.TempDir()
	parent, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	empty := filepath.Join(dir, "empty")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	link, file, full := filepath.Join(dir, "link"), filepath.Join(dir, "file"), filepath.Join(dir, "full")
	if err := os.Symlink(empty, link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fill(t, full, 10)
	for _, path := range []string{link, file, full} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		d := &scratchDir{parent: parent, name: filepath.Base(path), info: info}
		if err := d.removeName(); err == nil || !exists(path) || !exists(empty) {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// A name that links to a scratch directory is not one, even where the link
// stays inside the directory being cleared.
func TestALinkIsNeverOpenedAsALeftover(t *testing.T) {
	dir := t.TempDir()
	s := scratch(t, dir, VerifyScratch, 10)
	s.die()
	if err := os.Symlink(filepath.Base(s.Path), filepath.Join(dir, "oc-verify-3")); err != nil {
		t.Fatal(err)
	}
	parent, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	if d, err := openScratch(parent, "oc-verify-3"); err == nil {
		d.root.Close()
		t.Fatal("opened a link")
	}
}

// Links in a leftover go as links: what they point to stays, and isn't
// counted.
func TestLinksInALeftoverAreRemovedAsLinks(t *testing.T) {
	for name, remove := range map[string]func(*testing.T, string, *Scratch){
		"ClearLeftovers": func(t *testing.T, dir string, s *Scratch) {
			s.die()
			cleared, err := ClearLeftovers(dir)
			if err != nil || len(cleared) != 1 || cleared[0].Bytes != 10 {
				t.Fatalf("clear = %v, %v", cleared, err)
			}
		},
		"Remove": func(t *testing.T, _ string, s *Scratch) {
			if err := s.Remove(); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			outside, beside := t.TempDir(), filepath.Join(dir, "beside")
			fill(t, outside, 1000)
			fill(t, beside, 1000)
			s := scratch(t, dir, VerifyScratch, 10)
			for link, target := range map[string]string{
				"dir":        outside,
				"file":       filepath.Join(outside, "conduit.db"),
				"up":         "../beside",
				"state/deep": outside,
				"dangling":   "absent",
			} {
				if err := os.Symlink(target, filepath.Join(s.Path, link)); err != nil {
					t.Fatal(err)
				}
			}
			remove(t, dir, s)
			if exists(s.Path) {
				t.Error("the scratch directory is still there")
			}
			for _, d := range []string{outside, beside} {
				if got := names(t, d); !slices.Equal(got, []string{"conduit.db"}) {
					t.Errorf("%s holds %v", d, got)
				}
			}
		})
	}
}

// Remove leaves whatever has taken the name of the directory it made.
func TestRemoveLeavesAnotherDirectoryAtItsPath(t *testing.T) {
	for name, replace := range replacements {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s := scratch(t, dir, StageScratch, 10)
			victim, moved := filepath.Join(dir, "victim"), filepath.Join(dir, "moved")
			fill(t, victim, 10)
			if err := os.Rename(s.Path, moved); err != nil {
				t.Fatal(err)
			}
			if err := s.Remove(); err != nil {
				t.Fatalf("Remove once renamed into place: %v", err)
			}
			if err := replace(s.Path, victim); err != nil {
				t.Fatal(err)
			}
			_ = s.Remove()
			if !exists(s.Path) || !exists(filepath.Join(moved, "state", "conduit.db")) {
				t.Error("removed what it didn't make, or what was renamed into place")
			}
			if !exists(filepath.Join(victim, "conduit.db")) && !exists(filepath.Join(s.Path, "conduit.db")) {
				t.Error("removed a file from another directory")
			}
		})
	}
}
