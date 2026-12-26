package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// scratchSite answers any command: the reference provider's resources hold
// what the test says they do.
type scratchSite struct{}

func (scratchSite) ID() string { return "pool/m1" }
func (scratchSite) Run(context.Context, extension.SiteCommand) (extension.SiteResult, error) {
	return extension.SiteResult{}, nil
}

type memLease struct {
	owner     extension.ResourceOwner
	unsaved   bool
	seen      bool
	seenClean bool
	settled   bool
}

// memSiteResources is a resource provider at a site that keeps the
// contract; its switches each break one rule.
type memSiteResources struct {
	sites  extension.SiteResolver
	leases map[string]*memLease

	retriesForEver, losesSilently, repeats, cries, hidesSite bool
	hidesFailure, forgetsLook, asksForSeen                   bool
}

func (m *memSiteResources) UseSites(s extension.SiteResolver)    { m.sites = s }
func (m *memSiteResources) NeedsSite(json.RawMessage) bool       { return true }
func (m *memSiteResources) ref(o extension.ResourceOwner) string { return "mem-" + string(o.WorkID) }

func (m *memSiteResources) Acquire(_ context.Context, a extension.ResourceAcquisition) (extension.Resource, error) {
	ref := m.ref(a.Owner)
	m.leases[ref] = &memLease{owner: a.Owner}
	return extension.Resource{Kind: "mem", Ref: ref, Site: a.Site.ID()}, nil
}

func (m *memSiteResources) Lookup(context.Context, extension.ResourceOwner, string) (extension.Resource, error) {
	return extension.Resource{}, extension.ErrResourceNotFound
}

func (m *memSiteResources) Reconcile(ctx context.Context, status extension.ResourceStatusFunc) (extension.ResourceReport, error) {
	var report extension.ResourceReport
	for ref, l := range m.leases {
		st, err := status(ctx, l.owner)
		if err != nil {
			return report, err
		}
		if !l.settled {
			site, err := m.sites(ctx, "pool/m1")
			if err == nil {
				_, err = site.Run(ctx, extension.SiteCommand{Argv: []string{"look"}})
			}
			if errors.Is(err, extension.ErrSiteGone) && !m.retriesForEver {
				l.settled = !m.repeats
				if !m.hidesSite {
					report.Gone = append(report.Gone, "pool/m1")
				}
				if !l.seenClean && !m.losesSilently || m.cries {
					report.Lost = append(report.Lost, extension.ResourceLoss{Owner: l.owner, Ref: ref, Site: "pool/m1", Reason: extension.LossUnchecked})
				}
			} else if err != nil && st.SiteLeaving {
				if m.forgetsLook {
					l.seen, l.seenClean = false, false
				}
				if (!l.seen || m.asksForSeen) && !m.hidesFailure {
					report.Unsettled = append(report.Unsettled, extension.ResourceUnsettled{Owner: l.owner, Ref: ref, Site: "pool/m1", Cause: err.Error()})
				}
			} else if err != nil {
				report.Attention = append(report.Attention, extension.ResourceLeaseReport{Ref: ref, Code: "cleanup_failed"})
				return report, err
			} else if st.SiteLeaving {
				l.seen, l.seenClean = true, !l.unsaved
			}
		}
		if st.WorkDone && l.settled {
			delete(m.leases, ref)
			report.Removed++
			continue
		}
		report.Active++
	}
	return report, nil
}

func TestCheckResourceSiteGone(t *testing.T) {
	check := func(m *memSiteResources) error {
		m.leases = map[string]*memLease{}
		return CheckResourceSiteGone(ResourceSiteFixture{Provider: m, Config: domain.Payload{}, Site: scratchSite{},
			Unsaved: func(r extension.Resource) error { m.leases[r.Ref].unsaved = true; return nil }})
	}
	if err := check(&memSiteResources{}); err != nil {
		t.Fatalf("a provider that keeps the contract fails: %v", err)
	}
	// Negative controls: each breaks one rule and must fail.
	for name, broken := range map[string]*memSiteResources{
		"cleanup at a gone site is retried for ever": {retriesForEver: true},
		"unsaved work goes without a word":           {losesSilently: true},
		"a loss is reported on every pass":           {repeats: true},
		"a clean workspace is reported lost":         {cries: true},
		"the gone site is never named":               {hidesSite: true},
		"a look that failed isn't reported":          {hidesFailure: true},
		"a failed look forgets the one before it":    {forgetsLook: true},
		"another pass is asked for what was seen":    {asksForSeen: true},
	} {
		if err := check(broken); err == nil {
			t.Errorf("%s: the suite passed a provider that breaks the contract", name)
		}
	}
}
