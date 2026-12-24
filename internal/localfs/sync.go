package localfs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// syncWorkers is how many files SyncTree syncs at once.
const syncWorkers = 8

// SyncTree makes every file and directory under root durable. A tree nobody
// reads until it is whole, such as a bundle being written, costs far less
// synced once at its end than file by file as it is written: on macOS a full
// sync waits for the drive to empty its cache, about five milliseconds each.
func SyncTree(ctx context.Context, root string) error {
	// Written back together first, so each sync below finds little to do and
	// is left to report the file's own write error.
	writeBack(root)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	paths := make(chan string)
	var wg sync.WaitGroup
	for range syncWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for path := range paths {
				if err := syncPath(path); err != nil {
					cancel(err)
				}
			}
		}()
	}
	walkErr := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.IsDir() && !e.Type().IsRegular() {
			return nil
		}
		select {
		case paths <- path:
			return nil
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	})
	close(paths)
	wg.Wait()
	if err := errors.Join(walkErr, context.Cause(ctx)); err != nil {
		return err
	}
	f, err := os.Open(root)
	if err != nil {
		return err
	}
	// On macOS this is the one full sync, which empties the drive's cache of
	// everything handed to it above.
	return errors.Join(f.Sync(), f.Close())
}

func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(handOver(f), f.Close())
}
