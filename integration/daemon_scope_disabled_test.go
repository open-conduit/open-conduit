package integration_test

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// failOnceScript fails its first run, once told to, and completes the next.
const failOnceScript = `set -e
echo "$OS_EXECUTION_ID" >> "$DRILL_DIR/launches"
if [ "$(wc -l < "$DRILL_DIR/launches")" -eq 1 ]; then
  while [ ! -e "$DRILL_DIR/fail" ]; do sleep 0.05; done
  exit 1
fi
os outcome completed --summary done --request-id done >/dev/null
`

// scopeSwitchConfig is the drill's scope with failOnceScript, enabled or not.
func scopeSwitchConfig(t *testing.T, root string, enabled bool) []byte {
	t.Helper()
	var cfg map[string]any
	if err := json.Unmarshal(drillConfig(root, map[string]any{"retry_delays_seconds": []int{1}}), &cfg); err != nil {
		t.Fatal(err)
	}
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	scope["enabled"] = enabled
	scope["bindings"].([]any)[0].(map[string]any)["config"].(map[string]any)["command"] = failOnceScript
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestDaemonDisabledScopeHoldsItsWork (#1358): a retry that comes due while
// its scope is disabled makes no attempt and spends none, though it is the
// Work's last. The Work and doctor say its scope is disabled, and enabling
// the scope starts it.
func TestDaemonDisabledScopeHoldsItsWork(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	const said = "its scope is disabled, so it waits until the scope is enabled"
	ctx := context.Background()
	d := newDrill(t)
	if err := os.WriteFile(d.config, scopeSwitchConfig(t, d.root, true), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	enable := func(on bool, key string) {
		t.Helper()
		current, err := d.c.Config(ctx)
		if err != nil {
			t.Fatal(err)
		}
		next := scopeSwitchConfig(t, d.root, on)
		v, err := d.c.ValidateConfig(ctx, next)
		if err != nil || !v.Valid {
			t.Fatalf("validate: %+v %v", v, err)
		}
		if _, err = d.c.ApplyConfig(ctx, next, v.CandidateHash, current.Generation, key); err != nil {
			t.Fatal(err)
		}
	}
	launches := func() int { return strings.Count(readFile(t, filepath.Join(d.root, "launches")), "\n") }

	if _, err := d.submit("drill.fail"); err != nil {
		t.Fatal(err)
	}
	d.until("the first run", 30*time.Second, func() bool { return exists(filepath.Join(d.root, "launches")) && launches() == 1 })
	// Disabled while the run is still going, so its retry can't come due
	// before the scope is off.
	enable(false, "disable")
	if err := os.WriteFile(filepath.Join(d.root, "fail"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var w client.Work
	d.until("the retry to come due", 30*time.Second, func() bool {
		found, ok := d.work()
		if !ok {
			return false
		}
		var err error
		w, err = d.c.Work(ctx, found.ID)
		return err == nil && w.State == "ready" && w.Inputs != nil && *w.Inputs == 1
	})
	d.settle()

	runs, err := d.c.Runs(ctx, url.Values{"work_id": {w.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if n := launches(); n != 1 || len(runs.Items) != 1 || runs.Items[0].Retry == nil || runs.Items[0].Retry.FailureCount != 1 || runs.Items[0].Retry.Exhausted {
		t.Fatalf("in a disabled scope: %d launches, runs %+v", n, runs.Items)
	}
	if w, err = d.c.Work(ctx, w.ID); err != nil || len(w.Annotations) != 1 || w.Annotations[0].Name != "waiting" || w.Annotations[0].Value != said {
		t.Fatalf("the Work says %+v %v", w.Annotations, err)
	}
	r, err := d.c.Doctor(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if c := check(r, "disabled_scopes"); c.Status != "info" || len(c.Items) != 1 || !strings.Contains(c.Items[0], w.ID) || !strings.Contains(c.Items[0], said) {
		t.Fatalf("doctor says %+v", c)
	}
	if c := check(r, "runtime_diagnostics"); c.Status != "ok" {
		t.Fatalf("it is reported as a fault: %+v", c)
	}

	enable(true, "enable")
	d.waitState("completed")
	if n := launches(); n != 2 {
		t.Fatalf("%d launches, want 2", n)
	}
}
