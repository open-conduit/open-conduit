// Package postgrestest has what the tests that run against a PostgreSQL
// server share, whichever package they are in. It is for tests only.
package postgrestest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib" // the "pgx" database/sql driver
)

// LoginRole makes a role that logs in with password and may create schemas
// in the database dsn names, dropped when the test ends. It returns the
// role's name and a connection as dsn's own user, open until then. Call it
// before anything whose cleanup drops what the role owns, so the role's drop
// runs after it.
func LoginRole(t testing.TB, dsn, password string) (role string, admin *sql.DB) {
	t.Helper()
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	var database string
	if err := admin.QueryRow("SELECT quote_ident(current_database())").Scan(&database); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	role = "oc_role_" + hex.EncodeToString(b)
	if _, err := admin.Exec("CREATE ROLE " + role + " LOGIN PASSWORD '" + password + "'"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1", role); err != nil {
			t.Errorf("end the connections of role %s: %v", role, err)
		}
		// The role can't be dropped while it holds the grant, so a drop
		// after a failed revoke would only hide why.
		if err := changeDatabaseGrants(admin, "REVOKE CREATE ON DATABASE "+database+" FROM "+role); err != nil {
			t.Errorf("revoke role %s's grant on the database: %v", role, err)
			return
		}
		if _, err := admin.Exec("DROP ROLE " + role); err != nil {
			t.Errorf("drop role %s: %v", role, err)
		}
	})
	if err := changeDatabaseGrants(admin, "GRANT CREATE ON DATABASE "+database+" TO "+role); err != nil {
		t.Fatalf("grant role %s CREATE on the database: %v", role, err)
	}
	return role, admin
}

// changeDatabaseGrants runs a GRANT or REVOKE on the database, one at a time
// across every process testing against it. Each rewrites the database's one
// row in pg_database, and PostgreSQL refuses the second of two that do so at
// once ("tuple concurrently updated") rather than have it wait. The lock is
// the transaction's, so it is let go on the connection that took it, once
// the change is committed.
func changeDatabaseGrants(admin *sql.DB, statement string) error {
	tx, err := admin.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "open-conduit-test-database-grants"); err != nil {
		return fmt.Errorf("wait for the other tests' grants: %w", err)
	}
	if _, err := tx.Exec(statement); err != nil {
		return err
	}
	return tx.Commit()
}
