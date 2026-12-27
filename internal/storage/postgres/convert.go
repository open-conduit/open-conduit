package postgres

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"iter"
	"math"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

var (
	_ storage.Dumper   = backend{}
	_ storage.Importer = backend{}
)

// dumpedTables is how a dump covers each table snapshotTables holds: the
// kind of record it reads it as, or what derives it. TestDumpCoversEveryTable
// holds snapshotTables to it, and the integrity check holds the schema to
// snapshotTables, so a new table can't be left out of a dump.
var dumpedTables = map[string]string{
	"metadata":            "the versions, which an import writes as its own",
	"event_sequence":      "the Counters' sequence",
	"scopes":              "Scope records",
	"works":               "Work records, and the columns derived from them",
	"correlations":        "the correlation keys of Work records",
	"events":              "Event records, and the columns derived from them",
	"event_tombstones":    "Event records marked Retired",
	"executions":          "Execution records, and the columns derived from them",
	"execution_artifacts": "the artifact refs of Execution records",
	"timer_versions":      "TimerVersion records",
	"timers":              "Timer records",
	"waits":               "Wait records",
	"kv":                  "KV records",
	"audit":               "Audit records",
	"instance_lease":      "the Counters' instance epoch and owner",
}

// Dump implements storage.Dumper. It verifies and indexes the snapshot as
// ReadSnapshot does, without a server, and reads each record back from the
// file in dump order, as stored: leases are not fenced.
func (backend) Dump(ctx context.Context, snapshot string, now time.Time, emit func(storage.Record) error) error {
	if emit == nil || now.IsZero() {
		return storage.ErrInvalid
	}
	f, err := os.Open(snapshot)
	if err != nil {
		return err
	}
	defer f.Close()
	s, err := indexSnapshot(f, now.UTC())
	if err != nil {
		return err
	}
	return s.dump(ctx, emit)
}

// parentFirst orders ids by depth, then ID, from each one's parent.
func parentFirst(ids []domain.ID, parent func(domain.ID) domain.ID) []domain.ID {
	depth := func(id domain.ID) int {
		d := 0
		for p := parent(id); p != "" && d <= len(ids); p = parent(p) {
			d++
		}
		return d
	}
	slices.SortStableFunc(ids, func(a, b domain.ID) int { return cmp.Compare(depth(a), depth(b)) })
	return ids
}

func (s *snapshotIndex) dump(ctx context.Context, emit func(storage.Record) error) error {
	if err := emit(storage.Record{Counters: &storage.Counters{Sequence: s.sequence, InstanceEpoch: s.instance.epoch, InstanceOwner: s.instance.owner}}); err != nil {
		return err
	}
	for _, id := range parentFirst(sortedIDs(s.scopes), func(id domain.ID) domain.ID { return s.scopes[id] }) {
		v, err := s.scope(id)
		if err != nil {
			return err
		}
		if err = emit(storage.Record{Scope: &v}); err != nil {
			return err
		}
	}
	for _, id := range parentFirst(sortedIDs(s.works), func(id domain.ID) domain.ID { return s.works[id].parent }) {
		v, err := s.work(id)
		if err != nil {
			return err
		}
		if err = emit(storage.Record{Work: &v}); err != nil {
			return err
		}
	}
	if err := dumpRows(s, "executions", 4, func(v domain.Execution) error { return emit(storage.Record{Execution: &v}) }); err != nil {
		return err
	}
	if err := s.dumpEvents(ctx, emit); err != nil {
		return err
	}
	if err := dumpRows(s, "waits", 4, func(v domain.Wait) error { return emit(storage.Record{Wait: &v}) }); err != nil {
		return err
	}
	for row, err := range s.tables["timer_versions"].from() {
		if err != nil {
			return err
		}
		if err = emit(storage.Record{TimerVersion: &storage.TimerVersion{ID: domain.ID(str(row[0])), Revision: domain.Revision(row[1].(int64))}}); err != nil {
			return err
		}
	}
	if err := dumpRows(s, "timers", 1, func(v domain.Timer) error { return emit(storage.Record{Timer: &v}) }); err != nil {
		return err
	}
	for row, err := range s.tables["kv"].from() {
		if err != nil {
			return err
		}
		if err = emit(storage.Record{KV: &storage.KVRecord{Namespace: str(row[0]), Key: string(row[1].([]byte)), Value: value(row)}}); err != nil {
			return err
		}
	}
	if err := dumpRows(s, "audit", 1, func(v domain.AuditRecord) error { return emit(storage.Record{Audit: &v}) }); err != nil {
		return err
	}
	return ctx.Err()
}

// dumpRows emits the record in column col of each row of table, in its order.
func dumpRows[T any](s *snapshotIndex, table string, col int, emit func(T) error) error {
	for row, err := range s.tables[table].from() {
		if err != nil {
			return err
		}
		v, err := decodeRecord[T](table, row[col])
		if err != nil {
			return err
		}
		if err = emit(v); err != nil {
			return err
		}
	}
	return nil
}

// dumpEvents emits every Event, live and retired, by sequence.
func (s *snapshotIndex) dumpEvents(ctx context.Context, emit func(storage.Record) error) error {
	next, stop := iter.Pull2(s.tables["event_tombstones"].from())
	defer stop()
	row, err, more := next()
	// retired emits the retired Events before a sequence.
	retired := func(before uint64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		for ; more; row, err, more = next() {
			if err != nil {
				return err
			}
			if uint64(row[3].(int64)) >= before {
				return nil
			}
			v, err := decodeRecord[domain.AcceptedEvent]("event_tombstones", row[4])
			if err != nil {
				return err
			}
			if err = emit(storage.Record{Event: &v}); err != nil {
				return err
			}
		}
		return nil
	}
	if err := dumpRows(s, "events", 12, func(v domain.AcceptedEvent) error {
		if err := retired(v.Sequence); err != nil {
			return err
		}
		return emit(storage.Record{Event: &v})
	}); err != nil {
		return err
	}
	return retired(math.MaxUint64)
}

// Import implements storage.Importer. It reads the whole dump once to check
// it, refusing a record whose identifier text PostgreSQL can't store, then
// writes it into the absent schema destination names in one transaction, as
// Restore does a snapshot: fenced, with the tenure ended, and nothing left
// there when it fails.
func (b backend) Import(ctx context.Context, destination string, now time.Time, dump storage.Dump) error {
	if now.IsZero() || dump == nil {
		return storage.ErrInvalid
	}
	if _, err := parseWith(destination, b.password); err != nil {
		return err
	}
	var check storage.DumpChecker
	if err := dump(func(r storage.Record) error {
		if err := check.Check(r); err != nil {
			return err
		}
		if !r.HoldsValidText() {
			return fmt.Errorf("postgres: %s holds identifier text that isn't UTF-8 or holds a NUL byte, which PostgreSQL can't store: %w", r, storage.ErrInvalid)
		}
		if r.Counters != nil && r.Counters.Sequence > maxSequence {
			return fmt.Errorf("postgres: sequence %d is beyond what it can store: %w", r.Counters.Sequence, storage.ErrInvalid)
		}
		return ctx.Err()
	}); err != nil {
		return err
	}
	if err := check.Done(); err != nil {
		return err
	}
	return b.intoAbsent(ctx, destination, now, func(_ *sql.Conn, tx *sql.Tx) error {
		// The records are written at this binary's format, whatever the
		// source stored them at.
		if _, err := tx.ExecContext(ctx, "INSERT INTO metadata(key,value) VALUES('schema_version',$1),('record_format',$2)",
			strconv.FormatUint(uint64(SchemaVersion), 10), strconv.FormatUint(uint64(RecordFormat), 10)); err != nil {
			return mapError(err)
		}
		t := importing(ctx, tx, now)
		defer func() { t.live = false }()
		var again storage.DumpChecker
		if err := t.speaking(dump)(func(r storage.Record) error {
			if err := again.Check(r); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := t.importRecord(r); err != nil {
				return fmt.Errorf("postgres: importing %s: %w", r, err)
			}
			return nil
		}); err != nil {
			return err
		}
		if again.Records() != check.Records() {
			return fmt.Errorf("postgres: the dump held %d records when read again, not %d: %w", again.Records(), check.Records(), storage.ErrInvalid)
		}
		return nil
	})
}

// importing is the transaction an import writes its records in. It keeps no
// lookups: an import reads nothing back, and each row it wrote would stay in
// memory and be gone through again at every later write, so that twice the
// Events took four times as long.
func importing(ctx context.Context, tx querier, now time.Time) *transaction {
	return &transaction{tx: tx, ctx: ctx, now: now.UTC(), live: true, noLookups: true}
}

// speaking is dump with a statement sent on t's session every quarter of
// idleTimeout while it runs, so that the server doesn't end the session
// however long the source takes to give a record: SQLite's verifies and
// copies its whole snapshot before it gives the first. Nothing else may use
// t meanwhile but emit, which never runs beside such a statement.
//
// The limit stays, where mayIdle would lift it, because an import holds a
// lock: the one on the schema it writes. Were its host cut off with no
// limit, the server would keep that lock until TCP gave up, and a second try
// at the schema would wait for it.
func (t *transaction) speaking(dump storage.Dump) storage.Dump {
	return func(emit func(storage.Record) error) error {
		var mu sync.Mutex
		tick := time.NewTicker(idleTimeout / 4)
		defer tick.Stop()
		stop, stopped := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopped)
			for {
				select {
				case <-stop:
					return
				case <-tick.C:
				}
				mu.Lock()
				_, err := t.exec("SELECT 1")
				mu.Unlock()
				if err != nil {
					// t keeps the error, so the next record fails with it.
					return
				}
			}
		}()
		defer func() {
			close(stop)
			<-stopped
		}()
		if err := dump(func(r storage.Record) error {
			mu.Lock()
			defer mu.Unlock()
			return emit(r)
		}); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		return t.usable()
	}
}

// importRecord writes r's row as it stands, with the columns a write keeps
// beside the record.
func (t *transaction) importRecord(r storage.Record) error {
	var err error
	switch r.Kind() {
	case storage.RecordCounters:
		c := r.Counters
		if _, err = t.exec("UPDATE event_sequence SET last=$1", int64(c.Sequence)); err != nil {
			return err
		}
		if c.InstanceEpoch > 0 {
			_, err = t.exec("INSERT INTO instance_lease(id, owner, epoch, expires_at) VALUES (1, $1, $2, NULL)", c.InstanceOwner, int64(c.InstanceEpoch))
		}
	case storage.RecordScope:
		err = t.insertRecord("INSERT INTO scopes(id,parent_id,record) VALUES($1,$2,$3)", r.Scope, string(r.Scope.ID), nullable(r.Scope.ParentID))
	case storage.RecordWork:
		w := *r.Work
		if err = t.writeWork(w, false); err != nil {
			return err
		}
		for _, k := range w.CorrelationKeys {
			if _, err = t.exec("INSERT INTO correlations(source,external_id,work_id) VALUES($1,$2,$3)", k.Source, k.ExternalID, string(w.ID)); err != nil {
				return err
			}
		}
	case storage.RecordExecution:
		err = t.writeExecution(*r.Execution, false)
	case storage.RecordEvent:
		a := *r.Event
		if a.Retired {
			err = t.insertRecord("INSERT INTO event_tombstones(id,source,delivery_id,sequence,record) VALUES($1,$2,$3,$4,$5)", &a,
				string(a.Event.ID), a.Event.Source, a.Event.DeliveryID, int64(a.Sequence))
		} else {
			err = t.writeEvent(a, true)
		}
	case storage.RecordWait:
		v := r.Wait
		err = t.insertRecord("INSERT INTO waits(id,work_id,execution_id,active,record) VALUES($1,$2,$3,$4,$5)", v,
			string(v.ID), string(v.WorkID), string(v.ExecutionID), v.State == domain.WaitActive)
	case storage.RecordTimerVersion:
		_, err = t.exec("INSERT INTO timer_versions(id,revision) VALUES($1,$2)", string(r.TimerVersion.ID), int64(r.TimerVersion.Revision))
	case storage.RecordTimer:
		err = t.insertRecord("INSERT INTO timers(id,record) VALUES($1,$2)", r.Timer, string(r.Timer.ID))
	case storage.RecordKV:
		value := r.KV.Value
		if value == nil {
			value = []byte{}
		}
		_, err = t.exec("INSERT INTO kv(namespace,key,value) VALUES($1,$2,$3)", r.KV.Namespace, []byte(r.KV.Key), value)
	case storage.RecordAudit:
		err = t.insertRecord("INSERT INTO audit(sequence,record) VALUES($1,$2)", r.Audit, int64(r.Audit.Sequence))
	default:
		return fmt.Errorf("%s: %w", r, storage.ErrInvalid)
	}
	return err
}

// insertRecord runs query with args and record, encoded, as its last
// argument.
func (t *transaction) insertRecord(query string, record any, args ...any) error {
	b, err := encode(record)
	if err != nil {
		return err
	}
	_, err = t.exec(query, append(args, b)...)
	return err
}
