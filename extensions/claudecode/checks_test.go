package claudecode_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extensions/claudecode"
	claudecodeext "github.com/open-conduit/open-conduit/extensions/claudecode/pkg"
	"github.com/open-conduit/open-conduit/protocol"
)

func TestConfigAndPlaybookChecks(t *testing.T) {
	run := func(name, config string, resource bool, isolation string) string {
		b := protocol.CheckBinding{Name: "agent", Executor: claudecode.Name, Config: json.RawMessage(config), Isolation: isolation}
		if resource {
			b.Resource = &protocol.CheckResource{Provider: "git"}
		}
		for i, c := range claudecodeext.Manifest().Provides.Checks {
			if c.Name == name {
				if c.Config != (name == claudecode.ConfigCheckName) {
					t.Errorf("%s: %+v", name, c)
				}
				res := claudecode.NewExtension().Checks()[i].Run(context.Background(), protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "eng", Bindings: []protocol.CheckBinding{b}}}})
				return strings.Join(res.Items, "\n")
			}
		}
		t.Fatalf("no check %s", name)
		return ""
	}
	dir := t.TempDir()
	lost := `{"playbook":"gone","plugin_dir":"` + dir + `"}`
	for _, c := range []struct {
		name, config string
		resource     bool
		isolation    string
		want         string
	}{
		{claudecode.ConfigCheckName, `{"branch":"agent/{key}"}`, false, "", "config.branch does nothing"},
		{claudecode.ConfigCheckName, `{"workspace_mode":"work"}`, false, "", "config.workspace_mode does nothing"},
		{claudecode.ConfigCheckName, `{"branch":"agent/{key}","workspace_mode":"work"}`, true, "", ""},
		{claudecode.ConfigCheckName, `{"model":"opus"}`, false, "", ""},
		{claudecode.PlaybookCheckName, lost, false, "", "config.playbook names gone"},
		{claudecode.PlaybookCheckName, lost, false, protocol.IsolationContainer, ""},
		{claudecode.PlaybookCheckName, `{"playbook":"gone"}`, false, "", ""},
	} {
		got := run(c.name, c.config, c.resource, c.isolation)
		if c.want == "" && got != "" || !strings.Contains(got, c.want) {
			t.Errorf("%s of %s: got %q, want %q", c.name, c.config, got, c.want)
		}
	}
}
