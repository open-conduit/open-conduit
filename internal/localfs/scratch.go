package localfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// The scratch directories copies of the state are made in, by the start of
// their names. MkdirTemp adds a number.
const (
	// VerifyScratch holds the state a bundle's check restores.
	VerifyScratch = "oc-verify-"
	// InspectScratch holds the copy of a database an inspection reads.
	InspectScratch = "oc-sqlite-inspect-"
	// StageScratch holds a bundle or state directory until it is published
	// beside it, and the private copies a restore reads.
	StageScratch = ".conduit-snapshot-"
)

var scratchPrefixes = []string{VerifyScratch, InspectScratch, StageScratch}

// scratchMark is the file that makes a scratch directory one of ours. The
// process that made the directory holds its lock until it exits, however it
// exits, so a mark nobody has locked is on a directory nobody is using. A
// recorded process ID couldn't say that: the ID is soon another process's.
const scratchMark = ".open-conduit-scratch"

// Scratch is a private directory one process makes, uses and removes. One it
// had no chance to remove is a leftover, which ClearLeftovers finds.
type Scratch struct {
	Path string
	made fs.FileInfo
	lock *os.File
}

// NewScratch makes a scratch directory in parent (the temporary directory
// when empty), its name starting with prefix. One that can't be marked,
// because a network filesystem's locks prove nothing, works the same but is
// never taken for a leftover.
func NewScratch(parent, prefix string) (*Scratch, error) {
	dir, err := os.MkdirTemp(parent, prefix)
	if err != nil {
		return nil, err
	}
	made, err := os.Lstat(dir)
	if err != nil {
		return nil, errors.Join(err, os.Remove(dir))
	}
	return &Scratch{Path: dir, made: made, lock: markScratch(dir)}, nil
}

// markScratch marks dir and returns the lock that says it is in use, nil when
// it can't. The mark takes its name only once it is locked, so nobody sees it
// without its lock.
func markScratch(dir string) *os.File {
	if info, err := Detect(dir); err != nil || info.Network {
		return nil
	}
	mark := filepath.Join(dir, scratchMark)
	f, err := os.OpenFile(mark+".new", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		err = os.Rename(mark+".new", mark)
	}
	if err != nil {
		f.Close()
		_ = os.Remove(mark + ".new")
		return nil
	}
	return f
}

// Unmark takes the mark out of a directory about to be renamed into place, so
// it isn't published with it. The directory is never a leftover from then on.
func (s *Scratch) Unmark() error {
	if err := os.Remove(filepath.Join(s.Path, scratchMark)); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Remove removes the directory, unless it has been renamed into place.
func (s *Scratch) Remove() error {
	err := s.remove()
	if s.lock != nil {
		s.lock.Close()
	}
	return err
}

func (s *Scratch) remove() error {
	parent, err := os.OpenRoot(filepath.Dir(s.Path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parent.Close()
	d, err := openScratch(parent, filepath.Base(s.Path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer d.root.Close()
	if !os.SameFile(s.made, d.info) {
		return replaced(s.Path)
	}
	return d.remove()
}

// scratchDir is a scratch directory held open. What is checked and what is
// removed are both reached through root, so they are the same directory
// whatever its name comes to mean in between.
type scratchDir struct {
	parent *os.Root
	name   string
	root   *os.Root
	info   fs.FileInfo
}

// openScratch opens the directory called name in parent, never one that name
// only links to.
func openScratch(parent *os.Root, name string) (*scratchDir, error) {
	// The "/." makes opening anything but a directory fail, where a named
	// pipe would otherwise wait for a writer.
	root, err := parent.OpenRoot(name + "/.")
	if err != nil {
		return nil, err
	}
	d := &scratchDir{parent: parent, name: name, root: root}
	if d.info, err = root.Stat("."); err == nil {
		// OpenRoot follows a link that stays inside parent.
		err = d.named()
	}
	if err != nil {
		root.Close()
		return nil, err
	}
	return d, nil
}

// named is nil while the directory still has its name.
func (d *scratchDir) named() error {
	now, err := d.parent.Lstat(d.name)
	if err == nil && !os.SameFile(d.info, now) {
		err = replaced(filepath.Join(d.parent.Name(), d.name))
	}
	return err
}

func replaced(path string) error {
	return fmt.Errorf("%s is no longer the directory it was, so what is there now was left alone", path)
}

// remove empties the directory and then removes its name. The mark goes last,
// so a removal that is itself stopped leaves a leftover the next one still
// knows.
func (d *scratchDir) remove() error {
	dir, err := d.root.Open(".")
	if err != nil {
		return err
	}
	names, err := dir.Readdirnames(-1)
	dir.Close()
	if err != nil {
		return err
	}
	for _, name := range names {
		if name != scratchMark {
			err = errors.Join(err, d.root.RemoveAll(name))
		}
	}
	if err != nil {
		return err
	}
	if err := d.root.Remove(scratchMark); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := d.removeName(); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// removeName removes the emptied directory's name. Something else could still
// take the name after the check, so the call is one that removes an empty
// directory and nothing more; Root.Remove would remove a file or a link too.
func (d *scratchDir) removeName() error {
	if err := d.named(); err != nil {
		return err
	}
	parent, err := d.parent.Open(".")
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := unix.Unlinkat(int(parent.Fd()), d.name, unix.AT_REMOVEDIR); err != nil {
		return &fs.PathError{Op: "rmdir", Path: filepath.Join(d.parent.Name(), d.name), Err: err}
	}
	return nil
}

// takeScratch locks the mark of the directory open as root, which it can only
// do once the process that made it has gone. marked is whether it has a mark.
func takeScratch(root *os.Root) (lock *os.File, marked bool) {
	f, err := root.OpenFile(scratchMark, os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, !errors.Is(err, os.ErrNotExist)
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		// Its maker may have unmarked it, or another command cleared it,
		// since it was opened. A mark that is a link is nobody's.
		held, err := f.Stat()
		now, nowErr := root.Lstat(scratchMark)
		if err == nil && nowErr == nil && held.Mode().IsRegular() && os.SameFile(held, now) {
			return f, true
		}
	}
	f.Close()
	return nil, true
}

// InUse reports whether a running process holds the scratch directory at
// path. It is false for a directory with no mark, which doesn't say.
func InUse(path string) bool {
	root, err := os.OpenRoot(path + "/.")
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	defer root.Close()
	lock, marked := takeScratch(root)
	if lock != nil {
		lock.Close()
	}
	return marked && lock == nil
}

// Leftover is a scratch directory whose process ended without removing it.
type Leftover struct {
	Path  string
	Bytes int64
	// Unmarked is one with the name of a scratch directory and no mark, as
	// versions before marks made them. Nothing shows whether it is in use, or
	// even ours, so it is only ever reported.
	Unmarked bool
}

// Leftovers finds the leftovers directly in dir.
func Leftovers(dir string) ([]Leftover, error) {
	var out []Leftover
	err := eachLeftover(dir, func(l Leftover, _ *scratchDir) error {
		out = append(out, l)
		return nil
	})
	return out, err
}

// ClearLeftovers removes the marked leftovers directly in dir and returns
// them. One it can't remove is in the error, and doesn't stop the rest.
func ClearLeftovers(dir string) ([]Leftover, error) {
	var out []Leftover
	err := eachLeftover(dir, func(l Leftover, d *scratchDir) error {
		if l.Unmarked {
			return nil
		}
		if err := d.remove(); err != nil {
			return err
		}
		out = append(out, l)
		return nil
	})
	return out, err
}

// eachLeftover calls fn for each leftover in dir, holding it open, and the
// lock of a marked one so nothing else clears it meanwhile.
func eachLeftover(dir string, fn func(Leftover, *scratchDir) error) error {
	if info, err := Detect(dir); err != nil || info.Network {
		return err
	}
	parent, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parent.Close()
	entries, err := fs.ReadDir(parent.FS(), ".")
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if number, ok := scratchNumber(e.Name()); ok && e.IsDir() {
			errs = append(errs, withLeftover(parent, e.Name(), number, fn))
		}
	}
	return errors.Join(errs...)
}

// withLeftover calls fn if the directory called name in parent is a leftover.
// number is whether its name is one MkdirTemp gives.
func withLeftover(parent *os.Root, name string, number bool, fn func(Leftover, *scratchDir) error) error {
	d, err := openScratch(parent, name)
	if err != nil {
		return nil
	}
	defer d.root.Close()
	// The temporary directory may be everyone's.
	if st, ok := d.info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		return nil
	}
	lock, marked := takeScratch(d.root)
	if lock != nil {
		defer lock.Close()
	}
	if marked && lock == nil || !marked && !number {
		return nil
	}
	l := Leftover{Path: filepath.Join(parent.Name(), name), Unmarked: !marked}
	_ = fs.WalkDir(d.root.FS(), ".", addSize(&l.Bytes))
	// An empty unmarked one costs nothing, and may be about to be marked.
	if !marked && l.Bytes == 0 {
		return nil
	}
	return fn(l, d)
}

// scratchNumber reports whether name starts as a scratch directory's does, and
// whether the rest is the number MkdirTemp adds.
func scratchNumber(name string) (number, ok bool) {
	for _, p := range scratchPrefixes {
		if rest, found := strings.CutPrefix(name, p); found {
			return rest != "" && strings.Trim(rest, "0123456789") == "", true
		}
	}
	return false, false
}

// TreeSize is the total size of the regular files under root, as far as they
// can be read.
func TreeSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, addSize(&total))
	return total
}

// addSize adds the size of each regular file a walk meets to total.
func addSize(total *int64) fs.WalkDirFunc {
	return func(_ string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if info, err := e.Info(); err == nil {
				*total += info.Size()
			}
		}
		return nil
	}
}
