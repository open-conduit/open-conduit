package extension

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// The host reads only a regular file beneath the workspace: a link is
// followed within it and not out of it, a pipe is refused at once, and a
// file over the limit isn't read whole.
func TestReadWorkspaceFile(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(outside, "secret"), []byte("host"), 0o600))
	must(os.Mkdir(filepath.Join(root, "dir"), 0o700))
	must(os.WriteFile(filepath.Join(root, "dir", "file"), []byte("12345"), 0o600))
	must(os.Symlink("dir/file", filepath.Join(root, "inside")))
	must(os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "absolute")))
	rel, err := filepath.Rel(root, filepath.Join(outside, "secret"))
	must(err)
	must(os.Symlink(rel, filepath.Join(root, "relative")))
	must(os.Symlink(outside, filepath.Join(root, "linked")))
	must(syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600))
	for name, want := range map[string]string{"dir/file": "12345", "inside": "12345", "absolute": "", "relative": "", "linked/secret": "", "pipe": "", "dir": "", "../x": "", "none": ""} {
		type result struct {
			data []byte
			err  error
		}
		done := make(chan result, 1)
		go func() {
			data, err := ReadWorkspaceFile(root, name, 5)
			done <- result{data, err}
		}()
		select {
		case r := <-done:
			if string(r.data) != want || (r.err == nil) != (want != "") {
				t.Errorf("%s: %q %v, want %q", name, r.data, r.err, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the read never returned", name)
		}
	}
	if _, err := ReadWorkspaceFile(root, "dir/file", 4); !errors.Is(err, ErrFileTooLarge) {
		t.Errorf("over the limit: %v", err)
	}
}
