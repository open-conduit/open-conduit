package postgres_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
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
		"54000": storage.ErrInvalid,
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

// The pool is bounded, so a server other hosts share keeps its connections.
func TestPoolIsBounded(t *testing.T) {
	s := open(t)
	if got := postgres.MaxOpenConns(s); got != postgres.MaxConns {
		t.Fatalf("max open connections %d, want %d", got, postgres.MaxConns)
	}
}

// TestQueuedWritersLeaveThePoolToReaders: writers queued behind one that
// holds the writer lock wait in this process, not on connections of the
// pool, so however many there are a View still gets a connection (#1033).
// The control lets every writer queue on a connection of its own, on the
// server's lock: twice the pool's bound of them leave the View none until
// the holder lets go.
func TestQueuedWritersLeaveThePoolToReaders(t *testing.T) {
	if err := viewBesideQueuedWriters(open(t)); err != nil {
		t.Fatal(err)
	}
	if err := viewBesideQueuedWriters(postgres.WithoutWriterQueue(open(t))); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("control, writers queued on connections: %v, want the View starved (%v)", err, context.DeadlineExceeded)
	}
}

// viewBesideQueuedWriters queues twice the pool's bound of writers behind
// one that holds the writer lock and reads beside them, for at most two
// seconds.
func viewBesideQueuedWriters(s *postgres.Store) error {
	ctx := context.Background()
	guard := storage.Guard{Now: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	entered, release := make(chan struct{}), make(chan struct{})
	n := 2 * postgres.MaxConns
	done := make(chan error, n+1)
	go func() {
		done <- s.Transact(ctx, guard, func(storage.Tx) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	for i := range n {
		go func() {
			done <- s.Transact(ctx, guard, func(tx storage.Tx) error {
				return tx.Put("test.queue", strconv.Itoa(i), []byte("v"))
			})
		}()
	}
	// They are all queued once every one waits in the process, or, when
	// they queue on connections, once the pool has none left to give.
	if !within(5*time.Second, func() bool {
		pool := postgres.PoolStats(s)
		return postgres.QueuedWriters(s) == n || pool.InUse == postgres.MaxConns && pool.WaitCount > 0
	}) {
		close(release)
		return fmt.Errorf("%d writers queued, want %d", postgres.QueuedWriters(s), n)
	}
	read, cancel := context.WithTimeout(ctx, 2*time.Second)
	err := s.View(read, func(tx storage.Tx) error {
		_, err := tx.Get("test.queue", "0")
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		return err
	})
	cancel()
	close(release)
	for range n + 1 {
		if e := <-done; e != nil && err == nil {
			err = fmt.Errorf("a writer: %w", e)
		}
	}
	return err
}

// TestQueueCountsAgainstTheLockTimeout: a writer's wait in the process and
// on the server's lock share one bound, so with the lock held outside the
// store, the writer queued behind the one waiting on the server fails as
// soon as it, within the lock timeout of asking, not a lock timeout later.
func TestQueueCountsAgainstTheLockTimeout(t *testing.T) {
	defer postgres.SetLockTimeout(500 * time.Millisecond)()
	s := open(t)
	ctx := context.Background()
	admin, err := sql.Open("pgx", testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	holder, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	if _, err = holder.ExecContext(ctx, "LOCK TABLE "+s.Schema()+".writer IN EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	guard := storage.Guard{Now: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	type outcome struct {
		err  error
		took time.Duration
	}
	first, second := make(chan outcome, 1), make(chan outcome, 1)
	write := func(to chan outcome) {
		asked := time.Now()
		err := s.Transact(ctx, guard, func(tx storage.Tx) error { return tx.Put("test.timeout", "k", []byte("v")) })
		to <- outcome{err, time.Since(asked)}
	}
	go write(first)
	if !within(5*time.Second, func() bool { return postgres.QueuedWriters(s) == 0 }) {
		t.Fatal("the first writer never went to the server's lock")
	}
	time.Sleep(50 * time.Millisecond)
	go write(second)
	for name, ch := range map[string]chan outcome{"first": first, "second": second} {
		o := <-ch
		if !errors.Is(o.err, storage.ErrTransient) {
			t.Errorf("the %s writer: %v, want %v", name, o.err, storage.ErrTransient)
		}
		if o.took > 750*time.Millisecond {
			t.Errorf("the %s writer gave up after %s, past the 500ms lock timeout", name, o.took)
		}
	}
}

// TestFailedStatementFailsTheTransaction: PostgreSQL aborts a transaction
// on a statement's error, so a callback that ignores one cannot commit
// what it did before it; the failure is returned instead.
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

// TestLookupsFollowTheTransactionsOwnWrites: a transaction keeps what its
// lookups found until it writes a table they read (#1033), so a lookup
// after a write, a delete, a write to the other table of a join or a
// savepoint rolled back finds what the transaction has made of the record.
// The control keeps every lookup through the writes, and reads a stale
// one.
func TestLookupsFollowTheTransactionsOwnWrites(t *testing.T) {
	if err := lookupsAfterWrites(open(t)); err != nil {
		t.Fatal(err)
	}
	if err := lookupsAfterWrites(postgres.KeepingLookups(open(t))); err == nil || !strings.Contains(err.Error(), "lookup found") {
		t.Fatalf("control, lookups kept through writes: %v, want a stale lookup", err)
	}
}

func lookupsAfterWrites(s *postgres.Store) error {
	ctx := context.Background()
	guard := storage.Guard{Now: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	key := domain.CorrelationKey{Source: "test", ExternalID: "second"}
	return postgres.TransactWithSavepoint(ctx, s, guard, func(tx storage.Tx, savepoint func(func() error) error) error {
		get := func(want string) error {
			v, err := tx.Get("test.lookup", "k")
			if want == "" {
				if !errors.Is(err, storage.ErrNotFound) {
					return fmt.Errorf("lookup found %q, %v, want none", v, err)
				}
				return nil
			}
			if err != nil || string(v) != want {
				return fmt.Errorf("lookup found %q, %v, want %q", v, err, want)
			}
			return nil
		}
		correlated := func(want bool) error {
			_, err := tx.WorkByCorrelation(key)
			if found := err == nil; found != want || err != nil && !errors.Is(err, storage.ErrNotFound) {
				return fmt.Errorf("lookup found the Work by its key: %v (%v), want %v", found, err, want)
			}
			return nil
		}
		steps := []func() error{
			func() error { return get("") },
			func() error { return get("") },
			func() error { return tx.Put("test.lookup", "k", []byte("one")) },
			func() error { return get("one") },
			func() error { return tx.Put("test.lookup", "k", []byte("two")) },
			func() error { return get("two") },
			func() error { return tx.Delete("test.lookup", "k") },
			func() error { return get("") },
			// A write of one entry leaves another's lookup right, and
			// the entry it wrote reads back as written.
			func() error { return tx.Put("test.lookup", "other", []byte("first")) },
			func() error { return get("") },
			func() error { return tx.Put("test.lookup", "k", []byte("three")) },
			func() error {
				if v, err := tx.Get("test.lookup", "other"); err != nil || string(v) != "first" {
					return fmt.Errorf("lookup of another entry found %q, %v, want %q", v, err, "first")
				}
				return get("three")
			},
			func() error { return tx.Delete("test.lookup", "k") },
			func() error { return get("") },
			// A write to the other table of a join.
			func() error { return tx.PutScope(domain.Scope{ID: "scope", Name: "scope"}, 0) },
			func() error {
				return tx.PutWork(domain.Work{ID: "work", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady}, 0)
			},
			func() error { return correlated(false) },
			func() error {
				w, err := tx.Work("work")
				if err != nil {
					return err
				}
				w.CorrelationKeys = append(w.CorrelationKeys, key)
				return tx.PutWork(w, w.Revision)
			},
			func() error { return correlated(true) },
			// A savepoint rolled back undoes what was looked up inside it.
			func() error { return tx.Put("test.lookup", "k", []byte("kept")) },
			func() error { return get("kept") },
			func() error {
				err := savepoint(func() error {
					if err := tx.Put("test.lookup", "k", []byte("undone")); err != nil {
						return err
					}
					if err := get("undone"); err != nil {
						return err
					}
					return errors.New("roll back")
				})
				if err == nil || err.Error() != "roll back" {
					return fmt.Errorf("the savepoint: %v, want it rolled back", err)
				}
				return nil
			},
			func() error { return get("kept") },
		}
		steps = append(steps, rowLookupSteps(tx, savepoint, guard.Now)...)
		for i, step := range steps {
			if err := step(); err != nil {
				return fmt.Errorf("step %d: %w", i, err)
			}
		}
		return nil
	})
}

// rowLookupSteps are lookupsAfterWrites' steps for the rows a write
// remembers (#1037): an Event by either identity and a timer, each read
// after every write the transaction makes of it, with another row's lookups
// left right. They follow the scope and Work the earlier steps wrote.
func rowLookupSteps(tx storage.Tx, savepoint func(func() error) error, now time.Time) []func() error {
	event := func(id string) domain.Event {
		return domain.Event{ID: domain.ID(id), Type: "test.changed", Source: "test", DeliveryID: "delivery-" + id, OccurredAt: now, ReceivedAt: now}
	}
	// found reads the Event by both identities, which must agree.
	found := func(id string, want bool, check func(domain.AcceptedEvent) bool) error {
		byID, err := tx.Event(domain.ID(id))
		if got := err == nil; got != want || err != nil && !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("lookup found Event %s by its ID: %v (%v), want %v", id, got, err, want)
		}
		byDelivery, err := tx.EventByDelivery("test", "delivery-"+id)
		if got := err == nil; got != want || err != nil && !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("lookup found Event %s by its delivery: %v (%v), want %v", id, got, err, want)
		}
		if want && (!reflect.DeepEqual(byID, byDelivery) || check != nil && !check(byID)) {
			return fmt.Errorf("lookup found Event %s as %+v by its ID and %+v by its delivery", id, byID, byDelivery)
		}
		return nil
	}
	timer := func(want bool, at time.Time) error {
		v, err := tx.Timer("timer")
		if got := err == nil; got != want || err != nil && !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("lookup found the timer: %v (%v), want %v", got, err, want)
		}
		if want && !v.FireAt.Equal(at) {
			return fmt.Errorf("lookup found the timer firing at %s, want %s", v.FireAt, at)
		}
		return nil
	}
	put := func(at time.Time, expected domain.Revision) error {
		return tx.PutTimer(domain.Timer{ID: "timer", FireAt: at, Event: event("fired")}, expected)
	}
	return []func() error{
		func() error { return found("one", false, nil) },
		func() error { return found("two", false, nil) },
		func() error {
			a, added, err := tx.AcceptEvent(event("one"))
			if err != nil || !added || a.Sequence == 0 {
				return fmt.Errorf("accepting the Event: %+v, %v, %v", a, added, err)
			}
			return nil
		},
		func() error {
			return found("one", true, func(a domain.AcceptedEvent) bool { return a.Sequence != 0 && !a.Routed && a.ScopeID == "" })
		},
		// Another Event's lookups are left as they were, then follow its own
		// acceptance.
		func() error { return found("two", false, nil) },
		func() error { _, _, err := tx.AcceptEvent(event("two")); return err },
		func() error { return found("two", true, nil) },
		func() error { return tx.SetEventScope("one", "scope") },
		func() error {
			return found("one", true, func(a domain.AcceptedEvent) bool { return a.ScopeID == "scope" && !a.Routed })
		},
		func() error { return found("two", true, func(a domain.AcceptedEvent) bool { return a.ScopeID == "" }) },
		func() error { return tx.MarkRouted("one", "work", "matched") },
		func() error {
			return found("one", true, func(a domain.AcceptedEvent) bool { return a.Routed && a.RoutedWorkID == "work" })
		},
		// A write rolled back is forgotten with its savepoint.
		func() error {
			err := savepoint(func() error {
				if err := tx.SetEventScope("two", "scope"); err != nil {
					return err
				}
				if err := found("two", true, func(a domain.AcceptedEvent) bool { return a.ScopeID == "scope" }); err != nil {
					return err
				}
				return errors.New("roll back")
			})
			if err == nil || err.Error() != "roll back" {
				return fmt.Errorf("the savepoint: %v, want it rolled back", err)
			}
			return nil
		},
		func() error { return found("two", true, func(a domain.AcceptedEvent) bool { return a.ScopeID == "" }) },
		// Retiring moves the Event to its tombstone, where both lookups
		// still find it.
		func() error { return tx.RetireEvent("one") },
		func() error {
			return found("one", true, func(a domain.AcceptedEvent) bool { return a.Retired })
		},
		// A timer through its writes.
		func() error { return timer(false, time.Time{}) },
		func() error { return put(now.Add(-time.Minute), 0) },
		func() error { return timer(true, now.Add(-time.Minute)) },
		func() error { return put(now.Add(-time.Second), 1) },
		func() error { return timer(true, now.Add(-time.Second)) },
		func() error { return tx.DeleteTimer("timer", 2) },
		func() error { return timer(false, time.Time{}) },
		// Firing a timer whose Event is accepted already deletes it, and
		// leaves the Event as it was accepted.
		func() error { return put(now.Add(-time.Minute), 0) },
		func() error { return timer(true, now.Add(-time.Minute)) },
		func() error { _, _, err := tx.AcceptEvent(event("fired")); return err },
		func() error {
			v, err := tx.Timer("timer")
			if err != nil {
				return err
			}
			return tx.FireTimer("timer", v.Revision, nil)
		},
		func() error { return timer(false, time.Time{}) },
		func() error { return found("fired", true, nil) },
	}
}

// TestAFiringTimersRoundTrips: a transaction remembers the rows it writes
// (#1037), so accepting an Event reads back what it inserted without a
// round trip, and firing a timer whose Event the transaction has accepted
// is one statement, the delete, with the reads that follow it answered
// from memory. The control keeps no lookups, and makes a round trip for
// each.
func TestAFiringTimersRoundTrips(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	run := func(s *postgres.Store) (accept, fire, after int) {
		t.Helper()
		e := domain.Event{ID: "fired", Type: "test.fired", Source: "test", DeliveryID: "fired", OccurredAt: now, ReceivedAt: now}
		err := postgres.TransactCounting(context.Background(), s, storage.Guard{Now: now}, func(tx storage.Tx, statements func() int) error {
			if err := tx.PutScope(domain.Scope{ID: "scope", Name: "scope"}, 0); err != nil {
				return err
			}
			if err := tx.PutTimer(domain.Timer{ID: "timer", FireAt: now.Add(-time.Minute), Event: e}, 0); err != nil {
				return err
			}
			start := statements()
			a, added, err := tx.AcceptEvent(e)
			if err != nil || !added {
				return fmt.Errorf("accepting the Event: %v, %v", added, err)
			}
			accept = statements() - start
			if err = tx.SetEventScope(a.Event.ID, "scope"); err != nil {
				return err
			}
			start = statements()
			if err = tx.FireTimer("timer", 1, nil); err != nil {
				return err
			}
			fire = statements() - start
			start = statements()
			if got, err := tx.Event(a.Event.ID); err != nil || got.ScopeID != "scope" {
				return fmt.Errorf("the Event after the firing: %+v, %v", got, err)
			}
			if _, err := tx.Timer("timer"); !errors.Is(err, storage.ErrNotFound) {
				return fmt.Errorf("the timer after the firing: %v, want none", err)
			}
			after = statements() - start
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return accept, fire, after
	}
	// Accepting: one lookup by each identity, the sequence and the insert.
	if accept, fire, after := run(open(t)); accept != 4 || fire != 1 || after != 0 {
		t.Fatalf("accepting an Event took %d round trips, firing its timer %d and the reads after it %d, want 4, 1 and 0", accept, fire, after)
	}
	if accept, fire, after := run(postgres.WithoutLookups(open(t))); accept <= 4 || fire <= 1 || after != 2 {
		t.Fatalf("control, no lookups kept: accepting took %d round trips, firing %d and the reads after it %d, want more than 4, more than 1, and 2", accept, fire, after)
	}
}

// TestEveryWriteNamesItsTables: the lookups' cache forgets what a write may
// have changed by the tables it reads from the statement's text, so every
// write statement in the package must give the tables it writes, and only
// tables of the schema. A statement whose tables it can't tell (nil) only
// forgets every lookup, which is safe; one it read wrongly would keep a
// stale one. Names it can't take for tables fall back to forgetting all.
func TestEveryWriteNamesItsTables(t *testing.T) {
	schema := postgres.SchemaTables()
	for _, table := range []string{"works", "correlations", "executions", "execution_artifacts", "kv", "events", "timers"} {
		if !schema[table] {
			t.Fatalf("the schema's tables %v lack %s", schema, table)
		}
	}
	statements := writeStatements(t)
	if len(statements) < 20 {
		t.Fatalf("found %d write statements in the package, want them all", len(statements))
	}
	for _, q := range statements {
		got := postgres.TablesWritten(q)
		if len(got) == 0 {
			t.Errorf("%q: no tables, so every write would forget every lookup", q)
		}
		for _, table := range got {
			if !schema[table] {
				t.Errorf("%q: %q is not a table of the schema", q, table)
			}
		}
	}
	upsert := "INSERT INTO kv(namespace,key,value) VALUES($1,$2,$3) ON CONFLICT(namespace,key) DO UPDATE SET value=excluded.value"
	if got := postgres.TablesWritten(upsert); !slices.Equal(got, []string{"kv"}) {
		t.Errorf("an upsert writes %v, want [kv]", got)
	}
	cte := "WITH x AS (UPDATE executions SET record=$2 WHERE id=$1), y AS (DELETE FROM execution_artifacts WHERE execution_id=$1) INSERT INTO execution_artifacts(artifact_id,execution_id) SELECT $3, $1"
	if got := postgres.TablesWritten(cte); !slices.Equal(got, []string{"executions", "execution_artifacts"}) {
		t.Errorf("a statement with writes in its CTEs writes %v, want [executions execution_artifacts]", got)
	}
	for _, q := range []string{
		"DELETE FROM ONLY works WHERE id=$1",
		"UPDATE other.works SET record=$2 WHERE id=$1",
		`UPDATE "works" SET record=$2 WHERE id=$1`,
		"UPDATE works2 SET record=$2 WHERE id=$1",
		"SELECT set_config('x','y',true)",
		"CALL refresh()",
	} {
		got := postgres.TablesWritten(q)
		if q == "DELETE FROM ONLY works WHERE id=$1" {
			if !slices.Equal(got, []string{"works"}) {
				t.Errorf("%q writes %v, want [works]", q, got)
			}
			continue
		}
		if got != nil {
			t.Errorf("%q writes %v, want nil, so every lookup is forgotten", q, got)
		}
	}
	for q, want := range map[string][]string{
		"SELECT record FROM executions WHERE id=$1":                                            {"executions"},
		"SELECT w.record FROM works w JOIN correlations c ON c.work_id=w.id WHERE c.source=$1": {"works", "correlations"},
		"SELECT record FROM events WHERE sequence IN (SELECT sequence FROM (SELECT 1) s)":      nil,
		"SELECT record FROM other.events WHERE id=$1":                                          nil,
	} {
		if got := postgres.TablesRead(q); !slices.Equal(got, want) {
			t.Errorf("%q reads %v, want %v", q, got, want)
		}
	}
}

// TestNoStatementParsesJSON: the server's JSON functions refuse a document
// that escapes a NUL byte or half of a surrogate pair, which a record's
// payload and free text may hold, so no statement has the server parse one.
func TestNoStatementParsesJSON(t *testing.T) {
	parses := regexp.MustCompile(`(?i)(::|\bas)\s*jsonb?\b|\b(to_)?jsonb?(_\w+)?\s*\(|\bis\s+json\b|->`)
	for q, want := range map[string]bool{
		"SELECT convert_from(record, 'UTF8')::jsonb->>'Revision' FROM timers": true,
		"SELECT CAST(convert_from(record, 'UTF8') AS json) FROM timers":       true,
		"SELECT jsonb_path_query(record, '$.Revision') FROM timers":           true,
		"SELECT record FROM timers WHERE id=$1":                               false,
		"INSERT INTO metadata(key,value) VALUES('schema_version',$1)":         false,
		"storage.json selects it":                                             false,
	} {
		if parses.MatchString(q) != want {
			t.Errorf("control: %q is taken to parse JSON: %v, want %v", q, !want, want)
		}
	}
	literals := stringLiterals(t, func(string) bool { return true })
	if len(literals) < 200 {
		t.Fatalf("found %d string literals in the package, want them all", len(literals))
	}
	for _, q := range literals {
		if parses.MatchString(q) {
			t.Errorf("%q has the server parse JSON: decode the record in Go", q)
		}
	}
}

// writeStatements is every SQL string literal in the package's own files
// that begins a statement that writes, outside the event archive.
func writeStatements(t *testing.T) []string {
	t.Helper()
	// The event archive writes its own tables on its own pool, never in a
	// store's transaction.
	var out []string
	for _, v := range stringLiterals(t, func(file string) bool { return file != "archive.go" && file != "archive_erase.go" }) {
		f := strings.Fields(v)
		if len(f) < 2 {
			continue
		}
		word := strings.ToUpper(f[0])
		if word == "INSERT" || word == "UPDATE" || word == "DELETE" || word == "WITH" {
			out = append(out, v)
		}
	}
	return out
}

// stringLiterals is every string literal in the package's own files, tests
// aside, that in takes.
func stringLiterals(t *testing.T, in func(file string) bool) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || !in(name) {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if v, err := strconv.Unquote(lit.Value); err == nil {
				out = append(out, v)
			}
			return true
		})
	}
	return out
}
