package localfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
	return &Scratch{Path: dir, lock: markScratch(dir)}, nil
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
	err := removeScratch(s.Path)
	if s.lock != nil {
		s.lock.Close()
	}
	return err
}

// removeScratch removes the mark last, so a removal that is itself stopped
// leaves a leftover the next one still knows.
func removeScratch(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() != scratchMark {
			err = errors.Join(err, os.RemoveAll(filepath.Join(dir, e.Name())))
		}
	}
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

// takeScratch locks the mark of the directory at path, which it can only do
// once the process that made it has gone. marked is whether it has a mark.
func takeScratch(path string) (lock *os.File, marked bool) {
	mark := filepath.Join(path, scratchMark)
	f, err := os.OpenFile(mark, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, !errors.Is(err, os.ErrNotExist)
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		// Its maker may have unmarked it, or another command cleared it,
		// since it was opened.
		held, err := f.Stat()
		now, nowErr := os.Lstat(mark)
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
	lock, marked := takeScratch(path)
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
	err := eachLeftover(dir, func(l Leftover) error {
		out = append(out, l)
		return nil
	})
	return out, err
}

// ClearLeftovers removes the marked leftovers directly in dir and returns
// them. One it can't remove is in the error, and doesn't stop the rest.
func ClearLeftovers(dir string) ([]Leftover, error) {
	var out []Leftover
	err := eachLeftover(dir, func(l Leftover) error {
		if l.Unmarked {
			return nil
		}
		if err := removeScratch(l.Path); err != nil {
			return err
		}
		out = append(out, l)
		return nil
	})
	return out, err
}

// eachLeftover calls fn for each leftover in dir, holding the lock of a marked
// one so nothing else clears it meanwhile.
func eachLeftover(dir string, fn func(Leftover) error) error {
	if info, err := Detect(dir); err != nil || info.Network {
		return err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		number, ok := scratchNumber(e.Name())
		if !ok || !e.IsDir() {
			continue
		}
		// The temporary directory may be everyone's.
		info, err := e.Info()
		if err != nil {
			continue
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		lock, marked := takeScratch(path)
		if marked && lock == nil || !marked && !number {
			continue
		}
		l := Leftover{Path: path, Bytes: TreeSize(path), Unmarked: !marked}
		// An empty unmarked one costs nothing, and may be about to be marked.
		if marked || l.Bytes > 0 {
			errs = append(errs, fn(l))
		}
		if lock != nil {
			lock.Close()
		}
	}
	return errors.Join(errs...)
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
	_ = filepath.WalkDir(root, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if info, err := e.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}
