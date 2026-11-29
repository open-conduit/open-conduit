// Package postgres implements serializable coordination storage on
// PostgreSQL, so state can live where more than one host can reach it.
//
// It is the storage contract's Store and Viewer only. The backend lifecycle
// (storage.Backend, storage.Database), the instance lease, the event archive
// and record-format upgrades are not here yet, and the backend is not
// registered, so storage.json cannot select it.
package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// SchemaVersion is the version of the tables this binary creates. Open
// records it in the metadata table under schema_version when it creates the
// schema, and refuses a schema whose recorded version is newer
// (storage.ErrSchemaNewer) or unknown. Upgrades from older versions come
// with the first change to the schema.
const SchemaVersion uint32 = 1

// lockTimeout bounds how long a write transaction waits for the writer lock
// another holds: SQLite's busy timeout. Past it the transaction aborts with
// storage.ErrTransient, having committed nothing.
const lockTimeout = 5 * time.Second

// Store is coordination storage in one PostgreSQL schema: the first schema
// on the DSN's search_path.
type Store struct {
	db     *sql.DB
	schema string
}

var (
	_ storage.Store  = (*Store)(nil)
	_ storage.Viewer = (*Store)(nil)
)

// Open connects to the database dsn names (a pgx connection string, URL or
// keyword/value), creates the schema in the first schema on its search_path
// if it holds none yet, and checks the version of one that does. It never
// resets or downgrades a schema, and refuses one that holds other tables but
// no Open Conduit metadata.
func Open(ctx context.Context, dsn string) (*Store, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	// Writers run one at a time under the writer lock, so more connections
	// than a few add no throughput: they would only hold server processes
	// on a server other hosts share, and past its max_connections a new
	// transaction would be refused. Callers beyond the bound queue in this
	// process under their own context instead.
	db.SetMaxOpenConns(MaxConns)
	db.SetMaxIdleConns(MaxConns)
	s := &Store{db: db}
	if s.schema, err = migrate(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// MaxConns bounds the connections a Store opens: one writer at a time,
// with room for Views and a lease renewal beside it.
const MaxConns = 8

func (s *Store) Close() error { return s.db.Close() }

// Schema is the PostgreSQL schema the store keeps its tables in.
func (s *Store) Schema() string { return s.schema }

func (s *Store) SchemaVersion() uint32 { return SchemaVersion }

// migrate creates the schema's tables, or checks the version of those
// already there, and returns the schema's name. It runs under an advisory
// lock keyed by the schema, in a read committed transaction, so two
// processes opening one new schema together create it once: the second
// waits for the first, and its next statement sees what the first made.
func migrate(ctx context.Context, db *sql.DB) (string, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var schema sql.NullString
	if err = tx.QueryRowContext(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		return "", err
	}
	if !schema.Valid {
		return "", fmt.Errorf("postgres: no schema on the search_path exists: create it, or name one that does")
	}
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "open-conduit:"+schema.String); err != nil {
		return "", err
	}
	var tables, ours int
	if err = tx.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE tablename='metadata') FROM pg_tables WHERE schemaname=$1`, schema.String).Scan(&tables, &ours); err != nil {
		return "", err
	}
	switch {
	case ours == 0 && tables != 0:
		return "", fmt.Errorf("postgres: schema %q holds tables but no Open Conduit metadata; refusing to share it", schema.String)
	case ours == 0:
		for _, statement := range schemaStatements {
			if _, err = tx.ExecContext(ctx, statement); err != nil {
				return "", fmt.Errorf("postgres: creating the schema: %w", err)
			}
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO metadata(key,value) VALUES('schema_version',$1)", strconv.FormatUint(uint64(SchemaVersion), 10)); err != nil {
			return "", err
		}
	}
	var stored string
	if err = tx.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key='schema_version'").Scan(&stored); err != nil {
		return "", fmt.Errorf("postgres: invalid schema metadata: %w", err)
	}
	version, err := strconv.ParseUint(stored, 10, 32)
	switch {
	case err != nil:
		return "", fmt.Errorf("postgres: invalid schema version %q", stored)
	case version > uint64(SchemaVersion):
		return "", fmt.Errorf("postgres: %w (schema %d; this binary supports %d): use a matching newer binary", storage.ErrSchemaNewer, version, SchemaVersion)
	case version != uint64(SchemaVersion):
		return "", fmt.Errorf("postgres: unknown schema version %d", version)
	}
	return schema.String, tx.Commit()
}

// textC is the type of every text column: the "C" collation compares and
// orders bytes, as SQLite's BINARY and Go's string comparison do, whatever
// the database's default collation.
const textC = `TEXT COLLATE "C"`

// schemaStatements create version 1. Records are the JSON of the domain
// types, kept as bytes (BYTEA) exactly as encoding/json wrote them, as the
// SQLite backend keeps them. What the reads select, order and index by is
// kept beside each record in its own columns, written with it, rather than
// extracted from the JSON.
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
	`CREATE INDEX works_live ON works(id) WHERE ` + liveWork,
	`CREATE INDEX works_created ON works(created_at, id)`,
	`CREATE INDEX works_updated ON works(updated_at, id)`,
	`CREATE INDEX works_state_created ON works(state, created_at, id)`,
	`CREATE INDEX works_state_updated ON works(state, updated_at, id)`,
	`CREATE INDEX works_executor_created ON works(executor, state, created_at, id)`,
	`CREATE INDEX works_executor_updated ON works(executor, state, updated_at, id)`,
	`CREATE INDEX works_scope ON works(scope_id, state)`,
	`CREATE INDEX works_source ON works(source, state)`,
	`CREATE INDEX works_parent ON works(parent_id)`,
	`CREATE TABLE correlations (source ` + textC + ` NOT NULL, external_id ` + textC + ` NOT NULL, work_id ` + textC + ` NOT NULL REFERENCES works(id), PRIMARY KEY(source,external_id))`,
	`CREATE INDEX correlation_work ON correlations(work_id)`,
	// key_source and key_id are NULL for an Event without a correlation key.
	`CREATE TABLE events (sequence BIGINT PRIMARY KEY CHECK(sequence>0), id ` + textC + ` NOT NULL UNIQUE, source ` + textC + ` NOT NULL, delivery_id ` + textC + ` NOT NULL, ` +
		`type ` + textC + ` NOT NULL, work_id ` + textC + ` NOT NULL, execution_id ` + textC + ` NOT NULL, key_source ` + textC + `, key_id ` + textC + `, ` +
		`routed BOOLEAN NOT NULL, routed_work_id ` + textC + ` NOT NULL, scope_id ` + textC + ` NOT NULL, record BYTEA NOT NULL, UNIQUE(source,delivery_id))`,
	`CREATE INDEX events_unrouted ON events(sequence) WHERE NOT routed`,
	`CREATE INDEX events_work ON events(work_id, sequence)`,
	`CREATE INDEX events_routed_work ON events(routed_work_id, sequence)`,
	`CREATE INDEX events_scope ON events(scope_id, sequence)`,
	`CREATE INDEX events_type ON events(type, sequence)`,
	`CREATE INDEX events_unrouted_work ON events(work_id, sequence) WHERE NOT routed`,
	`CREATE INDEX events_unrouted_execution ON events(execution_id, sequence) WHERE NOT routed`,
	`CREATE INDEX events_unrouted_key ON events(key_source, key_id, sequence) WHERE NOT routed`,
	`CREATE INDEX events_unrouted_type ON events(type, sequence) WHERE NOT routed`,
	// event_tombstones holds what RetireEvent leaves of an Event.
	`CREATE TABLE event_tombstones (id ` + textC + ` PRIMARY KEY, source ` + textC + ` NOT NULL, delivery_id ` + textC + ` NOT NULL, sequence BIGINT NOT NULL UNIQUE, record BYTEA NOT NULL, UNIQUE(source,delivery_id))`,
	`CREATE TABLE executions (id ` + textC + ` PRIMARY KEY, work_id ` + textC + ` NOT NULL REFERENCES works(id), attempt BIGINT NOT NULL CHECK(attempt>0), active BOOLEAN NOT NULL, record BYTEA NOT NULL, UNIQUE(work_id,attempt))`,
	`CREATE UNIQUE INDEX one_active_attempt ON executions(work_id) WHERE active`,
	`CREATE INDEX executions_live ON executions(id) WHERE active`,
	// execution_artifacts is ReferencedArtifacts' and ArtifactHolders'
	// reverse lookup: the refs each attempt's record holds, latest or earlier.
	`CREATE TABLE execution_artifacts (artifact_id ` + textC + ` NOT NULL, execution_id ` + textC + ` NOT NULL REFERENCES executions(id), PRIMARY KEY(artifact_id,execution_id))`,
	`CREATE INDEX execution_artifacts_execution ON execution_artifacts(execution_id)`,
	`CREATE TABLE timer_versions (id ` + textC + ` PRIMARY KEY, revision BIGINT NOT NULL CHECK(revision>0))`,
	`CREATE TABLE timers (id ` + textC + ` PRIMARY KEY REFERENCES timer_versions(id), record BYTEA NOT NULL)`,
	`CREATE TABLE waits (id ` + textC + ` PRIMARY KEY, work_id ` + textC + ` NOT NULL REFERENCES works(id), execution_id ` + textC + ` NOT NULL REFERENCES executions(id), active BOOLEAN NOT NULL, record BYTEA NOT NULL)`,
	`CREATE INDEX waits_work ON waits(work_id, id)`,
	`CREATE INDEX waits_active ON waits(id) WHERE active`,
	// KV keys are bytes, so a prefix and the order are bytes, never a
	// collation's.
	`CREATE TABLE kv (namespace ` + textC + ` NOT NULL CHECK(length(namespace)>0), key BYTEA NOT NULL CHECK(length(key)>0), value BYTEA NOT NULL, PRIMARY KEY(namespace,key))`,
	// audit numbers its records max+1 under the writer lock, so the ledger
	// has no gaps.
	`CREATE TABLE audit (sequence BIGINT PRIMARY KEY CHECK(sequence>0), record BYTEA NOT NULL)`,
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
func (s *Store) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	if g.Now.IsZero() || fn == nil || !storage.ValidGuard(g) {
		return storage.ErrInvalid
	}
	// No instance lease yet: refuse a holder's reference rather than run
	// its write unfenced (storage.Guard).
	if g.Instance != nil {
		return fmt.Errorf("postgres: no instance lease: %w", storage.ErrInvalid)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	work := context.WithoutCancel(ctx)
	tx, err := s.db.BeginTx(work, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return mapError(err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err = tx.ExecContext(ctx, fmt.Sprintf("SET LOCAL lock_timeout = %d", lockTimeout.Milliseconds())); err != nil {
		return mapError(err)
	}
	if _, err = tx.ExecContext(ctx, "LOCK TABLE writer IN EXCLUSIVE MODE"); err != nil {
		return mapError(err)
	}
	t := &transaction{tx: tx, ctx: ctx, now: g.Now, live: true}
	defer func() { t.live = false }()
	if g.Lease != nil {
		if err = t.authorize(*g.Lease); err != nil {
			return err
		}
	}
	if err = fn(storage.CheckText(storage.HoldsValidText(t))); err != nil {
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
	if err = tx.Commit(); err != nil {
		return mapError(err)
	}
	committed = true
	return nil
}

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
	tx   *sql.Tx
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
	r, err := t.tx.ExecContext(t.ctx, query, args...)
	return r, t.fail(err)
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
	return row{t: t, row: t.tx.QueryRowContext(t.ctx, query, args...)}
}

// each runs query and calls fn with every row it returns.
func (t *transaction) each(query string, args []any, fn func(*sql.Rows) error) error {
	if err := t.usable(); err != nil {
		return err
	}
	rows, err := t.tx.QueryContext(t.ctx, query, args...)
	if err != nil {
		return t.fail(err)
	}
	defer rows.Close()
	for rows.Next() {
		if err = fn(rows); err != nil {
			return err
		}
	}
	return t.fail(rows.Err())
}

func read[T any](t *transaction, query string, args ...any) (T, error) {
	var v T
	var b []byte
	if err := t.queryRow(query, args...).Scan(&b); err != nil {
		return v, err
	}
	return decode[T](b)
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

// SQLSTATEs the store maps onto the contract's errors.
const (
	serializationFailure = "40001"
	deadlockDetected     = "40P01"
	lockNotAvailable     = "55P03"
	tooManyConnections   = "53300"
	integrityClass       = "23"
	dataExceptionClass   = "22"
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
		case e.Code == serializationFailure, e.Code == deadlockDetected, e.Code == lockNotAvailable, e.Code == tooManyConnections:
			// The server aborted the transaction (a serialization failure,
			// a deadlock, or the writer lock not had in time) or refused the
			// connection it would have run on, so nothing it did committed,
			// a failed COMMIT included: a transient abort, not a clash over
			// records.
			return fmt.Errorf("%w: %s (SQLSTATE %s)", storage.ErrTransient, e.Message, e.Code)
		case len(e.Code) == 5 && e.Code[:2] == integrityClass:
			return fmt.Errorf("%w: database constraint: %s", storage.ErrConflict, e.Message)
		case len(e.Code) == 5 && e.Code[:2] == dataExceptionClass:
			// The server refused a value it can't store: the input is
			// invalid here, and nothing committed. Text with a NUL byte or
			// bytes that aren't UTF-8 never gets this far
			// (storage.CheckText).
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
