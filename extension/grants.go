package extension

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
)

// WriteGrant is one path a sandbox policy lets its runs write, resolved
// (ResolveGrants).
type WriteGrant struct {
	// Path is what the path leads to, every symbolic link followed: what to
	// grant, and the path to name in the policy where Link refuses this one.
	// One that doesn't exist is resolved as far as it does.
	Path string
	// Link is a symbolic link that keeps the path from being the directory the
	// policy names, by the real directory it is in; "" when there is none.
	Link string
	// Err is why the links on the way can't be read, so that Link can't be told.
	Err error
}

// ResolveGrants resolves the paths a policy lets its runs write. They are
// absolute; writes are canonical paths every launch may write besides, such as
// its run directory.
//
// A grant is to be the directory the policy names, for every launch. So a path
// has a Link when it is a symbolic link itself, or when it is reached through
// one a run under this policy could replace, because the link is inside
// another of the paths or of writes. Followed, either would grant the next
// launch whatever the link names by then. A provider refuses it, as
// ErrSandboxUnavailable. A link above them all, as macOS's /tmp and /var are,
// is not the run's to replace, and is followed.
func ResolveGrants(paths []string, writes ...string) []WriteGrant {
	out, passed := make([]WriteGrant, len(paths)), make([][]string, len(paths))
	roots := slices.Clone(writes)
	for i, p := range paths {
		dir, above, err := followLinks(filepath.Dir(filepath.Clean(p)))
		var own []string
		if err == nil || beyond(err) {
			out[i].Path, own, err = followLinks(filepath.Join(dir, filepath.Base(p)))
		}
		if err != nil && !beyond(err) {
			out[i] = WriteGrant{Err: err}
			continue
		}
		if len(own) > 0 {
			out[i].Link = own[0]
		}
		passed[i] = append(above, own...)
		roots = append(roots, out[i].Path)
	}
	for i := range out {
		if out[i].Link != "" {
			continue
		}
		if n := slices.IndexFunc(passed[i], func(l string) bool { return heldBy(l, roots) }); n >= 0 {
			out[i].Link = passed[i][n]
		}
	}
	return out
}

// beyond reports whether err says a path goes on where nothing is: every
// link on the way to there has been read.
func beyond(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// heldBy reports whether path is in one of dirs. Names alone don't settle it:
// a disk may ignore letter case, and a directory may be mounted twice.
func heldBy(path string, dirs []string) bool {
	if Within(path, dirs) {
		return true
	}
	var held []os.FileInfo
	for _, d := range dirs {
		if fi, err := os.Stat(d); err == nil {
			held = append(held, fi)
		}
	}
	for {
		dir := filepath.Dir(path)
		if dir == path {
			return false
		}
		if fi, err := os.Stat(dir); err == nil && slices.ContainsFunc(held, func(h os.FileInfo) bool { return os.SameFile(h, fi) }) {
			return true
		}
		path = dir
	}
}
