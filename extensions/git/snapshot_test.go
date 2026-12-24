package git

import (
	"context"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/extension"
)

// owned is what an agent does to its workspace: a commit of its own, and
// the base branch's new commits brought in by a merge or a rebase.
func (f *fixture) owned(how string) (change, bringIn func(extension.Resource) error) {
	n := 0
	return func(r extension.Resource) error {
			n++
			name := "own-" + string(rune('a'+n)) + ".txt"
			write(f.t, r.Dir, name, "mine")
			runGit(f.t, r.Dir, "add", name)
			runGit(f.t, r.Dir, "commit", "-qm", "own "+name)
			return nil
		}, func(r extension.Resource) error {
			runGit(f.t, r.Dir, "fetch", "-q", "origin")
			runGit(f.t, r.Dir, how, "-q", "origin/main")
			return nil
		}
}

// The provider keeps the contract for the version a workspace holds, for
// each kind of workspace that carries on from turn to turn.
func TestSnapshotConformance(t *testing.T) {
	for _, how := range []string{"merge", "rebase"} {
		for _, mode := range []string{extension.ResourceWork, ModeClone} {
			t.Run(mode+"/"+how, func(t *testing.T) {
				f := newFixture(t)
				change, bringIn := f.owned(how)
				if err := conformance.CheckResourceSnapshot(conformance.ResourceSnapshotFixture{
					Provider: f.provider, Config: cfg(nil), Request: extension.ResourceRequest{Mode: mode},
					Change: change, BringIn: bringIn,
					Publish: func() error { f.push("new.txt", "v2"); return nil },
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
		t.Run("site/"+how, func(t *testing.T) {
			f := newSiteFixture(t)
			change, bringIn := f.owned(how)
			if err := conformance.CheckResourceSnapshot(conformance.ResourceSnapshotFixture{
				Provider: f.provider, Config: repoCfg(f.origin, nil), Site: f.sites["ssh/one"],
				Change: change, BringIn: bringIn,
				Publish: func() error { f.push("new.txt", "v2"); return nil },
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The modes that bring a workspace up to date at launch name the version
// they brought it to, as a full commit ID.
func TestSnapshotFollowsALaunch(t *testing.T) {
	for _, mode := range []string{extension.ResourceShared, extension.ResourceFresh} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			for _, execution := range []string{"x1", "x2"} {
				f.push(execution+".txt", "new")
				r, err := f.acquire(owner("w", execution), cfg(nil), mode, nil)
				if err != nil {
					t.Fatal(err)
				}
				if want := runGit(t, f.other, "rev-parse", "HEAD"); r.Snapshot != want {
					t.Fatalf("%s is at %q, want %q", execution, r.Snapshot, want)
				}
				f.set(execution, succeeded)
				f.reconcile()
			}
		})
	}
}

// A checkout with no remote is at its own base branch's version, and one git
// can't compare with any base has none. Neither fails the launch.
func TestSnapshotWithoutARemote(t *testing.T) {
	f := newFixture(t)
	runGit(t, f.root, "remote", "remove", "origin")
	r, err := f.acquire(owner("w", "x1"), cfg(nil), extension.ResourceWork, nil)
	if err != nil {
		t.Fatal(err)
	}
	base := runGit(t, f.root, "rev-parse", "main")
	change, _ := f.owned("merge")
	if err := change(r); err != nil {
		t.Fatal(err)
	}
	if r, err = f.acquire(owner("w", "x2"), cfg(nil), extension.ResourceWork, nil); err != nil || r.Snapshot != base {
		t.Fatalf("at %q %v, want %q", r.Snapshot, err, base)
	}
	runGit(t, r.Dir, "checkout", "-q", "--orphan", "unrelated")
	runGit(t, r.Dir, "commit", "-qm", "unrelated")
	if r, err = f.acquire(owner("w", "x3"), cfg(nil), extension.ResourceWork, nil); err != nil || r.Snapshot != "" {
		t.Fatalf("at %q %v, want none", r.Snapshot, err)
	}
}

// A site that doesn't answer costs a lookup the version and nothing else:
// the launch placed there finds out what is wrong with it.
func TestLookupWithoutItsSite(t *testing.T) {
	f := newSiteFixture(t)
	c := repoCfg(f.origin, nil)
	r, err := f.acquireAt("ssh/one", owner("W1", "x1"), c, extension.ResourceRequest{})
	if err != nil || r.Snapshot == "" {
		t.Fatalf("at %q %v", r.Snapshot, err)
	}
	f.sites["ssh/one"].setDown(true)
	got, err := extension.BindResources(f.provider, owner("W1", "x2"), c).Lookup(context.Background(), r.Ref)
	if err != nil || got.Ref != r.Ref || got.Snapshot != "" {
		t.Fatalf("lookup with the site down: %+v %v", got, err)
	}
}
