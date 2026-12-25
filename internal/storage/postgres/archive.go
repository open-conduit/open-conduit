package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// archiveSchemaVersion is the schema of an event archive's tables.
const archiveSchemaVersion = 1

// archiveKind marks a schema as an event archive's, in its archive_metadata.
const archiveKind = "event_archive"

// ArchiveBackend is the PostgreSQL event archive: the whole records of
// retired Events in one table of a schema of their own, indexed by every
// column a read selects on. A location is a connection string as for the
// store (see location), and names a schema that holds only the archive: it
// refuses one holding the coordination state or anything else, and the
// store refuses the archive's, so the two never share a schema. Every host
// reaching the server reaches the archive, so a standby that takes over
// reads what the old holder archived.
var ArchiveBackend storage.EventArchiveBackend = archiveBackend{}

type archiveBackend struct{ password *password }

var _ storage.CredentialEventArchiveBackend = archiveBackend{}

// WithCredential implements storage.CredentialEventArchiveBackend.
func (archiveBackend) WithCredential(c storage.Credential) storage.EventArchiveBackend {
	return archiveBackend{password: &password{get: c}}
}

// The archive registers under the backend's own name, as SQLite's does.
func init() { storage.RegisterEventArchiveBackend(Name, ArchiveBackend) }

var _ storage.EventArchiveReach = (*eventArchive)(nil)

var archiveStatements = []string{
	`CREATE TABLE archive_metadata (key text PRIMARY KEY, value text NOT NULL)`,
	`CREATE TABLE archived_events (sequence bigint PRIMARY KEY CHECK (sequence > 0), id text NOT NULL UNIQUE, work_id text NOT NULL, routed_work_id text NOT NULL, scope_id text NOT NULL, event_type text NOT NULL, correlation_source text NOT NULL, correlation_id text NOT NULL, record bytea NOT NULL)`,
	`CREATE INDEX archived_events_work ON archived_events(work_id, sequence)`,
	`CREATE INDEX archived_events_routed_work ON archived_events(routed_work_id, sequence)`,
	`CREATE INDEX archived_events_scope ON archived_events(scope_id, sequence)`,
	`CREATE INDEX archived_events_type ON archived_events(event_type, scope_id, sequence)`,
	`CREATE INDEX archived_events_correlation ON archived_events(correlation_source, correlation_id, sequence)`,
	archivedEventsKey,
}

// archivedEventsKey orders keys by their bytes, whatever the database's
// collation, so that those beneath one (storage.UnderKey) are a range. An
// archive made before it gains it when it is opened, and an older binary
// that opens the archive keeps it current.
const archivedEventsKey = `CREATE INDEX IF NOT EXISTS archived_events_key ON archived_events(correlation_source COLLATE "C", correlation_id COLLATE "C", sequence)`

// archiveKey is the advisory lock every PutEvents takes, so two processes
// writing one archive do it in turn. Creating the tables takes migrateKey,
// as the store does.
func archiveKey(schema string) string { return "open-conduit-archive:" + schema }

// archiveConns bounds the connections one archive opens. Writes run one at
// a time, so a few are enough for reads beside one.
const archiveConns = 4

type eventArchive struct {
	// state guards closed: every call holds it to read, and Close to
	// write, so Close waits for calls in progress.
	state  sync.RWMutex
	closed bool
	db     *sql.DB
	loc    location
}

// SharesLocation states that the archive is shared: it is on a database
// server, which every host reaching the location reaches.
func (a *eventArchive) SharesLocation() (shared, stated bool) { return true, true }

// Open implements storage.EventArchiveBackend. It creates the schema and
// the archive's tables when the schema is absent or empty, and refuses a
// schema holding anything else, or an archive a newer binary made, before it
// writes.
func (b archiveBackend) Open(ctx context.Context, loc string) (storage.EventArchive, error) {
	l, err := parseWith(loc, b.password)
	if err != nil {
		return nil, err
	}
	if l.conns > archiveConns {
		l.conns = archiveConns
	}
	a := &eventArchive{db: l.open(), loc: l}
	if err = checkSessions(ctx, a.db, l); err != nil {
		a.db.Close()
		return nil, err
	}
	if err = a.migrate(ctx); err != nil {
		a.db.Close()
		return nil, err
	}
	return a, nil
}

func (a *eventArchive) migrate(ctx context.Context) error {
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return mapError(err)
	}
	defer tx.Rollback()
	if err = checkServer(ctx, tx, a.loc); err != nil {
		return err
	}
	if err = bounded(ctx, tx); err != nil {
		return err
	}
	// migrateKey, the lock the store takes to change a schema's objects
	// too, so a store and an archive opening one empty schema at once
	// don't both create their tables there: the second sees the first's
	// and refuses them.
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", migrateKey(a.loc.schema)); err != nil {
		return mapError(err)
	}
	var tables, meta int
	if err = tx.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE tablename='archive_metadata') FROM pg_tables WHERE schemaname=$1`, a.loc.schema).Scan(&tables, &meta); err != nil {
		return mapError(err)
	}
	switch {
	case meta == 0 && tables > 0:
		return fmt.Errorf("postgres: %s holds tables but no event archive; an archive needs a schema of its own: %w", a.loc.described, storage.ErrInvalid)
	case meta > 0:
		var kind, version sql.NullString
		if err = tx.QueryRowContext(ctx, `SELECT (SELECT value FROM archive_metadata WHERE key='kind'), (SELECT value FROM archive_metadata WHERE key='archive_schema')`).Scan(&kind, &version); err != nil {
			return mapError(err)
		}
		n, err := strconv.ParseUint(version.String, 10, 32)
		if kind.String != archiveKind || err != nil || n == 0 {
			return fmt.Errorf("postgres: %s has invalid event archive metadata: %w", a.loc.described, storage.ErrInvalid)
		}
		if n > archiveSchemaVersion {
			return fmt.Errorf("postgres: event archive %s: %w (archive schema %d; this binary supports %d)", a.loc.described, storage.ErrSchemaNewer, n, archiveSchemaVersion)
		}
		var indexed bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_indexes WHERE schemaname=$1 AND indexname='archived_events_key')`, a.loc.schema).Scan(&indexed); err != nil || indexed {
			return mapError(err)
		}
		if _, err = tx.ExecContext(ctx, archivedEventsKey); err != nil {
			return fmt.Errorf("postgres: indexing the event archive: %w", mapError(err))
		}
		return mapError(tx.Commit())
	}
	if err = ensureSchema(ctx, tx, a.loc.schema); err != nil {
		return err
	}
	for _, statement := range archiveStatements {
		if _, err = tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("postgres: creating the event archive: %w", mapError(err))
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES('kind',$1),('archive_schema',$2)`, archiveKind, strconv.Itoa(archiveSchemaVersion)); err != nil {
		return mapError(err)
	}
	return mapError(tx.Commit())
}

func archivable(e domain.AcceptedEvent) bool {
	return e.Routed && !e.Retired && e.Event.ID != "" && e.Sequence > 0 && e.Sequence <= 1<<63-1 && !e.Event.ReceivedAt.IsZero()
}

// PutEvents implements storage.EventArchive. The batch is checked against
// itself and against what the archive holds, and stored, in one transaction
// under the archive's lock: a refused batch stores nothing, and so does one
// that fails.
func (a *eventArchive) PutEvents(ctx context.Context, events []domain.AcceptedEvent) error {
	a.state.RLock()
	defer a.state.RUnlock()
	if a.closed {
		return storage.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, e := range events {
		if !archivable(e) {
			return storage.ErrInvalid
		}
		// The server can't store text with a NUL or bytes that aren't UTF-8
		// (storage.ValidText), so a record carrying such text in a column
		// is refused here, before anything is written.
		var key domain.CorrelationKey
		if e.Event.CorrelationKey != nil {
			key = *e.Event.CorrelationKey
		}
		for _, s := range []string{string(e.Event.ID), string(e.Event.WorkID), string(e.RoutedWorkID), string(e.ScopeID), e.Event.Type, key.Source, key.ExternalID} {
			if !storage.ValidText(s) {
				return storage.ErrInvalid
			}
		}
	}
	byID, bySequence := map[domain.ID]domain.AcceptedEvent{}, map[uint64]domain.AcceptedEvent{}
	unique := make([]domain.AcceptedEvent, 0, len(events))
	for _, e := range events {
		old, sameID := byID[e.Event.ID]
		if sameID && !storage.SameAcceptedEvent(old, e) {
			return storage.ErrConflict
		}
		if other, ok := bySequence[e.Sequence]; ok && !storage.SameAcceptedEvent(other, e) {
			return storage.ErrConflict
		}
		if !sameID {
			byID[e.Event.ID], bySequence[e.Sequence] = e, e
			unique = append(unique, e)
		}
	}
	if len(unique) == 0 {
		return nil
	}
	work := context.WithoutCancel(ctx)
	tx, err := a.db.BeginTx(work, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return mapError(err)
	}
	defer tx.Rollback()
	// Bounded, so a write queued behind another host's stalled one gives
	// up with ErrTransient, its Events left live for the next pass, rather
	// than waiting on a context nothing can cancel.
	if err = bounded(work, tx); err != nil {
		return err
	}
	if _, err = tx.ExecContext(work, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", archiveKey(a.loc.schema)); err != nil {
		return mapError(err)
	}
	ids := make([]string, len(unique))
	sequences := make([]int64, len(unique))
	for i, e := range unique {
		ids[i], sequences[i] = string(e.Event.ID), int64(e.Sequence)
	}
	rows, err := tx.QueryContext(work, `SELECT sequence, id, record FROM archived_events WHERE id = ANY($1) OR sequence = ANY($2)`, ids, sequences)
	if err != nil {
		return mapError(err)
	}
	held := map[uint64]bool{}
	for rows.Next() {
		var sequence int64
		var id string
		var b []byte
		if err = rows.Scan(&sequence, &id, &b); err != nil {
			rows.Close()
			return mapError(err)
		}
		e, ok := byID[domain.ID(id)]
		if !ok || e.Sequence != uint64(sequence) {
			rows.Close()
			return storage.ErrConflict
		}
		old, err := decode[domain.AcceptedEvent](b)
		if err != nil {
			rows.Close()
			return err
		}
		if !storage.SameAcceptedEvent(old, e) {
			rows.Close()
			return storage.ErrConflict
		}
		held[e.Sequence] = true
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return mapError(err)
	}
	for _, e := range unique {
		if held[e.Sequence] {
			continue
		}
		b, err := encode(e)
		if err != nil {
			return err
		}
		var key domain.CorrelationKey
		if e.Event.CorrelationKey != nil {
			key = *e.Event.CorrelationKey
		}
		if _, err = tx.ExecContext(work, `INSERT INTO archived_events(sequence,id,work_id,routed_work_id,scope_id,event_type,correlation_source,correlation_id,record) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
			int64(e.Sequence), string(e.Event.ID), string(e.Event.WorkID), string(e.RoutedWorkID), string(e.ScopeID), e.Event.Type, key.Source, key.ExternalID, b); err != nil {
			return mapError(err)
		}
	}
	return mapError(tx.Commit())
}

// Event implements storage.EventArchive.
func (a *eventArchive) Event(ctx context.Context, id domain.ID) (domain.AcceptedEvent, error) {
	out, err := a.page(ctx, `SELECT record FROM archived_events WHERE id=$1`, string(id))
	if err != nil {
		return domain.AcceptedEvent{}, err
	}
	if len(out) == 0 {
		return domain.AcceptedEvent{}, storage.ErrNotFound
	}
	return out[0], nil
}

// archiveLimit is a LIMIT's argument: NULL, no limit, for zero or below.
func archiveLimit(limit int) any {
	if limit <= 0 {
		return nil
	}
	return limit
}

// Events implements storage.EventArchive.
func (a *eventArchive) Events(ctx context.Context, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if after > 1<<63-1 {
		return a.empty()
	}
	return a.page(ctx, `SELECT record FROM archived_events WHERE sequence>$1 ORDER BY sequence LIMIT $2`, int64(after), archiveLimit(limit))
}

// WorkEvents implements storage.EventArchive.
func (a *eventArchive) WorkEvents(ctx context.Context, work domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if work == "" || after > 1<<63-1 {
		return a.empty()
	}
	return a.page(ctx, `SELECT record FROM archived_events WHERE (work_id=$1 OR routed_work_id=$1) AND sequence>$2 ORDER BY sequence LIMIT $3`, string(work), int64(after), archiveLimit(limit))
}

func scopeStrings(scopes []domain.ID) []string {
	out := make([]string, len(scopes))
	for i, s := range scopes {
		out[i] = string(s)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// ScopeEvents implements storage.EventArchive.
func (a *eventArchive) ScopeEvents(ctx context.Context, scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if len(scopes) == 0 || after > 1<<63-1 {
		return a.empty()
	}
	return a.page(ctx, `SELECT record FROM archived_events WHERE scope_id = ANY($1) AND sequence>$2 ORDER BY sequence LIMIT $3`, scopeStrings(scopes), int64(after), archiveLimit(limit))
}

// TypeEvents implements storage.EventArchive.
func (a *eventArchive) TypeEvents(ctx context.Context, eventType string, scopes []domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if eventType == "" || after > 1<<63-1 || scopes != nil && len(scopes) == 0 {
		return a.empty()
	}
	if scopes == nil {
		return a.page(ctx, `SELECT record FROM archived_events WHERE event_type=$1 AND sequence>$2 ORDER BY sequence LIMIT $3`, eventType, int64(after), archiveLimit(limit))
	}
	return a.page(ctx, `SELECT record FROM archived_events WHERE event_type=$1 AND scope_id = ANY($2) AND sequence>$3 ORDER BY sequence LIMIT $4`, eventType, scopeStrings(scopes), int64(after), archiveLimit(limit))
}

// CorrelationEvents implements storage.EventArchive.
func (a *eventArchive) CorrelationEvents(ctx context.Context, key domain.CorrelationKey, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	if key.Source == "" || key.ExternalID == "" || after > 1<<63-1 {
		return a.empty()
	}
	return a.page(ctx, `SELECT record FROM archived_events WHERE correlation_source=$1 AND correlation_id=$2 AND sequence>$3 ORDER BY sequence LIMIT $4`, key.Source, key.ExternalID, int64(after), archiveLimit(limit))
}

func (a *eventArchive) empty() ([]domain.AcceptedEvent, error) {
	a.state.RLock()
	defer a.state.RUnlock()
	if a.closed {
		return nil, storage.ErrInvalid
	}
	return []domain.AcceptedEvent{}, nil
}

// page reads the records query selects, in the order it gives them.
func (a *eventArchive) page(ctx context.Context, query string, args ...any) ([]domain.AcceptedEvent, error) {
	a.state.RLock()
	defer a.state.RUnlock()
	if a.closed {
		return nil, storage.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rows, err := a.db.QueryContext(context.WithoutCancel(ctx), query, args...)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()
	out := []domain.AcceptedEvent{}
	for rows.Next() {
		var b []byte
		if err = rows.Scan(&b); err != nil {
			return nil, mapError(err)
		}
		e, err := decode[domain.AcceptedEvent](b)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, mapError(rows.Err())
}

// Close implements storage.EventArchive.
func (a *eventArchive) Close() error {
	a.state.Lock()
	defer a.state.Unlock()
	if a.closed {
		return nil
	}
	a.closed = true
	return a.db.Close()
}

var _ storage.OwnedLocation = (*eventArchive)(nil)

// archiveOwnerKey is the archive_metadata row naming the installation that
// owns the archive (storage.OwnedLocation).
const archiveOwnerKey = "installation"

// Claim records the installation that owns the archive in its
// archive_metadata, under the archive's lock, so two claims at once are
// decided in turn. A schema can't nest in another, so the schema is the
// whole of the location.
func (a *eventArchive) Claim(ctx context.Context, o storage.Ownership) error {
	a.state.RLock()
	defer a.state.RUnlock()
	if a.closed {
		return storage.ErrInvalid
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return mapError(err)
	}
	defer tx.Rollback()
	if err = bounded(ctx, tx); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", archiveKey(a.loc.schema)); err != nil {
		return mapError(err)
	}
	holder, err := a.owner(ctx, tx)
	if err != nil {
		return err
	}
	write, err := storage.ClaimOf("the event archive "+a.loc.described, holder, o)
	if err != nil || !write {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES($1,$2) ON CONFLICT (key) DO UPDATE SET value=excluded.value`, archiveOwnerKey, o.Installation); err != nil {
		return mapError(err)
	}
	return mapError(tx.Commit())
}

// CheckOwner reports a claim on the archive that isn't installation's.
func (a *eventArchive) CheckOwner(ctx context.Context, installation string) error {
	a.state.RLock()
	defer a.state.RUnlock()
	if a.closed {
		return storage.ErrInvalid
	}
	holder, err := a.owner(ctx, a.db)
	if err != nil {
		return err
	}
	return storage.CheckOf("the event archive "+a.loc.described, holder, installation)
}

func (a *eventArchive) owner(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (string, error) {
	var holder sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key=$1`, archiveOwnerKey).Scan(&holder); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", mapError(err)
	}
	return holder.String, nil
}
