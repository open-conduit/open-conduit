package integration_test

import (
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// underTempDirCheck runs script under scripts/check-temp-dir.sh, which make
// test-unit and test-integration run under.
func underTempDirCheck(script string) (string, error) {
	cmd := exec.Command("scripts/check-temp-dir.sh", "sh", "-c", script)
	cmd.Dir = ".."
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// scripts/check-temp-dir.sh fails a command that leaves anything in the temp
// directory and passes one that doesn't (#445).
func TestCheckTempDirScript(t *testing.T) {
	if out, err := underTempDirCheck(`d=$(mktemp -d); touch "$d/x"; rm -rf "$d"`); err != nil {
		t.Fatalf("a command that cleans up failed the check: %v\n%s", err, out)
	}
	// Negative control: a leaked directory fails the check and is named.
	out, err := underTempDirCheck(`mkdir "$TMPDIR/oc-leaked-bin-1"`)
	if err == nil || !strings.Contains(out, "oc-leaked-bin-1") {
		t.Fatalf("a leaked directory passed the check (%v):\n%s", err, out)
	}
	// A failing command keeps its own exit status.
	if _, err = underTempDirCheck(`exit 3`); err == nil {
		t.Fatal("a failing command passed the check")
	} else if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 3 {
		t.Fatalf("a command exiting 3 gave %v", err)
	}
}

// It also fails a command that leaves a process waiting for a file in a folder
// that has gone, names the process and stops it (#1667). One that ends soon
// after the command does is no leak.
func TestCheckTempDirScriptFindsProcesses(t *testing.T) {
	// Not mktemp, which ignores TMPDIR on macOS.
	const wait = `d=$TMPDIR/oc-gone; mkdir "$d"; sh -c 'i=0; while [ ! -e "$0" ] && [ $i -lt %N ]; do i=$((i+1)); sleep 0.05; done' "$d/oc-leaked-wait" >/dev/null 2>&1 & rm -rf "$d"`
	if out, err := underTempDirCheck(strings.Replace(wait, "%N", "10", 1)); err != nil {
		t.Fatalf("a process that was ending failed the check: %v\n%s", err, out)
	}
	out, err := underTempDirCheck(strings.Replace(wait, "%N", "2400", 1))
	if err == nil || !strings.Contains(out, "left running by") {
		t.Fatalf("a leaked process passed the check (%v):\n%s", err, out)
	}
	pid := 0
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) > 1 && strings.HasSuffix(line, "/oc-leaked-wait") {
			pid, _ = strconv.Atoi(f[0])
		}
	}
	if pid <= 1 {
		t.Fatalf("the leaked process isn't named:\n%s", out)
	}
	waitUntil(t, "the leaked process to be stopped", func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
}
