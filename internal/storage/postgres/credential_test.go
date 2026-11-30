package postgres_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

// loginRole makes a role that logs in with password and may create schemas
// in the test database, dropped when the test ends, and returns a location
// for a fresh schema reached as it, holding no password.
func loginRole(t *testing.T, password string) (location string, admin *sql.DB) {
	t.Helper()
	dsn := testDSN(t)
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	role := "oc_role_" + hex.EncodeToString(b)
	var db string
	if err := admin.QueryRow("SELECT current_database()").Scan(&db); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("CREATE ROLE " + role + " LOGIN PASSWORD '" + password + "'"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("GRANT CREATE ON DATABASE " + db + " TO " + role); err != nil {
		t.Fatal(err)
	}
	// Registered first, so it runs after the schema's drop.
	t.Cleanup(func() {
		defer admin.Close()
		_, _ = admin.Exec("REVOKE CREATE ON DATABASE " + db + " FROM " + role)
		if _, err := admin.Exec("DROP ROLE IF EXISTS " + role); err != nil {
			t.Errorf("drop role %s: %v", role, err)
		}
	})
	u, err := url.Parse(freshLocation(t))
	if err != nil {
		t.Skipf("the role test needs %s as a URL", dsnEnv)
	}
	u.User = url.User(role)
	return u.String(), admin
}

// rotating is a password source a test changes, as a token minter or a
// rotated file would.
type rotating struct {
	mu    sync.Mutex
	value string
	asked int
}

func (r *rotating) set(v string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.value = v
}

func (r *rotating) get(context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked++
	return r.value, nil
}

// A backend bound to a password source asks it as each connection opens, so
// a password rotated under an open Store is used by its next connection, with
// no reopen, and it wins over the PGPASSWORD the environment gives. The
// source's wrong answer, the negative control, fails the next connection
// without showing the password.
func TestPasswordSourceRotatesUnderAnOpenStore(t *testing.T) {
	location, admin := loginRole(t, "first-password")
	role, _ := url.Parse(location)
	t.Setenv("PGPASSWORD", "not-the-password")
	source := &rotating{value: "first-password"}
	backend := postgres.Backend.(storage.CredentialBackend).WithCredential(source.get)
	ctx := context.Background()
	db, err := backend.Open(ctx, location)
	if err != nil {
		t.Fatalf("open with the first password: %v", err)
	}
	defer db.Close()
	s := db.(*postgres.Store)
	view := func() error { return s.View(ctx, func(storage.Tx) error { return nil }) }
	if err := view(); err != nil {
		t.Fatal(err)
	}

	if _, err := admin.Exec("ALTER ROLE " + role.User.Username() + " PASSWORD 'second-password'"); err != nil {
		t.Fatal(err)
	}
	source.set("second-password")
	postgres.ReleaseIdle(s)
	before := source.asked
	if err := view(); err != nil {
		t.Fatalf("a new connection after the rotation: %v", err)
	}
	if source.asked == before {
		t.Fatal("the new connection didn't ask the source")
	}

	source.set("stale-password")
	postgres.ReleaseIdle(s)
	err = view()
	if err == nil {
		t.Fatal("a new connection with a wrong password succeeded, so the source isn't what it connects with")
	}
	if strings.Contains(err.Error(), "stale-password") {
		t.Fatalf("the error shows the password: %v", err)
	}
}

// The source's error is what the connection fails with, wrapped, and a source
// that gives nothing fails it too.
func TestPasswordSourceErrorsFailTheConnection(t *testing.T) {
	location, _ := loginRole(t, "a-password")
	ctx := context.Background()
	refused := errors.New("the token minter is down")
	backend := postgres.Backend.(storage.CredentialBackend).WithCredential(func(context.Context) (string, error) { return "", refused })
	if _, err := backend.Present(ctx, location); !errors.Is(err, refused) {
		t.Fatalf("present with a failing source: %v", err)
	}
	empty := postgres.Backend.(storage.CredentialBackend).WithCredential(func(context.Context) (string, error) { return "", nil })
	if _, err := empty.Present(ctx, location); err == nil || !strings.Contains(err.Error(), "empty password") {
		t.Fatalf("present with an empty password: %v", err)
	}
	archive := postgres.ArchiveBackend.(storage.CredentialEventArchiveBackend).WithCredential(func(context.Context) (string, error) { return "a-password", nil })
	a, err := archive.Open(ctx, location)
	if err != nil {
		t.Fatalf("the archive with its password source: %v", err)
	}
	_ = a.Close()
}
