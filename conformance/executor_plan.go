package conformance

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// PlanFixture drives an executor whose provider says on the way how much of
// the account's plan is used (extension.Result.Plan) through three turns.
type PlanFixture struct {
	Executor func() extension.Executor
	// Told is a turn whose provider gives Want, in any order. Silent is one
	// whose provider gives no figures, as with an API key, and Odd is Told
	// again with figures nobody could read: text for numbers, say.
	Told, Silent, Odd extension.RunRequest
	Want              []extension.PlanWindow
}

// CheckPlanUsage verifies that a turn reports what it was told of its plan and
// when, that one told nothing reports nothing rather than 0%, and that figures
// it can't read cost those figures and not the turn.
func CheckPlanUsage(f PlanFixture) error {
	run := func(r extension.RunRequest) (extension.Result, error) {
		h, err := f.Executor().Run(context.Background(), r)
		if err != nil {
			return extension.Result{}, err
		}
		result, err := h.Wait(context.Background())
		if err != nil {
			return result, err
		}
		return result, extension.ValidateResult(result)
	}
	told, err := run(f.Told)
	if err != nil {
		return err
	}
	if told.Plan == nil {
		return fmt.Errorf("a turn told how much of its plan is used reports nothing")
	}
	if clean, ok := told.Plan.Clean(told.Plan.ReadAt); !ok || len(clean.Windows) != len(told.Plan.Windows) {
		return fmt.Errorf("the reading %s has parts the host can't keep", asJSON(told.Plan))
	}
	got := map[string]string{}
	for _, w := range told.Plan.Windows {
		got[w.ID] = asJSON(w)
	}
	for _, w := range f.Want {
		if want := asJSON(w); got[w.ID] != want {
			return fmt.Errorf("the reading has %q for %s, want %s", got[w.ID], w.ID, want)
		}
	}
	if len(got) != len(f.Want) {
		return fmt.Errorf("the reading %s has windows the turn wasn't told of", asJSON(told.Plan))
	}
	silent, err := run(f.Silent)
	if err != nil {
		return err
	}
	if silent.Plan != nil {
		return fmt.Errorf("a turn told nothing of a plan reports %s", asJSON(silent.Plan))
	}
	odd, err := run(f.Odd)
	if err != nil {
		return fmt.Errorf("figures that can't be read cost the turn: %w", err)
	}
	if odd.Outcome.Kind != told.Outcome.Kind {
		return fmt.Errorf("figures that can't be read made a %s turn %s", told.Outcome.Kind, odd.Outcome.Kind)
	}
	if odd.Plan != nil {
		return fmt.Errorf("figures that can't be read were reported as %s", asJSON(odd.Plan))
	}
	return nil
}

func asJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return err.Error()
	}
	return string(b)
}

// RunPlanUsage runs CheckPlanUsage as a test.
func RunPlanUsage(t *testing.T, f PlanFixture) {
	t.Helper()
	if err := CheckPlanUsage(f); err != nil {
		t.Fatal(err)
	}
}
