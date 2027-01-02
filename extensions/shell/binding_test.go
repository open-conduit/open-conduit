package shell_test

import (
	"encoding/json"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/shell"
)

// refusals are the fields a binding config is refused for, each as path: code.
func refusals(config string, secrets []string, resource bool) []string {
	var out []string
	for _, d := range extension.ConfigDiagnostics((&shell.Executor{}).ValidateConfigWithResource(json.RawMessage(config), secrets, resource)) {
		out = append(out, d.Path+": "+d.Code)
	}
	return out
}

// A dir beside a resource failed each run, so it is refused. Each alone is fine.
func TestDirBesideAResourceIsRefused(t *testing.T) {
	if got := refusals(`{"command":"true","dir":"/srv/app"}`, nil, true); len(got) != 1 || got[0] != "/dir: resource_conflict" {
		t.Errorf("both: %v", got)
	}
	if got := refusals(`{"command":"true","dir":"/srv/app"}`, nil, false); len(got) != 0 {
		t.Errorf("dir alone: %v", got)
	}
	if got := refusals(`{"command":"true"}`, nil, true); len(got) != 0 {
		t.Errorf("resource alone: %v", got)
	}
}
