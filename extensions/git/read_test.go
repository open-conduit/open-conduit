package git

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/extension"
)

// commit pushes files, and links by where they lead, to the base branch, and
// returns the commit.
func (f *fixture) commit(files, links map[string]string) string {
	f.t.Helper()
	for name, text := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(f.other, name)), 0o700); err != nil {
			f.t.Fatal(err)
		}
		write(f.t, f.other, name, text)
	}
	for name, to := range links {
		if err := os.Symlink(to, filepath.Join(f.other, name)); err != nil {
			f.t.Fatal(err)
		}
	}
	runGit(f.t, f.other, "add", "-A")
	runGit(f.t, f.other, "commit", "-qm", "files")
	runGit(f.t, f.other, "push", "-q", "origin", "HEAD:main")
	return runGit(f.t, f.other, "rev-parse", "HEAD")
}

// readFrom is each way to read a repository with no workspace: a checkout on
// the host, and a repository from the site of the launch that waits.
func readFrom(t *testing.T, test func(t *testing.T, f *fixture, r extension.ResourceRead)) {
	t.Run("checkout", func(t *testing.T) {
		f := newFixture(t)
		test(t, f, extension.ResourceRead{Owner: owner("w", "x1"), Config: cfg(nil)})
	})
	t.Run("site", func(t *testing.T) {
		f := newSiteFixture(t)
		// As a code host does, which gives a clone only what it asks for.
		runGit(t, f.origin, "config", "uploadpack.allowFilter", "true")
		runGit(t, f.origin, "config", "uploadpack.allowAnySHA1InWant", "true")
		test(t, f.fixture, extension.ResourceRead{Owner: owner("w", "x1"), Config: repoCfg(f.origin, nil), Site: f.sites["ssh/one"]})
	})
}

// What a project keeps for its agents is read as it is at the commit, which
// the checkout hasn't fetched: links that stay in the repository are followed,
// to a file or to a directory, and what isn't a file of text is left out.
func TestReadResource(t *testing.T) {
	readFrom(t, func(t *testing.T, f *fixture, r extension.ResourceRead) {
		r.Version = f.commit(map[string]string{
			"AGENTS.md": "the rules\n", "no newline": "end", "empty.md": "", "rules/a.md": "a", "rules/deep/b c.md": "b", "rules/logo.png": "\x89PNG\x00",
		}, map[string]string{"CLAUDE.md": "AGENTS.md", "linked": "rules", "passwd": "/etc/passwd", "out": "../../x", "nowhere": "missing.md"})
		now := f.commit(map[string]string{"AGENTS.md": "newer rules\n"}, nil)
		r.Files = []string{"AGENTS.md", "CLAUDE.md", "no newline", "empty.md", "missing.md", "rules", "rules/", "linked/", "missing/", "AGENTS.md/", "passwd", "out", "nowhere", "../x", "/etc/passwd"}
		got, err := f.provider.ReadResource(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"AGENTS.md": "the rules\n", "CLAUDE.md": "the rules\n", "no newline": "end", "empty.md": "",
			"rules/a.md": "a", "rules/deep/b c.md": "b", "linked/a.md": "a", "linked/deep/b c.md": "b"}
		if !maps.Equal(got, want) {
			t.Errorf("read %q, want %q", got, want)
		}
		r.Version, r.Files = now, []string{"AGENTS.md"}
		if got, err = f.provider.ReadResource(context.Background(), r); err != nil || got["AGENTS.md"] != "newer rules\n" {
			t.Errorf("the newer version read %q, %v", got, err)
		}
		r.Files = []string{"missing.md", "missing/"}
		if got, err = f.provider.ReadResource(context.Background(), r); err != nil || len(got) != 0 {
			t.Errorf("nothing that is there read %q, %v", got, err)
		}
		if n := f.leaseFiles(); n != 0 {
			t.Errorf("reading left %d leases", n)
		}
	})
}

// Files too large to give whole are refused, not cut short.
func TestReadResourceIsWholeOrRefused(t *testing.T) {
	readFrom(t, func(t *testing.T, f *fixture, r extension.ResourceRead) {
		half := strings.Repeat("x", extension.MaxResourceFiles/2)
		r.Version = f.commit(map[string]string{"big/a": half, "big/b": half, "big/c": half, "huge": strings.Repeat(half, 6)}, nil)
		for _, name := range []string{"big/", "huge"} {
			r.Files = []string{name}
			if got, err := f.provider.ReadResource(context.Background(), r); !errors.Is(err, extension.ErrFileTooLarge) {
				t.Errorf("%s gave %d files and %v", name, len(got), err)
			}
		}
		r.Files = []string{"big/a", "big/b"}
		if got, err := f.provider.ReadResource(context.Background(), r); err != nil || len(got["big/b"]) != len(half) {
			t.Errorf("as much as there may be: %d files, %v", len(got), err)
		}
	})
}

// A read that can't reach the repository says so in words, and a repository
// with no checkout can't be read but from a launch's site.
func TestReadResourceRefusals(t *testing.T) {
	f := newSiteFixture(t)
	var refused *extension.OperationError
	r := extension.ResourceRead{Owner: owner("w", "x1"), Config: repoCfg(f.origin+"-missing", nil), Site: f.sites["ssh/one"], Version: goneCommit, Files: []string{"AGENTS.md"}}
	if _, err := f.provider.ReadResource(context.Background(), r); !errors.As(err, &refused) || refused.Code != "fetch_failed" {
		t.Errorf("a missing repository gave %v", err)
	}
	r.Config, r.Site = repoCfg(f.origin, nil), nil
	if _, err := f.provider.ReadResource(context.Background(), r); !errors.As(err, &refused) || refused.Code != "no_clone" {
		t.Errorf("with no site it gave %v", err)
	}
	r.Version = "main"
	if _, err := f.provider.ReadResource(context.Background(), r); !errors.Is(err, extension.ErrInvalid) {
		t.Errorf("a branch's name as a version gave %v", err)
	}
}

func TestReadConformance(t *testing.T) {
	readFrom(t, func(t *testing.T, f *fixture, r extension.ResourceRead) {
		files := map[string]string{"AGENTS.md": "one", "rules/a.md": "a", "rules/b/c.md": "c"}
		if err := conformance.CheckResourceRead(conformance.ResourceReadFixture{Provider: f.provider, Config: r.Config, Site: r.Site, Request: extension.ResourceRequest{Mode: ModeClone},
			Version: f.commit(files, nil), Files: files, Gone: goneCommit,
			Publish: func() error {
				f.commit(map[string]string{"AGENTS.md": "two", "rules/a.md": "2", "rules/b/c.md": "2"}, nil)
				return nil
			}}); err != nil {
			t.Fatal(err)
		}
	})
}
