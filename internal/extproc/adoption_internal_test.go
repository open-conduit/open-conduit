package extproc

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
)

// lostRun is the handle of a run whose extension has restarted since, and
// answers with ext.
func lostRun(t *testing.T, ext jsonrpc.Handler) *remoteHandle {
	t.Helper()
	p := processOver(t, ext, "executor.recover", "executor.wait")
	p.o.MaxBackoff, p.gen = time.Microsecond, 2
	return &remoteHandle{e: &remoteExecutor{r: &Remote{p: p, s: &Service{runs: map[string]*run{}}}}, run: "run", gen: 1,
		t: &trackedRun{state: domain.Payload{Schema: "acme.run.v1", Data: json.RawMessage(`{}`)}, persisted: true}}
}

// TestAWaitedRunIsReadoptedOnceItCanBeDecided (#1549): an extension that
// restarted under a run is asked to adopt it, and may ask the host about its
// container just as Docker doesn't answer. It is asked again, and the wait
// goes on with the run it then adopts.
func TestAWaitedRunIsReadoptedOnceItCanBeDecided(t *testing.T) {
	recoveries := 0
	h := lostRun(t, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		if method == "executor.wait" {
			return protocol.FromResult(extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "carried on"}}), nil
		}
		if recoveries++; recoveries < 4 {
			return nil, errors.Join(extension.ErrAdoptionUnavailable, protocol.Errorf(protocol.CodeInternal, "docker info: no answer"))
		}
		return protocol.ExecutorRunResult{Handle: "again"}, nil
	})
	if r, err := h.Wait(context.Background()); err != nil || r.Outcome.Summary != "carried on" || recoveries != 4 {
		t.Fatalf("result %+v (%v) after %d recoveries, want the run's own after four", r.Outcome, err, recoveries)
	}

	// The turn's end is the end of asking.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h = lostRun(t, func(context.Context, string, json.RawMessage) (any, error) {
		cancel()
		return nil, extension.ErrAdoptionUnavailable
	})
	if _, err := h.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a wait whose turn ended: %v", err)
	}

	// The control: an extension that refuses the run is asked once.
	recoveries = 0
	h = lostRun(t, func(context.Context, string, json.RawMessage) (any, error) {
		recoveries++
		return nil, extension.ErrNotAdoptable
	})
	if _, err := h.Wait(context.Background()); !errors.Is(err, extension.ErrNotAdoptable) || recoveries != 1 {
		t.Fatalf("a refused run: %v after %d recoveries, want ErrNotAdoptable after one", err, recoveries)
	}
}

// TestASandboxPackageThatCannotTell: a sandbox provider's package that goes
// before it answers, or says it couldn't look, decides nothing about a
// recovered run; any other failure is a refusal.
func TestASandboxPackageThatCannotTell(t *testing.T) {
	adopt := func(ext jsonrpc.Handler, gone bool) error {
		p := processOver(t, ext, "sandbox_provider.adopt")
		if gone {
			_ = p.conn.Close()
		}
		return (&remoteSandbox{r: &Remote{p: p}, typ: "acme"}).Adopt(context.Background(), extension.SandboxPlan{}, 2, 3)
	}
	fails := func(err error) jsonrpc.Handler {
		return func(context.Context, string, json.RawMessage) (any, error) { return nil, err }
	}
	if err := adopt(fails(nil), true); !extension.AdoptionUnavailable(err) {
		t.Errorf("a package that went: %v, want ErrAdoptionUnavailable", err)
	}
	if err := adopt(fails(extension.ErrAdoptionUnavailable), false); !extension.AdoptionUnavailable(err) {
		t.Errorf("a package that couldn't look: %v, want ErrAdoptionUnavailable", err)
	}
	if err := adopt(fails(errors.New("a process runs outside")), false); err == nil || extension.AdoptionUnavailable(err) {
		t.Errorf("a package that refused: %v, want a refusal", err)
	}
}
