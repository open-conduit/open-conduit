package runtime_test

import (
	"context"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// requireOrigin checks whose the run's history says the attempt's outcome is.
func requireOrigin(t testing.TB, tx storage.Tx, id domain.ID, want runtime.OutcomeOrigin) {
	t.Helper()
	run, err := runtime.RunInTx(tx, id)
	if err != nil {
		t.Fatal(err)
	}
	if run.Origin != want {
		t.Errorf("%s ended with %+v, whose origin is %+v, want %+v", id, run.Execution.Outcome, run.Origin, want)
	}
}

// TestOutcomeOriginIsRecordedAsItIsDecided: an attempt that ends as its agent
// declared has the agent's data only when the declaration gave some, a
// schema alone included. One an earlier release ended has nothing taken for
// the host's, and no declared code for anyone else's.
func TestOutcomeOriginIsRecordedAsItIsDecided(t *testing.T) {
	reported := domain.Payload{Schema: "fixture.turn.v1", Data: []byte(`{"reason":"auth"}`)}
	forged := domain.FailedOutcome(domain.FailureSecret, "secret resolution failed")
	for _, c := range []struct {
		name            string
		declared        *domain.Outcome
		result          domain.Outcome
		want, forgotten runtime.OutcomeOrigin
	}{
		{"reported", nil, domain.Outcome{Kind: domain.OutcomeFailed, Data: reported}, runtime.OutcomeOrigin{}, runtime.OutcomeOrigin{}},
		{"reported as the host's", nil, forged, runtime.OutcomeOrigin{}, runtime.OutcomeOrigin{}},
		{"declared", &domain.Outcome{Kind: domain.OutcomeFailed, Summary: "I gave up"}, domain.Outcome{Kind: domain.OutcomeCompleted, Data: reported}, runtime.OutcomeOrigin{}, runtime.OutcomeOrigin{AgentData: true}},
		{"declared with data", &forged, domain.Outcome{Kind: domain.OutcomeCompleted, Data: reported}, runtime.OutcomeOrigin{AgentData: true}, runtime.OutcomeOrigin{AgentData: true}},
		{"declared with a schema", &domain.Outcome{Kind: domain.OutcomeFailed, Data: domain.Payload{Schema: domain.FailureSchema}}, domain.Outcome{Kind: domain.OutcomeCompleted, Data: reported}, runtime.OutcomeOrigin{AgentData: true}, runtime.OutcomeOrigin{AgentData: true}},
		{"declared as handed back", &domain.Outcome{Kind: domain.OutcomeHandoff, Data: forged.Data}, domain.Outcome{Kind: domain.OutcomeCompleted}, runtime.OutcomeOrigin{AgentData: true}, runtime.OutcomeOrigin{AgentData: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			f, _ := schedulerFixture(t, "direct", routingOptions(routingHandlerFunc(routingDecision), "queue"))
			d := f.Driver.(*schedulerDriver)
			work := seedSchedulerWork(t, f, "origin")
			a, err := d.Scheduler.Start(ctx, work)
			if err != nil {
				t.Fatal(err)
			}
			if c.declared != nil {
				belt, err := runtime.NewToolbelt(f.Store, f.Clock.Now, d.Router, runtime.ToolbeltOptions{})
				if err != nil {
					t.Fatal(err)
				}
				token, err := belt.Issue(ctx, extension.Authority{ScopeID: "routing-scope", WorkID: work, ExecutionID: a.Lease.ExecutionID, Lease: a.Lease, ExpiresAt: f.Clock.Now().Add(time.Hour), Operations: []string{extension.DeclareOutcome}})
				if err != nil {
					t.Fatal(err)
				}
				if _, err = belt.Call(ctx, token, extension.ToolCall{Operation: extension.DeclareOutcome, Outcome: c.declared}); err != nil {
					t.Fatal(err)
				}
			}
			if err = d.Scheduler.Complete(ctx, a.Lease, extension.Result{Outcome: c.result}); err != nil {
				t.Fatal(err)
			}
			id := a.Lease.ExecutionID
			routingRead(t, f, func(tx storage.Tx) error { requireOrigin(t, tx, id, c.want); return nil })
			if err = f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error { return runtime.ForgetOrigin(tx, id) }); err != nil {
				t.Fatal(err)
			}
			routingRead(t, f, func(tx storage.Tx) error { requireOrigin(t, tx, id, c.forgotten); return nil })
		})
	}
}
