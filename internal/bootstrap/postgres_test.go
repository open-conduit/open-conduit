package bootstrap

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
)

// postgresLocation names an absent schema on the server
// OPEN_CONDUIT_TEST_POSTGRES names (make test-postgres starts one), dropped
// when the test ends. Without it the test skips.
func postgresLocation(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("OPEN_CONDUIT_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set OPEN_CONDUIT_TEST_POSTGRES to a PostgreSQL URL to run the daemon against PostgreSQL (make test-postgres starts one)")
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	schema := "oc_daemon_" + hex.EncodeToString(b)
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
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

// Two real daemons share one PostgreSQL schema as two hosts would: the second
// waits as a standby and serves once the first stops. The offline commands
// then work on it from a third state directory, and a bundle of it restores
// into another schema.
func TestDaemonsShareAPostgresLocation(t *testing.T) {
	location := postgresLocation(t)
	root, err := os.MkdirTemp("", "oc-pg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })

	first := serveBackend(t, root, "a", postgres.Name, location, nil)
	await(t, first, first.ready, "the first daemon serving")
	second := serveBackend(t, root, "b", postgres.Name, location, nil)
	await(t, second, second.log.seen, "the second daemon waiting as a standby")
	first.cancel()
	if err := <-first.done; err != nil {
		t.Fatalf("the first daemon's clean stop: %v\n%s", err, first.log.text())
	}
	await(t, second, second.ready, "the standby taking over")
	second.cancel()
	if err := <-second.done; err != nil {
		t.Fatalf("the second daemon's clean stop: %v\n%s", err, second.log.text())
	}

	ctx := context.Background()
	offline := filepath.Join(root, "c")
	if err := os.MkdirAll(offline, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(offline, storageFile), []byte(`{"backend":"postgres","location":"`+location+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := CheckState(ctx, offline)
	if err != nil || !report.OK {
		t.Fatalf("state check: %+v, %v", report, err)
	}
	bundle := filepath.Join(root, "bundle")
	if _, err := BackupState(ctx, offline, bundle, "test", cli.BackupOptions{Unsigned: true}); err != nil {
		t.Fatalf("backup create: %v", err)
	}
	// A database on a server can't be verified by restoring it into a
	// private directory, so verify reads its snapshot instead.
	if v, err := VerifyBundle(ctx, bundle, cli.RestoreOptions{AcceptUnsigned: true}); err != nil || len(v.Scopes) == 0 {
		t.Fatalf("backup verify: %+v, %v", v, err)
	}
	// Nor does a restore put it in the directory: it asks for a location,
	// before anything is copied.
	nowhere := filepath.Join(root, "nowhere")
	if _, err := RestoreState(ctx, bundle, nowhere, cli.RestoreOptions{AcceptUnsigned: true}); err == nil || !strings.Contains(err.Error(), "--database-location") {
		t.Fatalf("backup restore without a location: %v", err)
	}
	if _, err := os.Lstat(nowhere); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused restore left %s: %v", nowhere, err)
	}
	restoredAt := postgresLocation(t)
	restored := filepath.Join(root, "restored")
	info, err := RestoreState(ctx, bundle, restored, cli.RestoreOptions{DatabaseLocation: restoredAt, AcceptUnsigned: true})
	if err != nil {
		t.Fatalf("backup restore --database-location: %v", err)
	}
	if info.Backend != postgres.Name {
		t.Fatalf("the bundle's backend is %q", info.Backend)
	}
	if report, err := CheckState(ctx, restored); err != nil || !report.OK {
		t.Fatalf("state check of the restored directory: %+v, %v", report, err)
	}
	// A restore can put the archived Events in a PostgreSQL archive too, which
	// the restored directory then names and opens as shared.
	archivedAt := postgresLocation(t)
	withArchive := filepath.Join(root, "restored-with-archive")
	if _, err := RestoreState(ctx, bundle, withArchive, cli.RestoreOptions{DatabaseLocation: postgresLocation(t), ArchiveBackend: postgres.Name, ArchiveLocation: archivedAt, AcceptUnsigned: true}); err != nil {
		t.Fatalf("backup restore --archive postgres: %v", err)
	}
	events, closeEvents, err := openEventArchive(ctx, withArchive)
	if err != nil || events == nil || !archiveShared(events) {
		t.Fatalf("the restored directory's archive: %v, %v", events, err)
	}
	closeEvents()
	if report, err := CheckState(ctx, withArchive); err != nil || !report.OK {
		t.Fatalf("state check of the directory restored with an archive: %+v, %v", report, err)
	}
}

// A daemon on PostgreSQL state an older binary left keeps a verified bundle
// of it before raising it, as it does on SQLite.
func TestDaemonPreservesOlderPostgresState(t *testing.T) {
	location := postgresLocation(t)
	ctx := context.Background()
	s, err := postgres.Open(ctx, location)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("pgx", location)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(fmt.Sprintf("UPDATE metadata SET value='%d' WHERE key='record_format'", postgres.RecordFormat-1)); err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp("", "oc-pg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	backups := filepath.Join(root, "backups")
	d := serveBackend(t, root, "a", postgres.Name, location, nil, func(o *Options) { o.BackupDir = backups })
	await(t, d, d.ready, "the daemon serving on raised state")
	d.cancel()
	if err := <-d.done; err != nil {
		t.Fatalf("the daemon's clean stop: %v\n%s", err, d.log.text())
	}
	kept, _ := upgradeBundles(backups)
	if len(kept) != 1 {
		t.Fatalf("pre-upgrade bundles %v", kept)
	}
	var format string
	if err := db.QueryRow("SELECT value FROM metadata WHERE key='record_format'").Scan(&format); err != nil || format != fmt.Sprint(postgres.RecordFormat) {
		t.Fatalf("record format %q after the start, %v", format, err)
	}
}

// A state directory whose storage.json names the PostgreSQL event archive
// opens it as an archive other hosts reach, so a daemon on shared PostgreSQL
// state archives into it instead of keeping retired Events live.
func TestStorageChoiceOpensThePostgresArchiveAsShared(t *testing.T) {
	state, archive := postgresLocation(t), postgresLocation(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, storageFile), []byte(`{"backend":"postgres","location":"`+state+`","archive":{"backend":"postgres","location":"`+archive+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	events, closeEvents, err := openEventArchive(context.Background(), dir)
	if err != nil || events == nil {
		t.Fatalf("the named archive wasn't opened: %v", err)
	}
	defer closeEvents()
	if !archiveShared(events) {
		t.Fatal("the PostgreSQL archive didn't count as shared")
	}
}
