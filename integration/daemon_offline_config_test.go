package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// The stored config on shared state uses a package this host doesn't have, and
// was applied over the API, so this host's own config file has none of its
// scopes. No daemon here will serve it. The operator reads it with no daemon
// running, removes what fails and publishes it, and the next daemon serves
// every scope, with the Work that was open.
func TestDaemonServesAfterAnOfflineConfigApply(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	d := newDrill(t)
	drillOfflineConfig(t, d, "faultinject-shared", filepath.Join(d.root, "shared.db"))
}

// The same on a real PostgreSQL server (make test-postgres).
func TestPostgresServesAfterAnOfflineConfigApply(t *testing.T) {
	dsn := pgDSN(t)
	location := pgLocation(dsn, dsn.Host, pgSchema(t, dsn), "drill-offline")
	drillOfflineConfig(t, newDrill(t), "postgres", location)
}

func drillOfflineConfig(t *testing.T, d *drill, backend, location string) {
	ctx := context.Background()
	bins := packageBinaries(t)
	run := func(args ...string) (string, error) {
		out, err := exec.Command(daemonBinary(t), args...).CombinedOutput()
		return string(out), err
	}
	must := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return out
	}
	write := func(path string, data []byte) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	exited := func(i *instanceDaemon) {
		t.Helper()
		select {
		case <-i.exited:
		case <-time.After(45 * time.Second):
			t.Fatalf("the daemon kept running:\n%s", i.log())
		}
	}

	// One host has the notes package, and is given its config over the API.
	stateA, stateB := filepath.Join(d.root, "a"), filepath.Join(d.root, "b")
	dir, _ := assemble(t, t.TempDir(), bins["notes-extension"])
	must("--data-dir", stateA, "extension", "install", dir, "--config", d.config)
	holder := startInstanceOn(t, d, "a", backend, location)
	waitFor(t, "the first host serving", holder.serving)
	service := write(filepath.Join(d.root, "service.json"), []byte(`{"notes":[]}`))
	var doc map[string]any
	if err := json.Unmarshal(drillConfig(d.root, map[string]any{"retry_delays_seconds": []int{1, 1}}), &doc); err != nil {
		t.Fatal(err)
	}
	doc["scopes"] = append(doc["scopes"].([]any), map[string]any{"id": "noted", "name": "noted",
		"extensions": []any{map[string]any{"name": "notes", "type": "notes", "config": map[string]any{"service": service, "scope": "noted"}}}})
	applied, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	must("--data-dir", stateA, "config", "apply", write(filepath.Join(d.root, "applied.json"), applied))
	if _, err := holder.c.SubmitEvent(ctx, client.EventRequest{ScopeID: "drill", Type: "drill.event", DeliveryID: "offline-1", CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit-offline-1"); err != nil {
		t.Fatal(err)
	}
	var open client.Work
	waitFor(t, "the Work waiting", func() bool {
		page, err := holder.c.Works(ctx, url.Values{"scope_id": {"drill"}})
		if err != nil || len(page.Items) != 1 {
			return false
		}
		open = page.Items[0]
		return open.State == "waiting"
	})

	// Another host has no such package, and a config file of its own.
	own := write(filepath.Join(d.root, "host-b", "config.json"), takeoverScope(t, "local-only", []any{}))
	standby := startInstanceOn(t, d, "b", backend, location, "--config", own)
	exited(standby)
	log := standby.log()
	for _, want := range []string{"it uses notes", "config export --offline FILE", "config apply --offline FILE --generation 2", "--adopt-config 2"} {
		if !strings.Contains(log, want) {
			t.Fatalf("the refusal doesn't say %q:\n%s", want, log)
		}
	}
	stored := filepath.Join(d.root, "stored.json")
	if out := must("--data-dir", stateB, "config", "export", "--offline", stored); !strings.Contains(out, "stored generation 2") {
		t.Fatalf("export: %s", out)
	}
	raw, err := os.ReadFile(stored)
	if err != nil {
		t.Fatal(err)
	}
	doc = nil
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, sc := range doc["scopes"].([]any) {
		if sc := sc.(map[string]any); sc["id"] == "noted" {
			if sc["extensions"] == nil {
				t.Fatalf("the stored document lacks the failing entry:\n%s", raw)
			}
			delete(sc, "extensions")
		}
	}
	edited, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	apply := []string{"--data-dir", stateB, "config", "apply", "--offline", write(filepath.Join(d.root, "edited.json"), edited), "--generation", "2", "--config", own}
	if out, err := run(apply...); err == nil || !strings.Contains(out, "another instance is running on this state") {
		t.Fatalf("published under a live holder: %v\n%s", err, out)
	}
	if err := holder.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	exited(holder)

	// The file --adopt-config takes lacks a scope with open Work.
	adopting := startInstanceOn(t, d, "b", backend, location, "--config", own, "--adopt-config", "2")
	exited(adopting)
	if log := adopting.log(); !strings.Contains(log, "scope in use") {
		t.Fatalf("adopting this host's file: %s", log)
	}
	// Unedited, the document fails here as it does for the daemon.
	if out, err := run("--data-dir", stateB, "config", "apply", "--offline", stored, "--config", own); err == nil || !strings.Contains(out, "unknown_registration") {
		t.Fatalf("published the unedited document: %v\n%s", err, out)
	}
	if out := must(apply...); !strings.Contains(out, `"generation": "3"`) || !strings.Contains(out, `"replaced_generation": "2"`) {
		t.Fatalf("apply: %s", out)
	}

	fixed := startInstanceOn(t, d, "b", backend, location, "--config", own)
	waitFor(t, "the host serving the published config", func() bool {
		select {
		case <-fixed.exited:
			t.Fatalf("the daemon refused the published config:\n%s", fixed.log())
		default:
		}
		return fixed.serving()
	})
	config, err := fixed.c.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var scopes []string
	for _, sc := range config.Scopes {
		scopes = append(scopes, sc.ID)
	}
	if config.Generation != "3" || strings.Join(scopes, " ") != "drill noted" {
		t.Fatalf("serving generation %s with scopes %v", config.Generation, scopes)
	}
	w, err := fixed.c.Work(ctx, open.ID)
	if err != nil || w.State != "waiting" {
		t.Fatalf("the open Work: %+v %v", w, err)
	}
	if _, err := fixed.c.Wake(ctx, w.ID, client.WakeRequest{ExpectedRevision: w.Revision, Type: "drill.reply", DeliveryID: "reply-1", CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "wake-1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the open Work completing", func() bool {
		w, err := fixed.c.Work(ctx, open.ID)
		return err == nil && w.State == "completed"
	})
	// The host's own file was neither read nor written.
	if now, err := os.ReadFile(own); err != nil || !bytes.Equal(now, takeoverScope(t, "local-only", []any{})) {
		t.Fatalf("the host's config file changed: %v\n%s", err, now)
	}
}
