// Package postgres implements coordination storage on PostgreSQL, so state
// can live where more than one host can reach it: the storage contract's
// Store and Viewer, the backend lifecycle (storage.Backend, storage.Database)
// and the instance lease that keeps one writer among the hosts sharing it
// (storage.SharedBackend, storage.InstanceLeaser). It registers as postgres.
//
// A location is a connection string naming a database and one schema in it
// (see location). It needs PostgreSQL 13 or later.
package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// SchemaVersion is the version of the tables this binary creates. Open
// records it in the metadata table under schema_version when it creates the
// schema, and refuses a schema whose recorded version is newer
// (storage.ErrSchemaNewer) or unknown. Upgrades from older versions come
// with the first change to the schema's tables.
const SchemaVersion uint32 = 1

// RecordFormat is the version of the records this binary writes, which Open
// records under record_format and raises, never lowers. Records are the JSON
// of the domain types, decoded into this binary's structs and re-encoded on
// every write, so an older binary would drop any field it doesn't know from
// each record it rewrote: Open, Inspect and AcquireInstance refuse state at
// a higher format (storage.ErrRecordsNewer) before changing anything. Bump it
// whenever a stored record gains or loses a field;
// TestRecordFieldsArePinned fails until a field change comes with a bump.
//
// Format 1 is the store from before it was a registered backend, which
// recorded no format and had no instance lease. Format 2 is the first
// written under the instance lease. Format 3 adds an Event's TraceParent.
// Format 4 adds its Revises. Format 5 adds a Work's Route. Format 6 changes
// no record: it keeps an attempt's scope, state and creation in columns
// (executions.go), which an older binary's writes would leave behind.
// Format 7 adds an Event's RouteOnly. Format 8 adds Erased to an Event, a
// Work, an attempt and a Wait. Format 9 adds a Work's RequestedBy.
const RecordFormat uint32 = 9

// minServerVersion is the oldest PostgreSQL the store runs on (13). It uses
// nothing newer, and refuses an older server rather than run on one it was
// never tried against.
const minServerVersion = 130000

// lockTimeout bounds how long a write transaction waits for the writer lock
// another holds: SQLite's busy timeout. Past it the transaction aborts with
// storage.ErrTransient, having committed nothing. A write transaction's
// wait counts from when it asks, its queue in the process included (run).
// A variable so the tests can shorten it.
var lockTimeout = 5 * time.Second

// idleTimeout bounds how long any session may sit idle in a transaction on
// the server. A host cut off from the server mid-transaction by a network
// partition, or stopped, would otherwise keep its transaction open until TCP
// gives up: a writer's locks with it, so no successor could take over or
// write, and a reader's snapshot and table locks, which hold back vacuum and
// a migration. Past it the server ends the session and rolls the transaction
// back, so it commits nothing. It is a session setting, given as each
// connection opens, rather than SET LOCAL in a transaction, because the
// server reverts a transaction's SET LOCAL when the transaction fails, and a
// failed transaction left idle keeps its locks until it is rolled back. A
// variable so the tests can shorten it.
var idleTimeout = 10 * time.Second

// bounded sets tx's lock timeout. Every transaction that takes a lock
// another may wait on calls it first.
func bounded(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("SET LOCAL lock_timeout = %d", lockTimeout.Milliseconds())); err != nil {
		return mapError(err)
	}
	return nil
}

// mayIdle exempts tx from idleTimeout. Only a read-only transaction that
// reads the whole state calls it: a backup's snapshot and the integrity
// check.
//
// The server counts a session idle in its transaction whenever it waits for
// the client's next statement, and it has finished a statement once the last
// of its rows is in the connection's buffers. So the limit times more than a
// host that has stopped or been cut off. It times what the client does
// between statements (a backup syncs and verifies the file it wrote, and may
// copy a whole event archive), and how long the client takes to work through
// the rows the server has already sent (the integrity check decodes and
// checks every one). Both grow with the state and with how slow the host is,
// so the server would end a large backup part way, and fail the check of
// sound state.
//
// A read-only transaction takes only ACCESS SHARE locks, so it never holds
// up a writer or a takeover. The server reverts SET LOCAL when a statement
// fails, which is why the limit itself is a session setting; here that is
// harmless, since both callers stop at the first error and roll back. The
// caller's context bounds the transaction instead.
func mayIdle(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, "SET LOCAL idle_in_transaction_session_timeout = 0"); err != nil {
		return mapError(err)
	}
	return nil
}

// Store is coordination storage in one PostgreSQL schema.
type Store struct {
	db  *sql.DB
	loc location
	// timing receives each write transaction's timings, when set.
	timing atomic.Pointer[func(storage.TransactionTiming)]
	// writers queues this process's write transactions for the writer
	// lock (run).
	writers writerQueue
	// keepLookups keeps every lookup through writes, for the tests'
	// controls (noteWrite).
	keepLookups bool
	// noLookups keeps no lookup at all, so every one is a round trip, for
	// the tests' controls (lookup).
	noLookups bool
	// commits counts the transactions that changed the state. A holder's
	// instance lease fences every other writer, so while this process holds
	// the state they are every change; a standby, which can't write, never
	// reads them.
	commits storage.CommitSignal
}

// Commits implements storage.CommitNotifier.
func (s *Store) Commits() (uint64, <-chan struct{}) { return s.commits.Commits() }

var (
	_ storage.Store            = (*Store)(nil)
	_ storage.Viewer           = (*Store)(nil)
	_ storage.Database         = (*Store)(nil)
	_ storage.InstanceLeaser   = (*Store)(nil)
	_ storage.TransactionTimer = (*Store)(nil)
	_ storage.CommitNotifier   = (*Store)(nil)
)

// TimeTransactions implements storage.TransactionTimer. A write transaction
// waits from asking for a connection until it holds the writer lock, and
// holds it from then until it commits or rolls back, so the wait covers the
// pool's queue, the round trips to the server and the other writers ahead
// of it, on this host or another sharing the state.
func (s *Store) TimeTransactions(fn func(storage.TransactionTiming)) {
	if fn == nil {
		s.timing.Store(nil)
		return
	}
	s.timing.Store(&fn)
}

// Open connects to the state a location names (see location), creates its
// schema and tables when they are absent, and checks the versions of state
// already there. It never resets or downgrades the state, and refuses a
// schema that holds other tables but no Open Conduit metadata. Raising the
// stored record format or adding a missing derived object happens only in a
// transaction that finds no live instance holder (storage.ErrInstanceHeld
// otherwise); up-to-date state is opened without a write.
func Open(ctx context.Context, loc string) (*Store, error) {
	return open(ctx, loc, nil)
}

func open(ctx context.Context, loc string, p *password) (*Store, error) {
	l, err := parseWith(loc, p)
	if err != nil {
		return nil, err
	}
	// Writers run one at a time under the writer lock, so more connections
	// than a few add no throughput: they would only hold server processes
	// on a server other hosts share, and past its max_connections a new
	// transaction would be refused. Callers beyond the bound queue in this
	// process under their own context instead.
	s := &Store{db: l.open(), loc: l}
	if err = checkSessions(ctx, s.db, l); err != nil {
		s.db.Close()
		return nil, err
	}
	if err = s.migrate(ctx); err != nil {
		s.db.Close()
		return nil, err
	}
	return s, nil
}

// MaxConns is the default bound on the connections a Store opens: one writer
// at a time, with room for Views and a lease renewal beside it. A location's
// pool_max_conns replaces it.
const MaxConns = 8

func (s *Store) Close() error { return s.db.Close() }

// Schema is the PostgreSQL schema the store keeps its tables in.
func (s *Store) Schema() string { return s.loc.schema }

func (s *Store) SchemaVersion() uint32 { return SchemaVersion }

// Stored is the versions the state is stored at.
func (s *Store) Stored(ctx context.Context) (storage.StoredVersion, error) {
	return storedVersions(ctx, s.db)
}

// queryRower is a database, a connection or a transaction.
type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// querier runs a transaction's statements: a *sql.Tx, or the *sql.Conn a
// write transaction runs on (run).
type querier interface {
	queryRower
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// storedVersions reads the versions recorded in the metadata table. State
// without a record_format entry is format 1.
func storedVersions(ctx context.Context, q queryRower) (storage.StoredVersion, error) {
	var schema string
	var records sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT (SELECT value FROM metadata WHERE key='schema_version'), (SELECT value FROM metadata WHERE key='record_format')`).Scan(&schema, &records); err != nil {
		return storage.StoredVersion{}, fmt.Errorf("postgres: invalid schema metadata: %w", mapError(err))
	}
	v := storage.StoredVersion{Records: 1}
	n, err := strconv.ParseUint(schema, 10, 32)
	if err != nil || n == 0 {
		return v, fmt.Errorf("postgres: invalid schema version %q", schema)
	}
	v.Schema = uint32(n)
	if records.Valid {
		if n, err = strconv.ParseUint(records.String, 10, 32); err != nil || n == 0 {
			return v, fmt.Errorf("postgres: invalid record format %q", records.String)
		}
		v.Records = uint32(n)
	}
	return v, nil
}

// refuseNewer refuses state stored at versions this binary doesn't write,
// and a schema it doesn't know.
func refuseNewer(v storage.StoredVersion) error {
	switch {
	case v.Schema > SchemaVersion:
		return fmt.Errorf("postgres: %w (schema %d; this binary supports %d): use a matching newer binary", storage.ErrSchemaNewer, v.Schema, SchemaVersion)
	case v.Schema != SchemaVersion:
		return fmt.Errorf("postgres: unknown schema version %d", v.Schema)
	case v.Records > RecordFormat:
		return fmt.Errorf("postgres: %w (format %d; this binary writes %d) and would lose the fields it doesn't know: run the newer binary, or restore the bundle taken before the upgrade with open-conduit backup restore", storage.ErrRecordsNewer, v.Records, RecordFormat)
	}
	return nil
}

// migrateKey is the advisory lock every change to a schema's objects takes,
// so two processes opening or restoring one schema together do it once.
func migrateKey(schema string) string { return "open-conduit:" + schema }

// priorKey is the advisory lock a Prior holds while it preserves the state,
// which Open must not raise meanwhile.
func priorKey(schema string) string { return "open-conduit-prior:" + schema }

// presence is what a schema holds.
type presence int

const (
	absent  presence = iota // no schema, or an empty one
	ours                    // Open Conduit's metadata
	foreign                 // tables, none of them ours
)

func examine(ctx context.Context, q queryRower, schema string) (presence, error) {
	var tables, meta int
	if err := q.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE tablename='metadata') FROM pg_tables WHERE schemaname=$1`, schema).Scan(&tables, &meta); err != nil {
		return absent, mapError(err)
	}
	switch {
	case meta > 0:
		return ours, nil
	case tables > 0:
		return foreign, nil
	}
	return absent, nil
}

func refuseForeign(l location) error {
	return fmt.Errorf("postgres: %s holds tables but no Open Conduit metadata; refusing to share it: %w", l.described, storage.ErrInvalid)
}

// checkServer refuses a server too old for the store, or a session whose
// schema or idle limit isn't the one the store gave it as it connected: a
// service or options overriding the schema, or a pooler that dropped the
// startup parameters (PgBouncer's ignore_startup_parameters).
func checkServer(ctx context.Context, q queryRower, l location) error {
	var version int
	var path, idle string
	if err := q.QueryRowContext(ctx, `SELECT current_setting('server_version_num')::int, current_setting('search_path'), (SELECT setting FROM pg_settings WHERE name='idle_in_transaction_session_timeout')`).Scan(&version, &path, &idle); err != nil {
		return mapError(err)
	}
	if version < minServerVersion {
		return fmt.Errorf("postgres: the server is version %d; the store needs PostgreSQL 13 or later: %w", version, storage.ErrInvalid)
	}
	if path != l.schema {
		return fmt.Errorf("postgres: the session's search_path is %q, not the location's %q (a pooler that drops startup parameters can't carry the store's sessions; connect to the server directly): %w", path, l.schema, storage.ErrInvalid)
	}
	if want := strconv.FormatInt(idleTimeout.Milliseconds(), 10); idle != want {
		return fmt.Errorf("postgres: the session's idle_in_transaction_session_timeout is %sms, not the %sms the store connects with (a pooler that drops startup parameters can't carry the store's sessions; connect to the server directly): %w", idle, want, storage.ErrInvalid)
	}
	return nil
}

// checkSessions refuses a pooler that hands one server session to several
// connections, or several sessions to one, as transaction and statement
// pooling do (PgBouncer, RDS Proxy unpinned, Supavisor, PgCat). The store
// keeps state in its sessions: the schema and idle limit it connects with,
// and the session advisory lock that holds state an older binary left while
// it is preserved (OpenPrior). Under such a pooler those would land on
// whichever session served a statement, so the store could read and write
// another schema's tables. It asks the server which session answers: two
// connections open at once must be two sessions, and a connection asked
// again must still be the same one. A transaction pooler gives a free
// session to the next statement, so the second connection is handed the
// session the first has just let go of.
func checkSessions(ctx context.Context, db *sql.DB, l location) error {
	first, err := db.Conn(ctx)
	if err != nil {
		return mapError(err)
	}
	defer first.Close()
	second, err := db.Conn(ctx)
	if err != nil {
		return mapError(err)
	}
	// Discarded, not pooled: Open needs only the one connection, and the
	// second would otherwise sit idle until connIdle.
	defer func() {
		_ = second.Raw(func(any) error { return driver.ErrBadConn })
		_ = second.Close()
	}()
	pid := func(c *sql.Conn) (int64, error) {
		var p int64
		err := c.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&p)
		return p, mapError(err)
	}
	var a, b, again int64
	if a, err = pid(first); err != nil {
		return err
	}
	if b, err = pid(second); err != nil {
		return err
	}
	if again, err = pid(first); err != nil {
		return err
	}
	if a == b || a != again {
		return fmt.Errorf("postgres: %s is reached through a pooler that shares server sessions between connections (transaction or statement pooling), which can't carry the store's sessions: connect to the server directly, or through session pooling: %w", l.described, storage.ErrInvalid)
	}
	return nil
}

// migrate creates the schema's objects, or checks the versions of those
// already there and brings them up to date. It runs under the schema's
// advisory lock, in a read committed transaction, so two processes opening
// one new schema together create it once: the second waits for the first,
// and its next statement sees what the first made. Every check that can
// refuse runs before anything is written.
func (s *Store) migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return mapError(err)
	}
	defer tx.Rollback()
	if err = checkServer(ctx, tx, s.loc); err != nil {
		return err
	}
	if err = bounded(ctx, tx); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", migrateKey(s.loc.schema)); err != nil {
		return mapError(err)
	}
	var free bool
	if err = tx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock_shared(hashtextextended($1, 0))", priorKey(s.loc.schema)).Scan(&free); err != nil {
		return mapError(err)
	}
	if !free {
		return fmt.Errorf("postgres: %s is being preserved before an upgrade: %w", s.loc.described, storage.ErrInUse)
	}
	switch p, err := examine(ctx, tx, s.loc.schema); {
	case err != nil:
		return err
	case p == foreign:
		return refuseForeign(s.loc)
	case p == absent:
		if err = create(ctx, tx, s.loc.schema); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO metadata(key,value) VALUES('schema_version',$1),('record_format',$2)", strconv.FormatUint(uint64(SchemaVersion), 10), strconv.FormatUint(uint64(RecordFormat), 10)); err != nil {
			return mapError(err)
		}
		return mapError(tx.Commit())
	}
	stored, err := storedVersions(ctx, tx)
	if err != nil {
		return err
	}
	if err = refuseNewer(stored); err != nil {
		return err
	}
	missing, err := missingDerived(ctx, tx, s.loc.schema)
	if err != nil {
		return err
	}
	if stored.Records >= RecordFormat && len(missing) == 0 {
		// Up to date: nothing is written.
		return nil
	}
	if err = raise(ctx, tx, s.loc.schema, stored, missing); err != nil {
		return err
	}
	return mapError(tx.Commit())
}

// ensureSchema creates schema only when it is absent. PostgreSQL checks the
// database's CREATE privilege before it looks for the schema, so even
// CREATE SCHEMA IF NOT EXISTS fails for a role without it; asking first lets
// an operator pre-create the schema and grant the role only USAGE and CREATE
// on it, nothing on the database.
func ensureSchema(ctx context.Context, tx *sql.Tx, schema string) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname=$1)", schema).Scan(&exists); err != nil {
		return mapError(err)
	}
	if exists {
		return nil
	}
	// Quoted, so a name that is also a keyword is still a name; the names
	// parseLocation admits are already lower case.
	if _, err := tx.ExecContext(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		return fmt.Errorf("postgres: creating schema %s: %w", schema, mapError(err))
	}
	return nil
}

// create makes the schema, if it is absent, and every object in it.
func create(ctx context.Context, tx *sql.Tx, schema string) error {
	if err := ensureSchema(ctx, tx, schema); err != nil {
		return err
	}
	statements := append([]string{}, schemaStatements...)
	for _, d := range derived {
		statements = append(statements, d.statements...)
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("postgres: creating the schema: %w", mapError(err))
		}
	}
	return nil
}

// raise brings older state, at the versions stored, up to date in tx: it
// takes the writer lock, so no write is in flight, admits the change (no live
// holder; an expired one's tenure ends), creates the derived objects missing,
// fills the attempts' columns where no write has kept them and raises the
// record format. The caller holds the schema's advisory lock and commits.
func raise(ctx context.Context, tx *sql.Tx, schema string, stored storage.StoredVersion, missing []derivedObject) error {
	if _, err := tx.ExecContext(ctx, "LOCK TABLE writer IN EXCLUSIVE MODE"); err != nil {
		return mapError(err)
	}
	if err := admitUpgrade(ctx, tx, schema); err != nil {
		return err
	}
	fill := stored.Records < executionColumnsFormat
	for _, d := range missing {
		for _, statement := range d.statements {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("postgres: adding %s: %w", d.name, mapError(err))
			}
		}
		fill = fill || d.name == executionsCreated.name
	}
	if fill {
		if err := fillExecutions(ctx, tx); err != nil {
			return fmt.Errorf("postgres: filling the attempts' columns: %w", err)
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES('record_format',$1)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value WHERE metadata.value::bigint < excluded.value::bigint`, strconv.FormatUint(uint64(RecordFormat), 10))
	return mapError(err)
}

// admitUpgrade is the check an upgrade makes under the writer lock. A live
// holder refuses it, judged by the server's clock. A holder past its expiry
// may still renew, so its tenure ends here and it can't come back to write
// over the upgrade; its owner and epoch stay, so the same owner can still
// adopt its attempts. State from before the lease has no holder.
func admitUpgrade(ctx context.Context, tx *sql.Tx, schema string) error {
	var leased bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_tables WHERE schemaname=$1 AND tablename='instance_lease')`, schema).Scan(&leased); err != nil || !leased {
		return mapError(err)
	}
	var live sql.NullBool
	switch err := tx.QueryRowContext(ctx, `SELECT expires_at > clock_timestamp() FROM instance_lease WHERE id=1`).Scan(&live); {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return mapError(err)
	case !live.Valid:
		return nil
	case live.Bool:
		return fmt.Errorf("postgres: not upgrading the state under a live instance: %w", storage.ErrInstanceHeld)
	}
	_, err := tx.ExecContext(ctx, `UPDATE instance_lease SET expires_at=NULL WHERE id=1`)
	return mapError(err)
}

// derivedObject is an object Open adds to state that lacks it, under the
// same rule as a format raise: only with no live holder, because what it
// adds can change what every later write does. An existing object is never
// replaced, so a changed definition needs a new name.
type derivedObject struct {
	name       string
	statements []string
}

// missingDerived is the derived objects the schema lacks.
func missingDerived(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, schema string) ([]derivedObject, error) {
	rows, err := q.QueryContext(ctx, `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1`, schema)
	if err != nil {
		return nil, mapError(err)
	}
	present := map[string]bool{}
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			rows.Close()
			return nil, mapError(err)
		}
		present[name] = true
	}
	err = rows.Err()
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, mapError(err)
	}
	var missing []derivedObject
	for _, d := range derived {
		if !present[d.name] {
			missing = append(missing, d)
		}
	}
	return missing, nil
}

// textC is the type of every text column: the "C" collation compares and
// orders bytes, as SQLite's BINARY and Go's string comparison do, whatever
// the database's default collation.
const textC = `TEXT COLLATE "C"`

// schemaStatements create the tables of version 1. Records are the JSON of
// the domain types, kept as bytes (BYTEA) exactly as encoding/json wrote
// them, as the SQLite backend keeps them. What the reads select, order and
// index by is kept beside each record in its own columns, written with it,
// rather than extracted from the JSON. The indexes and the instance lease
// are derived objects (derived), which Open adds to state that lacks them.
var schemaStatements = []string{
	`CREATE TABLE metadata (key ` + textC + ` PRIMARY KEY, value TEXT NOT NULL)`,
	// writer is never read or written: every Transact locks it (EXCLUSIVE,
	// which plain reads don't conflict with) before its first query, so
	// writers commit one at a time, in the order they took it.
	`CREATE TABLE writer (id INTEGER PRIMARY KEY)`,
	// event_sequence numbers Events within the transaction that accepts
	// them, so a sequence becomes visible only with its Event, and only
	// after every lower one (storage.Tx's Sequences). It never goes back:
	// retiring the newest Event leaves it as it is.
	`CREATE TABLE event_sequence (id INTEGER PRIMARY KEY CHECK(id=1), last BIGINT NOT NULL CHECK(last>=0))`,
	`INSERT INTO event_sequence VALUES (1,0)`,
	`CREATE TABLE scopes (id ` + textC + ` PRIMARY KEY, parent_id ` + textC + ` REFERENCES scopes(id), record BYTEA NOT NULL)`,
	`CREATE TABLE works (id ` + textC + ` PRIMARY KEY, scope_id ` + textC + ` NOT NULL REFERENCES scopes(id), parent_id ` + textC + ` REFERENCES works(id), ` +
		`state ` + textC + ` NOT NULL, kind ` + textC + ` NOT NULL, source ` + textC + ` NOT NULL, executor ` + textC + ` NOT NULL, ` +
		`created_at BIGINT NOT NULL, updated_at BIGINT NOT NULL, record BYTEA NOT NULL)`,
	`CREATE TABLE correlations (source ` + textC + ` NOT NULL, external_id ` + textC + ` NOT NULL, work_id ` + textC + ` NOT NULL REFERENCES works(id), PRIMARY KEY(source,external_id))`,
	// key_source and key_id are NULL for an Event without a correlation key.
	`CREATE TABLE events (sequence BIGINT PRIMARY KEY CHECK(sequence>0), id ` + textC + ` NOT NULL UNIQUE, source ` + textC + ` NOT NULL, delivery_id ` + textC + ` NOT NULL, ` +
		`type ` + textC + ` NOT NULL, work_id ` + textC + ` NOT NULL, execution_id ` + textC + ` NOT NULL, key_source ` + textC + `, key_id ` + textC + `, ` +
		`routed BOOLEAN NOT NULL, routed_work_id ` + textC + ` NOT NULL, scope_id ` + textC + ` NOT NULL, record BYTEA NOT NULL, UNIQUE(source,delivery_id))`,
	// event_tombstones holds what RetireEvent leaves of an Event.
	`CREATE TABLE event_tombstones (id ` + textC + ` PRIMARY KEY, source ` + textC + ` NOT NULL, delivery_id ` + textC + ` NOT NULL, sequence BIGINT NOT NULL UNIQUE, record BYTEA NOT NULL, UNIQUE(source,delivery_id))`,
	`CREATE TABLE executions (id ` + textC + ` PRIMARY KEY, work_id ` + textC + ` NOT NULL REFERENCES works(id), attempt BIGINT NOT NULL CHECK(attempt>0), active BOOLEAN NOT NULL, record BYTEA NOT NULL, UNIQUE(work_id,attempt))`,
	// one_active_attempt is an invariant, not an access path, so it is part
	// of the tables rather than derived.
	`CREATE UNIQUE INDEX one_active_attempt ON executions(work_id) WHERE active`,
	// execution_artifacts is ReferencedArtifacts' and ArtifactHolders'
	// reverse lookup: the refs each attempt's record holds, latest or earlier.
	`CREATE TABLE execution_artifacts (artifact_id ` + textC + ` NOT NULL, execution_id ` + textC + ` NOT NULL REFERENCES executions(id), PRIMARY KEY(artifact_id,execution_id))`,
	`CREATE TABLE timer_versions (id ` + textC + ` PRIMARY KEY, revision BIGINT NOT NULL CHECK(revision>0))`,
	`CREATE TABLE timers (id ` + textC + ` PRIMARY KEY REFERENCES timer_versions(id), record BYTEA NOT NULL)`,
	`CREATE TABLE waits (id ` + textC + ` PRIMARY KEY, work_id ` + textC + ` NOT NULL REFERENCES works(id), execution_id ` + textC + ` NOT NULL REFERENCES executions(id), active BOOLEAN NOT NULL, record BYTEA NOT NULL)`,
	// KV keys are bytes, so a prefix and the order are bytes, never a
	// collation's.
	`CREATE TABLE kv (namespace ` + textC + ` NOT NULL CHECK(length(namespace)>0), key BYTEA NOT NULL CHECK(length(key)>0), value BYTEA NOT NULL, PRIMARY KEY(namespace,key))`,
	// audit numbers its records max+1 under the writer lock, so the ledger
	// has no gaps.
	`CREATE TABLE audit (sequence BIGINT PRIMARY KEY CHECK(sequence>0), record BYTEA NOT NULL)`,
}

// derived are the objects Open adds to state that lacks them.
var derived = []derivedObject{
	// instance_lease holds the instance lease in one row. A NULL expiry
	// means no instance holds the state; owner and epoch stay as the last
	// holder's, so the next acquisition advances the epoch and knows whose
	// attempts it inherits. Expiry is the server's time.
	{"instance_lease", []string{`CREATE TABLE IF NOT EXISTS instance_lease (id INTEGER PRIMARY KEY CHECK(id=1), owner ` + textC + ` NOT NULL CHECK(length(owner)>0), epoch BIGINT NOT NULL CHECK(epoch>0), expires_at TIMESTAMPTZ)`}},
	index("works_live", `works(id) WHERE `+liveWork),
	index("works_created", `works(created_at, id)`),
	index("works_updated", `works(updated_at, id)`),
	index("works_state_created", `works(state, created_at, id)`),
	index("works_state_updated", `works(state, updated_at, id)`),
	index("works_executor_created", `works(executor, state, created_at, id)`),
	index("works_executor_updated", `works(executor, state, updated_at, id)`),
	index("works_scope", `works(scope_id, state)`),
	index("works_source", `works(source, state)`),
	index("works_parent", `works(parent_id)`),
	index("correlation_work", `correlations(work_id)`),
	index("events_unrouted", `events(sequence) WHERE NOT routed`),
	index("events_work", `events(work_id, sequence)`),
	index("events_routed_work", `events(routed_work_id, sequence)`),
	index("events_scope", `events(scope_id, sequence)`),
	index("events_type", `events(type, sequence)`),
	index("events_key", `events(key_source, key_id, sequence)`),
	index("events_unrouted_work", `events(work_id, sequence) WHERE NOT routed`),
	index("events_unrouted_execution", `events(execution_id, sequence) WHERE NOT routed`),
	index("events_unrouted_key", `events(key_source, key_id, sequence) WHERE NOT routed`),
	index("events_unrouted_type", `events(type, sequence) WHERE NOT routed`),
	index("executions_live", `executions(id) WHERE active`),
	executionsCreated,
	index("executions_state_created", `executions(state, created_at, id)`),
	index("executions_scope_created", `executions(scope_id, created_at, id)`),
	index("executions_scope_state_created", `executions(scope_id, state, created_at, id)`),
	index("executions_scope_id", `executions(scope_id, id)`),
	index("executions_work_created", `executions(work_id, created_at, id)`),
	index("executions_work_state_created", `executions(work_id, state, created_at, id)`),
	index("executions_work_id", `executions(work_id, id)`),
	index("execution_artifacts_execution", `execution_artifacts(execution_id)`),
	index("waits_work", `waits(work_id, id)`),
	index("waits_active", `waits(id) WHERE active`),
}

func index(name, on string) derivedObject {
	return derivedObject{name, []string{"CREATE INDEX IF NOT EXISTS " + name + " ON " + on}}
}

// liveWork selects Work not yet finished.
const liveWork = "state NOT IN ('completed','failed','cancelled')"

// SerialWriters reports that a Store admits one writer at a time: every
// Transact locks the writer table before it reads, which the shared storage
// suite asks (conformance.WriterAdmission).
func (s *Store) SerialWriters() bool { return true }

// Transact runs fn in one SERIALIZABLE transaction that holds the writer
// lock. The lock is taken before the transaction's first query, which is
// when PostgreSQL takes its snapshot, so the transaction reads everything
// committed before it began to write. Writers therefore commit one at a
// time and never abort one another; SERIALIZABLE stays as the guarantee
// should anything ever write outside that lock. A serialization failure or
// deadlock, or a lock not had within lockTimeout, aborts with
// storage.ErrTransient. The caller's context is checked between statements
// and before COMMIT, and cancels a statement in flight; COMMIT itself runs
// to its end, so a commit is never reported as anything but what it was.
//
// Under the writer lock, before fn runs, the guard's instance reference is
// compared with the recorded holder (storage.InstanceLeaser): a stale one,
// or none while a holder is recorded, is storage.ErrInstanceFenced.
func (s *Store) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	if fn == nil || !storage.ValidGuard(g) {
		return storage.ErrInvalid
	}
	return s.run(ctx, g, true, func(t *transaction) error { return fn(storage.CheckText(storage.HoldsValidText(t))) })
}

// run is Transact, with the instance check made only when fenced: the lease's
// own transactions manage the lease themselves.
//
// Each statement is a round trip to the server, and the writer lock is held
// across every one from the LOCK to the COMMIT, so a write transaction's
// cost on PostgreSQL is its round trips, where SQLite's are calls in the
// process (#1033). Two things keep that cost to what the transaction's own
// statements need:
//
//   - This process's writers queue for the writer lock here (writers)
//     before they take a connection, so only one at a time holds a
//     connection while it waits on the server's lock. The rest of the pool
//     stays free for Views and for the instance lease's renewal, which a
//     queue of writers on the server would otherwise hold off until the
//     lease ran out. The server's lock still orders this process's writer
//     against another host's.
//   - BEGIN, the lock timeout, the LOCK and the instance check go to the
//     server as one query (opening), one round trip in place of four.
func (s *Store) run(ctx context.Context, g storage.Guard, fenced bool, fn func(*transaction) error) error {
	if g.Now.IsZero() {
		return storage.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The report is deferred first so it runs last, once the transaction
	// has ended and its connection is back in the pool: a slow observer
	// never lengthens the hold it reports.
	var (
		asked, began     time.Time
		held, committing time.Duration
		committed        bool
		t                = &transaction{}
	)
	if timing := s.timing.Load(); timing != nil {
		asked = time.Now()
		name := storage.TransactionName(ctx)
		defer func() {
			if began.IsZero() {
				// It never got the writer: the longest waits end here.
				(*timing)(storage.TransactionTiming{Name: name, Wait: time.Since(asked)})
				return
			}
			(*timing)(storage.TransactionTiming{Name: name, Wait: began.Sub(asked), Hold: held, Commit: committing, Statements: t.statements, Rows: t.rows, Began: true, Committed: committed})
		}()
	}
	release, left, err := s.writers.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	work := context.WithoutCancel(ctx)
	conn, err := s.db.Conn(work)
	if err != nil {
		return mapError(err)
	}
	defer func() {
		if !committed {
			_ = rollback(work, conn)
		}
		if !began.IsZero() {
			held = time.Since(began)
		}
		_ = conn.Close()
	}()
	r, found, err := begin(ctx, conn, left)
	if err != nil {
		return mapError(err)
	}
	if !asked.IsZero() {
		began = time.Now()
	}
	*t = transaction{tx: conn, ctx: ctx, now: g.Now, live: true, keepLookups: s.keepLookups, noLookups: s.noLookups}
	defer func() { t.live = false }()
	if fenced {
		if err = authorizeInstance(r, found, g.Instance); err != nil {
			return err
		}
	}
	if g.Lease != nil {
		if err = t.authorize(*g.Lease); err != nil {
			return err
		}
	}
	if err = fn(t); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if t.failed != nil {
		// A statement failed and the callback carried on: PostgreSQL has
		// aborted the transaction, so nothing can commit.
		return t.failed
	}
	commitAt := time.Now()
	err = commit(work, conn)
	committing = time.Since(commitAt)
	if err != nil {
		return mapError(err)
	}
	committed = true
	// The lease's own transactions change who may write, not the state.
	if fenced && t.wrote {
		s.commits.Committed()
	}
	return nil
}

// writerQueue admits this process's writers one at a time, in the order
// they ask and background work last (storage.WriterQueue), ahead of the server's
// writer lock. Its zero value is ready.
type writerQueue struct {
	turns storage.WriterQueue
	// off lets every writer straight through to the server's lock, for
	// the tests' controls.
	off bool
}

// acquire waits for the writer's turn and returns how much of lockTimeout,
// counted from asking, is left for the server's lock: the queue and the
// lock share one bound, so a writer has the lock or storage.ErrTransient
// within lockTimeout of asking, as it would waiting on the server alone.
//
// The queue only spares connections; the server's lock is what keeps
// writers apart. So a writer that has waited here as long as the server
// lets a session sit idle in its transaction (idleTimeout), when that comes
// first, goes on to the server's lock without its turn: a writer ahead of
// it still running its callback that long, stalled on something outside
// the store, has lost its session, and the server has let its lock go.
// release ends the turn, if it was had.
func (q *writerQueue) acquire(ctx context.Context) (release func(), left time.Duration, err error) {
	asked := time.Now()
	if q.off {
		return func() {}, lockTimeout, nil
	}
	mine := q.turns.Ask(ctx)
	select {
	case <-mine.Ready():
		return mine.End, lockTimeout, nil
	default:
	}
	defer func() {
		if err != nil {
			mine.End()
		}
	}()
	deadline := time.NewTimer(lockTimeout)
	defer deadline.Stop()
	bypass := time.NewTimer(idleTimeout)
	defer bypass.Stop()
	select {
	case <-mine.Ready():
		if left = lockTimeout - time.Since(asked); left <= 0 {
			return nil, 0, queueTimedOut()
		}
		return mine.End, left, nil
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	case <-deadline.C:
		return nil, 0, queueTimedOut()
	case <-bypass.C:
		if left = lockTimeout - time.Since(asked); left <= 0 {
			return nil, 0, queueTimedOut()
		}
		mine.End()
		return func() {}, left, nil
	}
}

func queueTimedOut() error {
	return fmt.Errorf("%w: the writer lock not had within %s", storage.ErrTransient, lockTimeout)
}

// opening begins a write transaction, bounds its wait for the writer lock
// to what is left of lockTimeout, takes the lock and reads the instance
// lease, in one query: PostgreSQL runs a simple query's statements in order
// and stops at the first that fails. The lock is taken before the
// transaction's first read, which is when its snapshot is taken
// (Transact).
func opening(left time.Duration) string {
	// Zero would be no limit at all.
	ms := max(left.Milliseconds(), 1)
	return fmt.Sprintf(`BEGIN ISOLATION LEVEL SERIALIZABLE; SET LOCAL lock_timeout = %d; LOCK TABLE writer IN EXCLUSIVE MODE; %s`, ms, instanceQuery)
}

// begin runs opening on conn and returns the instance lease's row, which is
// absent before an instance first takes the lease.
func begin(ctx context.Context, conn *sql.Conn, left time.Duration) (r instanceRow, found bool, err error) {
	err = conn.Raw(func(dc any) error {
		results, err := pgConn(dc).Exec(ctx, opening(left)).ReadAll()
		if err != nil {
			return err
		}
		rows := results[len(results)-1].Rows
		if len(rows) == 0 {
			return nil
		}
		found = true
		r, err = instanceText(rows[0])
		return err
	})
	return r, found, err
}

// commit ends the transaction on conn. A COMMIT the server answers with
// ROLLBACK, because the transaction had failed, committed nothing.
func commit(ctx context.Context, conn *sql.Conn) error {
	return conn.Raw(func(dc any) error {
		results, err := pgConn(dc).Exec(ctx, "COMMIT").ReadAll()
		if err != nil {
			return err
		}
		if len(results) == 1 && results[0].CommandTag.String() == "ROLLBACK" {
			return pgx.ErrTxCommitRollback
		}
		return nil
	})
}

// rollback ends the transaction on conn, if one is open. A connection left
// in a transaction, because the rollback failed, is discarded rather than
// returned to the pool.
func rollback(ctx context.Context, conn *sql.Conn) error {
	return conn.Raw(func(dc any) error {
		c := pgConn(dc)
		if c.TxStatus() != 'I' && !c.IsClosed() {
			_, _ = c.Exec(ctx, "ROLLBACK").ReadAll()
		}
		if c.IsClosed() || c.TxStatus() != 'I' {
			return driver.ErrBadConn
		}
		return nil
	})
}

func pgConn(dc any) *pgconn.PgConn { return dc.(*stdlib.Conn).Conn().PgConn() }

// View runs fn in a REPEATABLE READ, READ ONLY transaction: one snapshot of
// committed state, taken at its first query. It takes no lock a writer
// takes, so it waits for no writer and no writer waits for it, and since
// writers commit one at a time every snapshot is a state they committed.
func (s *Store) View(ctx context.Context, fn func(storage.Tx) error) error {
	if fn == nil {
		return storage.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(context.WithoutCancel(ctx), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return mapError(err)
	}
	defer tx.Rollback()
	t := &transaction{tx: tx, ctx: ctx, now: time.Now(), live: true}
	defer func() { t.live = false }()
	return fn(storage.ReadOnly(storage.CheckText(storage.HoldsValidText(t))))
}

type transaction struct {
	tx   querier
	ctx  context.Context
	now  time.Time
	live bool
	// failed is the first error a statement returned. PostgreSQL aborts the
	// transaction on it, so every later statement fails, and so does the
	// commit, with this error.
	failed error
	// workStamp is the UpdatedAt this transaction gives the Work it writes
	// (workStampInTx), once the first write has found it.
	workStamp time.Time
	// wrote is whether a statement that may write has run.
	wrote bool
	// statements and rows are what the transaction has run and the rows
	// those returned or changed, for its timing.
	statements, rows int64
	// looked holds the transaction's lookups, each until a statement
	// writes a table it read (lookup).
	looked map[string]looked
	// keepLookups and noLookups are the store's (Store.keepLookups), and an
	// import keeps none (importing).
	keepLookups, noLookups bool
}

// mayWrite reports whether a statement can change the state. Anything it
// can't rule out counts, since a write missed would leave a reader of
// storage.CommitNotifier waiting through a change. A table lock writes
// nothing.
func mayWrite(query string) bool {
	q := strings.TrimLeft(query, " \t\r\n(")
	word := q
	if i := strings.IndexAny(q, " \t\r\n("); i >= 0 {
		word = q[:i]
	}
	switch strings.ToUpper(word) {
	case "SELECT":
		return false
	case "SAVEPOINT", "RELEASE", "SET", "LOCK", "SHOW":
		return false
	}
	return true
}

// noteWrite records that query may write, and forgets the lookups (lookup)
// it may have changed: those reading a table it writes, and those whose
// tables, or the statement's, aren't plain from their text.
func (t *transaction) noteWrite(query string) {
	if !mayWrite(query) {
		return
	}
	t.wrote = true
	if len(t.looked) == 0 || t.keepLookups {
		return
	}
	written := tablesWritten(query)
	if written == nil {
		t.looked = nil
		return
	}
	for key, l := range t.looked {
		if l.tables == nil || slices.ContainsFunc(l.tables, func(table string) bool { return slices.Contains(written, table) }) {
			delete(t.looked, key)
		}
	}
}

var (
	// writes finds the tables a statement inserts into, updates or deletes
	// from, its common table expressions' included. No table has a trigger
	// or a cascading foreign key, so those are the only tables it changes.
	writes = regexp.MustCompile(`(?i)\b(?:INSERT\s+INTO|UPDATE|DELETE\s+FROM)\s+(?:ONLY\s+)?([a-z0-9_."]+)`)
	// upsert is an INSERT's ON CONFLICT ... DO UPDATE, which writes the
	// table the INSERT names and no other.
	upsert = regexp.MustCompile(`(?i)\bDO\s+UPDATE\b`)
	// reads finds the tables a lookup reads.
	reads = regexp.MustCompile(`(?i)\b(?:FROM|JOIN)\s+(?:ONLY\s+)?([a-z0-9_."(]+)`)
	// created finds the tables the schema creates.
	created = regexp.MustCompile(`(?i)\bCREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([a-z0-9_]+)`)
	// tables is every table in the schema.
	tables = func() map[string]bool {
		all := map[string]bool{}
		statements := slices.Clone(schemaStatements)
		for _, d := range derived {
			statements = append(statements, d.statements...)
		}
		for _, q := range statements {
			for _, m := range created.FindAllStringSubmatch(q, -1) {
				all[strings.ToLower(m[1])] = true
			}
		}
		return all
	}()
	// parsed holds each statement's tables, found once.
	parsed sync.Map
)

// known is names, lower-cased, when every one is a table of the schema, and
// otherwise nil, which forgets or keeps nothing by its tables (noteWrite).
// A name a pattern took wrongly, such as one qualified by a schema or
// quoted, is never a table here, so it can only make the cache forget more.
func known(names [][]string) []string {
	if len(names) == 0 {
		return nil
	}
	var out []string
	for _, m := range names {
		name := strings.ToLower(m[1])
		if !tables[name] {
			return nil
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// tablesWritten is the tables query writes, or nil when that isn't plain
// from its text.
func tablesWritten(query string) []string {
	if v, ok := parsed.Load("w" + query); ok {
		return v.([]string)
	}
	var written []string
	word := ""
	if f := strings.Fields(query); len(f) > 0 {
		word = strings.ToUpper(f[0])
	}
	if word == "INSERT" || word == "UPDATE" || word == "DELETE" || word == "WITH" {
		written = known(writes.FindAllStringSubmatch(upsert.ReplaceAllString(query, ""), -1))
	}
	parsed.Store("w"+query, written)
	return written
}

// tablesRead is the tables a lookup's query reads, or nil when that isn't
// plain from its text.
func tablesRead(query string) []string {
	if v, ok := parsed.Load("r" + query); ok {
		return v.([]string)
	}
	read := known(reads.FindAllStringSubmatch(query, -1))
	parsed.Store("r"+query, read)
	return read
}

// usable reports why no more statements may run in the transaction, if any.
func (t *transaction) usable() error {
	if !t.live {
		return storage.ErrInvalid
	}
	if t.failed != nil {
		return t.failed
	}
	return t.ctx.Err()
}

// fail records err, mapped, as the transaction's failure when the server
// reported it or the connection failed (anything but no row), and returns
// it.
func (t *transaction) fail(err error) error {
	if err == nil {
		return nil
	}
	mapped := mapError(err)
	if !errors.Is(err, sql.ErrNoRows) && t.failed == nil {
		t.failed = mapped
	}
	return mapped
}

// savepoint runs fn so that, when it fails, everything it did is undone and
// the transaction can go on: a server error inside it no longer aborts the
// whole transaction.
func (t *transaction) savepoint(name string, fn func() error) error {
	if _, err := t.exec("SAVEPOINT " + name); err != nil {
		return err
	}
	if err := fn(); err != nil {
		if t.live && t.ctx.Err() == nil {
			// What it wrote is undone, and lookups since may have seen it.
			t.looked = nil
			if _, rollbackErr := t.tx.ExecContext(t.ctx, "ROLLBACK TO SAVEPOINT "+name); rollbackErr == nil {
				t.failed = nil
			}
		}
		return err
	}
	_, err := t.exec("RELEASE SAVEPOINT " + name)
	return err
}

func (t *transaction) exec(query string, args ...any) (sql.Result, error) {
	if err := t.usable(); err != nil {
		return nil, err
	}
	t.noteWrite(query)
	r, err := t.tx.ExecContext(t.ctx, query, args...)
	t.ran(r, err)
	return r, t.fail(err)
}

// ran counts a write statement and the rows it changed.
func (t *transaction) ran(r sql.Result, err error) {
	t.statements++
	if err != nil {
		return
	}
	if n, e := r.RowsAffected(); e == nil {
		t.rows += n
	}
}

// remembered is what a lookup by a unique key of a row finds once the
// transaction has written that row: the column's value, or nil for no row.
type remembered struct {
	query string
	args  []any
	value []byte
}

// execRow runs query, a write of one row of one table, after which the
// lookups in row hold: each is a lookup by a unique key of that row, and
// together they are every such lookup the row answers. Where exec forgets
// every lookup of the table, execRow keeps the lookups by those keys of
// other rows, which the write can't have changed, and remembers what this
// row's now find, so the transaction's reads of a row it has read or
// written cost no further round trip (#1033, #1037). A write that isn't
// plainly of that one table, or an update that found no row, forgets as any
// write does.
func (t *transaction) execRow(query string, row []remembered, args ...any) error {
	if err := t.usable(); err != nil {
		return err
	}
	written := tablesWritten(query)
	if !mayWrite(query) || len(written) != 1 {
		_, err := t.exec(query, args...)
		return err
	}
	t.wrote = true
	byKey := func(k string) bool {
		return slices.ContainsFunc(row, func(r remembered) bool { return strings.HasPrefix(k, r.query+"\x00") })
	}
	forget := func(keep func(string) bool) {
		for k, l := range t.looked {
			if keep(k) {
				continue
			}
			if l.tables == nil || slices.Contains(l.tables, written[0]) {
				delete(t.looked, k)
			}
		}
	}
	if !t.keepLookups {
		forget(byKey)
	}
	result, err := t.tx.ExecContext(t.ctx, query, args...)
	t.ran(result, err)
	if err != nil {
		return t.fail(err)
	}
	if t.keepLookups || t.noLookups {
		return nil
	}
	if n, err := result.RowsAffected(); err != nil || n > 1 || n == 0 && slices.ContainsFunc(row, func(r remembered) bool { return r.value != nil }) {
		// Not the one row it was to write: nothing is known of the table.
		forget(func(string) bool { return false })
		return nil
	}
	if t.looked == nil {
		t.looked = map[string]looked{}
	}
	for _, r := range row {
		t.looked[lookupKey(r.query, r.args)] = looked{value: bytes.Clone(r.value), found: r.value != nil, tables: tablesRead(r.query)}
	}
	return nil
}

// execKV runs query, a write of the one KV entry ns and key, which then
// holds value (nil when the write deletes it): execRow, for Get's lookup.
func (t *transaction) execKV(query, ns, key string, value []byte, args ...any) error {
	return t.execRow(query, []remembered{{kvGet, []any{ns, []byte(key)}, value}}, args...)
}

type row struct {
	t   *transaction
	row *sql.Row
	err error
}

// Scan is sql.Row's, with the error mapped: no row is storage.ErrNotFound.
func (r row) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	return r.t.fail(r.row.Scan(dest...))
}

func (t *transaction) queryRow(query string, args ...any) row {
	if err := t.usable(); err != nil {
		return row{err: err}
	}
	t.noteWrite(query)
	t.statements++
	t.rows++
	return row{t: t, row: t.tx.QueryRowContext(t.ctx, query, args...)}
}

// each runs query and calls fn with every row it returns.
func (t *transaction) each(query string, args []any, fn func(*sql.Rows) error) error {
	if err := t.usable(); err != nil {
		return err
	}
	t.noteWrite(query)
	t.statements++
	rows, err := t.tx.QueryContext(t.ctx, query, args...)
	if err != nil {
		return t.fail(err)
	}
	defer rows.Close()
	for rows.Next() {
		t.rows++
		if err = fn(rows); err != nil {
			return err
		}
	}
	return t.fail(rows.Err())
}

func read[T any](t *transaction, query string, args ...any) (T, error) {
	var v T
	b, err := t.lookup(query, args...)
	if err != nil {
		return v, err
	}
	return decode[T](b)
}

// lookup is the one column of the row query finds by key, or
// storage.ErrNotFound. The transaction reads one snapshot under the writer
// lock (or a View's), so until it writes, the same lookup finds the same
// answer: it is read from the server once and kept (t.looked). Each is a
// round trip to the server, held under the writer lock, where SQLite's is a
// call in the process, and the runtime reads the same records again and
// again in a transaction: an attempt's lease is authorized from its
// Execution and Work before the renewal reads them itself (#1033). A
// statement that may write forgets those it may have changed (noteWrite).
// The bytes returned are the caller's own.
func (t *transaction) lookup(query string, args ...any) ([]byte, error) {
	if err := t.usable(); err != nil {
		return nil, err
	}
	if t.noLookups {
		var b []byte
		err := t.queryRow(query, args...).Scan(&b)
		return b, err
	}
	key := lookupKey(query, args)
	if r, ok := t.looked[key]; ok {
		if r.found {
			return bytes.Clone(r.value), nil
		}
		return nil, storage.ErrNotFound
	}
	var b []byte
	err := t.queryRow(query, args...).Scan(&b)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return nil, err
	}
	if t.looked == nil {
		t.looked = map[string]looked{}
	}
	t.looked[key] = looked{value: b, found: err == nil, tables: tablesRead(query)}
	if err != nil {
		return nil, err
	}
	return bytes.Clone(b), nil
}

// looked is a lookup's answer, the value or that there was no row, and the
// tables it read.
type looked struct {
	value  []byte
	found  bool
	tables []string
}

// lookupKey is the query and its arguments, each a string or bytes.
func lookupKey(query string, args []any) string {
	var k strings.Builder
	k.WriteString(query)
	for _, a := range args {
		k.WriteByte(0)
		switch v := a.(type) {
		case string:
			k.WriteByte('s')
			k.WriteString(strconv.Quote(v))
		case []byte:
			k.WriteByte('b')
			k.WriteString(strconv.Quote(string(v)))
		default:
			k.WriteString(fmt.Sprintf("%T:%v", v, v))
		}
	}
	return k.String()
}

func list[T any](t *transaction, query string, args ...any) ([]T, error) {
	out := []T{}
	err := t.each(query, args, func(rows *sql.Rows) error {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return err
		}
		v, err := decode[T](b)
		if err != nil {
			return err
		}
		out = append(out, v)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// strings reads one text column.
func (t *transaction) strings(query string, args ...any) ([]string, error) {
	out := []string{}
	err := t.each(query, args, func(rows *sql.Rows) error {
		var s string
		if err := rows.Scan(&s); err != nil {
			return err
		}
		out = append(out, s)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func decode[T any](b []byte) (T, error) {
	var v T
	err := json.Unmarshal(b, &v)
	normalize(&v)
	return v, err
}

func encode(v any) ([]byte, error) { return json.Marshal(v) }

func nullable(id domain.ID) any {
	if id == "" {
		return nil
	}
	return string(id)
}

// limitArg is a list read's limit as a LIMIT argument: NULL, no limit, for
// zero or less.
func limitArg(limit int) any {
	if limit <= 0 {
		return nil
	}
	return int64(limit)
}

// maxSequence is the largest sequence a BIGINT holds: a cursor past it
// selects nothing.
const maxSequence = math.MaxInt64

// bigint is a bound on a sequence as a BIGINT argument. One past maxSequence
// becomes it, since a plain conversion would make the bound negative.
func bigint(sequence uint64) int64 {
	if sequence > maxSequence {
		return maxSequence
	}
	return int64(sequence)
}

// SQLSTATEs the store maps onto the contract's errors.
const (
	serializationFailure = "40001"
	deadlockDetected     = "40P01"
	lockNotAvailable     = "55P03"
	tooManyConnections   = "53300"
	// protocolViolation is what PgBouncer answers a startup parameter it
	// doesn't carry with.
	protocolViolation = "08P01"
	// idleInTransactionTimeout is the server ending a session left idle in a
	// transaction past idleTimeout: it rolled the transaction back.
	idleInTransactionTimeout = "25P03"
	integrityClass           = "23"
	dataExceptionClass       = "22"
	// programLimitExceeded is a value too long for the index that holds it.
	programLimitExceeded = "54000"
)

func mapError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return storage.ErrNotFound
	}
	var e *pgconn.PgError
	if errors.As(err, &e) {
		switch {
		case e.Code == serializationFailure, e.Code == deadlockDetected, e.Code == lockNotAvailable, e.Code == tooManyConnections, e.Code == idleInTransactionTimeout:
			// The server aborted the transaction (a serialization failure,
			// a deadlock, or the writer lock not had in time) or refused the
			// connection it would have run on, so nothing it did committed,
			// a failed COMMIT included: a transient abort, not a clash over
			// records.
			return fmt.Errorf("%w: %s (SQLSTATE %s)", storage.ErrTransient, e.Message, e.Code)
		case e.Code == protocolViolation && strings.HasPrefix(e.Message, "unsupported startup parameter"):
			// A pooler between the store and the server refused the
			// settings every session is opened with.
			return fmt.Errorf("%w: a pooler refused the session settings the store connects with (%s); poolers that can't carry them are not supported: connect to the server directly", storage.ErrInvalid, e.Message)
		case len(e.Code) == 5 && e.Code[:2] == integrityClass:
			return fmt.Errorf("%w: database constraint: %s", storage.ErrConflict, e.Message)
		case len(e.Code) == 5 && e.Code[:2] == dataExceptionClass, e.Code == programLimitExceeded:
			// The server refused a value it can't store: the input is
			// invalid here, and nothing committed. Text with a NUL byte or
			// bytes that aren't UTF-8, and text over
			// storage.MaxTextBytes, never get this far from a write
			// (storage.CheckText); an import's records may.
			return fmt.Errorf("%w: the database can't store a value: %s (SQLSTATE %s)", storage.ErrInvalid, e.Message, e.Code)
		}
	}
	return err
}

func revision(exists bool, current, expected domain.Revision) error {
	if !exists && expected == 0 || exists && expected != 0 && current == expected {
		if expected >= math.MaxInt64 {
			return storage.ErrInvalid
		}
		return nil
	}
	return storage.ErrConflict
}

// encoding/json decodes a nil RawMessage encoded as JSON null into the literal
// bytes "null". Restore the absent-payload representation at the record boundary;
// present opaque payload JSON remains untouched.
func normalize(value any) {
	clean := func(p *domain.Payload) {
		if p.Schema == "" && string(p.Data) == "null" {
			p.Data = nil
		}
	}
	switch v := value.(type) {
	case *domain.AcceptedEvent:
		clean(&v.Event.Data)
	case *domain.Event:
		clean(&v.Data)
	case *domain.Work:
		clean(&v.Context)
	case *domain.Execution:
		if v.Outcome != nil {
			clean(&v.Outcome.Data)
		}
	case *domain.Timer:
		clean(&v.Event.Data)
	case *domain.Scope:
		clean(&v.Config)
		for i := range v.Bindings {
			clean(&v.Bindings[i].Config)
		}
		for i := range v.Routes {
			clean(&v.Routes[i].Config)
		}
	}
}
