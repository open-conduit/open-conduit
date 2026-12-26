package conformance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// ResourceSiteFixture is a resource provider that makes resources at sites
// (extension.ResourceSiteUser) to check, with a config it makes one from at
// Site and the means to leave work in one that exists nowhere else.
type ResourceSiteFixture struct {
	Provider interface {
		extension.ResourceProvider
		extension.ResourceSiteUser
	}
	Config  domain.Payload
	Request extension.ResourceRequest
	// Site runs commands where the resource is made. The check answers for
	// it once it is to be gone.
	Site extension.Site
	// Unsaved leaves work in an acquired resource that is only there.
	Unsaved func(extension.Resource) error
	// Kept says whether the provider kept that work somewhere that outlives
	// the site, nil for a provider that never does. It must then not report
	// it lost, and otherwise must.
	Kept func(extension.ResourceOwner) bool
}

// mortalSite is a site that can go for good, and not answer before it does.
type mortalSite struct {
	extension.Site
	gone, down atomic.Bool
}

func (s *mortalSite) Run(ctx context.Context, cmd extension.SiteCommand) (extension.SiteResult, error) {
	if s.gone.Load() {
		return extension.SiteResult{}, extension.ErrSiteGone
	}
	if s.down.Load() {
		return extension.SiteResult{}, extension.ErrSiteUnavailable
	}
	return s.Site.Run(ctx, cmd)
}

// CheckResourceSiteGone checks what a provider does about a site that goes
// for good with its resource on it, as a machine made for one run does with
// the run's container. Whether the machine went after the provider was told
// it was leaving (extension.ResourceOwnerStatus.SiteLeaving) or before the
// provider heard anything, the lease settles: a pass doesn't fail, nothing
// is left needing attention (so doctor is quiet) and the next pass has
// nothing to do. Work that was only there is kept or reported lost, once,
// against its owner, and a resource that was seen to hold none isn't. The
// site is reported gone, so the host can forget it.
//
// A leaving site may not answer. A provider that has seen nothing of its
// resource there says so on each such pass (ResourceReport.Unsettled), so
// the host asks again before the machine goes; one that saw it on an earlier
// pass doesn't, and what it saw then stands.
func CheckResourceSiteGone(f ResourceSiteFixture) error {
	type step struct {
		status extension.ResourceOwnerStatus
		gone   bool // the site goes before this pass
		down   bool // the site doesn't answer during it
		unseen bool // so the resource has to be reported unsettled
	}
	running := extension.ResourceOwnerStatus{Known: true}
	leaving := extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, ExecutionSucceeded: true, SiteLeaving: true}
	idle := extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, ExecutionSucceeded: true}
	succeeded := extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, ExecutionSucceeded: true, WorkDone: true, WorkSucceeded: true}
	failed := extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, WorkDone: true}
	failedLeaving := failed
	failedLeaving.SiteLeaving = true
	for _, c := range []struct {
		name    string
		unsaved bool
		silent  bool // the provider could see there was nothing to lose
		steps   []step
	}{
		{"nothing unsaved, and the machine goes between turns", false, true, []step{{status: running}, {status: leaving}, {status: idle, gone: true}, {status: succeeded, gone: true}}},
		{"unsaved work, and the machine goes between turns", true, false, []step{{status: running}, {status: leaving}, {status: idle, gone: true}, {status: succeeded, gone: true}}},
		{"unsaved work in a failed run's machine", true, false, []step{{status: running}, {status: failedLeaving}, {status: failed, gone: true}}},
		{"unsaved work in a completed run's machine, gone unannounced", true, false, []step{{status: running}, {status: succeeded, gone: true}}},
		{"unsaved work in a failed run's machine, gone unannounced", true, false, []step{{status: running}, {status: failed, gone: true}}},
		{"nothing unsaved, in a machine that answers the second look", false, true, []step{{status: running}, {status: leaving, down: true, unseen: true}, {status: leaving}, {status: idle, gone: true}, {status: succeeded, gone: true}}},
		{"nothing unsaved, in a machine that stops answering as it goes", false, true, []step{{status: running}, {status: leaving}, {status: leaving, down: true}, {status: idle, gone: true}, {status: succeeded, gone: true}}},
		{"nothing unsaved, in a failed run's machine that stops answering as it goes", false, true, []step{{status: running}, {status: failedLeaving}, {status: failedLeaving, down: true}, {status: failed, gone: true}}},
		{"unsaved work in a machine that stops answering as it goes", true, false, []step{{status: running}, {status: leaving}, {status: leaving, down: true}, {status: idle, gone: true}, {status: succeeded, gone: true}}},
		{"unsaved work in a machine that never answers", true, false, []step{{status: running}, {status: leaving, down: true, unseen: true}, {status: leaving, down: true, unseen: true}, {status: idle, gone: true}, {status: succeeded, gone: true}}},
	} {
		if err := func() error {
			ctx := context.Background()
			site := &mortalSite{Site: f.Site}
			f.Provider.UseSites(func(_ context.Context, id string) (extension.Site, error) {
				if id != site.ID() {
					return nil, extension.ErrSiteUnavailable
				}
				return site, nil
			})
			sum := domain.ID(fmt.Sprintf("%x", c.name))
			owner := extension.ResourceOwner{ScopeID: "conformance-scope", WorkID: "work-" + sum, ExecutionID: "execution-" + sum}
			res, err := extension.BindResourcesAt(f.Provider, owner, f.Config, nil, site).Acquire(ctx, f.Request)
			if err != nil {
				return fmt.Errorf("acquire: %v", err)
			}
			if res.Site != site.ID() {
				return fmt.Errorf("the resource was made at %q, not at the site %q", res.Site, site.ID())
			}
			if c.unsaved {
				if err := f.Unsaved(res); err != nil {
					return fmt.Errorf("leaving unsaved work: %v", err)
				}
			}
			var lost []extension.ResourceLoss
			var gone []string
			pass := func(st extension.ResourceOwnerStatus) (extension.ResourceReport, error) {
				report, err := f.Provider.Reconcile(ctx, func(_ context.Context, o extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
					if o != owner {
						return extension.ResourceOwnerStatus{}, fmt.Errorf("asked about %+v, which has no lease", o)
					}
					return st, nil
				})
				lost, gone = append(lost, report.Lost...), append(gone, report.Gone...)
				return report, err
			}
			for i, s := range c.steps {
				site.gone.Store(s.gone)
				site.down.Store(s.down)
				report, err := pass(s.status)
				if err != nil {
					return fmt.Errorf("pass %d failed: %v", i+1, err)
				}
				switch unsettled := report.Unsettled; {
				case !s.unseen && len(unsettled) != 0:
					return fmt.Errorf("pass %d reported %+v unsettled, which had been seen", i+1, unsettled)
				case s.unseen && len(unsettled) != 1:
					return fmt.Errorf("pass %d couldn't look at a resource whose site is leaving and reported %d unsettled, want it", i+1, len(unsettled))
				case s.unseen && (unsettled[0].Owner != owner || unsettled[0].Ref != res.Ref || unsettled[0].Site != site.ID() || unsettled[0].Cause == ""):
					return fmt.Errorf("the unsettled %+v doesn't name its owner, resource, site and cause", unsettled[0])
				}
				if s.gone && len(report.Attention) != 0 {
					return fmt.Errorf("pass %d left %+v needing attention once the site was gone", i+1, report.Attention)
				}
			}
			report, err := pass(c.steps[len(c.steps)-1].status)
			if err != nil {
				return fmt.Errorf("the pass after it settled failed: %v", err)
			}
			if report.Active+report.Retained+report.Removed+report.Released+len(report.Attention) != 0 {
				return fmt.Errorf("the lease never settled: %+v", report)
			}
			if !slices.Contains(gone, site.ID()) {
				return errors.New("the site was never reported gone")
			}
			kept := c.unsaved && f.Kept != nil && f.Kept(owner)
			switch {
			case (c.silent || kept) && len(lost) != 0:
				return fmt.Errorf("reported %+v lost, which wasn't", lost)
			case c.unsaved && !kept && len(lost) != 1:
				return fmt.Errorf("unsaved work went with the site and was reported %d times, want once", len(lost))
			}
			for _, l := range lost {
				if l.Owner != owner || l.Ref != res.Ref || l.Site != site.ID() || l.Reason == "" {
					return fmt.Errorf("the loss %+v doesn't name its owner, resource, site and reason", l)
				}
			}
			return nil
		}(); err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
	}
	return nil
}
