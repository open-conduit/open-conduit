package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"

	"github.com/open-conduit/open-conduit/domain"
)

// IntegrityCheck examines the whole of the stored state, in one REPEATABLE
// READ transaction, for what PostgreSQL leaves to the store to keep:
//
//   - the schema's shape: every table with the columns and types this binary
//     reads and writes, and the unique index that admits one live attempt
//     per Work;
//   - the versions recorded in the metadata;
//   - every record decoding as its domain type, and agreeing with the
//     columns kept beside it that reads select and order by;
//   - what holds across records: correlations matching the Work's keys,
//     the artifact lookup matching the attempts' records, timer versions,
//     no Event both live and retired, the sequence counter at or past every
//     sequence used, and the audit ledger chaining from its first record;
//   - the primary and foreign keys the tables declare still being there, so
//     the server goes on enforcing them.
//
// The rows are read as a stream through the snapshot verifier (scanner), and
// what needs a set of keys is asked of the server (crossCheck), so it holds a
// row at a time however large the state. It can't see damage beneath the
// rows: a corrupt page or index is the server's to find (data checksums, the
// amcheck extension).
func (s *Store) IntegrityCheck(ctx context.Context) error {
	return integrityCheck(ctx, s.db, s.loc.schema)
}

func integrityCheck(ctx context.Context, db *sql.DB, schema string) error {
	tx, err := db.BeginTx(context.WithoutCancel(ctx), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return mapError(err)
	}
	defer tx.Rollback()
	// The rows are checked as they are read, so the session sits idle in
	// its transaction while the check works through each table's last rows,
	// which the server has already sent.
	if err = mayIdle(ctx, tx); err != nil {
		return err
	}
	if err = checkShape(ctx, tx, schema); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := dumpTo(ctx, tx, schema, w)
		w.CloseWithError(err)
		done <- err
	}()
	_, scanErr := scanDump(r, nil)
	stopped := errors.New("postgres: the integrity check stopped reading")
	r.CloseWithError(stopped)
	if err := <-done; err != nil && !errors.Is(err, stopped) {
		return err
	}
	if scanErr != nil {
		return fmt.Errorf("postgres: integrity check failed: %w", scanErr)
	}
	if err = crossCheck(ctx, tx); err != nil {
		return fmt.Errorf("postgres: integrity check failed: %w", err)
	}
	if err = checkExecutions(ctx, tx, schema); err != nil {
		return fmt.Errorf("postgres: integrity check failed: %w", err)
	}
	return nil
}

// crossCheck checks what holds across records and needs a set of keys to
// see, which no constraint declares: no Event both live and retired, and
// every timer's revision its version. Restore and Import run it on the loaded
// state before they commit, and the integrity check on the stored state.
//
// The server matches the rows, but the records are decoded here: its JSON
// functions refuse a whole document for an escaped NUL byte or half a
// surrogate pair anywhere in it, which a timer's payload may hold.
func crossCheck(ctx context.Context, tx *sql.Tx) error {
	var both bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e JOIN event_tombstones t ON t.id=e.id OR t.sequence=e.sequence)`).Scan(&both); err != nil {
		return mapError(err)
	}
	if both {
		return badSnapshot("an Event is both live and retired")
	}
	return eachRow(ctx, tx, `SELECT v.id, v.revision, t.record FROM timers t JOIN timer_versions v USING (id)`, nil, func(rows *sql.Rows) error {
		var id string
		var version int64
		var b []byte
		if err := rows.Scan(&id, &version, &b); err != nil {
			return err
		}
		tm, err := decode[domain.Timer](b)
		if err != nil {
			return err
		}
		if int64(tm.Revision) != version {
			return badSnapshot("timer %s's revision isn't its version", id)
		}
		return nil
	})
}

// foreignKeys is how many foreign keys the tables declare.
const foreignKeys = 9

// checkShape holds the schema to the tables this binary reads and writes.
func checkShape(ctx context.Context, tx *sql.Tx, schema string) error {
	rows, err := tx.QueryContext(ctx, `SELECT table_name, column_name, data_type, is_nullable='YES' FROM information_schema.columns WHERE table_schema=$1`, schema)
	if err != nil {
		return mapError(err)
	}
	type col struct {
		kind     string
		nullable bool
	}
	have := map[string]map[string]col{}
	for rows.Next() {
		var table, name, kind string
		var nullable bool
		if err = rows.Scan(&table, &name, &kind, &nullable); err != nil {
			rows.Close()
			return mapError(err)
		}
		if have[table] == nil {
			have[table] = map[string]col{}
		}
		have[table][name] = col{kind, nullable}
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return mapError(err)
	}
	fail := func(format string, args ...any) error {
		return fmt.Errorf("postgres: integrity check failed: "+format, args...)
	}
	if _, ok := have["writer"]; !ok {
		return fail("the writer table is missing")
	}
	for _, t := range snapshotTables {
		cols, ok := have[t.name]
		if !ok {
			if t.name == "instance_lease" {
				// State from before the lease; Open adds it.
				continue
			}
			return fail("table %s is missing", t.name)
		}
		for _, c := range t.columns {
			got, ok := cols[c.name]
			if !ok {
				return fail("%s.%s is missing", t.name, c.name)
			}
			if got.kind != c.kind.sqlType() || got.nullable != c.nullable {
				return fail("%s.%s is %s (nullable %v), not %s (nullable %v)", t.name, c.name, got.kind, got.nullable, c.kind.sqlType(), c.nullable)
			}
		}
	}
	// The index's own catalog row says whether it is unique. Its definition
	// (pg_indexes.indexdef) says so too, but the server writes a definition
	// out for every index of this name in the database before it looks at
	// the schema, and to write one with a predicate it locks the index's
	// table. Beside another schema's tables being dropped (another
	// installation on the server) the check then waited for the drop and
	// failed with "could not open relation".
	var unique bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_index x JOIN pg_class i ON i.oid=x.indexrelid JOIN pg_namespace n ON n.oid=i.relnamespace
		WHERE n.nspname=$1 AND i.relname='one_active_attempt' AND x.indisunique)`, schema).Scan(&unique); err != nil {
		return mapError(err)
	}
	if !unique {
		return fail("the unique index one_active_attempt is missing")
	}
	var keyed, foreign int
	if err = tx.QueryRowContext(ctx, `SELECT count(DISTINCT c.conrelid) FILTER (WHERE c.contype='p'), count(*) FILTER (WHERE c.contype='f')
		FROM pg_constraint c JOIN pg_namespace n ON n.oid=c.connamespace WHERE n.nspname=$1`, schema).Scan(&keyed, &foreign); err != nil {
		return mapError(err)
	}
	tables := len(snapshotTables) + 1 // writer
	if _, ok := have["instance_lease"]; !ok {
		tables--
	}
	if keyed != tables || foreign != foreignKeys {
		return fail("the tables declare %d primary keys and %d foreign keys, not %d and %d", keyed, foreign, tables, foreignKeys)
	}
	return nil
}
