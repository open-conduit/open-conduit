package extension

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// The host lists only a directory beneath the workspace, and no more of it than
// it asked for: a link out of it, a file and a pipe are refused at once.
func TestReadWorkspaceDir(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(outside, "secret"), nil, 0o600))
	must(os.MkdirAll(filepath.Join(root, "dir", "sub"), 0o700))
	for _, name := range []string{"b", "a", "c"} {
		must(os.WriteFile(filepath.Join(root, "dir", name), nil, 0o600))
	}
	must(os.Mkdir(filepath.Join(root, "empty"), 0o700))
	must(os.Symlink("dir", filepath.Join(root, "inside")))
	must(os.Symlink(outside, filepath.Join(root, "linked")))
	must(syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600))
	for name, want := range map[string]string{"dir": "a b c sub", "inside": "a b c sub", "empty": "", "linked": "refused", "pipe": "refused", "dir/a": "refused", "../x": "refused", "none": "refused"} {
		done := make(chan string, 1)
		go func() {
			entries, err := ReadWorkspaceDir(root, name, 10)
			names := make([]string, 0, len(entries))
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			if err != nil {
				names = append(names, "refused")
			}
			done <- strings.Join(names, " ")
		}()
		select {
		case got := <-done:
			if got != want {
				t.Errorf("%s: %q, want %q", name, got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the read never returned", name)
		}
	}
	if entries, err := ReadWorkspaceDir(root, "dir", 2); err != nil || len(entries) != 2 {
		t.Errorf("limited to 2: %d entries, %v", len(entries), err)
	}
}

// What an execution left in its directory never has the host write or remove
// anything outside it: a link in a file's way, or its directory's, is replaced.
func TestWriteWorkspaceFilesStaysBeneathTheRoot(t *testing.T) {
	outside := t.TempDir()
	keep := func(name string) string { return filepath.Join(outside, name) }
	for _, name := range []string{"target", "dir/file"} {
		if err := os.MkdirAll(filepath.Dir(keep(name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keep(name), []byte("theirs"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	if err := WriteWorkspaceFiles(root, nil, map[string]string{"RULES.md": "one", "rules/old.md": "old", "rules/sub/a.md": "a"}); err != nil {
		t.Fatal(err)
	}
	for name, to := range map[string]string{"linked.md": keep("target"), "linkdir": keep("dir"), "rules/away": keep("dir")} {
		if err := os.Symlink(to, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "adir"), 0o700); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"RULES.md": "two", "linked.md": "ours", "linkdir/file": "ours", "adir": "a file now"}
	if err := WriteWorkspaceFiles(root, []string{"rules/", "never/there", "RULES.md/below", "linkdir/file"}, want); err != nil {
		t.Fatal(err)
	}
	for name, text := range want {
		if got, err := ReadWorkspaceFile(root, name, 100); err != nil || string(got) != text {
			t.Errorf("%s holds %q (%v), want %q", name, got, err, text)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, "rules")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old files are still there: %v", err)
	}
	for _, name := range []string{"target", "dir/file"} {
		if got, err := os.ReadFile(keep(name)); err != nil || string(got) != "theirs" {
			t.Errorf("%s outside the directory now holds %q (%v)", name, got, err)
		}
	}
	for _, name := range []string{"../out", "/abs", ".", ""} {
		if err := WriteWorkspaceFiles(root, nil, map[string]string{name: "x"}); err == nil {
			t.Errorf("it wrote %q", name)
		}
	}
}

func TestResourceFiles(t *testing.T) {
	names := []string{"RULES.md", "docs/a b.md", "rules/", "RULES.md",
		"", "/", ".", "./", "../x", "a/../b", "/etc/passwd", "a//b", "a\nb", `a\b`, "\xff"}
	if got := ResourceFileNames(names); !slices.Equal(got, []string{"RULES.md", "docs/a b.md", "rules/"}) {
		t.Errorf("kept %q", got)
	}
	asked := []string{"RULES.md", "rules/"}
	for name, tc := range map[string]struct {
		got map[string]string
		ok  bool
	}{
		"what was asked for":  {map[string]string{"RULES.md": "x", "rules/a/b.md": "y"}, true},
		"nothing":             {nil, true},
		"another file":        {map[string]string{"SECRETS": "x"}, false},
		"beside a directory":  {map[string]string{"rules2/a": "x"}, false},
		"a directory":         {map[string]string{"rules/": "x"}, false},
		"out of a directory":  {map[string]string{"rules/../../x": "x"}, false},
		"not text":            {map[string]string{"RULES.md": "\xff"}, false},
		"more than there may": {map[string]string{"RULES.md": strings.Repeat("x", MaxResourceFiles+1)}, false},
	} {
		if err := CheckResourceFiles(asked, tc.got); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// An agent with no workspace is told whether it was given the project's
// instructions, once: a session that carries on knows.
func TestAskNoteSaysWhetherItHasTheInstructions(t *testing.T) {
	r := Resource{Unmade: true, Snapshot: "v1"}
	given, unread := "You have been given the project's own instructions", "instructions couldn't be read"
	if note := r.AskNote(false); strings.Contains(note, given) || strings.Contains(note, unread) || !strings.Contains(note, "`v1`") {
		t.Errorf("a project with none: %q", note)
	}
	r.Files = map[string]string{"RULES.md": "x"}
	if note := r.AskNote(false); !strings.Contains(note, given) {
		t.Errorf("one with some: %q", note)
	}
	if r.Files, r.Unread = nil, true; !strings.Contains(r.AskNote(false), unread) {
		t.Errorf("some that couldn't be read: %q", r.AskNote(false))
	}
	if note := r.AskNote(true); note != "" {
		t.Errorf("a session that carries on is told %q", note)
	}
}
