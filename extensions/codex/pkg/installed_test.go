package codexext_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extensions/codex"
	codexext "github.com/open-conduit/open-conduit/extensions/codex/pkg"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
)

// TestInstalledCheck: doctor's codex check runs `codex --version` for each
// binary the bindings run on this host, and fails, saying what to do, when
// one isn't there. A binding in a container needs no codex here, so it is
// named and never fails the check.
func TestInstalledCheck(t *testing.T) {
	if !slices.ContainsFunc(codexext.Manifest().Provides.Checks, func(c protocol.CheckDecl) bool {
		return c.Name == codex.InstalledCheckName && c.Offline && !c.Deep
	}) {
		t.Fatalf("checks %+v, want codex, run with no daemon and without secrets", codexext.Manifest().Provides.Checks)
	}
	dir := t.TempDir()
	here, gone := filepath.Join(dir, "codex"), filepath.Join(dir, "nowhere", "codex")
	if err := os.WriteFile(here, []byte("#!/bin/sh\n[ \"$*\" = --version ] && echo codex-cli 0.99.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	probed := binding("probed", map[string]any{"binary": gone}, protocol.IsolationContainer)
	probed.Probed = true
	remote := binding("remote", map[string]any{"binary": gone}, protocol.IsolationContainer)
	h := sdktest.New(t, codexext.Build())
	run := func(bindings ...protocol.CheckBinding) protocol.CheckRunResult {
		t.Helper()
		got, err := h.CheckRun(context.Background(), protocol.CheckRunParams{Check: codex.InstalledCheckName,
			Config: protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "eng", Bindings: bindings}}}})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	agent := binding("agent", map[string]any{"binary": here}, "")
	got := run(agent, probed, remote, protocol.CheckBinding{Name: "other", Executor: "shell"})
	want := []string{"codex: codex-cli 0.99.0", "in their container images, not on the host: eng/probed",
		"not checked: in containers whose provider tests no version, not on the host: eng/remote"}
	if !got.OK || got.Status != "ok" || got.Code != "installed" || !slices.Equal(got.Items, want) {
		t.Errorf("installed: %+v, want items %q", got, want)
	}

	got = run(agent, binding("lost", map[string]any{"binary": gone}, protocol.IsolationSandbox))
	if got.OK || got.Status != "fail" || got.Code != "codex_missing" || len(got.Items) != 2 ||
		!strings.Contains(strings.Join(got.Items, "\n"), "codex (bindings eng/lost): not runnable; install the Codex CLI") {
		t.Errorf("one missing: %+v", got)
	}

	if got = run(probed, remote); !got.OK || got.Status != "info" || got.Code != "in_container" {
		t.Errorf("containers only: %+v", got)
	}
	if got = run(); !got.OK || got.Status != "info" || got.Code != "not_configured" {
		t.Errorf("no codex bindings: %+v", got)
	}
}
