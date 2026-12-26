//go:build unix

package antigravity

import (
	"io"
	"os/exec"
	"testing"
	"time"
)

// TestSignalGroupWithOnlyAnExitedMember: a group whose last member has exited
// and is not reaped yet has nobody left to signal, so a stop that lands then
// is done, not failed. macOS answers that signal with EPERM, which a group
// with a running member must still be able to say.
func TestSignalGroupWithOnlyAnExitedMember(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "read line")
	detach(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Until this Wait the shell stays unreaped, the only member of its group.
	defer func() { _ = cmd.Wait() }()
	defer in.Close()
	pid := cmd.Process.Pid
	if !groupRuns(pid) {
		t.Fatal("a group whose leader waits for input doesn't count as running")
	}
	// The shell reads the end of its input and exits, closing its output.
	if err := in.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, out); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(15 * time.Second); ; {
		_, running, err := hostProcesses.inspect(pid)
		if err != nil {
			t.Fatal(err)
		}
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the shell never exited")
		}
	}
	if groupRuns(pid) {
		t.Fatal("a group with only an exited member counts as running")
	}
	if err := signalGroup(pid, sigTerm); err != nil {
		t.Fatalf("signaling a group with only an exited member: %v", err)
	}
}
