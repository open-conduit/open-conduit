package git

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/extension"
)

// The provider keeps the contract for a site that goes for good.
func TestSiteGoneConformance(t *testing.T) {
	f := newSiteFixture(t)
	if err := conformance.CheckResourceSiteGone(conformance.ResourceSiteFixture{
		Provider: f.provider, Config: repoCfg(f.origin, nil), Site: f.sites["ssh/one"],
		Unsaved: func(r extension.Resource) error { write(t, r.Dir, "only-here.txt", "x"); return nil },
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *siteFixture) pass(t *testing.T) extension.ResourceReport {
	t.Helper()
	report, err := f.provider.Reconcile(context.Background(), f.status1)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

// What the machine took is counted from the last look before it went: the
// lease of a Work that goes on is kept, so its next attempt knows it had a
// workspace, and is settled quietly when it moves to another machine.
func TestSiteGoneReportsWhatWent(t *testing.T) {
	f := newSiteFixture(t)
	c := repoCfg(f.origin, nil)
	r, err := f.acquireAt("ssh/one", owner("W1", "x1"), c, extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	write(t, r.Dir, "committed.txt", "x")
	runGit(t, r.Dir, "add", "committed.txt")
	runGit(t, r.Dir, "commit", "-qm", "unpushed")
	write(t, r.Dir, "edit.txt", "x")
	f.set("x1", extension.ResourceOwnerStatus{Known: true, SiteLeaving: true})
	if report := f.pass(t); report.Active != 1 || len(report.Lost) != 0 {
		t.Fatalf("while the site leaves: %+v", report)
	}
	f.sites["ssh/one"].setGone()
	// The fixture's sites share a disk: the machine's part goes with it.
	if err := os.RemoveAll(r.Dir); err != nil {
		t.Fatal(err)
	}
	f.set("x1", extension.ResourceOwnerStatus{Known: true})
	report := f.pass(t)
	if report.Active != 1 || len(report.Attention) != 0 || len(report.Lost) != 1 || len(report.Gone) != 1 {
		t.Fatalf("once it is gone: %+v", report)
	}
	if l := report.Lost[0]; l.Reason != extension.LossUncommitted || l.Owner != owner("W1", "x1") || l.Summary != "lost 1 uncommitted path and 1 unpushed commit: the clone on branch agent/work-W1 went with the machine at ssh/one" {
		t.Fatalf("loss %+v", l)
	}
	if report := f.pass(t); len(report.Lost)+len(report.Gone) != 0 || report.Active != 1 {
		t.Fatalf("said again: %+v", report)
	}
	var log strings.Builder
	moved, err := f.acquireAt("ssh/two", owner("W1", "x2"), c, extension.ResourceRequest{Log: &log})
	if err != nil {
		t.Fatal(err)
	}
	if moved.Ref != r.Ref || moved.Site != "ssh/two" || !moved.Created || !strings.Contains(log.String(), "went with its machine") {
		t.Fatalf("moved %+v\n%s", moved, log.String())
	}
	if all, _ := f.provider.leases(); len(all) != 1 || all[0].SiteGone || all[0].Checked != nil {
		t.Fatalf("leases %+v, want only the new one", all)
	}
}

// A directory that isn't the Work's clone any more may hold work nothing
// can count, so a machine that takes it is a loss: both where the clone was
// and once it has been set aside.
func TestSiteGoneWithABrokenClone(t *testing.T) {
	for _, aside := range []bool{false, true} {
		f := newSiteFixture(t)
		c, o := repoCfg(f.origin, nil), owner("W1", "x1")
		r, err := f.acquireAt("ssh/one", o, c, extension.ResourceRequest{})
		if err != nil {
			t.Fatal(err)
		}
		write(t, r.Dir, "a.txt", "editing")
		write(t, r.Dir, ".git/commondir", "elsewhere")
		if aside {
			if _, err := f.acquireAt("ssh/one", o, c, extension.ResourceRequest{}); err != nil {
				t.Fatal(err)
			}
		}
		f.set("x1", extension.ResourceOwnerStatus{Known: true, SiteLeaving: true})
		f.pass(t)
		f.sites["ssh/one"].setGone()
		f.set("x1", extension.ResourceOwnerStatus{Known: true})
		if report := f.pass(t); len(report.Lost) != 1 || report.Lost[0].Reason != extension.LossUnreadable {
			t.Fatalf("set aside %v: report %+v", aside, report)
		}
	}
}

// A machine the Work's next attempt finds gone, before any pass did, is
// settled by the next pass, which says the work was never checked.
func TestSiteGoneBeforeTheWorkMoves(t *testing.T) {
	f := newSiteFixture(t)
	c := repoCfg(f.origin, nil)
	r, err := f.acquireAt("ssh/one", owner("W1", "x1"), c, extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	f.sites["ssh/one"].setGone()
	// The fixture's sites share a disk: the machine's part goes with it.
	if err := os.RemoveAll(r.Dir); err != nil {
		t.Fatal(err)
	}
	if _, err := f.acquireAt("ssh/two", owner("W1", "x2"), c, extension.ResourceRequest{}); err != nil {
		t.Fatal(err)
	}
	f.set("x1", extension.ResourceOwnerStatus{Known: true})
	f.set("x2", extension.ResourceOwnerStatus{Known: true})
	report := f.pass(t)
	if len(report.Lost) != 1 || report.Lost[0].Reason != extension.LossUnchecked || report.Lost[0].Owner.ExecutionID != "x1" || len(report.Attention) != 0 || report.Active != 1 {
		t.Fatalf("report %+v", report)
	}
}

// A standing remote outlives the container: the clone there is looked at,
// asked after once, and left as it was. One that can't be reached is asked
// again after a wait, without a warning.
func TestSiteLeavingThatStays(t *testing.T) {
	f := newSiteFixture(t)
	r, err := f.acquireAt("ssh/one", owner("W1", "x1"), repoCfg(f.origin, nil), extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	site := f.sites["ssh/one"]
	f.set("x1", extension.ResourceOwnerStatus{Known: true, SiteLeaving: true})
	f.pass(t)
	f.set("x1", extension.ResourceOwnerStatus{Known: true})
	site.setDown(true)
	f.pass(t)
	tries := site.runs()
	if report := f.pass(t); site.runs() != tries || report.Active != 1 || len(report.Attention) != 0 {
		t.Fatalf("asked again within its wait: %+v", report)
	}
	site.setDown(false)
	f.advance(siteBackoff(1))
	f.pass(t)
	tries = site.runs()
	if report := f.pass(t); site.runs() != tries || report.Active != 1 || !exists(r.Dir) {
		t.Fatalf("a site that stayed is still asked after: %+v", report)
	}
}

// Leases that were stuck at a gone site before this release settle.
func TestStuckCleanupSettles(t *testing.T) {
	f := newSiteFixture(t)
	r, err := f.acquireAt("ssh/one", owner("W1", "x1"), repoCfg(f.origin, nil), extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	f.set("x1", extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, ExecutionSucceeded: true, WorkDone: true, WorkSucceeded: true})
	f.sites["ssh/one"].setDown(true)
	if _, err := f.provider.Reconcile(context.Background(), f.status1); !errors.Is(err, extension.ErrSiteUnavailable) {
		t.Fatalf("an unreachable site: %v", err)
	}
	if l, _, _ := f.provider.load(r.Ref); l.State != stateCleanupFailed {
		t.Fatalf("lease %+v", l)
	}
	f.sites["ssh/one"].setGone()
	f.advance(siteBackoff(1))
	if report := f.pass(t); len(report.Attention) != 0 || len(report.Lost) != 1 {
		t.Fatalf("report %+v", report)
	}
	if all, _ := f.provider.leases(); len(all) != 0 {
		t.Fatalf("leases left: %+v", all)
	}
}
