package postgres_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

// freshLocation names an absent schema in the test database, dropped when the
// test ends.
func freshLocation(t *testing.T) string {
	t.Helper()
	dsn := testDSN(t)
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	schema := "oc_test_" + hex.EncodeToString(b)
	t.Cleanup(func() {
		admin, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Error(err)
			return
		}
		defer admin.Close()
		if _, err := admin.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE"); err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}
	})
	return withSearchPath(t, dsn, schema)
}

// raw runs statements in the schema location names, as something other than
// the store would.
func raw(t *testing.T, location string, statements ...string) {
	t.Helper()
	db, err := sql.Open("pgx", location)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range statements {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func schemaOf(t *testing.T, location string) string {
	t.Helper()
	schema, _, err := postgres.ParseLocation(location)
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

// fingerprint hashes every object in the schema and every row of its tables.
func fingerprint(t *testing.T, location string) string {
	t.Helper()
	db, err := sql.Open("pgx", testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	schema := schemaOf(t, location)
	h := sha256.New()
	rows, err := db.Query(`SELECT c.relname, c.relkind FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 ORDER BY 1`, schema)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(h, "%s:%s\n", name, kind)
		if kind == "r" {
			tables = append(tables, name)
		}
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		var content string
		if err := db.QueryRow(fmt.Sprintf(`SELECT coalesce(string_agg(t::text, E'\n' ORDER BY t::text), '') FROM %s.%s t`, schema, table)).Scan(&content); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(h, "%s=%s\n", table, content)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func lifecycleHarness(b storage.Backend) conformance.LifecycleHarness {
	return conformance.LifecycleHarness{
		Backend:  b,
		Location: func(t *testing.T, _ string) string { return freshLocation(t) },
		Age: func(t *testing.T, location string, newer conformance.Newer) {
			switch newer {
			case conformance.NewerSchema:
				raw(t, location, fmt.Sprintf("UPDATE metadata SET value='%d' WHERE key='schema_version'", postgres.SchemaVersion+1))
			case conformance.NewerRecords:
				raw(t, location, fmt.Sprintf("UPDATE metadata SET value='%d' WHERE key='record_format'", postgres.RecordFormat+1))
			}
		},
		Older: func(t *testing.T, location string) {
			raw(t, location, fmt.Sprintf("UPDATE metadata SET value='%d' WHERE key='record_format'", postgres.RecordFormat-1))
		},
		Behind: func(t *testing.T, location string) {
			raw(t, location, "DROP INDEX works_parent")
		},
		Fingerprint: fingerprint,
		// The column a read selects by no longer agrees with the record:
		// every key and constraint still holds, so the server sees nothing
		// wrong, and Open doesn't read every row.
		Corrupt: func(t *testing.T, location string) {
			raw(t, location, "UPDATE works SET state='completed' WHERE id='work'")
		},
		CommitOutside: func(t *testing.T, location string) {
			raw(t, location, `INSERT INTO kv VALUES ('lifecycle','outside','\x00') ON CONFLICT (namespace,key) DO UPDATE SET value=excluded.value`)
		},
		ExpireInstance: func(t *testing.T, location string) {
			raw(t, location, "UPDATE instance_lease SET expires_at=clock_timestamp() - interval '1 second' WHERE expires_at IS NOT NULL")
		},
	}
}

func TestPostgresLifecycleConformance(t *testing.T) {
	testDSN(t)
	conformance.RunLifecycle(t, lifecycleHarness(postgres.Backend))
}

// The storage suite passes through a holder's tenure as it does without one:
// every transaction names the reference and the lease check admits it.
func TestConformanceUnderTheInstanceLease(t *testing.T) {
	testDSN(t)
	conformance.RunStorage(t, func() storage.Store {
		s := open(t)
		ref, err := s.AcquireInstance(context.Background(), "conformance", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return held{storage.Holding(s, ref), s}
	})
}

// held is a Store holding the lease that still says how it admits writers.
type held struct {
	storage.Store
	s *postgres.Store
}

func (h held) View(ctx context.Context, fn func(storage.Tx) error) error {
	return h.Store.(storage.Viewer).View(ctx, fn)
}
func (h held) SerialWriters() bool { return h.s.SerialWriters() }

func TestPostgresIsRegistered(t *testing.T) {
	if b, err := storage.LookupBackend(postgres.Name); err != nil || b != postgres.Backend {
		t.Fatalf("postgres not registered: %v", err)
	}
	if _, ok := postgres.Backend.(storage.SharedBackend); !ok {
		t.Fatal("the backend doesn't offer takeover")
	}
	if _, ok := postgres.Backend.(storage.RecoveryStater); !ok {
		t.Fatal("the backend states no recovery point")
	}
}

// Negative controls: each weakens one guarantee of this backend, and the
// suite must reject it for that reason.

type weakened struct {
	storage.Backend
	wrap  func(storage.Database) storage.Database
	prior func(storage.Prior) storage.Prior
}

func (w weakened) Open(ctx context.Context, location string) (storage.Database, error) {
	db, err := w.Backend.Open(ctx, location)
	if err == nil && w.wrap != nil {
		db = w.wrap(db)
	}
	return db, err
}

func (w weakened) OpenPrior(ctx context.Context, location string) (storage.Prior, error) {
	p, err := w.Backend.OpenPrior(ctx, location)
	if p != nil && err == nil && w.prior != nil {
		p = w.prior(p)
	}
	return p, err
}

// unchecked passes any state its integrity check is asked about.
type unchecked struct{ storage.Database }

func (unchecked) IntegrityCheck(context.Context) error { return nil }

// serverParses has the server parse each timer's record as JSON in its
// integrity check, as the store's own once did.
type serverParses struct{ storage.Backend }

func (b serverParses) Open(ctx context.Context, location string) (storage.Database, error) {
	db, err := b.Backend.Open(ctx, location)
	if err != nil {
		return nil, err
	}
	return parsedByServer{db, location}, nil
}

type parsedByServer struct {
	storage.Database
	location string
}

func (p parsedByServer) IntegrityCheck(ctx context.Context) error {
	db, err := sql.Open("pgx", p.location)
	if err != nil {
		return err
	}
	defer db.Close()
	var n int
	return errors.Join(p.Database.IntegrityCheck(ctx), db.QueryRowContext(ctx, "SELECT count(convert_from(record, 'UTF8')::jsonb->>'Revision') FROM timers").Scan(&n))
}

func store(db storage.Database) *postgres.Store { return db.(*postgres.Store) }

func TestWeakenedPostgresLifecycleIsRejected(t *testing.T) {
	testDSN(t)
	controls := []struct {
		name, failing, want string
		backend             storage.Backend
	}{{
		// A superseded tenure's reference still commits.
		name: "instance_stale_epoch_commits", failing: "instance_takeover_fences_the_old_holder", want: "the old holder's write",
		backend: weakened{Backend: postgres.Backend, wrap: func(db storage.Database) storage.Database { return postgres.StaleEpoch(store(db)) }},
	}, {
		// A write naming no holder is admitted while one is recorded.
		name: "instance_write_unnamed", failing: "instance_lease_admits_one_holder", want: "a write naming no holder",
		backend: weakened{Backend: postgres.Backend, wrap: func(db storage.Database) storage.Database { return postgres.Nameless(store(db)) }},
	}, {
		// A takeover leaves the old host's Execution leases live.
		name: "instance_takeover_unfenced", failing: "instance_takeover_fences_the_old_holder", want: "still held",
		backend: weakened{Backend: postgres.Backend, wrap: func(db storage.Database) storage.Database { return postgres.UnfencedTakeover(store(db)) }},
	}, {
		// Raise doesn't look for commits since the state was preserved.
		name: "raise_over_a_commit", failing: "instance_raise_refuses_moved_state", want: "raised over a commit",
		backend: weakened{Backend: postgres.Backend, prior: postgres.BlindRaise},
	}, {
		// The integrity check trusts the rows it doesn't read.
		name: "integrity_check_passes_anything", failing: "integrity_check_finds_corruption", want: "passed damaged state",
		backend: weakened{Backend: postgres.Backend, wrap: func(db storage.Database) storage.Database { return unchecked{db} }},
	}, {
		// The integrity check has the server parse the records.
		name: "integrity_check_parses_on_the_server", failing: "escaped_payloads_pass_the_check_and_restore", want: "holding escaped payloads failed its integrity check",
		backend: serverParses{postgres.Backend},
	}}
	for _, control := range controls {
		t.Run(control.name, func(t *testing.T) {
			h := lifecycleHarness(control.backend)
			for _, c := range conformance.LifecycleCases() {
				if c.Name != control.failing {
					continue
				}
				err := c.Check(t, h)
				if err == nil || !strings.Contains(err.Error(), control.want) {
					t.Fatalf("%s: got %v, want an error containing %q", c.Name, err, control.want)
				}
				return
			}
			t.Fatalf("no case %s", control.failing)
		})
	}
}
