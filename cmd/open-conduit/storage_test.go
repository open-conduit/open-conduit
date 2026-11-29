package main

import (
	"testing"

	"github.com/open-conduit/open-conduit/storage"
)

// The release binary can select the shared PostgreSQL backend by name.
func TestReleaseOffersPostgres(t *testing.T) {
	b, err := storage.LookupBackend("postgres")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.(storage.SharedBackend); !ok {
		t.Fatal("the postgres backend offers no takeover")
	}
}
