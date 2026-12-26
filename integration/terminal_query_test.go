package integration_test

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

// A command asks its terminal nothing. A library that did so as the binary
// started held every command until the terminal answered, for five seconds on
// one that never does (#1736).
func TestCommandsAskTheTerminalNothing(t *testing.T) {
	bin := daemonBinary(t)
	// Not the test's environment: CI and a dumb TERM both stop such a query.
	env := []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH"), "TERM=xterm-256color"}
	for _, args := range [][]string{{"--version"}, {"help"}, {"doctor", "--help"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			command := func() *exec.Cmd {
				cmd := exec.CommandContext(ctx, bin, args...)
				cmd.Env = env
				return cmd
			}
			piped, err := command().CombinedOutput()
			if err != nil || len(piped) == 0 {
				t.Fatalf("piped: %v\n%s", err, piped)
			}
			cmd := command()
			terminal, err := pty.Start(cmd)
			if err != nil {
				t.Fatal(err)
			}
			defer terminal.Close()
			// Reading a terminal its last process has left ends in EIO on Linux.
			shown, _ := io.ReadAll(terminal)
			if err := cmd.Wait(); err != nil {
				t.Fatalf("on a terminal: %v\n%q", err, shown)
			}
			if got := strings.ReplaceAll(string(shown), "\r\n", "\n"); got != string(piped) {
				t.Errorf("on a terminal it printed\n%q\nand piped\n%q", got, piped)
			}
		})
	}
}
