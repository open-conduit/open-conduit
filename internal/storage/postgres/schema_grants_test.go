package postgres_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

// schemaRole makes a role that logs in with password and holds nothing on
// the database, not even CREATE, dropped when the test ends. Each location
// it returns names a schema the test owner has pre-created, to which the
// role is granted grants ("USAGE, CREATE" or "USAGE"), reached as the role.
func schemaRole(t *testing.T, password string, grants ...string) []string {
	t.Helper()
	dsn := testDSN(t)
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	role := "oc_schema_" + hex.EncodeToString(b)
	var db string
	if err := admin.QueryRow("SELECT current_database()").Scan(&db); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("CREATE ROLE " + role + " LOGIN PASSWORD '" + password + "'"); err != nil {
		t.Fatal(err)
	}
	// Registered first, so it runs after the schemas' drops.
	t.Cleanup(func() {
		defer admin.Close()
		_, _ = admin.Exec("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1", role)
		if _, err := admin.Exec("DROP ROLE IF EXISTS " + role); err != nil {
			t.Errorf("drop role %s: %v", role, err)
		}
	})
	var dbCreate bool
	if err := admin.QueryRow("SELECT has_database_privilege($1, $2, 'CREATE')", role, db).Scan(&dbCreate); err != nil {
		t.Fatal(err)
	}
	// A server that grants PUBLIC CREATE on the database can't make the role
	// this test needs.
	if dbCreate {
		t.Skipf("every role may create schemas in %s, so a role without database CREATE can't be made", db)
	}
	var locations []string
	for _, g := range grants {
		location := freshLocation(t)
		schema := schemaOf(t, location)
		for _, s := range []string{"CREATE SCHEMA " + schema, "GRANT " + g + " ON SCHEMA " + schema + " TO " + role} {
			if _, err := admin.Exec(s); err != nil {
				t.Fatal(err)
			}
		}
		// The role owns what it creates there; drop it before the schema
		// goes, so the role's drop isn't refused.
		t.Cleanup(func() { _, _ = admin.Exec("DROP OWNED BY " + role) })
		u, err := url.Parse(location)
		if err != nil {
			t.Skipf("the role test needs %s as a URL", dsnEnv)
		}
		u.User = url.User(role)
		locations = append(locations, u.String())
	}
	return locations
}

// asRole binds the store's and the archive's backends to password, so they
// connect as the role whatever the environment's PGPASSWORD says.
func asRole(password string) (storage.Backend, storage.EventArchiveBackend) {
	source := func(context.Context) (string, error) { return password, nil }
	return postgres.Backend.(storage.CredentialBackend).WithCredential(source),
		postgres.ArchiveBackend.(storage.CredentialEventArchiveBackend).WithCredential(source)
}

func permissionDenied(err error) bool {
	var e *pgconn.PgError
	return errors.As(err, &e) && e.Code == "42501"
}

// An installation's role granted USAGE and CREATE on schemas an operator
// pre-created, and nothing on the database, opens both its state store and
// its event archive there, and opens them again. The negative control: the
// CREATE SCHEMA IF NOT EXISTS the archive used to run is refused to that
// role though the schema exists, because PostgreSQL checks the database's
// CREATE first.
func TestStoreAndArchiveNeedNoDatabaseCreateOnPreCreatedSchemas(t *testing.T) {
	locations := schemaRole(t, "schema-password", "USAGE, CREATE", "USAGE, CREATE")
	state, archive := locations[0], locations[1]
	ctx := context.Background()

	store, archives := asRole("schema-password")

	u, err := url.Parse(archive)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(u.User.Username(), "schema-password")
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("CREATE SCHEMA IF NOT EXISTS " + schemaOf(t, archive))
	db.Close()
	if !permissionDenied(err) {
		t.Fatalf("CREATE SCHEMA IF NOT EXISTS on an existing schema as the role: %v, want permission denied", err)
	}

	for i := 0; i < 2; i++ {
		s, err := store.Open(ctx, state)
		if err != nil {
			t.Fatalf("open %d of the store as the role: %v", i+1, err)
		}
		s.Close()
		a, err := archives.Open(ctx, archive)
		if err != nil {
			t.Fatalf("open %d of the archive as the role: %v", i+1, err)
		}
		a.Close()
	}
}

// An archive whose schema exists but whose role may only use it, not create
// in it, is refused as it is made, saying so; so is one whose schema is
// absent, which the role may not create.
func TestArchiveRefusesARoleThatCantCreateInItsSchema(t *testing.T) {
	locations := schemaRole(t, "schema-password", "USAGE")
	_, archives := asRole("schema-password")
	ctx := context.Background()
	a, err := archives.Open(ctx, locations[0])
	if err == nil {
		a.Close()
		t.Fatal("an archive opened in a schema its role can't create in")
	}
	if !permissionDenied(err) || !strings.Contains(err.Error(), "creating the event archive") {
		t.Fatalf("an archive in a schema its role can't create in: %v, want a permission error creating the event archive", err)
	}

	u, err := url.Parse(locations[0])
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schemaOf(t, freshLocation(t)))
	u.RawQuery = q.Encode()
	a, err = archives.Open(ctx, u.String())
	if err == nil {
		a.Close()
		t.Fatal("an archive opened in an absent schema its role can't create")
	}
	if !permissionDenied(err) || !strings.Contains(err.Error(), "creating schema") {
		t.Fatalf("an archive in an absent schema its role can't create: %v, want a permission error creating the schema", err)
	}
}
