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

// TestARecoveryThatIsNeverAnsweredDecidesNothing (#1660): an extension that
// crashes while it is asked to adopt a run, or can't be asked at all, hasn't
// said anything of the run, so the run is kept. An error the extension answers
// with is its own, and the same crash under a launch is the launch's failure.
func TestARecoveryThatIsNeverAnsweredDecidesNothing(t *testing.T) {
	for name, c := range map[string]struct {
		prepare   func(p *Process)
		answer    error
		undecided bool
	}{
		"crashed":       {prepare: func(p *Process) { _ = p.conn.Close() }, undecided: true},
		"stopped":       {prepare: func(p *Process) { p.closed = true }, undecided: true},
		"not running":   {prepare: func(p *Process) { p.fatal = ErrNotRunning }, undecided: true},
		"refused":       {prepare: func(p *Process) { p.fatal = ErrRefused }, undecided: true},
		"shutting down": {answer: protocol.Errorf(protocol.CodeShuttingDown, "shutting down"), undecided: true},
		"not adoptable": {answer: extension.ErrNotAdoptable},
		"failed":        {answer: errors.New("its state can't be read")},
	} {
		t.Run(name, func(t *testing.T) {
			p := processOver(t, func(context.Context, string, json.RawMessage) (any, error) { return nil, c.answer }, "executor.recover", "executor.run")
			if c.prepare != nil {
				c.prepare(p)
			}
			s := &Service{runs: map[string]*run{}}
			e := &remoteExecutor{r: &Remote{p: p, s: s}}
			h, err := e.Recover(context.Background(), extension.RunRequest{}, domain.Payload{Schema: "acme.run.v1", Data: json.RawMessage(`{}`)})
			if h != nil || err == nil || extension.AdoptionUnavailable(err) != c.undecided {
				t.Fatalf("recover: %v, %v; want undecided %t", h, err, c.undecided)
			}
			if h, err = e.Run(context.Background(), extension.RunRequest{}); h != nil || err == nil || extension.AdoptionUnavailable(err) {
				t.Fatalf("run: %v, %v; want it failed", h, err)
			}
			if len(s.runs) != 0 {
				t.Fatalf("%d runs left open", len(s.runs))
			}
		})
	}
}

// TestAWaitedRunWhoseExtensionNeverComesBackIsKept (#1660): the process a run
// is waited on with is gone for good, before it is asked or while it answers.
// That says nothing of the run either, so it is handed back to be recovered.
func TestAWaitedRunWhoseExtensionNeverComesBackIsKept(t *testing.T) {
	for name, asked := range map[string]bool{"before it is asked": false, "while it answers": true} {
		t.Run(name, func(t *testing.T) {
			var p *Process
			calls := 0
			over := make(chan struct{})
			defer close(over)
			gone := func() {
				p.mu.Lock()
				p.fatal = ErrRefused
				p.mu.Unlock()
				_ = p.conn.Close()
			}
			h := lostRun(t, func(context.Context, string, json.RawMessage) (any, error) {
				calls++
				gone()
				<-over // a process that has gone answers nothing
				return nil, nil
			})
			p = h.e.r.p
			h.gen = p.gen
			if !asked {
				gone()
			}
			h.e.r.s.openRun(h.run, &run{})
			if _, err := h.Wait(context.Background()); !extension.AdoptionUnavailable(err) || len(h.e.r.s.runs) != 0 {
				t.Fatalf("wait: %v with %d runs open, want it undecided and none", err, len(h.e.r.s.runs))
			}
			if (calls == 1) != asked {
				t.Fatalf("asked %d times, want asked %t", calls, asked)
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
