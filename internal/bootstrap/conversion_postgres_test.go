package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// The two bundled backends convert state into each other (#948): SQLite to
// PostgreSQL, PostgreSQL to SQLite, and a round trip that goes on from what
// the first conversion left, each held to the conversion suite. Each backend
// converting to itself runs in its own package.
func TestPostgresConvertsWithSQLite(t *testing.T) {
	if os.Getenv("OPEN_CONDUIT_TEST_POSTGRES") == "" {
		t.Skip("set OPEN_CONDUIT_TEST_POSTGRES to a PostgreSQL URL to convert between SQLite and PostgreSQL (make test-postgres starts one)")
	}
	sqliteSide := conformance.ConversionSide{Backend: sqlite.Backend, Location: func(_ *testing.T, dir string) string { return filepath.Join(dir, "conduit.db") }}
	postgresSide := conformance.ConversionSide{Backend: postgres.Backend, Location: func(t *testing.T, _ string) string { return postgresLocation(t) }}
	t.Run("sqlite_to_postgres", func(t *testing.T) {
		conformance.RunConversion(t, conformance.ConversionHarness{Source: sqliteSide, Target: postgresSide})
	})
	t.Run("postgres_to_sqlite", func(t *testing.T) {
		conformance.RunConversion(t, conformance.ConversionHarness{Source: postgresSide, Target: sqliteSide})
	})
	// The round trip converts SQLite state to PostgreSQL and back: its
	// source is a backend whose Dump reads PostgreSQL's import of SQLite's
	// snapshot, so what comes back has crossed twice.
	t.Run("round_trip", func(t *testing.T) {
		conformance.RunConversion(t, conformance.ConversionHarness{Source: sqliteSide, Target: conformance.ConversionSide{
			Backend:  roundTrip{Backend: sqlite.Backend, via: postgres.Backend, location: func() string { return postgresLocation(t) }},
			Location: sqliteSide.Location,
		}})
	})
}

// roundTrip imports a dump into via first, at a fresh location, then
// imports via's dump of a snapshot of that into its own Backend.
type roundTrip struct {
	storage.Backend
	via      storage.Backend
	location func() string
}

func (r roundTrip) Dump(ctx context.Context, snapshot string, now time.Time, emit func(storage.Record) error) error {
	return r.Backend.(storage.Dumper).Dump(ctx, snapshot, now, emit)
}

func (r roundTrip) Import(ctx context.Context, destination string, now time.Time, dump storage.Dump) error {
	mid := r.location()
	if err := r.via.(storage.Importer).Import(ctx, mid, now, dump); err != nil {
		return err
	}
	db, err := r.via.Open(ctx, mid)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "oc-round-trip-")
	if err != nil {
		return errors.Join(err, db.Close())
	}
	defer os.RemoveAll(dir)
	snapshot := filepath.Join(dir, "snapshot")
	if err := errors.Join(db.Snapshot(ctx, snapshot, nil), db.Close()); err != nil {
		return err
	}
	return r.Backend.(storage.Importer).Import(ctx, destination, now, func(emit func(storage.Record) error) error {
		return r.via.(storage.Dumper).Dump(ctx, snapshot, now, emit)
	})
}
