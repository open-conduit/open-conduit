package localfs

import (
	"context"
	"errors"
	"io"
	"os"
)

// CopyPrivate copies the file source to an absent path, readable by its owner
// alone. Where the filesystem has copy-on-write clones (APFS, Btrfs, XFS) the
// copy shares source's blocks, so it costs neither the time to write them nor
// the space; anywhere else the bytes are copied. The copy isn't synced.
func CopyPrivate(ctx context.Context, source, destination string) error {
	if _, err := os.Lstat(destination); err == nil {
		return os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if clone(source, destination) == nil {
		// A clone has its source's mode.
		if err := os.Chmod(destination, 0o600); err != nil {
			return errors.Join(err, os.Remove(destination))
		}
		return nil
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, ContextReader(ctx, in))
	if err = errors.Join(err, out.Close()); err != nil {
		return errors.Join(err, os.Remove(destination))
	}
	return nil
}

// ContextReader reads r until ctx ends, so a long copy can be stopped.
func ContextReader(ctx context.Context, r io.Reader) io.Reader { return contextReader{ctx, r} }

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
