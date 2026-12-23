package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"sync"

	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/storage"
)

// parallelism is how many artifacts are copied or read at once. A state has
// thousands of small ones, whose cost is opening them, not their bytes.
const parallelism = 8

// inParallel calls do for each index below n, a few at once, and returns the
// first error, which also cancels the rest.
func inParallel(ctx context.Context, n int, do func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(parallelism, n) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				if err := do(ctx, i); err != nil {
					cancel(err)
				}
			}
		}()
	}
feed:
	for i := range n {
		select {
		case next <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	return context.Cause(ctx)
}

// checkArtifacts reads every artifact a bundle holds, or names beside it on
// shelf, against its reference and the digest the manifest vouches for, as
// importing it would.
func checkArtifacts(ctx context.Context, m manifest, held *artifacts.Store, shelf string) error {
	return inParallel(ctx, len(m.Artifacts)+len(m.SharedArtifacts), func(ctx context.Context, i int) error {
		open := held.Open
		var item entry
		if i < len(m.Artifacts) {
			item = m.Artifacts[i]
		} else {
			item = m.SharedArtifacts[i-len(m.Artifacts)]
			open = func(context.Context, storage.ArtifactRef) (io.ReadCloser, error) { return openObject(shelf, item) }
		}
		ref := item.Ref
		if !storage.ValidDigest(ref.ID) || ref.MediaType == "" || ref.Size < 0 {
			return fmt.Errorf("backup: the manifest names an invalid artifact: %w", storage.ErrInvalid)
		}
		if ref.SHA256 != "" && ref.SHA256 != item.SHA256 {
			return fmt.Errorf("backup: artifact digest mismatch")
		}
		r, err := open(ctx, ref)
		if err != nil {
			return err
		}
		defer r.Close()
		h := sha256.New()
		n, err := io.Copy(h, r)
		if err != nil {
			return fmt.Errorf("backup: reading artifact %s: %w", ref.ID, err)
		}
		if n != ref.Size || hex.EncodeToString(h.Sum(nil)) != item.SHA256 {
			return fmt.Errorf("backup: artifact digest mismatch: %w", storage.ErrCorrupt)
		}
		return nil
	})
}
