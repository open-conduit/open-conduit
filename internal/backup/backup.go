// Package backup composes a coordination backend's consistent snapshot with
// the artifacts it references, held from retention while they are copied.
// It works over the storage lifecycle and artifact contracts
// (storage.Backend, storage.Database, storage.ArtifactStore), never a
// particular backend; a bundle's own artifacts are a file store, as part
// of the bundle format. Backups contain private runtime state and must
// remain owner-only.
package backup

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/internal/localfs"
	"github.com/open-conduit/open-conduit/storage"
)

type entry struct {
	Ref    domain.ArtifactRef
	SHA256 string
}
type manifest struct {
	Version uint32
	// Backend names the storage backend whose snapshot the bundle holds;
	// empty is SQLite, which every bundle held before backends had names
	// (left out for it, so older binaries still read SQLite bundles).
	Backend        string `json:",omitempty"`
	Schema         uint32
	Build          string
	CreatedAt      time.Time
	DatabaseSHA256 string
	Artifacts      []entry
	// Omitted lists references whose content retention expired. Their bytes
	// are not in the bundle; restore accepts them only on expired Executions.
	Omitted []domain.ArtifactRef `json:",omitempty"`
	// SharedArtifacts are artifacts held as objects beside the bundle
	// (objects.go) instead of in it. A bundle with any is refused by a binary
	// that can't restore it; one without stays readable by older binaries.
	SharedArtifacts []entry `json:",omitempty"`
	// Archive names the event archive segments the bundle needs. A bundle
	// with one is refused by a binary that can't restore it, as it should
	// be; one without stays readable by older binaries.
	Archive *archiveManifest `json:",omitempty"`
}

// Expired reports whether retention has expired an Execution's content. The
// runtime owns the retention ledger, so callers supply the lookup; nil means
// no Execution has expired.
type Expired func(tx storage.Tx, id domain.ID) (bool, error)

func (e Expired) of(tx storage.Tx, id domain.ID) (bool, error) {
	if e == nil {
		return false, nil
	}
	return e(tx, id)
}

// Retention is what Create needs of the runtime's retention ledger, which
// the runtime owns: Expired, and a retention hold (runtime.HoldRetention)
// that keeps retention from deleting content while Create copies it. Hold
// commits or renews the hold id until until; Release removes it.
type Retention struct {
	Expired Expired
	Hold    func(tx storage.Tx, id string, until time.Time) error
	Release func(tx storage.Tx, id string) error
	// HoldFor is how long each commit or renewal of the hold lasts; zero
	// is DefaultHoldFor. Create renews it every third of that while it
	// copies, so it lapses that long after a crashed backup.
	HoldFor time.Duration
	// Now is the clock the hold's expiry is set on, which must be the one
	// retention checks it against (the scheduler's); nil is time.Now.
	Now func() time.Time
	// Renewals, when set, is when to renew the hold, in place of a ticker
	// every third of HoldFor: a test drives it.
	Renewals <-chan time.Time
	// Unreleased, when set, hears why the hold could not be released. The
	// backup stands: the hold lapses at its expiry, which only delays
	// retention.
	Unreleased func(error)
}

func (r Retention) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

// DefaultHoldFor is how long a backup's retention hold lasts unless
// renewed.
const DefaultHoldFor = 15 * time.Minute

// hold commits a new retention hold, renews it until the returned stop is
// called, then releases it. ctx is cancelled with the renewal's error when
// one fails, since the hold may then lapse under the copy. db may be a bare
// backend, so its transient aborts are retried here.
func (r Retention) hold(ctx context.Context, db storage.Database) (context.Context, func(), error) {
	if r.Hold == nil || r.Release == nil {
		return nil, nil, storage.ErrInvalid
	}
	period := r.HoldFor
	if period <= 0 {
		period = DefaultHoldFor
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, nil, err
	}
	id := "backup/" + hex.EncodeToString(b[:])
	store := storage.Retry(db, storage.DefaultRetry)
	put := func(ctx context.Context) error {
		now := r.now()
		return store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error { return r.Hold(tx, id, now.Add(period)) })
	}
	if err := put(ctx); err != nil {
		return nil, nil, err
	}
	held, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		renewals := r.Renewals
		if renewals == nil {
			tick := time.NewTicker(period / 3)
			defer tick.Stop()
			renewals = tick.C
		}
		for {
			select {
			case <-done:
				return
			case <-held.Done():
				return
			case <-renewals:
				if err := put(held); err != nil {
					cancel(fmt.Errorf("backup: renewing the retention hold: %w", err))
					return
				}
			}
		}
	}()
	stop := func() {
		close(done)
		<-renewed
		cancel(nil)
		// A hold that isn't released lapses at its expiry, which only
		// delays retention, so a failure here doesn't fail the backup.
		if err := store.Transact(context.WithoutCancel(ctx), storage.Guard{Now: r.now()}, func(tx storage.Tx) error { return r.Release(tx, id) }); err != nil && r.Unreleased != nil {
			r.Unreleased(err)
		}
	}
	return held, stop, nil
}

// DefaultBackend is the backend a manifest that names none was made with.
const DefaultBackend = "sqlite"

// snapshotName is the coordination snapshot's file in a bundle. It keeps
// the name SQLite bundles always had, whatever the backend.
const snapshotName = "conduit.db"

// Create publishes a complete immutable bundle at a previously absent path.
// A retention hold commits before the database snapshot and lasts until the
// copy is done, so retention cannot remove captured refs (Retention).
// References of Executions whose retention expired are recorded as omitted
// rather than copied, since their content may already be gone. backend is
// the name db's Backend is registered under; Restore looks it up again.
// Content a reference names that is missing anyway fails the backup, which
// then publishes nothing. With a key, the manifest is signed (sign.go); nil
// publishes an unsigned bundle. The bundle is read back as a restore reads it
// before it is published, so one that couldn't be restored fails here
// (ErrUnreadable) rather than when it is needed.
func Create(ctx context.Context, destination string, key ed25519.PrivateKey, backend string, db storage.Database, files storage.ArtifactStore, build string, retention Retention) error {
	return CreateWithArchive(ctx, destination, key, backend, db, files, nil, build, retention, ReadBack{})
}

// CreateWithArchive is Create for a daemon with an event archive: the bundle
// also names the archive's records up to the snapshot's latest sequence, in
// segments stored beside it (archive.go). Create refuses a snapshot with retired Events, whose payloads
// only the archive holds.
func CreateWithArchive(ctx context.Context, destination string, key ed25519.PrivateKey, backend string, db storage.Database, files storage.ArtifactStore, events storage.EventArchive, build string, retention Retention, back ReadBack) error {
	return create(ctx, destination, key, backend, db, files, events, build, retention, back, false)
}

// CreateScheduled is CreateWithArchive for a bundle that stays in a directory
// of bundles: its artifacts are objects stored once beside it (objects.go), so
// it costs the database plus what is new. Moving it alone would leave them
// behind, so a bundle made to be carried elsewhere uses CreateWithArchive.
func CreateScheduled(ctx context.Context, destination string, key ed25519.PrivateKey, backend string, db storage.Database, files storage.ArtifactStore, events storage.EventArchive, build string, retention Retention, back ReadBack) error {
	return create(ctx, destination, key, backend, db, files, events, build, retention, back, true)
}

func create(ctx context.Context, destination string, key ed25519.PrivateKey, backend string, db storage.Database, files storage.ArtifactStore, events storage.EventArchive, build string, retention Retention, back ReadBack, share bool) error {
	if backend == "" || files == nil {
		return storage.ErrInvalid
	}
	held := func(stage string) (err error) {
		ctx, release, err := retention.hold(ctx, db)
		if err != nil {
			return err
		}
		defer func() {
			// A failed renewal cancels the copy; say why, not just that.
			if cause := context.Cause(ctx); err != nil && cause != nil && !errors.Is(cause, context.Canceled) {
				err = cause
			}
			release()
		}()
		stored, err := db.Stored(ctx)
		if err != nil {
			return err
		}
		return compose(ctx, stage, key, backend, db.Snapshot, db.SchemaVersion(), files, events, share, retention.Expired, retention.now(), func(storage.Tx) (string, error) { return recordsBuild(build, stored.Records), nil })
	}
	_, err := publish(ctx, destination, func(stage string) error {
		if err := held(stage); err != nil {
			return err
		}
		// The bundle no longer needs the live state, so nor does this need
		// the hold.
		return back.check(ctx, stage, key, retention.now(), retention.Expired)
	})
	return err
}

// CreatePrior publishes a bundle of state an older binary left, at the
// versions it holds and without writing to it: unlike Create it commits no
// retention hold, so the caller must hold the state directory's lock, which
// keeps the retention sweep from running. Its manifest's Build carries the
// label Inspect reads as PreUpgrade. fromBuild reads, from the snapshot, the
// build that last ran on the state ("" when it recorded none). events is the
// state's event archive, nil when it has none; a state with retired Events
// can't be bundled without it.
func CreatePrior(ctx context.Context, destination string, key ed25519.PrivateKey, backend string, prior storage.Prior, files storage.ArtifactStore, events storage.EventArchive, build string, expired Expired, now time.Time, fromBuild func(storage.Tx) (string, error), back ReadBack) error {
	if backend == "" || files == nil || prior == nil {
		return storage.ErrInvalid
	}
	stored := prior.Stored()
	_, err := publish(ctx, destination, func(stage string) error {
		if err := compose(ctx, stage, key, backend, prior.Snapshot, stored.Schema, files, events, false, expired, now.UTC(), func(tx storage.Tx) (string, error) {
			from, err := fromBuild(tx)
			if err != nil {
				return "", err
			}
			return preUpgradeBuild(build, stored, from), nil
		}); err != nil {
			return err
		}
		return back.check(ctx, stage, key, now.UTC(), expired)
	})
	return err
}

// compose writes a bundle into stage from a snapshot. buildOf names its build
// from the snapshot's own state.
func compose(ctx context.Context, stage string, key ed25519.PrivateKey, backend string, snapshot func(context.Context, string, func(storage.Tx) error) error, schema uint32, files storage.ArtifactStore, events storage.EventArchive, share bool, expired Expired, now time.Time, buildOf func(storage.Tx) (string, error)) error {
	database := filepath.Join(stage, snapshotName)
	var refs map[string]domain.ArtifactRef
	var live map[string]bool
	var build string
	var archived *archiveManifest
	// References are read from the snapshot's own state, not the live
	// database, so the bundle copies exactly what its snapshot names.
	err := snapshot(ctx, database, func(tx storage.Tx) error {
		refs, live = map[string]domain.ArtifactRef{}, map[string]bool{}
		var err error
		if build, err = buildOf(tx); err != nil {
			return err
		}
		// The snapshot is taken by now. An Event is archived before it is
		// retired, so the archive holds what its tombstones stand for.
		if archived, err = writeBundleArchive(ctx, filepath.Dir(stage), events, tx); err != nil {
			return err
		}
		xs, err := tx.ListExecutions("")
		if err != nil {
			return err
		}
		for _, x := range xs {
			gone, err := expired.of(tx, x.ID)
			if err != nil {
				return err
			}
			for _, ref := range x.AllArtifacts() {
				if old, ok := refs[ref.ID]; ok && old != ref {
					return storage.ErrConflict
				}
				refs[ref.ID] = ref
				lost, err := ArtifactLost(tx, ref.ID)
				if err != nil {
					return err
				}
				// A ref shared with an unexpired Execution must be copied,
				// unless a replica restore recorded its content as lost.
				live[ref.ID] = !lost && (live[ref.ID] || !gone)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	output, err := artifacts.OpenBundle(filepath.Join(stage, "artifacts"))
	if err != nil {
		return err
	}
	defer output.Close()
	m := manifest{Version: 1, Schema: schema, Build: build, CreatedAt: now, Archive: archived}
	// Sorting makes manifests reproducible apart from their creation time.
	var held []domain.ArtifactRef
	for _, ref := range sortedRefs(refs) {
		if !live[ref.ID] {
			m.Omitted = append(m.Omitted, ref)
			continue
		}
		if share {
			e, err := storeObject(ctx, filepath.Dir(stage), files, ref)
			if err != nil {
				return err
			}
			m.SharedArtifacts = append(m.SharedArtifacts, e)
			continue
		}
		held = append(held, ref)
	}
	if len(held) > 0 {
		m.Artifacts = make([]entry, len(held))
		if err := inParallel(ctx, len(held), func(ctx context.Context, i int) error {
			r, err := files.Open(ctx, held[i])
			if err != nil {
				return err
			}
			h := sha256.New()
			err = output.Import(ctx, held[i], io.TeeReader(r, h))
			if err := errors.Join(err, r.Close()); err != nil {
				return err
			}
			m.Artifacts[i] = entry{held[i], hex.EncodeToString(h.Sum(nil))}
			return nil
		}); err != nil {
			return err
		}
		if err := output.Sync(ctx); err != nil {
			return err
		}
	}
	if backend != DefaultBackend {
		m.Backend = backend
	}
	m.DatabaseSHA256, err = digestFile(ctx, database)
	if err != nil {
		return err
	}
	// Compact, about a fifth smaller than indented: releases up to v11.4.0
	// refuse a manifest over 16 MiB, and one of them may be what has to
	// restore this bundle.
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := writeDurable(filepath.Join(stage, "manifest.json"), data); err != nil {
		return err
	}
	if key != nil {
		return writeSignature(stage, data, key)
	}
	return nil
}

// A pre-upgrade bundle's label lives in the manifest's Build. Released
// binaries decode manifests strictly and refuse an unknown field, so a new
// field would stop the older binary restoring the one bundle made for it.
// In Build it is signed with the manifest, and the older binary's backup
// verify prints it as it stands.
var preUpgradeLabel = regexp.MustCompile(`^(.*) pre-upgrade records=([0-9]+) schema=([0-9]+) from=(.*)$`)

// UnknownBuild is the origin of state no build recorded itself on.
const UnknownBuild = "unknown"

func preUpgradeBuild(build string, stored storage.StoredVersion, from string) string {
	if from == "" {
		from = UnknownBuild
	}
	return fmt.Sprintf("%s pre-upgrade records=%d schema=%d from=%s", build, stored.Records, stored.Schema, from)
}

// recordsLabel is how an ordinary bundle's Build names its record format,
// for the same reason a pre-upgrade bundle's label lives there: an older
// binary refuses a manifest with a field it doesn't know, and would then
// refuse every bundle, not only those it can't read.
var recordsLabel = regexp.MustCompile(`^(.*) records=([0-9]+)$`)

func recordsBuild(build string, records uint32) string {
	return fmt.Sprintf("%s records=%d", build, records)
}

// parseRecords splits a Build into the build and the record format it names
// (0 for a bundle from before bundles recorded one).
func parseRecords(build string) (string, uint32) {
	g := recordsLabel.FindStringSubmatch(build)
	if g == nil {
		return build, 0
	}
	records, err := strconv.ParseUint(g[2], 10, 32)
	if err != nil {
		return build, 0
	}
	return g[1], uint32(records)
}

// PreUpgrade is what a bundle taken before an upgrade says it holds.
type PreUpgrade struct {
	// Records and Schema are the versions the state was at.
	Records, Schema uint32
	// FromBuild is the build that last ran on it (UnknownBuild when none
	// recorded itself).
	FromBuild string
}

func parsePreUpgrade(build string) (string, *PreUpgrade) {
	g := preUpgradeLabel.FindStringSubmatch(build)
	if g == nil {
		return build, nil
	}
	records, err := strconv.ParseUint(g[2], 10, 32)
	if err != nil {
		return build, nil
	}
	schema, err := strconv.ParseUint(g[3], 10, 32)
	if err != nil {
		return build, nil
	}
	return g[1], &PreUpgrade{Records: uint32(records), Schema: uint32(schema), FromBuild: g[4]}
}

// Backends finds a storage backend by the name a bundle records
// (storage.LookupBackend).
type Backends func(name string) (storage.Backend, error)

// Record writes into a restored state directory, before it is published,
// whatever its caller needs to open it with backend (the composition
// root's storage choice). The directory is published with it or not at
// all. nil records nothing.
type Record func(dir, backend string) error

// Target is where a restore puts a bundle's state. Database is the location
// the bundle's backend restores to, which must hold no state; empty is
// conduit.db in the restored directory. Artifacts is the store to import
// into, opened at ArtifactLocation, or, when that is empty, at the restored
// directory's artifacts (the file store's default place).
type Target struct {
	Database string
	// DatabaseBackend names the backend the database is restored into,
	// looked up with the restore's Backends. Empty, or the bundle's own, is
	// the bundle's backend, which restores its snapshot. Another is a
	// conversion (storage.Dumper, storage.Importer): the bundle's backend
	// dumps the snapshot and this one imports it, and a backend lacking
	// either contract refuses the restore before anything is copied.
	DatabaseBackend  string
	Artifacts        storage.ArtifactBackend
	ArtifactLocation string
	// EventArchive is the backend a bundle's event archive is restored
	// into, at EventArchiveLocation, or, when that is empty, at ArchiveDir
	// in the restored directory. A bundle holding an archive is refused
	// without one. An archive at EventArchiveLocation must hold no Events
	// yet; it is written only once the bundle has been checked, never by a
	// CheckOnly restore, and can't be taken back after.
	EventArchive         storage.EventArchiveBackend
	EventArchiveLocation string
	// CheckOnly checks the bundle as a restore would and publishes the
	// directory empty: the snapshot is read through the backend's
	// ReadSnapshot, which verifies it as Restore would, and not restored,
	// every artifact is read against its digests and not imported, the
	// archive's records are checked and not imported, and record isn't
	// called. It is how a bundle is verified by a caller with no use for
	// the restored state, and the only way for one whose backend keeps its
	// state on a server, where there is no private place to restore it to.
	// Database must be empty.
	CheckOnly bool
	// staged says the bundle is one this process is making, in a directory
	// of its own, so a check may link its files rather than copy them.
	staged bool
	// Read, when set, is called once inside the snapshot read, after the
	// bundle's references have been checked, over the state the restore
	// would publish.
	Read func(storage.Tx) error
	// Installation, when set, reads the installation the bundle is of from
	// its state ("" for one from before installations had an ID). A named
	// artifact location or event archive is claimed for it
	// (storage.OwnedLocation) before anything is imported there, so a
	// restore never fills a location another installation owns; for a
	// bundle without one, a location claimed by anyone is refused.
	Installation func(storage.Tx) (string, error)
	// TakeOver replaces another installation's claim on the named
	// locations instead of refusing them, as the operator forced.
	TakeOver bool
}

// Restore verifies all bundle bytes before publishing a new isolated state
// directory. The bundle's backend restores its snapshot to target.Database,
// or conduit.db in that directory, and fences old lease authority, and its
// artifacts are imported into the store target opens. The snapshot's
// references are checked before the database is written, so a bundle that
// fails leaves a named location untouched. A failure after the write (the
// caller's record, publishing the directory) can't take a named location
// back, since a backend offers no way to delete state: the error says so. That store must hold nothing yet,
// as the directory must not exist, so a restore never mixes a bundle's
// content into a live store; when a restore into a location outside the
// directory fails before the directory is published, what it imported
// there is deleted again. Each
// is checked against its reference's digest, or, for a reference recorded
// before references carried one, the digest the manifest vouches for. No
// daemon may own destination; an existing path is rejected, never
// overwritten. The bundle must pass trust first, checked on the same manifest
// bytes the restore then acts on.
func Restore(ctx context.Context, bundle, destination string, trust Trust, now time.Time, expired Expired, backends Backends, target Target, record Record) (err error) {
	if now.IsZero() || target.Artifacts == nil && !target.CheckOnly || target.staged && !target.CheckOnly {
		return storage.ErrInvalid
	}
	m, raw, err := readManifestBytes(filepath.Join(bundle, "manifest.json"))
	if err != nil {
		return err
	}
	if _, err := trust.check(bundle, raw); err != nil {
		return err
	}
	backend, err := backends(m.backend())
	if err != nil {
		return err
	}
	if err := refuseNewer(m, backend); err != nil {
		return err
	}
	into, intoName, convert, err := restoreInto(m.backend(), backend, backends, target)
	if err != nil {
		return err
	}
	switch {
	case target.CheckOnly && (target.Database != "" || convert != nil):
		return fmt.Errorf("backup: a check restores no database, so it names no location or backend: %w", storage.ErrInvalid)
	case target.Database != "":
		switch present, err := into.Present(ctx, target.Database); {
		case err != nil:
			return err
		case present:
			return fmt.Errorf("backup: %s already holds state: restore into an empty location (if an earlier restore to it stopped, clear what it left): %w", target.Database, os.ErrExist)
		}
	case !target.CheckOnly:
		// The database goes into the directory, which only a backend whose
		// locations are paths can hold: refuse before anything is copied.
		abs, err := filepath.Abs(destination)
		if err != nil {
			return err
		}
		if _, err := into.Present(ctx, filepath.Join(abs, snapshotName)); err != nil {
			return fmt.Errorf("backup: a %s database can't be kept in a state directory: name the empty location it goes to (--database-location LOC): %w", intoName, err)
		}
	}
	// The bundle may be somewhere others can write, so its database is read
	// once, into a private copy hashed as it is written, and only that copy
	// is restored: the bytes checked are the bytes restored. Nothing beside
	// the bundle's database (a planted -wal) comes with it. The directory is
	// named like a stage, so one a crash leaves is cleared with them.
	parent, err := filepath.Abs(filepath.Dir(destination))
	if err != nil {
		return err
	}
	scratch, err := localfs.NewScratch(parent, localfs.StageScratch)
	if err != nil {
		return err
	}
	defer scratch.Remove()
	private := scratch.Path
	database := filepath.Join(private, snapshotName)
	take := copyDigest
	if target.staged {
		take = linkDigest
	}
	hash, err := take(ctx, filepath.Join(bundle, snapshotName), database)
	if err != nil {
		return err
	}
	if hash != m.DatabaseSHA256 {
		return fmt.Errorf("backup: database digest mismatch")
	}
	// The archive's segments are read once into private copies too, for the
	// same reason.
	var archiveCopies []string
	if m.Archive != nil {
		if target.EventArchive == nil && !target.CheckOnly {
			return fmt.Errorf("backup: the bundle holds an event archive this restore has nowhere to put: %w", storage.ErrInvalid)
		}
		if archiveCopies, err = copyBundleSegments(ctx, take, bundle, private, m.Archive); err != nil {
			return err
		}
	}
	// Read-only: verifying or restoring a bundle never changes it, so a
	// bundle taken by an older binary stays one that binary can restore.
	input, err := artifacts.OpenReadOnly(filepath.Join(bundle, "artifacts"))
	if err != nil {
		return err
	}
	defer input.Close()
	if err := checkObjects(m.SharedArtifacts); err != nil {
		return err
	}
	shelf, err := filepath.Abs(filepath.Dir(bundle))
	if err != nil {
		return err
	}
	// A store outside the directory is opened and checked here, and emptied
	// again when the restore fails before the directory is published; one
	// inside it goes with the staged directory. Once the directory is
	// published its storage.json names the store, so the content stays even
	// if a later step (syncing the parent) fails.
	var external storage.ArtifactStore
	var imported []domain.ArtifactRef
	var published, wrote, archived bool
	// A named archive is opened and checked empty before anything is
	// copied, as a named artifact store is.
	var named storage.EventArchive
	claim, err := restoreClaim(ctx, backend, database, now, target)
	if err != nil {
		return err
	}
	if target.EventArchiveLocation != "" && !target.CheckOnly {
		if target.EventArchive == nil {
			return fmt.Errorf("backup: an event archive location needs its backend: %w", storage.ErrInvalid)
		}
		if named, err = openEmptyArchive(ctx, target.EventArchive, target.EventArchiveLocation); err != nil {
			return err
		}
		defer named.Close()
		if err = claim("event archive", named); err != nil {
			return err
		}
	}
	if target.ArtifactLocation != "" && !target.CheckOnly {
		if external, err = openEmpty(ctx, target.Artifacts, target.ArtifactLocation); err != nil {
			return err
		}
		defer external.Close()
		if err = claim("artifact store", external); err != nil {
			return err
		}
		defer func() {
			if err == nil || published {
				return
			}
			for _, ref := range imported {
				_ = external.Delete(context.WithoutCancel(ctx), ref)
			}
		}()
	}
	published, err = publish(ctx, destination, func(stage string) error {
		output := external
		if output == nil && !target.CheckOnly {
			staged, err := openEmpty(ctx, target.Artifacts, filepath.Join(stage, "artifacts"))
			if err != nil {
				return err
			}
			defer staged.Close()
			output = staged
		}
		seen := map[string]bool{}
		restoreItem := func(item entry, open func() (io.ReadCloser, error)) error {
			if seen[item.Ref.ID] {
				return duplicated(item.Ref)
			}
			seen[item.Ref.ID] = true
			// A ref recorded with a digest must name the bytes the
			// manifest vouches for, and is the check: reading and Import
			// both verify the bytes against it. One from before digests
			// is checked against the manifest's.
			if item.Ref.SHA256 != "" && item.Ref.SHA256 != item.SHA256 {
				return mismatched(item.Ref)
			}
			r, err := open()
			if err != nil {
				return unopened(item.Ref, err)
			}
			h := sha256.New()
			err = output.Import(ctx, item.Ref, io.TeeReader(r, h))
			closeErr := r.Close()
			if err == nil {
				imported = append(imported, item.Ref)
			}
			if errors.Is(err, storage.ErrCorrupt) {
				return mismatched(item.Ref)
			}
			if err != nil {
				return err
			}
			if closeErr != nil {
				return closeErr
			}
			if item.Ref.SHA256 == "" && hex.EncodeToString(h.Sum(nil)) != item.SHA256 {
				return mismatched(item.Ref)
			}
			return nil
		}
		if target.CheckOnly {
			if err := checkArtifacts(ctx, m, input, shelf); err != nil {
				return err
			}
			for _, items := range [][]entry{m.Artifacts, m.SharedArtifacts} {
				for _, item := range items {
					if seen[item.Ref.ID] {
						return duplicated(item.Ref)
					}
					seen[item.Ref.ID] = true
				}
			}
		} else {
			for _, item := range m.Artifacts {
				if err := restoreItem(item, func() (io.ReadCloser, error) { return input.Open(ctx, item.Ref) }); err != nil {
					return err
				}
			}
			for _, item := range m.SharedArtifacts {
				if err := restoreItem(item, func() (io.ReadCloser, error) { return openObject(shelf, item) }); err != nil {
					return err
				}
			}
		}
		omitted := map[string]domain.ArtifactRef{}
		for _, ref := range m.Omitted {
			if seen[ref.ID] {
				return duplicated(ref)
			}
			seen[ref.ID] = true
			omitted[ref.ID] = ref
		}
		captured := map[string]domain.ArtifactRef{}
		for _, items := range [][]entry{m.Artifacts, m.SharedArtifacts} {
			for _, item := range items {
				captured[item.Ref.ID] = item.Ref
			}
		}
		err := backend.ReadSnapshot(ctx, database, now, func(tx storage.Tx) error {
			// Before a named database or archive is written, so a bundle
			// whose archive doesn't stand behind its tombstones leaves those
			// locations alone. A named archive is only checked here and
			// imported once the whole bundle has been.
			var staged storage.EventArchive
			if m.Archive != nil && named == nil && !target.CheckOnly {
				var err error
				if staged, err = target.EventArchive.Open(ctx, filepath.Join(stage, ArchiveDir)); err != nil {
					return err
				}
				defer staged.Close()
			}
			if err := restoreBundleArchive(ctx, archiveCopies, m.Archive, staged, tx); err != nil {
				return err
			}
			xs, err := tx.ListExecutions("")
			if err != nil {
				return err
			}
			for _, x := range xs {
				gone, err := expired.of(tx, x.ID)
				if err != nil {
					return err
				}
				for _, ref := range x.AllArtifacts() {
					if captured[ref.ID] == ref {
						continue
					}
					lost, err := ArtifactLost(tx, ref.ID)
					if err != nil {
						return err
					}
					if (gone || lost) && omitted[ref.ID] == ref {
						continue
					}
					return fmt.Errorf("backup: referenced artifact %s omitted or changed", ref.ID)
				}
			}
			if target.Read != nil {
				return target.Read(tx)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if target.CheckOnly {
			return nil
		}
		location := target.Database
		if location == "" {
			location = filepath.Join(stage, snapshotName)
		}
		if convert != nil {
			err = convert(ctx, database, location, now)
		} else {
			err = backend.Restore(ctx, database, location, now)
		}
		if err != nil {
			return err
		}
		wrote = target.Database != ""
		// After the database, so a database refused only when it is
		// written (a location an archive shares, say) leaves the named
		// archive without the bundle's Events.
		if named != nil && m.Archive != nil {
			archived = true
			if err := importBundleArchive(ctx, archiveCopies, m.Archive, named, nil); err != nil {
				return err
			}
		}
		if record != nil {
			return record(stage, intoName)
		}
		return nil
	})
	if err != nil && archived && !published {
		err = fmt.Errorf("backup: the event archive at %s now holds the bundle's archived Events but the restore failed after writing them; nothing uses it, so clear it before restoring there again: %w", target.EventArchiveLocation, err)
	}
	if err != nil && wrote && !published {
		return fmt.Errorf("backup: %s now holds the restored database but the restore failed after writing it; nothing uses it, so clear it before restoring there again: %w", target.Database, err)
	}
	return err
}

// These name the artifact a manifest is wrong about: one whose content isn't
// what the manifest says, one that can't be opened as the manifest describes
// it, and one it lists twice.
func mismatched(ref domain.ArtifactRef) error {
	return fmt.Errorf("backup: artifact digest mismatch: %.80q is not the %d bytes the manifest describes: %w", ref.ID, ref.Size, storage.ErrCorrupt)
}

func unopened(ref domain.ArtifactRef, err error) error {
	return fmt.Errorf("backup: opening artifact %.80q, %d bytes by the manifest: %w", ref.ID, ref.Size, err)
}

func duplicated(ref domain.ArtifactRef) error {
	return fmt.Errorf("backup: duplicate artifact %.80q", ref.ID)
}

// conversion publishes a snapshot of one backend at a location of another.
type conversion func(ctx context.Context, snapshot, location string, now time.Time) error

// restoreInto is the backend a restore writes the database with and its
// name: the bundle's own (source, named name), restoring its snapshot, or
// target.DatabaseBackend, with the conversion that dumps the snapshot
// through source and imports it there. It refuses a pair that can't
// convert, before anything is copied.
func restoreInto(name string, source storage.Backend, backends Backends, target Target) (storage.Backend, string, conversion, error) {
	if target.DatabaseBackend == "" || target.DatabaseBackend == name {
		return source, name, nil, nil
	}
	into, err := backends(target.DatabaseBackend)
	if err != nil {
		return nil, "", nil, err
	}
	dumper, ok := source.(storage.Dumper)
	if !ok {
		return nil, "", nil, fmt.Errorf("backup: the bundle's %s backend can't dump its state for another backend: %w", name, storage.ErrInvalid)
	}
	importer, ok := into.(storage.Importer)
	if !ok {
		return nil, "", nil, fmt.Errorf("backup: the %s backend can't import another backend's state: %w", target.DatabaseBackend, storage.ErrInvalid)
	}
	return into, target.DatabaseBackend, func(ctx context.Context, snapshot, location string, now time.Time) error {
		return importer.Import(ctx, location, now, func(emit func(storage.Record) error) error {
			return dumper.Dump(ctx, snapshot, now, emit)
		})
	}, nil
}

// records is the record format the manifest names, 0 when it names none.
func (m manifest) records() uint32 {
	if _, p := parsePreUpgrade(m.Build); p != nil {
		return p.Records
	}
	_, records := parseRecords(m.Build)
	return records
}

// refuseNewer refuses a bundle whose manifest names a record format this
// binary doesn't write, before any of it is copied. A bundle that names none
// is left to the backend's own check when it is opened.
func refuseNewer(m manifest, backend storage.Backend) error {
	writes := backend.Writes().Records
	if records := m.records(); records > writes {
		return fmt.Errorf("backup: %w (the bundle is at record format %d; this binary writes %d): restore it with the newer binary that made it", storage.ErrRecordsNewer, records, writes)
	}
	return nil
}

// CheckFormat refuses a bundle a newer binary wrote, from its manifest alone.
func CheckFormat(bundle string, backends Backends) error {
	m, err := readManifest(filepath.Join(bundle, "manifest.json"))
	if err != nil {
		return err
	}
	backend, err := backends(m.backend())
	if err != nil {
		return err
	}
	return refuseNewer(m, backend)
}

func (m manifest) backend() string {
	if m.Backend == "" {
		return DefaultBackend
	}
	return m.Backend
}

func publish(ctx context.Context, destination string, create func(string) error) (published bool, err error) {
	destination, err = filepath.Abs(destination)
	if err != nil {
		return false, err
	}
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return false, err
		}
		return false, fmt.Errorf("backup: destination already exists")
	}
	parent := filepath.Dir(destination)
	scratch, err := localfs.NewScratch(parent, localfs.StageScratch)
	if err != nil {
		return false, err
	}
	defer scratch.Remove()
	stage := scratch.Path
	if err := create(stage); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := scratch.Unmark(); err != nil {
		return false, err
	}
	if err := syncDirectory(stage); err != nil {
		return false, err
	}
	if err := os.Rename(stage, destination); err != nil {
		return false, err
	}
	return true, syncParent(parent)
}

func sortedRefs(refs map[string]domain.ArtifactRef) []domain.ArtifactRef {
	ids := make([]string, 0, len(refs))
	for id := range refs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]domain.ArtifactRef, 0, len(ids))
	for _, id := range ids {
		out = append(out, refs[id])
	}
	return out
}

func digestFile(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buffer := make([]byte, 64<<10)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := f.Read(buffer)
		if n > 0 {
			_, _ = h.Write(buffer[:n])
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// copyDigest copies source to an absent owner-only file and returns the
// digest of the bytes the copy holds.
func copyDigest(ctx context.Context, source, destination string) (string, error) {
	// The copy may be a clone, whose bytes never pass through here, so it is
	// the copy that is read for the digest.
	if err := localfs.CopyPrivate(ctx, source, destination); err != nil {
		return "", err
	}
	return digestFile(ctx, destination)
}

func writeDurable(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// syncParent syncs the directory a bundle or state directory was published
// into; a test seam for a failure after the rename.
var syncParent = syncDirectory

func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// Info summarizes a bundle's manifest.
type Info struct {
	// Backend names the storage backend the snapshot is for.
	Backend string
	Schema  uint32
	Build   string
	// Records is the record format the bundle holds, 0 for a bundle from
	// before bundles recorded one.
	Records   uint32
	CreatedAt time.Time
	Artifacts int
	// Omitted counts references whose expired content the bundle leaves out.
	Omitted int
	// DatabaseSHA256 is the snapshot's digest, which names the bundle's
	// coordination state: an in-place restore records it, so a
	// restore-then-serve entry point restores a bundle once.
	DatabaseSHA256 string
	// PreUpgrade is set on a bundle a daemon took before raising the stored
	// versions; Build is then the build that took it.
	PreUpgrade *PreUpgrade
}

// Inspect reads and checks a bundle's manifest. It does not verify the
// bundle's bytes; Restore does.
func Inspect(bundle string) (Info, error) {
	m, err := readManifest(filepath.Join(bundle, "manifest.json"))
	if err != nil {
		return Info{}, err
	}
	build, preUpgrade := parsePreUpgrade(m.Build)
	if preUpgrade == nil {
		build, _ = parseRecords(build)
	}
	return Info{PreUpgrade: preUpgrade, Records: m.records(), Backend: m.backend(), Schema: m.Schema, Build: build, CreatedAt: m.CreatedAt, Artifacts: len(m.Artifacts) + len(m.SharedArtifacts), Omitted: len(m.Omitted), DatabaseSHA256: m.DatabaseSHA256}, nil
}

// restoreClaim reads the bundle's installation (Target.Installation) and
// answers with how a named location is claimed for it.
func restoreClaim(ctx context.Context, backend storage.Backend, database string, now time.Time, target Target) (func(what string, location any) error, error) {
	if target.Installation == nil || target.CheckOnly || (target.ArtifactLocation == "" && target.EventArchiveLocation == "") {
		return func(string, any) error { return nil }, nil
	}
	var installation string
	if err := backend.ReadSnapshot(ctx, database, now, func(tx storage.Tx) error {
		var err error
		installation, err = target.Installation(tx)
		return err
	}); err != nil {
		return nil, err
	}
	return func(what string, location any) error {
		owned, ok := location.(storage.OwnedLocation)
		if !ok {
			return nil
		}
		var err error
		switch {
		case installation != "":
			err = owned.Claim(ctx, storage.Ownership{Installation: installation, TakeOver: target.TakeOver})
		case target.TakeOver:
			// Nothing to claim it for: the daemon's first start makes the
			// ID, and a claim another installation holds would refuse it.
			if err = owned.CheckOwner(ctx, ""); errors.Is(err, storage.ErrOwnedElsewhere) {
				return fmt.Errorf("backup: the %s: %w; the bundle predates installation IDs, so it can't take the location over: clear the location's ownership marker first", what, err)
			}
		default:
			err = owned.CheckOwner(ctx, "")
		}
		switch {
		case errors.Is(err, storage.ErrOwnershipUnsupported):
			return nil
		case errors.Is(err, storage.ErrOwnedElsewhere):
			return fmt.Errorf("backup: the %s: %w; restore into a location of its own, or take this one over with --take-over-storage", what, err)
		}
		return err
	}, nil
}

// openEmpty opens the store a restore imports into and refuses one that
// already holds content.
func openEmpty(ctx context.Context, b storage.ArtifactBackend, location string) (storage.ArtifactStore, error) {
	s, err := b.Open(ctx, location)
	if err != nil {
		return nil, err
	}
	held, err := s.List(ctx, "", 1)
	if err == nil && len(held) > 0 {
		err = fmt.Errorf("backup: the artifact store at %s already holds content: restore into an empty one", location)
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}
