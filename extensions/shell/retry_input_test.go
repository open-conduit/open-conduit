package shell_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// TestRetryIsGivenWhatAFailedCommandRead (#1409): a new process remembers
// nothing, so a command that failed never says it took its input in, and its
// retry has it.
func TestRetryIsGivenWhatAFailedCommandRead(t *testing.T) {
	dir := stateDir(t)
	cfg, _ := json.Marshal(map[string]string{"command": `cp "$OS_INPUT_FILE" '` + dir + `'/input-$OS_ATTEMPT; [ "$OS_ATTEMPT" -gt 1 ]`})
	first, _ := request("exec-1", 1, string(cfg))
	retry, _ := request("exec-2", 1, string(cfg))
	retry.Execution.Attempt = 2
	conformance.RunRetryInput(t, conformance.RetryInputFixture{First: first, Retry: retry,
		Executor: func() extension.Executor {
			return newExecutor(t, dir, &memoryArtifacts{data: map[string][]byte{}}, "PATH=/usr/bin:/bin")
		},
		Shown: func(in domain.Event) (int, error) {
			b, err := os.ReadFile(filepath.Join(dir, "input-2"))
			return strings.Count(string(b), `"id":"`+string(in.ID)+`"`), err
		}})
}

// TestFailedCommandConsumesNothing: an Event injected into a command that
// read it and then failed is left for the retry too, while one read by a
// command that succeeded is consumed.
func TestFailedCommandConsumesNothing(t *testing.T) {
	for _, status := range []string{"0", "3"} {
		cfg, _ := json.Marshal(map[string]string{"command": `while :; do for f in "$OS_INBOX"/*.json; do [ -e "$f" ] && break 2; done; sleep 0.02; done
d=${f##*-}; : > "$OS_INBOX/consumed/${d%.json}"; exit ` + status})
		e := newExecutor(t, stateDir(t), &memoryArtifacts{data: map[string][]byte{}}, "PATH=/usr/bin:/bin")
		r, _ := request("exec-"+status, 1, string(cfg))
		h, err := e.Run(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		if err = e.Inject(context.Background(), r.Execution.ID, domain.Event{ID: "injected", Type: "fixture.more"}); err != nil {
			t.Fatal(err)
		}
		res, err := h.Wait(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if took := len(res.ConsumedInputs) == 1 && res.ConsumedInputs[0] == "injected"; took != (status == "0") || status != "0" && len(res.ConsumedInputs) != 0 {
			t.Fatalf("exit %s consumed %v", status, res.ConsumedInputs)
		}
	}
}
