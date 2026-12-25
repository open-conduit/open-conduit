package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

var (
	_ storage.Dumper   = backend{}
	_ storage.Importer = backend{}
)

// dumpedTables is how a dump covers each table that holds state: the kind
// of record it reads it as, or what derives it. TestDumpCoversEveryTable
// holds the schema to it, so a new table can't be left out of a dump.
var dumpedTables = map[string]string{
	"metadata":            "the versions, which an import writes as its own",
	"scopes":              "Scope records",
	"works":               "Work records",
	"correlations":        "the correlation keys of Work records",
	"events":              "Event records",
	"event_tombstones":    "Event records marked Retired",
	"executions":          "Execution records",
	"execution_artifacts": "the artifact refs of Execution records, kept by triggers",
	"execution_index":     "the scope, state and creation of Execution records, kept by triggers",
	"timer_versions":      "TimerVersion records",
	"timers":              "Timer records",
	"waits":               "Wait records",
	"kv":                  "KV records",
	"audit":               "Audit records",
	"instance_lease":      "the Counters' instance epoch and owner",
	"sqlite_sequence":     "the Counters' sequence",
}

// parentFirst lists a table's records parent first, by depth and then ID, as
// dump order has Scopes and Works.
func parentFirst(table string) string {
	return `WITH RECURSIVE d(id, depth) AS (SELECT id, 0 FROM ` + table + ` WHERE parent_id IS NULL ` +
		`UNION ALL SELECT c.id, d.depth+1 FROM ` + table + ` c JOIN d ON c.parent_id=d.id) ` +
		`SELECT t.record FROM ` + table + ` t JOIN d ON d.id=t.id ORDER BY d.depth, t.id`
}

// Dump implements storage.Dumper. It copies the snapshot as Restore does,
// opens the copy raised to this binary's versions and not fenced, and reads
// every table in dump order in one transaction.
func (backend) Dump(ctx context.Context, snapshot string, now time.Time, emit func(storage.Record) error) error {
	if emit == nil || now.IsZero() {
		return storage.ErrInvalid
	}
	abs, err := filepath.Abs(snapshot)
	if err != nil {
		return err
	}
	if err = verifySnapshot(ctx, abs); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(abs), ".sqlite-dump-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	s, err := openCopy(ctx, abs, filepath.Join(tmp, "conduit.db"))
	if err != nil {
		return err
	}
	err = s.readCopy(ctx, now, func(t *transaction) error { return dumpTx(t, emit) })
	return errors.Join(err, s.Close())
}

// readCopy calls fn once in one read transaction on a copy nothing else can
// reach. Unlike View it is never rerun, even under the rerun tag, since fn
// hands each record to a caller as it reads it; and fn gets the transaction
// itself, whose raw queries a dump needs. Nothing it does is kept.
func (s *Store) readCopy(ctx context.Context, now time.Time, fn func(*transaction) error) error {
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
	t := &transaction{conn: conn, caller: ctx, ctx: work, now: now.UTC(), live: true}
	defer func() { t.live = false }()
	return fn(t)
}

// dumpTx emits every record t reads, in dump order.
func dumpTx(t *transaction, emit func(storage.Record) error) error {
	var c storage.Counters
	if err := t.queryRow("SELECT coalesce((SELECT seq FROM sqlite_sequence WHERE name='events'),0)").Scan(&c.Sequence); err != nil {
		return mapError(err)
	}
	switch err := t.queryRow("SELECT owner, epoch FROM instance_lease WHERE id=1").Scan(&c.InstanceOwner, &c.InstanceEpoch); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return mapError(err)
	}
	if err := emit(storage.Record{Counters: &c}); err != nil {
		return err
	}
	each := func(query string, record func([]byte) (storage.Record, error)) error {
		rows, err := t.query(query)
		if err != nil {
			return mapError(err)
		}
		defer rows.Close()
		for rows.Next() {
			var b []byte
			if err := rows.Scan(&b); err != nil {
				return mapError(err)
			}
			r, err := record(b)
			if err != nil {
				return err
			}
			if err := emit(r); err != nil {
				return err
			}
		}
		return mapError(rows.Err())
	}
	steps := []struct {
		query  string
		record func([]byte) (storage.Record, error)
	}{
		{parentFirst("scopes"), decoded(func(v *domain.Scope) storage.Record { return storage.Record{Scope: v} })},
		{parentFirst("works"), decoded(func(v *domain.Work) storage.Record { return storage.Record{Work: v} })},
		{"SELECT record FROM executions ORDER BY id", decoded(func(v *domain.Execution) storage.Record { return storage.Record{Execution: v} })},
		{"SELECT record FROM (SELECT sequence AS s, record FROM events UNION ALL SELECT " + tombstoneSequence + " AS s, record FROM event_tombstones) ORDER BY s",
			decoded(func(v *domain.AcceptedEvent) storage.Record { return storage.Record{Event: v} })},
		{"SELECT record FROM waits ORDER BY id", decoded(func(v *domain.Wait) storage.Record { return storage.Record{Wait: v} })},
		{"SELECT json_object('ID', id, 'Revision', revision) FROM timer_versions ORDER BY id",
			decoded(func(v *storage.TimerVersion) storage.Record { return storage.Record{TimerVersion: v} })},
		{"SELECT record FROM timers ORDER BY id", decoded(func(v *domain.Timer) storage.Record { return storage.Record{Timer: v} })},
	}
	for _, step := range steps {
		if err := each(step.query, step.record); err != nil {
			return err
		}
	}
	rows, err := t.query("SELECT namespace, CAST(key AS BLOB), value FROM kv ORDER BY namespace, key")
	if err != nil {
		return mapError(err)
	}
	for rows.Next() {
		var ns string
		var key, value []byte
		if err := rows.Scan(&ns, &key, &value); err != nil {
			rows.Close()
			return mapError(err)
		}
		if value == nil {
			value = []byte{}
		}
		if err := emit(storage.Record{KV: &storage.KVRecord{Namespace: ns, Key: string(key), Value: value}}); err != nil {
			rows.Close()
			return err
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return mapError(err)
	}
	return each("SELECT record FROM audit ORDER BY sequence", decoded(func(v *domain.AuditRecord) storage.Record { return storage.Record{Audit: v} }))
}

// decoded decodes a record's JSON as reads do and wraps it.
func decoded[T any](wrap func(*T) storage.Record) func([]byte) (storage.Record, error) {
	return func(b []byte) (storage.Record, error) {
		v := new(T)
		if err := json.Unmarshal(b, v); err != nil {
			return storage.Record{}, fmt.Errorf("sqlite: a stored record doesn't decode: %w", err)
		}
		normalize(v)
		return wrap(v), nil
	}
}

// Import implements storage.Importer. It writes the dump into a private
// database beside destination, in one transaction that ends by fencing every
// Execution lease and the tenure, then publishes the file at destination,
// which must be absent. Nothing is left at destination when it fails.
//
// Records are JSON here, which can't keep identifier text that isn't UTF-8,
// so it refuses what storage.Record.HoldsValidText refuses, as a write today
// would.
func (backend) Import(ctx context.Context, destination string, now time.Time, dump storage.Dump) (err error) {
	if now.IsZero() || dump == nil {
		return storage.ErrInvalid
	}
	if err = absolute(destination); err != nil {
		return err
	}
	if _, err = os.Lstat(destination); err == nil {
		return os.ErrExist
	} else if !os.IsNotExist(err) {
		return err
	}
	var check storage.DumpChecker
	if err = dump(func(r storage.Record) error {
		if err := check.Check(r); err != nil {
			return err
		}
		if !r.HoldsValidText() {
			return fmt.Errorf("sqlite: %s holds identifier text that isn't UTF-8 or holds a NUL byte: %w", r, storage.ErrInvalid)
		}
		if deep, err := tooDeep(r); err != nil {
			return err
		} else if deep {
			return fmt.Errorf("sqlite: %s holds JSON nested deeper than the %d levels SQLite can read: %w", r, maxJSONDepth, storage.ErrInvalid)
		}
		return ctx.Err()
	}); err != nil {
		return err
	}
	if err = check.Done(); err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(destination), ".sqlite-import-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	temporary := filepath.Join(tmp, "conduit.db")
	s, err := Open(ctx, temporary)
	if err != nil {
		return err
	}
	err = s.lease(ctx, now.UTC(), func(t *transaction) error {
		var again storage.DumpChecker
		if err := dump(func(r storage.Record) error {
			if err := again.Check(r); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			return t.importRecord(r)
		}); err != nil {
			return err
		}
		if again.Records() != check.Records() {
			return fmt.Errorf("sqlite: the dump held %d records when read again, not %d: %w", again.Records(), check.Records(), storage.ErrInvalid)
		}
		if err := t.fenceExecutions(now.UTC()); err != nil {
			return err
		}
		_, err := t.exec(`UPDATE instance_lease SET expires_at=NULL WHERE id=1`)
		return err
	})
	if err == nil {
		_, err = s.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	}
	if closeErr := s.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = verifySnapshot(ctx, temporary); err != nil {
		return err
	}
	return publishFile(temporary, destination)
}

// importRecord writes r's row as it stands, with the columns a write keeps
// beside the record.
func (t *transaction) importRecord(r storage.Record) error {
	var err error
	switch r.Kind() {
	case storage.RecordCounters:
		c := r.Counters
		if c.Sequence > 1<<63-1 {
			return fmt.Errorf("sqlite: sequence %d is beyond what it can store: %w", c.Sequence, storage.ErrInvalid)
		}
		if _, err = t.exec("INSERT INTO sqlite_sequence(name, seq) VALUES('events', ?)", int64(c.Sequence)); err != nil {
			return err
		}
		if c.InstanceEpoch > 0 {
			_, err = t.exec("INSERT INTO instance_lease(id, owner, epoch, expires_at) VALUES(1, ?, ?, NULL)", c.InstanceOwner, int64(c.InstanceEpoch))
		}
	case storage.RecordScope:
		err = t.insert("INSERT INTO scopes(id,parent_id,record) VALUES(?,?,?)", r.Scope, r.Scope.ID, nullable(r.Scope.ParentID))
	case storage.RecordWork:
		w := r.Work
		if err = t.insert("INSERT INTO works(id,scope_id,parent_id,record) VALUES(?,?,?,?)", w, w.ID, w.ScopeID, nullable(w.ParentID)); err != nil {
			return err
		}
		for _, k := range w.CorrelationKeys {
			if _, err = t.exec("INSERT INTO correlations(source,external_id,work_id) VALUES(?,?,?)", k.Source, k.ExternalID, w.ID); err != nil {
				return err
			}
		}
	case storage.RecordExecution:
		err = t.writeExecution(*r.Execution, false)
	case storage.RecordEvent:
		a := r.Event
		if a.Retired {
			err = t.insert("INSERT INTO event_tombstones(id,source,delivery_id,record) VALUES(?,?,?,?)", a, a.Event.ID, a.Event.Source, a.Event.DeliveryID)
		} else {
			err = t.insert("INSERT INTO events(sequence,id,source,delivery_id,record) VALUES(?,?,?,?,?)", a, int64(a.Sequence), a.Event.ID, a.Event.Source, a.Event.DeliveryID)
		}
	case storage.RecordWait:
		err = t.insert("INSERT INTO waits(id,work_id,execution_id,record) VALUES(?,?,?,?)", r.Wait, r.Wait.ID, r.Wait.WorkID, r.Wait.ExecutionID)
	case storage.RecordTimerVersion:
		_, err = t.exec("INSERT INTO timer_versions(id,revision) VALUES(?,?)", r.TimerVersion.ID, int64(r.TimerVersion.Revision))
	case storage.RecordTimer:
		err = t.insert("INSERT INTO timers(id,record) VALUES(?,?)", r.Timer, r.Timer.ID)
	case storage.RecordKV:
		value := r.KV.Value
		if value == nil {
			value = []byte{}
		}
		_, err = t.exec("INSERT INTO kv(namespace,key,value) VALUES(?,?,?)", r.KV.Namespace, r.KV.Key, value)
	case storage.RecordAudit:
		err = t.insert("INSERT INTO audit(sequence,record) VALUES(?,?)", r.Audit, int64(r.Audit.Sequence))
	default:
		return fmt.Errorf("sqlite: %s: %w", r, storage.ErrInvalid)
	}
	if err != nil {
		return fmt.Errorf("sqlite: importing %s: %w", r, err)
	}
	return nil
}

// maxJSONDepth is how deep SQLite's JSON functions, which the indexes and
// triggers read records with, parse.
const maxJSONDepth = 1000

// tooDeep reports whether r's record, encoded as it would be stored, nests
// deeper than SQLite can read. Another backend may have stored such a
// record before writes were bounded (storage.MaxPayloadDepth).
func tooDeep(r storage.Record) (bool, error) {
	var record any
	switch r.Kind() {
	case storage.RecordScope:
		record = r.Scope
	case storage.RecordWork:
		record = r.Work
	case storage.RecordExecution:
		record = r.Execution
	case storage.RecordEvent:
		record = r.Event
	case storage.RecordTimer:
		record = r.Timer
	default:
		return false, nil
	}
	b, err := encode(record)
	if err != nil {
		return false, err
	}
	return storage.JSONDeeper(b, maxJSONDepth), nil
}

// insert runs query with args and record, encoded, as its last argument.
func (t *transaction) insert(query string, record any, args ...any) error {
	b, err := encode(record)
	if err != nil {
		return err
	}
	_, err = t.exec(query, append(args, b)...)
	return err
}
