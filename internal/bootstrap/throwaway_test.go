package bootstrap

import (
	"context"
	"slices"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/cli"
)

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
