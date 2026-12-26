//go:build unix

package claudecode

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runWrapperStoppedAtPID runs wrapper as a task's wrapper does, with an mv
// that signals the group with SIGTERM the moment the pid is published: the
// earliest a stop can reach the task (taskLeader reads the pid first). It
// reports whether the wrapper recorded an exit.
func runWrapperStoppedAtPID(t *testing.T, wrapper string) bool {
	t.Helper()
	dir, bin := t.TempDir(), t.TempDir()
	mv, err := exec.LookPath("mv")
	if err != nil {
		t.Fatal(err)
	}
	stub := "#!/bin/sh\n" + mv + " \"$@\" || exit 1\ncase \"$*\" in *pid.tmp*) kill -TERM 0 ;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "mv"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", wrapper, taskMarker+"test", dir, "/bin/sh", "-c", "exit 0")
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	detach(cmd)
	_ = cmd.Run()
	if _, err := os.Stat(filepath.Join(dir, "pid")); err != nil {
		t.Fatalf("the wrapper published no pid: %v", err)
	}
	return exists(filepath.Join(dir, "exit"))
}

// A stop that reaches the task as soon as its pid is published still ends
// with an exit recorded, so the sweep announces it stopped, never lost
// (#794).
func TestTaskWrapperTrapsBeforePublishingPID(t *testing.T) {
	if !runWrapperStoppedAtPID(t, wrapper) {
		t.Fatal("a stop at the published pid ended the wrapper before it recorded an exit")
	}
}

// The negative control: a wrapper that publishes its pid before trapping
// is ended by that stop and records nothing.
func TestTaskWrapperPIDBeforeTrapIsNegativeControl(t *testing.T) {
	const trap = "trap ':' HUP INT TERM\n"
	lines := strings.SplitAfter(wrapper, "\n")
	if len(lines) < 3 || lines[1] != trap || !strings.Contains(lines[2], "/pid") {
		t.Fatalf("the wrapper's opening lines moved: %q", lines[:min(3, len(lines))])
	}
	lines[1], lines[2] = lines[2], lines[1]
	if runWrapperStoppedAtPID(t, strings.Join(lines, "")) {
		t.Fatal("the pid-first wrapper recorded an exit; the control doesn't reach the window")
	}
}

// runWrapperStoppedBeforeCommand runs wrapper with an mv that, once the pid
// is published, stops the task the way stopTask does: stop.json first, then
// SIGTERM to the group. It reports whether the command ran, and the exit
// the wrapper recorded.
func runWrapperStoppedBeforeCommand(t *testing.T, wrapper string) (ran bool, exit string) {
	t.Helper()
	dir, bin := t.TempDir(), t.TempDir()
	mv, err := exec.LookPath("mv")
	if err != nil {
		t.Fatal(err)
	}
	stub := "#!/bin/sh\n" + mv + " \"$@\" || exit 1\ncase \"$*\" in *pid.tmp*) : > \"$TASK_DIR/stop.json\"; kill -TERM 0 ;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "mv"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", wrapper, taskMarker+"test", dir, "/bin/sh", "-c", `: > "$TASK_DIR/ran"`)
	cmd.Env = append(os.Environ(), "TASK_DIR="+dir, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	detach(cmd)
	_ = cmd.Run()
	b, err := os.ReadFile(filepath.Join(dir, "exit"))
	if err != nil {
		t.Fatalf("the wrapper recorded no exit: %v", err)
	}
	return exists(filepath.Join(dir, "ran")), strings.TrimSpace(string(b))
}

// A stop landing after the pid is published and before the command starts
// ends the task there, recorded as ended by SIGTERM (#866).
func TestTaskWrapperStopBeforeCommandEndsTask(t *testing.T) {
	ran, exit := runWrapperStoppedBeforeCommand(t, wrapper)
	if ran {
		t.Fatal("the command started after the stop")
	}
	if exit != "143" {
		t.Fatalf("recorded exit = %q, want 143", exit)
	}
}

// The negative control: without the guard the trap absorbs that stop and
// the command runs as if it had never been sent.
func TestTaskWrapperUnguardedCommandIsNegativeControl(t *testing.T) {
	if !strings.Contains(wrapper, commandGuard) {
		t.Fatal("the wrapper's command guard moved")
	}
	ran, _ := runWrapperStoppedBeforeCommand(t, strings.Replace(wrapper, commandGuard, "\"$@\"\n", 1))
	if !ran {
		t.Fatal("the unguarded wrapper didn't run the command; the control doesn't reach the window")
	}
}

// TestTaskNotYetIdentifiedIsNotLost (#1318): a sweep that finds a task's
// process showing no command line leaves the task running for the next one,
// and a stop says it couldn't be delivered.
func TestTaskNotYetIdentifiedIsNotLost(t *testing.T) {
	bare := func(pid int) (procInfo, bool, error) { return procInfo{PID: pid, PGID: pid, Bare: true}, true, nil }
	now := time.Now()
	e := &Executor{o: Options{StateDir: t.TempDir(), Now: func() time.Time { return now }}, procs: processTable{read: bare, pause: func(time.Duration) {}}}
	task := taskRecord{ID: "t1", Nonce: "n", State: TaskRunning, Started: now.Add(-time.Hour), Deadline: now.Add(time.Hour)}
	if err := os.MkdirAll(e.taskDir(task.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.taskDir(task.ID), "pid"), []byte("4242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ended, signaled := e.observeTask(task, now, false); ended != nil || signaled {
		t.Errorf("the sweep ended the task (%+v) or signaled it (%t)", ended, signaled)
	}
	if err := e.stopTask(task, TaskStopped); !errors.Is(err, errUnidentified) {
		t.Errorf("stopTask: %v", err)
	}
	// Nor is one whose PID can't be read (#1648).
	pid := filepath.Join(e.taskDir(task.ID), "pid")
	if err := errors.Join(os.Rename(pid, pid+".away"), os.Mkdir(pid, 0o700)); err != nil {
		t.Fatal(err)
	}
	if ended, signaled := e.observeTask(task, now, false); ended != nil || signaled {
		t.Errorf("with its PID unreadable, the sweep ended the task (%+v) or signaled it (%t)", ended, signaled)
	}
	if err := errors.Join(os.Remove(pid), os.Rename(pid+".away", pid)); err != nil {
		t.Fatal(err)
	}
	// Gone is still lost.
	e.procs.read = func(int) (procInfo, bool, error) { return procInfo{}, false, nil }
	if err := os.Remove(filepath.Join(e.taskDir(task.ID), "stop.json")); err != nil {
		t.Fatal(err)
	}
	if ended, _ := e.observeTask(task, now, false); ended == nil || ended.State != TaskLost {
		t.Errorf("a task whose process is gone: %+v", ended)
	}
}
