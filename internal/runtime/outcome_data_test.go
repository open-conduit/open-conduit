package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

func tooDeep() json.RawMessage {
	n := storage.MaxPayloadDepth + 1
	return json.RawMessage(strings.Repeat("[", n) + strings.Repeat("]", n))
}

// A declared outcome whose data the store would refuse is refused as it is
// declared, saying what is wrong with it, and the agent can declare it again
// in the same turn. One the store takes ends the run with its data.
func TestDeclareOutcomeRefusesDataTheStoreWould(t *testing.T) {
	answer := json.RawMessage(`"the answer"`)
	result := json.RawMessage(`{"result":"the answer"}`)
	reported := domain.Payload{Schema: "fixture.turn.v1", Data: json.RawMessage(`{"status":"done"}`)}
	for name, c := range map[string]struct {
		data domain.Payload
		// refused is what the refusal says, "" for data that is taken and
		// recorded as kept.
		refused string
		kept    domain.Payload
	}{
		"a media type":            {data: domain.Payload{Schema: "text/plain", Data: answer}, refused: "data.schema must have a namespace before a dot and no spaces, such as core.turn.v1"},
		"a word":                  {data: domain.Payload{Schema: "text", Data: answer}, refused: "data.schema must have a namespace"},
		"space around the schema": {data: domain.Payload{Schema: "core.turn.v1\v", Data: result}, refused: "data.schema must have a namespace"},
		"data without a schema":   {data: domain.Payload{Data: answer}, refused: "data.schema is required with data.data"},
		"data nested too deeply":  {data: domain.Payload{Schema: "fixture.deep.v1", Data: tooDeep()}, refused: "data.data must nest at most 512"},
		"a namespaced schema":     {data: domain.Payload{Schema: domain.TurnSchema, Data: result}, kept: domain.Payload{Schema: domain.TurnSchema, Data: result}},
		"a schema alone":          {data: domain.Payload{Schema: "fixture.done.v1"}, kept: domain.Payload{Schema: "fixture.done.v1", Data: json.RawMessage("null")}},
		"null and no schema":      {data: domain.Payload{Data: json.RawMessage("null")}, kept: reported},
		"no data":                 {kept: reported},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f, _ := schedulerFixture(t, "direct", routingOptions(routingHandlerFunc(routingDecision), "queue"))
			d := f.Driver.(*schedulerDriver)
			work := seedSchedulerWork(t, f, "declares")
			a, err := d.Scheduler.Start(ctx, work)
			if err != nil {
				t.Fatal(err)
			}
			belt, err := runtime.NewToolbelt(f.Store, f.Clock.Now, d.Router, runtime.ToolbeltOptions{})
			if err != nil {
				t.Fatal(err)
			}
			token, err := belt.Issue(ctx, extension.Authority{ScopeID: "routing-scope", WorkID: work, ExecutionID: a.Lease.ExecutionID, Lease: a.Lease, ExpiresAt: f.Clock.Now().Add(time.Hour), Operations: []string{extension.DeclareOutcome}})
			if err != nil {
				t.Fatal(err)
			}
			declare := func(data domain.Payload) error {
				_, err := belt.Call(ctx, token, extension.ToolCall{Operation: extension.DeclareOutcome, Outcome: &domain.Outcome{Kind: domain.OutcomeHandoff, Data: data}})
				return err
			}
			err = declare(c.data)
			if c.refused != "" {
				var input *runtime.InputError
				if !errors.As(err, &input) || !errors.Is(err, storage.ErrInvalid) || !strings.Contains(input.Reason, c.refused) {
					t.Fatalf("declared: %v, want a refusal saying %q", err, c.refused)
				}
				c.kept = domain.Payload{Schema: domain.TurnSchema, Data: result}
				err = declare(c.kept)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = d.Scheduler.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Data: reported}}); err != nil {
				t.Fatal(err)
			}
			routingRead(t, f, func(tx storage.Tx) error {
				x, err := tx.Execution(a.Lease.ExecutionID)
				if err != nil {
					return err
				}
				if x.State != domain.ExecutionHandoff || x.Outcome == nil || x.Outcome.Data.Schema != c.kept.Schema || string(x.Outcome.Data.Data) != string(c.kept.Data) {
					t.Errorf("the run is %s with %+v, want its data to be %+v", x.State, x.Outcome, c.kept)
				}
				return nil
			})
		})
	}
}

// A run whose agent declared data the store refuses, before that was refused
// as it was declared, ends as failed once a daemon that knows better recovers
// it. The parent that asked for it is told when no retry is left. A failure the
// agent declared keeps the agent's own words.
func TestRunStuckOnItsDeclaredDataFailsAndTellsItsParent(t *testing.T) {
	reported := domain.Payload{Schema: domain.TurnSchema, Data: json.RawMessage(`{"status":"done"}`)}
	host := runtime.OutcomeOrigin{HostSaid: true}
	for name, c := range map[string]struct {
		kind    domain.OutcomeKind
		data    domain.Payload
		summary string
		origin  runtime.OutcomeOrigin
	}{
		"handed back with a media type": {domain.OutcomeHandoff, domain.Payload{Schema: "text/plain", Data: json.RawMessage(`"the answer"`)}, runtime.UnstorableResultSummary, host},
		"completed with a word":         {domain.OutcomeCompleted, domain.Payload{Schema: "text", Data: json.RawMessage(`"the answer"`)}, runtime.UnstorableResultSummary, host},
		"completed without a schema":    {domain.OutcomeCompleted, domain.Payload{Data: json.RawMessage(`"the answer"`)}, runtime.UnstorableResultSummary, host},
		"failed with a media type":      {domain.OutcomeFailed, domain.Payload{Schema: "text/plain", Data: json.RawMessage(`"why"`)}, "as the agent put it", runtime.OutcomeOrigin{}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			o := childOptions()
			o.MaxAttempts = 1 // so the failure is for good
			f := waitFixture(t, "reopen", o)
			parent, child := askChild(t, f, "stuck")
			ref, err := f.Driver.Start(child)
			if err != nil {
				t.Fatal(err)
			}
			if err = f.Store.Transact(ctx, storage.Guard{Now: f.Clock.Now()}, func(tx storage.Tx) error {
				return runtime.DeclareUnchecked(tx, ref, domain.Outcome{Kind: c.kind, Summary: "as the agent put it", Data: c.data})
			}); err != nil {
				t.Fatal(err)
			}
			f.Driver = f.Restart()
			f.Clock.Advance(conformance.RuntimeLease + time.Second)
			s := f.Driver.(*waitDriver).Scheduler
			recovered, err := s.Recover(ctx, ref.ExecutionID)
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Complete(ctx, recovered.Lease, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Data: reported}}); err != nil {
				t.Fatalf("the run is still stuck: %v", err)
			}
			routingRead(t, f, func(tx storage.Tx) error {
				x, err := tx.Execution(ref.ExecutionID)
				if err != nil {
					return err
				}
				if x.State != domain.ExecutionFailed || x.Outcome == nil || x.Outcome.Summary != c.summary || string(x.Outcome.Data.Data) != string(reported.Data) {
					t.Errorf("the run is %s with %+v", x.State, x.Outcome)
				}
				requireOrigin(t, tx, x.ID, c.origin)
				return nil
			})
			news := failureNews(t, f, parent)
			if len(news) != 1 {
				t.Fatalf("the parent was told %d times that its child failed, want once", len(news))
			}
			var told domain.ChildFailed
			if err = json.Unmarshal(news[0].Event.Data.Data, &told); err != nil {
				t.Fatal(err)
			}
			if told.Work != string(child) || told.Summary != c.summary {
				t.Errorf("the parent was told %+v", told)
			}
		})
	}
}

// Data an executor reports that the store refuses fails the run too, whether it
// was to complete or to hand back.
func TestReportedDataTheStoreRefusesFailsTheRun(t *testing.T) {
	for name, data := range map[string]domain.Payload{
		"a media type": {Schema: "text/plain", Data: json.RawMessage(`"the answer"`)},
		"not JSON":     {Schema: "fixture.turn.v1", Data: json.RawMessage(`the answer`)},
		"too deep":     {Schema: "fixture.deep.v1", Data: tooDeep()},
	} {
		for _, kind := range []domain.OutcomeKind{domain.OutcomeCompleted, domain.OutcomeHandoff} {
			t.Run(name+" "+string(kind), func(t *testing.T) {
				f, executor := schedulerFixture(t, "direct", routingOptions(routingHandlerFunc(routingDecision), "queue"))
				work := seedSchedulerWork(t, f, "reports")
				s := newTestScheduler(t, f, schedulerDefaultOptions(f, executor))
				a, err := s.Start(context.Background(), work)
				if err != nil {
					t.Fatal(err)
				}
				if err = s.Complete(context.Background(), a.Lease, extension.Result{Outcome: domain.Outcome{Kind: kind, Data: data}}); err != nil {
					t.Fatal(err)
				}
				routingRead(t, f, func(tx storage.Tx) error {
					x, err := tx.Execution(a.Lease.ExecutionID)
					if err != nil {
						return err
					}
					if x.State != domain.ExecutionFailed || x.Outcome == nil || x.Outcome.Summary != runtime.UnstorableResultSummary || x.Outcome.Data.Schema != "" {
						t.Errorf("the run is %s with %+v", x.State, x.Outcome)
					}
					requireOrigin(t, tx, x.ID, runtime.OutcomeOrigin{HostSaid: true})
					return nil
				})
			})
		}
	}
}
