package bootstrap

import (
	"path/filepath"
	"testing"

	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
)

// A restore converting into another backend binds its database password to
// that backend alone: the bundle's backend only reads the bundle, so a SQLite
// bundle converts onto a PostgreSQL role with a password source (#948).
func TestRestorePasswordBindsTheBackendRestoredInto(t *testing.T) {
	password := &cli.PasswordSource{File: filepath.Join(t.TempDir(), "password")}
	o := cli.RestoreOptions{DatabaseBackend: postgres.Name, DatabaseLocation: "host=db dbname=c search_path=oc", DatabasePassword: password}
	if _, err := restoreBackendsFor(o)(sqlite.Name); err != nil {
		t.Fatalf("the bundle's SQLite backend under a conversion onto PostgreSQL: %v", err)
	}
	if _, err := restoreBackendsFor(o)(postgres.Name); err != nil {
		t.Fatalf("the PostgreSQL backend restored into: %v", err)
	}
	// The negative control: restoring into SQLite itself, the password is
	// bound to it, which takes none.
	o.DatabaseBackend = ""
	if _, err := restoreBackendsFor(o)(sqlite.Name); err == nil {
		t.Fatal("SQLite took a password, so the conversion case shows nothing")
	}
	if got := restoredBackend(o, sqlite.Name); got != sqlite.Name {
		t.Fatalf("restored backend %q without --database-backend", got)
	}
	o.DatabaseBackend = postgres.Name
	if got := restoredBackend(o, sqlite.Name); got != postgres.Name {
		t.Fatalf("restored backend %q with --database-backend postgres", got)
	}
}
