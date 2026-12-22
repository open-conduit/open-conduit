package bootstrap

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/internal/management"
)

// Backups on request (POST /backups): the loop takes the bundle as it does
// one that is due, and the shipment that follows any scheduled bundle takes
// it to the destinations. What became of each recent bundle is kept here, so
// GET /backups/{bundle} can say. It is this process's memory: a restarted
// daemon knows the bundles its directory holds, and offers the newest to the
// destinations again, which settles it anew.

// maxBundleRecords bounds how many bundles' outcomes are remembered.
const maxBundleRecords = 50

// bundleRecord is what became of one scheduled or requested bundle.
type bundleRecord struct {
	name string
	// taken says this process took (or is taking) it, so a request may join
	// it; one found at a start may be long out of date.
	taken bool
	// published says it is in the backup directory; settled, that an attempt
	// to ship it to every destination has ended, with results.
	published, settled bool
	results            []management.BackupDestination
	// failure is the safe code of what stopped it being taken.
	failure string
}

func (r *bundleRecord) landed() bool {
	return r.settled && !slices.ContainsFunc(r.results, func(x management.BackupDestination) bool { return !x.Landed })
}

// record is the bundle's record, added if there is none. b.mu is held.
func (b *backupState) record(name string) *bundleRecord {
	if i := slices.IndexFunc(b.records, func(r *bundleRecord) bool { return r.name == name }); i >= 0 {
		return b.records[i]
	}
	r := &bundleRecord{name: name}
	b.records = append(b.records, r)
	if extra := len(b.records) - maxBundleRecords; extra > 0 {
		b.records = slices.Delete(b.records, 0, extra)
	}
	return r
}

// begin records that this process is taking the bundle. b.mu is held.
func (b *backupState) begin(name string) {
	r := b.record(name)
	r.taken, r.failure = true, ""
}

// status is what the record comes to now. b.mu is held.
func (b *backupState) status(r *bundleRecord) management.Backup {
	out := management.Backup{Bundle: r.name, Destinations: slices.Clone(r.results)}
	if out.Destinations == nil {
		out.Destinations = []management.BackupDestination{}
	}
	newest := r.name
	for _, x := range b.records {
		if x.published && x.name > newest {
			newest = x.name
		}
	}
	switch {
	case r.failure != "":
		out.State, out.Problem = management.BackupFailed, r.failure
	case !r.published:
		out.State = management.BackupTaking
	case r.landed() && len(r.results) == 0:
		out.State = management.BackupPublished
	case r.landed():
		out.State = management.BackupLanded
	case b.shipping == r.name:
		out.State = management.BackupShipping
	case newest != r.name:
		// Only the newest bundle is ever shipped, and it holds all this one
		// does.
		out.State, out.SupersededBy = management.BackupSuperseded, newest
	case b.shipDue.IsZero():
		out.State, out.Problem = management.BackupShipFailed, "bundle_missing"
	case r.settled:
		due := b.shipDue.UTC()
		out.State, out.RetryAt = management.BackupShipFailed, &due
	default:
		out.State = management.BackupShipping
	}
	return out
}

// settle records how a shipment of the bundle ended. b.mu is held.
func (b *backupState) settle(name string, results []management.BackupDestination) {
	r := b.record(name)
	r.published, r.settled, r.results = true, true, results
}

// daemonBackups serves the management API's backup routes.
type daemonBackups struct{ d *daemon }

// RequestBackup asks the loop for a bundle now, or joins the one this daemon
// is taking or shipping for the first time.
func (x daemonBackups) RequestBackup(context.Context) (management.Backup, bool, error) {
	d, b := x.d, &x.d.backups
	if d.o.BackupInterval < 0 {
		return management.Backup{}, false, management.ErrBackupsOff
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	// A stop while quiescent sets this before it asks what is in flight, so
	// either it sees this request or this sees the stop.
	if b.db == nil || d.health.stopped.Load() {
		return management.Backup{}, false, errors.New("the daemon isn't taking backups now")
	}
	at := d.now().UTC().Truncate(time.Second)
	if n := len(b.records); n > 0 {
		last := b.records[n-1]
		if last.taken && !last.settled {
			if s := b.status(last); s.State == management.BackupTaking || s.State == management.BackupShipping {
				return s, true, nil
			}
		}
	}
	// Later than every bundle known, whatever the clock says: a name is
	// never reused for newer state, and the newest name is what is shipped.
	for _, r := range b.records {
		if t, ok := bundleTime(r.name); ok && !at.After(t) {
			at = t.Add(time.Second)
		}
	}
	b.requested = at
	name := bundleName(at)
	b.begin(name)
	d.poke()
	return b.status(b.record(name)), false, nil
}

// Backup is what became of a bundle; false when this daemon doesn't know it.
func (x daemonBackups) Backup(_ context.Context, bundle string) (management.Backup, bool, error) {
	b := &x.d.backups
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.records {
		if r.name == bundle {
			return b.status(r), true, nil
		}
	}
	return management.Backup{}, false, nil
}
