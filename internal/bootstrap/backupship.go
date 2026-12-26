package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/internal/backup"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/localfs"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// Shipping bundles off the host. After a scheduled bundle is published the
// host puts its files to every configured destination, the manifest last,
// so a bundle cut short is never listed as complete. A shipment runs apart
// from the backup, and a destination that stops making progress is given up
// on, so neither a slow nor a hung one holds up the local bundle. The outcome
// is a diagnostic per destination and a telemetry event. What a destination
// keeps, for how long and how it encrypts it are its owner's policy.

// shipStallLimit is how long a destination may go without making progress
// before the shipment gives up on it. It bounds silence, not the transfer, so
// a large bundle on a slow link still lands. It sits above the 10 minutes the
// bundled S3 type allows one request.
const shipStallLimit = 15 * time.Minute

var errShipStalled = errors.New("the destination stopped responding")

// withinStall runs one destination call, cancelling it if progress isn't
// called for limit.
func withinStall(ctx context.Context, limit time.Duration, call func(ctx context.Context, progress func()) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	//duty:shipment_stall
	timer := time.AfterFunc(limit, func() { cancel(errShipStalled) })
	defer timer.Stop()
	err := call(ctx, func() { timer.Reset(limit) })
	if err != nil && errors.Is(context.Cause(ctx), errShipStalled) {
		return errShipStalled
	}
	return err
}

// progressReader reports each read of a file being uploaded.
type progressReader struct {
	r        io.Reader
	progress func()
}

func (p progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.progress()
	return n, err
}

// shipTarget is one destination the host can reach, or the reason it can't.
type shipTarget struct {
	cfg config.BackupDestination
	d   extension.BackupDestination
	err error
}

func destinationTarget(c config.BackupDestination) extension.BackupTarget {
	raw := c.Config
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	return extension.BackupTarget{Name: c.Name, Config: domain.Payload{Schema: extension.BackupDestinationConfigSchema, Data: raw}}
}

func (d *daemon) shipTargets() []shipTarget {
	if d.backups.targets != nil {
		return d.backups.targets()
	}
	if d.configs == nil {
		return nil
	}
	s, _ := d.configs.Current()
	if s == nil {
		return nil
	}
	var out []shipTarget
	for _, c := range s.Settings.Backup.Destinations {
		t := shipTarget{cfg: c, err: fmt.Errorf("no running package provides the backup destination type %q", c.Type)}
		for _, x := range d.extensionPackages() {
			if x.r == nil {
				continue
			}
			if v, ok := x.r.BackupDestination(c.Type); ok {
				t.d, t.err = v, nil
				break
			}
		}
		out = append(out, t)
	}
	return out
}

// bundleFiles are a bundle's regular files, in the order they must be put:
// the data, then the signature, then the manifest that completes it.
func bundleFiles(dir string) ([]extension.BackupFile, error) {
	var files []extension.BackupFile
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		if !e.Type().IsRegular() {
			return fmt.Errorf("backup: %s is not a regular file", p)
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !extension.ValidBackupPath(rel) {
			return fmt.Errorf("backup: %q can't be shipped", rel)
		}
		files = append(files, extension.BackupFile{Path: rel, Size: info.Size()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	rank := func(p string) int {
		switch p {
		case extension.BackupManifest:
			return 2
		case "manifest.sig":
			return 1
		}
		return 0
	}
	sort.SliceStable(files, func(a, b int) bool {
		if ra, rb := rank(files[a].Path), rank(files[b].Path); ra != rb {
			return ra < rb
		}
		return files[a].Path < files[b].Path
	})
	if len(files) == 0 || files[len(files)-1].Path != extension.BackupManifest {
		return nil, errors.New("backup: the bundle has no manifest")
	}
	return files, nil
}

// shipResult is a destination's latest shipment: the bundle, and what went
// wrong when it didn't land.
type shipResult struct {
	bundle  string
	problem string
}

func (d *daemon) recordShip(name string, r shipResult) {
	b := &d.backups
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.shipped == nil {
		b.shipped = map[string]shipResult{}
	}
	b.shipped[name] = r
}

// backupCheck is doctor's view of whether bundles are leaving the host, and
// whether they are signed. It calls no destination.
func (d *daemon) backupCheck(context.Context) runtime.Check {
	const name = "backup_destinations"
	if d.o.BackupInterval < 0 {
		return runtime.Check{Name: name, Status: runtime.CheckInfo, Code: "backups_off", Detail: "scheduled backups are off, so nothing is shipped"}
	}
	var configured []string
	if d.configs != nil {
		if s, _ := d.configs.Current(); s != nil {
			for _, c := range s.Settings.Backup.Destinations {
				configured = append(configured, c.Name)
			}
		}
	}
	unsigned := d.reportedCode("backup_signing", "")
	if len(configured) == 0 {
		if unsigned != "" {
			return runtime.Check{Name: name, Status: runtime.CheckWarn, Code: unsigned, Detail: "scheduled bundles are being published unsigned: the signing key can't be used"}
		}
		return runtime.Check{Name: name, Status: runtime.CheckInfo, Code: "none_configured", Detail: "no backup destination is configured, so bundles stay on this host"}
	}
	b := &d.backups
	b.mu.Lock()
	defer b.mu.Unlock()
	var failed, waiting, landed []string
	for _, c := range configured {
		r, ok := b.shipped[c]
		switch {
		case !ok && !b.lostTaken.IsZero():
			failed = append(failed, c+": the bundle taken at "+b.lostTaken.UTC().Format(time.RFC3339)+" was lost with the backup directory; the next scheduled bundle is shipped instead")
		case !ok:
			waiting = append(waiting, c)
		case r.problem != "":
			failed = append(failed, c+": "+r.problem)
		default:
			landed = append(landed, c+": "+r.bundle)
		}
	}
	switch {
	case len(failed) > 0:
		return runtime.Check{Name: name, Status: runtime.CheckWarn, Code: "ship_failed", Detail: fmt.Sprintf("%d of %d backup destination(s) don't hold the latest bundle", len(failed), len(configured)), Items: failed}
	case unsigned != "":
		return runtime.Check{Name: name, Status: runtime.CheckWarn, Code: unsigned, Detail: "bundles are shipping, but unsigned: the signing key can't be used", Items: landed}
	case len(waiting) > 0:
		return runtime.Check{Name: name, Status: runtime.CheckInfo, Code: "not_yet_shipped", Detail: "no shipment to these destinations since the daemon started", Items: waiting}
	}
	return runtime.Check{Name: name, Status: runtime.CheckOK, Code: "shipped", Detail: "every backup destination holds the latest bundle", Items: landed}
}

// recoveryCheck is doctor's report of the recovery point: what the backend can
// say about a continuous copy, and the newest scheduled bundle. How much loss
// is acceptable is the operator's call, so it never warns about the answer.
func (d *daemon) recoveryCheck(ctx context.Context) runtime.Check {
	check := runtime.Check{Name: "recovery_point", Status: runtime.CheckInfo}
	stater, ok := d.backups.source.backend.(storage.RecoveryStater)
	if !ok {
		check.Code, check.Detail = "unstated", "the storage backend doesn't state its recovery point"
	} else {
		point, err := stater.RecoveryPoint(ctx, d.backups.source.location)
		switch {
		case err != nil:
			check.Status, check.Code, check.Detail = runtime.CheckWarn, "unavailable", "the storage backend couldn't state its recovery point: "+err.Error()
		case !point.Valid():
			check.Status, check.Code, check.Detail = runtime.CheckWarn, "invalid", "the storage backend stated an invalid recovery point"
		default:
			check.Code, check.Detail = "replication_"+string(point.Replication), point.Detail
			if point.Replication == storage.ReplicationObserved {
				check.Detail += fmt.Sprintf(" (%s behind)", point.Lag.Round(time.Second))
			}
		}
	}
	if d.o.BackupInterval < 0 {
		check.Items = []string{"scheduled backups are off"}
		return check
	}
	names, times, err := scheduledBundles(d.o.BackupDir)
	switch {
	case err != nil:
		check.Items = []string{"the backup directory can't be read: " + err.Error()}
	case len(names) == 0:
		check.Items = []string{"no scheduled bundle yet"}
	default:
		last := len(names) - 1
		check.Items = []string{fmt.Sprintf("newest scheduled bundle: %s, %s old", names[last], d.now().Sub(times[last]).Round(time.Minute))}
	}
	return check
}

// shipFailure says how far a shipment got.
type shipFailure struct {
	stored, total int
	err           error
}

func (e *shipFailure) Error() string {
	return fmt.Sprintf("%d of %d files stored, so the bundle is incomplete there and is not listed for restore: %v", e.stored, e.total, e.err)
}
func (e *shipFailure) Unwrap() error { return e.err }

// firstMissing is the index of the first file stored doesn't hold at its
// size, or -1 when it holds them all.
func firstMissing(files, stored []extension.BackupFile) int {
	sizes := make(map[string]int64, len(stored))
	for _, f := range stored {
		sizes[f.Path] = f.Size
	}
	for i, f := range files {
		if got, ok := sizes[f.Path]; !ok || got != f.Size {
			return i
		}
	}
	return -1
}

// storedFiles asks a destination what it holds of one bundle.
func storedFiles(ctx context.Context, t shipTarget, name string, limit time.Duration) ([]extension.BackupFile, error) {
	var stored []extension.BackupFile
	err := withinStall(ctx, limit, func(ctx context.Context, _ func()) error {
		var err error
		stored, err = t.d.Files(ctx, destinationTarget(t.cfg), name)
		return err
	})
	return stored, err
}

// bundlePart is a stored name and the files it should hold: the bundle, or
// an event archive segment or artifact object it needs.
type bundlePart struct {
	name, dir string
	files     []extension.BackupFile
}

// bundleParts are what a destination needs to restore a bundle: its shared
// parts, then the bundle, so its manifest lands only once everything it names
// has. A part missing here fails the shipment rather than shipping a bundle
// that can't be restored.
func bundleParts(dir, name string) ([]bundlePart, error) {
	files, err := bundleFiles(dir)
	if err != nil {
		return nil, err
	}
	shared, err := backup.SharedParts(dir)
	if err != nil {
		return nil, err
	}
	parts := make([]bundlePart, 0, len(shared)+1)
	for _, s := range shared {
		partDir := filepath.Join(filepath.Dir(dir), s.Name)
		info, err := os.Stat(filepath.Join(partDir, s.File))
		if err != nil {
			return nil, fmt.Errorf("backup: bundle %s needs %s: %w", name, s.Name, err)
		}
		parts = append(parts, bundlePart{name: s.Name, dir: partDir, files: []extension.BackupFile{{Path: s.File, Size: info.Size()}}})
	}
	return append(parts, bundlePart{name: name, dir: dir, files: files}), nil
}

// putBundle stores a bundle and the shared parts it needs, and checks that the
// destination holds every file at its size before calling it shipped. A
// stored file never changes, so one already there at its size isn't sent
// again: a retry puts only what an earlier attempt didn't land, and a
// write-once destination never sees a put it must refuse. What it asked
// about and found whole isn't asked about a second time.
func putBundle(ctx context.Context, t shipTarget, dir, name string, limit time.Duration) (int, int64, error) {
	parts, err := bundleParts(dir, name)
	if err != nil {
		return 0, 0, err
	}
	count := 0
	for _, p := range parts {
		count += len(p.files)
	}
	target := destinationTarget(t.cfg)
	var total int64
	done, sent := 0, 0
	var written []bundlePart
	for _, p := range parts {
		stored, err := storedFiles(ctx, t, p.name, limit)
		if err != nil {
			return 0, 0, &shipFailure{done, count, fmt.Errorf("checking %s: %w", p.name, err)}
		}
		if firstMissing(p.files, stored) < 0 {
			done += len(p.files)
			continue
		}
		written = append(written, p)
		for _, f := range p.files {
			if firstMissing([]extension.BackupFile{f}, stored) < 0 {
				done++
				continue
			}
			r, err := os.Open(filepath.Join(p.dir, filepath.FromSlash(f.Path)))
			if err != nil {
				return 0, 0, &shipFailure{done, count, err}
			}
			err = withinStall(ctx, limit, func(ctx context.Context, progress func()) error {
				return t.d.Put(ctx, target, p.name, f, progressReader{r, progress})
			})
			_ = r.Close()
			if err != nil {
				return 0, 0, &shipFailure{done, count, fmt.Errorf("%s/%s: %w", p.name, f.Path, err)}
			}
			done++
			sent++
			total += f.Size
		}
	}
	for _, p := range written {
		stored, err := storedFiles(ctx, t, p.name, limit)
		if err != nil {
			return 0, 0, &shipFailure{count, count, fmt.Errorf("checking what was stored: %w", err)}
		}
		if i := firstMissing(p.files, stored); i >= 0 {
			return 0, 0, &shipFailure{i, count, fmt.Errorf("%s/%s is missing or the wrong size at the destination", p.name, p.files[i].Path)}
		}
	}
	return sent, total, nil
}

// holdsBundle asks whether a destination already has this bundle whole, shared
// parts included, so one whose part its own retention expired is shipped
// again. It asks about the bundle first: a new one isn't there, which settles
// it in one question however many parts it names.
func holdsBundle(ctx context.Context, t shipTarget, dir, name string, limit time.Duration) (bool, error) {
	parts, err := bundleParts(dir, name)
	if err != nil {
		return false, err
	}
	for _, p := range slices.Backward(parts) {
		stored, err := storedFiles(ctx, t, p.name, limit)
		if err != nil {
			return false, err
		}
		if firstMissing(p.files, stored) >= 0 {
			return false, nil
		}
	}
	return true, nil
}

// claimShipment takes the newest bundle for shipping when a shipment is due
// and none is in flight. The claim keeps pruning off it.
func (d *daemon) claimShipment(now time.Time) (string, bool) {
	b := &d.backups
	b.mu.Lock()
	//duty:backup_shipment
	if b.shipping != "" || b.shipDue.IsZero() || now.Before(b.shipDue) {
		b.mu.Unlock()
		return "", false
	}
	names, _, err := scheduledBundles(d.o.BackupDir)
	if err != nil || len(names) == 0 {
		b.shipDue = time.Time{}
		b.mu.Unlock()
		d.storeShipDue(context.Background())
		return "", false
	}
	b.shipping = names[len(names)-1]
	defer b.mu.Unlock()
	return b.shipping, true
}

// shipBundle ships a claimed bundle to every destination that doesn't
// already hold it, and releases the claim. A failure is tried again after
// backupRetry, with whatever bundle is then the newest; a bundle published
// meanwhile is owed at once.
func (d *daemon) shipBundle(ctx context.Context, name string) {
	b := &d.backups
	defer func() {
		b.mu.Lock()
		b.shipping = ""
		b.mu.Unlock()
	}()
	limit := b.shipStall
	if limit <= 0 {
		limit = shipStallLimit
	}
	dir := filepath.Join(d.o.BackupDir, name)
	failed := false
	results := []management.BackupDestination{}
	for _, t := range d.shipTargets() {
		subject := domain.ID(t.cfg.Name)
		err := t.err
		var files int
		var size int64
		held := false
		if err == nil {
			held, err = holdsBundle(ctx, t, dir, name, limit)
		}
		if err == nil && !held {
			files, size, err = putBundle(ctx, t, dir, name, limit)
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			failed = true
			d.report("backup_destination", subject, "ship_failed", fmt.Sprintf("bundle %s to %s: %v", name, t.cfg.Name, err))
			props := map[string]any{"destination": t.cfg.Name, "type": t.cfg.Type, "bundle": name, "outcome": "failed"}
			var partial *shipFailure
			if errors.As(err, &partial) {
				props["files_stored"], props["files"] = partial.stored, partial.total
			}
			d.capture(ctx, "backup.shipped", props)
			problem := "the destination can't be reached"
			if partial != nil {
				problem = fmt.Sprintf("%d of %d files stored", partial.stored, partial.total)
			}
			d.recordShip(t.cfg.Name, shipResult{bundle: name, problem: "bundle " + name + ": " + problem})
			results = append(results, management.BackupDestination{Name: t.cfg.Name, Problem: problem})
			continue
		}
		d.clear("backup_destination", subject)
		d.recordShip(t.cfg.Name, shipResult{bundle: name})
		results = append(results, management.BackupDestination{Name: t.cfg.Name, Landed: true})
		if !held {
			d.log.Info("backup shipped", "destination", t.cfg.Name, "bundle", name, "files", files, "bytes", size)
			d.capture(ctx, "backup.shipped", map[string]any{"destination": t.cfg.Name, "type": t.cfg.Type, "bundle": name, "outcome": "stored", "files": files, "bytes": size})
		}
	}
	now := d.now()
	newest := name
	if names, _, _ := scheduledBundles(d.o.BackupDir); len(names) > 0 {
		newest = names[len(names)-1]
	}
	b.mu.Lock()
	b.settle(name, results)
	if !failed {
		b.lostTaken = time.Time{}
	}
	switch {
	case newest != name:
		b.shipDue = now
	case failed:
		b.shipDue = now.Add(min(backupRetry, d.o.BackupInterval))
	default:
		b.shipDue = time.Time{}
	}
	b.shipTaken, _ = bundleTime(newest)
	b.mu.Unlock()
	// Not ctx: an upload that a shutdown cut short still records its retry.
	d.storeShipDue(context.WithoutCancel(ctx))
}

// offlineDestination starts the package that serves a named destination in
// the operator's config file.
func offlineDestination(configPath, name string) (extension.BackupDestination, extension.BackupTarget, func(), error) {
	settings, err := fileBackupSettings(configPath)
	if err != nil {
		return nil, extension.BackupTarget{}, nil, err
	}
	i := slices.IndexFunc(settings.Destinations, func(d config.BackupDestination) bool { return d.Name == name })
	if i < 0 {
		return nil, extension.BackupTarget{}, nil, fmt.Errorf("settings.backup.destinations in %s has no destination %q", configPath, name)
	}
	c := settings.Destinations[i]
	data, err := config.ReadFile(configPath)
	if err != nil {
		return nil, extension.BackupTarget{}, nil, err
	}
	reg := registry(map[string]extension.Executor{})
	pkgs := offlineExternal(&reg, configPath, "", data)
	for _, x := range pkgs.installed {
		if !slices.ContainsFunc(x.m.Provides.BackupDestinations, func(t protocol.BackupDestinationDecl) bool { return t.Type == c.Type }) {
			continue
		}
		r, err := x.remote()
		if err != nil {
			pkgs.close()
			return nil, extension.BackupTarget{}, nil, fmt.Errorf("starting the package for backup destination %s: %w", name, err)
		}
		v, ok := r.BackupDestination(c.Type)
		if !ok {
			break
		}
		return v, destinationTarget(c), pkgs.close, nil
	}
	pkgs.close()
	return nil, extension.BackupTarget{}, nil, fmt.Errorf("no installed or bundled package provides the backup destination type %q", c.Type)
}

// ListDestination names the complete bundles a destination holds.
func ListDestination(ctx context.Context, name string, o cli.RestoreOptions) (cli.DestinationBundles, error) {
	v, t, closePackages, err := offlineDestination(o.ConfigPath, name)
	if err != nil {
		return cli.DestinationBundles{}, err
	}
	defer closePackages()
	bundles, err := v.List(ctx, t)
	if err != nil {
		return cli.DestinationBundles{}, err
	}
	kept := make([]string, 0, len(bundles))
	for _, b := range bundles {
		if extension.ValidBackupBundle(b) {
			kept = append(kept, b)
		}
	}
	sort.Strings(kept)
	return cli.DestinationBundles{Destination: name, Bundles: kept}, nil
}

// FetchBundle downloads a bundle from a destination into an absent directory.
func FetchBundle(ctx context.Context, name, bundle, destination string, o cli.RestoreOptions) (cli.BackupInfo, error) {
	v, t, closePackages, err := offlineDestination(o.ConfigPath, name)
	if err != nil {
		return cli.BackupInfo{}, err
	}
	defer closePackages()
	return fetchBundle(ctx, v, t, bundle, destination, o)
}

// fetchBundle authenticates as it goes. Whoever can write to a destination
// can plant a bundle there, so a fetch needs a trust key or an explicit
// --accept-unsigned even where a local restore doesn't. The manifest and
// signature come first and are checked before any other file is fetched,
// and the whole bundle is verified before it is published at destination.
func fetchBundle(ctx context.Context, v extension.BackupDestination, t extension.BackupTarget, bundle, destination string, o cli.RestoreOptions) (cli.BackupInfo, error) {
	if !extension.ValidBackupBundle(bundle) {
		return cli.BackupInfo{}, fmt.Errorf("%q is not a bundle name", bundle)
	}
	trust, err := restoreTrust(o)
	if err != nil {
		return cli.BackupInfo{}, err
	}
	if len(trust.Keys) == 0 && !o.AcceptUnsigned {
		return cli.BackupInfo{}, fmt.Errorf("%w: a bundle from a destination needs a trust key (settings.backup.trust_keys or --trust-key), or --accept-unsigned to take it unauthenticated", backup.ErrNotAuthentic)
	}
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return cli.BackupInfo{}, err
		}
		return cli.BackupInfo{}, errors.New("backup: destination already exists")
	}
	parent := filepath.Dir(destination)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return cli.BackupInfo{}, err
	}
	scratch, err := localfs.NewScratch(parent, localfs.StageScratch)
	if err != nil {
		return cli.BackupInfo{}, err
	}
	defer scratch.Remove()
	stage := scratch.Path
	files, err := v.Files(ctx, t, bundle)
	if err != nil {
		return cli.BackupInfo{}, err
	}
	seen := make(map[string]bool, len(files))
	var first, rest []extension.BackupFile
	for _, f := range files {
		if !fetchablePath(f.Path) || f.Size < 0 || seen[f.Path] {
			return cli.BackupInfo{}, fmt.Errorf("backup: the destination lists an unexpected file %q", f.Path)
		}
		seen[f.Path] = true
		if f.Path == extension.BackupManifest || f.Path == "manifest.sig" {
			first = append(first, f)
		} else {
			rest = append(rest, f)
		}
	}
	if !seen[extension.BackupManifest] {
		return cli.BackupInfo{}, fmt.Errorf("backup: bundle %s is incomplete at the destination (no manifest)", bundle)
	}
	for _, f := range first {
		if err := fetchFile(ctx, v, t, bundle, f, stage); err != nil {
			return cli.BackupInfo{}, err
		}
	}
	if _, err := backup.Authenticate(stage, trust); err != nil {
		return cli.BackupInfo{}, err
	}
	for _, f := range rest {
		if err := fetchFile(ctx, v, t, bundle, f, stage); err != nil {
			return cli.BackupInfo{}, err
		}
	}
	// The manifest is authentic by now, so the parts it names are the ones to
	// bring back. They go beside the bundle, where a restore looks.
	shared, err := backup.SharedParts(stage)
	if err != nil {
		return cli.BackupInfo{}, err
	}
	for _, s := range shared {
		if err := fetchPart(ctx, v, t, s, parent); err != nil {
			return cli.BackupInfo{}, err
		}
	}
	// A destination stores files, not directories, so the artifact store's
	// empty directories are made again.
	store, err := artifacts.OpenBundle(filepath.Join(stage, "artifacts"))
	if err != nil {
		return cli.BackupInfo{}, err
	}
	if err := store.Close(); err != nil {
		return cli.BackupInfo{}, err
	}
	info, err := VerifyBundle(ctx, stage, o)
	if err != nil {
		return info, err
	}
	if err := scratch.Unmark(); err != nil {
		return info, err
	}
	if err := os.Rename(stage, destination); err != nil {
		return info, err
	}
	info.Path = destination
	return info, nil
}

// fetchPart brings one shared part into parent unless an intact copy is
// there. Its name is its digest, so the bytes are checked against it before it
// is published, and one the destination lacks fails the fetch.
func fetchPart(ctx context.Context, v extension.BackupDestination, t extension.BackupTarget, part backup.SharedPart, parent string) error {
	if backup.HoldsPart(ctx, parent, part.Name) {
		return nil
	}
	files, err := v.Files(ctx, t, part.Name)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(files, func(f extension.BackupFile) bool { return f.Path == part.File })
	if i < 0 || files[i].Size < 0 {
		return fmt.Errorf("backup: %s is missing at the destination, so this bundle can't be restored from it", part.Name)
	}
	scratch, err := localfs.NewScratch(parent, localfs.StageScratch)
	if err != nil {
		return err
	}
	defer scratch.Remove()
	if err := fetchFile(ctx, v, t, part.Name, files[i], scratch.Path); err != nil {
		return err
	}
	return backup.AdoptPart(ctx, parent, part.Name, scratch)
}

// fetchablePath is a path a bundle holds: its manifest, signature, database
// or a file of its artifact store.
func fetchablePath(p string) bool {
	if !extension.ValidBackupPath(p) {
		return false
	}
	switch p {
	case extension.BackupManifest, "manifest.sig", "conduit.db":
		return true
	}
	return strings.HasPrefix(p, "artifacts/")
}

// fetchFile copies one file, holding the destination to the size it stated.
func fetchFile(ctx context.Context, v extension.BackupDestination, t extension.BackupTarget, bundle string, f extension.BackupFile, stage string) (err error) {
	path := filepath.Join(stage, filepath.FromSlash(f.Path))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
	}()
	var offset int64
	for {
		chunk, eof, err := v.Read(ctx, t, bundle, f.Path, offset, protocol.MaxChunkBytes)
		if err != nil {
			return fmt.Errorf("fetching %s: %w", f.Path, err)
		}
		if int64(len(chunk)) > f.Size-offset {
			return fmt.Errorf("backup: %s is larger than the destination stated", f.Path)
		}
		if _, err := out.Write(chunk); err != nil {
			return err
		}
		offset += int64(len(chunk))
		if eof {
			break
		}
		if len(chunk) == 0 {
			return fmt.Errorf("backup: %s stopped before its end", f.Path)
		}
	}
	if offset != f.Size {
		return fmt.Errorf("backup: %s is %d bytes, not the %d the destination stated", f.Path, offset, f.Size)
	}
	return out.Sync()
}
