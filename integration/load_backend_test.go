//go:build loadtest

package integration_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// loadBackend is the store a single-daemon scenario runs on:
// OC_LOAD_BACKEND=sqlite (the default) or postgres, which puts the daemon's
// state in a schema of its own on the server OPEN_CONDUIT_TEST_POSTGRES
// names (make load-ingress-postgres and the rest start one).
type loadBackend struct {
	name     string
	location string
}

// loadBackendName is the backend OC_LOAD_BACKEND names.
func loadBackendName(t *testing.T) string {
	t.Helper()
	switch b := os.Getenv("OC_LOAD_BACKEND"); b {
	case "", "sqlite":
		return "sqlite"
	case "postgres":
		return b
	default:
		t.Fatalf("OC_LOAD_BACKEND=%q: want sqlite or postgres", b)
		return ""
	}
}

// loadTitle is a scenario's report title, naming the backend when it isn't
// SQLite.
func loadTitle(t *testing.T, title string) string {
	if loadBackendName(t) == "postgres" {
		return title + " (PostgreSQL)"
	}
	return title
}

// useLoadBackend points d's state at the chosen backend before its first
// start. SQLite needs nothing: the daemon makes conduit.db.
func useLoadBackend(t *testing.T, d *drill) *loadBackend {
	t.Helper()
	b := &loadBackend{name: loadBackendName(t)}
	if b.name == "sqlite" {
		return b
	}
	dsn := pgDSN(t)
	schema := pgSchema(t, dsn)
	b.location = pgLocation(dsn, dsn.Host, schema, "oc-load-"+schema)
	if err := os.MkdirAll(d.state, 0o700); err != nil {
		t.Fatal(err)
	}
	choice := fmt.Sprintf(`{"backend":"postgres","location":%s}`, strconv.Quote(b.location))
	if err := os.WriteFile(filepath.Join(d.state, "storage.json"), []byte(choice), 0o600); err != nil {
		t.Fatal(err)
	}
	return b
}

// open is the stopped (or dead) daemon's store, for seeding. On PostgreSQL
// it takes the instance lease first, waiting out a killed holder's, so the
// seed's writes are fenced like a daemon's; done gives it back.
func (b *loadBackend) open(t *testing.T, d *drill) (s storage.Store, done func()) {
	t.Helper()
	ctx := context.Background()
	if b.name == "sqlite" {
		store, err := sqlite.Open(ctx, filepath.Join(d.state, "conduit.db"))
		if err != nil {
			t.Fatal(err)
		}
		return store, func() { store.Close() }
	}
	store, err := postgres.Open(ctx, b.location)
	if err != nil {
		t.Fatal(err)
	}
	var ref storage.InstanceRef
	deadline := time.Now().Add(2 * time.Minute)
	for {
		ref, err = store.AcquireInstance(ctx, "load-seed", 10*time.Minute)
		if err == nil {
			break
		}
		if !errors.Is(err, storage.ErrInstanceHeld) || time.Now().After(deadline) {
			store.Close()
			t.Fatalf("taking the instance lease to seed: %v", err)
		}
		time.Sleep(time.Second)
	}
	return storage.Holding(store, ref), func() {
		if err := store.ReleaseInstance(ctx, ref); err != nil {
			t.Errorf("giving the instance lease back: %v", err)
		}
		store.Close()
	}
}

// reader is a read-only connection beside the daemon's, for counting what
// is left of a backlog.
func (b *loadBackend) reader(t *testing.T, d *drill) *sql.DB {
	t.Helper()
	var db *sql.DB
	var err error
	if b.name == "sqlite" {
		db, err = sql.Open("sqlite", "file:"+filepath.Join(d.state, "conduit.db")+"?mode=ro&_pragma=busy_timeout(5000)")
	} else {
		u, e := url.Parse(b.location)
		if e != nil {
			t.Fatal(e)
		}
		q := u.Query()
		q.Set("application_name", "oc-load-reader")
		u.RawQuery = q.Encode()
		db, err = sql.Open("pgx", u.String())
	}
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	return db
}

// backlogLeft counts, on a read-only connection beside the daemon's, the
// Events still unrouted and the outage's timers not yet fired. A fired
// one-shot timer leaves the table.
func (b *loadBackend) backlogLeft(db *sql.DB) (unrouted, timers int, err error) {
	q := `SELECT count(*) FROM events WHERE json_extract(CAST(record AS TEXT),'$.Routed')=0`
	if b.name == "postgres" {
		q = `SELECT count(*) FROM events WHERE NOT routed`
	}
	if err = db.QueryRow(q).Scan(&unrouted); err != nil {
		return 0, 0, err
	}
	err = db.QueryRow(`SELECT count(*) FROM timers WHERE id LIKE 'outage-timer-%'`).Scan(&timers)
	return unrouted, timers, err
}

// sqliteOnly stops a scenario that measures SQLite's own files or
// benchmarks from running under OC_LOAD_BACKEND=postgres, where its report
// would be mislabelled.
func sqliteOnly(t *testing.T) {
	t.Helper()
	if loadBackendName(t) != "sqlite" {
		t.Fatal("this scenario runs on SQLite only; unset OC_LOAD_BACKEND")
	}
}
