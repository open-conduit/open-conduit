package git

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// A site can go for good with the workspace on it: a machine made for one
// run is destroyed with the run's container. Reconcile then has nothing to
// remove there, and must not try for ever. It settles the lease on the
// site's own word (extension.ErrSiteGone), and reports what went that no
// remote had. To know that, it looks at the workspace when the host says
// the site is about to go (extension.ResourceOwnerStatus.SiteLeaving) and
// when it starts to retain one, and keeps what it saw on the lease. The host
// says so on every pass until the site has gone, which can take several, and
// a machine that is going stops answering: what was seen stands until a run
// goes on there (forgetLook), whatever a later look fails to see (#1613).

// siteCheck is what a workspace at a site held when it was looked at:
// nothing a remote lacks when Kept is empty.
type siteCheck struct {
	Kept     string `json:"kept,omitempty"`
	Dirty    int    `json:"dirty,omitempty"`
	Unpushed int    `json:"unpushed,omitempty"`
}

// siteScriptProbe does nothing: it only asks whether the site is there.
const siteScriptProbe = `:`

// maxCheckCause bounds why a look failed, as the lease keeps it.
const maxCheckCause = 200

// check looks at a lease's workspace at its site, within one lease's time
// in Reconcile. An error is the site's.
func (p *Provider) check(ctx context.Context, l *lease) error {
	ctx, cancel := p.boundReconcile(ctx)
	defer cancel()
	_, _, err := p.look(ctx, l)
	return err
}

// look reads a lease's workspace at its site, and keeps what it saw on the
// lease, or why it couldn't, for the caller to save. One that fails leaves
// what an earlier one saw.
func (p *Provider) look(ctx context.Context, l *lease) (extension.Site, siteInfo, error) {
	site, err := p.resolve(ctx, l.Site)
	var info siteInfo
	if err == nil {
		info, err = p.info(ctx, site, *l)
	}
	switch {
	case err == nil:
		// A workspace that isn't there holds nothing.
		l.Checked, l.CheckFailed = &siteCheck{Kept: l.keeps(info), Dirty: info.dirty, Unpushed: info.unpushed}, ""
	case !errors.Is(err, extension.ErrSiteGone):
		// Joined errors are a line each, and the first says only that the
		// site is unavailable.
		l.CheckFailed = extension.Clip(strings.ReplaceAll(redact(err.Error()), "\n", ": "), maxCheckCause)
	}
	return site, info, err
}

// forgetLook drops what was seen of a workspace a run goes on in: it says
// nothing of what that run does there.
func (l *lease) forgetLook() { l.Checked, l.CheckFailed = nil, "" }

// unsettled reports a lease whose workspace has never been seen since its
// run ended, at a site that is about to go, so the host may wait for another
// look before it lets the site go. One with nothing to keep needs no look.
func (p *Provider) unsettled(l *lease, report *extension.ResourceReport) error {
	if !l.ReadOnly {
		report.Unsettled = append(report.Unsettled, extension.ResourceUnsettled{Owner: l.Owner, Ref: l.Ref, Site: l.Site, Cause: l.CheckFailed})
	}
	return p.save(l)
}

// probe asks whether a lease's site is still there.
func (p *Provider) probe(ctx context.Context, l lease) error {
	ctx, cancel := p.boundReconcile(ctx)
	defer cancel()
	site, err := p.resolve(ctx, l.Site)
	if err != nil {
		return err
	}
	_, err = siteRun(ctx, site, siteTimeout, nil, siteScriptProbe)
	return err
}

// settleSite deals with what may have happened to a site lease's site
// before Reconcile decides about the lease itself: it looks at the
// workspace while the host says the site is leaving, asks afterwards
// whether it went, and settles the lease when it did. It reports whether
// the pass is done with the lease.
func (p *Provider) settleSite(ctx context.Context, l *lease, status extension.ResourceStatusFunc, report *extension.ResourceReport) (bool, error) {
	st, err := status(ctx, l.Owner)
	if l.State == stateCleanupFailed {
		if err != nil || !st.SiteLeaving {
			return false, nil
		}
		// Retried as a cleanup, which finds the site gone if it is: now,
		// while the site is about to go. One whose retention is over goes
		// whatever it holds, so nothing has to be seen of it.
		l.NextAttempt = time.Time{}
		if l.Checked == nil && !l.RetentionOver {
			if err := p.check(ctx, l); err != nil && !errors.Is(err, extension.ErrSiteGone) {
				report.Attention = append(report.Attention, extension.ResourceLeaseReport{Ref: l.Ref, Mode: l.Mode, State: l.State, Code: l.Code})
				return true, p.unsettled(l, report)
			}
		}
		return false, nil
	}
	if err != nil {
		if l.State == stateRetained {
			return false, nil // Its retention doesn't depend on its owner.
		}
		return false, err
	}
	goesOn := st.Known && !st.WorkDone && l.State != stateRetained
	if l.SiteGone {
		if goesOn {
			report.Active++
			return true, nil
		}
		report.Released++
		return true, p.drop(l.Ref)
	}
	switch {
	case st.SiteLeaving:
		l.Leaving, l.Attempts, l.NextAttempt = true, 0, time.Time{}
		err := p.check(ctx, l)
		if errors.Is(err, extension.ErrSiteGone) {
			return true, p.siteGone(l, goesOn, report)
		}
		if err == nil {
			return false, p.save(l)
		}
		// Nothing else could be done at a site that doesn't answer, so the
		// pass is over for a lease that would need it.
		over := l.State != stateRetained
		if over {
			report.Active++
		}
		if l.Checked != nil {
			return over, p.save(l) // Seen before the site stopped answering.
		}
		return over, p.unsettled(l, report)
	case l.Leaving && !p.o.Now().Before(l.NextAttempt):
		err := p.probe(ctx, *l)
		if errors.Is(err, extension.ErrSiteGone) {
			return true, p.siteGone(l, goesOn, report)
		}
		if err != nil {
			l.Attempts++
			l.NextAttempt = p.o.Now().Add(siteBackoff(l.Attempts)).UTC()
		} else {
			// The site outlived the container, as a standing remote does.
			l.Leaving, l.Attempts, l.NextAttempt = false, 0, time.Time{}
		}
		return false, p.save(l)
	}
	return false, nil
}

// retainChecked retains a finished owner's workspace under code, looking
// at one at a site first: it may be gone, and if it goes later Reconcile
// can say what went. A clone on the host that nothing will be saved from is
// retained as that instead, so it is known for all of its retention.
func (p *Provider) retainChecked(ctx context.Context, l *lease, code string, retain func(string) error, report *extension.ResourceReport) error {
	if l.Site != "" && l.Checked == nil {
		err := p.check(ctx, l)
		if errors.Is(err, extension.ErrSiteGone) {
			return p.siteGone(l, false, report)
		}
		if err != nil {
			l.Leaving = true // Asked again until it answers.
		}
	}
	if l.Site == "" && isClone(*l) && !l.ReadOnly {
		// One that can't be told now is checked again before it is removed.
		if why, err := notOwn(l.Path); err == nil && why != "" {
			return p.retainUnsavable(l, &unsavableError{keptNotOwn, why}, retain)
		}
	}
	return retain(code)
}

// siteGone settles a lease whose site is gone, reporting what went with it
// unless the workspace was seen to hold nothing a remote lacks. The lease
// is dropped, unless its Work goes on: then it stays, marked, so the
// Work's next attempt finds the workspace it had and is told it was lost.
func (p *Provider) siteGone(l *lease, goesOn bool, report *extension.ResourceReport) error {
	site := l.Site
	var err error
	if goesOn {
		l.SiteGone, l.Leaving = true, false
		err = p.save(l)
	} else {
		err = p.drop(l.Ref)
	}
	if err != nil {
		return err // Nothing is reported, so the next pass does it.
	}
	if goesOn {
		report.Active++
	} else {
		report.Removed++
	}
	if !slices.Contains(report.Gone, site) {
		report.Gone = append(report.Gone, site)
	}
	if reason, summary := l.lost(); reason != "" {
		report.Lost = append(report.Lost, extension.ResourceLoss{Owner: l.Owner, Ref: l.Ref, Mode: l.Mode, Site: site, Reason: reason, Summary: summary})
	}
	return nil
}

// lost is why the workspace of a lease whose site went mattered, and a
// line saying so; "" when it held nothing a remote lacks, or nothing in it was
// work to keep.
func (l *lease) lost() (reason, summary string) {
	if l.ReadOnly {
		return "", ""
	}
	where := fmt.Sprintf("branch %s went with the machine at %s", l.Branch, l.Site)
	c := l.Checked
	switch {
	case c == nil:
		why := l.CheckFailed
		if why == "" {
			// No look failed: the first one found the machine gone.
			why = "the machine had already gone when the clone was first looked at"
		}
		return extension.LossUnchecked, "the clone on " + where + " before it could be checked (" + why + "): anything not pushed is lost"
	case c.Kept == "":
		return "", ""
	case c.Kept == keptUnreadable:
		return extension.LossUnreadable, "the clone on " + where + " and git couldn't read it: anything not pushed is lost"
	}
	var what []string
	if c.Dirty > 0 {
		what = append(what, count(c.Dirty, "uncommitted path"))
	}
	if c.Unpushed > 0 {
		what = append(what, count(c.Unpushed, "unpushed commit"))
	}
	reason = extension.LossUnpushed
	if c.Kept == keptUncommitted {
		reason = extension.LossUncommitted
	}
	return reason, "lost " + strings.Join(what, " and ") + ": the clone on " + where
}

func count(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

// forgetSites leaves in the report's Gone only the sites no lease is still
// to be settled at, so the host keeps answering for the rest.
func (p *Provider) forgetSites(report *extension.ResourceReport) error {
	if len(report.Gone) == 0 {
		return nil
	}
	all, err := p.leases()
	if err != nil {
		report.Gone = nil
		return err
	}
	report.Gone = slices.DeleteFunc(report.Gone, func(site string) bool {
		return slices.ContainsFunc(all, func(l lease) bool { return l.Site == site && !l.SiteGone })
	})
	return nil
}

// askedOnce is status for one owner, asked of the host once.
func askedOnce(status extension.ResourceStatusFunc) extension.ResourceStatusFunc {
	var st extension.ResourceOwnerStatus
	var err error
	asked := false
	return func(ctx context.Context, o extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
		if !asked {
			st, err = status(ctx, o)
			asked = true
		}
		return st, err
	}
}
