package claudecode_test

import (
	"encoding/json"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/claudecode"
)

// refusals are the fields a binding config is refused for, each as path: code.
func refusals(config string, secrets []string, resource bool) []string {
	var out []string
	for _, d := range extension.ConfigDiagnostics((&claudecode.Executor{}).ValidateConfigWithResource(json.RawMessage(config), secrets, resource)) {
		out = append(out, d.Path+": "+d.Code)
	}
	return out
}

// A dir beside a resource failed each run, so it is refused. Each alone is fine.
func TestDirBesideAResourceIsRefused(t *testing.T) {
	if got := refusals(`{"dir":"/srv/app"}`, nil, true); len(got) != 1 || got[0] != "/dir: resource_conflict" {
		t.Errorf("both: %v", got)
	}
	if got := refusals(`{"dir":"/srv/app"}`, nil, false); len(got) != 0 {
		t.Errorf("dir alone: %v", got)
	}
	if got := refusals(`{}`, nil, true); len(got) != 0 {
		t.Errorf("resource alone: %v", got)
	}
}

// A variable holds one secret, so two that go to the same one are refused,
// whether secret_env or their names send them there.
func TestTwoSecretsInOneVariableAreRefused(t *testing.T) {
	for _, c := range []struct {
		config  string
		secrets []string
		want    string
	}{
		{`{"secret_env":{"a":"K","b":"K"}}`, []string{"a", "b"}, "/secret_env/b: duplicate_env"},
		{`{"secret_env":{"a":"B"}}`, []string{"a", "b"}, "/secret_env: duplicate_env"},
		{`{"env":{}}`, []string{"api-key", "api.key"}, "/secret_env: duplicate_env"},
		{`{"secret_env":{"a":"K","b":"L"}}`, []string{"a", "b"}, ""},
		{`{"secret_env":{"api.key":"OTHER"}}`, []string{"api-key", "api.key"}, ""},
	} {
		got := refusals(c.config, c.secrets, false)
		if c.want == "" && len(got) != 0 || c.want != "" && (len(got) != 1 || got[0] != c.want) {
			t.Errorf("%s with %v: got %v, want %q", c.config, c.secrets, got, c.want)
		}
	}
}

// The provider's token goes to the provider's own variable, so what its name
// would make isn't taken.
func TestProviderSecretTakesNoVariable(t *testing.T) {
	config := `{"provider":{"base_url":"https://x.example","auth_token_secret":"api-key"}}`
	if got := refusals(config, []string{"api-key", "api.key"}, false); len(got) != 0 {
		t.Errorf("got %v", got)
	}
}

func TestBranchGitCantMakeIsRefused(t *testing.T) {
	if got := refusals(`{"branch":"agent/{issue}"}`, nil, true); len(got) != 1 || got[0] != "/branch: unknown_placeholder" {
		t.Errorf("unknown placeholder: %v", got)
	}
	if got := refusals(`{"branch":"agent/issue-{number}"}`, nil, true); len(got) != 0 {
		t.Errorf("good: %v", got)
	}
}
