package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// Spare reasons and the reasons a sweep keeps a spare workspace.
const (
	spareFinished = "finished_work"
	spareUnknown  = "owner_unknown"
	spareOrphaned = "orphaned"

	keptUncommitted = "uncommitted"
	keptUnpushed    = "unpushed"
	keptInUse       = "in_use"
	keptUnreadable  = "unreadable"
	keptFailed      = "remove_failed"
	keptSetAside    = "set_aside"
	// keptNotOwn is a clone that is no longer a repository of its own
	// (notOwn), so its commits can't be told from another's or saved.
	keptNotOwn = "not_own_repository"
)

// spareIdle is how long a workspace no lease or record holds is left before
// the sweep takes it, so one made by hand isn't taken from under whoever made
// it.
const spareIdle = 24 * time.Hour

// Sweep removes spare workspaces that Reconcile's owner-driven release does
// not reach: those of finished Work that
// are still kept (a failed or cancelled Work's, inside its retention), those
// whose owner no record holds, and directories under the provider's root no
// lease holds at all. The last two must have been idle for a day. It never
// removes a workspace with uncommitted changes (copied files aside), with
// commits no remote has, that git can't read, that is a clone but no longer a
// repository of its own, or that a running process uses; those are reported
// as kept. A clone's commits count on every branch it
// has. Shared leases (the main checkout) are never touched.
func (p *Provider) Sweep(ctx context.Context, status extension.ResourceStatusFunc) (extension.ResourceSweepReport, error) {
	var report extension.ResourceSweepReport
	all, err := p.leases()
	if err != nil {
		return report, err
	}
	var errs []error
	held := map[string]bool{}
	for _, l := range all {
		held[l.Ref] = true
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		if err := p.sweepLease(ctx, l.Ref, status, &report); err != nil {
			errs = append(errs, err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(p.o.StateDir, "workspaces"))
	if err != nil {
		return report, errors.Join(append(errs, err)...)
	}
	for _, e := range entries {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		if e.IsDir() && refName.MatchString(e.Name()) && !held[e.Name()] {
			if err := p.sweepOrphan(ctx, e.Name(), &report); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return report, errors.Join(errs...)
}

// keptAtSite is a workspace at a remote site, which a move of this host
// doesn't carry and this report doesn't inspect.
const keptAtSite = "at_site"

// Unsaved lists the workspaces holding work that exists only there, for a
// move of this host. It changes nothing. A shared lease is the operator's own
// checkout, which isn't this provider's to report.
func (p *Provider) Unsaved(ctx context.Context) ([]extension.ResourceUnsaved, error) {
	all, err := p.leases()
	if err != nil {
		return nil, err
	}
	var out []extension.ResourceUnsaved
	for _, l := range all {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		// What was being made or removed holds nothing that isn't elsewhere.
		// A run that only reads leaves nothing to save.
		if l.Mode == extension.ResourceShared || l.Partial != "" || l.ReadOnly {
			continue
		}
		item := extension.ResourceUnsaved{Ref: l.Ref, Mode: l.Mode, Path: l.Path, Site: l.Site}
		if l.Site != "" {
			item.Kept = keptAtSite
			out = append(out, item)
			continue
		}
		if has, err := present(l.Path); err != nil {
			return out, err
		} else if !has {
			continue
		}
		// A process in it doesn't make its work unsaved: the drain report
		// covers what is still running.
		if item.Kept = p.keep(ctx, l.Path, l.Copy, nil); item.Kept != "" && item.Kept != keptInUse {
			out = append(out, item)
		}
	}
	aside, err := p.setAsides()
	if err != nil {
		return out, err
	}
	for _, a := range aside {
		out = append(out, extension.ResourceUnsaved{Ref: a.ref, Mode: a.mode, Path: a.path, Kept: keptSetAside})
	}
	return out, nil
}

func (p *Provider) sweepLease(ctx context.Context, ref string, status extension.ResourceStatusFunc, report *extension.ResourceSweepReport) error {
	defer p.lock(ref)()
	l, ok, err := p.load(ref)
	if err != nil || !ok {
		return err
	}
	// Leases no run was given yet and those of a cleanup that failed or was
	// cut off are Reconcile's; shared checkouts are never removed.
	if l.Mode == extension.ResourceShared || l.State == stateAcquiring || l.State == statePreparing || l.State == stateCleanupFailed || l.Partial != "" || !p.owned(l.Path) || !exists(l.Path) {
		return nil
	}
	st, err := status(ctx, l.Owner)
	if err != nil {
		return err
	}
	var spare string
	switch {
	case !st.Known:
		if !p.idle(l.Path) {
			return nil
		}
		spare = spareUnknown
	case st.WorkDone && (perWork(l.Mode) || st.ExecutionDone):
		spare = spareFinished
	default:
		return nil
	}
	item := extension.ResourceSpare{Ref: l.Ref, Mode: l.Mode, Spare: spare}
	if item.Kept = p.keepLease(ctx, l, st.Mounts); item.Kept != "" {
		report.Kept = append(report.Kept, item)
		return nil
	}
	if err := p.removeWorkspace(ctx, &l, true); err != nil {
		l.State, l.Code = stateCleanupFailed, "cleanup_failed"
		l.Attempts++
		item.Kept = keptFailed
		report.Kept = append(report.Kept, item)
		return errors.Join(err, p.save(&l))
	}
	report.Removed = append(report.Removed, item)
	return p.drop(l.Ref)
}

// sweepOrphan removes a workspace directory no lease holds (its lease was
// lost, or it was made by hand) once it has been idle for a day.
func (p *Provider) sweepOrphan(ctx context.Context, ref string, report *extension.ResourceSweepReport) error {
	defer p.lock(ref)()
	path := filepath.Join(p.o.StateDir, "workspaces", ref)
	// A lease written since the listing, or one that can't be read, holds it.
	if held, err := present(p.leasePath(ref)); err != nil || held {
		return err
	}
	if !exists(path) || !p.idle(path) {
		return nil
	}
	mode, _, _ := strings.Cut(ref, "-")
	item := extension.ResourceSpare{Ref: ref, Mode: mode, Spare: spareOrphaned}
	// A clone stands alone and needs no checkout to be removed; a worktree
	// git can't tie to its checkout is unreadable.
	var checkout string
	if mode != ModeClone {
		checkout = p.checkoutOf(ctx, path)
	}
	if mode != ModeClone && checkout == "" {
		item.Kept = keptUnreadable
	} else {
		item.Kept = p.keep(ctx, path, nil, nil)
	}
	if item.Kept != "" {
		report.Kept = append(report.Kept, item)
		return nil
	}
	if err := p.removeWorkspace(ctx, &lease{Ref: ref, Mode: mode, Path: path, Checkout: checkout}, true); err != nil {
		item.Kept = keptFailed
		report.Kept = append(report.Kept, item)
		return err
	}
	report.Removed = append(report.Removed, item)
	return nil
}

// keep says why a spare workspace must stay, or "" when it can go: it has
// uncommitted changes (files the provider copied in aside), commits no
// remote has, git can't read it, it is a clone but no longer a repository of
// its own, or a process runs from it (one of the host's own, or one the
// owner's status says mounts it, a container's).
func (p *Provider) keep(ctx context.Context, path string, copied, mounts []string) string {
	if p.inClone(path) {
		if why, err := notOwn(path); err != nil {
			return keptUnreadable
		} else if why != "" {
			return keptNotOwn
		}
	}
	if _, err := p.toplevel(ctx, path); err != nil {
		return keptUnreadable
	}
	args := []string{"status", "--porcelain", "--", "."}
	for _, name := range copied {
		args = append(args, ":(exclude,literal)"+name)
	}
	out, err := p.git(ctx, path, args...)
	switch {
	case err != nil:
		return keptUnreadable
	case out != "":
		return keptUncommitted
	}
	// Commits that no remote-tracking branch has (with no remote at all, every
	// commit counts, so nothing is lost): on HEAD, and on any branch of a
	// clone, which go with it. A worktree's other branches are the checkout's.
	revs := []string{"HEAD", "--not", "--remotes"}
	if p.inClone(path) {
		revs = append([]string{"--branches"}, revs...)
	}
	if n, err := p.countCommits(ctx, path, revs...); err != nil {
		return keptUnreadable
	} else if n > 0 {
		return keptUnpushed
	}
	if inUse(path) || mounted(path, mounts) {
		return keptInUse
	}
	return ""
}

// keepLease is keep for a lease's workspace: one whose runs only read stays
// only while a process uses it (lease.ReadOnly).
func (p *Provider) keepLease(ctx context.Context, l lease, mounts []string) string {
	if !l.ReadOnly {
		return p.keep(ctx, l.Path, l.Copy, mounts)
	}
	if inUse(l.Path) || mounted(l.Path, mounts) {
		return keptInUse
	}
	return ""
}

// mounted reports whether path is beneath one of mounts or holds one.
func mounted(path string, mounts []string) bool {
	for _, m := range mounts {
		if extension.Within(path, []string{m}) || extension.Within(m, []string{path}) {
			return true
		}
	}
	return false
}

// idle is a workspace whose directory has not changed for spareIdle.
func (p *Provider) idle(path string) bool {
	info, err := os.Stat(path)
	return err == nil && p.o.Now().Sub(info.ModTime()) >= spareIdle
}

// checkoutOf is the main checkout a workspace belongs to, from its git
// common directory, or "" when git can't say.
func (p *Provider) checkoutOf(ctx context.Context, path string) string {
	common, err := p.git(ctx, path, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || filepath.Base(common) != ".git" {
		return ""
	}
	checkout := filepath.Dir(common)
	if real, err := filepath.EvalSymlinks(checkout); err == nil {
		checkout = real
	}
	if checkout == path || !exists(checkout) {
		return ""
	}
	return checkout
}

var _ extension.ResourceSweeper = (*Provider)(nil)
