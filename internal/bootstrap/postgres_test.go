package bootstrap

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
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

// A start under --after-stop park on PostgreSQL that finds the last stop
// unreleased parks without taking the instance lease (#1049): the lease row,
// the only row such a start used to write, is as the stopped daemon left it.
func TestAParkedStartOnPostgresTakesNoLease(t *testing.T) {
	location := postgresLocation(t)
	root, err := os.MkdirTemp("", "oc-pg-park-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	ctx := context.Background()

	first := serveBackend(t, root, "a", postgres.Name, location, nil)
	await(t, first, first.ready, "the first daemon serving")
	first.cancel()
	if err := <-first.done; err != nil {
		t.Fatalf("the first daemon's clean stop: %v\n%s", err, first.log.text())
	}
	// The first daemon's stop while quiescent, after its own start.
	db, err := postgres.Backend.Open(ctx, location)
	if err != nil {
		t.Fatal(err)
	}
	err = db.Transact(ctx, storage.Guard{Now: time.Now()}, func(tx storage.Tx) error {
		raw, err := tx.Get(stopNamespace, startKey)
		if err != nil {
			return err
		}
		var started startMarker
		if err := json.Unmarshal(raw, &started); err != nil {
			return err
		}
		if raw, err = json.Marshal(management.QuiescenceStopRecord{StoppedAt: started.At.Add(time.Second), Instance: started.Instance}); err != nil {
			return err
		}
		return tx.Put(stopNamespace, stopKey, raw)
	})
	_ = db.Close()
	if err != nil {
		t.Fatalf("recording the stop: %v", err)
	}
	lease := func() string {
		t.Helper()
		conn, err := sql.Open("pgx", location)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var owner string
		var epoch int64
		var expires sql.NullTime
		if err := conn.QueryRow("SELECT owner, epoch, expires_at FROM instance_lease WHERE id=1").Scan(&owner, &epoch, &expires); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("owner=%s epoch=%d expires=%v", owner, epoch, expires)
	}
	before := lease()

	parked := &signalWriter{want: "has not been released; parking", seen: make(chan struct{})}
	second := serveBackend(t, root, "b", postgres.Name, location, nil, func(o *Options) {
		o.AfterStop = AfterStopPark
		o.Log = parked
	})
	second.log = parked
	await(t, second, parked.seen, "the second daemon parking")
	second.cancel()
	if err := <-second.done; err != nil {
		t.Fatalf("the parked daemon's end: %v\n%s", err, parked.text())
	}
	if after := lease(); after != before {
		t.Fatalf("a parked start wrote the instance lease:\nbefore %s\nafter  %s\n%s", before, after, parked.text())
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

// A daemon whose storage.json takes the PostgreSQL password from a file keeps
// serving when the password is rotated under it: once its connections are
// cut, the new ones it opens read the new password, with no restart, though
// the environment's PGPASSWORD is wrong. The offline commands read the same
// source.
func TestDaemonFollowsARotatedPostgresPassword(t *testing.T) {
	dsn := os.Getenv("OPEN_CONDUIT_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set OPEN_CONDUIT_TEST_POSTGRES to a PostgreSQL URL to run the daemon against PostgreSQL (make test-postgres starts one)")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	role := "oc_rotate_" + hex.EncodeToString(b)
	var database string
	if err := admin.QueryRow("SELECT current_database()").Scan(&database); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"CREATE ROLE " + role + " LOGIN PASSWORD 'first-password'", "GRANT CREATE ON DATABASE " + database + " TO " + role} {
		if _, err := admin.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	// Registered before the schema's drop, so it runs after it.
	t.Cleanup(func() {
		defer admin.Close()
		_, _ = admin.Exec("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1", role)
		_, _ = admin.Exec("REVOKE CREATE ON DATABASE " + database + " FROM " + role)
		if _, err := admin.Exec("DROP ROLE IF EXISTS " + role); err != nil {
			t.Errorf("drop role %s: %v", role, err)
		}
	})
	u, err := url.Parse(postgresLocation(t))
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.User(role)
	location := u.String()
	t.Setenv("PGPASSWORD", "not-the-password")

	root, err := os.MkdirTemp("", "oc-pg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	secret := filepath.Join(root, "password")
	if err := os.WriteFile(secret, []byte("first-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	choice := `{"backend":"postgres","location":"` + location + `","password":{"file":"` + secret + `"}}`
	d := serveChoice(t, root, "a", choice, nil)
	await(t, d, d.ready, "the daemon serving with the first password")

	// Rotate, then cut every connection the daemon holds, so it must open
	// new ones to renew its lease.
	if _, err := admin.Exec("ALTER ROLE " + role + " PASSWORD 'second-password'"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("second-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var rotated time.Time
	if err := admin.QueryRow("SELECT now()").Scan(&rotated); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1", role); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		var reconnected int
		if err := admin.QueryRow("SELECT count(*) FROM pg_stat_activity WHERE usename = $1 AND backend_start > $2", role, rotated).Scan(&reconnected); err != nil {
			t.Fatal(err)
		}
		if reconnected > 0 {
			break
		}
		select {
		case err := <-d.done:
			t.Fatalf("the daemon exited after the rotation: %v\n%s", err, d.log.text())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("the daemon opened no connection with the rotated password\n%s", d.log.text())
		}
	}
	d.cancel()
	if err := <-d.done; err != nil {
		t.Fatalf("the daemon's clean stop: %v\n%s", err, d.log.text())
	}

	// The offline commands read the same source, as it is now.
	if _, err := admin.Exec("ALTER ROLE " + role + " PASSWORD 'third-password'"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("third-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if report, err := CheckState(ctx, d.state); err != nil || !report.OK {
		t.Fatalf("state check with the rotated password: %+v, %v", report, err)
	}
	if _, err := BackupState(ctx, d.state, filepath.Join(root, "bundle"), "test", cli.BackupOptions{Unsigned: true}); err != nil {
		t.Fatalf("backup create with the rotated password: %v", err)
	}
	// The negative control: a stale password in the source is refused,
	// without being shown.
	if err := os.WriteFile(secret, []byte("stale-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := CheckState(ctx, d.state)
	if err == nil && report.OK {
		t.Fatal("state check passed with a stale password, so the source isn't what it connects with")
	}
	if shown := fmt.Sprintf("%+v %v", report, err); strings.Contains(shown, "stale-password") {
		t.Fatalf("state check shows the password: %s", shown)
	}
}

// A restore into a role reachable only through a password source, though
// the environment's PGPASSWORD is wrong, connects with the sources it is
// given (a command for the database, a file for the archive), records them
// in the restored storage.json without their values, and a daemon then
// starts on the restored directory with nothing added by hand. The negative
// control: the same restore without the sources is refused.
func TestRestoreIntoAPostgresRoleThroughAPasswordSource(t *testing.T) {
	dsn := os.Getenv("OPEN_CONDUIT_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set OPEN_CONDUIT_TEST_POSTGRES to a PostgreSQL URL to run the daemon against PostgreSQL (make test-postgres starts one)")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	role := "oc_restore_" + hex.EncodeToString(b)
	var database string
	if err := admin.QueryRow("SELECT current_database()").Scan(&database); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"CREATE ROLE " + role + " LOGIN PASSWORD 'restore-password'", "GRANT CREATE ON DATABASE " + database + " TO " + role} {
		if _, err := admin.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	// Registered before the schemas' drops, so it runs after them.
	t.Cleanup(func() {
		defer admin.Close()
		_, _ = admin.Exec("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1", role)
		_, _ = admin.Exec("REVOKE CREATE ON DATABASE " + database + " FROM " + role)
		if _, err := admin.Exec("DROP ROLE IF EXISTS " + role); err != nil {
			t.Errorf("drop role %s: %v", role, err)
		}
	})
	asRole := func() string {
		u, err := url.Parse(postgresLocation(t))
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.User(role)
		return u.String()
	}
	root, err := os.MkdirTemp("", "oc-pg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })

	// A bundle of a daemon's PostgreSQL state, taken as the environment's
	// user.
	d := serveBackend(t, root, "a", postgres.Name, postgresLocation(t), nil)
	await(t, d, d.ready, "the first daemon serving")
	d.cancel()
	if err := <-d.done; err != nil {
		t.Fatalf("the first daemon's clean stop: %v\n%s", err, d.log.text())
	}
	ctx := context.Background()
	bundle := filepath.Join(root, "bundle")
	if _, err := BackupState(ctx, d.state, bundle, "test", cli.BackupOptions{Unsigned: true}); err != nil {
		t.Fatalf("backup create: %v", err)
	}

	// Named before PGPASSWORD is set wrong, so their drops run after it is
	// put back.
	databaseAt, archiveAt := asRole(), asRole()
	leftAt, newAt, newArchiveAt := asRole(), asRole(), asRole()
	t.Setenv("PGPASSWORD", "not-the-password")
	secret := filepath.Join(root, "password")
	if err := os.WriteFile(secret, []byte("restore-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	o := cli.RestoreOptions{DatabaseLocation: databaseAt, ArchiveBackend: postgres.Name, ArchiveLocation: archiveAt, AcceptUnsigned: true}
	if _, err := RestoreState(ctx, bundle, filepath.Join(root, "refused"), o); err == nil {
		t.Fatal("a restore into the role with the environment's wrong password succeeded, so it doesn't show the source is what connects")
	}
	o.DatabasePassword = &cli.PasswordSource{Command: cat, Args: []string{secret}}
	o.ArchivePassword = &cli.PasswordSource{File: secret}
	restored := filepath.Join(root, "restored")
	if _, err := RestoreState(ctx, bundle, restored, o); err != nil {
		t.Fatalf("backup restore through the password sources: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(restored, storageFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "restore-password") {
		t.Fatalf("the restored storage.json holds the password: %s", data)
	}
	choice, err := readChoice(restored)
	if err != nil {
		t.Fatal(err)
	}
	if p := choice.Password; p == nil || p.Command != cat || len(p.Args) != 1 || p.Args[0] != secret {
		t.Fatalf("the recorded database password: %s", data)
	}
	if a := choice.Archive; a == nil || a.Password == nil || a.Password.File != secret {
		t.Fatalf("the recorded archive password: %s", data)
	}
	if report, err := CheckState(ctx, restored); err != nil || !report.OK {
		t.Fatalf("state check of the restored directory: %+v, %v", report, err)
	}
	served := serveChoice(t, root, "restored", string(data), nil)
	await(t, served, served.ready, "the daemon serving on the restored directory")
	served.cancel()
	if err := <-served.done; err != nil {
		t.Fatalf("the restored daemon's clean stop: %v\n%s", err, served.log.text())
	}

	// An in-place restore that an earlier attempt left an intent for, at a
	// location reachable only through that attempt's source, asks after the
	// leftover with the source the intent records, and goes on into a new
	// location behind its own.
	if _, err := RestoreState(ctx, bundle, filepath.Join(root, "left"), cli.RestoreOptions{DatabaseLocation: leftAt, DatabasePassword: o.DatabasePassword, AcceptUnsigned: true}); err != nil {
		t.Fatalf("putting state at the earlier attempt's location: %v", err)
	}
	intent := func(password string) {
		t.Helper()
		body := `{"location":"` + leftAt + `","database_sha256":"x","bundle":"earlier"` + password + `}`
		if err := os.WriteFile(filepath.Join(restored, restoreIntent), []byte(body+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	inPlace := cli.RestoreOptions{DatabaseLocation: newAt, DatabasePassword: o.DatabasePassword, ArchiveBackend: postgres.Name, ArchiveLocation: newArchiveAt, ArchivePassword: o.ArchivePassword, AcceptUnsigned: true}
	// The negative control: an intent that records no source is asked after
	// with the environment's wrong password, and refused.
	intent("")
	if _, err := RestoreInPlace(ctx, bundle, restored, inPlace); err == nil {
		t.Fatal("an in-place restore reached the earlier location with the environment's wrong password")
	}
	intent(`,"password":{"file":"` + secret + `"}`)
	info, err := RestoreInPlace(ctx, bundle, restored, inPlace)
	if err != nil {
		t.Fatalf("an in-place restore past an earlier attempt's intent: %v", err)
	}
	var reported bool
	for _, e := range info.InPlace.LaterTimeline {
		reported = reported || e.Path == leftAt
	}
	if !reported {
		t.Fatalf("the earlier attempt's leftover isn't reported: %+v", info.InPlace.LaterTimeline)
	}
	recorded, err := readChoice(restored)
	if err != nil || recorded.Location != newAt || recorded.Password == nil || recorded.Archive == nil || recorded.Archive.Password == nil {
		t.Fatalf("the directory restored in place names %+v, %v", recorded, err)
	}
	if report, err := CheckState(ctx, restored); err != nil || !report.OK {
		t.Fatalf("state check of the directory restored in place: %+v, %v", report, err)
	}
}

// A restore with a PostgreSQL archive into a role that holds nothing on the
// database, only USAGE and CREATE on the two schemas an operator pre-created
// for it, puts the state and the archive there, and a daemon then starts on
// the restored directory. The negative control: the same restore with the
// archive at a schema the operator didn't create is refused, since the role
// may not create one, so the role truly lacks the database's CREATE.
func TestRestoreIntoAPostgresRoleWithoutDatabaseCreate(t *testing.T) {
	dsn := os.Getenv("OPEN_CONDUIT_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set OPEN_CONDUIT_TEST_POSTGRES to a PostgreSQL URL to run the daemon against PostgreSQL (make test-postgres starts one)")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	role := "oc_schemas_" + hex.EncodeToString(b)
	var database string
	if err := admin.QueryRow("SELECT current_database()").Scan(&database); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("CREATE ROLE " + role + " LOGIN PASSWORD 'schemas-password'"); err != nil {
		t.Fatal(err)
	}
	// Registered before the schemas' drops, so it runs after them.
	t.Cleanup(func() {
		defer admin.Close()
		_, _ = admin.Exec("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1", role)
		if _, err := admin.Exec("DROP ROLE IF EXISTS " + role); err != nil {
			t.Errorf("drop role %s: %v", role, err)
		}
	})
	var databaseCreate bool
	if err := admin.QueryRow("SELECT has_database_privilege($1, $2, 'CREATE')", role, database).Scan(&databaseCreate); err != nil {
		t.Fatal(err)
	}
	if databaseCreate {
		t.Skipf("every role may create schemas in %s, so a role without database CREATE can't be made", database)
	}
	asRole := func(precreate bool) string {
		location := postgresLocation(t)
		u, err := url.Parse(location)
		if err != nil {
			t.Fatal(err)
		}
		if precreate {
			schema := u.Query().Get("search_path")
			for _, s := range []string{"CREATE SCHEMA " + schema, "GRANT USAGE, CREATE ON SCHEMA " + schema + " TO " + role} {
				if _, err := admin.Exec(s); err != nil {
					t.Fatal(err)
				}
			}
			// What the role made there goes before the schema does, so the
			// role's drop isn't refused.
			t.Cleanup(func() { _, _ = admin.Exec("DROP OWNED BY " + role) })
		}
		u.User = url.User(role)
		return u.String()
	}
	root, err := os.MkdirTemp("", "oc-pg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })

	d := serveBackend(t, root, "a", postgres.Name, postgresLocation(t), nil)
	await(t, d, d.ready, "the first daemon serving")
	d.cancel()
	if err := <-d.done; err != nil {
		t.Fatalf("the first daemon's clean stop: %v\n%s", err, d.log.text())
	}
	ctx := context.Background()
	bundle := filepath.Join(root, "bundle")
	if _, err := BackupState(ctx, d.state, bundle, "test", cli.BackupOptions{Unsigned: true}); err != nil {
		t.Fatalf("backup create: %v", err)
	}

	secret := filepath.Join(root, "password")
	if err := os.WriteFile(secret, []byte("schemas-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	password := &cli.PasswordSource{File: secret}
	o := cli.RestoreOptions{DatabaseLocation: asRole(true), DatabasePassword: password, ArchiveBackend: postgres.Name, ArchiveLocation: asRole(false), ArchivePassword: password, AcceptUnsigned: true}
	if _, err := RestoreState(ctx, bundle, filepath.Join(root, "refused"), o); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("a restore with the archive at a schema the role can't create: %v, want permission denied", err)
	}
	o.DatabaseLocation, o.ArchiveLocation = asRole(true), asRole(true)
	restored := filepath.Join(root, "restored")
	if _, err := RestoreState(ctx, bundle, restored, o); err != nil {
		t.Fatalf("backup restore --archive postgres into pre-created schemas: %v", err)
	}
	if report, err := CheckState(ctx, restored); err != nil || !report.OK {
		t.Fatalf("state check of the restored directory: %+v, %v", report, err)
	}
	data, err := os.ReadFile(filepath.Join(restored, storageFile))
	if err != nil {
		t.Fatal(err)
	}
	served := serveChoice(t, root, "restored", string(data), nil)
	await(t, served, served.ready, "the daemon serving on the restored directory")
	served.cancel()
	if err := <-served.done; err != nil {
		t.Fatalf("the restored daemon's clean stop: %v\n%s", err, served.log.text())
	}
}
