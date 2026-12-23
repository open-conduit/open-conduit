package extension

import (
	"errors"
	"io"
	"io/fs"
	"os"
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
