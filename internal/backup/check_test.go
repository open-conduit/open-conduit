package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// A check reads every artifact back and imports none, so it finds what a
// restore would, whichever artifact it is, and leaves an empty directory.
func TestCheckOnlyFindsADamagedArtifact(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	db, err := sqlite.Open(ctx, filepath.Join(root, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	files, err := artifacts.Open(filepath.Join(root, "live"))
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	// More than are read at once.
	refs := make([]domain.ArtifactRef, 3*parallelism)
	for i := range refs {
		w, err := files.Create(ctx, "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprintf(w, "transcript %02d", i); err != nil {
			t.Fatal(err)
		}
		if refs[i], err = w.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "scope", Name: "scope"}, 0); err != nil {
			return err
		}
		if err := tx.PutWork(domain.Work{ID: "work", Kind: "fixture.work", State: domain.WorkReady, ScopeID: "scope"}, 0); err != nil {
			return err
		}
		if _, _, err := tx.AcceptEvent(domain.Event{ID: "trigger", Type: "fixture.start", Source: "fixture", DeliveryID: "trigger", OccurredAt: now, ReceivedAt: now}); err != nil {
			return err
		}
		return tx.PutExecution(domain.Execution{ID: "run", WorkID: "work", ExecutorBinding: "shell", State: domain.ExecutionPending, Attempt: 1, TriggerID: "trigger", Artifacts: refs}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	carried, shared := filepath.Join(root, "carried"), filepath.Join(root, "shared")
	if err := Create(ctx, carried, nil, sqlite.Name, db, files, "test", kvRetention()); err != nil {
		t.Fatal(err)
	}
	if err := CreateScheduled(ctx, shared, nil, sqlite.Name, db, files, nil, "test", kvRetention(), ReadBack{}); err != nil {
		t.Fatal(err)
	}
	checks := 0
	check := func(bundle string) error {
		checks++
		out := filepath.Join(root, fmt.Sprintf("check-%d", checks))
		err := Restore(ctx, bundle, out, Trust{}, now, nil, storage.LookupBackend, Target{Artifacts: artifacts.Backend, CheckOnly: true}, nil)
		if err == nil {
			if left, _ := os.ReadDir(out); len(left) != 0 {
				t.Fatalf("a check left %v", left)
			}
		}
		return err
	}
	m, err := readManifest(filepath.Join(shared, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	last := refs[len(refs)-1]
	object := ""
	for _, e := range m.SharedArtifacts {
		if e.Ref == last {
			object = filepath.Join(root, e.objectName(), ObjectFile)
		}
	}
	for bundle, path := range map[string]string{
		carried: filepath.Join(carried, "artifacts", "objects", last.ID[:2], last.ID, "data"),
		shared:  object,
	} {
		if err := check(bundle); err != nil {
			t.Fatalf("a whole bundle: %v", err)
		}
		good, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		flipped := []byte(strings.ToUpper(string(good)))
		for name, bad := range map[string][]byte{"changed": flipped, "short": good[1:], "long": append(good[:len(good):len(good)], '!')} {
			if err := os.WriteFile(path, bad, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := check(bundle); !errors.Is(err, storage.ErrCorrupt) {
				t.Fatalf("%s: a %s artifact: %v", filepath.Base(bundle), name, err)
			}
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := check(bundle); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: a missing artifact: %v", filepath.Base(bundle), err)
		}
	}
}

// The first failure stops the rest and is the one returned.
func TestInParallelReturnsTheFirstError(t *testing.T) {
	if err := inParallel(context.Background(), 0, nil); err != nil {
		t.Fatal(err)
	}
	err := inParallel(context.Background(), 1000, func(ctx context.Context, i int) error {
		if i == 3 {
			return io.ErrUnexpectedEOF
		}
		return nil
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := inParallel(ctx, 1000, func(context.Context, int) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}
