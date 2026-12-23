package localfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCopyPrivate(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	source, copied := filepath.Join(dir, "source"), filepath.Join(dir, "copy")
	if err := os.WriteFile(source, []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CopyPrivate(ctx, source, copied); err != nil {
		t.Fatal(err)
	}
	// A clone shares blocks, never later writes.
	if err := os.WriteFile(source, []byte("later"), 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(copied)
	if err != nil || string(b) != "first" {
		t.Fatalf("copy holds %q, %v", b, err)
	}
	if info, err := os.Stat(copied); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("copy's mode: %v, %v", info.Mode(), err)
	}
	if err := CopyPrivate(ctx, source, copied); !errors.Is(err, os.ErrExist) {
		t.Fatalf("copied over a file: %v", err)
	}
	if err := CopyPrivate(ctx, filepath.Join(dir, "absent"), filepath.Join(dir, "x")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an absent source: %v", err)
	}
}

func TestSyncTree(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	for _, p := range []string{"a/b", "c"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p, "f"), []byte(p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := SyncTree(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if err := SyncTree(ctx, filepath.Join(dir, "absent")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an absent tree: %v", err)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if err := SyncTree(stopped, dir); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled sync: %v", err)
	}
	// A file that can't be synced fails the tree. Root reads anything.
	if os.Getuid() != 0 {
		if err := os.Chmod(filepath.Join(dir, "c", "f"), 0); err != nil {
			t.Fatal(err)
		}
		if err := SyncTree(ctx, dir); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("an unreadable file: %v", err)
		}
	}
}
