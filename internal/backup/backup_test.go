package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

func TestBundleRoundTripAndRefusal(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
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
	w, err := files.Create(ctx, "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, "durable transcript"); err != nil {
		t.Fatal(err)
	}
	ref, err := w.Commit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	key := domain.CorrelationKey{Source: "fixture/account", ExternalID: "thread"}
	var lease domain.LeaseRef
	err = db.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "scope", Name: "scope"}, 0); err != nil {
			return fmt.Errorf("scope: %w", err)
		}
		if err := tx.PutWork(domain.Work{ID: "work", Kind: "fixture.work", State: domain.WorkReady, ScopeID: "scope", CorrelationKeys: []domain.CorrelationKey{key}}, 0); err != nil {
			return fmt.Errorf("work: %w", err)
		}
		event := domain.Event{ID: "trigger", Type: "fixture.start", Source: "fixture", DeliveryID: "trigger", OccurredAt: now, ReceivedAt: now}
		if _, _, err := tx.AcceptEvent(event); err != nil {
			return fmt.Errorf("event: %w", err)
		}
		if err := tx.PutExecution(domain.Execution{ID: "run", WorkID: "work", ExecutorBinding: "shell", State: domain.ExecutionPending, Attempt: 1, TriggerID: "trigger", Artifacts: []domain.ArtifactRef{ref}}, 0); err != nil {
			return fmt.Errorf("execution: %w", err)
		}
		var err error
		lease, err = tx.Claim("run", "owner", time.Hour)
		if err != nil {
			return fmt.Errorf("claim: %w", err)
		}
		event.ID, event.DeliveryID = "due", "due"
		return tx.PutTimer(domain.Timer{ID: "timer", FireAt: now.Add(time.Hour), Event: event}, 0)
	})
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(root, "backup")
	if err := Create(ctx, bundle, nil, sqlite.Name, db, files, "test-build", kvRetention()); err != nil {
		t.Fatal(err)
	}
	if err := Create(ctx, bundle, nil, sqlite.Name, db, files, "test-build", kvRetention()); err == nil {
		t.Fatal("overwrote existing backup")
	}
	// Later coordination state is deliberately outside the captured snapshot.
	if err := db.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error { return tx.Put("fixture", "later", []byte("new")) }); err != nil {
		t.Fatal(err)
	}
	// What the caller records goes into the staged directory: a failure
	// publishes nothing, and success publishes it with the state.
	refused := filepath.Join(root, "refused")
	if err := Restore(ctx, bundle, refused, Trust{}, now, nil, storage.LookupBackend, Target{Artifacts: artifacts.Backend}, func(string, string) error { return errors.New("record failed") }); err == nil {
		t.Fatal("restore published despite a failed record")
	}
	if _, err := os.Lstat(refused); !os.IsNotExist(err) {
		t.Fatalf("a failed record left a published directory: %v", err)
	}
	destination := filepath.Join(root, "restored")
	record := func(dir, backend string) error {
		if dir == destination || backend != sqlite.Name {
			return fmt.Errorf("record got %s, %s", dir, backend)
		}
		return os.WriteFile(filepath.Join(dir, "recorded"), []byte(backend), 0o600)
	}
	if err := Restore(ctx, bundle, destination, Trust{}, now, nil, storage.LookupBackend, Target{Artifacts: artifacts.Backend}, record); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(destination, "recorded")); err != nil {
		t.Fatalf("record not published with the state: %v", err)
	}
	// A target outside the directory is the operator's chosen store: a
	// failed restore takes back what it imported there, a successful one
	// leaves the content in it, and a store that already holds content is
	// refused rather than mixed with the bundle's.
	elsewhere := filepath.Join(root, "chosen-artifacts")
	chosen := Target{Artifacts: artifacts.Backend, ArtifactLocation: elsewhere}
	if err := Restore(ctx, bundle, filepath.Join(root, "refused-chosen"), Trust{}, now, nil, storage.LookupBackend, chosen, func(string, string) error { return errors.New("record failed") }); err == nil {
		t.Fatal("restore into a chosen store published despite a failed record")
	}
	if held := listAll(t, elsewhere); len(held) != 0 {
		t.Fatalf("a failed restore left %d artifacts in the chosen store", len(held))
	}
	if err := Restore(ctx, bundle, filepath.Join(root, "restored-chosen"), Trust{}, now, nil, storage.LookupBackend, chosen, nil); err != nil {
		t.Fatal(err)
	}
	if held := listAll(t, elsewhere); len(held) != 1 || held[0].Ref != ref {
		t.Fatalf("chosen store holds %+v, want the bundle's one artifact", held)
	}
	if _, err := os.Stat(filepath.Join(root, "restored-chosen", "artifacts")); !os.IsNotExist(err) {
		t.Fatalf("a restore into a chosen store also made the directory's own: %v", err)
	}
	if err := Restore(ctx, bundle, filepath.Join(root, "restored-again"), Trust{}, now, nil, storage.LookupBackend, chosen, nil); err == nil || !strings.Contains(err.Error(), "already holds content") {
		t.Fatalf("restore into a store with content: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "restored-again")); !os.IsNotExist(err) {
		t.Fatalf("a refused restore published a directory: %v", err)
	}
	// A database location outside the directory: the restored directory
	// holds no database of its own, what was restored is at the location
	// with its leases fenced, a location holding state is refused before
	// anything is imported, and a failure before the write leaves it absent.
	external := filepath.Join(root, "server", "conduit.db")
	toServer := Target{Database: external, Artifacts: artifacts.Backend}
	refusing := func(string) (storage.Backend, error) { return refusingRead{sqlite.Backend}, nil }
	if err := Restore(ctx, bundle, filepath.Join(root, "refused-server"), Trust{}, now, nil, refusing, toServer, nil); err == nil || !strings.Contains(err.Error(), "refused by check") {
		t.Fatalf("restore past a failed snapshot check: %v", err)
	}
	if _, err := os.Lstat(external); !os.IsNotExist(err) {
		t.Fatalf("a failed check wrote to the named location: %v", err)
	}
	// A failure after the write says the location now needs clearing.
	late := filepath.Join(root, "server-late", "conduit.db")
	if err := Restore(ctx, bundle, filepath.Join(root, "refused-late"), Trust{}, now, nil, storage.LookupBackend, Target{Database: late, Artifacts: artifacts.Backend}, func(string, string) error { return errors.New("record failed") }); err == nil || !strings.Contains(err.Error(), late) || !strings.Contains(err.Error(), "clear it") {
		t.Fatalf("a failure after writing the location: %v", err)
	}
	if err := Restore(ctx, bundle, filepath.Join(root, "restored-server"), Trust{}, now, nil, storage.LookupBackend, toServer, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, "restored-server", snapshotName)); !os.IsNotExist(err) {
		t.Fatalf("a restore to a location also wrote the directory's own database: %v", err)
	}
	onServer, err := sqlite.Backend.Open(ctx, external)
	if err != nil {
		t.Fatal(err)
	}
	err = onServer.View(ctx, func(tx storage.Tx) error {
		x, err := tx.Execution("run")
		if err == nil && x.Lease.Owner != "" {
			return fmt.Errorf("lease still held by %q", x.Lease.Owner)
		}
		return err
	})
	if closeErr := onServer.Close(); err != nil || closeErr != nil {
		t.Fatalf("restored location: %v, %v", err, closeErr)
	}
	if err := Restore(ctx, bundle, filepath.Join(root, "refused-occupied"), Trust{}, now, nil, storage.LookupBackend, Target{Database: external, Artifacts: artifacts.Backend, ArtifactLocation: filepath.Join(root, "unused-artifacts")}, nil); !errors.Is(err, os.ErrExist) {
		t.Fatalf("restore over a location holding state: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "unused-artifacts")); !os.IsNotExist(err) {
		t.Fatalf("a refused location still opened the artifact store: %v", err)
	}
	// A failure after the directory is published (syncing its parent) leaves
	// the content in the store the published storage.json names.
	afterRename := filepath.Join(root, "chosen-after-rename")
	syncParent = func(string) error { return errors.New("parent sync failed") }
	err = Restore(ctx, bundle, filepath.Join(root, "restored-after-rename"), Trust{}, now, nil, storage.LookupBackend, Target{Artifacts: artifacts.Backend, ArtifactLocation: afterRename}, nil)
	syncParent = syncDirectory
	if err == nil {
		t.Fatal("restore hid a failed parent sync")
	}
	if _, err := os.Stat(filepath.Join(root, "restored-after-rename")); err != nil {
		t.Fatalf("directory not published before the parent sync: %v", err)
	}
	if held := listAll(t, afterRename); len(held) != 1 || held[0].Ref != ref {
		t.Fatalf("a failure after publishing emptied the chosen store: %+v", held)
	}
	restored, err := sqlite.Open(ctx, filepath.Join(destination, "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if err := restored.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		work, err := tx.WorkByCorrelation(key)
		if err != nil {
			return err
		}
		if work.ID != "work" {
			t.Fatal("correlation ownership lost")
		}
		if _, err := tx.Timer("timer"); err != nil {
			return err
		}
		if _, err := tx.Get("fixture", "later"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("snapshot included later KV: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := restored.Transact(ctx, storage.Guard{Now: now, Lease: &lease}, func(tx storage.Tx) error { return tx.Put("fixture", "stale", nil) }); !errors.Is(err, storage.ErrLeaseLost) {
		t.Fatalf("restored stale authority: %v", err)
	}
	restoredFiles, err := artifacts.Open(filepath.Join(destination, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	defer restoredFiles.Close()
	r, err := restoredFiles.Open(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r)
	r.Close()
	if err != nil || string(data) != "durable transcript" {
		t.Fatalf("restored content: %q, %v", data, err)
	}
	if err := Restore(ctx, bundle, destination, Trust{}, now, nil, storage.LookupBackend, Target{Artifacts: artifacts.Backend}, nil); err == nil {
		t.Fatal("overwrote restored state")
	}
	manifestPath := filepath.Join(bundle, "manifest.json")
	original, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var m manifest
	if err := json.Unmarshal(original, &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Artifacts) != 1 || m.Artifacts[0].Ref != ref || ref.SHA256 == "" || m.Artifacts[0].SHA256 != ref.SHA256 {
		t.Fatalf("manifest artifacts %+v, want %+v with its digest", m.Artifacts, ref)
	}
	for _, test := range []struct {
		name   string
		change func(*manifest)
	}{
		{"missing_reference", func(m *manifest) { m.Artifacts = nil }},
		{"omitted_unexpired_reference", func(m *manifest) { m.Omitted, m.Artifacts = []domain.ArtifactRef{m.Artifacts[0].Ref}, nil }},
		{"changed_artifact_digest", func(m *manifest) { m.Artifacts[0].SHA256 = strings.Repeat("0", 64) }},
		{"ref_digest_disagrees", func(m *manifest) { m.Artifacts[0].Ref.SHA256 = strings.Repeat("0", 64) }},
		{"changed_database_digest", func(m *manifest) { m.DatabaseSHA256 = strings.Repeat("0", 64) }},
		{"newer_manifest", func(m *manifest) { m.Version++ }},
	} {
		t.Run(test.name, func(t *testing.T) {
			var m manifest
			if err := json.Unmarshal(original, &m); err != nil {
				t.Fatal(err)
			}
			test.change(&m)
			changed, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(manifestPath, changed, 0600); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(root, test.name)
			if err := Restore(ctx, bundle, target, Trust{}, now, nil, storage.LookupBackend, Target{Artifacts: artifacts.Backend}, nil); err == nil {
				t.Fatal("accepted invalid bundle")
			}
			if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("published failed restore: %v", err)
			}
		})
	}
	if err := os.WriteFile(manifestPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := files.Delete(ctx, ref); err != nil {
		t.Fatal(err)
	}
	failed := filepath.Join(root, "missing-content-backup")
	if err := Create(ctx, failed, nil, sqlite.Name, db, files, "test-build", kvRetention()); err == nil {
		t.Fatal("accepted backup missing referenced content")
	}
	if _, err := os.Lstat(failed); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published partial backup: %v", err)
	}
}

// treeOf fingerprints every path under root: its mode and, for a file,
// its bytes.
func treeOf(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		out[rel] = info.Mode().String()
		if info.Mode().IsRegular() {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out[rel] += " " + string(b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestRestoreLeavesAFlatBundleUnchanged: a bundle whose artifacts are in
// the flat layout an older binary wrote (objects/<ID>) restores, and
// restoring it (as backup verify does on trial) changes nothing in it, so
// the older binary can still restore it after a rollback.
func TestRestoreLeavesAFlatBundleUnchanged(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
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
	w, err := files.Create(ctx, "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(w, "kept flat")
	ref, err := w.Commit(ctx)
	if err != nil {
		t.Fatal(err)
	}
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
		return tx.PutExecution(domain.Execution{ID: "run", WorkID: "work", ExecutorBinding: "shell", State: domain.ExecutionPending, Attempt: 1, TriggerID: "trigger", Artifacts: []domain.ArtifactRef{ref}}, 0)
	})
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(root, "backup")
	if err := Create(ctx, bundle, nil, sqlite.Name, db, files, "test-build", kvRetention()); err != nil {
		t.Fatal(err)
	}
	objects := filepath.Join(bundle, "artifacts", "objects")
	if err := os.Rename(filepath.Join(objects, ref.ID[:2], ref.ID), filepath.Join(objects, ref.ID)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(objects, ref.ID[:2])); err != nil {
		t.Fatal(err)
	}
	before := treeOf(t, bundle)
	destination := filepath.Join(root, "restored")
	if err := Restore(ctx, bundle, destination, Trust{}, now, nil, storage.LookupBackend, Target{Artifacts: artifacts.Backend}, nil); err != nil {
		t.Fatal(err)
	}
	after := treeOf(t, bundle)
	for path, was := range before {
		if now, ok := after[path]; !ok || now != was {
			t.Errorf("restore changed or removed %s in the bundle", path)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			t.Errorf("restore added %s to the bundle", path)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	restored, err := artifacts.Open(filepath.Join(destination, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	r, err := restored.Open(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r)
	r.Close()
	if err != nil || string(data) != "kept flat" {
		t.Fatalf("restored %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(destination, "artifacts", "objects", ref.ID[:2], ref.ID)); err != nil {
		t.Fatalf("the restored store is not in the fan-out layout: %v", err)
	}
}

// holdNamespace is where kvRetention keeps its holds.
const holdNamespace = "test.hold"

// kvRetention is a Retention whose hold is a KV key with its expiry, as
// the runtime's is.
func kvRetention() Retention {
	return Retention{
		Hold: func(tx storage.Tx, id string, until time.Time) error {
			return tx.Put(holdNamespace, id, []byte(until.Format(time.RFC3339Nano)))
		},
		Release: func(tx storage.Tx, id string) error { return tx.Delete(holdNamespace, id) },
	}
}

// liveHolds lists the holds kvRetention has committed and not released.
func liveHolds(ctx context.Context, db storage.Database) ([]storage.Entry, error) {
	var rows []storage.Entry
	err := db.View(ctx, func(tx storage.Tx) (e error) {
		rows, e = tx.List(holdNamespace, "")
		return e
	})
	return rows, err
}

// heldReads is an artifact store that records, at each read, whether a
// retention hold was committed then. A backup reads several artifacts at
// once, so the record is locked.
type heldReads struct {
	storage.ArtifactStore
	db    storage.Database
	mu    sync.Mutex
	reads []int
}

func (h *heldReads) Open(ctx context.Context, ref storage.ArtifactRef) (io.ReadCloser, error) {
	rows, err := liveHolds(ctx, h.db)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.reads = append(h.reads, len(rows))
	h.mu.Unlock()
	return h.ArtifactStore.Open(ctx, ref)
}

// held is how many holds were committed at each read so far.
func (h *heldReads) held() []int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.reads)
}

// A backup commits its retention hold before the snapshot, keeps it while
// it copies and releases it once done, published or not. A backup without
// a hold, or whose hold can't be committed, publishes nothing.
func TestBackupHoldsRetentionWhileItCopies(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	root := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(root, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	live, err := artifacts.Open(filepath.Join(root, "live-artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	var refs []domain.ArtifactRef
	for _, text := range []string{"first", "second"} {
		w, err := live.Create(ctx, "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(w, text); err != nil {
			t.Fatal(err)
		}
		ref, err := w.Commit(ctx)
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, ref)
	}
	if err = db.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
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
		return tx.PutExecution(domain.Execution{ID: "run", WorkID: "work", ExecutorBinding: "shell", State: domain.ExecutionPending, Attempt: 1, TriggerID: "trigger", Artifacts: refs}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	files := &heldReads{ArtifactStore: live, db: db}
	retention := kvRetention()
	var heldAtSnapshot int
	hold := retention.Hold
	retention.Hold = func(tx storage.Tx, id string, until time.Time) error {
		if !strings.HasPrefix(id, "backup/") || !until.After(time.Now()) {
			t.Errorf("hold %q until %v", id, until)
		}
		return hold(tx, id, until)
	}
	retention.Expired = func(tx storage.Tx, _ domain.ID) (bool, error) {
		// Read in the snapshot: the hold committed before it.
		rows, err := tx.List(holdNamespace, "")
		heldAtSnapshot = len(rows)
		return false, err
	}
	if err = Create(ctx, filepath.Join(root, "held"), nil, sqlite.Name, db, files, "test-build", retention); err != nil {
		t.Fatal(err)
	}
	if reads := files.held(); heldAtSnapshot != 1 || !slices.Equal(reads, []int{1, 1}) {
		t.Fatalf("hold at the snapshot %d, at each read %v; want 1 throughout", heldAtSnapshot, reads)
	}
	if rows, err := liveHolds(ctx, db); err != nil || len(rows) != 0 {
		t.Fatalf("hold left after the backup: %v %v", rows, err)
	}

	// A copy that fails releases its hold too, and publishes nothing.
	if err = live.Delete(ctx, refs[1]); err != nil {
		t.Fatal(err)
	}
	if err = Create(ctx, filepath.Join(root, "missing"), nil, sqlite.Name, db, live, "test-build", kvRetention()); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("backup of missing content: %v", err)
	}
	if rows, err := liveHolds(ctx, db); err != nil || len(rows) != 0 {
		t.Fatalf("hold left after a failed backup: %v %v", rows, err)
	}

	refused := kvRetention()
	refused.Hold = func(storage.Tx, string, time.Time) error { return storage.ErrConflict }
	for name, r := range map[string]Retention{"no-hold": {}, "refused": refused} {
		if err = Create(ctx, filepath.Join(root, name), nil, sqlite.Name, db, live, "test-build", r); err == nil {
			t.Fatalf("%s: backup published without a hold", name)
		}
		if _, err = os.Lstat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("%s: published: %v", name, err)
		}
	}
}

// stalledReads is an artifact store whose reads wait until the backup is
// cancelled.
type stalledReads struct{ storage.ArtifactStore }

func (stalledReads) Open(ctx context.Context, _ storage.ArtifactRef) (io.ReadCloser, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A backup renews its hold while it copies, and one whose renewal fails
// stops copying, since the hold could lapse under it, and says why.
func TestBackupStopsWhenItsHoldCannotBeRenewed(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	root := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(root, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	live, err := artifacts.Open(filepath.Join(root, "live-artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	ref := domain.ArtifactRef{ID: strings.Repeat("a", 64), Size: 1, MediaType: "text/plain"}
	if err = db.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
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
		return tx.PutExecution(domain.Execution{ID: "run", WorkID: "work", ExecutorBinding: "shell", State: domain.ExecutionPending, Attempt: 1, TriggerID: "trigger", Artifacts: []domain.ArtifactRef{ref}}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	// The hold runs on the test's clock and renews when the test says.
	var mu sync.Mutex
	clock := now
	renewals, held := make(chan time.Time), make(chan struct{}, 8)
	retention := kvRetention()
	retention.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	retention.Renewals = renewals
	hold := retention.Hold
	var untils []time.Time
	renewal := errors.New("renewal refused")
	retention.Hold = func(tx storage.Tx, id string, until time.Time) error {
		// A transaction may run more than once, so only a new expiry counts
		// and tells the renewals that this put has read the clock.
		if len(untils) == 0 || !untils[len(untils)-1].Equal(until) {
			untils = append(untils, until)
			held <- struct{}{}
		}
		if len(untils) > 2 {
			return renewal
		}
		return hold(tx, id, until)
	}
	// The reads stall until the backup is cancelled, so a renewal failure
	// that doesn't cancel it fails here rather than hanging the test binary.
	bounded, cancel := context.WithTimeoutCause(ctx, time.Minute, errors.New("the failed renewal did not cancel the backup"))
	defer cancel()
	go func() {
		// Each renewal after the last hold was put, on a later clock.
		for range 2 {
			select {
			case <-held:
			case <-bounded.Done():
				return
			}
			mu.Lock()
			clock = clock.Add(5 * time.Minute)
			tick := clock
			mu.Unlock()
			select {
			case renewals <- tick:
			case <-bounded.Done():
				return
			}
		}
	}()
	err = Create(bounded, filepath.Join(root, "stalled"), nil, sqlite.Name, db, stalledReads{live}, "test-build", retention)
	want := []time.Time{now.Add(DefaultHoldFor), now.Add(5*time.Minute + DefaultHoldFor), now.Add(10*time.Minute + DefaultHoldFor)}
	if !errors.Is(err, renewal) || !slices.Equal(untils, want) {
		t.Fatalf("backup with a failed renewal: holds until %v, want %v: %v", untils, want, err)
	}
	if rows, err := liveHolds(ctx, db); err != nil || len(rows) != 0 {
		t.Fatalf("hold left after a failed renewal: %v %v", rows, err)
	}
}

// abortingDatabase aborts the first aborts write transactions once armed, each
// after its callback ran, as a backend does under contention.
type abortingDatabase struct {
	storage.Database
	armed  bool
	aborts int
}

func (d *abortingDatabase) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return d.Database.Transact(ctx, g, func(tx storage.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		if d.armed && d.aborts > 0 {
			d.aborts--
			return fmt.Errorf("database busy: %w", storage.ErrTransient)
		}
		return nil
	})
}

// A backup is handed its database without the daemon's retry policy, so it
// retries a transient abort of its hold and of the release itself. A release
// that still fails leaves the backup standing and says why.
func TestBackupRetriesItsHoldAndReportsOneItCannotRelease(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		atRelease bool
		aborts    int
		left      int
	}{
		{"hold aborted once", false, 1, 0},
		{"release aborted once", true, 1, 0},
		{"release always aborted", true, 1000, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			live, err := sqlite.Open(ctx, filepath.Join(root, "live.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer live.Close()
			files, err := artifacts.Open(filepath.Join(root, "live-artifacts"))
			if err != nil {
				t.Fatal(err)
			}
			defer files.Close()
			db := &abortingDatabase{Database: live, armed: !tc.atRelease, aborts: tc.aborts}
			retention := kvRetention()
			release := retention.Release
			retention.Release = func(tx storage.Tx, id string) error {
				db.armed = true
				return release(tx, id)
			}
			var unreleased []error
			retention.Unreleased = func(err error) { unreleased = append(unreleased, err) }
			if err = Create(ctx, filepath.Join(root, "bundle"), nil, sqlite.Name, db, files, "test-build", retention); err != nil {
				t.Fatalf("backup: %v", err)
			}
			rows, err := liveHolds(ctx, live)
			if err != nil || len(rows) != tc.left {
				t.Fatalf("holds left: %v %v, want %d", rows, err, tc.left)
			}
			if len(unreleased) != tc.left || tc.left > 0 && !errors.Is(unreleased[0], storage.ErrTransient) {
				t.Fatalf("reported %v, want %d transient aborts", unreleased, tc.left)
			}
		})
	}
}

// listAll lists every artifact in the file store at dir.
func listAll(t *testing.T, dir string) []storage.StoredArtifact {
	t.Helper()
	s, err := artifacts.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	held, err := s.List(context.Background(), "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	return held
}

// refusingRead fails the check a restore makes before it writes.
type refusingRead struct{ storage.Backend }

func (refusingRead) ReadSnapshot(context.Context, string, time.Time, func(storage.Tx) error) error {
	return errors.New("refused by check")
}
