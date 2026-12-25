//go:build unix

package claudecode

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/storage"
)

// commandGuard is the part of the wrapper that keeps a stop from before the
// command started from being lost.
const commandGuard = `(
trap - HUP INT TERM
if [ -e "$d/stop.json" ]; then exit 143; fi
exec "$@"
)
`

// stopBeforeCommand runs a segment under script, with an mv that holds it once
// its PID is published: after the trap is set, before the command starts. It
// stops the segment there and reports whether the command ran, and the exit
// the wrapper recorded. The executor's clock stands still, so nothing but the
// stop's SIGTERM ends the segment.
func stopBeforeCommand(t *testing.T, script string) (ran bool, exit string) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, now := t.TempDir(), time.Now()
	e, err := New(Options{StateDir: filepath.Join(root, "state"), Store: struct{ storage.Store }{}, Now: func() time.Time { return now }})
	must(err)
	rn := e.segment("exec-early", "0123456789abcdef0123456789abcdef")
	rn.epoch = 1
	must(recordExecution(filepath.Dir(rn.dir), rn.id))
	must(rn.makeSegment())
	mv, err := exec.LookPath("mv")
	must(err)
	bin, held, command := filepath.Join(root, "bin"), filepath.Join(root, "held"), filepath.Join(root, "ran")
	must(os.Mkdir(bin, 0o700))
	must(os.WriteFile(filepath.Join(bin, "mv"), []byte("#!/bin/sh\n"+mv+` "$@" || exit 1
case "$*" in *pid.tmp*) : > "$HELD"; exec sleep 60 ;; esac
`), 0o700))
	cmd := exec.Command("/bin/sh", "-c", script, marker+rn.nonce, rn.records, "/bin/sh", "-c", `: > "$RAN"`)
	cmd.Env = append(os.Environ(), "HELD="+held, "RAN="+command, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	detach(cmd)
	must(cmd.Start())
	rn.pid, rn.done = cmd.Process.Pid, make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(rn.done)
	}()
	t.Cleanup(func() {
		select {
		case <-rn.done:
		default:
			_ = signalGroup(rn.pid, sigKill)
		}
	})
	e.register(rn)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for !exists(held) {
		must(sleep(ctx, 5*time.Millisecond))
	}
	must(e.Stop(ctx, rn.id, 1))
	b, err := os.ReadFile(filepath.Join(rn.records, "exit"))
	if err != nil {
		t.Fatalf("the wrapper recorded no exit: %v", err)
	}
	return exists(command), strings.TrimSpace(string(b))
}

// TestStopBeforeCommandEndsRun (#1480): a stop that lands once the wrapper
// has set its trap and before it starts the command ends the run there,
// recorded as ended by SIGTERM.
func TestStopBeforeCommandEndsRun(t *testing.T) {
	ran, exit := stopBeforeCommand(t, wrapper)
	if ran {
		t.Fatal("the command started after the stop")
	}
	if exit != "143" {
		t.Fatalf("recorded exit = %q, want 143", exit)
	}
}

// The negative control: without the guard the trap absorbs that stop and the
// command runs as if it had never been sent.
func TestStopBeforeUnguardedCommandIsNegativeControl(t *testing.T) {
	if !strings.Contains(wrapper, commandGuard) {
		t.Fatal("the wrapper's command guard moved")
	}
	if ran, _ := stopBeforeCommand(t, strings.Replace(wrapper, commandGuard, "\"$@\"\n", 1)); !ran {
		t.Fatal("the unguarded wrapper didn't run the command; the control doesn't reach the window")
	}
}
