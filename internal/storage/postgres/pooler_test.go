package postgres_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

// Which poolers the store may be reached through: domain-storage.md's
// table states the answers from the tests here.

// pgbouncerEnv names a PgBouncer in front of the test server, with a
// database for each pool mode (testdata/pgbouncer/pgbouncer.ini); make
// test-postgres starts one.
const pgbouncerEnv = "OPEN_CONDUIT_TEST_PGBOUNCER"

// TestPoolersAreRefused: a store reached through PgBouncer is refused at
// open, in either pool mode, before it reads or writes a table. In
// transaction mode the server sessions are shared between connections; in
// session mode, the pooler dropped the idle limit the store connects with.
// Each refusal is ErrInvalid and says which. The control is every other test
// here, which opens the same server directly.
func TestPoolersAreRefused(t *testing.T) {
	base := os.Getenv(pgbouncerEnv)
	if base == "" {
		t.Skipf("set %s to a PgBouncer URL with transaction and session databases to run the pooler tests (make test-postgres starts one)", pgbouncerEnv)
	}
	testDSN(t)
	for _, c := range []struct{ mode, says string }{
		{"transaction", "shares server sessions"},
		{"session", "idle_in_transaction_session_timeout"},
	} {
		t.Run(c.mode, func(t *testing.T) {
			u, err := url.Parse(base)
			if err != nil {
				t.Fatal(err)
			}
			u.Path = "/" + c.mode
			direct := freshLocation(t)
			schema, _, err := postgres.ParseLocation(direct)
			if err != nil {
				t.Fatal(err)
			}
			pooled := withSearchPath(t, u.String(), schema)
			ctx := context.Background()
			s, err := postgres.Open(ctx, pooled)
			if err == nil {
				s.Close()
				t.Fatalf("opened through PgBouncer in %s mode", c.mode)
			}
			if !errors.Is(err, storage.ErrInvalid) || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("through PgBouncer in %s mode: %v, want %v saying %q", c.mode, err, storage.ErrInvalid, c.says)
			}
			if present, err := postgres.Backend.Present(ctx, direct); err != nil || present {
				t.Fatalf("the refused open left state behind: present %v, %v", present, err)
			}
			if _, err := postgres.Backend.Present(ctx, pooled); !errors.Is(err, storage.ErrInvalid) {
				t.Fatalf("a presence check through PgBouncer in %s mode: %v, want %v", c.mode, err, storage.ErrInvalid)
			}
		})
	}
}

// TestUnsupportedStartupParameterIsInvalid: PgBouncer's refusal of a startup
// parameter it doesn't carry, its default for the store's idle limit, is
// ErrInvalid saying so, not an error to retry.
func TestUnsupportedStartupParameterIsInvalid(t *testing.T) {
	err := postgres.MapError(&pgconn.PgError{Severity: "FATAL", Code: "08P01", Message: "unsupported startup parameter: idle_in_transaction_session_timeout"})
	if !errors.Is(err, storage.ErrInvalid) || !strings.Contains(err.Error(), "pooler") {
		t.Fatalf("got %v, want %v naming the pooler", err, storage.ErrInvalid)
	}
	if errors.Is(err, storage.ErrTransient) {
		t.Fatalf("%v is transient", err)
	}
	other := postgres.MapError(&pgconn.PgError{Severity: "FATAL", Code: "08P01", Message: "invalid frontend message type"})
	if errors.Is(other, storage.ErrInvalid) {
		t.Fatalf("another protocol violation is %v", other)
	}
}
