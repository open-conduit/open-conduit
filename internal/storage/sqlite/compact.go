package sqlite

import (
	"context"
	"fmt"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// autoVacuumIncremental is SQLite's auto_vacuum mode that tracks pages so
// free ones can be returned to the file system a few at a time. It can only
// be chosen before a database's first table, or by rewriting it with VACUUM.
const autoVacuumIncremental = 2

var _ storage.Compactor = (*Store)(nil)

// Space implements storage.Compactor.
func (s *Store) Space(ctx context.Context) (storage.Space, error) {
	read := func(pragma string) (int64, error) {
		var v int64
		err := s.readers.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&v)
		return v, err
	}
	var pageSize, pages, free, mode int64
	for _, p := range []struct {
		name string
		to   *int64
	}{{"page_size", &pageSize}, {"page_count", &pages}, {"freelist_count", &free}, {"auto_vacuum", &mode}} {
		var err error
		if *p.to, err = read(p.name); err != nil {
			return storage.Space{}, fmt.Errorf("sqlite: %s: %w", p.name, err)
		}
	}
	return storage.Space{TotalBytes: pages * pageSize, FreeBytes: free * pageSize, Incremental: mode == autoVacuumIncremental}, nil
}

// How much free space one turn of the writer moves: it starts at reclaimFirst
// pages and halves or doubles with how long the last turn took against
// reclaimTurn, since what a page costs to move is the disk's to say.
const (
	reclaimFirst = 32
	reclaimMost  = 1024
	reclaimTurn  = 50 * time.Millisecond
)

// Reclaim implements storage.Compactor. It moves the pages in several short
// turns of the writer, so other writes go in between. The file shrinks when
// the WAL holding the move is checkpointed. A reader in the way only delays
// that to a later checkpoint, so a checkpoint that can't finish isn't a
// failure.
func (s *Store) Reclaim(ctx context.Context, bytes int64) (int64, error) {
	before, err := s.Space(ctx)
	if err != nil {
		return 0, err
	}
	if !before.Incremental || bytes <= 0 || before.FreeBytes == 0 {
		return 0, nil
	}
	var pageSize int64
	if err = s.readers.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return 0, err
	}
	ctx = storage.WithTransactionName(storage.WithBackground(ctx), "sqlite.Reclaim")
	left := min(bytes, before.FreeBytes) / pageSize
	for piece := int64(reclaimFirst); left > 0; {
		n := min(piece, left)
		var took time.Duration
		if err = s.inTurn(ctx, func() (int64, error) {
			began := time.Now()
			defer func() { took = time.Since(began) }()
			return n, s.vacuum(ctx, n)
		}); err != nil {
			return 0, fmt.Errorf("sqlite: incremental vacuum: %w", err)
		}
		left -= n
		switch {
		case took > reclaimTurn:
			piece = max(piece/2, 1)
		case took < reclaimTurn/2:
			piece = min(piece*2, reclaimMost)
		}
	}
	if err = s.checkpointAside(ctx); err != nil {
		return 0, err
	}
	after, err := s.Space(ctx)
	if err != nil {
		return 0, err
	}
	return before.FreeBytes - after.FreeBytes, nil
}

// vacuum returns pages free pages to the file system, on the writer's
// connection in its turn. The pragma does its work a step per row, so it has
// to be read to its end; a plain Exec could stop after the first page.
func (s *Store) vacuum(ctx context.Context, pages int64) error {
	rows, err := s.db.QueryContext(context.WithoutCancel(ctx), fmt.Sprintf("PRAGMA incremental_vacuum(%d)", pages))
	if err != nil {
		return err
	}
	for rows.Next() {
	}
	err = rows.Err()
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	return err
}

// Rebuild implements storage.Compactor. Its checkpoint is passive, like every
// checkpoint on a live database: RESTART and TRUNCATE wait for readers, so
// with a WAL replicator holding its read transaction they would stall this
// connection for the whole busy timeout and then do nothing.
func (s *Store) Rebuild(ctx context.Context) error {
	return s.inTurn(storage.WithTransactionName(ctx, "sqlite.Rebuild"), func() (int64, error) { return 0, s.rebuild(ctx) })
}

func (s *Store) rebuild(ctx context.Context) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, fmt.Sprintf("PRAGMA auto_vacuum=%d", autoVacuumIncremental)); err != nil {
		return fmt.Errorf("sqlite: auto_vacuum: %w", err)
	}
	if _, err = conn.ExecContext(ctx, "VACUUM"); err != nil {
		return fmt.Errorf("sqlite: vacuum: %w", err)
	}
	var busy, log, done int
	if err = conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &log, &done); err != nil {
		return fmt.Errorf("sqlite: checkpoint: %w", err)
	}
	return nil
}
