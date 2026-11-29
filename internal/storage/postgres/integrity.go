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
//     sequence used, and the audit ledger chaining from its first record.
//
// It can't see damage beneath the rows: a corrupt page or index is the
// server's to find (data checksums, the amcheck extension), and keys and
// foreign keys the server enforces itself.
func (s *Store) IntegrityCheck(ctx context.Context) error {
	return integrityCheck(ctx, s.db, s.loc.schema)
}

func integrityCheck(ctx context.Context, db *sql.DB, schema string) error {
	tx, err := db.BeginTx(context.WithoutCancel(ctx), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return mapError(err)
	}
	defer tx.Rollback()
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
	d, parseErr := parseDump(r)
	stopped := errors.New("postgres: the integrity check stopped reading")
	r.CloseWithError(stopped)
	if err := <-done; err != nil && !errors.Is(err, stopped) {
		return err
	}
	if parseErr != nil {
		return fmt.Errorf("postgres: integrity check failed: %w", parseErr)
	}
	if _, err = verifyDump(d); err != nil {
		return fmt.Errorf("postgres: integrity check failed: %w", err)
	}
	return nil
}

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
	var unique bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_indexes WHERE schemaname=$1 AND indexname='one_active_attempt' AND indexdef LIKE 'CREATE UNIQUE INDEX%')`, schema).Scan(&unique); err != nil {
		return mapError(err)
	}
	if !unique {
		return fail("the unique index one_active_attempt is missing")
	}
	return nil
}

// verifyDump decodes a dump's records and checks what must hold across them,
// returning the decoded state.
func verifyDump(d *dump) (*snapshotState, error) {
	s, err := decodeState(d)
	if err != nil {
		return nil, err
	}
	live := map[domain.ID]bool{}
	var highest uint64
	sequences := map[uint64]bool{}
	for _, a := range s.events {
		live[a.Event.ID] = true
		sequences[a.Sequence] = true
		highest = max(highest, a.Sequence)
	}
	for _, a := range s.tombstones {
		if live[a.Event.ID] || sequences[a.Sequence] {
			return nil, fmt.Errorf("%w: Event %s is both live and retired", errSnapshot, a.Event.ID)
		}
		highest = max(highest, a.Sequence)
	}
	if len(d.rows["event_sequence"]) != 1 {
		return nil, fmt.Errorf("%w: the sequence counter is missing", errSnapshot)
	}
	if s.sequence < highest {
		return nil, fmt.Errorf("%w: the sequence counter %d is behind sequence %d", errSnapshot, s.sequence, highest)
	}
	for _, r := range d.rows["timer_versions"] {
		if r[1].(int64) <= 0 {
			return nil, fmt.Errorf("%w: timer %s has version %d", errSnapshot, str(r[0]), r[1])
		}
	}
	if _, _, err := domain.VerifyAuditChain(0, "", s.audit); err != nil {
		return nil, fmt.Errorf("%w: %v", errSnapshot, err)
	}
	if err := checkKeys(d, s); err != nil {
		return nil, err
	}
	return s, nil
}

// checkKeys holds a dump to the keys, references and checks its tables
// declare, so a snapshot that verifies is one Restore can load: the server
// enforces them on live state, and nothing does on a file.
func checkKeys(d *dump, s *snapshotState) error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{errSnapshot}, args...)...)
	}
	unique := func(table string, key func(dumpRow) string) error {
		seen := map[string]bool{}
		for _, r := range d.rows[table] {
			k := key(r)
			if seen[k] {
				return bad("%s has two rows keyed %q", table, k)
			}
			seen[k] = true
		}
		return nil
	}
	col := func(i int) func(dumpRow) string { return func(r dumpRow) string { return fmt.Sprint(r[i]) } }
	cols := func(is ...int) func(dumpRow) string {
		return func(r dumpRow) string {
			parts := make([]string, len(is))
			for j, i := range is {
				parts[j] = fmt.Sprint(r[i])
			}
			return fmt.Sprint(parts)
		}
	}
	for _, u := range []struct {
		table string
		key   func(dumpRow) string
	}{
		{"metadata", col(0)}, {"event_sequence", col(0)}, {"scopes", col(0)}, {"works", col(0)},
		{"correlations", cols(0, 1)}, {"events", col(0)}, {"events", col(1)}, {"events", cols(2, 3)},
		{"event_tombstones", col(0)}, {"event_tombstones", col(3)}, {"event_tombstones", cols(1, 2)},
		{"executions", col(0)}, {"executions", cols(1, 2)}, {"execution_artifacts", cols(0, 1)},
		{"timer_versions", col(0)}, {"timers", col(0)}, {"waits", col(0)}, {"kv", cols(0, 1)},
		{"audit", col(0)}, {"instance_lease", col(0)},
	} {
		if err := unique(u.table, u.key); err != nil {
			return err
		}
	}
	for _, r := range d.rows["event_sequence"] {
		if r[0].(int64) != 1 || r[1].(int64) < 0 {
			return bad("the sequence counter row is %v", r)
		}
	}
	for _, sc := range s.scopes {
		if _, ok := s.scopes[sc.ParentID]; sc.ParentID != "" && !ok {
			return bad("scope %s names a parent it lacks", sc.ID)
		}
	}
	for _, w := range s.works {
		if _, ok := s.scopes[w.ScopeID]; !ok {
			return bad("Work %s names a scope it lacks", w.ID)
		}
		if _, ok := s.works[w.ParentID]; w.ParentID != "" && !ok {
			return bad("Work %s names a parent it lacks", w.ID)
		}
	}
	for _, a := range append(append([]domain.AcceptedEvent{}, s.events...), s.tombstones...) {
		if a.Sequence == 0 {
			return bad("Event %s has no sequence", a.Event.ID)
		}
	}
	active := map[domain.ID]bool{}
	for _, x := range s.executions {
		if _, ok := s.works[x.WorkID]; !ok {
			return bad("attempt %s names Work it lacks", x.ID)
		}
		if x.Attempt == 0 {
			return bad("attempt %s has no number", x.ID)
		}
		if !x.State.Terminal() {
			if active[x.WorkID] {
				return bad("Work %s has two live attempts", x.WorkID)
			}
			active[x.WorkID] = true
		}
	}
	versioned := map[string]bool{}
	for _, v := range d.rows["timer_versions"] {
		versioned[str(v[0])] = true
	}
	for _, r := range d.rows["timers"] {
		if !versioned[str(r[0])] {
			return bad("timer %s has no version", str(r[0]))
		}
	}
	for _, w := range s.waits {
		if _, ok := s.works[w.WorkID]; !ok {
			return bad("wait %s names Work it lacks", w.ID)
		}
		if _, ok := s.executions[w.ExecutionID]; !ok {
			return bad("wait %s names an attempt it lacks", w.ID)
		}
	}
	for _, r := range d.rows["kv"] {
		if str(r[0]) == "" || len(r[1].([]byte)) == 0 {
			return bad("a KV entry has an empty namespace or key")
		}
	}
	for _, r := range d.rows["instance_lease"] {
		if r[0].(int64) != 1 || str(r[1]) == "" || r[2].(int64) <= 0 {
			return bad("the instance lease row is %v", r)
		}
	}
	return nil
}
