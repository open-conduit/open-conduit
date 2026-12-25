package conformance

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// RetryInputFixture drives an executor through an attempt that fails and the
// attempt that retries it. Executor makes an instance over the same state
// each time, as a host that restarted has. First has Inputs and its turn
// fails, before or after it takes them in. Retry is the same Work's next
// attempt; the check fills in its Trigger and Inputs. Shown is how often the
// retry's turn has been shown an Event: in what it was given, and in the
// conversation or anything else it goes on from.
type RetryInputFixture struct {
	Executor     func() extension.Executor
	First, Retry extension.RunRequest
	Shown        func(domain.Event) (int, error)
}

// CheckRetryInput verifies that no input is lost to a failed attempt. Core
// gives a retry the inputs the failed result didn't name in ConsumedInputs,
// so an executor names one only when its next attempt still has it, and
// never an Event it wasn't given. Being shown an input twice is allowed: an
// executor that can't tell what its turn took in doesn't name it.
func CheckRetryInput(f RetryInputFixture) error {
	if len(f.First.Inputs) == 0 {
		return fmt.Errorf("the retry fixture's first attempt needs an input")
	}
	run := func(r extension.RunRequest) (extension.Result, error) {
		r.PersistRecovery = func(domain.Payload) error { return nil }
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
	failed, err := run(f.First)
	if err != nil {
		return err
	}
	if failed.Outcome.Kind != domain.OutcomeFailed {
		return fmt.Errorf("the fixture's first attempt ended %s, want it failed", failed.Outcome.Kind)
	}
	for _, id := range failed.ConsumedInputs {
		if !slices.ContainsFunc(f.First.Inputs, func(in domain.Event) bool { return in.ID == id }) {
			return fmt.Errorf("the failed attempt took in %s, which it was never given", id)
		}
	}
	retry := f.Retry
	retry.Trigger = domain.Event{ID: "retry-conformance-due", Type: "core.retry.due", Source: "core.retry", DeliveryID: "due"}
	retry.Inputs = nil
	for _, in := range f.First.Inputs {
		if !slices.Contains(failed.ConsumedInputs, in.ID) {
			retry.Inputs = append(retry.Inputs, in)
		}
	}
	retry.Inputs = append(retry.Inputs, retry.Trigger)
	if _, err = run(retry); err != nil {
		return err
	}
	for _, in := range f.First.Inputs {
		n, err := f.Shown(in)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("input %s was lost: the failed attempt took in %v, and its retry was never shown it", in.ID, failed.ConsumedInputs)
		}
	}
	return nil
}

// RunRetryInput runs CheckRetryInput as a test.
func RunRetryInput(t *testing.T, f RetryInputFixture) {
	t.Helper()
	if err := CheckRetryInput(f); err != nil {
		t.Fatal(err)
	}
}
