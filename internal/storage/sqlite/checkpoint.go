package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"sync"

	"github.com/open-conduit/open-conduit/storage"
)

// A commit that finds the WAL walCheckpoint pages long would checkpoint it,
// copying those pages into the database and syncing both files while it holds
// the writer. On a slow disk that is most of a long hold, and after a reader
// has kept the WAL from being checkpointed for a while, it is all of it at
// once (#1191). So the store checkpoints beside its writer instead, on a
// connection of its own: a PASSIVE checkpoint waits for no writer or reader,
// and none waits for it.
//
// The WAL starts again from its beginning only when a checkpoint has copied
// all of it, which one beside a busy writer rarely has. So once it has copied
// what was there, the writer's turn is taken to copy the few pages written
// meanwhile. A reader still on an older snapshot, or a WAL replicator, stops
// a checkpoint short of the end; then there is nothing to finish.
const (
	// walCheckpoint is about how many pages the store writes between
	// checkpoints, and at most how many it copies in the writer's turn.
	walCheckpoint = 1000
	// walBackstop is the WAL's length in pages at which a commit
	// checkpoints it after all, should the store's own not keep up.
	walBackstop = 16 * walCheckpoint
	// writePages is about how many pages a write statement touches, beside
	// those its values fill.
	writePages = 4
	pageBytes  = 4096
)

// checkpointer checkpoints a Store's WAL beside its writer.
type checkpointer struct {
	mu sync.Mutex
	// written is about how many pages were written since the last one.
	written         int64
	running, closed bool
	done            sync.WaitGroup
	// db is its connection, opened with the store.
	db *sql.DB
	// failed is the last checkpoint's error, for tests.
	failed error
}

// wrote counts pages a commit wrote and starts a checkpoint once there are
// enough, unless one is running, which looks again when it is done.
func (s *Store) wrote(pages int64) {
	c := &s.checkpoints
	if c.db == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.written += pages
	if c.written < walCheckpoint || c.running || c.closed {
		return
	}
	c.running = true
	c.done.Add(1)
	go func() {
		defer c.done.Done()
		for {
			c.mu.Lock()
			if c.closed || c.written < walCheckpoint {
				c.running = false
				c.mu.Unlock()
				return
			}
			c.written = 0
			c.mu.Unlock()
			err := s.checkpointAside(context.Background())
			c.mu.Lock()
			c.failed = err
			c.mu.Unlock()
		}
	}()
}

// close waits for a checkpoint under way and starts no more.
func (c *checkpointer) close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.done.Wait()
	if c.db == nil {
		return nil
	}
	return c.db.Close()
}

// checkpointAside copies the WAL into the database, beside the writer and
// then, when little is left, in its turn.
func (s *Store) checkpointAside(ctx context.Context) error {
	log, copied, err := passive(ctx, s.checkpoints.db)
	if err != nil || log-copied > walCheckpoint {
		return err
	}
	return s.inTurn(storage.WithTransactionName(ctx, "sqlite.checkpoint"), func() (int64, error) {
		_, now, err := passive(ctx, s.checkpoints.db)
		return max(now-copied, 0), err
	})
}

// passive runs a PASSIVE checkpoint: how long the WAL is and how much of it
// the database now has, in pages.
func passive(ctx context.Context, db *sql.DB) (log, copied int64, err error) {
	var busy int
	if err = db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &log, &copied); err != nil {
		return 0, 0, fmt.Errorf("sqlite: checkpoint: %w", err)
	}
	return log, copied, nil
}
