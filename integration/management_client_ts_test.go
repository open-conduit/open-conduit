package integration_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// TestManagementClientTS runs the TypeScript management client
// (sdk/management) against a daemon: it creates Work, lists its runs and
// reads the running one's live output, all through the client generated
// from the published OpenAPI description. The daemon starts ready Work as
// its host loop would, and the agent binding shows its output while it
// runs. It needs the client's node_modules (`make ts-deps`), so it runs
// only when OPEN_CONDUIT_TS_CLIENT_TESTS says that has happened (`make
// ts-client-check`).
func TestManagementClientTS(t *testing.T) {
	if os.Getenv("OPEN_CONDUIT_TS_CLIENT_TESTS") == "" {
		t.Skip("run with make ts-client-check")
	}
	dir, err := filepath.Abs("../sdk/management")
	if err != nil {
		t.Fatal(err)
	}
	const text = "assistant: reading the issue"
	state, bin := shellState(t, mixedConfig())
	agent := &liveExecutor{historyExecutor: &historyExecutor{caps: domain.Capabilities{Toolbelt: extension.ToolbeltMCP}, block: make(chan struct{}), result: func(extension.RunRequest) extension.Result {
		return extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "answered"}}
	}}}
	job := &historyExecutor{caps: domain.Capabilities{Toolbelt: extension.ToolbeltNone}}
	h := newShellHostWith(t, state, bin, conformance.NewClock(), "daemon", false, shellHostOptions{ingress: true,
		executors: map[string]extension.Executor{"agent": agent, "job": job},
		handlers:  map[string]extension.RouteHandler{"agent": typeRoute("operator.agent", "fixture.conversation"), "job": typeRoute("operator.job", "fixture.job")}})
	agent.artifacts, job.artifacts = h.artifacts, h.artifacts
	agent.write("session started\n" + text + "\n")

	// Start ready Work as the daemon's host loop would, until the client
	// is done.
	ctx, stop := context.WithCancel(context.Background())
	started := make(chan struct{})
	go func() {
		defer close(started)
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			var ready []domain.Work
			_ = h.coord.Transact(ctx, storage.Guard{Now: h.clock.Now()}, func(tx storage.Tx) error {
				var e error
				ready, e = tx.QueryWorks(storage.WorkQuery{States: []domain.WorkState{domain.WorkReady}})
				return e
			})
			for _, w := range ready {
				_, _ = h.scheduler.Start(ctx, w.ID)
			}
		}
	}()
	defer func() {
		stop()
		<-started
		close(agent.block)
	}()

	cmd := exec.Command("node", "--test", "src/daemon.test.ts")
	cmd.Dir = dir
	cmd.Env = append(offlineEnv(),
		"OPEN_CONDUIT_TEST_SOCKET="+filepath.Join(state, "management.sock"),
		"OPEN_CONDUIT_TEST_TOKEN_FILE="+filepath.Join(state, "private", "operator.token"),
		"OPEN_CONDUIT_TEST_LIVE_TEXT="+text)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the TypeScript client against the daemon: %v\n%s", err, out)
	}
	t.Logf("%s", out)
}
