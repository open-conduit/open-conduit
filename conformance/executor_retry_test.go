package conformance_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/conformance/reference"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// retryingExecutor fails its first run, which says it took in names, and
// keeps what remember says for the next.
type retryingExecutor struct {
	reference.Executor
	names    []domain.ID
	remember bool
	shown    []domain.ID
}

func (e *retryingExecutor) Run(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
	e.Result = extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}
	if r.Execution.ID == "one" {
		e.Result = extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed}, ConsumedInputs: e.names}
	} else if !e.remember {
		e.shown = nil
	}
	for _, in := range r.Inputs {
		e.shown = append(e.shown, in.ID)
	}
	return e.Executor.Run(ctx, r)
}

// TestRetryInput: the case accepts an executor that has what it names, and
// one that names nothing, and refuses one that loses an input or makes one up.
func TestRetryInput(t *testing.T) {
	first := usageRequest("one")
	first.Inputs = []domain.Event{{ID: "asked", Type: "fixture.message"}, {ID: "more", Type: "fixture.message"}}
	for _, c := range []struct {
		name     string
		names    []domain.ID
		remember bool
		want     string
	}{
		{"has what it names", []domain.ID{"asked", "more"}, true, ""},
		{"can't say", nil, true, ""},
		{"remembers nothing and says so", nil, false, ""},
		{"names what it forgets", []domain.ID{"asked"}, false, "input asked was lost"},
		{"names what it wasn't given", []domain.ID{"other"}, true, "took in other, which it was never given"},
	} {
		e := &retryingExecutor{names: c.names, remember: c.remember}
		err := conformance.CheckRetryInput(conformance.RetryInputFixture{Executor: func() extension.Executor { return e }, First: first, Retry: usageRequest("two"),
			Shown: func(ev domain.Event) (int, error) {
				if slices.Contains(e.shown, ev.ID) {
					return 1, nil
				}
				return 0, nil
			}})
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}
