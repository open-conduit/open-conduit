//go:build unix

package pipe_test

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/protocol/internal/pipetest"
	"github.com/open-conduit/open-conduit/protocol/pipe"
)

// A blocking pipe is read through the poller, with nothing lost and its end
// still seen, on a descriptor no child process inherits.
func TestReaderPollsABlockingPipe(t *testing.T) {
	in, w := pipetest.Blocking(t)
	if _, err := w.WriteString("before "); err != nil {
		t.Fatal(err)
	}
	r, ok := pipe.Reader(in).(*os.File)
	if !ok || r == in {
		t.Fatal("the pipe is still read in blocking mode")
	}
	defer r.Close()
	if err := r.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("the reader is not in the poller: %v", err)
	}
	conn, err := r.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var flags uintptr
	var errno syscall.Errno
	if err := conn.Control(func(fd uintptr) { flags, _, errno = syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_GETFD, 0) }); err != nil || errno != 0 {
		t.Fatal(err, errno)
	}
	if flags&syscall.FD_CLOEXEC == 0 {
		t.Error("a child process would inherit the reader's descriptor")
	}
	if _, err := w.WriteString("after"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(r); err != nil || string(got) != "before after" {
		t.Fatalf("read %q, %v", got, err)
	}
}

// What the poller can't take, or already has, is read as it is.
func TestReaderLeavesTheRestAlone(t *testing.T) {
	polled, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer polled.Close()
	defer w.Close()
	path := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for name, r := range map[string]io.Reader{"no file": strings.NewReader("x"), "a file": file, "a polled pipe": polled} {
		if pipe.Reader(r) != r {
			t.Errorf("%s: read through something else", name)
		}
	}
}

// macOS never tells the poller that a named pipe's writers have gone, so
// there one stays in blocking mode. Elsewhere it is a pipe like any other.
func TestReaderSeesTheEndOfANamedPipe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	// Opened for both, so that neither end waits for the other to open.
	both, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer both.Close()
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	in := os.NewFile(uintptr(fd), path)
	defer in.Close()
	r := pipe.Reader(in)
	if left := r == io.Reader(in); left != (runtime.GOOS == "darwin") {
		t.Fatalf("read as it is: %v", left)
	}
	if _, err := both.WriteString("line"); err != nil {
		t.Fatal(err)
	}
	if err := both.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(r); err != nil || string(got) != "line" {
		t.Fatalf("read %q, %v", got, err)
	}
}
