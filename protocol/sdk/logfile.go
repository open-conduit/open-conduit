package sdk

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// LogMaxBytes and LogKept are the size a rotating log rotates past and how
// many rotated files it keeps, as the daemon's own logs do.
const (
	LogMaxBytes = 10 << 20
	LogKept     = 5
)

// RotatingLog is an append-only JSON-lines log that rotates by size: once
// a write would take the file past its size, it is renamed to PATH.1
// (PATH.1 to PATH.2, and so on, the oldest beyond the kept count removed)
// and a fresh PATH started. A writer hands a whole line to one Write, so a
// line is never split across files. The daemon's logs and an extension's
// inproc.Host.OpenLog log served through inprocsdk use it.
type RotatingLog struct {
	path     string
	maxBytes int64
	kept     int
	mu       sync.Mutex
	file     *os.File
	size     int64
}

// OpenLog opens the rotating log at path with the default size and count,
// making its directory.
func OpenLog(path string) (*RotatingLog, error) {
	return OpenRotatingLog(path, LogMaxBytes, LogKept)
}

// OpenRotatingLog opens the log at path, rotating it past maxBytes and
// keeping kept rotated files.
func OpenRotatingLog(path string, maxBytes int64, kept int) (*RotatingLog, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	l := &RotatingLog{path: path, maxBytes: maxBytes, kept: kept}
	if err := l.open(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *RotatingLog) open() error {
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	l.file, l.size = f, info.Size()
	return nil
}

func (l *RotatingLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return 0, os.ErrClosed
	}
	if l.size > 0 && l.size+int64(len(p)) > l.maxBytes {
		if err := l.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := l.file.Write(p)
	l.size += int64(n)
	return n, err
}

// rotate shifts the kept files up one and starts a fresh one. A failure
// leaves the current file open, so logging goes on in it.
func (l *RotatingLog) rotate() error {
	_ = os.Remove(fmt.Sprintf("%s.%d", l.path, l.kept))
	for i := l.kept - 1; i >= 1; i-- {
		if err := os.Rename(fmt.Sprintf("%s.%d", l.path, i), fmt.Sprintf("%s.%d", l.path, i+1)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.Rename(l.path, l.path+".1"); err != nil {
		return err
	}
	old := l.file
	if err := l.open(); err != nil {
		// The current file is now PATH.1: keep writing to it, and try
		// again only once it has grown by another maxBytes.
		l.file, l.size = old, 0
		return nil
	}
	return old.Close()
}

// Rewrite replaces each whole line the log holds, rotated files included, with
// what edit makes of it: the same line, another, or nothing. A file none of
// whose lines changes is left alone. Nothing is written to the log meanwhile.
func (l *RotatingLog) Rewrite(edit func(line []byte) []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return os.ErrClosed
	}
	for i := l.kept; i >= 0; i-- {
		path := l.path
		if i > 0 {
			path = fmt.Sprintf("%s.%d", l.path, i)
		}
		changed, err := rewriteLines(path, edit)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if changed && i == 0 {
			old := l.file
			if err = l.open(); err != nil {
				return err
			}
			_ = old.Close()
		}
	}
	return nil
}

// rewriteLines puts a file of edited lines in path's place, and says whether
// any changed.
func rewriteLines(path string, edit func([]byte) []byte) (changed bool, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	out := make([]byte, 0, len(b))
	for line := range bytes.Lines(b) {
		next := edit(bytes.Clone(line))
		changed = changed || !bytes.Equal(next, line)
		out = append(out, next...)
	}
	if !changed {
		return false, nil
	}
	tmp := path + ".rewrite"
	if err = os.WriteFile(tmp, out, 0o600); err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		return false, errors.Join(err, os.Remove(tmp))
	}
	return true, nil
}

func (l *RotatingLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}
