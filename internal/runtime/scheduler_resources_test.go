package runtime_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

type opaqueBroker struct{ owner runtime.AttemptState }

func (b opaqueBroker) Acquire(context.Context, extension.ResourceRequest) (extension.Resource, error) {
	return extension.Resource{Ref: string(b.owner.WorkID + "/" + b.owner.ExecutionID)}, nil
}
func (opaqueBroker) Lookup(context.Context, string) (extension.Resource, error) {
	return extension.Resource{}, extension.ErrResourceNotFound
}

// TestProductionSchedulerResourceHook: the executor acquires through the
// attempt's host-bound broker, has none when the host binds none, and a binding
// failure fails the attempt before any executor call.
func TestProductionSchedulerResourceHook(t *testing.T) {
	f, executor := schedulerFixture(t, "reopen", routingOptions(routingHandlerFunc(routingDecision), "queue"))
	got := make(chan string, 4)
	executor.OnRun = func(ctx context.Context, r extension.RunRequest) (extension.RunHandle, error) {
		acquired := "none"
		if b := r.Context.Resources; b != nil {
			res, err := b.Acquire(ctx, extension.ResourceRequest{})
			if err != nil {
				return nil, err
			}
			acquired = res.Ref
		}
		got <- acquired
		if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
			return nil, err
		}
		return &schedulerHandle{Result: extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted}}}, nil
	}
	bound, none, broken := seedSchedulerWork(t, f, "bound"), seedSchedulerWork(t, f, "none"), seedSchedulerWork(t, f, "broken")
	o := schedulerDefaultOptions(f, executor)
	o.Resources = func(_ context.Context, state runtime.AttemptState) (extension.ResourceBroker, error) {
		switch state.WorkID {
		case bound:
			return opaqueBroker{state}, nil
		case broken:
			return nil, errors.New("provider missing")
		}
		return nil, nil
	}
	s := newTestScheduler(t, f, o)
	for _, id := range []domain.ID{bound, none} {
		a, err := s.Start(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Observe(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	if ref := <-got; !strings.HasPrefix(ref, string(bound)+"/") || ref == string(bound)+"/" {
		t.Fatalf("bound attempt acquired %q", ref)
	}
	if ref := <-got; ref != "none" {
		t.Fatalf("attempt without a resource acquired %q", ref)
	}
	before := len(executor.Runs)
	a, err := s.Start(context.Background(), broken)
	if !errors.Is(err, runtime.ErrResourceUnavailable) || len(executor.Runs) != before {
		t.Fatalf("broken binding: %v (runs %d -> %d)", err, before, len(executor.Runs))
	}
	state, err := s.InspectAttempt(context.Background(), a.Lease.ExecutionID)
	if err != nil || state.Result == nil || state.Result.Outcome.Kind != domain.OutcomeFailed || !state.Excluded {
		t.Fatalf("broken binding attempt: %+v %v", state, err)
	}
}
