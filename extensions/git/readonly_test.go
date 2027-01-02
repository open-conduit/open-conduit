package git

import (
	"os"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// acquireReading is acquireAt for a run that is signed in only to read.
func (f *siteFixture) acquireReading(site string, o extension.ResourceOwner, readOnly bool) extension.Resource {
	f.t.Helper()
	r, err := f.provider.Acquire(f.t.Context(), extension.ResourceAcquisition{Owner: o, Config: repoCfg(f.origin, nil), ReadOnly: readOnly, Site: f.sites[site]})
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// A machine that takes a clone whose runs could only read takes no work with
// it, whatever was written or committed there and whether or not anything
// looked first. Once a run that could push has had the clone, what is in it is
// work like any other's: the negative control.
func TestReadOnlyCloneIsNotLostWithItsSite(t *testing.T) {
	for _, tc := range []struct {
		name            string
		looked, wrote   bool
		lost, unsettled int
	}{
		{"looked at", true, false, 0, 0},
		{"gone before a look", false, false, 0, 0},
		{"then a run that could push", true, true, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSiteFixture(t)
			r := f.acquireReading("ssh/one", owner("W1", "x1"), true)
			if strings.Contains(r.RemadeNote, "push") {
				t.Errorf("a run that can't push is told %q", r.RemadeNote)
			}
			commitTo(t, r.Dir, "notes")
			write(t, r.Dir, "edit.txt", "x")
			last := "x1"
			if tc.wrote {
				last = "x2"
				if again := f.acquireReading("ssh/one", owner("W1", last), false); again.Dir != r.Dir || !strings.Contains(again.RemadeNote, "pushed") {
					t.Fatalf("reused %+v", again)
				}
				// A later run that only reads leaves that run's work as it is.
				f.acquireReading("ssh/one", owner("W1", last), true)
			}
			if tc.looked {
				f.set(last, extension.ResourceOwnerStatus{Known: true, SiteLeaving: true})
				if report := f.pass(t); len(report.Lost)+len(report.Unsettled) != 0 {
					t.Fatalf("while the site leaves: %+v", report)
				}
			}
			f.sites["ssh/one"].setGone()
			if err := os.RemoveAll(r.Dir); err != nil {
				t.Fatal(err)
			}
			f.set(last, extension.ResourceOwnerStatus{Known: true, WorkDone: true, WorkSucceeded: true, ExecutionDone: true, ExecutionSucceeded: true})
			if report := f.pass(t); len(report.Lost) != tc.lost || len(report.Gone) != 1 {
				t.Fatalf("once it is gone: %+v, want %d lost", report, tc.lost)
			}
		})
	}
}

// A site that stops answering before it goes isn't waited for over a clone
// with nothing to keep. One whose run could push is: the negative control.
func TestReadOnlyCloneHoldsUpNoSite(t *testing.T) {
	for _, readOnly := range []bool{true, false} {
		f := newSiteFixture(t)
		f.acquireReading("ssh/one", owner("W1", "x1"), readOnly)
		f.sites["ssh/one"].setDown(true)
		f.set("x1", extension.ResourceOwnerStatus{Known: true, SiteLeaving: true})
		if report := f.pass(t); (len(report.Unsettled) == 0) != readOnly {
			t.Errorf("read-only %v: %+v", readOnly, report)
		}
	}
}

// When its Work completes, a clone whose runs could only read goes at once,
// whatever it holds.
func TestReadOnlyCloneAtSiteIsNotKept(t *testing.T) {
	f := newSiteFixture(t)
	r := f.acquireReading("ssh/one", owner("W1", "x1"), true)
	commitTo(t, r.Dir, "notes")
	write(t, r.Dir, "edit.txt", "x")
	f.set("x1", completed)
	if report := f.reconcile(); report.Removed != 1 || report.Retained != 0 || exists(r.Dir) {
		t.Errorf("after the Work completed: %+v", report)
	}
}

// Nor is one on the host kept, where none of its commits reach the checkout: it
// is no unsaved work, and the sweep takes a failed Work's.
func TestReadOnlyCloneIsNotKept(t *testing.T) {
	f := newFixture(t)
	before := f.branches()
	acquire := func(work string) string {
		t.Helper()
		r, err := f.provider.Acquire(t.Context(), extension.ResourceAcquisition{Owner: owner(work, "x-"+work), Config: cfg(map[string]any{"mode": "clone"}), ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		commitTo(t, r.Dir, "notes")
		write(t, r.Dir, "edit.txt", "x")
		return r.Dir
	}
	done, failed := acquire("done"), acquire("failed")
	if found, err := f.provider.Unsaved(t.Context()); err != nil || len(found) != 0 {
		t.Errorf("unsaved %+v, %v", found, err)
	}
	f.set("x-done", completed)
	f.set("x-failed", extension.ResourceOwnerStatus{Known: true, ExecutionDone: true, WorkDone: true})
	if report := f.reconcile(); report.Removed != 1 || report.Retained != 1 || exists(done) || !exists(failed) {
		t.Errorf("after the Works ended: %+v", report)
	}
	if report := f.sweep(); len(report.Kept) != 0 || exists(failed) {
		t.Errorf("swept: %+v", report)
	}
	f.wantBranches(before, map[string]string{})
}
