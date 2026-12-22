package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	claudecodeext "github.com/open-conduit/open-conduit/extensions/claudecode/pkg"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// gatedClaude is a fake Claude Code CLI that reads its prompt, waits for
// the GATE file (or its own removal, when a test gave up) and ends its turn with NOTE as the handoff note.
const gatedClaude = `#!/bin/sh
IFS= read -r line
: > "$GATE.started"
while [ ! -e "$GATE" ] && [ -e "$0" ]; do sleep 0.02; done
printf '{"type":"result","subtype":"success","is_error":false,"result":"ok","session_id":"s","num_turns":1,"total_cost_usd":0,"structured_output":{"state":"review","summary":"%s","handoff":"%s"}}\n' "$NOTE" "$NOTE"
`

// TestSupersededClaudeTurnKeepsTheNewerRecord (#1129) runs the claude-code
// package over the protocol, on a real store. A turn that ends after a
// later attempt has recorded its own leaves that record alone and still has
// its result; one whose lease passed to a later epoch records nothing, and
// the epoch that adopts it does. The control is a turn the host stopped
// with nothing newer, which has no lease either and records its end.
func TestSupersededClaudeTurnKeepsTheNewerRecord(t *testing.T) {
	e := newExtEnv(t)
	bridge, err := claudecodeext.New()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	claude := filepath.Join(dir, "claude")
	if err := os.WriteFile(claude, []byte(gatedClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	o := e.options(claudecodeext.Name)
	o.Configure = func() protocol.ConfigureParams { return protocol.ConfigureParams{Generation: "generation-1"} }
	o.ExecutorDirs = map[string]string{claudecodeext.Name: filepath.Join(e.state, "executors", claudecodeext.Name)}
	x, ok := e.load(e.install(bridge.Extension().Manifest, daemonBinary(t)), e.deps(), o).Executor(claudecodeext.Name)
	if !ok {
		t.Fatal("the package declares no executor")
	}
	// Counted from here: building the daemon can take longer than the turns.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	gate := func(id domain.ID) string { return filepath.Join(dir, string(id)+".gate") }
	saved := map[domain.ID]domain.Payload{}
	request := func(work domain.ID, attempt uint32, lease domain.LeaseRef) extension.RunRequest {
		id := lease.ExecutionID
		cfg, _ := json.Marshal(map[string]any{"binary": claude, "playbook": "-",
			"env": map[string]string{"GATE": gate(id), "NOTE": string(id), "CLAUDE_CONFIG_DIR": filepath.Join(dir, "config")}})
		return extension.RunRequest{Work: domain.Work{ID: work, ScopeID: extensionScope, Kind: "fixture.item", State: domain.WorkRunning},
			Execution: domain.Execution{ID: id, WorkID: work, Attempt: attempt, State: domain.ExecutionRunning, Lease: domain.Lease{Owner: lease.Owner, Epoch: lease.Epoch}},
			Trigger:   domain.Event{ID: "event", Type: "fixture.changed"}, Context: extension.ExecutionContext{Config: domain.Payload{Data: cfg}},
			PersistRecovery: func(p domain.Payload) error { saved[id] = p; return nil }}
	}
	start := func(work, id domain.ID, attempt uint32) (extension.RunHandle, extension.RunRequest) {
		t.Helper()
		e.putAttempt(work, id, attempt)
		r := request(work, attempt, e.claim(id))
		h, err := x.Run(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		if err := waitForFile(gate(id) + ".started"); err != nil {
			t.Fatal(err)
		}
		return h, r
	}
	finish := func(id domain.ID) {
		t.Helper()
		if err := os.WriteFile(gate(id), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	settled := func(h extension.RunHandle, summary string) {
		t.Helper()
		if res, err := h.Wait(ctx); err != nil || res.Outcome.Summary != summary {
			t.Fatalf("the turn's own result: %+v %v, want %q", res.Outcome, err, summary)
		}
	}
	// stop ends an attempt as the host's interrupt does: the execution is
	// over, and its lease gone, before its turn has settled.
	stop := func(id domain.ID) {
		t.Helper()
		if err := e.store.Transact(ctx, storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
			x, err := tx.Execution(id)
			if err != nil {
				return err
			}
			w, err := tx.Work(x.WorkID)
			if err != nil {
				return err
			}
			x.State = domain.ExecutionCancelled
			if err := tx.PutExecution(x, x.Revision); err != nil {
				return err
			}
			w.State = domain.WorkReady
			return tx.PutWork(w, w.Revision)
		}); err != nil {
			t.Fatal(err)
		}
	}
	type record struct {
		Handoff string          `json:"handoff"`
		Turns   int             `json:"turns"`
		Pending json.RawMessage `json:"pending"`
	}
	recorded := func(work domain.ID) (r record) {
		t.Helper()
		if err := e.store.Transact(ctx, storage.Guard{Now: e.clock.Now()}, func(tx storage.Tx) error {
			b, err := tx.Get(claudecodeext.Name, "work/"+string(work))
			if err != nil {
				return err
			}
			r = record{}
			return json.Unmarshal(b, &r)
		}); err != nil {
			t.Fatal(err)
		}
		return r
	}

	t.Run("a later attempt", func(t *testing.T) {
		first, _ := start("work-a", "a-1", 1)
		stop("a-1")
		second, _ := start("work-a", "a-2", 2)
		finish("a-2")
		settled(second, "a-2")
		finish("a-1")
		settled(first, "a-1")
		if r := recorded("work-a"); r.Handoff != "a-2" || r.Turns != 1 {
			t.Fatalf("the superseded attempt replaced the newer record: %+v", r)
		}
	})
	t.Run("a later epoch", func(t *testing.T) {
		first, r := start("work-b", "b-1", 1)
		e.clock.Advance(attemptLease)
		held := e.claim("b-1")
		finish("b-1")
		if res, err := first.Wait(ctx); !errors.Is(err, storage.ErrConflict) { // a lost lease, as an executor's crosses
			t.Fatalf("the superseded epoch settled: %+v %v", res.Outcome, err)
		}
		if r := recorded("work-b"); r.Handoff != "" || r.Turns != 0 || r.Pending == nil {
			t.Fatalf("the superseded epoch recorded the turn: %+v", r)
		}
		r.Execution.Lease.Epoch = held.Epoch
		adopted, err := x.Recover(ctx, r, saved["b-1"])
		if err != nil {
			t.Fatal(err)
		}
		settled(adopted, "b-1")
		if r := recorded("work-b"); r.Handoff != "b-1" || r.Turns != 1 || r.Pending != nil {
			t.Fatalf("the adopting epoch didn't record the turn: %+v", r)
		}
	})
	t.Run("stopped with nothing newer", func(t *testing.T) {
		first, _ := start("work-c", "c-1", 1)
		stop("c-1")
		finish("c-1")
		settled(first, "c-1")
		if r := recorded("work-c"); r.Handoff != "c-1" || r.Turns != 1 || r.Pending != nil {
			t.Fatalf("the stopped turn's end wasn't recorded: %+v", r)
		}
	})
}
