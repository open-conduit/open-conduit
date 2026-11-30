package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/backup"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// sharedTestArchive is the built-in archive claiming another host can reach
// it, standing in for an archive backend on a shared service.
const sharedTestArchive = "test-shared-archive"

type reachArchiveBackend struct{ shared, stated bool }

func (b reachArchiveBackend) Open(ctx context.Context, location string) (storage.EventArchive, error) {
	a, err := sqlite.ArchiveBackend.Open(ctx, location)
	if err != nil {
		return nil, err
	}
	return reachArchive{a, b.shared, b.stated}, nil
}

type reachArchive struct {
	storage.EventArchive
	shared, stated bool
}

func (a reachArchive) SharesLocation() (bool, bool) { return a.shared, a.stated }

// unstatedArchive hides the built-in archive's statement of where it is.
type unstatedArchive struct{ storage.EventArchive }

func init() {
	storage.RegisterEventArchiveBackend(sharedTestArchive, reachArchiveBackend{shared: true, stated: true})
}

func writeStorageChoice(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, storageFile), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Without storage.json, or with it naming the built-in archive in its own
// place, the directory keeps its own archive at archive/. A named one is
// looked up and opened where it is, and an unknown or nameless one is
// refused rather than replaced by an empty archive.
func TestStorageChoiceSelectsTheEventArchive(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	e, err := archiveOf(dir)
	if err != nil || e.name != sqlite.Name || e.location != filepath.Join(dir, backup.ArchiveDir) || e.chosen {
		t.Fatalf("default: %+v, %v", e, err)
	}
	if events, closeEvents, err := openEventArchive(ctx, dir); err != nil || events != nil {
		t.Fatalf("an absent default archive was opened: %v, %v", events, err)
	} else {
		closeEvents()
	}
	writeStorageChoice(t, dir, `{"backend":"sqlite","archive":{"backend":"sqlite","location":"`+filepath.Join(dir, backup.ArchiveDir)+`"}}`)
	if e, err := archiveOf(dir); err != nil || e.chosen {
		t.Fatalf("the directory's own archive, named: %+v, %v", e, err)
	}

	elsewhere := filepath.Join(t.TempDir(), "events")
	writeStorageChoice(t, dir, `{"backend":"sqlite","archive":{"backend":"`+sharedTestArchive+`","location":"`+elsewhere+`"}}`)
	e, err = archiveOf(dir)
	if err != nil || e.name != sharedTestArchive || e.location != elsewhere || !e.chosen {
		t.Fatalf("named: %+v, %v", e, err)
	}
	events, closeEvents, err := openEventArchive(ctx, dir)
	if err != nil || events == nil {
		t.Fatalf("a named archive wasn't opened: %v", err)
	}
	if !archiveShared(events) {
		t.Fatal("the named archive's statement was lost")
	}
	closeEvents()
	if _, err := os.Stat(elsewhere); err != nil {
		t.Fatalf("not opened where it was named: %v", err)
	}

	writeStorageChoice(t, dir, `{"backend":"sqlite","archive":{"backend":"nowhere"}}`)
	if _, err := archiveOf(dir); err == nil || !strings.Contains(err.Error(), "nowhere") {
		t.Fatalf("unknown archive backend: %v", err)
	}
	writeStorageChoice(t, dir, `{"backend":"sqlite","archive":{"location":"/tmp/x"}}`)
	if _, err := archiveOf(dir); err == nil || !strings.Contains(err.Error(), "archive: backend is required") {
		t.Fatalf("nameless archive: %v", err)
	}
}

// Only an archive that states another host can reach it counts as shared.
func TestArchiveSharedNeedsAStatement(t *testing.T) {
	ctx := context.Background()
	local, err := sqlite.ArchiveBackend.Open(ctx, filepath.Join(t.TempDir(), "archive"))
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	if archiveShared(local) {
		t.Fatal("the built-in archive claimed another host can reach it")
	}
	if archiveShared(unstatedArchive{local}) {
		t.Fatal("an archive that says nothing counted as shared")
	}
	if archiveShared(reachArchive{local, true, false}) {
		t.Fatal("an unstated answer counted as shared")
	}
	if !archiveShared(reachArchive{local, true, true}) {
		t.Fatal("a shared archive didn't count")
	}
}

// On shared state over an archive another host can reach, the pass runs and
// doctor reports it archiving, still listing a rebuild it won't attempt. The
// control is TestSharedStateKeepsEventsLive, where the archive is local.
func TestSharedArchiveArchivesOnSharedState(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)
	d := rebuildDaemon(t, now)
	d.sharedState, d.archiveShared = true, true
	pass := &countingArchiver{wrapAt: 1}
	d.runArchivePass(ctx, pass, config.Settings{ArchiveFinishedDays: 30})
	if pass.calls != 1 {
		t.Fatalf("ran %d pages over a shared archive", pass.calls)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"settings":{"archive_finished_days":30},"connections":[],"scopes":[{"id":"org","name":"org"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	configs, err := management.OpenConfig(ctx, d.coord, d.now, config.Registry{}, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.configs = configs
	d.report("database_rebuild", "", rebuildOnSharedState)
	c := d.eventArchiveCheck(ctx)
	if c.Status != runtime.CheckOK || c.Code != "archiving" || len(c.Items) == 0 || !strings.HasPrefix(c.Items[len(c.Items)-1], rebuildOnSharedState) {
		t.Fatalf("doctor: %+v", c)
	}
}

// An in-place restore refuses a directory whose storage.json names an
// archive elsewhere, rather than leave that archive behind unnoticed, until
// the operator names where the bundle's archived Events go.
func TestInPlaceRestoreRefusesANamedArchive(t *testing.T) {
	dir := t.TempDir()
	own := storageChoice{Backend: sqlite.Name, Archive: &archiveChoice{Backend: sqlite.Name, Location: filepath.Join(dir, backup.ArchiveDir)}}
	if err := keepsStorage(dir, own, cli.RestoreOptions{}); err != nil {
		t.Fatalf("the directory's own archive: %v", err)
	}
	if err := keepsStorage(dir, storageChoice{Backend: sqlite.Name, Archive: &archiveChoice{Backend: sqlite.Name}}, cli.RestoreOptions{}); err != nil {
		t.Fatalf("the built-in archive at its default: %v", err)
	}
	for _, a := range []*archiveChoice{
		{Backend: sharedTestArchive, Location: "/srv/events"},
		{Backend: sqlite.Name, Location: filepath.Join(t.TempDir(), "elsewhere")},
	} {
		err := keepsStorage(dir, storageChoice{Backend: sqlite.Name, Archive: a}, cli.RestoreOptions{})
		if err == nil || !strings.Contains(err.Error(), "--archive NAME --archive-location LOC") {
			t.Fatalf("%+v: %v", a, err)
		}
		for _, o := range []cli.RestoreOptions{{ArchiveBackend: sharedTestArchive, ArchiveLocation: "/srv/new-events"}, {ArchiveBackend: sqlite.Name}} {
			if err := keepsStorage(dir, storageChoice{Backend: sqlite.Name, Archive: a}, o); err != nil {
				t.Fatalf("%+v with %+v named: %v", a, o, err)
			}
		}
	}
}

// A restore's archive comes from --archive and --archive-location: the
// built-in archive in the directory by default, recording nothing, and a
// named one recorded in storage.json. A location without a backend, a
// backend other than the built-in one without a location, and an unknown
// backend are refused before anything is restored.
func TestRestoreTargetNamesTheArchive(t *testing.T) {
	target, _, err := restoreTarget(cli.RestoreOptions{})
	if err != nil || target.EventArchive != sqlite.ArchiveBackend || target.EventArchiveLocation != "" || restoredArchiveChoice(cli.RestoreOptions{}) != nil {
		t.Fatalf("default: %+v, %v", target, err)
	}
	for name, o := range map[string]cli.RestoreOptions{
		"location_no_backend": {ArchiveLocation: "/srv/events"},
		"backend_no_location": {ArchiveBackend: sharedTestArchive},
		"unknown_backend":     {ArchiveBackend: "nowhere", ArchiveLocation: "/srv/events"},
		"database_location":   {ArchiveBackend: sharedTestArchive, ArchiveLocation: "host=db dbname=c search_path=oc", DatabaseLocation: "host=db dbname=c search_path=oc"},
	} {
		if _, _, err := restoreTarget(o); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	elsewhere := filepath.Join(t.TempDir(), "events")
	o := cli.RestoreOptions{ArchiveBackend: sharedTestArchive, ArchiveLocation: elsewhere}
	target, _, err = restoreTarget(o)
	if err != nil || target.EventArchiveLocation != elsewhere {
		t.Fatalf("named: %+v, %v", target, err)
	}
	dir := t.TempDir()
	if err := recordChoiceWith("", nil, nil, restoredArchiveChoice(o))(dir, sqlite.Name); err != nil {
		t.Fatal(err)
	}
	e, err := archiveOf(dir)
	if err != nil || e.name != sharedTestArchive || e.location != elsewhere || !e.chosen {
		t.Fatalf("recorded: %+v, %v", e, err)
	}
}

// A named archive that would cut off Events already archived is refused: one
// beside a directory whose own archive holds Events, and one lacking the
// earliest Event the database retired. The controls are the same named
// archive once it holds that Event, and the directory's own archive, which
// isn't checked this way.
func TestNamedArchiveMustHoldTheRetiredHistory(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(dir, "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ownArchive, err := sqlite.ArchiveBackend.Open(ctx, filepath.Join(dir, backup.ArchiveDir))
	if err != nil {
		t.Fatal(err)
	}
	retireInto(t, db, ownArchive, "evt-old", now)
	if err := ownArchive.Close(); err != nil {
		t.Fatal(err)
	}

	own, err := archiveOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	events, err := own.open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := own.holdsHistory(ctx, db, now, events); err != nil {
		t.Fatalf("the directory's own archive: %v", err)
	}
	_ = events.Close()

	elsewhere := filepath.Join(t.TempDir(), "events")
	writeStorageChoice(t, dir, `{"backend":"sqlite","archive":{"backend":"`+sharedTestArchive+`","location":"`+elsewhere+`"}}`)
	named, err := archiveOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	events, err = named.open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	if err := named.holdsHistory(ctx, db, now, events); err == nil || !strings.Contains(err.Error(), "still holds archived Events") || !strings.Contains(err.Error(), elsewhere) {
		t.Fatalf("beside a populated own archive: %v", err)
	}

	// The records left on another host: the directory's own archive is gone,
	// and the named one lacks the retired Event.
	if err := os.RemoveAll(filepath.Join(dir, backup.ArchiveDir)); err != nil {
		t.Fatal(err)
	}
	if err := named.holdsHistory(ctx, db, now, events); err == nil || !strings.Contains(err.Error(), "evt-old") {
		t.Fatalf("lacking the retired Event: %v", err)
	}

	// Moved across, it is accepted.
	var record domain.AcceptedEvent
	if err := db.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		r, err := tx.Event("evt-old")
		record = r
		return err
	}); err != nil {
		t.Fatal(err)
	}
	moved := record
	moved.Retired = false
	moved.Event.Data.Data = []byte(wiredBody)
	if err := events.PutEvents(ctx, []domain.AcceptedEvent{moved}); err != nil {
		t.Fatal(err)
	}
	if err := named.holdsHistory(ctx, db, now, events); err != nil {
		t.Fatalf("holding the history: %v", err)
	}
}
