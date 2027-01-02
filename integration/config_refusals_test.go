package integration_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/internal/bootstrap"
	"github.com/open-conduit/open-conduit/internal/config"
)

// refusal is one wrong setting, and what `config check` must print for it: the
// field, as a pointer within the config object, and part of the reason.
type refusal struct{ config, path, why string }

// TestConfigRefusalsSayWhy: what `config check` prints for each setting the
// executors, git and srt refuse, from the installed packages: the field that is
// wrong and what is allowed, never only that the config was refused (#1797).
// TestPackageConfigRefusalsSayWhy has the other packages.
func TestConfigRefusalsSayWhy(t *testing.T) {
	releaseLayout(t)
	const model = `"base_url":"https://example.com/v1","model":"m"`
	for _, p := range []struct {
		name string
		// at is where the config object is in a binding; binding is the
		// binding with config there.
		at       string
		binding  func(config json.RawMessage) map[string]any
		accepted string
		refusals []refusal
	}{
		{"codex", "config", executorBinding("codex"), `{"sandbox":"workspace-write"}`, []refusal{
			{`{"sandbx":"read-only"}`, "/sandbx", "allowed fields are binary, model, sandbox"},
			{`{"model":5}`, "/model", "must be a string"},
			{`{"binary":"a\u0000b"}`, "/binary", "must not contain NUL"},
			{`{"model":"a\u0000b"}`, "/model", "must not contain NUL"},
			{`{"args":"a\u0000b"}`, "/args", "must not contain NUL"},
			{`{"branch":"a\u0000b"}`, "/branch", "must not contain NUL"},
			{`{"workspace_mode":"a\u0000b"}`, "/workspace_mode", "must not contain NUL"},
			{`{"extra_args":["--search","a\u0000b"]}`, "/extra_args/1", "must not contain NUL"},
			{`{"sandbox":"nonsense"}`, "/sandbox", "must be read-only, workspace-write or danger-full-access"},
			{`{"asks":{"Not A Status":"x"}}`, "/asks", "must map turn statuses to a few words"},
			{`{"playbook":"Work Issue"}`, "/playbook", "must be a skill name"},
			{`{"dir":"relative"}`, "/dir", "dir must be a clean absolute path"},
			{`{"plugin_dir":"/a/../b"}`, "/plugin_dir", "plugin_dir must be a clean absolute path"},
			{`{"handoff_minutes":-1}`, "/handoff_minutes", "between 0 and 10080"},
			{`{"cold_turns":"restart"}`, "/cold_turns", "must be handoff or resume"},
			{`{"handoff_tokens":-1}`, "/handoff_tokens", "must not be negative"},
			{`{"auto_compact_tokens":-1}`, "/auto_compact_tokens", "must not be negative"},
			{`{"extra_args":["--search","--json"]}`, "/extra_args/1", "may not set the session"},
			{`{"extra_args":["-c"]}`, "/extra_args/0", "must be followed by"},
			{`{"extra_args":["-c","model=\"o3\""]}`, "/extra_args/1", "may not set the session"},
			{`{"extra_args":["-c","model_providers.x.wire_api=\"chat\""]}`, "/extra_args/1", "speaks only the Responses API"},
			{`{"provider":{"id":"or","base_url":"https://example.com/v1"},"extra_args":["-c","model_provider=\"x\""]}`, "/extra_args/1", "set them in provider"},
			{`{"env":{"OS_TOKEN":"x"}}`, "/env/OS_TOKEN", "non-reserved (OS_*)"},
			{`{"pass_env":["HOME","1BAD"]}`, "/pass_env/1", "must be valid"},
			{`{"secret_env":{"key":"OS_X"}}`, "/secret_env/key", "non-reserved (OS_*)"},
			{`{"secret_env":{"other":"X"}}`, "/secret_env/other", "add it to the binding's secret_names"},
			{`{"timeout_seconds":-1}`, "/timeout_seconds", "between 0 and 31536000"},
			{`{"provider":{"id":"a\u0000b","base_url":"https://example.com/v1"}}`, "/provider", "must not contain NUL"},
			{`{"provider":{"id":"Router","base_url":"https://example.com/v1"}}`, "/provider/id", "must be lower-case letters"},
			{`{"provider":{"id":"openai","base_url":"https://example.com/v1"}}`, "/provider/id", "choose another id"},
			{`{"provider":{"id":"or","base_url":"https://example.com/v1","wire_api":"chat"}}`, "/provider/wire_api", "speaks only the Responses API"},
			{`{"provider":{"id":"or","base_url":"https://example.com/v1","wire_api":"grpc"}}`, "/provider/wire_api", "must be responses, or left out"},
			{`{"provider":{"id":"or","base_url":"example.com"}}`, "/provider/base_url", "must be an absolute http or https URL"},
			{`{"provider":{"id":"or","base_url":"https://example.com/v1/chat/completions"}}`, "/provider/base_url", "speaks only the Responses API"},
			{`{"provider":{"id":"or","base_url":"https://example.com/v1/responses"}}`, "/provider/base_url", "not an endpoint under it"},
			{`{"provider":{"id":"or","base_url":"https://example.com/v1"},"env":{"OC_PROVIDER_API_KEY":"x"}}`, "/env/OC_PROVIDER_API_KEY", "remove it from env"},
			{`{"provider":{"id":"or","base_url":"https://example.com/v1","api_key_secret":"key"},"secret_env":{"key":"X"}}`, "/secret_env/key", "don't map it in secret_env"},
			{`{"provider":{"id":"or","base_url":"https://example.com/v1","api_key_secret":"other"}}`, "/provider/api_key_secret", "add it to the binding's secret_names"},
		}},
		{"codex with a secret named for the toolbelt", "config", executorBinding("codex", "os_token"), `{"secret_env":{"os_token":"TOKEN"}}`, []refusal{
			{`{}`, "/secret_env", "a selected secret maps to a reserved OS_* variable"},
		}},
		{"shell", "config", executorBinding("shell"), `{"command":"true"}`, []refusal{
			{`{"command":"true","timeout":5}`, "/timeout", "allowed fields are command, argv, dir"},
			{`{}`, "", "exactly one of command or argv is required"},
			{`{"command":"true","argv":["true"]}`, "/argv", "exactly one of command or argv is required"},
			{`{"argv":[""]}`, "/argv/0", "must name a program"},
			{`{"argv":["a","b\u0000c"]}`, "/argv/1", "must not contain NUL"},
			{`{"command":"a\u0000b"}`, "/command", "must not contain NUL"},
			{`{"command":"true","dir":"relative"}`, "/dir", "must be a clean absolute path"},
			{`{"command":"true","env":{"1BAD":"x"}}`, "/env/1BAD", "must be valid"},
			{`{"command":"true","secret_env":{"key":"OS_X"}}`, "/secret_env/key", "non-reserved (OS_*)"},
			{`{"command":"true","secret_env":{"other":"X"}}`, "/secret_env/other", "add it to the binding's secret_names"},
			{`{"command":"true","timeout_seconds":-1}`, "/timeout_seconds", "between 0 and 31536000"},
		}},
		{"shell with a secret named for the toolbelt", "config", executorBinding("shell", "os_token"), `{"command":"true","secret_env":{"os_token":"TOKEN"}}`, []refusal{
			{`{"command":"true"}`, "/secret_env", "a selected secret maps to a reserved OS_* variable"},
		}},
		{"chat-completions", "config", executorBinding("chat-completions"), `{` + model + `}`, []refusal{
			{`{` + model + `,"temperature":1}`, "/temperature", "allowed fields are base_url, model"},
			{`{"base_url":"example.com","model":"m"}`, "/base_url", "must be an http or https URL"},
			{`{"base_url":"https://example.com/v1"}`, "/model", "model is required"},
			{`{"base_url":"https://example.com/v1","model":"a\u0000b"}`, "/model", "must not contain NUL"},
			{`{` + model + `,"models":["a"," "]}`, "/models/1", "must be model names"},
			{`{` + model + `,"headers":{"A B":"x"}}`, "/headers/A B", "must be valid header names"},
			{`{` + model + `,"headers":{"Authorization":"x"}}`, "/headers/Authorization", "use api_key_secret"},
			{`{` + model + `,"playbook":"Work Issue"}`, "/playbook", "must be a skill name"},
			{`{` + model + `,"plugin_dir":"relative"}`, "/plugin_dir", "must be a clean absolute path"},
			{`{` + model + `,"args":"a\u0000b"}`, "/args", "must not contain NUL"},
			{`{` + model + `,"asks":{"Not A Status":"x"}}`, "/asks", "must map turn statuses to a few words"},
			{`{` + model + `,"operations":["github.*","Bad Name"]}`, "/operations/1", "must be operation names"},
			{`{` + model + `,"max_rounds":501}`, "/max_rounds", "between 1 and 500"},
			{`{` + model + `,"timeout_seconds":3601}`, "/timeout_seconds", "between 1 and 3600"},
			{`{` + model + `,"handoff_tokens":-1}`, "/handoff_tokens", "must not be negative"},
			{`{` + model + `,"request":{"messages":[]}}`, "/request/messages", "request may not set"},
			{`{` + model + `,"api_key_secret":"other"}`, "/api_key_secret", "add it to the binding's secret_names"},
		}},
		{"git", "resource/config", gitBinding, `{"checkout":"repo"}`, []refusal{
			{`{"checkout":"repo","brnach":"x"}`, "/brnach", "allowed fields are checkout, repository"},
			{`{}`, "", "checkout or repository is required"},
			{`{"checkout":"a\u0000b"}`, "/checkout", "must not contain NUL"},
			{`{"checkout":"repo","mode":"nonsense"}`, "/mode", "must be shared, work, fresh or clone"},
			{`{"checkout":"repo","clone_filter":"blob:none"}`, "/clone_filter", "is for a repository's clone"},
			{`{"checkout":"repo","remote":"../x"}`, "/remote", "must be a plain remote name"},
			{`{"checkout":"repo","base_branch":"a..b"}`, "/base_branch", "must be a valid branch name"},
			{`{"checkout":"repo","branch_template":"agent/{key}"}`, "/branch_template", "using only {work} and {scope}"},
			{`{"checkout":"repo","copy":[".env","/etc/passwd"]}`, "/copy/1", "copy entries must be clean relative paths"},
			{`{"checkout":"repo","setup_when":["../x"]}`, "/setup_when/0", "setup_when entries must be clean relative paths"},
			{`{"checkout":"repo","setup":"a\u0000b"}`, "/setup", "must not contain NUL"},
			{`{"checkout":"repo","setup_timeout_seconds":-1}`, "/setup_timeout_seconds", "between 0 and 31536000"},
			{`{"checkout":"repo","retain_failed_seconds":-1}`, "/retain_failed_seconds", "between 0 and 31536000"},
			{`{"checkout":"repo","disk_full_percent":101}`, "/disk_full_percent", "between 0 and 100"},
			{`{"checkout":"repo","disk_reserve_bytes":-1}`, "/disk_reserve_bytes", "0 or more"},
			{`{"checkout":"repo","repository":"https://example.com/r.git","mode":"clone"}`, "/repository", "not both"},
			{`{"repository":"https://user:pass@example.com/r.git"}`, "/repository", "without credentials"},
			{`{"repository":"https://example.com/r.git","mode":"work"}`, "/mode", "its mode is clone"},
			{`{"repository":"https://example.com/r.git","copy":[".env"]}`, "/copy", "copy reads the checkout"},
			{`{"repository":"https://example.com/r.git","dotenv":true}`, "/dotenv", "dotenv reads the checkout"},
			{`{"repository":"https://example.com/r.git","clone_filter":"tree:1"}`, "/clone_filter", "must be blob:none"},
		}},
		{"srt", "sandbox/config", srtBinding, `{"network":{"allow":["example.com"]}}`, []refusal{
			{`{"netwrok":{}}`, "/netwrok", "allowed fields are write, read, network"},
			{`{"network":{"allow":"*"}}`, "/network/allow", "must be an array"},
			{`{"network":{"allow":["example.com","https://example.com"]}}`, "/network/allow/1", "takes host names or *.domain"},
			{`{"write":["relative"]}`, "/write/0", "must be absolute"},
			{`{"write":["/tmp/*"]}`, "/write/0", "patterns aren't supported"},
			{`{"write":["/a\u0000b"]}`, "/write/0", "must not contain NUL"},
			{`{"read":{"deny":["/a","{elsewhere}/x"]}}`, "/read/deny/1", "must be absolute"},
			{`{"read":{"allow":["relative"]}}`, "/read/allow/0", "must be absolute"},
			{`{"sockets":["relative"]}`, "/sockets/0", "must be absolute"},
			{`{"unix_sockets":"some"}`, "/unix_sockets", "must be all, or left out"},
		}},
	} {
		t.Run(p.name, func(t *testing.T) {
			checkRefusals(t, place{list: "scopes/0/bindings", at: p.at, item: p.binding}, p.accepted, p.refusals)
		})
	}
}

// place is where a config document holds a package's config objects: in the
// items of list, each with its config at the path at. file is the document's
// own path, "" for one with no packages installed beside it.
type place struct {
	list, at string
	item     func(config json.RawMessage) map[string]any
	file     string
}

// checkRefusals checks what is shown for one package's configs at a place. One
// document holds every case, an item each, so the package starts once. The
// first is accepted, unless no config is ("" for one refused for what is
// beside it): the rest are refused for their one wrong setting and nothing
// about the document.
func checkRefusals(t *testing.T, at place, accepted string, refusals []refusal) {
	t.Helper()
	items := []any{}
	if accepted != "" {
		items = append(items, named(at.item(json.RawMessage(accepted)), 0))
	}
	for _, r := range refusals {
		items = append(items, named(at.item(json.RawMessage(r.config)), len(items)))
	}
	depth := strings.Count(at.list, "/") + 2
	shown := map[string][]string{}
	for _, d := range diagnose(t, at.file, at.list, items) {
		segments := strings.Split(d.Path, "/")
		of := strings.Join(segments[:min(depth, len(segments))], "/")
		shown[of] = append(shown[of], d.Path+"  "+d.Code+"  "+d.Message)
	}
	first := len(items) - len(refusals)
	if got := shown[at.list+"/0"]; first > 0 && len(got) != 0 {
		t.Errorf("%s: a good config is refused: %q", accepted, got)
	}
	for i, r := range refusals {
		of := fmt.Sprintf("%s/%d", at.list, first+i)
		got := shown[of]
		if len(got) != 1 || !strings.HasPrefix(got[0], of+"/"+at.at+r.path+"  ") || !strings.Contains(got[0], r.why) {
			t.Errorf("%s: shown %q, want one line at %q saying %q", r.config, got, r.path, r.why)
		}
	}
}

// diagnose is what `config check` says of the document at file whose list holds
// value.
func diagnose(t *testing.T, file, list string, value any) []config.Diagnostic {
	t.Helper()
	scope := map[string]any{"id": "s", "name": "S",
		"authorization": map[string]any{"connections": []any{"c0"}, "operations": []any{}, "read_scopes": []any{}},
		"bindings":      []any{named(executorBinding("shell")(json.RawMessage(`{"command":"true"}`)), 0)}, "routes": []any{},
		"secret_refs": map[string]any{"key": "env:OC_TEST_KEY", "os_token": "env:OC_TEST_TOKEN"}}
	doc := map[string]any{"version": 1, "settings": map[string]any{}, "connections": []any{}, "scopes": []any{scope}}
	switch list {
	case "connections":
		doc[list] = value
	case "settings/backup/destinations":
		doc["settings"] = map[string]any{"backup": map[string]any{"destinations": value}}
	case "settings/webhooks/tunnel":
		doc["settings"] = map[string]any{"webhooks": map[string]any{"addr": "127.0.0.1:0", "tunnel": value}}
	default:
		scope[strings.TrimPrefix(list, "scopes/0/")] = value
	}
	if list != "connections" {
		connections, granted := []any{}, []any{}
		if items, ok := value.([]any); ok {
			for _, item := range items {
				entry, _ := item.(map[string]any)
				if id, ok := entry["connection"].(string); ok && !slices.Contains(granted, any(id)) {
					connections, granted = append(connections, map[string]any{"id": id, "type": entry["type"], "config": map[string]any{}}), append(granted, id)
				}
			}
		}
		doc["connections"] = connections
		scope["authorization"].(map[string]any)["connections"] = granted
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	diags, err := bootstrap.ValidateConfigAt(file, data)
	if err != nil {
		t.Fatal(err)
	}
	return diags
}

// named names an item of a list by its place in it: a connection by its id, and
// anything else by its name.
func named(item map[string]any, i int) map[string]any {
	if _, ok := item["id"]; ok {
		item["id"] = fmt.Sprintf("c%d", i)
	} else {
		item["name"] = fmt.Sprintf("b%d", i)
	}
	return item
}

// executorBinding is a binding of executor that selects secrets, or key when
// none are named.
func executorBinding(executor string, secrets ...string) func(json.RawMessage) map[string]any {
	if len(secrets) == 0 {
		secrets = []string{"key"}
	}
	return func(config json.RawMessage) map[string]any {
		return map[string]any{"executor": executor, "requires": map[string]any{}, "operations": []any{}, "secret_names": secrets, "config": config}
	}
}

func gitBinding(config json.RawMessage) map[string]any {
	b := executorBinding("shell")(json.RawMessage(`{"command":"true"}`))
	b["resource"] = map[string]any{"provider": "git", "config": config}
	return b
}

func srtBinding(config json.RawMessage) map[string]any {
	b := executorBinding("shell")(json.RawMessage(`{"command":"true"}`))
	b["sandbox"] = map[string]any{"provider": "srt", "config": config}
	return b
}
