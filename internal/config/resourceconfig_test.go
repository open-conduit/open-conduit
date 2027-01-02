package config

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// dirExecutor runs in a folder of its config's or in its resource, and
// refuses both.
type dirExecutor struct{ fakeExecutor }

func (dirExecutor) ValidateConfig(json.RawMessage, []string) error {
	panic("the host asks with the resource")
}

func (dirExecutor) ValidateConfigWithResource(c json.RawMessage, _ []string, resource bool) error {
	if resource && strings.Contains(string(c), `"dir"`) {
		return extension.Invalid("/dir", "conflicting_fields", "a binding with a resource cannot also set dir")
	}
	return nil
}

// An executor that asks to is told whether the binding has a resource, for its
// own config and for the config of each grant.
func TestExecutorConfigIsCheckedWithItsResource(t *testing.T) {
	reg := registry()
	reg.Executors["folder"] = dirExecutor{fakeExecutor{domain.Capabilities{Toolbelt: "cli", Workspace: true}}}
	check := func(binding string) error {
		_, err := Validate([]byte(`{"version":1,"settings":{},"connections":[],"scopes":[{"id":"s","name":"S","bindings":[`+binding+`]}]}`), reg)
		return err
	}
	resource := `"resource":{"provider":"git","config":{}}`
	for name, b := range map[string]string{
		"a folder alone":   `{"name":"b","executor":"folder","config":{"dir":"/srv"}}`,
		"a resource alone": `{"name":"b","executor":"folder","config":{},` + resource + `}`,
	} {
		if err := check(b); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, b := range map[string]string{
		"both":            `{"name":"b","executor":"folder","config":{"dir":"/srv"},` + resource + `}`,
		"both in a grant": `{"name":"b","executor":"folder","config":{},` + resource + `,"grants":[{"name":"g","config":{"dir":"/srv"}}]}`,
	} {
		if err := check(b); err == nil || !strings.Contains(err.Error(), "dir: conflicting_fields") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
