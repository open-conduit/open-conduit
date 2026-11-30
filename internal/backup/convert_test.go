package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// importing is SQLite under another name, so a restore into it is a
// conversion, counting the imports it is asked for.
type importing struct {
	storage.Backend
	imports *int
}

func (b importing) Import(ctx context.Context, destination string, now time.Time, dump storage.Dump) error {
	*b.imports++
	return b.Backend.(storage.Importer).Import(ctx, destination, now, dump)
}

// opaque is SQLite with neither conversion contract.
type opaque struct{ storage.Backend }

// A restore with Target.DatabaseBackend naming another backend than the
// bundle's dumps the snapshot through the bundle's backend and imports it
// into the named one, fenced, and records the named backend (#948). A pair
// that can't convert is refused before anything is published.
func TestRestoreConvertsIntoAnotherBackend(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	root := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(root, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	files, err := artifacts.Open(filepath.Join(root, "live-artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	var lease domain.LeaseRef
	var revision domain.Revision
	err = db.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "scope", Name: "scope"}, 0); err != nil {
			return err
		}
		if err := tx.PutWork(domain.Work{ID: "work", Kind: "fixture.work", State: domain.WorkReady, ScopeID: "scope"}, 0); err != nil {
			return err
		}
		event := domain.Event{ID: "trigger", Type: "fixture.start", Source: "fixture", DeliveryID: "trigger", OccurredAt: now, ReceivedAt: now}
		if _, _, err := tx.AcceptEvent(event); err != nil {
			return err
		}
		if err := tx.PutExecution(domain.Execution{ID: "run", WorkID: "work", ExecutorBinding: "shell", State: domain.ExecutionPending, Attempt: 1, TriggerID: "trigger"}, 0); err != nil {
			return err
		}
		var err error
		lease, err = tx.Claim("run", "owner", time.Hour)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.View(ctx, func(tx storage.Tx) error {
		w, err := tx.Work("work")
		revision = w.Revision
		return err
	}); err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(root, "backup")
	if err := Create(ctx, bundle, nil, sqlite.Name, db, files, "test-build", kvRetention()); err != nil {
		t.Fatal(err)
	}

	imports := 0
	backends := func(name string) (storage.Backend, error) {
		switch name {
		case "converted":
			return importing{Backend: sqlite.Backend, imports: &imports}, nil
		case "opaque":
			return opaque{sqlite.Backend}, nil
		}
		return storage.LookupBackend(name)
	}

	// Neither a backend that can't import nor one that isn't known is
	// restored into, and neither publishes a directory.
	for _, name := range []string{"opaque", "unknown"} {
		refused := filepath.Join(root, "refused-"+name)
		err := Restore(ctx, bundle, refused, Trust{}, now, nil, backends, Target{DatabaseBackend: name, Artifacts: artifacts.Backend}, nil)
		if err == nil {
			t.Fatalf("restored into the %s backend", name)
		}
		if _, err := os.Lstat(refused); !os.IsNotExist(err) {
			t.Fatalf("a refused restore into %s published a directory: %v", name, err)
		}
	}
	// A bundle whose backend can't dump isn't converted either.
	dumpless := func(name string) (storage.Backend, error) {
		if name == sqlite.Name {
			return opaque{sqlite.Backend}, nil
		}
		return backends(name)
	}
	if err := Restore(ctx, bundle, filepath.Join(root, "refused-dump"), Trust{}, now, nil, dumpless, Target{DatabaseBackend: "converted", Artifacts: artifacts.Backend}, nil); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("restore from a backend that can't dump: %v", err)
	}
	if imports != 0 {
		t.Fatalf("a refused restore imported %d times", imports)
	}

	location := filepath.Join(root, "elsewhere", "conduit.db")
	destination := filepath.Join(root, "restored")
	var recorded string
	record := func(_, backend string) error { recorded = backend; return nil }
	if err := Restore(ctx, bundle, destination, Trust{}, now, nil, backends, Target{Database: location, DatabaseBackend: "converted", Artifacts: artifacts.Backend}, record); err != nil {
		t.Fatal(err)
	}
	if imports != 1 || recorded != "converted" {
		t.Fatalf("the restore imported %d times and recorded %q, want one import recorded as converted", imports, recorded)
	}
	restored, err := sqlite.Open(ctx, location)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	err = restored.View(ctx, func(tx storage.Tx) error {
		w, err := tx.Work("work")
		if err != nil {
			return err
		}
		if w.Revision != revision {
			return fmt.Errorf("work at revision %d, stored at %d", w.Revision, revision)
		}
		x, err := tx.Execution("run")
		if err == nil && x.Lease.Owner != "" {
			return fmt.Errorf("lease still held by %q", x.Lease.Owner)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.Transact(ctx, storage.Guard{Now: now, Lease: &lease}, func(tx storage.Tx) error { return tx.Put("fixture", "stale", nil) }); !errors.Is(err, storage.ErrLeaseLost) {
		t.Fatalf("the converted state kept stale authority: %v", err)
	}
	// The named location now holds state, so a second conversion into it is
	// refused.
	if err := Restore(ctx, bundle, filepath.Join(root, "again"), Trust{}, now, nil, backends, Target{Database: location, DatabaseBackend: "converted", Artifacts: artifacts.Backend}, nil); !errors.Is(err, os.ErrExist) {
		t.Fatalf("a conversion over state: %v", err)
	}
}
