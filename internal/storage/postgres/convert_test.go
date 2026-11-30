package postgres_test

import (
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
)

func postgresSide() conformance.ConversionSide {
	return conformance.ConversionSide{Backend: postgres.Backend, Location: func(t *testing.T, _ string) string { return freshLocation(t) }}
}

// PostgreSQL converts to and from itself as the conversion suite requires;
// the pairs with SQLite run in internal/bootstrap.
func TestPostgresConversion(t *testing.T) {
	testDSN(t)
	conformance.RunConversion(t, conformance.ConversionHarness{Source: postgresSide(), Target: postgresSide()})
}
