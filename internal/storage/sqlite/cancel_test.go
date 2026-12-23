package sqlite

import (
	"context"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/storage"
	modernsqlite "modernc.org/sqlite"
)

// blocking stands in for a long read: test_block() reports that it is running
// on started, then returns once release is closed.
var blocking struct {
	started chan struct{}
	release chan struct{}
}

func init() {
	modernsqlite.MustRegisterScalarFunction("test_block", 0, func(*modernsqlite.FunctionContext, []driver.Value) (driver.Value, error) {
		blocking.started <- struct{}{}
		<-blocking.release
		return []byte("{}"), nil
	})
}

// rawTransaction is the store's own transaction under the storage.CheckText
// a callback is handed, for a test that runs a statement of its own.
func rawTransaction(tx storage.Tx) *transaction {
	return reflect.ValueOf(tx).FieldByName("Tx").Interface().(*transaction)
}

// A caller cancelled in the middle of a transaction must leave the write lock
// free and the store on one connection (#155).
func TestCancelledTransactReleasesWriteLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conduit.db")
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	guard := storage.Guard{Now: time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)}

	for i := range 3 {
		blocking.started = make(chan struct{})
		blocking.release = make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-blocking.started
			cancel()
			close(blocking.release)
		}()
		err := s.Transact(ctx, guard, func(tx storage.Tx) error {
			if err := tx.Put("test", "key", []byte("{}")); err != nil {
				return err
			}
			_, err := read[map[string]any](rawTransaction(tx), "SELECT test_block()")
			if err != nil {
				return err
			}
			// The caller has gone: nothing more runs in its transaction.
			return tx.Put("test", "after", []byte("{}"))
		})
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation %d: Transact = %v, want context.Canceled", i, err)
		}
		if n := s.db.Stats().OpenConnections; n != 1 {
			t.Fatalf("cancellation %d: %d open connections, want 1", i, n)
		}
	}

	// Another connection to the file must be able to take the write lock: a
	// discarded connection still holding it would make this wait out the busy
	// timeout and fail.
	other, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	for _, store := range []*Store{other, s} {
		err := store.Transact(context.Background(), guard, func(tx storage.Tx) error {
			return tx.Put("test", "key", []byte(`{"ok":true}`))
		})
		if err != nil {
			t.Fatalf("write after cancellations: %v", err)
		}
	}
	err = s.Transact(context.Background(), guard, func(tx storage.Tx) error {
		if _, err := tx.Get("test", "after"); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("write after cancellation: Get = %v, want ErrNotFound", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A read cancelled as its first row arrives must not leave its statement open.
// That keeps a read transaction: a View on the same pooled connection then
// reads the state as it was, and the WAL can't be reset (#1235). The driver
// leaked the statement before v1.40.1.
func TestCancelledReadLeavesNoSnapshotBehind(t *testing.T) {
	bg := context.Background()
	s, err := Open(bg, filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	// The driver hears of the cancellation on a goroutine of its own, so
	// several reads give it the chance to before the row is returned.
	for range 10 {
		blocking.started = make(chan struct{})
		blocking.release = make(chan struct{})
		ctx, cancel := context.WithCancel(bg)
		go func() {
			<-blocking.started
			cancel()
			for range 1000 {
				runtime.Gosched()
			}
			close(blocking.release)
		}()
		var name, value string
		err := s.readers.QueryRowContext(ctx, "SELECT key, test_block() FROM metadata").Scan(&name, &value)
		cancel()
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled read: %v", err)
		}
	}
	if err := s.Transact(bg, storage.Guard{Now: time.Unix(1, 0)}, func(tx storage.Tx) error {
		return tx.Put("test", "key", []byte("{}"))
	}); err != nil {
		t.Fatal(err)
	}
	// Only a reader still on an older snapshot stops this checkpoint.
	db := s.checkpoints.db
	if _, err := db.ExecContext(bg, "PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	var busy, log, copied int
	if err := db.QueryRowContext(bg, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &copied); err != nil {
		t.Fatal(err)
	}
	if busy != 0 {
		t.Fatal("a cancelled read left its read transaction open")
	}
}
