package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

func requestBackup(t *testing.T, d *daemon) (management.Backup, bool) {
	t.Helper()
	b, joined, err := daemonBackups{d}.RequestBackup(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return b, joined
}

func backupOf(t *testing.T, d *daemon, bundle string) management.Backup {
	t.Helper()
	b, ok, err := daemonBackups{d}.Backup(context.Background(), bundle)
	if err != nil || !ok {
		t.Fatalf("bundle %s: known %v, %v", bundle, ok, err)
	}
	return b
}

// backupPass runs one loop pass's backup phase and what it started to the end.
func backupPass(d *daemon) {
	d.scheduleBackup(context.Background())
	d.wg.Wait()
}

// A bundle asked for is taken before the schedule is due, is joined until it
// lands, and says so once the destination holds it. The schedule then counts
// from it.
func TestRequestedBackupLands(t *testing.T) {
	start := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	d := backupDaemon(t, start)
	m := newMemoryDestination()
	shipTo(d, m)
	d.backups.next = start.Add(30 * time.Minute)
	backupPass(d)
	if got := bundleNames(t, d.o.BackupDir); len(got) != 0 {
		t.Fatalf("a bundle nobody asked for: %v", got)
	}
	asked, joined := requestBackup(t, d)
	if joined || asked.State != management.BackupTaking || asked.Bundle != "conduit-20261102T090000Z" {
		t.Fatalf("asked: %+v, joined %v", asked, joined)
	}
	if len(d.passesInProgress()) == 0 {
		t.Fatal("the request isn't in flight")
	}
	if again, joined := requestBackup(t, d); !joined || again.Bundle != asked.Bundle {
		t.Fatalf("asked again while taking: %+v, joined %v", again, joined)
	}
	backupPass(d)
	if got := backupOf(t, d, asked.Bundle); got.State != management.BackupShipping {
		t.Fatalf("taken, not shipped: %+v", got)
	}
	if again, joined := requestBackup(t, d); !joined || again.Bundle != asked.Bundle {
		t.Fatalf("asked again before it shipped: %+v, joined %v", again, joined)
	}
	if want := start.Add(time.Hour); !d.backups.next.Equal(want) {
		t.Fatalf("next scheduled backup %v, want %v", d.backups.next, want)
	}
	backupPass(d)
	got := backupOf(t, d, asked.Bundle)
	if got.State != management.BackupLanded || !slices.Equal(got.Destinations, []management.BackupDestination{{Name: "offsite", Landed: true}}) {
		t.Fatalf("shipped: %+v", got)
	}
	if held, _ := m.List(context.Background(), extension.BackupTarget{}); !slices.Equal(held, []string{asked.Bundle}) {
		t.Fatalf("the destination holds %v", held)
	}
	// Landed, it is joined no more, and its name isn't used again even in
	// the same second.
	next, joined := requestBackup(t, d)
	if joined || next.Bundle != "conduit-20261102T090001Z" {
		t.Fatalf("asked after it landed: %+v, joined %v", next, joined)
	}
}

// A request joins a scheduled backup being taken.
func TestRequestJoinsAScheduledBackup(t *testing.T) {
	start := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	d := backupDaemon(t, start)
	d.backups.mu.Lock()
	d.backups.running = true
	d.backups.begin(bundleName(start))
	d.backups.mu.Unlock()
	if b, joined := requestBackup(t, d); !joined || b.Bundle != bundleName(start) || !d.backups.requested.IsZero() {
		t.Fatalf("%+v, joined %v", b, joined)
	}
}

// A destination that refuses a bundle shows why and when it is tried again. A
// request then takes a new bundle, which is what is shipped from then on.
func TestRequestedBackupThatDoesNotLand(t *testing.T) {
	start := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	now := start
	d := backupDaemon(t, start)
	d.now = func() time.Time { return now }
	m := newMemoryDestination()
	m.failPut = func(string) error { return errors.New("bucket refused") }
	shipTo(d, m)
	first, _ := requestBackup(t, d)
	backupPass(d)
	backupPass(d)
	got := backupOf(t, d, first.Bundle)
	if got.State != management.BackupShipFailed || got.RetryAt == nil || !got.RetryAt.Equal(start.Add(backupRetry)) || len(got.Destinations) != 1 || got.Destinations[0].Landed || got.Destinations[0].Problem == "" {
		t.Fatalf("refused: %+v", got)
	}
	m.failPut = nil
	now = start.Add(time.Minute)
	second, joined := requestBackup(t, d)
	if joined {
		t.Fatalf("joined a bundle whose shipment failed: %+v", second)
	}
	backupPass(d)
	if got := backupOf(t, d, first.Bundle); got.State != management.BackupSuperseded || got.SupersededBy != second.Bundle {
		t.Fatalf("the first after a second: %+v", got)
	}
	backupPass(d)
	if got := backupOf(t, d, second.Bundle); got.State != management.BackupLanded {
		t.Fatalf("the second: %+v", got)
	}
}

// A bundle published while an older one's shipment is failing is owed at
// once, not after the older one's retry.
func TestFailedShipmentDoesNotDelayANewerBundle(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	d := backupDaemon(t, start)
	m := newMemoryDestination()
	m.failPut = func(string) error { return errors.New("bucket refused") }
	shipTo(d, m)
	if err := d.backupNow(ctx, start); err != nil {
		t.Fatal(err)
	}
	name, ok := d.claimShipment(start)
	if !ok {
		t.Fatal("no shipment owed")
	}
	if err := d.backupNow(ctx, start.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	d.shipBundle(ctx, name)
	if !d.backups.shipDue.Equal(start) {
		t.Fatalf("the newer bundle is owed at %v, want %v", d.backups.shipDue, start)
	}
}

// A bundle that can't be made says so, and isn't joined.
func TestRequestedBackupThatCannotBeTaken(t *testing.T) {
	start := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	d := backupDaemon(t, start)
	d.reportedAt = map[string]time.Time{}
	dir := d.o.BackupDir
	d.o.BackupDir = filepath.Join(d.o.StateDir, "file")
	if err := os.WriteFile(d.o.BackupDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	asked, _ := requestBackup(t, d)
	backupPass(d)
	if got := backupOf(t, d, asked.Bundle); got.State != management.BackupFailed || got.Problem == "" {
		t.Fatalf("%+v", got)
	}
	d.o.BackupDir = dir
	if next, joined := requestBackup(t, d); joined || next.Bundle == asked.Bundle {
		t.Fatalf("asked after a failure: %+v, joined %v", next, joined)
	}
}

// With no destination a bundle is published and goes nowhere: it never
// claims to have landed. A restarted daemon still knows it, doesn't join it,
// and settles it again.
func TestRequestedBackupWithNoDestinationAndAfterARestart(t *testing.T) {
	start := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	d := backupDaemon(t, start)
	d.backups.targets = func() []shipTarget { return nil }
	asked, _ := requestBackup(t, d)
	backupPass(d)
	backupPass(d)
	if got := backupOf(t, d, asked.Bundle); got.State != management.BackupPublished || got.Destinations == nil {
		t.Fatalf("%+v", got)
	}
	m := newMemoryDestination()
	r := &daemon{o: d.o, log: d.log, now: func() time.Time { return start.Add(time.Minute) }, artifacts: d.artifacts, reported: map[string]string{}, reportedAt: map[string]time.Time{}}
	if err := r.startBackups(d.backups.name, d.backups.db); err != nil {
		t.Fatal(err)
	}
	r.backups.targets = func() []shipTarget {
		return []shipTarget{{cfg: config.BackupDestination{Name: "offsite", Type: "memory"}, d: m}}
	}
	if got := backupOf(t, r, asked.Bundle); got.State != management.BackupShipping {
		t.Fatalf("after a restart: %+v", got)
	}
	backupPass(r)
	if got := backupOf(t, r, asked.Bundle); got.State != management.BackupLanded {
		t.Fatalf("offered again: %+v", got)
	}
	if _, ok, _ := (daemonBackups{r}).Backup(context.Background(), "conduit-20200101T000000Z"); ok {
		t.Fatal("an unknown bundle is known")
	}
}

// A daemon that takes no backups refuses, as does one that is stopping.
func TestBackupRequestRefused(t *testing.T) {
	start := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	d := backupDaemon(t, start)
	d.health.stopped.Store(true)
	if _, _, err := (daemonBackups{d}).RequestBackup(context.Background()); err == nil || len(d.backups.records) != 0 {
		t.Fatalf("a stopping daemon took a request: %v", err)
	}
	d.health.stopped.Store(false)
	d.o.BackupInterval = -1
	if _, _, err := (daemonBackups{d}).RequestBackup(context.Background()); !errors.Is(err, management.ErrBackupsOff) {
		t.Fatalf("backups off: %v", err)
	}
}

// unreadableSnapshots is a backend whose snapshots can be taken and not read.
type unreadableSnapshots struct{ storage.Backend }

func (unreadableSnapshots) ReadSnapshot(context.Context, string, time.Time, func(storage.Tx) error) error {
	return errors.New("a fault only a read finds")
}

// A bundle that can't be read back is never one the daemon says it took: its
// state is failed and says why, doctor warns until a backup works, and the
// bundles kept before it stay, however many attempts fail.
func TestBackupThatCannotBeReadBack(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	now := start
	d := backupDaemon(t, start)
	d.reportedAt = map[string]time.Time{}
	d.now = func() time.Time { return now }
	d.backups.targets = func() []shipTarget { return nil }
	good, _ := requestBackup(t, d)
	backupPass(d)
	backupPass(d)
	if got := backupOf(t, d, good.Bundle); got.State != management.BackupPublished {
		t.Fatalf("with nothing wrong: %+v", got)
	}

	restoreBackends = func(name string) (storage.Backend, error) {
		b, err := storage.LookupBackend(name)
		return unreadableSnapshots{b}, err
	}
	defer func() { restoreBackends = storage.LookupBackend }()
	for range d.o.BackupsKept + 1 {
		now = now.Add(time.Hour)
		asked, _ := requestBackup(t, d)
		backupPass(d)
		if got := backupOf(t, d, asked.Bundle); got.State != management.BackupFailed || got.Problem != "backup_unreadable" {
			t.Fatalf("unreadable: %+v", got)
		}
	}
	if got := bundleNames(t, d.o.BackupDir); !slices.Equal(got, []string{good.Bundle}) {
		t.Fatalf("the backup directory holds %v, want the earlier bundle alone", got)
	}
	check := d.diagnosticsCheck(ctx)
	if check.Status != runtime.CheckWarn || len(check.Items) != 1 || !strings.Contains(check.Items[0], "kind=backup") || !strings.Contains(check.Items[0], "code=backup_unreadable") || !strings.Contains(check.Items[0], "couldn't be read back") {
		t.Fatalf("doctor: %+v", check)
	}

	restoreBackends = storage.LookupBackend
	now = now.Add(time.Hour)
	asked, _ := requestBackup(t, d)
	backupPass(d)
	if got := backupOf(t, d, asked.Bundle); got.State == management.BackupFailed {
		t.Fatalf("once it can be read: %+v", got)
	}
	if check := d.diagnosticsCheck(ctx); check.Status != runtime.CheckOK {
		t.Fatalf("doctor still warns: %+v", check)
	}
}
