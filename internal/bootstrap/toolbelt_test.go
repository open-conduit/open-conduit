package bootstrap

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

// TestToolbeltBesideResolvesLinks: the cask and the install script link only
// open-conduit onto PATH and keep `os` beside the real binary, so the default
// toolbelt directory follows the link, and an unrelated `os` beside the link
// is not taken for it.
func TestToolbeltBesideResolvesLinks(t *testing.T) {
	root := t.TempDir()
	install, bin := filepath.Join(root, "install"), filepath.Join(root, "bin")
	for _, dir := range []string{install, bin} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(install, "open-conduit"), filepath.Join(install, "os"), filepath.Join(bin, "os")} {
		if err := os.WriteFile(f, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(bin, "open-conduit")
	if err := os.Symlink(filepath.Join(install, "open-conduit"), link); err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(install)
	if got := toolbeltBeside(link); got != want {
		t.Fatalf("through the link: %q, want %q", got, want)
	}
	if got := toolbeltBeside(filepath.Join(install, "open-conduit")); got != want {
		t.Fatalf("direct: %q, want %q", got, want)
	}
	// Without a toolbelt beside the real binary, the link's directory is
	// still tried, as before.
	if err := os.Remove(filepath.Join(install, "os")); err != nil {
		t.Fatal(err)
	}
	if got := toolbeltBeside(link); got != bin {
		t.Fatalf("fallback: %q, want %q", got, bin)
	}
	if err := os.Remove(filepath.Join(bin, "os")); err != nil {
		t.Fatal(err)
	}
	if got := toolbeltBeside(link); got != "" {
		t.Fatalf("no toolbelt: %q", got)
	}
}

// TestStableToolbeltOutlivesUpgrades: executions are given a toolbelt
// directory in the state directory with a copy of the install's `os`, so a
// run that outlives an upgrade (which removes the versioned install) keeps a
// working `os` before the daemon restarts, and finds the new one after.
func TestStableToolbeltOutlivesUpgrades(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	install := func(version string) string {
		dir := filepath.Join(root, "Caskroom", version)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "os"), []byte("#!/bin/sh\necho "+version+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	old := install("1.10.0")
	// A daemon from before the copy left a link into the install.
	stable := filepath.Join(state, "toolbelt")
	if err := os.MkdirAll(stable, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(old, "os"), filepath.Join(stable, "os")); err != nil {
		t.Fatal(err)
	}
	start := func(dir string) {
		t.Helper()
		if got, err := stableToolbelt(state, dir); err != nil || got != stable {
			t.Fatalf("toolbelt dir %q, %v", got, err)
		}
	}
	version := func(when, want string) {
		t.Helper()
		out, err := exec.Command(filepath.Join(stable, "os")).Output()
		if err != nil || string(out) != want+"\n" {
			t.Fatalf("%s: %q, %v, want %s", when, out, err, want)
		}
	}
	start(old)
	version("before the upgrade", "1.10.0")
	// The upgrade installs the new version and removes the old one. Until
	// the next daemon start, the run keeps the old `os`.
	upgraded := install("1.11.0")
	if err := os.RemoveAll(old); err != nil {
		t.Fatal(err)
	}
	version("after the upgrade, before the restart", "1.10.0")
	start(upgraded)
	version("after the restart", "1.11.0")
	// Starting again on the same install leaves the file as it is.
	before, err := os.Stat(filepath.Join(stable, "os"))
	if err != nil {
		t.Fatal(err)
	}
	start(upgraded)
	if after, err := os.Stat(filepath.Join(stable, "os")); err != nil || !os.SameFile(before, after) {
		t.Fatalf("restart on the same install replaced os: %v", err)
	}
	// No toolbelt, no directory.
	if none, err := stableToolbelt(state, ""); err != nil || none != "" {
		t.Fatalf("no toolbelt: %q, %v", none, err)
	}
}

// heldStore is a store whose transactions, once held, wait for their
// context to end.
type heldStore struct {
	storage.Store
	held    atomic.Bool
	entered chan struct{}
}

func (s *heldStore) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	if s.held.Load() {
		select {
		case s.entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	}
	return s.Store.Transact(ctx, g, fn)
}

// TestRemovedInstallEndsALongPass: the loop stops with ErrInstallRemoved when
// the install goes while a pass is stuck, without waiting for the pass.
func TestRemovedInstallEndsALongPass(t *testing.T) {
	store := &heldStore{Store: runtimetest.Store(t, "direct"), entered: make(chan struct{}, 1)}
	d, _, _ := startFixture(t, store, nil)
	install := filepath.Join(t.TempDir(), "open-conduit")
	if err := os.WriteFile(install, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	d.from = []string{install}
	var err error
	if d.endpoints, err = management.NewEndpoints(nil, t.TempDir(), t.TempDir(), func(domain.ID) http.Handler { return http.NotFoundHandler() }); err != nil {
		t.Fatal(err)
	}
	d.git = management.NewGitTransport(nil, nil)
	// Unbuffered, a nudge is taken only between passes.
	d.nudge = make(chan struct{})
	ctx, stop := context.WithCancelCause(d.ctx)
	defer stop(nil)
	done := make(chan error, 1)
	go func() { done <- d.loop(ctx) }()
	d.nudge <- struct{}{}
	store.held.Store(true)
	for stuck := false; !stuck; {
		select {
		case d.nudge <- struct{}{}:
		case <-store.entered:
			stuck = true
		}
	}
	ticks := make(chan time.Time)
	go d.watchInstall(ctx, ticks, stop)
	// With the install there, a check changes nothing. The second tick is
	// taken only once the first check is over.
	ticks <- time.Time{}
	ticks <- time.Time{}
	if err := ctx.Err(); err != nil {
		t.Fatalf("control: stopped with the install in place: %v", err)
	}
	if err := os.Remove(install); err != nil {
		t.Fatal(err)
	}
	// The check the second tick began may have seen the removal already.
	select {
	case ticks <- time.Time{}:
	case <-ctx.Done():
	}
	// The deadline only bounds a failing test.
	select {
	case err := <-done:
		if !errors.Is(err, ErrInstallRemoved) {
			t.Fatalf("the loop ended with %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the loop waited for the stuck pass")
	}
}
