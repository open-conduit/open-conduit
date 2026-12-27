package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/runtime/runtimetest"
	"github.com/open-conduit/open-conduit/storage"
)

// TestProductionTurnCutOffByTheHostIsTriedAgain: a turn whose last toolbelt
// call the host left unanswered, or refused because its time was up while it
// still ran, ends as a handoff nobody can act on (#1191). It is failed as the
// host's fault, with a retry due. One whose call was answered since, whose
// caller gave up early, which has no retry left, or which completed its work
// all the same, ends as it says.
func TestProductionTurnCutOffByTheHostIsTriedAgain(t *testing.T) {
	const op = "fixture.read"
	for _, c := range []struct {
		name string
		// after is what follows the first call, whose caller gives up after
		// patience; zero patience is an answered call.
		patience time.Duration
		after    func(f func(time.Duration), call func(time.Duration) error)
		attempts int
		ends     domain.OutcomeKind
		retried  bool
	}{
		{"unanswered", time.Minute, nil, 3, domain.OutcomeHandoff, true},
		{"answered since", time.Minute, func(_ func(time.Duration), call func(time.Duration) error) { _ = call(0) }, 3, domain.OutcomeHandoff, false},
		{"given up early", 10 * time.Second, nil, 3, domain.OutcomeHandoff, false},
		{"answered", 0, nil, 3, domain.OutcomeHandoff, false},
		{"out of time", 0, func(advance func(time.Duration), call func(time.Duration) error) {
			advance(2 * time.Hour)
			if err := call(0); !errors.Is(err, extension.ErrUnauthorized) {
				t.Errorf("a call past the token's end: %v, want refused", err)
			}
		}, 3, domain.OutcomeHandoff, true},
		{"no retry left", time.Minute, nil, 1, domain.OutcomeHandoff, false},
		{"completed all the same", time.Minute, nil, 3, domain.OutcomeCompleted, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			f, e := schedulerFixture(t, "open", routingOptions(routingHandlerFunc(routingDecision), "queue"))
			d := f.Driver.(*schedulerDriver)
			belt, err := runtime.NewToolbelt(f.Store, f.Clock.Now, d.Router, runtime.ToolbeltOptions{CutOffs: &runtime.CutOffs{}})
			if err != nil {
				t.Fatal(err)
			}
			var patience time.Duration
			var giveUp context.CancelFunc
			if err = belt.Register(extension.Registration{Version: extension.ContractVersion, Name: "fixture", Operations: []extension.Operation{{Name: op, Handler: func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) {
				if patience > 0 {
					f.Clock.Advance(patience)
					giveUp()
				}
				return domain.Payload{Schema: "fixture.read.v1", Data: []byte(`{}`)}, nil
			}}}}); err != nil {
				t.Fatal(err)
			}
			e.OnRun = func(_ context.Context, r extension.RunRequest) (extension.RunHandle, error) {
				if err := r.PersistRecovery(domain.Payload{Schema: "fixture.recovery.v1", Data: []byte(`{}`)}); err != nil {
					return nil, err
				}
				return &schedulerHandle{}, nil
			}
			s := runtimetest.NewScheduler(t, f, runtime.SchedulerOptions{Owner: "daemon", LeaseDuration: 24 * time.Hour, Timeout: 12 * time.Hour, Generation: "fixture-generation",
				Executors: map[string]extension.Executor{"fixture": e}, Retry: runtime.RetryPolicy{MaxAttempts: c.attempts}, Toolbelt: belt,
				ToolbeltEndpoints: func(context.Context, domain.ID, string) (string, string, error) { return "", "", nil }})
			work := seedSchedulerWork(t, f, "cut-off")
			a, err := s.Start(ctx, work)
			if err != nil {
				t.Fatal(err)
			}
			token, err := belt.Issue(ctx, extension.Authority{ScopeID: "routing-scope", WorkID: work, ExecutionID: a.Lease.ExecutionID, Lease: a.Lease, ExpiresAt: f.Clock.Now().Add(time.Hour), Operations: []string{op}})
			if err != nil {
				t.Fatal(err)
			}
			call := func(wait time.Duration) error {
				caller, cancel := context.WithCancel(ctx)
				defer cancel()
				patience, giveUp = wait, cancel
				_, err := belt.Call(caller, token, extension.ToolCall{Operation: op, Input: domain.Payload{Schema: "fixture.input.v1", Data: []byte(`{}`)}})
				return err
			}
			if err = call(c.patience); err != nil {
				t.Fatal(err)
			}
			if c.after != nil {
				c.after(f.Clock.Advance, call)
			}
			if err = s.Complete(ctx, a.Lease, extension.Result{Outcome: domain.Outcome{Kind: c.ends, Summary: "not merged: could not read PR"}}); err != nil {
				t.Fatal(err)
			}
			routingRead(t, f, func(tx storage.Tx) error {
				x, err := tx.Execution(a.Lease.ExecutionID)
				if err != nil {
					return err
				}
				timers, err := tx.ListTimers()
				if err != nil {
					return err
				}
				due := false
				for _, timer := range timers {
					due = due || timer.Event.Type == "core.retry.due" && timer.FireAt.Sub(f.Clock.Now()) <= time.Minute
				}
				if due != c.retried {
					t.Errorf("a retry due within a minute: %v, want %v", due, c.retried)
				}
				if !c.retried {
					if x.Outcome.Kind != c.ends || x.Outcome.Summary != "not merged: could not read PR" {
						t.Errorf("ended %s (%s), want the %s it reported", x.State, x.Outcome.Summary, c.ends)
					}
					return nil
				}
				var failure domain.Failure
				_ = json.Unmarshal(x.Outcome.Data.Data, &failure)
				if x.State != domain.ExecutionFailed || failure.Reason != domain.FailureToolbelt {
					t.Errorf("ended %s (%+v), want failed as %s", x.State, x.Outcome, domain.FailureToolbelt)
				}
				requireOrigin(t, tx, x.ID, runtime.OutcomeOrigin{HostSaid: true})
				return nil
			})
		})
	}
}
