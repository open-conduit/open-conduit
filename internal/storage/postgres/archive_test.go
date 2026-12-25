package postgres_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/storage"
)

func archiveHarness(t *testing.T) conformance.EventArchiveHarness {
	testDSN(t)
	return conformance.EventArchiveHarness{
		Backend:  postgres.ArchiveBackend,
		Location: func(t *testing.T, _ string) string { return freshLocation(t) },
	}
}

func TestEventArchiveConformance(t *testing.T) {
	conformance.RunEventArchive(t, archiveHarness(t))
}

// The archive is registered under the backend's name and says it is shared,
// so a daemon on shared state archives into it.
func TestEventArchiveIsSharedAndRegistered(t *testing.T) {
	testDSN(t)
	b, err := storage.LookupEventArchiveBackend(postgres.Name)
	if err != nil || b != postgres.ArchiveBackend {
		t.Fatalf("lookup %q: %v, %v", postgres.Name, b, err)
	}
	a, err := b.Open(context.Background(), freshLocation(t))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	r, ok := a.(storage.EventArchiveReach)
	if !ok {
		t.Fatal("the archive doesn't say whether it is shared")
	}
	if shared, stated := r.SharesLocation(); !shared || !stated {
		t.Fatalf("SharesLocation = %v, %v; want shared, stated", shared, stated)
	}
}

// An archive made before archived_events_key gains it when it is opened, so a
// key is looked up in it by an index too, and keeps what it held.
func TestEventArchiveGainsTheKeyIndex(t *testing.T) {
	testDSN(t)
	ctx := context.Background()
	location := freshLocation(t)
	indexed := func() (n int) {
		t.Helper()
		db, err := sql.Open("pgx", location)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.QueryRow("SELECT count(*) FROM pg_indexes WHERE schemaname=$1 AND indexname='archived_events_key'", schemaOf(t, location)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	a, err := postgres.ArchiveBackend.Open(ctx, location)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	held := domain.AcceptedEvent{Sequence: 1, Routed: true, ScopeID: "scope", Event: domain.Event{ID: "held", Type: "test.changed", Source: "test", DeliveryID: "held", OccurredAt: now, ReceivedAt: now,
		CorrelationKey: &domain.CorrelationKey{Source: "test", ExternalID: "issue/12/generation/2"}}}
	if err = errors.Join(a.PutEvents(ctx, []domain.AcceptedEvent{held}), a.Close()); err != nil {
		t.Fatal(err)
	}
	raw(t, location, "DROP INDEX archived_events_key")
	if n := indexed(); n != 0 {
		t.Fatalf("the older archive has %d key indexes", n)
	}
	for range 2 {
		if a, err = postgres.ArchiveBackend.Open(ctx, location); err != nil {
			t.Fatal(err)
		}
		got, err := a.QueryEvents(ctx, storage.EventQuery{Key: "issue/12", Newest: true, Limit: 1})
		if err != nil || len(got) != 1 || got[0].Event.ID != "held" {
			t.Fatalf("the key's Events after opening: %+v, %v", got, err)
		}
		if err = a.Close(); err != nil {
			t.Fatal(err)
		}
		if n := indexed(); n != 1 {
			t.Fatalf("opened, the archive has %d key indexes, want 1", n)
		}
	}
}

// An archive and the coordination state never share a schema: each refuses
// the other's, and the archive refuses a schema holding anything else.
func TestEventArchiveKeepsASchemaOfItsOwn(t *testing.T) {
	testDSN(t)
	ctx := context.Background()
	state := freshLocation(t)
	s, err := postgres.Open(ctx, state)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if a, err := postgres.ArchiveBackend.Open(ctx, state); !errors.Is(err, storage.ErrInvalid) {
		if a != nil {
			a.Close()
		}
		t.Fatalf("an archive in the state's schema: %v, want %v", err, storage.ErrInvalid)
	}
	archive := freshLocation(t)
	a, err := postgres.ArchiveBackend.Open(ctx, archive)
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	if s, err := postgres.Open(ctx, archive); !errors.Is(err, storage.ErrInvalid) {
		if s != nil {
			s.Close()
		}
		t.Fatalf("state in the archive's schema: %v, want %v", err, storage.ErrInvalid)
	}
	other := freshLocation(t)
	raw(t, testDSN(t), "CREATE SCHEMA "+schemaOf(t, other), "CREATE TABLE "+schemaOf(t, other)+".notes (id text)")
	if a, err := postgres.ArchiveBackend.Open(ctx, other); !errors.Is(err, storage.ErrInvalid) {
		if a != nil {
			a.Close()
		}
		t.Fatalf("an archive in a schema with other tables: %v, want %v", err, storage.ErrInvalid)
	}
}

// Two hosts writing one archive at once store each record once, and a
// record one host stored is the same record the other finds.
func TestEventArchiveTakesConcurrentWriters(t *testing.T) {
	testDSN(t)
	ctx := context.Background()
	location := freshLocation(t)
	var archives []storage.EventArchive
	for range 2 {
		a, err := postgres.ArchiveBackend.Open(ctx, location)
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		archives = append(archives, a)
	}
	at := time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)
	batch := make([]domain.AcceptedEvent, 50)
	for i := range batch {
		batch[i] = domain.AcceptedEvent{Event: domain.Event{ID: domain.ID("e" + string(rune('a'+i%26)) + string(rune('a'+i/26))), Type: "test", Source: "test", DeliveryID: "d", OccurredAt: at, ReceivedAt: at}, Sequence: uint64(i + 1), Routed: true}
	}
	errs := make(chan error, len(archives))
	for _, a := range archives {
		go func() { errs <- a.PutEvents(ctx, batch) }()
	}
	for range archives {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	got, err := archives[1].Events(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(batch) {
		t.Fatalf("%d records held, want %d", len(got), len(batch))
	}
}

// A store and an archive opening one empty schema at the same moment never
// both make their tables there: they create under one lock, so exactly one
// of them opens.
func TestEventArchiveAndStoreRaceForOneSchema(t *testing.T) {
	testDSN(t)
	ctx := context.Background()
	for range 10 {
		location := freshLocation(t)
		start := make(chan struct{})
		results := make(chan error, 2)
		go func() {
			<-start
			s, err := postgres.Open(ctx, location)
			if err == nil {
				s.Close()
			}
			results <- err
		}()
		go func() {
			<-start
			a, err := postgres.ArchiveBackend.Open(ctx, location)
			if err == nil {
				a.Close()
			}
			results <- err
		}()
		close(start)
		opened := 0
		for range 2 {
			switch err := <-results; {
			case err == nil:
				opened++
			case !errors.Is(err, storage.ErrInvalid):
				t.Fatal(err)
			}
		}
		if opened != 1 {
			t.Fatalf("%d of a store and an archive opened one schema", opened)
		}
	}
}
