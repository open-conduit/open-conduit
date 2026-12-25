package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/extension"
)

const goneCommit = "0123456789012345678901234567890123456789"

// acquireVersion acquires at a version, as the host does for a Work that has
// been reading it.
func (f *fixture) acquireVersion(o extension.ResourceOwner, mode, version string) (extension.Resource, error) {
	return extension.BindResources(f.provider, o, cfg(nil)).Acquire(context.Background(), extension.ResourceRequest{Mode: mode, Version: version})
}

// A workspace made because its Work asked for it is at the version the Work
// has been reading, not the latest, and its branch starts there. Without a
// version it is made at the latest, which is the negative control.
func TestAcquireMakesTheVersionAskedFor(t *testing.T) {
	for _, mode := range []string{extension.ResourceWork, ModeClone, extension.ResourceFresh} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			was := runGit(t, f.other, "rev-parse", "HEAD")
			f.push("new.txt", "v2")
			now := runGit(t, f.other, "rev-parse", "HEAD")
			r, err := f.acquireVersion(owner("w", "x1"), mode, was)
			if err != nil || r.Snapshot != was || runGit(t, r.Dir, "rev-parse", "HEAD") != was || r.Latest != now {
				t.Fatalf("made at %q, latest %q, %v, want %s and %s", r.Snapshot, r.Latest, err, was, now)
			}
			// One the Work has is left alone, whatever version is asked for.
			again, err := f.acquireVersion(owner("w", "x1"), mode, now)
			if err != nil || again.Ref != r.Ref || again.Snapshot != was {
				t.Fatalf("asked for again, it is at %q, %v", again.Snapshot, err)
			}
			if r, err = f.acquireVersion(owner("w2", "x2"), mode, ""); err != nil || r.Snapshot != now {
				t.Fatalf("with no version it was made at %q, %v, want %s", r.Snapshot, err, now)
			}
		})
	}
}

// A version nothing has any more is refused, never replaced by another, and
// nothing is left behind.
func TestAcquireRefusesAVersionThatIsGone(t *testing.T) {
	for _, mode := range []string{extension.ResourceWork, ModeClone, extension.ResourceFresh} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			if _, err := f.acquireVersion(owner("w", "x1"), mode, goneCommit); !errors.Is(err, extension.ErrResourceVersion) {
				t.Fatalf("a missing version gave %v", err)
			}
			if n := f.leaseFiles(); n != 0 {
				t.Errorf("%d leases were left", n)
			}
			if _, err := f.acquireVersion(owner("w", "x1"), mode, "main"); !errors.Is(err, extension.ErrInvalid) {
				t.Errorf("a branch's name as a version gave %v", err)
			}
		})
	}
}

// The same at a site, where a commit the base branch was forced off can still
// be had from the server by its ID.
func TestAcquireVersionAtSite(t *testing.T) {
	f := newSiteFixture(t)
	was := runGit(t, f.other, "rev-parse", "HEAD")
	f.push("new.txt", "v2")
	at := func(work, version string) (extension.Resource, error) {
		return f.acquireAt("ssh/one", owner(work, "x-"+work), repoCfg(f.origin, nil), extension.ResourceRequest{Version: version})
	}
	r, err := at("w", was)
	if err != nil || r.Snapshot != was {
		t.Fatalf("made at %q, %v, want %s", r.Snapshot, err, was)
	}
	if _, err = at("gone", goneCommit); !errors.Is(err, extension.ErrResourceVersion) {
		t.Fatalf("a missing version gave %v", err)
	}
	if dirs, _ := filepath.Glob(filepath.Join(f.dir, "state", "workspaces", "*")); len(dirs) != 1 {
		t.Errorf("a refused clone left something: %q", dirs)
	}

	write(t, f.other, "forced.txt", "gone from the branch")
	runGit(t, f.other, "add", "forced.txt")
	runGit(t, f.other, "commit", "-qm", "to be forced off")
	forced := runGit(t, f.other, "rev-parse", "HEAD")
	runGit(t, f.other, "push", "-q", "origin", "HEAD:main")
	runGit(t, f.other, "push", "-q", "-f", "origin", was+":refs/heads/main")
	runGit(t, f.origin, "config", "uploadpack.allowAnySHA1InWant", "true")
	if r, err = at("forced", forced); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(r.Dir, "forced.txt")); err != nil {
		t.Errorf("the clone isn't at the version it was asked for: %v", err)
	}
}

// Before there is a workspace, a look says which version one would be made at.
// It fetches nothing, and at a site it asks the repository from there. A run's
// own refresh can't, since its launch is over.
func TestLookBeforeAWorkspace(t *testing.T) {
	t.Run("checkout", func(t *testing.T) {
		f := newFixture(t)
		f.push("new.txt", "v2")
		want := runGit(t, f.other, "rev-parse", "HEAD")
		before := runGit(t, f.root, "for-each-ref")
		v, err := look(f.provider, extension.ResourceRefresh{Owner: owner("w", "x1"), Config: cfg(nil)})
		if err != nil || v.Snapshot != want || v.Latest != want {
			t.Fatalf("look = %+v, %v, want %s", v, err, want)
		}
		if after := runGit(t, f.root, "for-each-ref"); after != before {
			t.Errorf("the look fetched:\n%s\nwas\n%s", after, before)
		}
	})
	t.Run("site", func(t *testing.T) {
		f := newSiteFixture(t)
		f.push("new.txt", "v2")
		want := runGit(t, f.other, "rev-parse", "HEAD")
		for name, extra := range map[string]map[string]any{"the default branch": nil, "a named one": {"base_branch": "main"}} {
			r := extension.ResourceRefresh{Owner: owner("w", "x1"), Config: repoCfg(f.origin, extra), Site: f.sites["ssh/one"]}
			if v, err := look(f.provider, r); err != nil || v.Snapshot != want || v.Latest != want {
				t.Errorf("%s: look = %+v, %v, want %s", name, v, err, want)
			}
		}
		var refused *extension.OperationError
		if _, err := look(f.provider, extension.ResourceRefresh{Owner: owner("w", "x1"), Config: repoCfg(f.origin, map[string]any{"base_branch": "nope"}), Site: f.sites["ssh/one"]}); !errors.As(err, &refused) || !strings.Contains(refused.Message, "no nope branch") {
			t.Errorf("a branch that isn't there gave %v", err)
		}
		if _, err := f.provider.Refresh(context.Background(), extension.ResourceRefresh{Owner: owner("w", "x1"), Config: repoCfg(f.origin, nil)}); !errors.As(err, &refused) || refused.Code != "no_clone" {
			t.Errorf("a run's own refresh gave %v", err)
		}
	})
}

// Why git couldn't make a workspace reaches whoever asked for it, since an
// unauthored error crosses from the package as an internal one.
func TestAcquireSaysWhyGitFailed(t *testing.T) {
	f := newSiteFixture(t)
	_, err := f.acquireAt("ssh/one", owner("w", "x1"), repoCfg(f.origin+"-missing", nil), extension.ResourceRequest{})
	var refused *extension.OperationError
	if !errors.As(err, &refused) || !strings.Contains(refused.Message, "couldn't clone the repository") {
		t.Fatalf("a missing repository gave %v", err)
	}
}

func TestVersionConformance(t *testing.T) {
	for _, mode := range []string{extension.ResourceWork, ModeClone, extension.ResourceFresh} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			if err := conformance.CheckResourceVersion(conformance.ResourceVersionFixture{Provider: f.provider, Config: cfg(nil), Request: extension.ResourceRequest{Mode: mode},
				Publish: func() error { f.push("new.txt", "v2"); return nil }, Gone: goneCommit}); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("site", func(t *testing.T) {
		f := newSiteFixture(t)
		if err := conformance.CheckResourceVersion(conformance.ResourceVersionFixture{Provider: f.provider, Config: repoCfg(f.origin, nil), Site: f.sites["ssh/one"],
			Publish: func() error { f.push("new.txt", "v2"); return nil }, Gone: goneCommit}); err != nil {
			t.Fatal(err)
		}
	})
}
