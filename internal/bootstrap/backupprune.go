package bootstrap

import (
	"bytes"
	"context"
	"crypto/sha256"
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
// every part no kept bundle names. The destination only lists and deletes
// (extension.BackupPruner).
//
// Whoever can write to a destination can put a bundle there, and the prune
// may run with an identity that can delete what that writer can't. So, as
// for a fetch, a bundle counts only once its manifest passes the operator's
// trust keys (or, with --accept-unsigned, carries no signature): only such
// a bundle is kept, dated (by its manifest, not its name) and has its parts
// protected. One that fails is left where it is and reported, and protects
// nothing, since a fetch would refuse it too.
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
	trust, err := restoreTrust(cli.RestoreOptions{ConfigPath: o.ConfigPath, TrustKeys: o.TrustKeys, AcceptUnsigned: o.AcceptUnsigned})
	if err != nil {
		return cli.DestinationPrune{}, err
	}
	if len(trust.Keys) == 0 && !o.AcceptUnsigned {
		return cli.DestinationPrune{}, fmt.Errorf("%w: a prune decides what to delete from the bundles at the destination, so it needs a trust key (settings.backup.trust_keys or --trust-key), or --accept-unsigned to take them unauthenticated", backup.ErrNotAuthentic)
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
	out, err := pruneDestination(ctx, v, p, t, trust, o, time.Now(), pruneGrace)
	out.Destination = name
	return out, err
}

// trustedBundle is a complete bundle whose manifest passed the trust check,
// and its manifest's digest.
type trustedBundle struct {
	name    string
	digest  [sha256.Size]byte
	created time.Time
	parts   []backup.SharedPart
}

// bundleGroup is the names holding one manifest. A signature covers a
// manifest's bytes, not the name it is stored under, so whoever can write to
// the destination can copy a genuine manifest under more names; the prune
// counts a manifest once and keeps or removes all its names together, so a
// copy can add names but never displace another bundle.
type bundleGroup struct {
	names     []string
	created   time.Time
	digest    [sha256.Size]byte
	scheduled bool
}

// pruneDestination keeps the newest o.Keep trusted scheduled bundles, and any
// made within o.KeepWithin of now, and every trusted complete bundle that
// isn't a scheduled one (not the host's to judge). It checks every complete
// bundle before deleting anything. A manifest that passes the trust check but
// can't be read might need any part, so the prune stops there.
func pruneDestination(ctx context.Context, d extension.BackupDestination, p extension.BackupPruner, t extension.BackupTarget, trust backup.Trust, o cli.PruneOptions, now time.Time, grace time.Duration) (cli.DestinationPrune, error) {
	out := cli.DestinationPrune{Kept: []string{}, Removed: []string{}}
	checked := map[string]bool{}
	var trusted []trustedBundle
	// check authenticates each complete bundle not checked yet.
	check := func(complete map[string]bool) error {
		names := make([]string, 0, len(complete))
		for name := range complete {
			if !checked[name] {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		for _, name := range names {
			checked[name] = true
			b, problem, err := trustBundle(ctx, d, t, trust, name, now)
			switch {
			case err != nil:
				return fmt.Errorf("reading bundle %s: %w; nothing it might need is removed", name, err)
			case problem != "":
				out.Untrusted = append(out.Untrusted, name+": "+problem)
			default:
				trusted = append(trusted, b)
			}
		}
		return nil
	}
	complete, err := completeBundles(ctx, d, t)
	if err != nil {
		return out, err
	}
	if err := check(complete); err != nil {
		return out, err
	}
	groups := map[[sha256.Size]byte]*bundleGroup{}
	for _, b := range trusted {
		g := groups[b.digest]
		if g == nil {
			g = &bundleGroup{created: b.created, digest: b.digest, scheduled: true}
			groups[b.digest] = g
		}
		g.names = append(g.names, b.name)
		if _, ok := scheduledStamp(b.name); !ok {
			// Not the host's to judge, nor any name sharing its manifest.
			g.scheduled = false
		}
	}
	var scheduled []*bundleGroup
	for _, g := range groups {
		if g.scheduled {
			scheduled = append(scheduled, g)
		}
	}
	sort.Slice(scheduled, func(a, b int) bool {
		if !scheduled[a].created.Equal(scheduled[b].created) {
			return scheduled[a].created.Before(scheduled[b].created)
		}
		return bytes.Compare(scheduled[a].digest[:], scheduled[b].digest[:]) < 0
	})
	// A prune runs once, offline: these are ages it compares against, not a
	// pace the daemon keeps.
	keepAfter, settled := now.Add(-o.KeepWithin), now.Add(-grace)
	drop := map[string]bool{}
	var dropped []string
	for i, g := range scheduled {
		newest := i >= len(scheduled)-o.Keep
		recent := o.KeepWithin > 0 && g.created.After(keepAfter)
		if !newest && !recent {
			for _, name := range g.names {
				drop[name] = true
				dropped = append(dropped, name)
			}
		}
	}
	sort.Strings(dropped)
	for _, b := range trusted {
		if !drop[b.name] {
			out.Kept = append(out.Kept, b.name)
		}
	}
	sort.Strings(out.Kept)
	for _, name := range dropped {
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
	if err := check(complete); err != nil {
		return out, err
	}
	needed := map[string]bool{}
	for _, b := range trusted {
		if drop[b.name] {
			continue
		}
		for _, s := range b.parts {
			needed[s.Name] = true
		}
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
		case complete[s.Name] || needed[s.Name] || drop[s.Name]:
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

// trustBundle authenticates a complete bundle's manifest against trust: the
// bundle as the prune may count it, or why it can't. A file the destination
// fails to give back is an error, which stops the prune; a manifest that
// passes the trust check but can't be read is too. A manifest dated after
// latest (the prune's start) doesn't count.
func trustBundle(ctx context.Context, d extension.BackupDestination, t extension.BackupTarget, trust backup.Trust, name string, latest time.Time) (trustedBundle, string, error) {
	files, err := d.Files(ctx, t, name)
	if err != nil {
		return trustedBundle{}, "", err
	}
	// A manifest has no largest size, so the destination is held to the one
	// it states.
	i := slices.IndexFunc(files, func(f extension.BackupFile) bool { return f.Path == extension.BackupManifest })
	if i < 0 {
		return trustedBundle{}, "", fmt.Errorf("%s is missing", extension.BackupManifest)
	}
	manifest, err := destinationFile(ctx, d, t, name, extension.BackupManifest, files[i].Size)
	if err != nil {
		return trustedBundle{}, "", err
	}
	var signature []byte
	if slices.ContainsFunc(files, func(f extension.BackupFile) bool { return f.Path == backup.SignatureFile }) {
		if signature, err = destinationFile(ctx, d, t, name, backup.SignatureFile, 64<<10); err != nil {
			return trustedBundle{}, "", err
		}
	}
	_, created, parts, err := backup.AuthenticateManifest(manifest, signature, trust)
	switch {
	case errors.Is(err, backup.ErrNotAuthentic):
		return trustedBundle{}, err.Error(), nil
	case err != nil:
		return trustedBundle{}, "", err
	case created.After(latest):
		return trustedBundle{}, "its manifest is dated in the future", nil
	}
	return trustedBundle{name: name, digest: sha256.Sum256(manifest), created: created, parts: parts}, "", nil
}

// destinationFile reads a whole stored file of at most limit bytes.
func destinationFile(ctx context.Context, d extension.BackupDestination, t extension.BackupTarget, bundle, path string, limit int64) ([]byte, error) {
	var raw []byte
	for {
		chunk, eof, err := d.Read(ctx, t, bundle, path, int64(len(raw)), protocol.MaxChunkBytes)
		if err != nil {
			return nil, err
		}
		raw = append(raw, chunk...)
		if int64(len(raw)) > limit {
			return nil, fmt.Errorf("%s is over %d bytes, the most it should be", path, limit)
		}
		if eof {
			return raw, nil
		}
		if len(chunk) == 0 {
			return nil, fmt.Errorf("%s stopped before its end", path)
		}
	}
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
