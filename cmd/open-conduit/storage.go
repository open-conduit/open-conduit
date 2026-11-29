package main

// The release binary offers PostgreSQL as a coordination backend beside the
// built-in SQLite, so storage.json can put the state where several hosts reach
// it ({"backend": "postgres", "location": "postgres://..."}). Building the
// package in is all it takes: it registers itself with storage.RegisterBackend,
// and the composition root selects backends by name only.
import _ "github.com/open-conduit/open-conduit/internal/storage/postgres"
