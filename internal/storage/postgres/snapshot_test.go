package postgres_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

var snapshotNow = time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)

// reads is every read the storage contract offers, over the Work, scopes,
// Event types and KV namespaces the state holds, as JSON.
func reads(tx storage.Tx, namespaces []string) (string, error) {
	out := map[string]any{}
	put := func(name string, v any, err error) {
		if err != nil {
			out[name] = "error: " + err.Error()
			return
		}
		out[name] = v
	}
	works, err := tx.ListWorks()
	if err != nil {
		return "", err
	}
	scopes, err := tx.ListScopes()
	if err != nil {
		return "", err
	}
	events, err := tx.Events(0, 0)
	if err != nil {
		return "", err
	}
	put("works", works, nil)
	put("scopes", scopes, nil)
	put("events", events, nil)
	v, err := tx.LiveWorks()
	put("live_works", v, err)
	tomb, err := tx.Tombstones(0, 0)
	put("tombstones", tomb, err)
	un, err := tx.UnroutedEvents(0, 2)
	put("unrouted", un, err)
	seq, err := tx.LatestSequence()
	put("sequence", seq, err)
	xs, err := tx.ListExecutions("")
	put("executions", xs, err)
	live, err := tx.LiveExecutions()
	put("live_executions", live, err)
	timers, err := tx.ListTimers()
	put("timers", timers, err)
	waits, err := tx.ListWaits("")
	put("waits", waits, err)
	active, err := tx.ActiveWaits()
	put("active_waits", active, err)
	audit, err := tx.AuditRecords(0, 0)
	put("audit", audit, err)
	var ids []string
	for _, x := range xs {
		for _, r := range x.AllArtifacts() {
			ids = append(ids, r.ID)
			h, err := tx.ArtifactHolders(r.ID)
			put("holders/"+r.ID, h, err)
		}
	}
	if len(ids) > 0 {
		r, err := tx.ReferencedArtifacts(ids)
		put("referenced", r, err)
	}
	for _, w := range works {
		e, err := tx.WorkEvents(w.ID, 0, 0)
		put("work_events/"+string(w.ID), e, err)
		x, err := tx.ListExecutions(w.ID)
		put("work_executions/"+string(w.ID), x, err)
		ws, err := tx.ListWaits(w.ID)
		put("work_waits/"+string(w.ID), ws, err)
		in, err := tx.UnroutedInput(storage.InputTarget{Work: w.ID, Keys: w.CorrelationKeys}, 0, 0)
		put("input/"+string(w.ID), in, err)
		for _, k := range w.CorrelationKeys {
			c, err := tx.WorkByCorrelation(k)
			put("correlation/"+k.Source+"/"+k.ExternalID, c, err)
		}
		for _, order := range []storage.WorkOrder{storage.WorkCreated, storage.WorkCreatedDesc, storage.WorkUpdated, storage.WorkUpdatedDesc} {
			q := storage.WorkQuery{Order: order, States: []domain.WorkState{w.State}, ScopeID: w.ScopeID, Limit: 3}
			page, err := tx.QueryWorks(q)
			put(fmt.Sprintf("query/%s/%s", w.ID, order), page, err)
		}
	}
	all := storage.WorkQuery{}
	n, err := tx.CountWorks(all)
	put("count", n, err)
	f, err := tx.WorkFacets(all)
	put("facets", f, err)
	for _, s := range scopes {
		e, err := tx.ScopeEvents([]domain.ID{s.ID}, 0, 0)
		put("scope_events/"+string(s.ID), e, err)
	}
	for _, e := range append(events, tomb...) {
		got, err := tx.Event(e.Event.ID)
		put("event/"+string(e.Event.ID), got, err)
		got, err = tx.EventByDelivery(e.Event.Source, e.Event.DeliveryID)
		put("delivery/"+string(e.Event.ID), got, err)
		typed, err := tx.TypeEvents(e.Event.Type, nil, 0, 0)
		put("type/"+e.Event.Type, typed, err)
		ofType, err := tx.UnroutedOfType([]string{e.Event.Type})
		put("unrouted_type/"+e.Event.Type, ofType, err)
	}
	for _, ns := range namespaces {
		l, err := tx.List(ns, "")
		put("kv/"+ns, l, err)
		for _, e := range l {
			g, err := tx.Get(ns, e.Key)
			put("kv/"+ns+"/"+e.Key, g, err)
		}
	}
	b, err := json.MarshalIndent(out, "", " ")
	return string(b), err
}

func namespacesOf(t *testing.T, location string) []string {
	t.Helper()
	db, err := sql.Open("pgx", location)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT DISTINCT namespace FROM kv ORDER BY 1")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var ns string
		if err := rows.Scan(&ns); err != nil {
			t.Fatal(err)
		}
		out = append(out, ns)
	}
	return out
}

// ReadSnapshot answers every read as the state Restore publishes from the
// same snapshot does, over the state each shared storage case leaves.
func TestReadSnapshotReadsAsTheRestoredStore(t *testing.T) {
	testDSN(t)
	ctx := context.Background()
	for _, c := range conformance.StorageCases() {
		t.Run(c.Name, func(t *testing.T) {
			location := freshLocation(t)
			s, err := postgres.Open(ctx, location)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			// The case's own verdict is the storage suite's; here it only
			// leaves state behind.
			_ = c.Check(s)
			snapshot := filepath.Join(t.TempDir(), "snapshot")
			if err := s.Snapshot(ctx, snapshot, nil); err != nil {
				t.Fatal(err)
			}
			restored := freshLocation(t)
			if err := postgres.Backend.Restore(ctx, snapshot, restored, snapshotNow); err != nil {
				t.Fatal(err)
			}
			namespaces := namespacesOf(t, restored)
			var fromSnapshot, fromStore string
			if err := postgres.Backend.ReadSnapshot(ctx, snapshot, snapshotNow, func(tx storage.Tx) (err error) {
				fromSnapshot, err = reads(tx, namespaces)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			db, err := postgres.Backend.Open(ctx, restored)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.View(ctx, func(tx storage.Tx) (err error) {
				fromStore, err = reads(tx, namespaces)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if fromSnapshot != fromStore {
				t.Fatalf("the snapshot read differs from the restored store's:\nsnapshot: %s\nstore: %s", fromSnapshot, fromStore)
			}
		})
	}
}

// A snapshot that isn't whole is refused before anything reaches the
// destination, by Restore and ReadSnapshot alike.
func TestDamagedSnapshotIsRefused(t *testing.T) {
	testDSN(t)
	ctx := context.Background()
	location := freshLocation(t)
	s, err := postgres.Open(ctx, location)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Transact(ctx, storage.Guard{Now: snapshotNow}, func(tx storage.Tx) error { return tx.Put("test.kv", "k", []byte("value")) }); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(t.TempDir(), "snapshot")
	if err := s.Snapshot(ctx, snapshot, nil); err != nil {
		t.Fatal(err)
	}
	whole, err := os.ReadFile(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	damage := map[string][]byte{
		"truncated":    whole[:len(whole)/2],
		"byte changed": bytes.Replace(whole, []byte(`"test.kv"`), []byte(`"test.kx"`), 1),
		"appended":     append(append([]byte{}, whole...), []byte("{}\n")...),
		"empty":        nil,
	}
	for name, b := range damage {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "snapshot")
			if err := os.WriteFile(path, b, 0o600); err != nil {
				t.Fatal(err)
			}
			destination := freshLocation(t)
			if err := postgres.Backend.Restore(ctx, path, destination, snapshotNow); err == nil {
				t.Fatal("restored a damaged snapshot")
			}
			if present, err := postgres.Backend.Present(ctx, destination); err != nil || present {
				t.Fatalf("a refused restore left state (%v)", err)
			}
			if err := postgres.Backend.ReadSnapshot(ctx, path, snapshotNow, func(storage.Tx) error { return nil }); err == nil {
				t.Fatal("read a damaged snapshot")
			}
		})
	}
}

// A restore never shares a schema with other tables.
func TestRestoreRefusesASchemaWithOtherTables(t *testing.T) {
	testDSN(t)
	ctx := context.Background()
	s, err := postgres.Open(ctx, freshLocation(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	snapshot := filepath.Join(t.TempDir(), "snapshot")
	if err := s.Snapshot(ctx, snapshot, nil); err != nil {
		t.Fatal(err)
	}
	destination := freshLocation(t)
	raw(t, testDSN(t), "CREATE SCHEMA "+schemaOf(t, destination), "CREATE TABLE "+schemaOf(t, destination)+".theirs (id int)")
	if err := postgres.Backend.Restore(ctx, snapshot, destination, snapshotNow); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("restore into a schema with other tables: %v", err)
	}
	if _, err := postgres.Backend.Present(ctx, destination); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("a schema with only other tables: %v", err)
	}
}

// A large snapshot restores through COPY, table by table, and every row
// arrives.
func TestLargeSnapshotRestores(t *testing.T) {
	testDSN(t)
	ctx := context.Background()
	const rows = 100_000
	snapshot := filepath.Join(t.TempDir(), "snapshot")
	f, err := os.Create(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(postgres.WriteGeneratedSnapshot(f, rows), f.Close()); err != nil {
		t.Fatal(err)
	}
	destination := freshLocation(t)
	if err := postgres.Backend.Restore(ctx, snapshot, destination, snapshotNow); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("pgx", destination)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM kv WHERE namespace='lockstep.kv'").Scan(&n); err != nil || n != rows {
		t.Fatalf("%d rows restored, %v; want %d", n, err, rows)
	}
	s, err := postgres.Backend.Open(ctx, destination)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.IntegrityCheck(ctx); err != nil {
		t.Fatalf("the restored state's integrity check: %v", err)
	}
}

// What the stream can't see without a set of keys, the integrity check asks
// the server: an Event both live and retired, a key the tables no longer
// declare, and the index that admits one live attempt for a Work, gone or
// no longer unique.
func TestIntegrityCheckAsksTheServer(t *testing.T) {
	testDSN(t)
	ctx := context.Background()
	for name, want := range map[string]struct{ damage, says string }{
		"live_and_retired":     {`INSERT INTO event_tombstones SELECT id, source, delivery_id, sequence, convert_to(jsonb_set(convert_from(record, 'UTF8')::jsonb, '{Retired}', 'true')::text, 'UTF8') FROM events LIMIT 1`, "both live and retired"},
		"foreign_key_gone":     {`ALTER TABLE works DROP CONSTRAINT works_scope_id_fkey`, "foreign keys"},
		"attempt_state_stale":  {`UPDATE executions SET state = 'failed'`, "the executions row attempt doesn't agree"},
		"attempt_scope_stale":  {`UPDATE executions SET scope_id = 'elsewhere'`, "the executions row attempt doesn't agree"},
		"attempt_time_missing": {`UPDATE executions SET created_at = NULL`, "the executions row attempt doesn't agree"},
		"timer_off_its_line":   {`UPDATE timer_versions SET revision = revision + 5`, "isn't its version"},
		"unique_index_gone":    {`DROP INDEX one_active_attempt`, "one_active_attempt is missing"},
		"index_not_unique":     {`DO $$ BEGIN DROP INDEX one_active_attempt; CREATE INDEX one_active_attempt ON executions(work_id) WHERE active; END $$`, "one_active_attempt is missing"},
	} {
		t.Run(name, func(t *testing.T) {
			location := freshLocation(t)
			s, err := postgres.Open(ctx, location)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			c := conformance.NewClock()
			if err := s.Transact(ctx, storage.Guard{Now: c.Now()}, func(tx storage.Tx) error {
				if err := tx.PutScope(domain.Scope{ID: "scope", Name: "scope"}, 0); err != nil {
					return err
				}
				if err := tx.PutWork(domain.Work{ID: "work", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady}, 0); err != nil {
					return err
				}
				e := domain.Event{ID: "e1", Type: "test.event", Source: "test", DeliveryID: "d1", OccurredAt: c.Now(), ReceivedAt: c.Now()}
				if _, _, err := tx.AcceptEvent(e); err != nil {
					return err
				}
				if err := tx.PutExecution(domain.Execution{ID: "attempt", WorkID: "work", ExecutorBinding: "run", Attempt: 1, State: domain.ExecutionPending, TriggerID: "e1"}, 0); err != nil {
					return err
				}
				return tx.PutTimer(domain.Timer{ID: "timer", FireAt: c.Now().Add(time.Hour), Event: domain.Event{ID: "e2", Type: "test.event", Source: "test", DeliveryID: "d2"}}, 0)
			}); err != nil {
				t.Fatal(err)
			}
			if err := s.IntegrityCheck(ctx); err != nil {
				t.Fatalf("healthy state: %v", err)
			}
			raw(t, location, want.damage)
			if err := s.IntegrityCheck(ctx); err == nil || !strings.Contains(err.Error(), want.says) {
				t.Fatalf("the integrity check: %v, want it to say %q", err, want.says)
			}
		})
	}
}

// A backup's read runs over the snapshot's transaction and may sit idle on
// the server for as long as it copies an event archive, which grows with the
// state, so the snapshot is the one transaction the idle limit spares.
func TestSnapshotOutlastsTheIdleLimit(t *testing.T) {
	testDSN(t)
	defer postgres.SetIdleTimeout(200 * time.Millisecond)()
	ctx := context.Background()
	s, err := postgres.Open(ctx, freshLocation(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	snapshot := filepath.Join(t.TempDir(), "snapshot")
	if err := s.Snapshot(ctx, snapshot, func(tx storage.Tx) error {
		time.Sleep(time.Second)
		_, err := tx.Get("test.idle", "after")
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		return err
	}); err != nil {
		t.Fatalf("a snapshot whose read sat idle past the limit: %v", err)
	}
}

// importSource is the importer and a dump of a small state for it. The dump
// calls before with each record's number, from 0, as it is about to give it
// the second time it is read, which an import does inside its transaction.
func importSource(t *testing.T, before func(record int)) (storage.Importer, storage.Dump) {
	t.Helper()
	ctx := context.Background()
	s, err := postgres.Open(ctx, freshLocation(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Transact(ctx, storage.Guard{Now: snapshotNow}, func(tx storage.Tx) error { return tx.Put("test.idle", "k", []byte("v")) }); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(t.TempDir(), "snapshot")
	if err := s.Snapshot(ctx, snapshot, func(storage.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	from, to, err := storage.Converter(postgres.Name, postgres.Name)
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	return to, func(emit func(storage.Record) error) error {
		reads++
		record := 0
		return from.Dump(ctx, snapshot, snapshotNow, func(r storage.Record) error {
			if reads == 2 {
				before(record)
			}
			record++
			return emit(r)
		})
	}
}

// An import's source is read inside its transaction, and may give nothing for
// longer than the idle limit: SQLite's verifies and copies its whole snapshot
// before the first record. The server must not take that for a host cut off,
// or no large state moves here.
func TestImportOutlastsTheIdleLimit(t *testing.T) {
	testDSN(t)
	const limit = time.Second
	silences := 0
	to, dump := importSource(t, func(record int) {
		if record < 2 {
			silences++
			time.Sleep(limit * 3 / 2)
		}
	})
	defer postgres.SetIdleTimeout(limit)()
	if err := to.Import(context.Background(), freshLocation(t), snapshotNow, dump); err != nil {
		t.Fatalf("an import whose source was silent past the limit: %v", err)
	}
	if silences != 2 {
		t.Fatalf("the source was silent %d times, want before the first record and before the second", silences)
	}
}

// An import whose host is cut off is still ended by the server, so the lock
// it holds on its schema doesn't keep a second try at it waiting. The link
// stalls once the source is silent, and stays so until the second try is
// through.
func TestImportCutOffIsEndedByTheServer(t *testing.T) {
	dsn := testDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	location := freshLocation(t)
	link := newStallingLink(t, dsn)
	silent, release := make(chan struct{}), make(chan struct{})
	to, dump := importSource(t, func(record int) {
		if record == 1 {
			close(silent)
			<-release
		}
	})
	_, again := importSource(t, func(int) {})
	defer postgres.SetIdleTimeout(time.Second)()
	cut := make(chan error, 1)
	go func() {
		cut <- to.Import(ctx, link.through(t, location, "cut-off-"+schemaOf(t, location)), snapshotNow, dump)
	}()
	select {
	case <-silent:
	case err := <-cut:
		t.Fatalf("the import ended before its second record: %v", err)
	}
	link.stallAt("SELECT 1")
	second := to.Import(ctx, location, snapshotNow, again)
	link.resume()
	close(release)
	if err := <-cut; !errors.Is(err, storage.ErrTransient) {
		t.Errorf("the import cut off: %v, want %v", err, storage.ErrTransient)
	}
	if second != nil {
		t.Errorf("a second try at the schema of an import cut off: %v", second)
	}
}

// The integrity check reads every table in one transaction and checks the
// rows as it reads them, so its session sits idle on the server while the
// check works through rows the server has finished sending: for longer than
// the idle limit when the state is large and the host slow. The limit must
// spare it as it spares the snapshot, or the server ends the session and
// sound state fails its check. The link stalls here in place of a slow
// host, once the check has asked for a table, until the server has counted
// the session idle for twice the limit.
func TestIntegrityCheckOutlastsTheIdleLimit(t *testing.T) {
	dsn := testDSN(t)
	ctx := context.Background()
	location := freshLocation(t)
	s, err := postgres.Open(ctx, location)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	const limit = time.Second
	defer postgres.SetIdleTimeout(limit)()
	link := newStallingLink(t, dsn)
	app := "idle-check-" + schemaOf(t, location)
	i, err := postgres.Backend.Inspect(ctx, link.through(t, location, app))
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	link.stallAt(" FROM audit ")
	checked := make(chan error, 1)
	go func() { checked <- i.IntegrityCheck(ctx) }()
	select {
	case <-link.stalled:
	case err := <-checked:
		t.Fatalf("the check ended without reading audit over the link, so nothing stalled it: %v", err)
	}
	spared := idlePast(t, dsn, app, 2*limit)
	link.resume()
	if err := <-checked; err != nil || !spared {
		t.Fatalf("a check whose session sat idle past the limit: %v (the server kept its transaction open: %v)", err, spared)
	}
}

// The integrity check asks the catalogs about its own schema and no other.
// Another schema on the server that holds the same tables (a second
// installation, a tenant, a schema a test has finished with) can be dropped
// at any moment, and a drop holds its tables locked until it commits. A
// check that asks the server anything about that schema's tables waits for
// the drop and then fails, with sound state of its own. The drop here is
// never committed, so such a check would wait for good: the bound is only
// what ends one that does.
func TestIntegrityCheckBesideAnotherSchemasDrop(t *testing.T) {
	dsn := testDSN(t)
	ctx := context.Background()
	// The other schema is the older of the two, so a scan of the catalogs
	// by name comes to its relations before the checked schema's.
	other := freshLocation(t)
	o, err := postgres.Open(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := postgres.Open(ctx, freshLocation(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	drop, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer drop.Rollback()
	if _, err := drop.ExecContext(ctx, "DROP SCHEMA "+schemaOf(t, other)+" CASCADE"); err != nil {
		t.Fatal(err)
	}
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := s.IntegrityCheck(bounded); err != nil {
		t.Fatalf("the integrity check while another schema is being dropped: %v", err)
	}
}
