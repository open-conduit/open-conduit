package backup

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/open-conduit/open-conduit/internal/localfs"
	"github.com/open-conduit/open-conduit/storage"
)

// ErrUnreadable is a bundle that was made and then couldn't be read back.
var ErrUnreadable = errors.New("the bundle can't be read back, so it was not kept")

// ReadBackScratch starts the name of the directory a bundle is read back in.
const ReadBackScratch = localfs.StageScratch + "verify-"

// ReadBack is how a new bundle is read back before it is published: by the
// code a restore reads it with, so a bundle that exists is one this binary
// restores. What made the bundle can't be trusted to know that: it is where a
// limit only the reader has, or a disk that lost a write, goes unnoticed.
type ReadBack struct {
	// Backends finds the snapshot's backend; nil is storage.LookupBackend.
	Backends Backends
	// Dir is a directory to read the bundle back in, which takes room for a
	// copy of its database; empty is the one the bundle is made in. A
	// backend may need it on a local disk.
	Dir string
	// Begins, when set, is called with the finished bundle's directory as it
	// starts to be read back.
	Begins func(stage string)
}

// check reads back the bundle staged at stage. Nothing is kept of what it
// reads. The signature is checked against the key that made it.
func (r ReadBack) check(ctx context.Context, stage string, key ed25519.PrivateKey, now time.Time, expired Expired) error {
	if r.Begins != nil {
		r.Begins(stage)
	}
	backends, dir := r.Backends, r.Dir
	if backends == nil {
		backends = storage.LookupBackend
	}
	if dir == "" {
		dir = filepath.Dir(stage)
	}
	var trust Trust
	if key != nil {
		trust.Keys = []ed25519.PublicKey{key.Public().(ed25519.PublicKey)}
	}
	scratch, err := localfs.NewScratch(dir, ReadBackScratch)
	if err != nil {
		return fmt.Errorf("backup: %w: %w", ErrUnreadable, err)
	}
	defer scratch.Remove()
	if err := Restore(ctx, stage, filepath.Join(scratch.Path, "state"), trust, now, expired, backends, Target{CheckOnly: true, staged: true}, nil); err != nil {
		return fmt.Errorf("backup: %w (read in %s): %w", ErrUnreadable, dir, err)
	}
	return nil
}

// linkDigest is copyDigest for a file of the caller's own that nothing
// writes: destination is another name for it where the filesystem allows, so
// it takes no room.
func linkDigest(ctx context.Context, source, destination string) (string, error) {
	if os.Link(source, destination) != nil {
		return copyDigest(ctx, source, destination)
	}
	return digestFile(ctx, destination)
}
