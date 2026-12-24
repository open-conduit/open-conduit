//go:build unix

// Package pipetest makes the pipe a host gives a process as its stdin, and
// tells how it is being read.
package pipetest

import (
	"os"
	"syscall"
	"testing"
	"time"
)

// Blocking returns a pipe whose read end is in blocking mode, as a process
// finds its stdin. Both ends are closed when the test ends.
func Blocking(t testing.TB) (r, w *os.File) {
	t.Helper()
	var fds [2]int
	syscall.ForkLock.RLock()
	err := syscall.Pipe(fds[:])
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	r, w = os.NewFile(uintptr(fds[0]), "stdin"), os.NewFile(uintptr(fds[1]), "host")
	t.Cleanup(func() { _ = w.Close(); _ = r.Close() })
	if NonBlocking(t, r) {
		t.Fatal("the pipe started in non-blocking mode")
	}
	return r, w
}

// NonBlocking reports whether f's pipe is in non-blocking mode, through
// whichever descriptor it was put there.
func NonBlocking(t testing.TB, f *os.File) bool {
	t.Helper()
	conn, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var fd int
	var dupErr error
	if err := conn.Control(func(own uintptr) { fd, dupErr = syscall.Dup(int(own)) }); err != nil || dupErr != nil {
		t.Fatal(err, dupErr)
	}
	// os.NewFile polls a descriptor only if it is already non-blocking,
	// and only a polled file takes a deadline.
	probe := os.NewFile(uintptr(fd), "probe")
	defer probe.Close()
	return probe.SetReadDeadline(time.Time{}) == nil
}
