package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
)

// OfflineChecks validates the config without a daemon and names the
// daemon's checks it skipped; an invalid config stops at its diagnostics.
// The packages' offline checks (claude-code's, GitHub's) need the release
// layout: integration's TestOfflineDoctorRunsPackageChecks.
func TestOfflineChecks(t *testing.T) {
	config := `{
  "version": 1, "settings": {}, "connections": [],
  "scopes": [{"id": "ops", "name": "Operations", "authorization": {"connections": [], "operations": [], "read_scopes": []}, "secret_refs": {}}]
}`
	checks := OfflineChecks(context.Background(), "/cfg/config.json", []byte(config))
	got := map[string]runtime.Check{}
	for _, c := range checks {
		got[c.Name] = c
	}
	if got["config"].Status != runtime.CheckOK || !strings.Contains(checks[len(checks)-1].Detail, "storage") {
		t.Fatalf("offline checks: %+v", checks)
	}

	checks = OfflineChecks(context.Background(), "/cfg/config.json", []byte(`{"version": 1}`))
	if len(checks) != 2 || checks[1].Name != "skipped" || checks[0].Name != "config" || checks[0].Status != runtime.CheckFail || len(checks[0].Items) == 0 {
		t.Fatalf("invalid config: %+v", checks)
	}
}

// TestOfflineChecksOfAnExtensionThatCannotStart (#1619): without a daemon too,
// a config whose extension can't be asked is said to be unchecked, not invalid.
func TestOfflineChecksOfAnExtensionThatCannotStart(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.json")
	dir := filepath.Join(filepath.Dir(configPath), extproc.Dir, "acme")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		protocol.ManifestFile: `{"protocol":[1],"name":"acme","version":"1.0.0","command":["./acme"],"provides":{"extensions":[{"type":"acme"}]}}`,
		"acme":                "#!/bin/sh\nexit 1\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	c := OfflineChecks(context.Background(), configPath, []byte(`{"version":1,"settings":{},"connections":[],"scopes":[{"id":"ops","name":"ops","secret_refs":{},
		"authorization":{"connections":[],"operations":[],"read_scopes":[]},
		"extensions":[{"name":"acme","type":"acme","secret_names":[],"config":{}}]}]}`))[0]
	if c.Status != runtime.CheckFail || c.Code != "unchecked" || !strings.HasSuffix(c.Detail, ": acme") || len(c.Items) != 2 ||
		!strings.Contains(strings.Join(c.Items, "\n"), "scopes/0/extensions/0/config: extension_unavailable: ") || !strings.Contains(strings.Join(c.Items, "\n"), "could not start to validate") {
		t.Fatalf("config check %+v", c)
	}
}
