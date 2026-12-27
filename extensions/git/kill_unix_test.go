//go:build !windows

package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A process run from inside the workspace by a global binary names no path in
// its command line, and what it starts may move elsewhere: both have to go. So
// does one that runs elsewhere and is given the workspace's path, as git that is
// still making it for a daemon that was killed.
func TestKillWithinFindsProcessesByWorkingDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wt")
	_ = os.MkdirAll(filepath.Join(path, "sub"), 0o755)
	outside := t.TempDir()
	other := exec.Command("sleep", "60")
	other.Dir = outside
	parent := exec.Command("sh", "-c", `(cd / && exec sleep 61) & echo $! > child.pid; wait`)
	parent.Dir = filepath.Join(path, "sub")
	making := exec.Command("sh", "-c", "sleep 62; :", "making", path)
	making.Dir = outside
	for _, c := range []*exec.Cmd{other, parent, making} {
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { _ = c.Wait() }()
	}
	defer func() { _ = other.Process.Kill() }()
	var child int
	for i := 0; i < 100 && child == 0; i++ {
		time.Sleep(20 * time.Millisecond)
		data, _ := os.ReadFile(filepath.Join(path, "sub", "child.pid"))
		child, _ = strconv.Atoi(strings.TrimSpace(string(data)))
	}
	if child == 0 {
		t.Fatal("the child never started")
	}
	time.Sleep(100 * time.Millisecond) // let the child cd out
	killWithin(path)
	time.Sleep(100 * time.Millisecond) // the parent is reaped by its Wait
	if alive(parent.Process.Pid) {
		t.Error("the process sitting in the workspace survived")
	}
	if alive(child) {
		t.Error("its child, which had moved out of the workspace, survived")
	}
	if alive(making.Process.Pid) {
		t.Error("a process given the workspace's path survived")
	}
	if !alive(other.Process.Pid) {
		t.Error("a process outside the workspace was killed")
	}
}

// A process is listed before what it started, though both were found in the
// workspace and whichever was found first: one whose child is stopped before it
// can end by itself, as a shell that waits for the child does.
func TestWithDescendantsListsParentsFirst(t *testing.T) {
	parents := map[int]int{10: 1, 20: 10, 30: 20, 40: 30}
	for range 50 { // a map's order changes from one reading to the next
		if got := withDescendants(map[int]bool{30: true, 10: true, 20: true}, parents); !slices.Equal(got, []int{10, 20, 30, 40}) {
			t.Fatalf("listed %v, want parents first", got)
		}
	}
	// A table read while processes came and went may hold a loop, or lack one.
	got := withDescendants(map[int]bool{50: true, 60: true, 70: true}, map[int]int{50: 60, 60: 50})
	if slices.Sort(got); !slices.Equal(got, []int{50, 60, 70}) {
		t.Fatalf("listed %v, want every root once", got)
	}
}

// A process that starts another as it is stopped leaves one that wasn't there
// when the workspace's processes were listed, as srt does when it is stopped
// while starting its command. That one has to go too.
func TestKillWithinFindsWhatStartsWhileItStops(t *testing.T) {
	path := t.TempDir()
	parent := exec.Command("sh", "-c", `trap 'sleep 63 & echo $! > late.tmp; mv late.tmp late.pid; exit' TERM; sleep 64 & : > ready; wait`)
	parent.Dir = path
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := make(chan struct{})
	go func() { _ = parent.Wait(); close(reaped) }()
	for deadline := time.Now().Add(30 * time.Second); !exists(filepath.Join(path, "ready")); {
		if time.Now().After(deadline) {
			t.Fatal("the process never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !inUse(path) {
		t.Fatal("the process was not found in the workspace")
	}
	killWithin(path)
	<-reaped
	data, err := os.ReadFile(filepath.Join(path, "late.pid"))
	if err != nil {
		t.Fatal("nothing was started while the process stopped:", err)
	}
	late, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(late, syscall.SIGKILL) }()
	if inUse(path) {
		t.Fatal("what the process started as it stopped is still running")
	}
}
