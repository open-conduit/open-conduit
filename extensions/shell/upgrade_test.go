package shell

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// TestRunLiveAcrossTheUpgradeSettles: a command an older version launched, with
// its records in its run directory, is adopted by this one, takes input and
// settles from the records where they are. Another that is still running is
// stopped by them.
func TestRunLiveAcrossTheUpgradeSettles(t *testing.T) {
	state := t.TempDir()
	if err := os.Chmod(state, 0o700); err != nil {
		t.Fatal(err)
	}
	e, err := New(Options{StateDir: state, Grace: 300 * time.Millisecond, PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// launch starts a command as the older version did.
	launch := func(id domain.ID, nonce, script string) (extension.RunRequest, domain.Payload, string) {
		t.Helper()
		base := filepath.Join(state, "runs", executionKey(id))
		dir := filepath.Join(base, nonce)
		if err := recordExecution(base, id); err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{"outputs", inboxDir + "/consumed"} {
			if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := writeLease(dir, 1); err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(filepath.Join(dir, "intent.json"), intent{ExecutionID: string(id), Nonce: nonce, StartedAt: time.Now().Add(-time.Minute)}); err != nil {
			t.Fatal(err)
		}
		log, err := os.Create(filepath.Join(dir, "output.log"))
		if err != nil {
			t.Fatal(err)
		}
		defer log.Close()
		cmd := exec.Command("/bin/sh", "-c", wrapper, marker+nonce, dir, "/bin/sh", "-c", script)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "OS_INBOX=" + filepath.Join(dir, inboxDir)}
		cmd.Stdout, cmd.Stderr = log, log
		detach(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { _ = cmd.Wait() }()
		if err := writeJSON(filepath.Join(dir, "process.json"), processRecord{PID: cmd.Process.Pid}); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(recovery{Run: executionKey(id) + "/" + nonce})
		r := extension.RunRequest{Work: domain.Work{ID: "work/1", ScopeID: "ops"}, PersistRecovery: func(domain.Payload) error { return nil },
			Execution: domain.Execution{ID: id, WorkID: "work/1", Attempt: 1, Lease: domain.Lease{Owner: "daemon", Epoch: 2}}}
		return r, domain.Payload{Schema: RecoverySchema, Data: data}, dir
	}

	r, saved, dir := launch("exec-old", "0123456789abcdef0123456789abcdef", `while :; do for f in "$OS_INBOX"/*.json; do [ -e "$f" ] && break 2; done; sleep 0.02; done
d=${f##*-}; : > "$OS_INBOX/consumed/${d%.json}"; echo done; exit 4`)
	h, err := e.Recover(ctx, r, saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Inject(ctx, r.Execution.ID, domain.Event{ID: "injected-1", Type: "fixture.more"}); err != nil {
		t.Fatal(err)
	}
	res, err := h.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Summary != "exit status 4" || !slices.Equal(res.ConsumedInputs, []domain.ID{"injected-1"}) || res.Usage.Units["minutes"] < 1 {
		t.Fatalf("settled %+v, usage %+v, inputs %v", res.Outcome, res.Usage, res.ConsumedInputs)
	}
	if !exists(filepath.Join(dir, "result.json")) || exists(dir+recordsSuffix) {
		t.Fatal("the result isn't with the run's own records")
	}

	r, _, dir = launch("exec-old-stopped", "fedcba9876543210fedcba9876543210", "sleep 60")
	if err := e.Stop(ctx, r.Execution.ID, 2); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(dir, "stop.json")) {
		t.Fatal("the run wasn't stopped by its records")
	}
	if err := e.Forget(ctx, r.Execution.ID); err != nil || exists(filepath.Dir(dir)) {
		t.Fatalf("forget: %v", err)
	}
}
