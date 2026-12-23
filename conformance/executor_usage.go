package conformance

import (
	"context"
	"fmt"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// What the model calls of each turn of a UsageFixture used, for its fake to
// report in its own tool's terms. The three input counts don't overlap: a
// tool whose input figure covers the cache is given their sum, UsageInput.
const (
	UsageUncached   = 700
	UsageCacheRead  = 200
	UsageCacheWrite = 100
	UsageInput      = UsageUncached + UsageCacheRead + UsageCacheWrite
	UsageOutput     = 50
)

// UsageFixture drives an executor that reports tokens through turns that
// each used the same. Executor makes an instance over the same state each
// time, as a host that restarted has. Requests are at least two turns of one
// Work on one conversation, each its own execution, and a tool that reports
// a conversation's running total must report one here.
type UsageFixture struct {
	Executor func() extension.Executor
	Requests []extension.RunRequest
}

// CheckExecutorUsage verifies that every turn reports the tokens it used
// itself, as extension.Usage defines them: InputTokens with the tokens read
// from and written to a cache, CachedTokens those read from it, and nothing
// of the conversation's earlier turns. A budget in tokens then means the
// same whichever executor is charged to it.
func CheckExecutorUsage(f UsageFixture) error {
	if len(f.Requests) < 2 {
		return fmt.Errorf("the usage fixture needs at least two turns")
	}
	for i, r := range f.Requests {
		h, err := f.Executor().Run(context.Background(), r)
		if err != nil {
			return err
		}
		result, err := h.Wait(context.Background())
		if err != nil {
			return err
		}
		if err := extension.ValidateResult(result); err != nil {
			return err
		}
		u := result.Usage
		for _, c := range []struct {
			name string
			got  *uint64
			want uint64
		}{{"input", u.InputTokens, UsageInput}, {"output", u.OutputTokens, UsageOutput}, {"cached", u.CachedTokens, UsageCacheRead}} {
			if c.got == nil {
				return fmt.Errorf("turn %d reports no %s tokens, want %d", i+1, c.name, c.want)
			}
			if *c.got != c.want {
				return fmt.Errorf("turn %d reports %d %s tokens, want %d", i+1, *c.got, c.name, c.want)
			}
		}
		if n := u.Amounts()["tokens"]; n != UsageInput+UsageOutput {
			return fmt.Errorf("turn %d charges budgets %v tokens, want %d", i+1, n, UsageInput+UsageOutput)
		}
	}
	return nil
}

// RunExecutorUsage runs CheckExecutorUsage as a test.
func RunExecutorUsage(t *testing.T, f UsageFixture) {
	t.Helper()
	if err := CheckExecutorUsage(f); err != nil {
		t.Fatal(err)
	}
}
