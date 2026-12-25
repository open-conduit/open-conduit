//go:build unix

package claudecode

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

const transcriptMessage = `{"type":"user","message":{"role":"user","content":"please fix"}}` + "\n"

// The agent can write to its transcripts, so the host reads only the start of
// a regular file. Each case that is refused has the message a regular file is
// believed for, so it is the file that is refused and not what it says.
func TestHasMessageReadsOnlyTheStartOfARegularFile(t *testing.T) {
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// after puts the message behind one line that ends at offset n.
	after := func(t *testing.T, path string, n int64) {
		f, err := os.Create(path)
		must(t, err)
		defer f.Close()
		must(t, f.Truncate(n-1))
		_, err = f.WriteAt([]byte("\n"+transcriptMessage), n-1)
		must(t, err)
	}
	for _, c := range []struct {
		name string
		make func(t *testing.T, path string)
		want bool
	}{
		{"a regular file", func(t *testing.T, path string) {
			must(t, os.WriteFile(path, []byte(`{"type":"session-owner"}`+"\n"+transcriptMessage), 0o600))
		}, true},
		{"a regular file with no message", func(t *testing.T, path string) {
			must(t, os.WriteFile(path, []byte(`{"type":"session-owner"}`+"\n"), 0o600))
		}, false},
		{"a link to a regular file", func(t *testing.T, path string) {
			target := path + ".target"
			must(t, os.WriteFile(target, []byte(transcriptMessage), 0o600))
			if !hasMessage(target) {
				t.Error("the link's target has no message of its own")
			}
			must(t, os.Symlink(target, path))
		}, false},
		{"a pipe with the message in it", func(t *testing.T, path string) {
			must(t, unix.Mkfifo(path, 0o600))
			f, err := os.OpenFile(path, os.O_RDWR, 0)
			must(t, err)
			t.Cleanup(func() { f.Close() })
			_, err = f.WriteString(transcriptMessage)
			must(t, err)
		}, false},
		// An open that waited for a writer would never return.
		{"a pipe nobody writes to", func(t *testing.T, path string) { must(t, unix.Mkfifo(path, 0o600)) }, false},
		{"a directory", func(t *testing.T, path string) { must(t, os.Mkdir(path, 0o700)) }, false},
		{"a message that ends at the limit", func(t *testing.T, path string) {
			after(t, path, firstMessageLimit-int64(len(transcriptMessage)))
		}, true},
		{"a message past the limit", func(t *testing.T, path string) { after(t, path, firstMessageLimit) }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "session.jsonl")
			c.make(t, path)
			if got := hasMessage(path); got != c.want {
				t.Errorf("has a message: %t, want %t", got, c.want)
			}
		})
	}
}

// An operator's own config directory is often a link, or has links in it.
func TestHasConversationFollowsALinkedDirectory(t *testing.T) {
	config, old, _ := movedHome(t)
	if err := os.WriteFile(TranscriptPath(config, old, movedSession), []byte(transcriptMessage), 0o600); err != nil {
		t.Fatal(err)
	}
	projects := filepath.Join(config, "projects")
	if err := os.Rename(projects, projects+"-elsewhere"); err != nil {
		t.Fatal(err)
	}
	if hasConversation(config, old, movedSession) {
		t.Error("a session was found with its directory gone")
	}
	if err := os.Symlink(projects+"-elsewhere", projects); err != nil {
		t.Fatal(err)
	}
	if !hasConversation(config, old, movedSession) {
		t.Error("a session wasn't found through a linked directory")
	}
}
