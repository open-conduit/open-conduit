package extension

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// HeldPath is a path the host holds read-only for every confined launch: a
// part of the operator's configuration that sits in a folder a run may be
// granted (an included folder's config, the playbooks its bindings name).
// Unlike the protected set it is held rather than refused, so a run may work
// in the folder around it, and it says nothing about reading.
type HeldPath struct {
	// Path is absolute, as the configuration names it.
	Path string
	// Folder is the included folder whose configuration names it, for the
	// words of a refusal.
	Folder string
	// Liftable marks a path the operator's policy may make writable, by a
	// write grant that names it exactly: a broader grant never does, since
	// it doesn't show the operator meant it.
	Liftable bool
	// Unread is why the configuration in Folder can't be read, so what to
	// hold in it can't be told: Path is the whole folder, and a launch that
	// may write anywhere in it is refused.
	Unread string
}

// heldNow asks the host what it holds for a launch about to be made. One it
// can't tell for is refused.
func heldNow(held func() ([]HeldPath, error)) ([]HeldPath, error) {
	if held == nil {
		return nil, nil
	}
	out, err := held()
	if err != nil {
		return nil, fmt.Errorf("%w: what this run must not change can't be worked out: %v", ErrSandboxUnavailable, err)
	}
	return out, nil
}

// HoldPaths is what a launch granted write access to grants must keep
// read-only of held: canonical paths, leaving out those no grant reaches and
// those a grant lifts. A grant beneath a held path is held with it. writes
// are what the launch itself must write (its workspace, its run directory).
//
// It fails closed, with an error that names the folder and what to do, where
// no read-only path would hold: one that doesn't exist (a run could make
// it), one reached through a symbolic link in a grant (a run could replace
// the link), one holding a hard link to a file outside it (another name for
// what is held), one the launch's own directories are inside, and a folder
// whose configuration can't be read (HeldPath.Unread). The
// container broker calls it, and so does a sandbox provider, which alone can
// read its own policy (SandboxPolicy.Held).
func HoldPaths(held []HeldPath, grants, writes []string) ([]string, error) {
	var out []string
	for _, h := range held {
		path, links, err := followLinks(h.Path)
		if h.Liftable && slices.Contains(grants, path) {
			continue
		}
		for _, l := range links {
			if Within(l, grants) {
				return nil, fmt.Errorf("%w: %s is reached through the symbolic link %s, which this run could replace; name the folder by its real path in the include, or narrow the write grant", ErrSandboxUnavailable, h, l)
			}
		}
		var reached []string
		for _, p := range sandboxAliases([]string{path}) {
			if Within(p, grants) {
				reached = append(reached, p)
			}
			for _, g := range grants {
				if g != p && Within(g, []string{p}) {
					reached = append(reached, g)
				}
			}
		}
		if len(reached) == 0 {
			continue
		}
		if h.Unread != "" {
			return nil, fmt.Errorf("%w: this run could write to the included folder %s, whose configuration can't be read (%s), so what to hold read-only there can't be told; fix it (open-conduit config check says what is wrong), take the folder out (open-conduit config include remove), or narrow the write grant", ErrSandboxUnavailable, h.Folder, h.Unread)
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s doesn't exist, so it can't be held read-only; put it back, take it out of the configuration (open-conduit config include remove drops a whole folder), or narrow the write grant", ErrSandboxUnavailable, h)
		} else if err != nil {
			return nil, fmt.Errorf("%w: %s can't be held read-only: %v", ErrSandboxUnavailable, h, err)
		}
		for _, w := range writes {
			if Within(w, reached) {
				return nil, fmt.Errorf("%w: %s is read-only, but this run works in %s, inside it; %s", ErrSandboxDenied, h, w, h.remedy())
			}
		}
		linked, err := outsideLink(path, defaultMaxScan)
		if err != nil {
			return nil, fmt.Errorf("%w: could not check %s for hard links: %v", ErrSandboxUnavailable, h, err)
		}
		if linked != "" {
			return nil, fmt.Errorf("%w: %s can't be held read-only, since %s has another name outside it (a hard link); replace it with a copy", ErrSandboxUnavailable, h, linked)
		}
		out = append(out, reached...)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func (h HeldPath) String() string {
	return fmt.Sprintf("%s, part of the included folder %s's configuration,", h.Path, h.Folder)
}

func (h HeldPath) remedy() string {
	if h.Liftable {
		return "name " + h.Path + " in the policy's write to let it change what is there"
	}
	return "run it somewhere else"
}

// heldPaths are the canonical paths of held.
func heldPaths(held []HeldPath) []string {
	var out []string
	for _, h := range held {
		out = append(out, CanonicalPath(h.Path))
	}
	return out
}

// followLinks resolves path as the kernel does, one component at a time, and
// returns every symbolic link on the way, each named by the real directory
// that holds it. A path that doesn't exist resolves as CanonicalPath has it,
// with fs.ErrNotExist.
func followLinks(path string) (real string, links []string, err error) {
	const sep = string(filepath.Separator)
	rest := strings.Split(filepath.Clean(path), sep)
	real = sep
	for len(rest) > 0 {
		name := rest[0]
		rest = rest[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			real = filepath.Dir(real)
			continue
		}
		next := filepath.Join(real, name)
		fi, err := os.Lstat(next)
		if err != nil {
			return filepath.Join(append([]string{next}, rest...)...), links, err
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			real = next
			continue
		}
		if links = append(links, next); len(links) > 40 {
			return next, links, fmt.Errorf("%s has too many symbolic links", path)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return next, links, err
		}
		if filepath.IsAbs(target) {
			real = sep
		}
		rest = append(strings.Split(target, sep), rest...)
	}
	return real, links, nil
}
