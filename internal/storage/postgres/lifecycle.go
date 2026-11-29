package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// Name is the name this backend registers under: storage.json selects it
// with {"backend": "postgres", "location": "postgres://..."}.
const Name = "postgres"

// Backend is PostgreSQL's coordination lifecycle. Its state is shared: every
// location it accepts can be reached by several hosts at once, so Open and
// Inspect take no exclusive ownership and the instance lease keeps the one
// writer (storage.SharedBackend).
var Backend storage.Backend = backend{}

func init() { storage.RegisterBackend(Name, Backend) }

type backend struct{}

var (
	_ storage.SharedBackend  = backend{}
	_ storage.RecoveryStater = backend{}
	_ storage.PriorRaiser    = (*prior)(nil)
)

// SharesLocation is true for every location the backend accepts: a database
// server is reached over the network, so no location of it is one host's.
func (backend) SharesLocation(loc string) bool {
	_, err := parseLocation(loc)
	return err == nil
}

func (backend) Writes() storage.StoredVersion {
	return storage.StoredVersion{Schema: SchemaVersion, Records: RecordFormat}
}

// connect opens a pool for a call that keeps no Store, checking the server
// as Open does.
func connect(ctx context.Context, loc string) (location, *sql.DB, error) {
	l, err := parseLocation(loc)
	if err != nil {
		return l, nil, err
	}
	db := l.open()
	if err = checkServer(ctx, db, l); err != nil {
		db.Close()
		return l, nil, err
	}
	return l, db, nil
}

func (backend) Present(ctx context.Context, loc string) (bool, error) {
	l, db, err := connect(ctx, loc)
	if err != nil {
		return false, err
	}
	defer db.Close()
	switch p, err := examine(ctx, db, l.schema); {
	case err != nil:
		return false, err
	case p == foreign:
		return false, refuseForeign(l)
	default:
		return p == ours, nil
	}
}

func (backend) Open(ctx context.Context, loc string) (storage.Database, error) {
	return Open(ctx, loc)
}

// existing connects to state that must be there, at versions this binary can
// read: absent state is os.ErrNotExist, newer state ErrSchemaNewer or
// ErrRecordsNewer. Nothing is written.
func existing(ctx context.Context, loc string) (location, *sql.DB, storage.StoredVersion, error) {
	l, db, err := connect(ctx, loc)
	if err != nil {
		return l, nil, storage.StoredVersion{}, err
	}
	fail := func(err error) (location, *sql.DB, storage.StoredVersion, error) {
		db.Close()
		return l, nil, storage.StoredVersion{}, err
	}
	switch p, err := examine(ctx, db, l.schema); {
	case err != nil:
		return fail(err)
	case p == foreign:
		return fail(refuseForeign(l))
	case p == absent:
		return fail(fmt.Errorf("postgres: no state in %s: %w", l.described, os.ErrNotExist))
	}
	v, err := storedVersions(ctx, db)
	if err != nil {
		return fail(err)
	}
	if err = refuseNewer(v); err != nil {
		return fail(err)
	}
	return l, db, v, nil
}

// Inspect opens the state for reading over its own connections. It takes no
// ownership, since the location is shared, and reads in place: reading
// changes nothing on a server, and state at older versions is read as it
// stands.
func (backend) Inspect(ctx context.Context, loc string) (storage.Inspection, error) {
	l, db, _, err := existing(ctx, loc)
	if err != nil {
		return nil, err
	}
	return inspection{&Store{db: db, loc: l}}, nil
}

// inspection is a Store offered for reading only.
type inspection struct{ s *Store }

func (i inspection) View(ctx context.Context, fn func(storage.Tx) error) error {
	return i.s.View(ctx, fn)
}
func (i inspection) IntegrityCheck(ctx context.Context) error { return i.s.IntegrityCheck(ctx) }
func (i inspection) SchemaVersion() uint32                    { return SchemaVersion }
func (i inspection) Stored(ctx context.Context) (storage.StoredVersion, error) {
	return i.s.Stored(ctx)
}
func (i inspection) Close() error { return i.s.Close() }

// ViewInPlace implements storage.SharedBackend: one read transaction over the
// latest committed state, which a holder's writes don't disturb.
func (backend) ViewInPlace(ctx context.Context, loc string, read func(storage.Tx) error) error {
	if read == nil {
		return storage.ErrInvalid
	}
	l, db, _, err := existing(ctx, loc)
	if err != nil {
		return err
	}
	defer db.Close()
	return (&Store{db: db, loc: l}).View(ctx, read)
}

// OpenPrior holds state an older binary left. It takes the schema's prior
// lock, a session advisory lock that Open's raise waits on (and refuses with
// storage.ErrInUse while it is held), and records a digest of the state, so
// Raise can tell whether anything has committed since.
func (backend) OpenPrior(ctx context.Context, loc string) (storage.Prior, error) {
	l, db, err := connect(ctx, loc)
	if err != nil {
		return nil, err
	}
	p := &prior{db: db, loc: l}
	fail := func(err error) (storage.Prior, error) { return nil, errors.Join(err, p.Close()) }
	switch kind, err := examine(ctx, db, l.schema); {
	case err != nil:
		return fail(err)
	case kind == foreign:
		return fail(refuseForeign(l))
	case kind == absent:
		return nil, p.Close()
	}
	if p.stored, err = storedVersions(ctx, db); err != nil {
		return fail(err)
	}
	if v := p.stored; v.Schema > SchemaVersion || v.Records > RecordFormat || v.Schema == SchemaVersion && v.Records == RecordFormat {
		// Newer state Open refuses; current state it raises nothing in.
		return nil, p.Close()
	}
	if p.stored.Schema != SchemaVersion {
		return fail(fmt.Errorf("postgres: unknown schema version %d", p.stored.Schema))
	}
	if p.pin, err = db.Conn(ctx); err != nil {
		return fail(mapError(err))
	}
	var locked bool
	if err = p.pin.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(hashtextextended($1, 0))", priorKey(l.schema)).Scan(&locked); err != nil {
		return fail(mapError(err))
	}
	if !locked {
		return fail(fmt.Errorf("postgres: %s is being opened or preserved by another process: %w", l.described, storage.ErrInUse))
	}
	p.locked = true
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return fail(mapError(err))
	}
	defer tx.Rollback()
	// A live instance is still changing this state, so a copy of it now
	// would be stale by the time it could be raised.
	if live, err := liveHolder(ctx, tx, l.schema); err != nil {
		return fail(err)
	} else if live {
		return fail(fmt.Errorf("postgres: not preserving the state under a live instance: %w", storage.ErrInstanceHeld))
	}
	if p.digest, err = stateDigest(ctx, tx, l.schema); err != nil {
		return fail(err)
	}
	return p, nil
}

// liveHolder reports whether an instance holds the state with a lease the
// server's clock hasn't passed.
func liveHolder(ctx context.Context, tx *sql.Tx, schema string) (bool, error) {
	var leased bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_tables WHERE schemaname=$1 AND tablename='instance_lease')`, schema).Scan(&leased); err != nil || !leased {
		return false, mapError(err)
	}
	var live bool
	err := tx.QueryRowContext(ctx, `SELECT coalesce(expires_at > clock_timestamp(), false) FROM instance_lease WHERE id=1`).Scan(&live)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return live, mapError(err)
}

// stateDigest is the SHA-256 of the state's dump: it changes with any row of
// any table, whoever wrote it.
func stateDigest(ctx context.Context, tx *sql.Tx, schema string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	h := sha256.New()
	if err := dumpTo(ctx, tx, schema, h); err != nil {
		return sum, err
	}
	h.Sum(sum[:0])
	return sum, nil
}

// prior is state held as an older binary left it.
type prior struct {
	db     *sql.DB
	loc    location
	stored storage.StoredVersion
	// pin is the session holding the prior lock.
	pin    *sql.Conn
	locked bool
	digest [sha256.Size]byte
}

func (p *prior) Stored() storage.StoredVersion { return p.stored }

func (p *prior) Snapshot(ctx context.Context, path string, read func(storage.Tx) error) error {
	return (&Store{db: p.db, loc: p.loc}).snapshot(ctx, path, read)
}

// Raise implements storage.PriorRaiser. The comparison and the raise share one
// transaction under the writer lock, so nothing the store writes can commit
// between them, and the digest catches anything else that wrote.
func (p *prior) Raise(ctx context.Context) error {
	tx, err := p.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return mapError(err)
	}
	defer tx.Rollback()
	// The writer lock comes before the first query, which takes the
	// transaction's snapshot, so the snapshot holds every write committed.
	for _, statement := range []string{fmt.Sprintf("SET LOCAL lock_timeout = %d", lockTimeout.Milliseconds()), "LOCK TABLE writer IN EXCLUSIVE MODE"} {
		if _, err = tx.ExecContext(ctx, statement); err != nil {
			return mapError(err)
		}
	}
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", migrateKey(p.loc.schema)); err != nil {
		return mapError(err)
	}
	now, err := stateDigest(ctx, tx, p.loc.schema)
	if err != nil {
		return err
	}
	if now != p.digest {
		return fmt.Errorf("postgres: %w", storage.ErrStateMoved)
	}
	missing, err := missingDerived(ctx, tx, p.loc.schema)
	if err != nil {
		return err
	}
	if err = raise(ctx, tx, p.loc.schema, missing); err != nil {
		return err
	}
	return mapError(tx.Commit())
}

func (p *prior) Close() error {
	var err error
	if p.pin != nil {
		if p.locked {
			_, err = p.pin.ExecContext(context.Background(), "SELECT pg_advisory_unlock(hashtextextended($1, 0))", priorKey(p.loc.schema))
		}
		err = errors.Join(err, p.pin.Close())
	}
	return errors.Join(mapError(err), p.db.Close())
}

// Restore publishes a snapshot into an absent schema in one transaction,
// with every Execution lease fenced and the tenure the snapshot recorded
// ended before it commits, so nothing can open the restored state before
// then. The snapshot is read and verified whole first, and state newer than
// this binary writes is refused, before anything reaches the destination.
// A destination holding any state, or other tables, is refused with
// fs.ErrExist.
func (backend) Restore(ctx context.Context, snapshot, destination string, now time.Time) error {
	if now.IsZero() {
		return storage.ErrInvalid
	}
	l, err := parseLocation(destination)
	if err != nil {
		return err
	}
	d, err := readDump(snapshot)
	if err != nil {
		return err
	}
	if err = refuseNewer(d.versions); err != nil {
		return err
	}
	if _, err = verifyDump(d); err != nil {
		return err
	}
	db := l.open()
	defer db.Close()
	if err = checkServer(ctx, db, l); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return mapError(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", migrateKey(l.schema)); err != nil {
		return mapError(err)
	}
	switch p, err := examine(ctx, tx, l.schema); {
	case err != nil:
		return err
	case p != absent:
		return fmt.Errorf("postgres: %s already holds tables: restore into an absent or empty schema: %w", l.described, fs.ErrExist)
	}
	if err = create(ctx, tx, l.schema); err != nil {
		return err
	}
	// create seeds the sequence counter, which the snapshot brings.
	if _, err = tx.ExecContext(ctx, "DELETE FROM event_sequence"); err != nil {
		return mapError(err)
	}
	for _, t := range snapshotTables {
		if err = load(ctx, tx, t, d.rows[t.name]); err != nil {
			return fmt.Errorf("postgres: restoring %s: %w", t.name, err)
		}
	}
	t := &transaction{tx: tx, ctx: ctx, now: now.UTC(), live: true}
	err = t.fenceExecutions(now.UTC())
	t.live = false
	if err != nil {
		return err
	}
	if err = endTenure(ctx, tx); err != nil {
		return err
	}
	return mapError(tx.Commit())
}

// load inserts rows into t, parents before children.
func load(ctx context.Context, tx *sql.Tx, t tableSpec, rows []dumpRow) error {
	switch t.name {
	case "scopes":
		rows = parentsFirst(rows, 0, 1)
	case "works":
		rows = parentsFirst(rows, 0, 2)
	}
	const params = 60000
	batch := max(1, params/len(t.columns))
	for start := 0; start < len(rows); start += batch {
		chunk := rows[start:min(start+batch, len(rows))]
		var b strings.Builder
		args := make([]any, 0, len(chunk)*len(t.columns))
		b.WriteString("INSERT INTO " + t.name + "(" + t.columnList() + ") VALUES ")
		for i, r := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('(')
			for j := range t.columns {
				if j > 0 {
					b.WriteByte(',')
				}
				args = append(args, r[j])
				fmt.Fprintf(&b, "$%d", len(args))
			}
			b.WriteByte(')')
		}
		if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
			return mapError(err)
		}
	}
	return nil
}

// parentsFirst orders rows so each comes after the row its parent column
// names, keeping the order otherwise.
func parentsFirst(rows []dumpRow, id, parent int) []dumpRow {
	placed := map[string]bool{}
	out := make([]dumpRow, 0, len(rows))
	pending := rows
	for len(pending) > 0 {
		var next []dumpRow
		for _, r := range pending {
			if p := str(r[parent]); p == "" || placed[p] {
				out = append(out, r)
				placed[str(r[id])] = true
			} else {
				next = append(next, r)
			}
		}
		if len(next) == len(pending) {
			// A parent the snapshot lacks: the foreign key refuses it.
			return append(out, next...)
		}
		pending = next
	}
	return out
}

// ReadSnapshot reads a snapshot without a server: it is verified whole as
// Restore verifies it, fenced as Restore would fence it, and read in memory,
// so nothing is published or touched. A restore checks a bundle this way
// before it writes to a database it couldn't take back.
func (backend) ReadSnapshot(ctx context.Context, snapshot string, now time.Time, read func(storage.Tx) error) error {
	if read == nil || now.IsZero() {
		return storage.ErrInvalid
	}
	d, err := readDump(snapshot)
	if err != nil {
		return err
	}
	if err = refuseNewer(d.versions); err != nil {
		return err
	}
	s, err := verifyDump(d)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return readState(s, now.UTC(), read)
}
