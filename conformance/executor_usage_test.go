package conformance_test

import (
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/conformance/reference"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// TestExecutorUsage: the usage case accepts an executor that reports each
// turn's own tokens and refuses the ways one gets them wrong.
func TestExecutorUsage(t *testing.T) {
	check := func(usage func(turn uint64) (in, out, cached uint64)) error {
		turn := uint64(0)
		return conformance.CheckExecutorUsage(conformance.UsageFixture{
			Executor: func() extension.Executor {
				turn++
				in, out, cached := usage(turn)
				return &reference.Executor{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted},
					Usage: extension.Usage{InputTokens: &in, OutputTokens: &out, CachedTokens: &cached}}}
			},
			Requests: []extension.RunRequest{usageRequest("one"), usageRequest("two")},
		})
	}
	if err := check(func(uint64) (uint64, uint64, uint64) { return 1000, 50, 200 }); err != nil {
		t.Fatalf("the control was refused: %v", err)
	}
	for _, c := range []struct {
		name  string
		usage func(uint64) (uint64, uint64, uint64)
		want  string
	}{
		{"cache writes left out", func(uint64) (uint64, uint64, uint64) { return 900, 50, 200 }, "turn 1 reports 900 input"},
		{"only uncached input", func(uint64) (uint64, uint64, uint64) { return 700, 50, 200 }, "turn 1 reports 700 input"},
		{"cache writes counted as cached", func(uint64) (uint64, uint64, uint64) { return 1000, 50, 300 }, "turn 1 reports 300 cached"},
		{"running total", func(n uint64) (uint64, uint64, uint64) { return n * 1000, n * 50, n * 200 }, "turn 2 reports 2000 input"},
	} {
		if err := check(c.usage); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

func usageRequest(id string) extension.RunRequest {
	return extension.RunRequest{Work: domain.Work{ID: "work"}, Execution: domain.Execution{ID: domain.ID(id), WorkID: "work"},
		PersistRecovery: func(domain.Payload) error { return nil }}
}
