//go:build linux

package shell

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
)

// A process reaped between the open and the read of its /proc files fails
// the read with ESRCH, not ENOENT. readProcess must report it absent:
// an adopted segment that exits while Wait observes it is finished, not an
// executor error.
func TestProcGoneAfterReapBetweenOpenAndRead(t *testing.T) {
	for _, name := range []string{"stat", "cmdline"} {
		cmd := exec.Command("sleep", "60")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid), name))
		if err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatal(err)
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_, err = f.Read(make([]byte, 4096))
		f.Close()
		if err == nil || !procGone(err) {
			t.Fatalf("%s read after reap: %v is not reported gone", name, err)
		}
		if _, ok, err := readProcess(cmd.Process.Pid); ok || err != nil {
			t.Fatalf("reaped process: alive %v, err %v", ok, err)
		}
	}
	if _, err := os.ReadFile("/proc/0/stat"); !procGone(err) {
		t.Fatalf("missing /proc entry: %v is not reported gone", err)
	}
}

// TestScanSaysWhenItLeftOneOut (#1648): a scan that couldn't read a process
// says so, unless the process is another user's, which the kernel may hide.
func TestScanSaysWhenItLeftOneOut(t *testing.T) {
	own := os.Getpid()
	for _, c := range []struct{ fails, want error }{
		{syscall.EMFILE, syscall.EMFILE},
		{syscall.EACCES, nil},
		{syscall.EPERM, nil},
	} {
		list, err := scanWith(func(pid int) (procInfo, bool, error) {
			if pid == own {
				return procInfo{}, false, &os.PathError{Op: "open", Path: "/proc", Err: c.fails}
			}
			return procInfo{PID: pid}, true, nil
		})
		if !errors.Is(err, c.want) || slices.ContainsFunc(list, func(p procInfo) bool { return p.PID == own }) {
			t.Errorf("%v: %d processes, %v; want %v", c.fails, len(list), err, c.want)
		}
	}
}
