package sqlite

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

var writerGuard = storage.Guard{Now: time.Unix(1, 0)}

// TestWritesGoOnDuringABackup: a backup copies the file beside the writer,
// from the state it began with. It once copied on the writer's connection, so
// every write waited for all of it (#1191).
func TestWritesGoOnDuringABackup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, filepath.Join(dir, "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	value := make([]byte, 64<<10)
	if err = s.Transact(ctx, writerGuard, func(tx storage.Tx) error {
		for i := range 400 {
			if e := tx.Put("test.backup", fmt.Sprint(i), value); e != nil {
				return e
			}
		}
		return tx.Put("test.backup", "counter", []byte("0"))
	}); err != nil {
		t.Fatal(err)
	}
	var over atomic.Bool
	done := make(chan error, 1)
	snapshot := filepath.Join(dir, "copy.db")
	go func() {
		defer over.Store(true)
		done <- s.backup(ctx, snapshot, SchemaVersion)
	}()
	during, longest := 0, time.Duration(0)
	for i := 1; !over.Load(); i++ {
		began := time.Now()
		if err = s.Transact(ctx, writerGuard, func(tx storage.Tx) error {
			for _, key := range []string{"0", "399", "counter"} {
				if e := tx.Put("test.backup", key, []byte(fmt.Sprint(i))); e != nil {
					return e
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !over.Load() {
			during++
		}
		longest = max(longest, time.Since(began))
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	t.Logf("%d writes during the backup, longest %s", during, longest)
	if during < 2 {
		t.Fatalf("%d writes finished during the backup", during)
	}
	copied, err := Open(ctx, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	defer copied.Close()
	if err = copied.View(ctx, func(tx storage.Tx) error {
		first, e := tx.Get("test.backup", "0")
		if e != nil {
			return e
		}
		last, e := tx.Get("test.backup", "399")
		if e != nil {
			return e
		}
		counter, e := tx.Get("test.backup", "counter")
		if e != nil {
			return e
		}
		// Each write changed all three, at both ends of the table.
		if string(counter) == "0" && len(first) == len(value) && len(last) == len(value) || string(first) == string(counter) && string(last) == string(counter) {
			return nil
		}
		return fmt.Errorf("the copy mixes two states: counter %s, first %d bytes, last %d bytes", counter, len(first), len(last))
	}); err != nil {
		t.Fatal(err)
	}
}

// TestCheckpointsLeaveTheWALShort: the store checkpoints beside its writer,
// and still completes one often enough that the WAL starts again rather than
// growing with everything written.
func TestCheckpointsLeaveTheWALShort(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "conduit.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var mu sync.Mutex
	turns := 0
	s.TimeTransactions(func(x storage.TransactionTiming) {
		mu.Lock()
		defer mu.Unlock()
		if x.Name == "sqlite.checkpoint" {
			turns++
		}
	})
	value := make([]byte, 32<<10)
	const writes = 1500 // About 48 MB, twelve times walCheckpoint.
	for i := range writes {
		if err = s.Transact(ctx, writerGuard, func(tx storage.Tx) error {
			return tx.Put("test.wal", fmt.Sprint(i%50), value)
		}); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	s.checkpoints.mu.Lock()
	failed := s.checkpoints.failed
	s.checkpoints.mu.Unlock()
	mu.Lock()
	defer mu.Unlock()
	t.Logf("WAL %d MB after %d MB written, %d checkpoints finished in the writer's turn", info.Size()>>20, writes*len(value)>>20, turns)
	if failed != nil || turns == 0 {
		t.Fatalf("%d checkpoints finished: %v", turns, failed)
	}
	if info.Size() >= writes*int64(len(value))/2 {
		t.Fatalf("the WAL grew to %d bytes", info.Size())
	}
}
