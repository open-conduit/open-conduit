package integration_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/internal/bootstrap"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// TestDaemonStartsOnAConfigLaterRulesRefuse: a generation applied by a release
// that accepted it, with settings the bundled packages refuse since, still
// starts the daemon, though its config file says the same, and its other
// bindings run. Applied now, each is refused at its field.
func TestDaemonStartsOnAConfigLaterRulesRefuse(t *testing.T) {
	releaseLayout(t)
	d := newDrill(t)
	d.start("")
	d.stop()

	var cfg map[string]any
	if err := json.Unmarshal(drillConfig(d.root, map[string]any{"retry_delays_seconds": []int{1, 1}}), &cfg); err != nil {
		t.Fatal(err)
	}
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	binding := func(name, executor string, more map[string]any) map[string]any {
		b := map[string]any{"name": name, "executor": executor, "requires": map[string]any{}, "operations": []string{}, "secret_names": []string{}}
		for k, v := range more {
			b[k] = v
		}
		return b
	}
	git := map[string]any{"provider": "git", "config": map[string]any{"checkout": d.root, "disk_full_percent": 0, "setup_timeout_seconds": 0}}
	scope["secret_refs"] = map[string]any{"a": "env:A", "b": "env:B"}
	scope["bindings"] = append(scope["bindings"].([]any),
		binding("both", "shell", map[string]any{"config": map[string]any{"command": "true", "dir": d.root}, "resource": git}),
		binding("branch", "codex", map[string]any{"config": map[string]any{"branch": "a b"}, "resource": git}),
		binding("secrets", "shell", map[string]any{"config": map[string]any{"command": "true", "secret_env": map[string]any{"a": "K", "b": "K"}}, "secret_names": []string{"a", "b"}}),
		binding("memory", "shell", map[string]any{"config": map[string]any{"command": "true"}, "container": map[string]any{"provider": "docker", "config": map[string]any{"image": "alpine@sha256:" + strings.Repeat("a", 64), "limits": map[string]any{"memory": "lots"}, "provider": map[string]any{"context": "drill"}}}}))
	scope["routes"] = append(scope["routes"].([]any),
		map[string]any{"name": "linear", "handler": "linear", "binding": "run", "active_policy": "queue", "config": map[string]any{"match": map[string]any{"label": []string{"docs"}}}},
		map[string]any{"name": "bitbucket", "handler": "bitbucket", "binding": "run", "active_policy": "queue", "config": map[string]any{"drafts": true}})
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}

	diags, _, err := bootstrap.CheckConfigAt("", raw)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, x := range diags {
		got = append(got, x.Path+" "+x.Code)
	}
	slices.Sort(got)
	want := []string{"scopes/0/bindings/1/config/dir resource_conflict", "scopes/0/bindings/2/config/branch invalid_branch", "scopes/0/bindings/3/config/secret_env/b duplicate_env",
		"scopes/0/bindings/4/container/config/limits/memory invalid_memory", "scopes/0/routes/1/config/match/label unknown_attribute", "scopes/0/routes/2/config/drafts unknown_field"}
	if !slices.Equal(got, want) {
		t.Fatalf("applied now: %q, want %q", got, want)
	}

	// As the release before would have left it.
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db, err := sqlite.Open(ctx, filepath.Join(d.state, "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	generation, _, err := management.StoredGeneration(ctx, db, time.Now)
	if err != nil || generation != 1 {
		t.Fatalf("generation %d: %v", generation, err)
	}
	if err := db.Transact(ctx, storage.Guard{Now: time.Now()}, func(tx storage.Tx) error {
		return tx.Put("core.config", "generation/1", raw)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	d.start("")
	if db, err = sqlite.Open(ctx, filepath.Join(d.state, "conduit.db")); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if generation, _, err = management.StoredGeneration(ctx, db, time.Now); err != nil || generation != 1 {
		t.Fatalf("it runs generation %d: %v", generation, err)
	}
	if _, err := d.submit("drill.event"); err != nil {
		t.Fatal(err)
	}
	d.waitState("waiting")
}
