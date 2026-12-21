package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/open-conduit/open-conduit/internal/artifacts"
	"github.com/open-conduit/open-conduit/storage"
)

func homeFile(t *testing.T, home, name, body string) {
	t.Helper()
	name = filepath.Join(home, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func homeHas(t *testing.T, home string, want map[string]string) {
	t.Helper()
	for name, body := range want {
		got, err := os.ReadFile(filepath.Join(home, filepath.FromSlash(name)))
		if body == "" && err == nil {
			t.Errorf("%s is in the home: %q", name, got)
		} else if body != "" && string(got) != body {
			t.Errorf("%s = %q (%v), want %q", name, got, err, body)
		}
	}
}

func homeStore(t *testing.T) *artifacts.Store {
	t.Helper()
	s, err := artifacts.Open(filepath.Join(t.TempDir(), "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func asIs(b []byte) []byte { return b }

// A save holds the session and nothing else of the home, scrubbed; put
// back, it replaces what a home has of the session and leaves the rest.
func TestHomeStateRoundTrip(t *testing.T) {
	ctx, store, root := context.Background(), homeStore(t), t.TempDir()
	home, other := filepath.Join(root, "a"), filepath.Join(root, "b")
	outside := filepath.Join(root, "outside")
	homeFile(t, outside, "key", "host secret")
	homeFile(t, home, "projects/w/s.jsonl", "turn 1 token-123\nturn 2")
	homeFile(t, home, ".codex/sessions/2026/r.jsonl", "thread")
	homeFile(t, home, ".codex/auth.json", "credential")
	homeFile(t, home, ".npmrc", "credential")
	// What the agent points out of its home is never followed.
	for link, to := range map[string]string{"projects/w/link": filepath.Join(outside, "key"), "projects/dir": outside, "linked": outside} {
		if err := os.Symlink(to, filepath.Join(home, link)); err != nil {
			t.Fatal(err)
		}
	}
	paths := []string{"projects", ".codex/sessions", "linked", "linked/key", "missing"}
	ref, err := saveHome(ctx, store, home, paths, func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("token-123"), []byte("[gone]")) })
	if err != nil || ref == nil {
		t.Fatal(ref, err)
	}

	// A host that ran the Work earlier: an older session, and a parent the
	// agent made a link.
	homeFile(t, other, "projects/w/s.jsonl", "turn 1")
	homeFile(t, other, "projects/w/stale.jsonl", "stale")
	homeFile(t, other, "settings.json", "{}")
	if err = os.Symlink(outside, filepath.Join(other, ".codex")); err != nil {
		t.Fatal(err)
	}
	if err = restoreHome(ctx, store, *ref, other, paths); err != nil {
		t.Fatal(err)
	}
	homeHas(t, other, map[string]string{
		"projects/w/s.jsonl": "turn 1 [gone]\nturn 2", ".codex/sessions/2026/r.jsonl": "thread", "settings.json": "{}",
		"projects/w/stale.jsonl": "", ".codex/auth.json": "", ".npmrc": "", "projects/w/link": "", "projects/dir/key": "", "linked/key": "",
	})
	homeHas(t, outside, map[string]string{"key": "host secret", "sessions/2026/r.jsonl": ""})
	if _, err = os.Lstat(other + homeRestoringSuffix); !os.IsNotExist(err) {
		t.Errorf("the staging directory is left: %v", err)
	}
	// A home with no session has nothing to save.
	if ref, err = saveHome(ctx, store, outside, paths, asIs); err != nil || ref != nil {
		t.Errorf("saved %+v %v of a home without a session", ref, err)
	}
}

func TestHomeStateTooLargeIsNotSaved(t *testing.T) {
	home := t.TempDir()
	homeFile(t, home, "projects/s.jsonl", "")
	// Sparse, so the size costs no disk.
	if err := os.Truncate(filepath.Join(home, "projects", "s.jsonl"), maxHomeState+1); err != nil {
		t.Fatal(err)
	}
	if ref, err := saveHome(context.Background(), homeStore(t), home, []string{"projects"}, asIs); !errors.Is(err, errHomeTooLarge) || ref != nil {
		t.Fatalf("saved %+v %v, want it refused for its size", ref, err)
	}
}

// brokenArtifacts opens content that ends in an error, or isn't a save.
type brokenArtifacts struct {
	storage.Artifacts
	r io.Reader
}

func (b brokenArtifacts) Open(context.Context, storage.ArtifactRef) (io.ReadCloser, error) {
	return io.NopCloser(b.r), nil
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

// A restore that fails leaves the home as it was, and says whether trying
// again could help.
func TestHomeStateRestoreFailures(t *testing.T) {
	home := filepath.Join(t.TempDir(), "h")
	homeFile(t, home, "projects/s.jsonl", "kept")
	down := errors.New("the store is down")
	for name, c := range map[string]struct {
		r    io.Reader
		want error
	}{
		"not a save": {bytes.NewReader([]byte("junk that is no gzip")), storage.ErrCorrupt},
		"store down": {failingReader{down}, down},
	} {
		err := restoreHome(context.Background(), brokenArtifacts{r: c.r}, storage.ArtifactRef{ID: "x"}, home, []string{"projects"})
		if !errors.Is(err, c.want) || c.want == down && errors.Is(err, storage.ErrCorrupt) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
		homeHas(t, home, map[string]string{"projects/s.jsonl": "kept"})
	}
}
