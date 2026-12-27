package extension_test

import (
	"maps"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// TestApplyEnv: a layer replaces earlier variables, never supplies a
// toolbelt variable, and adds its git config entries after the ones
// already there.
func TestApplyEnv(t *testing.T) {
	vars := map[string]string{"PATH": "/bin", "MODE": "base"}
	extension.ApplyEnv(vars, map[string]string{"MODE": "workspace", "OS_TOKEN": "forged", "bad-name": "x", "NUL": "a\x00b",
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "commit.gpgsign", "GIT_CONFIG_VALUE_0": "false"})
	extension.ApplyEnv(vars, map[string]string{"GIT_AUTHOR_NAME": "bot",
		"GIT_CONFIG_COUNT": "2", "GIT_CONFIG_KEY_0": "credential.helper", "GIT_CONFIG_VALUE_0": "", "GIT_CONFIG_KEY_1": "credential.helper", "GIT_CONFIG_VALUE_1": "!other-helper"})
	extension.ApplyEnv(vars, nil)
	want := map[string]string{"PATH": "/bin", "MODE": "workspace", "GIT_AUTHOR_NAME": "bot",
		"GIT_CONFIG_COUNT": "3", "GIT_CONFIG_KEY_0": "commit.gpgsign", "GIT_CONFIG_VALUE_0": "false",
		"GIT_CONFIG_KEY_1": "credential.helper", "GIT_CONFIG_VALUE_1": "", "GIT_CONFIG_KEY_2": "credential.helper", "GIT_CONFIG_VALUE_2": "!other-helper"}
	if !maps.Equal(vars, want) {
		t.Errorf("env %v, want %v", vars, want)
	}
}

// TestGitTransportLayer: the layer routes each host's https remotes
// through the toolbelt's git transport, whose remote helper is `os
// git-remote`, and merges after the git config already there.
func TestGitTransportLayer(t *testing.T) {
	vars := map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "commit.gpgsign", "GIT_CONFIG_VALUE_0": "false"}
	extension.ApplyEnv(vars, extension.GitTransportLayer("github.com", "git.acme.test"))
	want := map[string]string{"GIT_CONFIG_COUNT": "5", "GIT_CONFIG_KEY_0": "commit.gpgsign", "GIT_CONFIG_VALUE_0": "false",
		"GIT_CONFIG_KEY_1": "alias.remote-open-conduit", "GIT_CONFIG_VALUE_1": "!os git-remote",
		"GIT_CONFIG_KEY_2": "protocol.open-conduit.allow", "GIT_CONFIG_VALUE_2": "always",
		"GIT_CONFIG_KEY_3": "url.open-conduit::https://github.com/.insteadOf", "GIT_CONFIG_VALUE_3": "https://github.com/",
		"GIT_CONFIG_KEY_4": "url.open-conduit::https://git.acme.test/.insteadOf", "GIT_CONFIG_VALUE_4": "https://git.acme.test/"}
	if !maps.Equal(vars, want) {
		t.Errorf("env %v, want %v", vars, want)
	}
}

// TestGitTransportSSHLayer: each repository's SSH addresses are sent to the
// transport as they are written, and there is no layer for none.
func TestGitTransportSSHLayer(t *testing.T) {
	want := map[string]string{"GIT_CONFIG_COUNT": "2",
		"GIT_CONFIG_KEY_0": "url.open-conduit::git@github.com:acme/shared.insteadOf", "GIT_CONFIG_VALUE_0": "git@github.com:acme/shared",
		"GIT_CONFIG_KEY_1": "url.open-conduit::ssh://git@github.com/acme/shared.insteadOf", "GIT_CONFIG_VALUE_1": "ssh://git@github.com/acme/shared"}
	if got := extension.GitTransportSSHLayer("github.com", "acme/shared"); !maps.Equal(got, want) {
		t.Errorf("layer %v, want %v", got, want)
	}
	if got := extension.GitTransportSSHLayer("github.com"); got != nil {
		t.Errorf("layer for no repository: %v", got)
	}
}

// TestParseGitSSHAddress: the addresses the layer sends are read as git reads
// them, and nothing else is: not another user, a port, or a host or path that
// ssh or the remote would take for an option.
func TestParseGitSSHAddress(t *testing.T) {
	for raw, want := range map[string][2]string{
		"git@github.com:acme/shared.git":       {"github.com", "acme/shared.git"},
		"git@github.com:acme/shared":           {"github.com", "acme/shared"},
		"ssh://git@github.com/acme/shared.git": {"github.com", "/acme/shared.git"},
		"ssh://git@github.com/acme/shared":     {"github.com", "/acme/shared"},
		"https://github.com/acme/shared.git":   {},
		"me@github.com:acme/shared.git":        {},
		"github.com:acme/shared.git":           {},
		"ssh://git@github.com:22/acme/shared":  {},
		"ssh://-oProxyCommand=x/acme/shared":   {},
		"git@-oProxyCommand=x:acme/shared":     {},
		"git@github.com:-x/shared":             {},
		"git@github.com:acme/a\nb":             {},
		"git@github.com:":                      {},
	} {
		host, path, ok := extension.ParseGitSSHAddress(raw)
		if ok != (want != [2]string{}) || host != want[0] || path != want[1] {
			t.Errorf("%q: %q %q %v, want %q", raw, host, path, ok, want)
		}
	}
}

// TestCheckRunFiles: a run layer's files are a few plain file names, never
// a path, an oversized file or one with a NUL.
func TestCheckRunFiles(t *testing.T) {
	if err := extension.CheckRunFiles(map[string]string{"config": "[profile read]\n", "a.b-c_d": ""}); err != nil {
		t.Fatal(err)
	}
	many := map[string]string{}
	for i := 0; i <= extension.MaxRunFiles; i++ {
		many[string(rune('a'+i))] = ""
	}
	big := string(make([]byte, extension.MaxRunFileBytes+1))
	for name, files := range map[string]map[string]string{
		"a path": {"../config": ""}, "nested": {"a/b": ""}, "hidden": {".config": ""}, "empty name": {"": ""},
		"too many": many, "too big": {"config": big}, "a NUL": {"config": "a\x00b"},
	} {
		if extension.CheckRunFiles(files) == nil {
			t.Errorf("accepted %s", name)
		}
	}
}
