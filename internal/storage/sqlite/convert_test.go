package sqlite_test

import (
	"path/filepath"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
)

func sqliteSide() conformance.ConversionSide {
	return conformance.ConversionSide{
		Backend:  sqlite.Backend,
		Location: func(t *testing.T, dir string) string { return filepath.Join(dir, "conduit.db") },
	}
}

// SQLite converts to and from itself as the conversion suite requires; the
// pairs with PostgreSQL run under make test-postgres (internal/bootstrap).
func TestSQLiteConversion(t *testing.T) {
	conformance.RunConversion(t, conformance.ConversionHarness{Source: sqliteSide(), Target: sqliteSide()})
}
