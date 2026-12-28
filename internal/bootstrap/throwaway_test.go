package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/cli"
)

// TestAThrowawayDaemonSendsNoUsageReports: the reports count installs by state
// directory, so the daemon dev and try start on a new one each time is told
// to send none, whatever else the command passes it.
func TestAThrowawayDaemonSendsNoUsageReports(t *testing.T) {
	for name, more := range map[string][]string{"dev": nil, "try": {"--no-updates", "--backup-interval", "0"}} {
		t.Run(name, func(t *testing.T) {
			d, err := newThrowaway(t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			defer d.close()
			if err := d.openLog(); err != nil {
				t.Fatal(err)
			}
			// In place of the daemon, a script that says what it was given.
			d.self = filepath.Join(d.root, "daemon")
			if err := os.WriteFile(d.self, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			d.serveArgs = more
			if err := d.start(context.Background()); err == nil {
				t.Fatal("a daemon that exits at once started")
			}
			out, err := os.ReadFile(d.log.Name())
			if err != nil {
				t.Fatal(err)
			}
			args := strings.Split(strings.TrimSpace(string(out)), "\n")
			at := slices.Index(args, "serve")
			if at < 0 || !slices.Contains(args[at:], "--no-telemetry") || !slices.Equal(args[len(args)-len(more):], more) {
				t.Fatalf("the daemon was started with %q", args)
			}
		})
	}
}

type namedSetup string

func (n namedSetup) SetupInfo() extension.SetupInfo { return extension.SetupInfo{Type: string(n)} }
func (namedSetup) Setup(context.Context, extension.SetupHost, []string) (extension.SetupResult, error) {
	return extension.SetupResult{}, nil
}

// TestTryPrefersTheDefaultAgent: with several agents ready, try picks Claude
// Code, whatever the others are called, and then goes by name.
func TestTryPrefersTheDefaultAgent(t *testing.T) {
	var trials []cli.Trial
	for _, name := range []string{"codex", "antigravity", "claude-code", "aider"} {
		trials = append(trials, cli.Trial{Setup: namedSetup(name)})
	}
	slices.SortStableFunc(trials, compareTrials)
	var got []string
	for _, tr := range trials {
		got = append(got, tr.Setup.SetupInfo().Type)
	}
	if want := []string{"claude-code", "aider", "antigravity", "codex"}; !slices.Equal(got, want) {
		t.Fatalf("tried in the order %q, want %q", got, want)
	}
}
