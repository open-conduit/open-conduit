package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// workState is what a refresh must leave alone in a workspace: its files with
// their changes, the commit and the branch.
func (f *fixture) workState(r extension.Resource) (string, error) {
	return strings.Join([]string{runGit(f.t, r.Dir, "rev-parse", "HEAD"), runGit(f.t, r.Dir, "rev-parse", "--abbrev-ref", "HEAD"),
		runGit(f.t, r.Dir, "status", "--porcelain", "--untracked-files=all"), runGit(f.t, r.Dir, "diff", "HEAD")}, "\n"), nil
}

func (f *fixture) refresh(o extension.ResourceOwner, config domain.Payload, ref string) (extension.ResourceVersion, error) {
	return f.provider.Refresh(context.Background(), extension.ResourceRefresh{Owner: o, Config: config, Ref: ref})
}

// A refresh keeps its contract in every kind of workspace. The owner of a
// worktree can merge or rebase straight after it, and that of a clone fetches
// first.
func TestRefreshConformance(t *testing.T) {
	for mode, how := range map[string]string{extension.ResourceWork: "merge", ModeClone: "rebase", extension.ResourceFresh: "merge", extension.ResourceShared: "rebase"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			change, bringIn := f.owned(how)
			if mode != ModeClone {
				bringIn = func(r extension.Resource) error { runGit(t, r.Dir, how, "-q", "origin/main"); return nil }
			}
			if err := conformance.CheckResourceRefresh(conformance.ResourceRefreshFixture{ResourceSnapshotFixture: conformance.ResourceSnapshotFixture{
				Provider: createdByNow{f.provider}, Config: cfg(nil), Request: extension.ResourceRequest{Mode: mode}, Change: change,
				BringIn: bringIn,
				Publish: func() error { f.push("new.txt", "v2"); return nil },
			}, State: f.workState}); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("site", func(t *testing.T) {
		f := newSiteFixture(t)
		change, bringIn := f.owned("merge")
		if err := conformance.CheckResourceRefresh(conformance.ResourceRefreshFixture{ResourceSnapshotFixture: conformance.ResourceSnapshotFixture{
			Provider: f.provider, Config: repoCfg(f.origin, nil), Site: f.sites["ssh/one"], Change: change, BringIn: bringIn,
			Publish: func() error { f.push("new.txt", "v2"); return nil },
		}, State: f.workState, Blind: true}); err != nil {
			t.Fatal(err)
		}
	})
}

// createdByNow says the shared checkout was created, which it never is.
type createdByNow struct{ *Provider }

func (p createdByNow) Acquire(ctx context.Context, a extension.ResourceAcquisition) (extension.Resource, error) {
	res, err := p.Provider.Acquire(ctx, a)
	res.Created = res.Created || a.Request.Mode == extension.ResourceShared
	return res, err
}

// A clone is the agent's to write, and the agent is running: a refresh writes
// nothing there, so a link in place of a directory of .git doesn't lead the
// host's git out of the sandbox, and no hook of the clone runs.
func TestRefreshWritesNothingInAClone(t *testing.T) {
	f := newFixture(t)
	o := owner("w", "x1")
	r, err := f.acquire(o, cfg(nil), ModeClone, nil)
	if err != nil {
		t.Fatal(err)
	}
	outside, ran, hooks := filepath.Join(f.dir, "outside"), filepath.Join(f.dir, "ran"), filepath.Join(f.dir, "hooks")
	write(t, hooks, "reference-transaction", "#!/bin/sh\ntouch "+ran+"\n")
	if err := os.Chmod(filepath.Join(hooks, "reference-transaction"), 0o755); err != nil {
		t.Fatal(err)
	}
	refs := filepath.Join(r.Dir, ".git", "refs", "remotes", "origin")
	runGit(t, r.Dir, "pack-refs", "--all")
	for dir, name := range map[string]string{refs: "refs", filepath.Join(r.Dir, ".git", "objects", "pack"): "pack"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(outside, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if exists(dir) {
			if err := os.Rename(dir, filepath.Join(outside, name)); err != nil {
				t.Fatal(err)
			}
		} else if err := os.MkdirAll(filepath.Join(outside, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, name), dir); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, r.Dir, "config", "core.hooksPath", hooks)
	_ = os.Remove(ran)
	listing := func() string {
		var out []string
		for _, dir := range []string{outside, r.Dir} {
			if err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				info, err := d.Info()
				out = append(out, fmt.Sprint(path, " ", info.Size(), " ", info.ModTime()))
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		return strings.Join(out, "\n")
	}
	before := listing()
	f.push("new.txt", "v2")
	want := runGit(t, f.other, "rev-parse", "HEAD")
	v, err := f.refresh(o, cfg(nil), r.Ref)
	if err != nil || v.Latest != want || v.Snapshot != r.Snapshot || !strings.HasPrefix(v.Next, "Run `git fetch origin main`, then") {
		t.Fatalf("refresh = %+v, %v, want the latest %s", v, err, want)
	}
	if after := listing(); after != before {
		t.Fatalf("the refresh wrote in the clone or through it:\n%s\nwas\n%s", after, before)
	}
	if exists(ran) {
		t.Fatal("the clone's hook ran")
	}
}

// With no workspace made, a refresh names the newest commit. With one, a fetch
// that fails still says which version the workspace holds and why no newer one
// could be looked for.
func TestRefreshWhenItCannotFetch(t *testing.T) {
	f := newFixture(t)
	o := owner("w", "x1")
	r, err := f.acquire(o, cfg(nil), extension.ResourceWork, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.origin, f.origin+".away"); err != nil {
		t.Fatal(err)
	}
	v, err := f.refresh(o, cfg(nil), r.Ref)
	if err != nil || v.Snapshot != r.Snapshot || v.Latest != "" || !strings.Contains(v.Next, "couldn't be looked for") {
		t.Fatalf("refresh = %+v, %v", v, err)
	}
	var refused *extension.OperationError
	if v, err = f.refresh(o, cfg(nil), ""); !errors.As(err, &refused) || refused.Code != "fetch_failed" {
		t.Fatalf("refresh with none made = %+v, %v", v, err)
	}
	// A reference that isn't one of the provider's is nobody's lease.
	if _, err = f.refresh(o, cfg(nil), "../elsewhere"); !errors.Is(err, extension.ErrResourceNotFound) {
		t.Fatal(err)
	}
}

// A checkout without the remote has nothing newer than its own base branch.
func TestRefreshWithoutARemote(t *testing.T) {
	f := newFixture(t)
	runGit(t, f.root, "remote", "remove", "origin")
	o := owner("w", "x1")
	r, err := f.acquire(o, cfg(nil), extension.ResourceWork, nil)
	if err != nil {
		t.Fatal(err)
	}
	write(t, f.root, "a.txt", "v2")
	runGit(t, f.root, "commit", "-qam", "two")
	v, err := f.refresh(o, cfg(nil), r.Ref)
	if err != nil || v.Snapshot != r.Snapshot || v.Latest != runGit(t, f.root, "rev-parse", "main") || !strings.Contains(v.Next, "`git merge main`") {
		t.Fatalf("refresh = %+v, %v", v, err)
	}
	if r, err = f.acquire(o, cfg(nil), ModeClone, nil); err != nil {
		t.Fatal(err)
	}
	if v, err = f.refresh(o, cfg(nil), r.Ref); err != nil || v.Latest != "" || !strings.Contains(v.Next, "no remote origin") {
		t.Fatalf("refresh of a clone = %+v, %v", v, err)
	}
}

// A site that doesn't answer is a refusal the agent can read, and so is a
// repository with no clone yet.
func TestRefreshAtASiteThatIsAway(t *testing.T) {
	f := newSiteFixture(t)
	c := repoCfg(f.origin, nil)
	r, err := f.acquireAt("ssh/one", owner("W1", "x1"), c, extension.ResourceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	f.sites["ssh/one"].setDown(true)
	for ref, code := range map[string]string{r.Ref: "site_unavailable", "": "no_clone"} {
		var refused *extension.OperationError
		if v, err := f.refresh(owner("W1", "x1"), c, ref); !errors.As(err, &refused) || refused.Code != code {
			t.Errorf("refresh of %q = %+v, %v, want %s", ref, v, err, code)
		}
	}
}
