package bootstrap

import (
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/internal/backup"
	"github.com/open-conduit/open-conduit/internal/localfs"
	"github.com/open-conduit/open-conduit/storage"
)

// Scheduled backups: while it runs, the daemon publishes a backup bundle of
// its own state every BackupInterval into BackupDir and keeps the newest
// BackupsKept. The bundle is the one `backup create` makes, taken with
// SQLite's online backup API, so the daemon keeps running.

// bundlePrefix and bundleLayout name scheduled bundles; only names of this
// form are counted or pruned, so bundles an operator keeps beside them are
// never removed.
const (
	bundlePrefix = "conduit-"
	bundleLayout = "20060102T150405Z"
	// backupRetry is how soon a failed scheduled backup is tried again.
	backupRetry = 15 * time.Minute
	// backupStartGrace is how long an overdue backup waits after a start
	// for the daemon's first request, so waking to answer a delivery doesn't
	// begin with a full copy. It is counted from the first start that put
	// the backup off, so short runs can't put it off for ever.
	backupStartGrace = 10 * time.Minute
)

type backupState struct {
	// name is db's backend, which the bundle records.
	name string
	// source is the backend and location db was opened from, which doctor
	// asks for the recovery point.
	source  coordination
	db      storage.Database
	mu      sync.Mutex
	running bool
	next    time.Time
	// requested is the time in the name of a bundle asked for (POST
	// /backups) that the loop hasn't begun; zero when none is.
	requested time.Time
	// records are the bundles this process knows, in the order it met them.
	records []*bundleRecord
	// deferred is set while an overdue backup waits for the first request.
	deferred bool
	// shipDue is when the newest bundle is next offered to the destinations;
	// zero when no shipment is owed.
	shipDue time.Time
	// shipTaken is when the bundle shipDue is for was taken.
	shipTaken time.Time
	// storingDue is held from reading shipDue until it is stored.
	storingDue sync.Mutex
	// shipping is the bundle a shipment has in flight, which pruning leaves
	// alone. Shipping never shares running: a destination that hangs can't
	// hold up the local backup.
	shipping string
	// shipStall replaces shipStallLimit (tests).
	shipStall time.Duration
	// lostTaken is when a bundle still owed to the destinations, which the
	// backup directory no longer had at a start, was taken: the first, when
	// more were lost since a shipment landed; zero when none was. It is
	// stored with the shipment's schedule, so doctor says so for each
	// destination, across restarts, until a shipment lands everywhere.
	lostTaken time.Time
	// shipped is each destination's latest outcome since the daemon started.
	shipped map[string]shipResult
	// targets replaces the configured destinations (tests).
	targets func() []shipTarget
}

// bundleName is the name of the scheduled bundle of a time.
func bundleName(at time.Time) string { return bundlePrefix + at.UTC().Format(bundleLayout) }

// bundleTime is the time a scheduled bundle's name holds.
func bundleTime(name string) (time.Time, bool) {
	stamp, ok := strings.CutPrefix(name, bundlePrefix)
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse(bundleLayout, stamp)
	return t, err == nil
}

// scheduledBundles are the scheduled bundles in dir and their times, oldest
// first (the layout sorts by time).
func scheduledBundles(dir string) ([]string, []time.Time, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var names []string
	var times []time.Time
	for _, e := range entries { // ReadDir sorts by name
		if t, ok := bundleTime(e.Name()); ok && e.IsDir() {
			names, times = append(names, e.Name()), append(times, t)
		}
	}
	return names, times, nil
}

// startBackups plans the first backup from the stored schedule, or one
// interval after the newest scheduled bundle when that is later (now, when
// there is neither), and removes the staging directories an interrupted
// backup left: the state lock is held, so no backup is running. The stored
// schedule is what survives a host whose backup directory starts empty, such
// as a container on ephemeral disk with its store elsewhere. A bundle lost
// there before it reached its destinations makes the backup due now: they
// would otherwise go a second interval with nothing new.
func (d *daemon) startBackups(name string, db storage.Database) error {
	d.backups.name, d.backups.db = name, db
	clearStages(d.o.BackupDir)
	if d.o.BackupInterval < 0 {
		return nil
	}
	if err := os.MkdirAll(d.o.BackupDir, 0o700); err != nil {
		return err
	}
	names, times, err := scheduledBundles(d.o.BackupDir)
	if err != nil {
		return err
	}
	for _, name := range names {
		d.backups.record(name).published = true
	}
	ctx := context.Background()
	r, err := d.loadDuty(ctx, dutyBackup, time.Time{}, d.o.BackupInterval)
	if err != nil {
		return err
	}
	next := r.NextDue
	if next.IsZero() && !r.LastRun.IsZero() {
		next = r.LastRun.Add(d.o.BackupInterval)
	}
	if len(times) > 0 {
		if local := times[len(times)-1].Add(d.o.BackupInterval); local.After(next) {
			// A bundle newer than the schedule ends any wait it records.
			next, r.Deferred = local, time.Time{}
		}
	}
	scheduled := !next.IsZero()
	if !scheduled {
		next = d.now()
	}
	d.backups.next = next
	lost, err := d.planShipment(ctx, times, r.LastRun)
	if err != nil {
		return err
	}
	//duty:backup
	if now := d.now(); lost && now.Before(next) {
		d.backups.next = now
	}
	if err = d.planBackup(ctx, r, scheduled); err != nil {
		return err
	}
	if lost {
		// Only once the backup is stored as due: a start cut short between
		// the two still owes the shipment, so the next one finds the loss.
		d.storeShipDue(ctx)
	}
	return nil
}

// planShipment restores a shipment owed when the daemon stopped. A daemon
// that stopped mid-upload owes its newest bundle, and a retry still backing
// off keeps its time. One whose backup directory was lost meanwhile has no
// bundle to ship: it says so and owes nothing, and lost tells the caller to
// bring the next bundle forward, then store the shipment as dropped. times are
// those of the bundles there, oldest first, and lastBackup is when the last
// backup finished.
func (d *daemon) planShipment(ctx context.Context, times []time.Time, lastBackup time.Time) (lost bool, err error) {
	r, err := d.loadDuty(ctx, dutyShipment, time.Time{}, min(backupRetry, d.o.BackupInterval))
	if err != nil {
		return false, err
	}
	taken, lostTaken := r.bundleTimes(lastBackup, d.now())
	d.backups.lostTaken = lostTaken
	if len(times) == 0 {
		//duty:backup_shipment
		if lost = !r.NextDue.IsZero(); lost {
			d.log.Warn("owed backup shipment dropped: its bundle is gone from the backup directory, so a new one is due now", "backup_dir", d.o.BackupDir, "bundle_taken", taken)
			if lostTaken.IsZero() {
				d.backups.lostTaken = taken
			}
		}
		return lost, nil
	}
	d.backups.shipDue, d.backups.shipTaken = d.now(), times[len(times)-1]
	//duty:backup_shipment
	if r.NextDue.After(d.now()) {
		d.backups.shipDue = r.NextDue
	}
	d.storeShipDue(ctx)
	return false, nil
}

// bundleTimes are when the bundle a shipment is owed for, and the one lost,
// were taken; zero for none. A record from before those were stored has only
// when the shipment was next due, which a failed upload or a restart moved
// past the bundle. The bundle was taken before the last backup finished, and
// before now, so the earliest of the three is the nearest to it.
func (r dutyRecord) bundleTimes(lastBackup, now time.Time) (owed, lost time.Time) {
	older := func(due time.Time) time.Time {
		if due.IsZero() {
			return due
		}
		for _, t := range []time.Time{lastBackup, now} {
			if !t.IsZero() && t.Before(due) {
				due = t
			}
		}
		return due
	}
	if owed = r.Taken; owed.IsZero() {
		owed = older(r.NextDue)
	}
	if lost = r.LostTaken; lost.IsZero() {
		lost = older(r.Lost)
	}
	return owed, lost
}

// storeShipDue records when a shipment is next owed (zero: none is) and when
// its bundle was taken, so a failed upload's retry survives a restart and shows
// in the quiescence answer. It also records when a bundle lost with the backup
// directory was taken, which owes nothing but stays in doctor's answer until a
// shipment lands. A new bundle and the shipment of it that ends at once both
// store it, so one goes at a time: a time read before the shipment ended,
// stored after, would be owed for good.
func (d *daemon) storeShipDue(ctx context.Context) {
	d.backups.storingDue.Lock()
	defer d.backups.storingDue.Unlock()
	d.backups.mu.Lock()
	r := dutyRecord{NextDue: d.backups.shipDue, LostTaken: d.backups.lostTaken}
	if !r.NextDue.IsZero() {
		r.Taken = d.backups.shipTaken
	}
	d.backups.mu.Unlock()
	d.setDuty(ctx, dutyShipment, r)
}

// planBackup records the backup's due time. One already overdue at a start
// (its stored or local schedule has passed) is put off until the first
// request or backupStartGrace, whichever is first; once that has passed it
// runs at once, and the log says why. A start within that grace goes on with
// it, first request included. A daemon that never scheduled one takes its
// first at once.
func (d *daemon) planBackup(ctx context.Context, r dutyRecord, scheduled bool) error {
	b := &d.backups
	now := d.now()
	r.NextDue = b.next
	//duty:backup
	if !scheduled || now.Before(b.next) {
		b.deferred = !r.Deferred.IsZero() && b.next.Equal(r.Deferred.Add(backupStartGrace))
		d.setDuty(ctx, dutyBackup, r)
		return nil
	}
	if r.Deferred.IsZero() {
		r.Deferred = now
	}
	//duty:backup
	if until := r.Deferred.Add(backupStartGrace); now.Before(until) {
		b.next, b.deferred, r.NextDue = until, true, until
		d.log.Info("overdue backup waits for the first request", "until", until)
	} else {
		d.log.Warn("taking an overdue backup before the first request: it has already waited its grace", "waiting_since", r.Deferred)
	}
	d.setDuty(ctx, dutyBackup, r)
	return nil
}

// requestServed lets a backup put off at the start go ahead, now the daemon
// has done what it was woken for.
func (d *daemon) requestServed() {
	b := &d.backups
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.deferred {
		b.deferred, b.next = false, d.now()
	}
}

// scheduleBackup starts a backup in the background when one is due or asked
// for and none is running. One asked for counts as the schedule's: the next is
// due an interval after it. The loop goes on meanwhile, and so do writes and
// the retention pass: a retention hold (backup.Retention) defers the deletes
// of what the snapshot names until the copy is done.
func (d *daemon) scheduleBackup(ctx context.Context) {
	b := &d.backups
	if d.o.BackupInterval < 0 || b.db == nil {
		return
	}
	now := d.now()
	if bundle, ok := d.claimShipment(now); ok {
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			d.shipBundle(ctx, bundle)
		}()
	}
	b.mu.Lock()
	at := b.requested
	//duty:backup
	if b.running || at.IsZero() && now.Before(b.next) {
		b.mu.Unlock()
		return
	}
	if at.IsZero() {
		at = now
		b.begin(bundleName(at))
	}
	b.requested, b.running = time.Time{}, true
	b.mu.Unlock()
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		err := d.backupNow(ctx, at)
		b.mu.Lock()
		if r := b.record(bundleName(at)); err != nil && !r.published {
			r.failure = errorCode(err)
		}
		b.running, b.deferred = false, false
		if err != nil {
			b.next = now.Add(min(backupRetry, d.o.BackupInterval))
		} else {
			b.next = now.Add(d.o.BackupInterval)
		}
		next := b.next
		b.mu.Unlock()
		if err != nil {
			// The grace already spent stays spent.
			d.duties.mu.Lock()
			r := d.duties.records[dutyBackup]
			d.duties.mu.Unlock()
			r.NextDue = next
			d.setDuty(ctx, dutyBackup, r)
			if ctx.Err() == nil {
				about := diagnosis{}
				if errors.Is(err, backup.ErrUnreadable) {
					about.detail = "the bundle was made but couldn't be read back, so it wasn't kept; earlier bundles are untouched, and the daemon's log says what was wrong with it"
				}
				d.reportIn("backup", "", about, errorCode(err), err.Error())
			}
			return
		}
		d.dutyRan(ctx, dutyBackup, next)
		d.clear("backup", "")
	}()
}

// backupNow publishes one scheduled bundle, marks it owed to the destinations
// and prunes the oldest beyond BackupsKept, except one still being shipped.
func (d *daemon) backupNow(ctx context.Context, now time.Time) error {
	name := bundleName(now)
	destination := filepath.Join(d.o.BackupDir, name)
	if _, err := os.Lstat(destination); err == nil {
		d.backups.mu.Lock()
		d.backups.record(name).published = true
		d.backups.mu.Unlock()
		return nil
	}
	ledger := retention(d.now)
	ledger.Unreleased = func(err error) {
		d.log.Warn("backup left its retention hold, which delays retention until it lapses", "path", destination, "error", err.Error())
	}
	if err := backup.CreateScheduled(ctx, destination, d.signingKey(ctx), d.backups.name, d.backups.db, d.artifacts, d.eventArchive(), d.o.Version+" ("+d.o.Commit+")", ledger, readBackIn(d.o.BackupDir, d.o.StateDir)); err != nil {
		return err
	}
	d.log.Info("backup published", "path", destination, "bytes", localfs.TreeSize(destination))
	// The shipment runs on its own (scheduleBackup), so a destination never
	// delays or fails the backup.
	d.backups.mu.Lock()
	d.backups.shipDue = d.now()
	d.backups.shipTaken, _ = bundleTime(name)
	d.backups.record(name).published = true
	d.backups.mu.Unlock()
	d.storeShipDue(ctx)
	names, _, err := scheduledBundles(d.o.BackupDir)
	if err != nil {
		return err
	}
	for len(names) > d.o.BackupsKept {
		oldest := names[0]
		names = names[1:]
		d.backups.mu.Lock()
		inFlight := d.backups.shipping == oldest
		d.backups.mu.Unlock()
		if inFlight {
			continue // the next backup prunes it
		}
		if err := os.RemoveAll(filepath.Join(d.o.BackupDir, oldest)); err != nil {
			return err
		}
		d.log.Info("backup pruned", "path", filepath.Join(d.o.BackupDir, oldest))
	}
	// Every bundle in the directory counts, pre-upgrade ones included. One
	// that can't be read might need any stored part, so nothing is removed then,
	// and the bundle just published stands either way.
	removed, err := backup.PruneShared(d.o.BackupDir)
	if err != nil {
		d.log.Warn("backup segments and objects not pruned", "error", err)
	}
	for _, name := range removed {
		d.log.Info("backup part pruned", "part", name)
	}
	return nil
}

// signingKey is the key a scheduled bundle is signed with, nil when none is
// configured. A key that can't be had doesn't cost the backup: an unsigned
// bundle a restore must explicitly accept beats no bundle when the disk goes.
// The diagnostic says so until signing works again.
func (d *daemon) signingKey(ctx context.Context) ed25519.PrivateKey {
	if d.configs == nil {
		return nil
	}
	s, _ := d.configs.Current()
	if s == nil {
		return nil
	}
	return d.signingKeyFrom(ctx, s.Settings.Backup.SigningKey)
}

// signingKeyFrom resolves the reference, reporting what stops it.
func (d *daemon) signingKeyFrom(ctx context.Context, ref string) ed25519.PrivateKey {
	if ref == "" {
		d.clear("backup_signing", "")
		return nil
	}
	value, err := d.resolver.ResolveNamed(ctx, "backup_signing_key", ref)
	if err != nil {
		d.report("backup_signing", "", "signing_key_unavailable", "publishing this bundle unsigned: "+err.Error())
		return nil
	}
	key, err := backup.ParsePrivateKey(value)
	if err != nil {
		d.report("backup_signing", "", "signing_key_invalid", "publishing this bundle unsigned: "+err.Error())
		return nil
	}
	d.clear("backup_signing", "")
	return key
}
