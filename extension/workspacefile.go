package extension

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
)

// ErrNotRegular is OpenWorkspaceFile's refusal of a path that isn't a
// regular file.
var ErrNotRegular = errors.New("extension: not a regular file")

// OpenWorkspaceFile opens the regular file name (slash-separated, relative)
// beneath the workspace root for the host to read. An execution writes its
// workspace, often from inside a sandbox or container the host's own reads
// are outside of, so nothing in it is trusted: a link is followed only
// while it stays beneath root, and a pipe or device is refused without
// waiting on it.
func OpenWorkspaceFile(root, name string) (*os.File, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = &fs.PathError{Op: "open", Path: name, Err: ErrNotRegular}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// ReadWorkspaceFile reads a file OpenWorkspaceFile opens, refusing one of
// more than limit bytes with ErrFileTooLarge.
func ReadWorkspaceFile(root, name string, limit int64) ([]byte, error) {
	f, err := OpenWorkspaceFile(root, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(data)) > limit {
		return nil, ErrFileTooLarge
	}
	return data, err
}

// ReadWorkspaceDir lists the directory name (slash-separated, relative) beneath
// root, opened as OpenWorkspaceFile opens a file: at most limit of its entries,
// by name, so an execution can't have the host hold more.
func ReadWorkspaceDir(root, name string, limit int) ([]fs.DirEntry, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	d, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	entries, err := d.ReadDir(max(limit, 1))
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, nil
}

// WriteWorkspaceFiles puts files (contents by slash-separated name) beneath the
// directory root for an execution to read, once it has removed what old names,
// files or directories. An execution may have written the directory before, and
// what it left isn't trusted: nothing outside root is ever written or removed,
// and a link in the way of a file is replaced, not followed.
func WriteWorkspaceFiles(root string, old []string, files map[string]string) error {
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	for _, name := range old {
		if name = path.Clean(name); !linked(r, name) {
			if err := removeAll(r, name); err != nil {
				return err
			}
		}
	}
	for name, text := range files {
		if err := writeBeneath(r, name, text); err != nil {
			return err
		}
	}
	return nil
}

func writeBeneath(r *os.Root, name, text string) error {
	if !fs.ValidPath(name) || name == "." {
		return &fs.PathError{Op: "write", Path: name, Err: fs.ErrInvalid}
	}
	for i, c := range name {
		if c != '/' {
			continue
		}
		dir := name[:i]
		if info, err := r.Lstat(dir); err == nil && !info.IsDir() {
			if err = r.Remove(dir); err != nil {
				return err
			}
		}
		if err := r.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	if err := removeAll(r, name); err != nil {
		return err
	}
	f, err := r.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, text)
	return errors.Join(err, f.Close())
}

// linked reports whether a parent of name isn't a directory but a link, say, so
// what is there isn't at name.
func linked(r *os.Root, name string) bool {
	for i, c := range name {
		if c == '/' {
			if info, err := r.Lstat(name[:i]); err != nil || !info.IsDir() {
				return true
			}
		}
	}
	return false
}

// removeAll removes name beneath r, with all it holds when it is a directory.
// Nothing there is no error, and neither is a parent that isn't a directory.
func removeAll(r *os.Root, name string) error {
	info, err := r.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		d, err := r.Open(name)
		if err != nil {
			return err
		}
		names, err := d.Readdirnames(-1)
		d.Close()
		if err != nil {
			return err
		}
		for _, n := range names {
			if err := removeAll(r, path.Join(name, n)); err != nil {
				return err
			}
		}
	}
	return r.Remove(name)
}
