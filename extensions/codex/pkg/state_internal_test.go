package codexext

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMoveState: the state an earlier version kept in the package's own
// directory moves to the executor's the first time, with a link left at
// the old path for a segment still running under it; a second start, or
// one that finds the executor's directory already there, moves nothing.
func TestMoveState(t *testing.T) {
	root := t.TempDir()
	old, dir := filepath.Join(root, "extensions", "codex", "codex"), filepath.Join(root, "executors", "codex")
	if err := os.MkdirAll(filepath.Join(old, "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "work", "thread.json"), []byte("thread-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := moveState(old, dir); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "work", "thread.json")); err != nil || string(b) != "thread-1" {
		t.Fatalf("the Work's thread in the executor's directory: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(old, "work", "thread.json")); err != nil || string(b) != "thread-1" {
		t.Fatalf("the old path doesn't lead there: %q %v", b, err)
	}
	if err := moveState(old, dir); err != nil {
		t.Fatalf("a second start: %v", err)
	}
	// The control: with the executor's directory there, nothing moves.
	other := filepath.Join(root, "other")
	if err := os.MkdirAll(filepath.Join(other, "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := moveState(other, dir); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(other); err != nil || !info.IsDir() {
		t.Fatalf("a directory moved over the executor's own: %v %v", info, err)
	}
}
