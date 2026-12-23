package ssh

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/open-conduit/open-conduit/extension"
)

// Entry is a path as the host copied it to the remote: its type, size,
// modification time (to the second, as tar keeps it), permissions and, for
// a regular file, the SHA-256 of its content ("" in a run's record from
// before it was kept).
type Entry struct {
	Type  byte   `json:"type"`
	Size  int64  `json:"size,omitempty"`
	Mtime int64  `json:"mtime"`
	Mode  int64  `json:"mode"`
	Sum   string `json:"sum,omitempty"`
}

// tarFile is one file of a small archive.
type tarFile struct {
	name string
	data []byte
	mode int64
}

// tarFiles is an archive of small files.
func tarFiles(files []tarFile) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range files {
		_ = tw.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data)), ModTime: time.Now().Truncate(time.Second), Typeflag: tar.TypeReg})
		_, _ = tw.Write(f.data)
	}
	_ = tw.Close()
	return buf.Bytes()
}

// writeTree writes the roots to w as a tar of paths relative to /, and
// returns the manifest of what it wrote beneath the write roots. It never
// follows a symbolic link, leaves out what skip names and anything but
// directories, regular files and links (a socket, the toolbelt's), and
// never writes the toolbelt socket's path.
func writeTree(w io.Writer, roots, skip, write []string, toolbelt string) (map[string]Entry, error) {
	tw := tar.NewWriter(w)
	manifest := map[string]Entry{}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if extension.Within(path, skip) || toolbelt != "" && path == toolbelt {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			h := &tar.Header{Name: strings.TrimPrefix(path, "/"), Mode: int64(fi.Mode().Perm()), ModTime: fi.ModTime().Truncate(time.Second)}
			switch {
			case fi.IsDir():
				h.Typeflag, h.Name = tar.TypeDir, h.Name+"/"
			case fi.Mode().IsRegular():
				h.Typeflag, h.Size = tar.TypeReg, fi.Size()
			case fi.Mode()&fs.ModeSymlink != 0:
				link, err := os.Readlink(path)
				if err != nil {
					return err
				}
				h.Typeflag, h.Linkname = tar.TypeSymlink, link
			default:
				return nil
			}
			if err := tw.WriteHeader(h); err != nil {
				return err
			}
			sum := ""
			if h.Typeflag == tar.TypeReg {
				f, err := os.Open(path)
				if err != nil {
					return err
				}
				content := sha256.New()
				_, err = io.CopyN(io.MultiWriter(tw, content), f, h.Size)
				f.Close()
				if err != nil {
					return fmt.Errorf("%s changed while it was copied: %v", path, err)
				}
				sum = hex.EncodeToString(content.Sum(nil))
			}
			if extension.Within(path, write) {
				manifest[path] = Entry{Type: h.Typeflag, Size: h.Size, Mtime: h.ModTime.Unix(), Mode: h.Mode, Sum: sum}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return manifest, tw.Close()
}

// Apply brings back what a run changed beneath the write roots: listed is
// every path beneath them on the remote, and archive holds every
// directory there and every other path the run wrote. A path is written
// only beneath a write root, never through a symbolic link and never in
// keep; a file the archive holds unchanged from the manifest is left
// alone. A path the host copied and the remote no longer has is removed,
// unless it changed on the host since. Nothing but directories, regular
// files and links is written, and no set-ID bit. A second name for a file
// (a hard link) is one here too, or a copy where it can't be; one whose
// content can't be had is in the error, once everything else is back.
func Apply(archive io.Reader, listed map[string]bool, manifest map[string]Entry, write, keep []string) error {
	allowed := func(path string) bool {
		return filepath.IsAbs(path) && filepath.Clean(path) == path && extension.Within(path, write) && !extension.Within(path, keep)
	}
	// Every directory holding a kept path is pinned: it may only stay a
	// directory, so a run can't replace .git to get round .git/config.
	pinned := pinnedDirs(keep)
	links := linker{write: write, pinned: pinned, placed: map[string]bool{}, kept: map[string]string{}, symlinks: map[string]string{}}
	var missing []error
	tr := tar.NewReader(archive)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := archived(h.Name)
		mode := fs.FileMode(h.Mode).Perm()
		if h.Typeflag == tar.TypeSymlink {
			links.symlinks[name] = h.Linkname
		}
		if !allowed(name) || respells(name, keep, pinned) || pinned[name] && h.Typeflag != tar.TypeDir {
			if h.Typeflag == tar.TypeReg {
				// A later entry may be another name for it.
				content := sha256.New()
				if _, err := io.Copy(content, tr); err != nil {
					return err
				}
				links.kept[name] = hex.EncodeToString(content.Sum(nil))
			}
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := ensureDir(name, write, mode|0o700, pinned); err != nil {
				return err
			}
		case tar.TypeReg:
			links.placed[name] = true
			// The same size, time and mode don't prove a file unchanged: the
			// time is to the second, and a run can set it. Its content does.
			unchanged := ""
			if m, ok := manifest[name]; ok && m.Type == tar.TypeReg && m.Size == h.Size && m.Mtime == h.ModTime.Unix() && m.Mode == int64(mode) {
				if m.Sum == "" {
					continue
				}
				unchanged = m.Sum
			}
			if err := safeParent(name, write, pinned); err != nil {
				return err
			}
			if err := writeFile(name, tr, mode, h.ModTime, unchanged); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if m, ok := manifest[name]; ok && m.Type == tar.TypeSymlink {
				if link, err := os.Readlink(name); err == nil && link == h.Linkname {
					continue
				}
			}
			if err := links.symlink(name, h.Linkname); err != nil {
				return err
			}
		case tar.TypeLink:
			lost, err := links.link(name, archived(h.Linkname), mode, h.ModTime)
			if err != nil {
				return err
			}
			if lost != nil {
				missing = append(missing, lost)
			}
		case tar.TypeFifo, tar.TypeChar, tar.TypeBlock:
			// Not content: these stay with the run.
		default:
			missing = append(missing, fmt.Errorf("%s was not brought back: the archive has it as an entry of type %q", name, h.Typeflag))
		}
	}
	// What the remote no longer has goes, deepest first, unless the host
	// changed it since.
	var gone []string
	for path := range manifest {
		if !listed[path] && allowed(path) && !pinned[path] {
			gone = append(gone, path)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(gone)))
	for _, path := range gone {
		m := manifest[path]
		fi, err := os.Lstat(path)
		if err != nil {
			continue
		}
		if err := safeParent(path, write, pinned); err != nil {
			return err
		}
		switch {
		case m.Type == tar.TypeDir && fi.IsDir():
			_ = os.Remove(path)
		case m.Type == tar.TypeReg && fi.Mode().IsRegular() && fi.Size() == m.Size && fi.ModTime().Unix() == m.Mtime:
			if err := os.Remove(path); err != nil {
				return err
			}
		case m.Type == tar.TypeSymlink && fi.Mode()&fs.ModeSymlink != 0:
			if err := os.Remove(path); err != nil {
				return err
			}
		}
	}
	return errors.Join(missing...)
}

// archived is the host path an archive's entry or hard link names.
func archived(entry string) string {
	name := strings.TrimSuffix(strings.TrimPrefix(entry, "."), "/")
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	return name
}

// linker makes the second names tar sends as hard links: the content is in
// the archive once, under the name that comes first.
type linker struct {
	write  []string
	pinned map[string]bool
	// placed are the regular files Apply has written or left as they were.
	placed map[string]bool
	// kept are the SHA-256 of the regular files the archive has and Apply
	// doesn't write (a protected path's).
	kept map[string]string
	// symlinks are where the archive's symbolic links lead, written or not.
	symlinks map[string]string
}

// symlink makes name a symbolic link to where, replacing what is there.
func (l linker) symlink(name, where string) error {
	if err := safeParent(name, l.write, l.pinned); err != nil {
		return err
	}
	if err := removeAny(name); err != nil {
		return err
	}
	return os.Symlink(where, name)
}

// link makes name another name for target. Both are in one write root when
// they are linked: a link across roots would tie a workspace to a file
// outside it, so that is a copy, as is one the file system refuses. A
// protected target is never linked, which would give a run a way to write
// it: name is a copy of it while the run left it as the host has it. A
// second name for a symbolic link is another symbolic link. GNU tar sends a
// path it is given twice as a link to itself, which says nothing new. lost
// says why the content can't be had.
func (l linker) link(name, target string, mode fs.FileMode, mtime time.Time) (lost, err error) {
	gone := func(why string) (error, error) {
		return fmt.Errorf("%s was not brought back: it is a hard link to %s, %s", name, target, why), nil
	}
	if name == target {
		return nil, nil
	}
	if where, ok := l.symlinks[target]; ok {
		return nil, l.symlink(name, where)
	}
	sum, kept := l.kept[target]
	switch {
	case l.placed[target]:
		// Nothing on the way to it may have become a link since.
		if err := safeParent(target, l.write, l.pinned); err != nil {
			return nil, err
		}
	case !kept:
		return gone("which the archive doesn't have")
	}
	from, err := os.Lstat(target)
	if err != nil || !from.Mode().IsRegular() {
		return gone("which is not a file on this host")
	}
	if kept {
		if have, err := fileSum(target); err != nil || have != sum {
			return gone("a protected file that is not as the run had it")
		}
	}
	if err := safeParent(name, l.write, l.pinned); err != nil {
		return nil, err
	}
	if !kept && slices.ContainsFunc(l.write, func(root string) bool {
		return extension.Within(name, []string{root}) && extension.Within(target, []string{root})
	}) {
		if fi, err := os.Lstat(name); err == nil && os.SameFile(fi, from) {
			return nil, nil
		}
		tmp := filepath.Join(filepath.Dir(name), ".open-conduit-link.tmp")
		_ = os.Remove(tmp)
		if os.Link(target, tmp) == nil {
			if fi, err := os.Lstat(name); err == nil && fi.IsDir() {
				if err := os.RemoveAll(name); err != nil {
					return nil, errors.Join(err, os.Remove(tmp))
				}
			}
			if err := os.Rename(tmp, name); err != nil {
				return nil, errors.Join(err, os.Remove(tmp))
			}
			return nil, nil
		}
	}
	f, err := os.Open(target)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return nil, writeFile(name, f, mode, mtime, "")
}

// fileSum is a file's SHA-256.
func fileSum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	content := sha256.New()
	if _, err := io.Copy(content, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(content.Sum(nil)), nil
}

// respells reports whether path goes through another spelling of a kept or
// pinned path: one the host's disk takes for the same file (.GIT for .git
// where case is ignored, or another Unicode form). Where the kept path
// isn't there to compare, a name that folds to it counts.
func respells(path string, keep []string, pinned map[string]bool) bool {
	kept := map[string][]string{} // by directory
	for _, k := range keep {
		kept[filepath.Dir(k)] = append(kept[filepath.Dir(k)], k)
	}
	for p := range pinned {
		kept[filepath.Dir(p)] = append(kept[filepath.Dir(p)], p)
	}
	for cur := path; cur != "/" && cur != "."; cur = filepath.Dir(cur) {
		near := kept[filepath.Dir(cur)]
		if len(near) == 0 || slices.Contains(near, cur) {
			continue
		}
		at, err := os.Lstat(cur)
		for _, k := range near {
			was, kerr := os.Lstat(k)
			switch {
			case err == nil && kerr == nil:
				if os.SameFile(at, was) {
					return true
				}
			case errors.Is(err, fs.ErrNotExist) != errors.Is(kerr, fs.ErrNotExist):
				// One is there and the other isn't: two files.
			case foldName(filepath.Base(cur)) == foldName(filepath.Base(k)):
				return true
			}
		}
	}
	return false
}

// foldName is name without its case or Unicode form.
func foldName(name string) string {
	return norm.NFD.String(cases.Fold().String(norm.NFD.String(name)))
}

// safeParent checks every directory from path's write root down to its
// parent is a directory, not a link to one, making any that's missing.
func safeParent(path string, write []string, pinned map[string]bool) error {
	for _, w := range write {
		if path == w {
			return nil
		}
	}
	return ensureDir(filepath.Dir(path), write, 0o700, pinned)
}

// pinnedDirs are the directories above each kept path.
func pinnedDirs(keep []string) map[string]bool {
	out := map[string]bool{}
	for _, k := range keep {
		for d := filepath.Dir(k); d != "/" && d != "."; d = filepath.Dir(d) {
			out[d] = true
		}
	}
	return out
}

// ensureDir makes dir a directory beneath its write root, replacing a
// link or file the run made in its way, but never a pinned path.
func ensureDir(dir string, write []string, mode fs.FileMode, pinned map[string]bool) error {
	var root string
	for _, w := range write {
		if extension.Within(dir, []string{w}) && len(w) > len(root) {
			root = w
		}
	}
	if root == "" {
		return fmt.Errorf("%s is outside the write grant", dir)
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return err
	}
	cur := root
	parts := []string{}
	if rel != "." {
		parts = strings.Split(rel, string(filepath.Separator))
	}
	for i := -1; i < len(parts); i++ {
		if i >= 0 {
			cur = filepath.Join(cur, parts[i])
		}
		fi, err := os.Lstat(cur)
		switch {
		case errors.Is(err, fs.ErrNotExist) && i >= 0:
			if err := os.Mkdir(cur, mode); err != nil {
				return err
			}
		case err != nil:
			return err
		case !fi.IsDir() && pinned[cur]:
			return fmt.Errorf("%s holds a protected path but is not a directory", cur)
		case fi.Mode()&fs.ModeSymlink != 0 && i >= 0:
			// A link the run made where a directory now is: the
			// directory replaces it.
			if err := os.Remove(cur); err != nil {
				return err
			}
			if err := os.Mkdir(cur, mode); err != nil {
				return err
			}
		case !fi.IsDir() && i >= 0:
			if err := os.Remove(cur); err != nil {
				return err
			}
			if err := os.Mkdir(cur, mode); err != nil {
				return err
			}
		case !fi.IsDir():
			return fmt.Errorf("%s is not a directory", cur)
		}
	}
	return nil
}

// writeFile replaces path with the archive's file, never writing through
// what was there. A file whose content has the SHA-256 unchanged (when not
// "") is left as it is.
func writeFile(path string, r io.Reader, mode fs.FileMode, mtime time.Time, unchanged string) error {
	// Named by a digest, so a file whose name is as long as a name may be
	// has one too; the same each time, so one left behind is replaced.
	name := sha256.Sum256([]byte(filepath.Base(path)))
	tmp := filepath.Join(filepath.Dir(path), ".open-conduit-"+hex.EncodeToString(name[:16])+".tmp")
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode&0o777)
	if err != nil {
		return err
	}
	content := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, content), r)
	err = errors.Join(err, f.Close())
	if err == nil && unchanged != "" && hex.EncodeToString(content.Sum(nil)) == unchanged {
		return os.Remove(tmp)
	}
	if err == nil {
		err = os.Chmod(tmp, mode&0o777)
	}
	if err == nil {
		err = os.Chtimes(tmp, mtime, mtime)
	}
	if err == nil {
		if fi, lerr := os.Lstat(path); lerr == nil && fi.IsDir() {
			err = os.RemoveAll(path)
		}
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// removeAny removes whatever is at path, a directory with its contents.
func removeAny(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return os.RemoveAll(path)
	}
	return os.Remove(path)
}

// ParseList reads a NUL-separated listing of paths relative to the
// remote's root ("./<path>") as host paths.
func ParseList(raw []byte) map[string]bool {
	out := map[string]bool{}
	for _, p := range bytes.Split(raw, []byte{0}) {
		if len(p) == 0 {
			continue
		}
		name := strings.TrimPrefix(string(p), ".")
		if !strings.HasPrefix(name, "/") {
			name = "/" + name
		}
		out[filepath.Clean(name)] = true
	}
	return out
}

// renamed is archive with each entry's path, as Apply reads it, put where
// rename says: a reattached run's output, named by the paths it was
// launched with, written to this host's paths for them. done stops it
// reading archive and returns once it has.
func renamed(archive io.Reader, rename func(string) string) (out io.Reader, done func()) {
	pr, pw := io.Pipe()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		tr := tar.NewReader(archive)
		tw := tar.NewWriter(pw)
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				pw.CloseWithError(tw.Close())
				return
			}
			if err != nil {
				pw.CloseWithError(err)
				return
			}
			dir := strings.HasSuffix(h.Name, "/")
			h.Name = "." + rename(filepath.Clean(archived(h.Name)))
			if dir {
				h.Name += "/"
			}
			if h.Typeflag == tar.TypeLink {
				h.Linkname = "." + rename(filepath.Clean(archived(h.Linkname)))
			}
			if err := tw.WriteHeader(h); err != nil {
				pw.CloseWithError(err)
				return
			}
			if _, err := io.Copy(tw, tr); err != nil {
				pw.CloseWithError(err)
				return
			}
		}
	}()
	return pr, func() { _ = pr.Close(); <-finished }
}
