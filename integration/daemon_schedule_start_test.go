package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extensions/github/githubtest"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// pushJobConfig is the GitHub webhook scope and, with job, a schedule entry
// whose one job runs on pushes to main and records each run. Without it,
// nothing uses the schedule package.
func pushJobConfig(apiURL, dir string, job bool) []byte {
	var cfg map[string]any
	_ = json.Unmarshal(webhookConfig(apiURL), &cfg)
	if job {
		scope := cfg["scopes"].([]any)[0].(map[string]any)
		scope["bindings"] = append(scope["bindings"].([]any), map[string]any{"name": "job", "executor": "shell", "requires": map[string]any{}, "operations": []string{},
			"secret_names": []any{}, "config": map[string]any{"command": `echo "$OS_TRIGGER_TYPE" >> "$JOB_DIR/jobs"`, "env": map[string]string{"JOB_DIR": dir}}})
		scope["routes"] = append(scope["routes"].([]any), map[string]any{"name": "jobs", "handler": "schedule", "binding": "job", "active_policy": "queue", "config": map[string]any{}})
		scope["extensions"] = append(scope["extensions"].([]any), map[string]any{"name": "jobs", "type": "schedule", "secret_names": []any{},
			"config": map[string]any{"namespace": "schedule/eng", "scope": "eng", "jobs": []any{map[string]any{"name": "deploy", "on": map[string]any{"events": []string{"push"}, "branches": []string{"main"}}}}}})
	}
	b, _ := json.Marshal(cfg)
	return b
}

// recordPushes adds n pushes to main to a stopped daemon's log, as its
// GitHub extension would have.
func recordPushes(t *testing.T, state, name string, n int) {
	t.Helper()
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(state, "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now()
	if err := store.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		for i := range n {
			id := fmt.Sprintf("%s-%d", name, i)
			e := domain.Event{ID: domain.ID(id), Type: "github.delivery", Source: "github/github.com/octo/widgets", DeliveryID: id, OccurredAt: now, ReceivedAt: now,
				Data: domain.Payload{Schema: "github.delivery.v1", Data: json.RawMessage(`{"event":"push","delivery":"` + id + `","ref":"refs/heads/main"}`)}}
			if _, _, err := runtime.AcceptInTx(tx, "eng", e); err != nil {
				return err
			}
			if err := tx.MarkRouted(e.ID, "", "unmatched"); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestDaemonNewJobStartsFromNow gives a daemon that has recorded thousands of
// pushes its first schedule entry, whose job runs on pushes (#1699). None of
// them runs it and the next push does, once. So it is after the entry is taken
// out, which stops the package, and put back. A push the daemon had accepted
// when it stopped still runs the job when it starts.
func TestDaemonNewJobStartsFromNow(t *testing.T) {
	fake := githubtest.New("octo/widgets", "tok")
	defer fake.Close()
	t.Setenv("OC_TEST_GITHUB_TOKEN", "tok")
	t.Setenv("OC_TEST_HOOK_SECRET", "hook-secret")
	d := newDrill(t)
	with, without := pushJobConfig(fake.URL, d.root, true), pushJobConfig(fake.URL, d.root, false)
	if err := os.WriteFile(d.config, without, 0o600); err != nil {
		t.Fatal(err)
	}
	d.extra = []string{"--webhook-addr", "127.0.0.1:0", "--public-url", "https://hooks.example.test"}
	ctx := context.Background()
	d.start("")
	d.stop()
	recordPushes(t, d.state, "old", 3000)
	d.start("")

	running := func() bool { return slices.Contains(packageProcesses(t, d.cmd.Process.Pid), "schedule") }
	apply := func(cfg []byte, key string) {
		t.Helper()
		current, err := d.c.Config(ctx)
		if err != nil {
			t.Fatal(err)
		}
		v, err := d.c.ValidateConfig(ctx, cfg)
		if err != nil || !v.Valid {
			t.Fatalf("validate: %+v %v", v, err)
		}
		if _, err := d.c.ApplyConfig(ctx, cfg, v.CandidateHash, current.Generation, key); err != nil {
			t.Fatal(err)
		}
	}
	push := func(guid string) {
		t.Helper()
		var addr string
		d.until("webhook listener", 30*time.Second, func() bool {
			r, err := d.c.Doctor(ctx, false)
			if err != nil {
				return false
			}
			m := listenerAddr.FindStringSubmatch(check(r, "webhooks").Detail)
			if m == nil {
				return false
			}
			addr = m[1]
			return true
		})
		body := []byte(`{"ref":"refs/heads/main","before":"` + strings.Repeat("a", 40) + `","after":"` + strings.Repeat("b", 40) + `","commits":[],"repository":{"full_name":"octo/widgets"}}`)
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/github/eng/widgets", bytes.NewReader(body))
		req.Header = githubtest.Sign("hook-secret", "push", guid, body)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusAccepted {
			t.Fatalf("push %s: %d", guid, res.StatusCode)
		}
	}
	runs := func() int {
		b, _ := os.ReadFile(filepath.Join(d.root, "jobs"))
		return len(strings.Fields(string(b)))
	}
	ran := func(what string, want int) {
		t.Helper()
		d.until(what, 30*time.Second, func() bool { return runs() >= want })
		d.settle()
		if n := runs(); n != want {
			t.Fatalf("%s: %d runs, want %d", what, n, want)
		}
	}

	if running() {
		t.Fatal("the schedule package runs with no entry")
	}
	apply(with, "add")
	ran("the first job added", 0)
	push("guid-1")
	ran("the next push", 1)

	apply(without, "remove")
	d.until("the schedule package stopped", 30*time.Second, func() bool { return !running() })
	push("guid-2")
	apply(with, "put-back")
	ran("the job put back", 1)
	push("guid-3")
	ran("the push after that", 2)

	d.stop()
	recordPushes(t, d.state, "unread", 1)
	d.start("")
	ran("the push the stopped daemon had yet to read", 3)
}
