package bootstrap

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/internal/backup"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/storage"
)

// prunedDestination ships three scheduled bundles, signed and each naming
// the artifacts there were when it was made, to a destination in memory, all
// stored two days before now, and returns the trust that accepts them.
func prunedDestination(t *testing.T, now time.Time) (*memoryDestination, []string, backup.Trust) {
	t.Helper()
	private, public, err := backup.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key, err := backup.ParsePrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	trusted, err := backup.ParsePublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	f := newInPlaceFixture(t)
	c, store, err := openState(ctx, f.state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	files, err := artifacts.Open(filepath.Join(f.state, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { files.Close() })
	m := newMemoryDestination()
	m.clock = now.Add(-48 * time.Hour)
	target := shipTarget{cfg: config.BackupDestination{Name: "offsite"}, d: m}
	parent := t.TempDir()
	var names []string
	for i, content := range []string{"first", "second", "third"} {
		w, err := files.Create(ctx, "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			t.Fatal(err)
		}
		ref, err := w.Commit(ctx)
		if err != nil {
			t.Fatal(err)
		}
		id := domain.ID("prune-" + content)
		at := time.Now().UTC()
		if err := store.Transact(ctx, storage.Guard{Now: at}, func(tx storage.Tx) error {
			if err := tx.PutScope(domain.Scope{ID: id, Name: string(id)}, 0); err != nil {
				return err
			}
			e := domain.Event{ID: id, Type: "fixture.seen", Source: "fixture", DeliveryID: string(id), OccurredAt: at, ReceivedAt: at}
			if _, _, err := tx.AcceptEvent(e); err != nil {
				return err
			}
			if err := tx.PutWork(domain.Work{ID: id, Kind: "fixture.work", State: domain.WorkReady, ScopeID: id}, 0); err != nil {
				return err
			}
			return tx.PutExecution(domain.Execution{ID: id, WorkID: id, ExecutorBinding: "shell", State: domain.ExecutionPending, Attempt: 1, TriggerID: e.ID, Artifacts: []domain.ArtifactRef{ref}}, 0)
		}); err != nil {
			t.Fatal(err)
		}
		made := time.Date(2026, 11, 1+i, 9, 0, 0, 0, time.UTC)
		name := bundlePrefix + made.Format(bundleLayout)
		bundle := filepath.Join(parent, name)
		if err := backup.CreateScheduled(ctx, bundle, key, c.name, store, files, nil, "test", retention(func() time.Time { return made }), backup.ReadBack{}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := putBundle(ctx, target, bundle, name, shipStallLimit); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	return m, names, backup.Trust{Keys: []ed25519.PublicKey{trusted}}
}

// A prune keeps the newest bundles whole, removes the others manifest
// first, and removes what no kept bundle names once it has sat a while,
// leaving what was stored recently for a shipment that may be in flight.
func TestPruneKeepsTheNewestBundlesWhole(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	m, names, trust := prunedDestination(t, now)
	old, young := "artifact-object-"+strings.Repeat("a", 64), "artifact-object-"+strings.Repeat("b", 64)
	cutShort := bundlePrefix + "20261031T090000Z"
	put := func(name, path string, at time.Time) {
		m.clock = at
		if err := m.Put(ctx, extension.BackupTarget{}, name, extension.BackupFile{Path: path, Size: 1}, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	put(old, backup.ObjectFile, now.Add(-72*time.Hour))
	put(cutShort, "conduit.db", now.Add(-72*time.Hour))
	put(young, backup.ObjectFile, now.Add(-time.Hour))
	put("someone-else", "notes.txt", now.Add(-72*time.Hour))

	out, err := pruneDestination(ctx, m, m, extension.BackupTarget{}, trust, cli.PruneOptions{Keep: 2}, now, pruneGrace)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.Kept, names[1:]) || !slices.Equal(out.Removed, []string{names[0], cutShort}) || out.Parts != 1 || out.Recent != 1 {
		t.Fatalf("prune = %+v", out)
	}
	if m.deleted[0] != names[0]+"/"+extension.BackupManifest {
		t.Fatalf("the first file removed was %s, not the oldest bundle's manifest", m.deleted[0])
	}
	held := func(name string) bool {
		files, _ := m.Files(ctx, extension.BackupTarget{}, name)
		return len(files) > 0
	}
	if held(old) || held(cutShort) || held(names[0]) || !held(young) || !held("someone-else") {
		t.Fatalf("after the prune: old %t, cut short %t, oldest %t, young %t, foreign %t", held(old), held(cutShort), held(names[0]), held(young), held("someone-else"))
	}
	options := cli.RestoreOptions{ConfigPath: filepath.Join(t.TempDir(), "absent.json"), AcceptUnsigned: true}
	for _, name := range names[1:] {
		if _, err := fetchBundle(ctx, m, extension.BackupTarget{}, name, filepath.Join(t.TempDir(), "fetched"), options); err != nil {
			t.Fatalf("fetching kept bundle %s: %v", name, err)
		}
	}
	// Run again, it has nothing left to do.
	again, err := pruneDestination(ctx, m, m, extension.BackupTarget{}, trust, cli.PruneOptions{Keep: 2}, now, pruneGrace)
	if err != nil || len(again.Removed) != 0 || again.Parts != 0 {
		t.Fatalf("again = %+v, %v", again, err)
	}
}

// keep-within keeps bundles newer than it beyond the newest N.
func TestPruneKeepsBundlesWithinADuration(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 3, 21, 0, 0, 0, time.UTC)
	m, names, trust := prunedDestination(t, now)
	out, err := pruneDestination(ctx, m, m, extension.BackupTarget{}, trust, cli.PruneOptions{Keep: 1, KeepWithin: 48 * time.Hour}, now, pruneGrace)
	if err != nil || !slices.Equal(out.Kept, names[1:]) || !slices.Equal(out.Removed, names[:1]) {
		t.Fatalf("prune = %+v, %v", out, err)
	}
}

// A trusted bundle whose manifest this binary can't read might need
// anything, so the prune removes nothing.
func TestPruneStopsAtAnUnreadableTrustedManifest(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	m, names, _ := prunedDestination(t, now)
	m.files[names[2]+"/"+extension.BackupManifest] = []byte(`{"Version":1,"FromTheFuture":true}`)
	delete(m.files, names[2]+"/"+backup.SignatureFile)
	if _, err := pruneDestination(ctx, m, m, extension.BackupTarget{}, backup.Trust{AcceptUnsigned: true}, cli.PruneOptions{Keep: 1}, now, pruneGrace); err == nil {
		t.Fatal("the prune went on past a bundle it couldn't read")
	}
	if len(m.deleted) != 0 {
		t.Fatalf("removed %v", m.deleted)
	}
}

// Whoever can write to the destination can't steer what the prune deletes:
// bundles planted under later names, and a kept bundle's manifest rewritten
// to name nothing, fail the trust check, so they neither count towards
// --keep nor decide which parts go.
func TestPruneCountsOnlyTrustedBundles(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	m, names, trust := prunedDestination(t, now)
	forged := []byte(`{"Version":1,"Schema":1,"Build":"x","CreatedAt":"2026-11-09T09:00:00Z","DatabaseSHA256":"` + strings.Repeat("0", 64) + `"}`)
	m.clock = now
	var planted []string
	for i := range 2 {
		name := bundlePrefix + time.Date(2099, 12, 30+i, 0, 0, 0, 0, time.UTC).Format(bundleLayout)
		planted = append(planted, name)
		m.files[name+"/"+extension.BackupManifest] = forged
	}
	// The newest genuine bundle rewritten to name no parts, signature kept.
	m.files[names[2]+"/"+extension.BackupManifest] = forged
	out, err := pruneDestination(ctx, m, m, extension.BackupTarget{}, trust, cli.PruneOptions{Keep: 2}, now, pruneGrace)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.Kept, names[:2]) || len(out.Removed) != 0 || len(out.Untrusted) != 3 {
		t.Fatalf("prune = %+v", out)
	}
	for _, name := range append(planted, names[2]) {
		if files, _ := m.Files(ctx, extension.BackupTarget{}, name); len(files) == 0 {
			t.Fatalf("an untrusted bundle %s was removed", name)
		}
	}
	options := cli.RestoreOptions{ConfigPath: filepath.Join(t.TempDir(), "absent.json"), AcceptUnsigned: true}
	for _, name := range names[:2] {
		if _, err := fetchBundle(ctx, m, extension.BackupTarget{}, name, filepath.Join(t.TempDir(), "fetched"), options); err != nil {
			t.Fatalf("fetching kept bundle %s: %v", name, err)
		}
	}
}

// A trusted manifest dated after now doesn't count either.
func TestPruneSkipsBundlesDatedInTheFuture(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	m, names, trust := prunedDestination(t, now)
	out, err := pruneDestination(ctx, m, m, extension.BackupTarget{}, trust, cli.PruneOptions{Keep: 1}, now, pruneGrace)
	if err != nil || !slices.Equal(out.Kept, names[1:2]) || !slices.Equal(out.Removed, names[:1]) || len(out.Untrusted) != 1 || !strings.Contains(out.Untrusted[0], "future") {
		t.Fatalf("prune = %+v, %v", out, err)
	}
}

// Without a trust key or --accept-unsigned the prune refuses to start.
func TestPruneNeedsTrust(t *testing.T) {
	_, err := PruneDestination(context.Background(), "offsite", cli.PruneOptions{ConfigPath: filepath.Join(t.TempDir(), "absent.json"), Keep: 1})
	if !errors.Is(err, backup.ErrNotAuthentic) {
		t.Fatalf("err = %v", err)
	}
}

// A genuine manifest and signature copied under later names count once with
// the bundle they came from: the copies can't take its place in --keep, and
// they are kept or removed with it.
func TestPruneCountsAReplayedManifestOnce(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	m, names, trust := prunedDestination(t, now)
	var copies []string
	for i, from := range []string{names[2], names[2], names[1]} {
		name := bundlePrefix + time.Date(2026, 11, 4+i, 9, 0, 0, 0, time.UTC).Format(bundleLayout)
		copies = append(copies, name)
		for _, path := range []string{extension.BackupManifest, backup.SignatureFile} {
			m.files[name+"/"+path] = m.files[from+"/"+path]
		}
	}
	out, err := pruneDestination(ctx, m, m, extension.BackupTarget{}, trust, cli.PruneOptions{Keep: 1}, now, pruneGrace)
	if err != nil {
		t.Fatal(err)
	}
	wantKept := []string{copies[0], copies[1], names[2]}
	slices.Sort(wantKept)
	wantRemoved := []string{names[0], names[1], copies[2]}
	slices.Sort(wantRemoved)
	if !slices.Equal(out.Kept, wantKept) || !slices.Equal(out.Removed, wantRemoved) {
		t.Fatalf("prune = %+v", out)
	}
	options := cli.RestoreOptions{ConfigPath: filepath.Join(t.TempDir(), "absent.json"), AcceptUnsigned: true}
	if _, err := fetchBundle(ctx, m, extension.BackupTarget{}, names[2], filepath.Join(t.TempDir(), "fetched"), options); err != nil {
		t.Fatalf("fetching the genuine newest bundle: %v", err)
	}
}

// A manifest grows with an install, so a prune reads one larger than the
// 16 MiB releases up to v11.4.0 stopped at, and takes no more of it than the
// destination says there is.
func TestPruneReadsALargeManifest(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	m, names, _ := prunedDestination(t, now)
	newest := names[2] + "/" + extension.BackupManifest
	entry := `{"ID":"` + strings.Repeat("e", 64) + `","Size":1,"MediaType":"text/plain; note=` + strings.Repeat("x", 4000) + `"},`
	large := strings.Replace(string(m.files[newest]), `"SharedArtifacts":[`, `"Omitted":[`+strings.TrimSuffix(strings.Repeat(entry, (17<<20)/len(entry)+1), ",")+`],"SharedArtifacts":[`, 1)
	if len(large) < 17<<20 {
		t.Fatalf("the manifest is only %d bytes", len(large))
	}
	m.files[newest] = []byte(large)
	delete(m.files, names[2]+"/"+backup.SignatureFile)
	if _, err := destinationFile(ctx, m, extension.BackupTarget{}, names[2], extension.BackupManifest, int64(len(large))-1); err == nil {
		t.Fatal("took more than the destination stated")
	}
	out, err := pruneDestination(ctx, m, m, extension.BackupTarget{}, backup.Trust{AcceptUnsigned: true}, cli.PruneOptions{Keep: 1}, now, pruneGrace)
	if err != nil || !slices.Equal(out.Kept, names[2:]) || !slices.Equal(out.Removed, names[:2]) {
		t.Fatalf("prune = %+v, %v", out, err)
	}
}
