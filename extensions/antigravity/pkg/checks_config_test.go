package antigravityext

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
)

// config check is given what on a binding does nothing, and nothing about one
// whose settings all count. doctor is given the playbook that isn't there.
func TestConfigAndPlaybookChecks(t *testing.T) {
	good := protocol.CheckBinding{Name: "good", Executor: Name, TimeoutSeconds: 3600, Config: json.RawMessage(`{"branch":"agent/{key}","timeout_seconds":600}`), Resource: &protocol.CheckResource{Provider: "git"}}
	bad := protocol.CheckBinding{Name: "bad", Executor: Name, TimeoutSeconds: 3600, Config: json.RawMessage(`{"branch":"agent/{key}","timeout_seconds":7200}`)}
	lost := protocol.CheckBinding{Name: "lost", Executor: Name, Config: json.RawMessage(`{"playbook":"gone","plugin_dir":"` + t.TempDir() + `"}`)}
	declared := map[string]protocol.CheckDecl{}
	for _, c := range Manifest().Provides.Checks {
		declared[c.Name] = c
	}
	if c := declared[Name+"-config"]; !c.Config {
		t.Errorf("%s-config isn't one config check runs: %+v", Name, c)
	}
	if c := declared[Name+"-playbook"]; !c.Offline || c.Config {
		t.Errorf("%s-playbook: %+v", Name, c)
	}
	h := sdktest.New(t, Build())
	run := func(check string, b protocol.CheckBinding) []string {
		t.Helper()
		got, err := h.CheckRun(context.Background(), protocol.CheckRunParams{Check: Name + check, Config: protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "eng", Bindings: []protocol.CheckBinding{b}}}}})
		if err != nil {
			t.Fatal(err)
		}
		return got.Items
	}
	if got := run("-config", good); len(got) != 0 {
		t.Errorf("good: %v", got)
	}
	got := run("-config", bad)
	for i, want := range []string{"config.branch does nothing", "config.timeout_seconds (7200) is never reached"} {
		if len(got) <= i || !strings.Contains(got[i], "scope eng binding bad: "+want) {
			t.Errorf("bad: %v, want %q", got, want)
		}
	}
	if got := run("-playbook", lost); len(got) != 1 || !strings.Contains(got[0], "config.playbook names gone") {
		t.Errorf("lost: %v", got)
	}
	if got := run("-playbook", good); len(got) != 0 {
		t.Errorf("good playbook: %v", got)
	}
}
