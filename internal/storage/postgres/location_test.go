package postgres_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

// A location names its state the same way from every host, or is refused.
func TestLocations(t *testing.T) {
	t.Setenv("PGPORT", "")
	t.Setenv("PGSERVICE", "")
	accepted := []struct {
		location, schema string
		conns            int
	}{
		{"postgres://oc@db.example:5432/conduit?search_path=oc", "oc", postgres.MaxConns},
		{"postgresql://oc@db.example/conduit?search_path=oc_state&sslmode=verify-full", "oc_state", postgres.MaxConns},
		{"postgres://db.example/conduit?search_path=oc&pool_max_conns=3", "oc", 3},
		{"postgres://db.example/conduit?search_path=select", "select", postgres.MaxConns},
		{"host=db.example port=5432 dbname=conduit search_path=oc", "oc", postgres.MaxConns},
		{"host=db.example dbname='con duit' search_path=oc user='it\\'s' pool_max_conns=16", "oc", 16},
		{"host=/var/run/postgresql dbname=conduit search_path=oc", "oc", postgres.MaxConns},
		{"postgres://a.example:5432,b.example:5432/conduit?search_path=oc&target_session_attrs=read-write", "oc", postgres.MaxConns},
	}
	for _, c := range accepted {
		schema, conns, err := postgres.ParseLocation(c.location)
		if err != nil || schema != c.schema || conns != c.conns {
			t.Errorf("%s: schema %q, %d connections, %v; want %q, %d", c.location, schema, conns, err, c.schema, c.conns)
		}
		if !postgres.Backend.(storage.SharedBackend).SharesLocation(c.location) {
			t.Errorf("%s is not shared", c.location)
		}
	}
	refused := []string{
		"",
		"/srv/open-conduit/conduit.db",
		"postgres:///conduit?search_path=oc",
		"postgres://db.example?search_path=oc",
		"postgres://db.example/conduit",
		"postgres://db.example/conduit?search_path=a,b",
		"postgres://db.example/conduit?search_path=$user",
		"postgres://db.example/conduit?search_path=Upper",
		"postgres://db.example/conduit?search_path=pg_catalog",
		"postgres://db.example/conduit?search_path=oc&service=prod",
		"postgres://db.example/conduit?search_path=oc&pool_max_conns=1",
		"postgres://db.example/conduit?search_path=oc&pool_max_conns=many",
		"postgres://db.example/conduit?search_path=oc&options=-c%20search_path%3Dother",
		"postgres://a.example,b.example/conduit?search_path=oc",
		"host=db.example search_path=oc",
		"dbname=conduit search_path=oc",
		"host=db.example dbname=conduit search_path=oc search_path=other",
		"host=db.example dbname='conduit search_path=oc",
		"postgres://oc:secret@db.example/conduit?search_path=oc",
		"postgres://oc:@db.example/conduit?search_path=oc",
		"postgres://db.example/conduit?search_path=oc&password=secret",
		"host=db.example dbname=conduit search_path=oc password=secret",
		"host=db.example dbname=conduit search_path=oc sslpassword=secret",
	}
	for _, location := range refused {
		if _, _, err := postgres.ParseLocation(location); !errors.Is(err, storage.ErrInvalid) {
			t.Errorf("%q: %v, want ErrInvalid", location, err)
		}
		if postgres.Backend.(storage.SharedBackend).SharesLocation(location) {
			t.Errorf("%q is shared though it is refused", location)
		}
	}
}

// The environment can't move a location that leaves the port to it.
func TestLocationPortFromTheEnvironmentIsRefused(t *testing.T) {
	for _, env := range []string{"PGPORT", "PGSERVICE"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, "6543")
			if _, _, err := postgres.ParseLocation("postgres://db.example/conduit?search_path=oc"); !errors.Is(err, storage.ErrInvalid) {
				t.Fatalf("a location whose port %s chooses: %v", env, err)
			}
		})
	}
	t.Setenv("PGPORT", "6543")
	if _, _, err := postgres.ParseLocation("postgres://db.example:5432/conduit?search_path=oc"); err != nil {
		t.Fatalf("a location with its own port: %v", err)
	}
}

// A location holding a password is refused, since it is stored and shown,
// and the refusal never repeats the password.
func TestLocationErrorsKeepTheSecret(t *testing.T) {
	for _, location := range []string{
		"postgres://oc:hunter2@db.example/conduit?search_path=oc&pool_max_conns=x",
		"host=db.example dbname=conduit search_path=oc password=hunter2 port=notaport",
		"postgres://db.example/conduit?search_path=oc&password=hunter2",
	} {
		_, _, err := postgres.ParseLocation(location)
		if !errors.Is(err, storage.ErrInvalid) || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "PGPASSWORD") {
			t.Errorf("%s: %v", location, err)
		}
	}
}
