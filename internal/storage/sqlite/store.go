// Package sqlite implements serializable, durable coordination storage.
package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/localfs"
	"github.com/open-conduit/open-conduit/storage"
	modernsqlite "modernc.org/sqlite"
)

const SchemaVersion uint32 = 1

// RecordFormat is the version of the JSON records this binary writes. Records
// are decoded into this binary's structs and re-encoded on every write, so an
// older binary drops any field it doesn't know from each record it rewrites.
// Bump it whenever a stored record gains or loses a field: the database keeps
// the highest format that opened it, and Open refuses a database whose format
// is newer than its own (ErrRecordsNewer), before it changes anything.
// TestRecordFieldsArePinned fails until a field change comes with a bump.
const RecordFormat uint32 = 16

// recordFormat is RecordFormat, replaced by tests that simulate another binary.
var recordFormat = RecordFormat

// ErrRecordsNewer is Open's refusal of a database a newer binary has written:
// the storage contract's refusal, which callers test with errors.Is.
var ErrRecordsNewer = storage.ErrRecordsNewer

// busyTimeout bounds how long a connection waits for a competing connection's lock.
const busyTimeout = 5 * time.Second

// The WAL policy, set on every connection rather than left to SQLite's
// defaults. The store checkpoints beside its writer (checkpoint.go), so a
// commit does only past walBackstop. walSizeLimit is the size the WAL file is cut back to when it
// is next reused: a checkpoint alone never shrinks it, so without a limit one
// large transaction would keep its disk space for the life of the file.
const walSizeLimit int64 = 64 << 20

type Store struct {
	db *sql.DB
	// readers are View's connections: query_only, so they can never write,
	// and in WAL mode each reads a committed snapshot without waiting for
	// db's writer or for each other.
	readers *sql.DB
	path    string
	// writers admits one writer at a time to db, background work last.
	writers storage.WriterQueue
	// checkpoints copies the WAL into the database beside the writer.
	checkpoints checkpointer
	// timing receives each write transaction's timings, when set.
	timing atomic.Pointer[func(storage.TransactionTiming)]
	// commits counts the transactions that changed the state. The file is
	// owned by one process at a time, so they are every change.
	commits storage.CommitSignal
	// failedRewrite is Scrub's, in the writer's turn.
	failedRewrite failedRewrite
}

// Commits implements storage.CommitNotifier.
func (s *Store) Commits() (uint64, <-chan struct{}) { return s.commits.Commits() }

// TimeTransactions implements storage.TransactionTimer.
func (s *Store) TimeTransactions(fn func(storage.TransactionTiming)) {
	if fn == nil {
		s.timing.Store(nil)
		return
	}
	s.timing.Store(&fn)
}

// readerConns bounds the connections Views read through at once.
const readerConns = 4

var (
	_ storage.Store          = (*Store)(nil)
	_ storage.Viewer         = (*Store)(nil)
	_ storage.CommitNotifier = (*Store)(nil)
)

// Open initializes an empty database, or validates the version of an existing one.
// It never resets or downgrades it.
func Open(ctx context.Context, path string) (*Store, error) {
	return open(ctx, path, walSizeLimit)
}

// open is Open with the WAL size limit given, so a test can reach it with a
// small write and show what it does against no limit at all.
func open(ctx context.Context, path string, walLimit int64) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	// WAL needs shared memory and POSIX locks that work: refuse before
	// creating anything.
	if err = localfs.Require(abs, "database"); err != nil {
		return nil, fmt.Errorf("sqlite: %w", err)
	}
	if err = os.MkdirAll(filepath.Dir(abs), 0700); err != nil {
		return nil, err
	}
	if info, e := os.Lstat(abs); e == nil {
		if !privateFile(info) {
			return nil, fmt.Errorf("sqlite: database must be a private regular file")
		}
	} else if !os.IsNotExist(e) {
		return nil, e
	} else {
		if e = createDatabase(ctx, abs); e != nil {
			if !os.IsExist(e) {
				return nil, e
			}
			info, statErr := os.Lstat(abs)
			if statErr != nil {
				return nil, statErr
			}
			if !privateFile(info) {
				return nil, fmt.Errorf("sqlite: database must be a private regular file")
			}
		}
	}
	u := url.URL{Scheme: "file", Path: abs}
	q := u.Query()
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeout.Milliseconds()))
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(FULL)")
	q.Add("_pragma", secureDelete)
	q.Add("_pragma", fmt.Sprintf("wal_autocheckpoint(%d)", walBackstop))
	q.Add("_pragma", fmt.Sprintf("journal_size_limit(%d)", walLimit))
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, path: abs}
	ok := false
	defer func() {
		if !ok {
			db.Close()
		}
	}()
	var version uint32
	if err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return nil, err
	}
	if version > SchemaVersion {
		return nil, fmt.Errorf("sqlite: %w (schema %d; this binary supports %d): use a matching newer binary", storage.ErrSchemaNewer, version, SchemaVersion)
	}
	if version == 0 {
		if err = s.migrate(ctx); err != nil {
			return nil, err
		}
	}
	var storedVersion string
	if err = db.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key='schema_version'").Scan(&storedVersion); err != nil {
		return nil, fmt.Errorf("sqlite: invalid schema metadata: %w", err)
	}
	if storedVersion != "1" {
		return nil, fmt.Errorf("sqlite: schema metadata mismatch")
	}
	if err = checkRecordFormat(ctx, db); err != nil {
		return nil, err
	}
	if err = s.prepareUpgrade(ctx); err != nil {
		return nil, err
	}

	if err = enableWAL(ctx, db); err != nil {
		return nil, err
	}
	if err = s.addDerived(ctx); err != nil {
		return nil, fmt.Errorf("sqlite: index: %w", err)
	}
	for _, r := range rewrites {
		if err = s.rewrite(ctx, r); err != nil {
			return nil, fmt.Errorf("sqlite: rewrite %s: %w", r.key, err)
		}
	}
	if err = s.check(ctx, "quick_check"); err != nil {
		return nil, err
	}
	if s.checkpoints.db, err = sql.Open("sqlite", u.String()); err != nil {
		return nil, err
	}
	s.checkpoints.db.SetMaxOpenConns(1)
	q.Add("_pragma", "query_only(1)")
	u.RawQuery = q.Encode()
	if s.readers, err = sql.Open("sqlite", u.String()); err != nil {
		return nil, err
	}
	// One more than Views need, for a backup's copy (backup).
	s.readers.SetMaxOpenConns(readerConns + 1)
	ok = true
	return s, nil
}

// createDatabase publishes a new database with its schema already in it, at a
// path that must be absent (os.ErrExist otherwise). Nothing watching the path,
// such as a WAL replicator that adds its own tables to any database it finds,
// can catch the file empty: migrate would then refuse it for good as an
// unversioned nonempty database.
func createDatabase(ctx context.Context, abs string) error {
	f, err := os.CreateTemp(filepath.Dir(abs), ".conduit-new-*")
	if err != nil {
		return err
	}
	temporary := f.Name()
	defer func() { os.Remove(temporary); os.Remove(temporary + "-journal") }()
	if err = f.Close(); err != nil {
		return err
	}
	u := url.URL{Scheme: "file", Path: temporary}
	q := u.Query()
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeout.Milliseconds()))
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(FULL)")
	q.Add("_pragma", secureDelete)
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	err = (&Store{db: db, path: temporary}).migrate(ctx)
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return publishFile(temporary, abs)
}

// checkRecordFormat refuses a database whose records a newer binary wrote. A
// database without the entry predates it and holds format 1.
func checkRecordFormat(ctx context.Context, db queryRower) error {
	stored, err := storedRecordFormat(ctx, db)
	if err != nil {
		return err
	}
	if stored > recordFormat {
		return fmt.Errorf("%w (format %d; this binary writes %d) and would lose the fields it doesn't know: run the newer binary, or restore the bundle taken before the upgrade with open-conduit backup restore", ErrRecordsNewer, stored, recordFormat)
	}
	return nil
}

// queryRower is a database or one connection to it.
type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// prepareUpgrade raises the stored format, never lowers it, and clears the way
// for any pending rewrite, only in a transaction that finds no live holder: a
// running older binary would drop the new fields from whatever it rewrote, or
// go on writing records in the shape a rewrite just replaced.
func (s *Store) prepareUpgrade(ctx context.Context) error {
	stored, err := storedRecordFormat(ctx, s.db)
	if err != nil {
		return err
	}
	pending, err := s.rewritesPending(ctx)
	if err != nil || stored >= recordFormat && !pending {
		return err
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return mapError(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	return raiseAndCommit(ctx, conn)
}

// raiseAndCommit finishes a write transaction open on conn: it admits the
// upgrade, raises the format and commits.
func raiseAndCommit(ctx context.Context, conn *sql.Conn) error {
	// Recheck under the write lock: two binaries can open together.
	if err := checkRecordFormat(ctx, conn); err != nil {
		return err
	}
	if err := admitUpgrade(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO metadata VALUES ('record_format',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value WHERE CAST(value AS INTEGER)<CAST(excluded.value AS INTEGER)`, fmt.Sprint(recordFormat)); err != nil {
		return mapError(err)
	}
	_, err := conn.ExecContext(ctx, "COMMIT")
	return mapError(err)
}

// admitUpgrade is the check an upgrade's write transaction makes under the
// write lock. A live holder refuses it. A holder past its expiry may still
// renew, so its tenure ends here and it can't come back to write over the
// upgrade. Its owner and epoch stay, so the same owner can still adopt its
// attempts.
func admitUpgrade(ctx context.Context, conn *sql.Conn) error {
	expiry, err := recordedExpiry(ctx, conn)
	if err != nil {
		return mapError(err)
	}
	if !expiry.Valid {
		return nil
	}
	if expiry.Int64 > time.Now().UnixNano() {
		return fmt.Errorf("sqlite: not upgrading the state under a live instance: %w", storage.ErrInstanceHeld)
	}
	_, err = conn.ExecContext(ctx, `UPDATE instance_lease SET expires_at=NULL WHERE id=1`)
	return mapError(err)
}

// derivedObject reads what a statement in indexes, workIndexes,
// executionIndexes or workExecutionIndexes creates, or drops once an index is
// no longer wanted.
var derivedObject = regexp.MustCompile(`^(CREATE|DROP) (?:UNIQUE )?(?:INDEX|TABLE|TRIGGER) IF (?:NOT )?EXISTS (\w+)`)

// addDerived brings the database's derived objects up to date. A statement
// with nothing to do is skipped, so an open of up-to-date state writes
// nothing. Each change is its own transaction, so a large index doesn't grow
// the WAL with all the others, and each is admitted like an upgrade: a trigger
// changes what every later write does, so none may change under a live holder,
// whatever the stored format says.
func (s *Store) addDerived(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "SELECT name FROM sqlite_master")
	if err != nil {
		return mapError(err)
	}
	present := map[string]bool{}
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		present[name] = true
	}
	err = rows.Err()
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return mapError(err)
	}
	for _, statement := range slices.Concat(indexes, workIndexes, executionIndexes, workExecutionIndexes) {
		m := derivedObject.FindStringSubmatch(statement)
		if m == nil {
			return fmt.Errorf("derived statement names no object: %q", statement)
		}
		create := m[1] == "CREATE"
		if present[m[2]] != create {
			if err = s.changeObject(ctx, m[2], create, statement); err != nil {
				return err
			}
			present[m[2]] = create
		}
	}
	return nil
}

// changeObject runs statement, which creates or drops the object named, in a
// transaction that admits it as an upgrade.
func (s *Store) changeObject(ctx context.Context, name string, create bool, statement string) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return mapError(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	// Recheck under the write lock: two processes can open the store together.
	var found int
	if err = conn.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name=?", name).Scan(&found); err != nil || (found > 0) == create {
		return mapError(err)
	}
	if err = admitUpgrade(ctx, conn); err != nil {
		return err
	}
	if _, err = conn.ExecContext(ctx, statement); err != nil {
		return mapError(err)
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return mapError(err)
}

// rewritesPending reports whether any rewrite has yet to run.
func (s *Store) rewritesPending(ctx context.Context) (bool, error) {
	for _, r := range rewrites {
		var done int
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM metadata WHERE key=?", r.key).Scan(&done); err != nil {
			return false, err
		}
		if done == 0 {
			return true, nil
		}
	}
	return false, nil
}

// storedRecordFormat is the format the database holds: 1 without the entry.
func storedRecordFormat(ctx context.Context, db queryRower) (uint32, error) {
	var stored uint32 = 1
	var value string
	switch err := db.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key='record_format'").Scan(&value); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return 0, err
	default:
		if _, err = fmt.Sscan(value, &stored); err != nil {
			return 0, fmt.Errorf("sqlite: invalid record format %q", value)
		}
	}
	return stored, nil
}

// SimulateRecordFormat makes this process a binary that writes format, until
// the returned function is called. It exists for tests in other packages.
func SimulateRecordFormat(format uint32) (restore func()) {
	saved := recordFormat
	recordFormat = format
	return func() { recordFormat = saved }
}

// enableWAL switches the database to WAL, waiting out competing connections.
// The switch takes a read transaction and then upgrades it to an exclusive
// write. SQLite fails that upgrade with SQLITE_BUSY at once, without calling the
// busy handler, when another connection holds the write lock, which a
// concurrent first open does during its migration or its own switch to WAL.
// So the switch is retried here, within the same budget as the busy timeout.
func enableWAL(ctx context.Context, db *sql.DB) error {
	deadline := time.Now().Add(busyTimeout)
	delay := time.Millisecond
	for {
		var journal string
		err := db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journal)
		if err == nil {
			if journal != "wal" {
				return fmt.Errorf("sqlite: WAL unavailable")
			}
			return nil
		}
		var e *modernsqlite.Error
		if !errors.As(err, &e) || e.Code()&255 != 5 || time.Now().Add(delay).After(deadline) {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		delay = min(2*delay, 50*time.Millisecond)
	}
}
func (s *Store) Close() error {
	return errors.Join(s.checkpoints.close(), s.readers.Close(), s.db.Close())
}
func (s *Store) SchemaVersion() uint32 { return SchemaVersion }

// Stored is the versions the database is stored at.
func (s *Store) Stored(ctx context.Context) (storage.StoredVersion, error) {
	records, err := storedRecordFormat(ctx, s.readers)
	if err != nil {
		return storage.StoredVersion{}, err
	}
	return storage.StoredVersion{Schema: SchemaVersion, Records: records}, nil
}

// IntegrityCheck runs SQLite's full integrity_check and the foreign key
// check. Its cost grows with the database, so Open runs the quicker
// quick_check, which skips matching each index against its table; recovery
// checks, backup verification and restore run this one.
func (s *Store) IntegrityCheck(ctx context.Context) error { return s.check(ctx, "integrity_check") }

// check runs the integrity pragma named (integrity_check or quick_check),
// then the foreign key check.
func (s *Store) check(ctx context.Context, pragma string) error {
	var result string
	if err := s.db.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("sqlite: integrity check failed")
	}
	rows, err := s.db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	if rows.Next() {
		return fmt.Errorf("sqlite: foreign key check failed")
	}
	return rows.Err()
}
func (s *Store) migrate(ctx context.Context) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Only takes effect before the first table, which is what this is about
	// to write, so a new database can return free space while in use.
	if _, err = conn.ExecContext(ctx, fmt.Sprintf("PRAGMA auto_vacuum=%d", autoVacuumIncremental)); err != nil {
		return err
	}
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	// Recheck under the write lock: two processes can open a new database together.
	var version int
	if err = conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == int(SchemaVersion) {
		_, err = conn.ExecContext(ctx, "COMMIT")
		return err
	}
	if version != 0 {
		return fmt.Errorf("sqlite: schema changed during migration")
	}
	var count int
	if err = conn.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'").Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		return fmt.Errorf("sqlite: unversioned nonempty database; explicit migration required")
	}
	for _, statement := range schema {
		if _, err = conn.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("sqlite: migration rolled back: %w", err)
		}
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}

var schema = []string{
	`CREATE TABLE metadata (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
	`INSERT INTO metadata VALUES ('schema_version','1')`,
	`INSERT INTO metadata VALUES ('` + scrubbedKey + `','1')`,
	`CREATE TABLE scopes (id TEXT PRIMARY KEY, parent_id TEXT REFERENCES scopes(id), record BLOB NOT NULL)`,
	`CREATE TABLE works (id TEXT PRIMARY KEY, scope_id TEXT NOT NULL REFERENCES scopes(id), parent_id TEXT REFERENCES works(id), record BLOB NOT NULL)`,
	`CREATE TABLE correlations (source TEXT NOT NULL, external_id TEXT NOT NULL, work_id TEXT NOT NULL REFERENCES works(id), PRIMARY KEY(source,external_id))`,
	`CREATE INDEX correlation_work ON correlations(work_id)`,
	`CREATE TABLE events (sequence INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, source TEXT NOT NULL, delivery_id TEXT NOT NULL, record BLOB NOT NULL, UNIQUE(source,delivery_id))`,
	`CREATE TABLE executions (id TEXT PRIMARY KEY, work_id TEXT NOT NULL REFERENCES works(id), attempt INTEGER NOT NULL CHECK(attempt>0), active INTEGER NOT NULL CHECK(active IN(0,1)), record BLOB NOT NULL, UNIQUE(work_id,attempt))`,
	`CREATE UNIQUE INDEX one_active_attempt ON executions(work_id) WHERE active=1`,
	`CREATE TABLE timer_versions (id TEXT PRIMARY KEY, revision INTEGER NOT NULL CHECK(revision>0))`,
	`CREATE TABLE timers (id TEXT PRIMARY KEY REFERENCES timer_versions(id), record BLOB NOT NULL)`,
	`CREATE TABLE waits (id TEXT PRIMARY KEY, work_id TEXT NOT NULL REFERENCES works(id), execution_id TEXT NOT NULL REFERENCES executions(id), record BLOB NOT NULL)`,
	`CREATE TABLE kv (namespace TEXT NOT NULL CHECK(length(namespace)>0), key TEXT NOT NULL CHECK(length(key)>0), value BLOB NOT NULL, PRIMARY KEY(namespace,key))`,
	`PRAGMA user_version=1`,
}

// unrouted selects events not yet marked routed. The routed flag lives in the
// record, so the partial index below covers exactly the unrouted backlog and
// routing never reads retained history (#36). Queries must repeat this exact
// expression for SQLite to use the index.
const unrouted = "json_extract(CAST(record AS TEXT),'$.Routed')=0"

// indexes are derived from records, so an open brings them up to date
// (addDerived, never under a live holder): an older database gains them
// without a schema version change, and an older binary that opens a database
// with them keeps them current. An existing object is never replaced, so a
// changed definition needs a new name.
var indexes = []string{
	`CREATE INDEX IF NOT EXISTS events_unrouted ON events(sequence) WHERE ` + unrouted,
	`CREATE INDEX IF NOT EXISTS works_live ON works(id) WHERE ` + liveWork,
	`CREATE INDEX IF NOT EXISTS waits_active ON waits(id) WHERE ` + activeWait,
	`CREATE INDEX IF NOT EXISTS executions_live ON executions(id) WHERE active=1`,
	`CREATE INDEX IF NOT EXISTS events_work ON events(` + eventWork + `, sequence)`,
	`CREATE INDEX IF NOT EXISTS events_routed_work ON events(` + routedWork + `, sequence)`,
	`CREATE INDEX IF NOT EXISTS events_scope ON events(` + eventScope + `, sequence)`,
	`CREATE INDEX IF NOT EXISTS events_type ON events(` + eventType + `, sequence)`,
	// execution_artifacts is ReferencedArtifacts' reverse lookup, the refs
	// each attempt's record holds. Triggers keep it, so every binary that
	// writes an attempt keeps it current, whether it knows the table or
	// not; the backfill rewrite fills it for attempts written before it.
	`CREATE TABLE IF NOT EXISTS execution_artifacts (artifact_id TEXT NOT NULL, execution_id TEXT NOT NULL, PRIMARY KEY(artifact_id,execution_id)) WITHOUT ROWID`,
	`CREATE TRIGGER IF NOT EXISTS execution_artifacts_insert AFTER INSERT ON executions BEGIN ` + insertExecutionArtifacts + `; END`,
	`CREATE TRIGGER IF NOT EXISTS execution_artifacts_update AFTER UPDATE OF record ON executions ` +
		`WHEN ` + recordRefs("OLD") + ` IS NOT ` + recordRefs("NEW") + ` BEGIN ` +
		`DELETE FROM execution_artifacts WHERE execution_id=OLD.id; ` + insertExecutionArtifacts + `; END`,
	`CREATE TRIGGER IF NOT EXISTS execution_artifacts_delete AFTER DELETE ON executions BEGIN DELETE FROM execution_artifacts WHERE execution_id=OLD.id; END`,
	`CREATE INDEX IF NOT EXISTS events_unrouted_work ON events(` + eventWork + `, sequence) WHERE ` + unrouted,
	`CREATE INDEX IF NOT EXISTS events_unrouted_execution ON events(` + eventExecution + `, sequence) WHERE ` + unrouted,
	`CREATE INDEX IF NOT EXISTS events_unrouted_key ON events(` + eventKeySource + `, ` + eventKeyID + `, sequence) WHERE ` + unrouted,
	`CREATE INDEX IF NOT EXISTS events_unrouted_type ON events(` + eventType + `, sequence) WHERE ` + unrouted,
	`CREATE INDEX IF NOT EXISTS events_key ON events(` + eventKeySource + `, ` + eventKeyID + `, sequence)`,
	auditTable,
	// event_tombstones holds what RetireEvent leaves of an Event. Record
	// format 9 keeps a binary that doesn't read it from opening the store
	// and accepting a retired delivery again.
	`CREATE TABLE IF NOT EXISTS event_tombstones (id TEXT PRIMARY KEY, source TEXT NOT NULL, delivery_id TEXT NOT NULL, record BLOB NOT NULL, UNIQUE(source,delivery_id))`,
	`CREATE INDEX IF NOT EXISTS event_tombstones_sequence ON event_tombstones(` + tombstoneSequence + `)`,
	instanceTable,
}

// tombstoneSequence reads a tombstone's sequence from its record, so
// listing them in order needs an index and no change to the table.
const tombstoneSequence = `json_extract(CAST(record AS TEXT),'$.Sequence')`

// executionRefs selects (artifact ID, attempt ID) for every ref the record
// of the attempt named row holds, latest or earlier: NEW in a trigger, or
// every attempt in the backfill, where row is executions and from lists it.
func executionRefs(row, from string) string {
	refs := func(field string) string {
		return `SELECT json_extract(r.value,'$.ID'), ` + row + `.id FROM ` + from + `json_each(CAST(` + row + `.record AS TEXT),'$.` + field + `') AS r ` +
			`WHERE r.type='object' AND json_extract(r.value,'$.ID') IS NOT NULL`
	}
	return refs("Artifacts") + ` UNION ` + refs("EarlierArtifacts")
}

// recordRefs is the part of an attempt's record execution_artifacts
// follows, so an update that leaves it alone (a lease renewal) skips it.
func recordRefs(row string) string {
	return `json_array(json_extract(CAST(` + row + `.record AS TEXT),'$.Artifacts'),json_extract(CAST(` + row + `.record AS TEXT),'$.EarlierArtifacts'))`
}

var insertExecutionArtifacts = `INSERT OR IGNORE INTO execution_artifacts(artifact_id,execution_id) ` + executionRefs("NEW", "")

// eventWork and routedWork are the Work an event names and the Work it was
// routed to. events_work and events_routed_work index them with the
// sequence, so a Work's events are read by a search of each (SQLite's
// multi-index OR) rather than a scan of the log; queries must repeat the
// expressions for SQLite to use them.
const (
	eventWork  = "json_extract(CAST(record AS TEXT),'$.Event.WorkID')"
	routedWork = "json_extract(CAST(record AS TEXT),'$.RoutedWorkID')"
)

// notSetAside selects, among unrouted events, those not set aside for a Work
// (SetAside). The plus keeps SQLite off events_routed_work, which would read
// every event routed to no Work.
const notSetAside = "+" + routedWork + "=''"

// eventExecution, eventKeySource, eventKeyID and eventType are the attempt
// an event names, its correlation key and its type. With eventWork, the
// events_unrouted_* partial indexes cover them on the unrouted backlog
// only, so routing reads one Work's earlier input (UnroutedInput) and the
// scheduler its own timer Events (UnroutedOfType) by a search, not a scan
// of the backlog (#705); queries must repeat the expressions, and
// unrouted, for SQLite to use them.
const (
	eventExecution = "json_extract(CAST(record AS TEXT),'$.Event.ExecutionID')"
	eventKeySource = "json_extract(CAST(record AS TEXT),'$.Event.CorrelationKey.Source')"
	eventKeyID     = "json_extract(CAST(record AS TEXT),'$.Event.CorrelationKey.ExternalID')"
	eventType      = "json_extract(CAST(record AS TEXT),'$.Event.Type')"
)

// eventScope is the Scope recorded for an event, empty when none is: records
// from before scopes were recorded have no field at all. events_scope
// indexes it with the sequence, so a scope's events, and the unrecorded
// ones, are read without a scan of the log; queries must repeat the
// expression for SQLite to use it.
const eventScope = "coalesce(json_extract(CAST(record AS TEXT),'$.ScopeID'),'')"

// liveWork and activeWait select Work not yet finished and Waits still
// active. Like unrouted, the state lives in the record, the partial indexes
// above cover exactly those rows, and queries must repeat the expressions
// for SQLite to use them. Unfinished attempts have the executions table's
// active column; executions_live orders them by ID.
const (
	liveWork   = "json_extract(CAST(record AS TEXT),'$.State') NOT IN ('completed','failed','cancelled')"
	activeWait = "json_extract(CAST(record AS TEXT),'$.State')='active'"
)

// rewrites bring records written by earlier binaries up to date. Each runs
// once per store: it and its metadata key commit in one transaction, so a
// crash leaves it to run again and a later open skips it without a scan.
var rewrites = []struct{ key, statement string }{
	// Attempts written before execution_artifacts and its triggers.
	{"backfill_execution_artifacts", `INSERT OR IGNORE INTO execution_artifacts(artifact_id,execution_id) ` + executionRefs("executions", "executions, ")},
	// Attempts written before execution_index and its triggers.
	{"backfill_execution_index", `INSERT OR IGNORE INTO ` + indexExecution("executions", " FROM executions")},
	// Turns were once declared under a source-named "<source>.status.v1"
	// schema; the core now reads only domain.TurnSchema.
	{"rewrite_turn_schema", `UPDATE executions SET record=CAST(json_set(CAST(record AS TEXT),'$.Outcome.Data.Schema','` + domain.TurnSchema + `') AS BLOB) ` +
		`WHERE json_extract(CAST(record AS TEXT),'$.Outcome.Data.Schema') LIKE '_%.status.v1'`},
}

// rewrite runs one rewrite unless the store's metadata records it as done.
func (s *Store) rewrite(ctx context.Context, r struct{ key, statement string }) error {
	var done int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM metadata WHERE key=?", r.key).Scan(&done); err != nil || done > 0 {
		return err
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return mapError(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	// Recheck under the write lock: two processes can open the store together.
	if err = conn.QueryRowContext(ctx, "SELECT count(*) FROM metadata WHERE key=?", r.key).Scan(&done); err != nil || done > 0 {
		return err
	}
	// An instance may have taken the state since prepareUpgrade looked.
	if err = admitUpgrade(ctx, conn); err != nil {
		return err
	}
	if _, err = conn.ExecContext(ctx, r.statement); err != nil {
		return err
	}
	if _, err = conn.ExecContext(ctx, "INSERT INTO metadata VALUES (?, '1')", r.key); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}

// SerialWriters reports that a Store admits one writer at a time: every
// Transact begins with BEGIN IMMEDIATE on its one write connection, which
// the shared storage suite asks (conformance.WriterAdmission).
func (s *Store) SerialWriters() bool { return true }

// Transact runs fn in one write transaction. SQLite never sees the caller's
// context: an interrupted statement can leave the transaction open on a
// connection the pool then discards, and SQLite keeps that connection's write
// lock while it waits to be finalized, so every later write fails busy (#155).
// The caller's cancellation is checked between statements and before COMMIT
// instead, and the transaction is rolled back before the connection goes back.
func (s *Store) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	if fn == nil {
		return storage.ErrInvalid
	}
	return s.transactOwn(ctx, g, func(tx storage.Tx) error { return fn(storage.CheckText(tx)) })
}

// transactOwn is Transact handing fn the store's own transaction, for the
// store's own writes that need more than storage.Tx.
func (s *Store) transactOwn(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	if rerun {
		return rerunTransact(ctx, g, s.transact, fn)
	}
	return s.transact(ctx, g, fn)
}

func (s *Store) transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return s.run(ctx, g, true, fn)
}

// transactUnfenced is transact without the instance lease check, for the
// operations that manage that lease.
func (s *Store) transactUnfenced(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return s.run(ctx, g, false, fn)
}

func (s *Store) run(ctx context.Context, g storage.Guard, fenced bool, fn func(storage.Tx) error) error {
	if g.Now.IsZero() || fn == nil || !storage.ValidGuard(g) {
		return storage.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The report is deferred first so it runs last, once the connection is
	// back in the pool: a slow observer never lengthens the hold it reports.
	var (
		asked, began     time.Time
		held, committing time.Duration
		committed        bool
		t                *transaction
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
	mine := s.writers.Ask(ctx)
	defer mine.End()
	select {
	case <-mine.Ready():
	case <-ctx.Done():
		return ctx.Err()
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	work := context.WithoutCancel(ctx)
	if _, err = conn.ExecContext(work, "BEGIN IMMEDIATE"); err != nil {
		return mapError(err)
	}
	t = &transaction{conn: conn, caller: ctx, ctx: work, now: g.Now, live: true}
	// Registered before the rollback below, so it runs after it: the hold
	// is the whole time this transaction kept the writer.
	if !asked.IsZero() {
		began = time.Now()
		defer func() { held = time.Since(began) }()
	}
	defer func() {
		if !committed {
			rollback(work, conn)
		}
	}()
	defer func() { t.live = false }()
	if fenced {
		if err = t.authorizeInstance(g.Instance); err != nil {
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
	commit := time.Now()
	_, err = conn.ExecContext(work, "COMMIT")
	committing = time.Since(commit)
	if err != nil {
		return mapError(err)
	}
	committed = true
	s.wrote(t.pages)
	// The lease's own transactions change who may write, not the state.
	if fenced && t.wrote {
		s.commits.Committed()
	}
	return nil
}

// inTurn runs fn, which writes to the file outside a transaction, in the
// writer's turn, and reports it as one: fn says how many rows, or pages, it
// moved.
func (s *Store) inTurn(ctx context.Context, fn func() (int64, error)) error {
	asked := time.Now()
	mine := s.writers.Ask(ctx)
	defer mine.End()
	timed := storage.TransactionTiming{Name: storage.TransactionName(ctx)}
	select {
	case <-mine.Ready():
	case <-ctx.Done():
		timed.Wait = time.Since(asked)
		s.report(timed)
		return ctx.Err()
	}
	began := time.Now()
	rows, err := fn()
	timed.Wait, timed.Hold, timed.Began, timed.Committed = began.Sub(asked), time.Since(began), true, err == nil
	timed.Statements, timed.Rows = 1, rows
	mine.End()
	s.report(timed)
	return err
}

func (s *Store) report(x storage.TransactionTiming) {
	if timing := s.timing.Load(); timing != nil {
		(*timing)(x)
	}
}

// View runs fn in a read transaction on one of the reader connections. In
// WAL mode the transaction reads the snapshot committed when its first
// statement runs, alongside the writer and other Views. As in Transact,
// SQLite never sees the caller's context: it is checked between statements,
// and the transaction is rolled back before the connection goes back.
func (s *Store) View(ctx context.Context, fn func(storage.Tx) error) error {
	if rerun {
		return rerunView(ctx, s.view, fn)
	}
	return s.view(ctx, fn)
}

func (s *Store) view(ctx context.Context, fn func(storage.Tx) error) error {
	if fn == nil {
		return storage.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := s.readers.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	work := context.WithoutCancel(ctx)
	if _, err = conn.ExecContext(work, "BEGIN"); err != nil {
		return mapError(err)
	}
	defer rollback(work, conn)
	t := &transaction{conn: conn, caller: ctx, ctx: work, now: time.Now(), live: true}
	defer func() { t.live = false }()
	return fn(storage.ReadOnly(storage.CheckText(t)))
}

// rollback ends a transaction that did not commit. If ROLLBACK fails the
// transaction may still hold the write lock, so the connection is closed, which
// releases it, rather than returned to the pool.
func rollback(ctx context.Context, conn *sql.Conn) {
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err == nil {
		return
	}
	_ = conn.Raw(func(c any) error {
		if closer, ok := c.(io.Closer); ok {
			_ = closer.Close()
		}
		return driver.ErrBadConn
	})
}

type transaction struct {
	conn   *sql.Conn
	caller context.Context
	ctx    context.Context
	now    time.Time
	live   bool
	// workStamp is the UpdatedAt this transaction gives the Work it writes
	// (workStampInTx), once the first write has found it.
	workStamp time.Time
	// wrote is whether a statement that may write has run.
	wrote bool
	// statements and rows are what the transaction has run and the rows
	// those returned or changed, for its timing.
	statements, rows int64
	// pages is about how many pages it has written (writePages).
	pages int64
}

// usable reports why no more statements may run in the transaction, if any.
func (t *transaction) usable() error {
	if !t.live {
		return storage.ErrInvalid
	}
	return t.caller.Err()
}

// mayWrite reports whether a statement can change the database. Anything
// it can't rule out counts, since a write missed would leave a reader of
// storage.CommitNotifier waiting through a change.
func mayWrite(query string) bool {
	q := strings.TrimLeft(query, " \t\r\n(")
	word := q
	if i := strings.IndexAny(q, " \t\r\n("); i >= 0 {
		word = q[:i]
	}
	switch strings.ToUpper(word) {
	case "SELECT":
		return false
	case "PRAGMA":
		return strings.Contains(q, "=")
	case "SAVEPOINT", "RELEASE", "BEGIN", "COMMIT", "END":
		return false
	}
	return true
}

func (t *transaction) exec(query string, args ...any) (sql.Result, error) {
	if err := t.usable(); err != nil {
		return nil, err
	}
	t.wrote = t.wrote || mayWrite(query)
	t.statements++
	t.pages += writePages
	for _, a := range args {
		if b, ok := a.([]byte); ok {
			t.pages += int64(len(b) / pageBytes)
		}
	}
	r, err := t.conn.ExecContext(t.ctx, query, args...)
	if err == nil {
		if n, e := r.RowsAffected(); e == nil {
			t.rows += n
		}
	}
	return r, mapError(err)
}

// queryRow is QueryRowContext on the transaction's connection, once the
// transaction is checked usable.
func (t *transaction) queryRow(query string, args ...any) interface{ Scan(...any) error } {
	if err := t.usable(); err != nil {
		return failedRow{err}
	}
	t.wrote = t.wrote || mayWrite(query)
	t.statements++
	t.rows++
	return t.conn.QueryRowContext(t.ctx, query, args...)
}

type failedRow struct{ err error }

func (r failedRow) Scan(...any) error { return r.err }

func (t *transaction) query(query string, args ...any) (*sql.Rows, error) {
	if err := t.usable(); err != nil {
		return nil, err
	}
	t.wrote = t.wrote || mayWrite(query)
	t.statements++
	return t.conn.QueryContext(t.ctx, query, args...)
}
func read[T any](t *transaction, query string, args ...any) (T, error) {
	var v T
	var b []byte
	err := t.queryRow(query, args...).Scan(&b)
	if err != nil {
		return v, mapError(err)
	}
	err = json.Unmarshal(b, &v)
	normalize(&v)
	return v, err
}
func list[T any](t *transaction, query string, args ...any) ([]T, error) {
	out := []T{}
	rows, err := t.query(query, args...)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		var v T
		t.rows++
		if err = rows.Scan(&b); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(b, &v); err != nil {
			return nil, err
		}
		normalize(&v)
		out = append(out, v)
	}
	return out, rows.Err()
}
func encode(v any) ([]byte, error) { return json.Marshal(v) }
func nullable(id domain.ID) any {
	if id == "" {
		return nil
	}
	return string(id)
}
func mapError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return storage.ErrNotFound
	}
	var e *modernsqlite.Error
	if errors.As(err, &e) {
		switch e.Code() & 255 {
		case 19:
			return fmt.Errorf("%w: database constraint", storage.ErrConflict)
		case 5, 6:
			// Busy or locked: another connection held the lock past the
			// busy timeout. The transaction committed nothing (a COMMIT
			// that fails busy leaves it open, and it is rolled back), so
			// it is a transient abort, not a clash over records.
			return fmt.Errorf("%w: database busy", storage.ErrTransient)
		}
	}
	return err
}
func namespaced(s string) bool { return namespace(s) }
func payload(p domain.Payload) bool {
	return p.Schema == "" && len(p.Data) == 0 || namespaced(p.Schema) && json.Valid(p.Data)
}
func keyOK(k domain.CorrelationKey) bool { return k.Source != "" && k.ExternalID != "" }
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

func privateFile(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Getuid()) && info.Mode().IsRegular() && info.Mode().Perm()&0077 == 0
}
