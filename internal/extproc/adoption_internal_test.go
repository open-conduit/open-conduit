package extproc

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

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
	p.gen = 2
	return &remoteHandle{e: &remoteExecutor{r: &Remote{p: p, s: &Service{runs: map[string]*run{}}}}, run: "run", gen: 1,
		t: &trackedRun{state: domain.Payload{Schema: "acme.run.v1", Data: json.RawMessage(`{}`)}, persisted: true}}
}

// TestAWaitedRunThatCannotBeDecidedIsHandedBack (#1549): an extension that
// restarted under a run is asked to adopt it, and may ask the host about its
// container just as Docker doesn't answer. The host doesn't ask again by
// itself, where nobody would see it: the scheduler is told, and the package's
// run is fenced. A refusal is told apart from that, and a run it adopts is
// waited on as before.
func TestAWaitedRunThatCannotBeDecidedIsHandedBack(t *testing.T) {
	for name, c := range map[string]struct {
		recover            error
		undecided, refused bool
	}{
		"undecided": {recover: errors.Join(extension.ErrAdoptionUnavailable, protocol.Errorf(protocol.CodeInternal, "docker info: no answer")), undecided: true},
		"refused":   {recover: extension.ErrNotAdoptable, refused: true},
		"adopted":   {},
	} {
		t.Run(name, func(t *testing.T) {
			recoveries := 0
			h := lostRun(t, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
				if method == "executor.wait" {
					return protocol.FromResult(extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "carried on"}}), nil
				}
				recoveries++
				return protocol.ExecutorRunResult{Handle: "again"}, c.recover
			})
			h.e.r.s.openRun(h.run, &run{})
			r, err := h.Wait(context.Background())
			if extension.AdoptionUnavailable(err) != c.undecided || errors.Is(err, extension.ErrNotAdoptable) != c.refused || (err == nil) != (c.recover == nil) {
				t.Fatalf("wait: %v, want undecided %t, refused %t", err, c.undecided, c.refused)
			}
			if err == nil && r.Outcome.Summary != "carried on" {
				t.Fatalf("result %+v, want the run's own", r.Outcome)
			}
			if recoveries != 1 || len(h.e.r.s.runs) != 0 {
				t.Fatalf("%d recoveries and %d runs left open, want one and none", recoveries, len(h.e.r.s.runs))
			}
		})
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
