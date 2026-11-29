package postgres_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

// dsnEnv names the PostgreSQL the tests run against. Without it they skip;
// make test-postgres starts a throwaway server and sets it.
const dsnEnv = "OPEN_CONDUIT_TEST_POSTGRES"

func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv(dsnEnv)
	if dsn == "" {
		t.Skipf("set %s to a PostgreSQL DSN to run the PostgreSQL storage tests (make test-postgres starts one)", dsnEnv)
	}
	return dsn
}

// withSearchPath is dsn with schema as its search_path, in either of the
// connection string forms pgx reads.
func withSearchPath(t *testing.T, dsn, schema string) string {
	t.Helper()
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		return u.String()
	}
	return dsn + " search_path=" + schema
}

// open opens a store in a schema of its own, created empty for it and
// dropped when the test ends, so every store starts from nothing.
func open(t *testing.T) *postgres.Store {
	t.Helper()
	dsn := testDSN(t)
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	schema := "oc_test_" + hex.EncodeToString(b)
	ctx := context.Background()
	if _, err = admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}
	})
	s, err := postgres.Open(ctx, withSearchPath(t, dsn, schema))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if s.Schema() != schema {
		t.Fatalf("store in schema %q, want %q", s.Schema(), schema)
	}
	return s
}

func TestConformance(t *testing.T) {
	testDSN(t)
	conformance.RunStorage(t, func() storage.Store { return open(t) })
}

// TestReopenKeepsState opens a schema a second time: the schema is found,
// not created again, and what was committed is there.
func TestReopenKeepsState(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	if err := s.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error { return tx.Put("test.kv", "k", []byte("v")) }); err != nil {
		t.Fatal(err)
	}
	again, err := postgres.Open(ctx, withSearchPath(t, testDSN(t), s.Schema()))
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if err = again.View(ctx, func(tx storage.Tx) error {
		v, err := tx.Get("test.kv", "k")
		if err == nil && string(v) != "v" {
			t.Errorf("reopened store holds %q", v)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// TestInstanceGuardWithoutAHolderIsFenced: a write made as a holder when no
// instance holds the state is refused without running, rather than run as
// if the reference meant something.
func TestInstanceGuardWithoutAHolderIsFenced(t *testing.T) {
	s := open(t)
	ran := false
	err := s.Transact(context.Background(), storage.Guard{Now: time.Now(), Instance: &storage.InstanceRef{Owner: "host", Epoch: 1}}, func(storage.Tx) error {
		ran = true
		return nil
	})
	if !errors.Is(err, storage.ErrInstanceFenced) || ran {
		t.Fatalf("Transact with an instance reference nobody holds: %v (callback ran: %v), want ErrInstanceFenced without running", err, ran)
	}
}

// TestServerAbortsAreTransient: a serialization failure, a deadlock and a
// lock wait that timed out are transient aborts Retry reruns; a constraint
// is a conflict; anything else passes through.
func TestServerAbortsAreTransient(t *testing.T) {
	for code, want := range map[string]error{
		"40001": storage.ErrTransient,
		"40P01": storage.ErrTransient,
		"55P03": storage.ErrTransient,
		"23505": storage.ErrConflict,
		"23503": storage.ErrConflict,
		"53300": storage.ErrTransient,
		"22021": storage.ErrInvalid,
		"22P02": storage.ErrInvalid,
	} {
		if got := postgres.MapError(&pgconn.PgError{Code: code}); !errors.Is(got, want) {
			t.Errorf("SQLSTATE %s: %v, want %v", code, got, want)
		}
	}
	if got := postgres.MapError(&pgconn.PgError{Code: "08006"}); errors.Is(got, storage.ErrTransient) {
		t.Errorf("a connection failure, which may have committed, was reported transient: %v", got)
	}
}

// Negative controls: the suite must reject this store when a wrapper
// weakens one guarantee, so its passing on the unwrapped store is evidence
// and not a property of the suite.

// lostAtomicity acknowledges a callback's error but commits its writes.
type lostAtomicity struct{ *postgres.Store }

func (b lostAtomicity) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	var callbackErr error
	if err := b.Store.Transact(ctx, g, func(tx storage.Tx) error { callbackErr = fn(tx); return nil }); err != nil {
		return err
	}
	return callbackErr
}

// lostFencing drops the lease guard, so a superseded worker can still write.
type lostFencing struct{ *postgres.Store }

func (b lostFencing) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	g.Lease = nil
	return b.Store.Transact(ctx, g, fn)
}

// liveSequence reads the latest sequence from the live rows, which goes
// back when the newest Event is retired.
type liveSequence struct{ *postgres.Store }
type liveSequenceTx struct{ storage.Tx }

func (b liveSequence) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return b.Store.Transact(ctx, g, func(tx storage.Tx) error { return fn(liveSequenceTx{tx}) })
}
func (b liveSequenceTx) LatestSequence() (uint64, error) {
	rows, err := b.Tx.Events(0, 0)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	return rows[len(rows)-1].Sequence, nil
}

func TestWeakenedPostgresIsRejected(t *testing.T) {
	testDSN(t)
	cases := []struct {
		name   string
		weaken func(*postgres.Store) storage.Store
		cases  []string
	}{
		{"lost_atomicity", func(s *postgres.Store) storage.Store { return lostAtomicity{s} }, []string{"atomic_route_work_kv_timer", "namespaced_kv_and_checkpoint_rollback"}},
		{"lost_fencing", func(s *postgres.Store) storage.Store { return lostFencing{s} }, []string{"lease_expiry_recovery_and_fencing"}},
		{"live_sequence", func(s *postgres.Store) storage.Store { return liveSequence{s} }, []string{"retired_event_keeps_identity_and_sequence"}},
	}
	byName := map[string]conformance.StorageCase{}
	for _, c := range conformance.StorageCases() {
		byName[c.Name] = c
	}
	for _, negative := range cases {
		t.Run(negative.name, func(t *testing.T) {
			for _, name := range negative.cases {
				c, ok := byName[name]
				if !ok {
					t.Fatalf("no conformance case %q", name)
				}
				if err := c.Check(negative.weaken(open(t))); err != nil {
					t.Logf("%s rejected weakened PostgreSQL: %v", name, err)
				} else {
					t.Errorf("%s did not detect %s", name, negative.name)
				}
			}
		})
	}
}

// TestWritersNeverAbortEachOther: writers that read and write one record
// together, with no Retry, all commit and lose no update. Each takes the
// writer lock before its snapshot, so it reads what the one before it
// committed; a lock taken after the snapshot would fail them with
// serialization failures.
func TestWritersNeverAbortEachOther(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	const writers = 8
	if err := s.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error { return tx.Put("test.kv", "n", []byte("0")) }); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, writers)
	for range writers {
		go func() {
			<-start
			results <- s.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
				b, err := tx.Get("test.kv", "n")
				if err != nil {
					return err
				}
				n, err := strconv.Atoi(string(b))
				if err != nil {
					return err
				}
				return tx.Put("test.kv", "n", []byte(strconv.Itoa(n+1)))
			})
		}()
	}
	close(start)
	for range writers {
		if err := <-results; err != nil {
			t.Fatalf("a writer aborted: %v", err)
		}
	}
	if err := s.View(ctx, func(tx storage.Tx) error {
		b, err := tx.Get("test.kv", "n")
		if err == nil && string(b) != strconv.Itoa(writers) {
			t.Errorf("counter %s after %d writers", b, writers)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// TestFailedStatementFailsTheTransaction: PostgreSQL aborts a transaction
// on a statement's error, so a callback that ignores one cannot commit
// what it did before it; the failure is returned instead.
// The pool is bounded, so concurrent writers queue in this process rather
// than holding server connections while they wait for the writer lock.
func TestPoolIsBounded(t *testing.T) {
	s := open(t)
	if got := postgres.MaxOpenConns(s); got != postgres.MaxConns {
		t.Fatalf("max open connections %d, want %d", got, postgres.MaxConns)
	}
}

func TestFailedStatementFailsTheTransaction(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	// The store refuses every value the server would before it runs a
	// statement, so a constraint only this test adds is what fails one.
	admin, err := sql.Open("pgx", testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err = admin.ExecContext(ctx, "ALTER TABLE "+s.Schema()+".kv ADD CONSTRAINT test_short_value CHECK (length(value) <= 1)"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	err = s.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		if err := tx.Put("test.kv", "before", []byte("v")); err != nil {
			return err
		}
		if err := tx.Put("test.kv", "k", []byte("too long")); !errors.Is(err, storage.ErrConflict) {
			return fmt.Errorf("a value the constraint refuses: %v, want ErrConflict", err)
		}
		_ = tx.Put("test.kv", "after", []byte("v"))
		return nil
	})
	if !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("the transaction after a failed statement: %v, want ErrConflict", err)
	}
	if err = s.View(ctx, func(tx storage.Tx) error {
		for _, k := range []string{"before", "after"} {
			if _, err := tx.Get("test.kv", k); !errors.Is(err, storage.ErrNotFound) {
				t.Errorf("%s was kept: %v", k, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The location's pool_max_conns replaces the default bound.
func TestPoolBoundFromTheLocation(t *testing.T) {
	location := freshLocation(t)
	u, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("pool_max_conns", "3")
	u.RawQuery = q.Encode()
	s, err := postgres.Open(context.Background(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := postgres.MaxOpenConns(s); got != 3 {
		t.Fatalf("max open connections %d, want 3", got)
	}
}

// A writer left idle in its transaction, as a holder cut off from the server
// or stopped mid-transaction is, gives up the writer lock when the server
// ends its session, so another writer goes ahead, and it commits nothing.
func TestIdleWriterGivesUpTheWriterLock(t *testing.T) {
	testDSN(t)
	defer postgres.SetIdleTimeout(200 * time.Millisecond)()
	ctx := context.Background()
	location := freshLocation(t)
	s, err := postgres.Open(ctx, location)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	holding, release := make(chan struct{}), make(chan struct{})
	stalled := make(chan error, 1)
	go func() {
		stalled <- s.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
			if err := tx.Put("test.idle", "stalled", []byte("x")); err != nil {
				return err
			}
			close(holding)
			<-release
			return nil
		})
	}()
	<-holding
	if err := s.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error { return tx.Put("test.idle", "next", []byte("y")) }); err != nil {
		t.Fatalf("the next writer behind an idle one: %v", err)
	}
	close(release)
	if err := <-stalled; !errors.Is(err, storage.ErrTransient) {
		t.Fatalf("the idle writer's commit: %v, want %v", err, storage.ErrTransient)
	}
	if err := s.View(ctx, func(tx storage.Tx) error {
		if _, err := tx.Get("test.idle", "stalled"); !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("the idle writer's write: %v, want none", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A reader left idle in its transaction is ended by the server too, so a
// host stopped or cut off mid-read holds no snapshot or table lock open.
func TestIdleReaderIsEndedByTheServer(t *testing.T) {
	testDSN(t)
	defer postgres.SetIdleTimeout(200 * time.Millisecond)()
	ctx := context.Background()
	s, err := postgres.Open(ctx, freshLocation(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	err = s.View(ctx, func(tx storage.Tx) error {
		if _, err := tx.Get("test.idle", "first"); !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("the first read: %v", err)
		}
		time.Sleep(time.Second)
		_, err := tx.Get("test.idle", "second")
		return err
	})
	if err == nil || errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("a read after the reader sat idle past the timeout: %v, want the session ended", err)
	}
}
