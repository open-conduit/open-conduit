package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// The two bundled backends convert state into each other (#948): SQLite to
// PostgreSQL, PostgreSQL to SQLite, and a round trip that goes on from what
// the first conversion left, each held to the conversion suite. Each backend
// converting to itself runs in its own package.
//
// Each direction is a test of its own, so a pool of test processes (make
// test-postgres-daemon) runs the three at once: as one test they ran one
// after another and took longer than every other PostgreSQL test here
// together.
func TestSQLiteConvertsToPostgres(t *testing.T) {
	sqliteSide, postgresSide := conversionSides(t)
	conformance.RunConversion(t, conformance.ConversionHarness{Source: sqliteSide, Target: postgresSide})
}

func TestPostgresConvertsToSQLite(t *testing.T) {
	sqliteSide, postgresSide := conversionSides(t)
	conformance.RunConversion(t, conformance.ConversionHarness{Source: postgresSide, Target: sqliteSide})
}

// The round trip converts SQLite state to PostgreSQL and back: its source is
// a backend whose Dump reads PostgreSQL's import of SQLite's snapshot, so
// what comes back has crossed twice.
func TestSQLiteRoundTripsThroughPostgres(t *testing.T) {
	sqliteSide, _ := conversionSides(t)
	conformance.RunConversion(t, conformance.ConversionHarness{Source: sqliteSide, Target: conformance.ConversionSide{
		Backend:  roundTrip{Backend: sqlite.Backend, via: postgres.Backend, location: func() string { return postgresLocation(t) }},
		Location: sqliteSide.Location,
	}})
}

// conversionSides is each backend as a side of a conversion, the PostgreSQL
// one at a schema of its own for each location asked for. Without a server
// the test skips.
func conversionSides(t *testing.T) (sqliteSide, postgresSide conformance.ConversionSide) {
	t.Helper()
	if os.Getenv("OPEN_CONDUIT_TEST_POSTGRES") == "" {
		t.Skip("set OPEN_CONDUIT_TEST_POSTGRES to a PostgreSQL URL to convert between SQLite and PostgreSQL (make test-postgres starts one)")
	}
	sqliteSide = conformance.ConversionSide{Backend: sqlite.Backend, Location: func(_ *testing.T, dir string) string { return filepath.Join(dir, "conduit.db") }}
	postgresSide = conformance.ConversionSide{Backend: postgres.Backend, Location: func(t *testing.T, _ string) string { return postgresLocation(t) }}
	return sqliteSide, postgresSide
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

// backup restore --database-backend moves a SQLite daemon's state onto
// PostgreSQL, into a new directory and in place, and back again: each
// restored directory's storage.json names the backend and location it was
// converted into, and passes a state check (#948).
func TestRestoreConvertsSQLiteStateOntoPostgres(t *testing.T) {
	if os.Getenv("OPEN_CONDUIT_TEST_POSTGRES") == "" {
		t.Skip("set OPEN_CONDUIT_TEST_POSTGRES to a PostgreSQL URL to restore SQLite state onto PostgreSQL (make test-postgres starts one)")
	}
	root, err := os.MkdirTemp("", "oc-convert-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	d := serveChoice(t, root, "a", `{"backend":"sqlite"}`, nil)
	await(t, d, d.ready, "the SQLite daemon serving")
	d.cancel()
	if err := <-d.done; err != nil {
		t.Fatalf("the SQLite daemon's clean stop: %v\n%s", err, d.log.text())
	}
	ctx := context.Background()
	bundle := filepath.Join(root, "bundle")
	if _, err := BackupState(ctx, d.state, bundle, "test", cli.BackupOptions{Unsigned: true}); err != nil {
		t.Fatalf("backup create: %v", err)
	}
	converted := func(dir, backend, location string) {
		t.Helper()
		choice, err := readChoice(dir)
		if err != nil {
			t.Fatal(err)
		}
		if choice.Backend != backend || choice.Location != location {
			t.Fatalf("%s's storage.json names %s at %q, want %s at %q", dir, choice.Backend, choice.Location, backend, location)
		}
		if report, err := CheckState(ctx, dir); err != nil || !report.OK {
			t.Fatalf("state check of %s: %+v, %v", dir, report, err)
		}
	}

	// A PostgreSQL database can't be kept in the directory, so it needs
	// a location.
	if _, err := RestoreState(ctx, bundle, filepath.Join(root, "nowhere"), cli.RestoreOptions{DatabaseBackend: postgres.Name, AcceptUnsigned: true}); err == nil || !strings.Contains(err.Error(), "--database-location") {
		t.Fatalf("a conversion onto PostgreSQL without a location: %v", err)
	}
	// Into a new directory.
	location := postgresLocation(t)
	restored := filepath.Join(root, "restored")
	if _, err := RestoreState(ctx, bundle, restored, cli.RestoreOptions{DatabaseBackend: postgres.Name, DatabaseLocation: location, AcceptUnsigned: true}); err != nil {
		t.Fatalf("backup restore --database-backend postgres: %v", err)
	}
	converted(restored, postgres.Name, location)
	// The same schema again is refused: it holds state now.
	if _, err := RestoreState(ctx, bundle, filepath.Join(root, "again"), cli.RestoreOptions{DatabaseBackend: postgres.Name, DatabaseLocation: location, AcceptUnsigned: true}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("a conversion into a schema holding state: %v", err)
	}
	// In place, over the stopped daemon's own directory.
	inPlace := postgresLocation(t)
	if _, err := RestoreInPlace(ctx, bundle, d.state, cli.RestoreOptions{DatabaseBackend: postgres.Name, DatabaseLocation: inPlace, AcceptUnsigned: true}); err != nil {
		t.Fatalf("backup restore --in-place --database-backend postgres: %v", err)
	}
	converted(d.state, postgres.Name, inPlace)

	// And back: a bundle of the PostgreSQL state converts into SQLite in
	// a directory of its own, which then needs no storage.json.
	back := filepath.Join(root, "bundle-back")
	if _, err := BackupState(ctx, restored, back, "test", cli.BackupOptions{Unsigned: true}); err != nil {
		t.Fatalf("backup create of the PostgreSQL state: %v", err)
	}
	home := filepath.Join(root, "home")
	if _, err := RestoreState(ctx, back, home, cli.RestoreOptions{DatabaseBackend: sqlite.Name, AcceptUnsigned: true}); err != nil {
		t.Fatalf("backup restore --database-backend sqlite: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, storageFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a restore into the directory's own SQLite wrote a storage.json: %v", err)
	}
	if report, err := CheckState(ctx, home); err != nil || !report.OK {
		t.Fatalf("state check of the SQLite directory: %+v, %v", report, err)
	}
}
