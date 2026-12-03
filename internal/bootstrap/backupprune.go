package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/backup"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/protocol"
)

// Pruning a destination. A shipped bundle names the shared parts stored
// beside it (archive segments, artifact objects) rather than holding them,
// and a part already there isn't shipped again, so one part stands behind
// every bundle that names it. Only the host reads which parts a bundle
// names, so only it can say which may go: a prune keeps the newest
// scheduled bundles the operator asks for, removes the rest manifest first
// (so a bundle is never listed whole while its files go), and then removes
// every part no remaining bundle names. The destination only lists and
// deletes (extension.BackupPruner).
//
// A daemon may be shipping to the destination while it runs. A shipment
// puts a bundle's parts before its manifest, so what it has put so far is
// named by no complete bundle yet; a bundle cut short and a part no bundle
// names are removed only once nothing has been stored under them for
// pruneGrace, which leaves a shipment in flight alone.

// pruneGrace is how long a bundle cut short, or a part no bundle names, must
// have gone unwritten before a prune removes it.
const pruneGrace = 24 * time.Hour

// PruneDestination prunes a configured destination to the bundles kept.
func PruneDestination(ctx context.Context, name string, o cli.PruneOptions) (cli.DestinationPrune, error) {
	if o.Keep < 1 {
		return cli.DestinationPrune{}, errors.New("backup prune keeps at least the newest bundle (--keep 1 or more)")
	}
	v, t, closePackages, err := offlineDestination(o.ConfigPath, name)
	if err != nil {
		return cli.DestinationPrune{}, err
	}
	defer closePackages()
	p, ok := v.(extension.BackupPruner)
	if !ok {
		return cli.DestinationPrune{}, fmt.Errorf("the package serving backup destination %s doesn't prune: its type isn't declared with prune", name)
	}
	out, err := pruneDestination(ctx, v, p, t, o, time.Now(), pruneGrace)
	out.Destination = name
	return out, err
}

// pruneDestination keeps the newest o.Keep scheduled bundles, and any made
// within o.KeepWithin of now, and every complete bundle that isn't a
// scheduled one (not the host's to judge). It reads every kept bundle's
// manifest before deleting anything: one it can't read might need any part,
// so the prune stops there.
func pruneDestination(ctx context.Context, d extension.BackupDestination, p extension.BackupPruner, t extension.BackupTarget, o cli.PruneOptions, now time.Time, grace time.Duration) (cli.DestinationPrune, error) {
	out := cli.DestinationPrune{Kept: []string{}, Removed: []string{}}
	complete, err := completeBundles(ctx, d, t)
	if err != nil {
		return out, err
	}
	type dated struct {
		name string
		at   time.Time
	}
	var scheduled []dated
	for name := range complete {
		if at, ok := scheduledStamp(name); ok {
			scheduled = append(scheduled, dated{name, at})
		}
	}
	sort.Slice(scheduled, func(a, b int) bool { return scheduled[a].at.Before(scheduled[b].at) })
	// A prune runs once, offline: these are ages it compares against, not a
	// pace the daemon keeps.
	keepAfter, settled := now.Add(-o.KeepWithin), now.Add(-grace)
	var drop []string
	for i, b := range scheduled {
		newest := i >= len(scheduled)-o.Keep
		recent := o.KeepWithin > 0 && b.at.After(keepAfter)
		if !newest && !recent {
			drop = append(drop, b.name)
		}
	}
	needed := map[string]bool{}
	read := map[string]bool{}
	// needs reads the manifest of every complete bundle not being dropped
	// and not read yet.
	needs := func(complete map[string]bool) error {
		for name := range complete {
			if read[name] || slices.Contains(drop, name) {
				continue
			}
			parts, err := destinationParts(ctx, d, t, name)
			if err != nil {
				return fmt.Errorf("reading bundle %s, which is kept: %w; nothing it might need is removed", name, err)
			}
			read[name] = true
			for _, s := range parts {
				needed[s.Name] = true
			}
		}
		return nil
	}
	if err := needs(complete); err != nil {
		return out, err
	}
	for name := range read {
		out.Kept = append(out.Kept, name)
	}
	sort.Strings(out.Kept)
	for _, name := range drop {
		if err := deleteBundle(ctx, d, p, t, name); err != nil {
			return out, fmt.Errorf("removing bundle %s: %w", name, err)
		}
		out.Removed = append(out.Removed, name)
	}
	// A shipment may have completed a bundle meanwhile; what it names stays.
	complete, err = completeBundles(ctx, d, t)
	if err != nil {
		return out, err
	}
	if err := needs(complete); err != nil {
		return out, err
	}
	stored, err := p.Stored(ctx, t)
	if err != nil {
		return out, err
	}
	sort.Slice(stored, func(a, b int) bool { return stored[a].Name < stored[b].Name })
	for _, s := range stored {
		_, isBundle := scheduledStamp(s.Name)
		part := backup.IsSharedPart(s.Name)
		switch {
		case complete[s.Name] || needed[s.Name] || slices.Contains(out.Removed, s.Name):
			continue
		case !part && !isBundle:
			// Not something the host puts there.
			continue
		case s.Modified.IsZero() || s.Modified.After(settled):
			out.Recent++
			continue
		}
		if err := deleteBundle(ctx, d, p, t, s.Name); err != nil {
			return out, fmt.Errorf("removing %s: %w", s.Name, err)
		}
		if part {
			out.Parts++
		} else {
			out.Removed = append(out.Removed, s.Name)
		}
	}
	return out, nil
}

// completeBundles are the names a destination lists as complete.
func completeBundles(ctx context.Context, d extension.BackupDestination, t extension.BackupTarget) (map[string]bool, error) {
	names, err := d.List(ctx, t)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(names))
	for _, n := range names {
		if extension.ValidBackupBundle(n) {
			out[n] = true
		}
	}
	return out, nil
}

// scheduledStamp is when a scheduled bundle's name says it was made.
func scheduledStamp(name string) (time.Time, bool) {
	stamp, ok := strings.CutPrefix(name, bundlePrefix)
	if !ok {
		return time.Time{}, false
	}
	at, err := time.Parse(bundleLayout, stamp)
	return at, err == nil
}

// destinationParts are the shared parts a stored bundle's manifest names.
func destinationParts(ctx context.Context, d extension.BackupDestination, t extension.BackupTarget, bundle string) ([]backup.SharedPart, error) {
	var raw []byte
	for {
		chunk, eof, err := d.Read(ctx, t, bundle, extension.BackupManifest, int64(len(raw)), protocol.MaxChunkBytes)
		if err != nil {
			return nil, err
		}
		raw = append(raw, chunk...)
		if len(raw) > backup.MaxManifest {
			return nil, errors.New("the manifest is too large")
		}
		if eof {
			break
		}
		if len(chunk) == 0 {
			return nil, errors.New("the manifest stopped before its end")
		}
	}
	_, parts, err := backup.ManifestParts(raw)
	return parts, err
}

// deleteBundle removes a stored name's files, its manifest first, so a
// bundle stops being listed before anything it needs goes.
func deleteBundle(ctx context.Context, d extension.BackupDestination, p extension.BackupPruner, t extension.BackupTarget, name string) error {
	files, err := d.Files(ctx, t, name)
	if err != nil {
		return err
	}
	rank := func(path string) int {
		switch path {
		case extension.BackupManifest:
			return 0
		case "manifest.sig":
			return 1
		}
		return 2
	}
	sort.SliceStable(files, func(a, b int) bool { return rank(files[a].Path) < rank(files[b].Path) })
	for _, f := range files {
		if !extension.ValidBackupPath(f.Path) {
			return fmt.Errorf("the destination lists an unexpected file %q", f.Path)
		}
		if err := p.Delete(ctx, t, name, f.Path); err != nil {
			return fmt.Errorf("%s/%s: %w", name, f.Path, err)
		}
	}
	return nil
}
