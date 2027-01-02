package config

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

type fakeExecutor struct{ caps domain.Capabilities }

func (f fakeExecutor) Capabilities() domain.Capabilities { return f.caps }
func (fakeExecutor) Run(context.Context, extension.RunRequest) (extension.RunHandle, error) {
	return nil, errors.New("unused")
}
func (fakeExecutor) Recover(context.Context, extension.RunRequest, domain.Payload) (extension.RunHandle, error) {
	return nil, extension.ErrNotAdoptable
}

type validatingExecutor struct{ fakeExecutor }

func (validatingExecutor) ValidateConfig(c json.RawMessage, names []string) error {
	if !strings.Contains(string(c), "command") || len(names) != 0 {
		return errors.New("rejected secret-looking value")
	}
	return nil
}

// toolsExecutor refuses a config whose builtin_tools is set while its
// extra_args sets --tools, naming both fields.
type toolsExecutor struct{ fakeExecutor }

func (toolsExecutor) ValidateConfig(c json.RawMessage, _ []string) error {
	var cfg struct {
		BuiltinTools []string `json:"builtin_tools"`
		ExtraArgs    []string `json:"extra_args"`
	}
	_ = json.Unmarshal(c, &cfg)
	if cfg.BuiltinTools != nil && slices.Contains(cfg.ExtraArgs, "--tools") {
		ce := extension.Invalid("/extra_args/0", "reserved_argument", "extra_args must not set --tools when builtin_tools is set")
		ce.Add("/builtin_tools", "conflicting_fields", "builtin_tools conflicts with --tools in extra_args")
		return ce
	}
	return nil
}

type injectExecutor struct{ fakeExecutor }

func (injectExecutor) Inject(context.Context, domain.ID, domain.Event) error { return nil }

type interruptExecutor struct{ fakeExecutor }

func (interruptExecutor) Interrupt(context.Context, domain.ID) error { return nil }

// registry mirrors the synthetic registrations of scripts/check-config-contract.py.
func registry() Registry {
	return Registry{
		Executors: map[string]extension.Executor{
			"shell":         fakeExecutor{domain.Capabilities{Toolbelt: "cli"}},
			"support_agent": injectExecutor{fakeExecutor{domain.Capabilities{Toolbelt: "mcp", Inject: true}}},
			"coding_agent":  interruptExecutor{fakeExecutor{domain.Capabilities{Toolbelt: "mcp", Interrupt: true, Workspace: true, Sandbox: true}}},
		},
		Handlers:    map[string]bool{"manual": true, "thread": true, "issue": true},
		Extensions:  map[string]ExtensionType{"chat_ingress": {Ingress: true}, "code_ingress": {Ingress: true}, "schedule": {}},
		Connections: map[string]func(json.RawMessage) error{"chat": nil, "code": nil},
		Resources:   map[string]bool{"git": true},
		// A package's tunnel type checks its own config; one without a
		// check accepts any object.
		Tunnels: map[string]func(json.RawMessage) error{
			"ngrok": func(raw json.RawMessage) error {
				if strings.Contains(string(raw), "refused") {
					return errors.New("the package refused the tunnel config")
				}
				return nil
			},
			"tailscale-funnel": nil,
		},
	}
}

func example(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "architecture", "examples", "config", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}
func generic(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}
func encode(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
func diagnostics(t *testing.T, err error) []Diagnostic {
	t.Helper()
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected ValidationError, got %v", err)
	}
	return ve.Diagnostics
}
func codes(diags []Diagnostic) []string {
	var out []string
	for _, d := range diags {
		out = append(out, d.Code)
	}
	return out
}
func scopes(m map[string]any) []any { return m["scopes"].([]any) }
func scope(m map[string]any, i int) map[string]any {
	return scopes(m)[i].(map[string]any)
}
func entry(m map[string]any, i int, category string, j int) map[string]any {
	return scope(m, i)[category].([]any)[j].(map[string]any)
}
func clone(t *testing.T, m map[string]any) map[string]any { return generic(t, encode(t, m)) }

func TestExamplesValidate(t *testing.T) {
	for _, name := range []string{"workspace-free", "git-scope", "shell-job", "inheritance"} {
		if _, err := Validate(example(t, name), registry()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestInvalidCapabilityDiagnostic(t *testing.T) {
	_, err := Validate(example(t, "invalid-capability"), registry())
	diags := diagnostics(t, err)
	want := "scopes/0/bindings/0/requires/inject: unsupported_capability: executor shell has no inject; select an inject executor or remove the requirement and set route unsupported_fallback=queue"
	if len(diags) != 1 || diags[0].String() != want {
		t.Fatalf("diagnostics %v", diags)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatal(err)
	}
}

func TestInheritance(t *testing.T) {
	snap, err := Validate(example(t, "inheritance"), registry())
	if err != nil {
		t.Fatal(err)
	}
	child, ok := snap.Scope("child")
	if !ok {
		t.Fatal("child missing")
	}
	var routes []string
	for _, r := range child.Routes {
		routes = append(routes, r.Name)
	}
	if !slices.Equal(routes, []string{"incoming", "second"}) || child.Routes[0].ActivePolicy != "inject" || child.Routes[0].UnsupportedFallback != "queue" {
		t.Fatalf("routes %+v", child.Routes)
	}
	if string(child.Bindings[0].Config) != `{"command":"printf hello"}` {
		t.Fatalf("binding config %s", child.Bindings[0].Config)
	}
	if _, ok := child.SecretRefs["temporary"]; ok || child.SecretRefs["retained"] != "env:RETAINED" {
		t.Fatalf("secret refs %v", child.SecretRefs)
	}
	if child.ParentID != "parent" || !child.Enabled || child.Concurrency != 4 || child.AdmissionLimit != 0 {
		t.Fatalf("child %+v", child)
	}
	if !slices.Equal(child.Authorization.Operations, []string{"emit", "read_context", "declare_outcome"}) {
		t.Fatalf("inherited authorization %+v", child.Authorization)
	}
	if !slices.Equal(snap.Order, []domain.ID{"parent", "child"}) || snap.Settings.TimeoutSeconds != 3600 || snap.Settings.JobConcurrency != 4 || !slices.Equal(snap.Settings.RetryDelaysSeconds, []int{300, 600}) {
		t.Fatalf("snapshot %+v", snap)
	}
}

func TestValidCommandReference(t *testing.T) {
	m := generic(t, example(t, "inheritance"))
	scope(m, 0)["secret_refs"].(map[string]any)["temporary"] = "cmd:printf token"
	if _, err := Validate(encode(t, m), registry()); err != nil {
		t.Fatal(err)
	}
}

func TestMutations(t *testing.T) {
	base := generic(t, example(t, "inheritance"))
	secret := func(v string) func(map[string]any) {
		return func(m map[string]any) { scope(m, 0)["secret_refs"].(map[string]any)["temporary"] = v }
	}
	cases := []struct {
		code   string
		mutate func(map[string]any)
	}{
		{"unknown_field", func(m map[string]any) { m["unrecognized"] = true }},
		{"invalid_value", func(m map[string]any) { m["settings"].(map[string]any)["causal_max_depth"] = 0 }},
		{"invalid_value", func(m map[string]any) { entry(m, 0, "routes", 0)["active_policy"] = "coalesce" }},
		{"invalid_value", secret("literal-secret")},
		{"invalid_value", secret("cmd:printf token\n")},
		{"invalid_value", secret("cmd:printf\rtoken")},
		{"scope_cycle", func(m map[string]any) { scope(m, 0)["parent"] = "child" }},
		{"unknown_scope", func(m map[string]any) { scope(m, 1)["parent"] = "absent" }},
		{"duplicate_name", func(m map[string]any) {
			s := scope(m, 0)
			s["routes"] = append(s["routes"].([]any), clone(t, entry(m, 0, "routes", 0)))
		}},
		{"authority_widening", func(m map[string]any) {
			scope(m, 1)["authorization"] = map[string]any{"connections": []any{}, "operations": []any{"emit", "wait"}, "read_scopes": []any{}}
		}},
		{"limit_widening", func(m map[string]any) { scope(m, 1)["limits"] = map[string]any{"concurrency": 5} }},
		{"missing_binding", func(m map[string]any) {
			s := scope(m, 1)
			s["bindings"] = append(s["bindings"].([]any), map[string]any{"name": "run", "disabled": true})
		}},
		{"unsupported_policy", func(m map[string]any) { delete(entry(m, 1, "routes", 0), "unsupported_fallback") }},
		{"unknown_secret", func(m map[string]any) { entry(m, 1, "bindings", 0)["secret_names"] = []any{"temporary"} }},
		{"connection_denied", func(m map[string]any) { entry(m, 1, "bindings", 0)["connection"] = "ungranted" }},
		{"resource_required", func(m map[string]any) { entry(m, 1, "bindings", 0)["requires"] = map[string]any{"workspace": true} }},
		{"unknown_disabled_entry", func(m map[string]any) {
			s := scope(m, 1)
			s["routes"] = append(s["routes"].([]any), map[string]any{"name": "missing", "disabled": true})
		}},
	}
	if len(cases) != 17 {
		t.Fatal("all 17 oracle mutations must be ported")
	}
	for i, c := range cases {
		m := clone(t, base)
		c.mutate(m)
		_, err := Validate(encode(t, m), registry())
		if got := codes(diagnostics(t, err)); !slices.Contains(got, c.code) {
			t.Fatalf("mutation %d: want %s, got %v", i, c.code, got)
		}
		if strings.Contains(err.Error(), "printf") || strings.Contains(err.Error(), "literal-secret") {
			t.Fatalf("mutation %d echoed a value: %v", i, err)
		}
	}
}

func TestDiagnosticPaths(t *testing.T) {
	m := generic(t, example(t, "inheritance"))
	delete(entry(m, 1, "routes", 0), "unsupported_fallback")
	entry(m, 1, "bindings", 0)["secret_names"] = []any{"temporary"}
	scope(m, 1)["limits"] = map[string]any{"concurrency": 5}
	_, err := Validate(encode(t, m), registry())
	got := diagnostics(t, err)
	want := []string{"scopes/1/bindings/0/secret_names: unknown_secret", "scopes/1/limits/concurrency: limit_widening", "scopes/1/routes/0/active_policy: unsupported_policy"}
	if len(got) != len(want) {
		t.Fatalf("diagnostics %v", got)
	}
	for i, d := range got {
		if d.Path+": "+d.Code != want[i] {
			t.Fatalf("diagnostics %v", got)
		}
	}
	// Inherited entries revalidated in a descendant are named by entry name.
	m = generic(t, example(t, "inheritance"))
	s := scope(m, 1)
	s["bindings"] = []any{map[string]any{"name": "run", "disabled": true}}
	s["routes"] = []any{}
	_, err = Validate(encode(t, m), registry())
	got = diagnostics(t, err)
	if len(got) != 2 || got[0].Path != "scopes/1/routes/incoming/binding" || got[1].Path != "scopes/1/routes/second/binding" {
		t.Fatalf("diagnostics %v", got)
	}
	// Repeated validation yields identical, sorted diagnostics.
	_, again := Validate(encode(t, m), registry())
	if err.Error() != again.Error() {
		t.Fatal("nondeterministic diagnostics")
	}
}

func TestIndependentDiagnostics(t *testing.T) {
	m := generic(t, example(t, "git-scope"))
	m["connections"] = append(m["connections"].([]any), map[string]any{"id": "code", "type": "unknown", "config": map[string]any{}})
	entry(m, 0, "bindings", 0)["executor"] = "absent"
	entry(m, 0, "routes", 0)["handler"] = "absent"
	entry(m, 0, "extensions", 0)["config"].(map[string]any)["scope"] = "other"
	entry(m, 0, "extensions", 0)["type"] = "chat_ingress"
	scope(m, 0)["authorization"].(map[string]any)["read_scopes"] = []any{"absent"}
	entry(m, 0, "bindings", 0)["resource"].(map[string]any)["provider"] = "svn"
	_, err := Validate(encode(t, m), registry())
	got := diagnostics(t, err)
	want := []string{
		"connections/1/id: duplicate_id", "connections/1/type: unknown_registration",
		"scopes/0/authorization/read_scopes: unknown_reference",
		"scopes/0/bindings/0/executor: unknown_registration", "scopes/0/bindings/0/resource/provider: unknown_registration",
		"scopes/0/extensions/0/config/scope: ingress_target_mismatch", "scopes/0/routes/0/handler: unknown_registration",
	}
	if len(got) != len(want) {
		t.Fatalf("diagnostics %v", got)
	}
	for i, d := range got {
		if d.Path+": "+d.Code != want[i] {
			t.Fatalf("diagnostics %v", got)
		}
	}
}

// TestGrantDiagnosticsPointIntoTheDocument: a refusal with a grant applied
// is reported at the grant's config for a field the grant sets, and at the
// binding's own config for one the binding sets, so every path exists.
func TestGrantDiagnosticsPointIntoTheDocument(t *testing.T) {
	reg := registry()
	reg.Executors["shell"] = toolsExecutor{fakeExecutor{domain.Capabilities{Toolbelt: "cli"}}}
	m := generic(t, example(t, "shell-job"))
	b := entry(m, 0, "bindings", 0)
	b["config"] = map[string]any{"extra_args": []any{"--tools"}}
	b["grants"] = []any{map[string]any{"name": "narrow", "config": map[string]any{"builtin_tools": []any{"Read"}}}}
	_, err := Validate(encode(t, m), reg)
	got := diagnostics(t, err)
	want := []Diagnostic{
		{"scopes/0/bindings/0/config/extra_args/0", "reserved_argument", "with grant narrow applied: extra_args must not set --tools when builtin_tools is set"},
		{"scopes/0/bindings/0/grants/0/config/builtin_tools", "conflicting_fields", "with grant narrow applied: builtin_tools conflicts with --tools in extra_args"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("diagnostics %v", got)
	}
}

func TestOwnerValidationAndRegistrations(t *testing.T) {
	reg := registry()
	reg.Extensions["schedule"] = ExtensionType{Validate: func(c json.RawMessage, names []string) error {
		if !strings.Contains(string(c), "every_seconds") {
			return errors.New("bad")
		}
		return nil
	}}
	reg.Connections["chat"] = func(json.RawMessage) error { return errors.New("bad") }
	m := generic(t, example(t, "shell-job"))
	delete(entry(m, 0, "extensions", 0)["config"].(map[string]any), "every_seconds")
	scope(m, 0)["authorization"].(map[string]any)["operations"] = []any{"emit", "read_context", "declare_outcome", "custom.op"}
	_, err := Validate(encode(t, m), reg)
	if got := diagnostics(t, err); len(got) != 2 || got[0].Path != "scopes/0/authorization/operations" || got[1].Path != "scopes/0/extensions/0/config" {
		t.Fatalf("diagnostics %v", got)
	}
	// An owner's own diagnostics (extension.ConfigError) pass through at
	// their fields' full paths (issue #576); the plain error above didn't.
	reg.Extensions["schedule"] = ExtensionType{Validate: func(json.RawMessage, []string) error {
		ce := extension.Invalid("/jobs/1/cron", "invalid_cron", "cron must be a five-field schedule")
		ce.Add("/x", "Not A Code", "dropped")
		return ce
	}}
	_, err = Validate(encode(t, m), reg)
	if got := diagnostics(t, err); len(got) != 2 || got[1] != (Diagnostic{"scopes/0/extensions/0/config/jobs/1/cron", "invalid_cron", "cron must be a five-field schedule"}) {
		t.Fatalf("owner diagnostics %v", got)
	}
	reg.Extensions["schedule"] = ExtensionType{Validate: func(c json.RawMessage, names []string) error {
		if !strings.Contains(string(c), "every_seconds") {
			return errors.New("bad")
		}
		return nil
	}}
	reg.Operations = []string{"custom.op"}
	entry(m, 0, "extensions", 0)["config"].(map[string]any)["every_seconds"] = 60
	if _, err := Validate(encode(t, m), reg); err != nil {
		t.Fatal(err)
	}
	if _, err := Validate(example(t, "workspace-free"), reg); err == nil || diagnostics(t, err)[0].Code != "invalid_config" {
		t.Fatalf("connection owner validation: %v", err)
	}
	// An executor owner rejects its binding config without the error text.
	reg = registry()
	reg.Executors["shell"] = validatingExecutor{fakeExecutor{domain.Capabilities{Toolbelt: "cli"}}}
	if _, err := Validate(example(t, "shell-job"), reg); err != nil {
		t.Fatal(err)
	}
	m = generic(t, example(t, "shell-job"))
	entry(m, 0, "bindings", 0)["config"] = map[string]any{"cmd": "x"}
	_, err = Validate(encode(t, m), reg)
	if got := diagnostics(t, err); len(got) != 1 || got[0].Path != "scopes/0/bindings/0/config" || got[0].Code != "invalid_config" || strings.Contains(got[0].Message, "secret") {
		t.Fatalf("executor config diagnostics %v", got)
	}
	// An executor advertising inject without implementing it is rejected.
	reg = registry()
	reg.Executors["support_agent"] = fakeExecutor{domain.Capabilities{Toolbelt: "mcp", Inject: true}}
	_, err = Validate(example(t, "workspace-free"), reg)
	if got := diagnostics(t, err); len(got) != 1 || got[0].Code != "invalid_registration" {
		t.Fatalf("diagnostics %v", got)
	}
}

// TestHandlerBinding: a route handler's binding check sees the binding the
// route binds and refuses it with its own reason.
func TestHandlerBinding(t *testing.T) {
	reg := registry()
	var seen []extension.RouteBinding
	reg.HandlerBinding = map[string]func(extension.RouteBinding) error{"manual": func(b extension.RouteBinding) error {
		seen = append(seen, b)
		return errors.New("bind the agent executor")
	}}
	_, err := Validate(example(t, "shell-job"), reg)
	got := diagnostics(t, err)
	if len(got) != 1 || got[0].Code != "binding_refused" || !strings.HasSuffix(got[0].Path, "/binding") || !strings.Contains(got[0].Message, "route handler manual refuses this binding: bind the agent executor") {
		t.Fatalf("diagnostics %v", got)
	}
	if len(seen) != 1 || seen[0].Executor != "shell" || len(seen[0].Config) == 0 || seen[0].Capabilities != (domain.Capabilities{Toolbelt: "cli"}) {
		t.Fatalf("seen %+v", seen)
	}
	reg.HandlerBinding["manual"] = func(extension.RouteBinding) error { return nil }
	if _, err = Validate(example(t, "shell-job"), reg); err != nil {
		t.Fatal(err)
	}
}

// TestHandlerBindingCapabilities: a handler that takes only an executor
// running no process accepts one that declares it, whatever its name, and
// refuses the same binding when its executor runs processes.
func TestHandlerBindingCapabilities(t *testing.T) {
	noProcess := func(b extension.RouteBinding) error {
		if !b.Capabilities.NoProcess {
			return errors.New("bind an executor that runs no process")
		}
		return nil
	}
	reg := registry()
	reg.HandlerBinding = map[string]func(extension.RouteBinding) error{"manual": noProcess}
	reg.Executors["shell"] = fakeExecutor{domain.Capabilities{Toolbelt: "cli", NoProcess: true}}
	if _, err := Validate(example(t, "shell-job"), reg); err != nil {
		t.Fatal(err)
	}
	// Negative control: the same binding on an executor that runs processes.
	reg.Executors["shell"] = fakeExecutor{domain.Capabilities{Toolbelt: "cli"}}
	_, err := Validate(example(t, "shell-job"), reg)
	if got := diagnostics(t, err); len(got) != 1 || got[0].Code != "binding_refused" || !strings.Contains(got[0].Message, "runs no process") {
		t.Fatalf("diagnostics %v", got)
	}
}

func TestWholeBindingReplacement(t *testing.T) {
	m := generic(t, example(t, "inheritance"))
	entry(m, 0, "bindings", 0)["config"].(map[string]any)["parent_only"] = true
	snap, err := Validate(encode(t, m), registry())
	if err != nil {
		t.Fatal(err)
	}
	child, _ := snap.Scope("child")
	if strings.Contains(string(child.Bindings[0].Config), "parent_only") {
		t.Fatalf("ancestor config retained: %s", child.Bindings[0].Config)
	}
	parent, _ := snap.Scope("parent")
	if !strings.Contains(string(parent.Bindings[0].Config), "parent_only") {
		t.Fatal("parent config lost")
	}
}

func TestTombstoneSlotRestoration(t *testing.T) {
	base := generic(t, example(t, "inheritance"))
	m := clone(t, base)
	scope(m, 1)["routes"] = []any{map[string]any{"name": "incoming", "disabled": true}}
	m["scopes"] = append(scopes(m), map[string]any{"id": "leaf", "name": "leaf", "parent": "child", "routes": []any{clone(t, entry(base, 0, "routes", 0))}})
	snap, err := Validate(encode(t, m), registry())
	if err != nil {
		t.Fatal(err)
	}
	names := func(id domain.ID) []string {
		var out []string
		s, _ := snap.Scope(id)
		for _, r := range s.Routes {
			out = append(out, r.Name)
		}
		return out
	}
	if !slices.Equal(names("child"), []string{"second"}) || !slices.Equal(names("leaf"), []string{"incoming", "second"}) {
		t.Fatalf("child %v leaf %v", names("child"), names("leaf"))
	}
	// A false secret overlay can be restored by a descendant.
	m = clone(t, base)
	m["scopes"] = append(scopes(m), map[string]any{"id": "leaf", "name": "leaf", "parent": "child", "secret_refs": map[string]any{"temporary": "env:RESTORED"}})
	snap, err = Validate(encode(t, m), registry())
	if err != nil {
		t.Fatal(err)
	}
	if leaf, _ := snap.Scope("leaf"); leaf.SecretRefs["temporary"] != "env:RESTORED" {
		t.Fatalf("leaf refs %v", leaf.SecretRefs)
	}
}

func TestStrictParse(t *testing.T) {
	base := string(example(t, "shell-job"))
	cases := map[string]struct{ doc, path, code string }{
		"duplicate top":     {`{"version":1,"version":2}`, "version", "duplicate_key"},
		"duplicate nested":  {strings.Replace(base, `"command": "printf hello"`, `"command": "a", "command": "b"`, 1), "scopes/0/bindings/0/config/command", "duplicate_key"},
		"null":              {strings.Replace(base, `"settings": {}`, `"settings": {"concurrency": null}`, 1), "settings/concurrency", "null_value"},
		"null opaque":       {strings.Replace(base, `"command": "printf hello"`, `"command": null`, 1), "scopes/0/bindings/0/config/command", "null_value"},
		"unknown field":     {strings.Replace(base, `"name": "maintenance",`, `"name": "maintenance", "extra": 1,`, 1), "scopes/0/extra", "unknown_field"},
		"version":           {strings.Replace(base, `"version": 1`, `"version": 2`, 1), "version", "unsupported_version"},
		"bad type":          {strings.Replace(base, `"settings": {}`, `"settings": {"concurrency": "4"}`, 1), "settings/concurrency", "invalid_type"},
		"fraction":          {strings.Replace(base, `"settings": {}`, `"settings": {"concurrency": 1.5}`, 1), "settings/concurrency", "invalid_type"},
		"missing":           {strings.Replace(base, `"connections": [],`, ``, 1), "connections", "missing_field"},
		"tombstone false":   {strings.Replace(base, `"name": "nightly",`, `"name": "nightly", "disabled": false,`, 1), "scopes/0/extensions/0/disabled", "invalid_value"},
		"pointer escaping":  {strings.Replace(base, `"command": "printf hello"`, `"a/b~c": 1, "a/b~c": 2`, 1), "scopes/0/bindings/0/config/a~1b~0c", "duplicate_key"},
		"duplicate list":    {strings.Replace(base, `"secret_names": [],`, `"secret_names": ["a", "a"],`, 1), "scopes/0/bindings/0/secret_names/1", "duplicate_value"},
		"empty scope name":  {strings.Replace(base, `"name": "maintenance"`, `"name": ""`, 1), "scopes/0/name", "invalid_value"},
		"invalid json":      {`{"version":1,`, "", "invalid_json"},
		"trailing":          {base + "{}", "", "invalid_json"},
		"too large":         {strings.Repeat(" ", MaxSize+1), "", "too_large"},
		"empty scopes list": {strings.Replace(base, `"scopes": [`, `"scopes": [], "x": [`, 1), "scopes", "invalid_value"},
	}
	for name, c := range cases {
		_, err := Parse([]byte(c.doc))
		found := false
		for _, d := range diagnostics(t, err) {
			found = found || d.Path == c.path && d.Code == c.code
		}
		if !found {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestHash(t *testing.T) {
	data := example(t, "inheritance")
	a, err := Validate(data, registry())
	if err != nil {
		t.Fatal(err)
	}
	// Reordered keys and whitespace hash identically; defaults are materialized.
	reordered := encode(t, generic(t, data))
	b, _ := Validate(reordered, registry())
	explicit := strings.Replace(string(data), `"settings": {}`, `"settings": {"concurrency": 4, "retry_delays_seconds": [300, 600]}`, 1)
	c, _ := Validate([]byte(explicit), registry())
	if a.Hash != b.Hash || a.Hash != c.Hash || !strings.HasPrefix(a.Hash, "sha256:") || string(a.Normalized) != string(c.Normalized) {
		t.Fatalf("hashes %s %s %s", a.Hash, b.Hash, c.Hash)
	}
	changed, _ := Validate([]byte(strings.Replace(string(data), "printf hello", "printf other", 1)), registry())
	if changed.Hash == a.Hash {
		t.Fatal("content change kept hash")
	}
	if !strings.Contains(string(a.Normalized), `"enabled":true`) || !strings.Contains(string(a.Normalized), `"kept_executions":20`) || !strings.Contains(string(a.Normalized), `"job_concurrency":4`) {
		t.Fatalf("defaults missing: %s", a.Normalized)
	}
}

// An unset reconcile_seconds stays unset through a stored generation, so the
// host can tell its own default from an interval the operator chose, even one
// of 900, which is a change to apply (#1350).
func TestReconcileSecondsKnowsWhetherItWasSet(t *testing.T) {
	data := example(t, "inheritance")
	unset, err := Validate(data, registry())
	if err != nil {
		t.Fatal(err)
	}
	set, err := Validate([]byte(strings.Replace(string(data), `"settings": {}`, `"settings": {"reconcile_seconds": 900}`, 1)), registry())
	if err != nil {
		t.Fatal(err)
	}
	if set.Hash == unset.Hash {
		t.Fatal("setting reconcile_seconds to 900 changed nothing to apply")
	}
	for want, s := range map[int]*Snapshot{0: unset, DefaultReconcileSeconds: set} {
		again, err := ValidateStored(s.Normalized, registry())
		if err != nil {
			t.Fatal(err)
		}
		if s.Settings.ReconcileSeconds != want || again.Settings.ReconcileSeconds != want || again.Hash != s.Hash {
			t.Fatalf("reconcile_seconds %d, %d once stored; want %d", s.Settings.ReconcileSeconds, again.Settings.ReconcileSeconds, want)
		}
	}
}

func TestRedacted(t *testing.T) {
	refs := []string{"cmd:printf token", "env:RETAINED", "keyring:chat_token", "file:code_token", "env:SUPPORT_KEY"}
	m := generic(t, example(t, "workspace-free"))
	m["connections"] = append(m["connections"].([]any), map[string]any{"id": "code", "type": "code", "config": map[string]any{}, "secret_refs": map[string]any{"token": "file:code_token"}})
	scope(m, 0)["secret_refs"].(map[string]any)["temporary"] = "cmd:printf token"
	m["scopes"] = append(scopes(m), map[string]any{"id": "child", "name": "child", "parent": "support", "extensions": []any{map[string]any{"name": "threads", "disabled": true}},
		"secret_refs": map[string]any{"temporary": false, "retained": "env:RETAINED"}})
	snap, err := Validate(encode(t, m), registry())
	if err != nil {
		t.Fatal(err)
	}
	red := string(snap.Redacted())
	for _, s := range append(refs, "printf", "env:", "cmd:", "keyring:", "file:") {
		if strings.Contains(red, s) {
			t.Fatalf("redacted output contains %q: %s", s, red)
		}
	}
	for _, s := range []string{`"temporary":false`, `"temporary":"[redacted]"`, `"token":"[redacted]"`, `"support_key":"[redacted]"`} {
		if !strings.Contains(red, s) {
			t.Fatalf("redacted output lacks %s: %s", s, red)
		}
	}
	if !strings.Contains(string(snap.Normalized), "cmd:printf token") {
		t.Fatal("normalized lost reference")
	}
	for _, d := range snap.DomainScopes() {
		if strings.Contains(string(d.Config.Data), "printf") || strings.Contains(string(d.Config.Data), "env:") {
			t.Fatalf("scope config leaks references: %s", d.Config.Data)
		}
	}
}

func TestDomainScopes(t *testing.T) {
	snap, err := Validate(example(t, "git-scope"), registry())
	if err != nil {
		t.Fatal(err)
	}
	ds := snap.DomainScopes()
	if len(ds) != 1 {
		t.Fatal(ds)
	}
	d := ds[0]
	if d.ID != "engineering" || d.Name != "engineering" || d.ParentID != "" || len(d.Bindings) != 1 || len(d.Routes) != 1 {
		t.Fatalf("%+v", d)
	}
	b := d.Bindings[0]
	if b.Name != "run" || b.Executor != "coding_agent" || !b.Requires.Workspace || !b.Requires.Interrupt || b.Requires.Toolbelt != "mcp" ||
		b.Config.Schema != BindingSchema || string(b.Config.Data) != `{"playbook":"work-issue"}` {
		t.Fatalf("%+v", b)
	}
	r := d.Routes[0]
	if r.Name != "incoming" || r.Handler != "issue" || r.Binding != "run" || r.ActivePolicy != "interrupt" || r.Config.Schema != RouteSchema {
		t.Fatalf("%+v", r)
	}
	var meta ScopeMetadata
	if d.Config.Schema != ScopeSchema || json.Unmarshal(d.Config.Data, &meta) != nil {
		t.Fatalf("config %+v", d.Config)
	}
	if !meta.Enabled || meta.Limits.Concurrency != 4 || meta.Limits.AdmissionLimit != 0 || !slices.Equal(meta.Authorization.Connections, []string{"code"}) ||
		meta.Bindings["run"].Connection != "code" || meta.Bindings["run"].Resource.Provider != "git" || len(meta.Extensions) != 1 || meta.Extensions[0].Type != "code_ingress" {
		t.Fatalf("meta %+v", meta)
	}
	if len(d.SecretRefs) != 0 {
		t.Fatalf("refs %v", d.SecretRefs)
	}
}

func TestAuthorize(t *testing.T) {
	m := generic(t, example(t, "inheritance"))
	scope(m, 0)["authorization"].(map[string]any)["read_scopes"] = []any{"child"}
	scope(m, 0)["authorization"].(map[string]any)["file_scopes"] = []any{"narrow"}
	m["scopes"] = append(scopes(m),
		map[string]any{"id": "narrow", "name": "narrow", "parent": "parent", "authorization": map[string]any{"connections": []any{}, "operations": []any{"emit"}, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "run", "executor": "shell", "requires": map[string]any{}, "operations": []any{"emit"}, "secret_names": []any{}, "config": map[string]any{}}},
			"routes":   []any{map[string]any{"name": "incoming", "disabled": true}, map[string]any{"name": "second", "disabled": true}}},
		map[string]any{"id": "off", "name": "off", "parent": "parent", "enabled": false},
		map[string]any{"id": "gone", "name": "gone", "parent": "parent", "bindings": []any{map[string]any{"name": "run", "disabled": true}},
			"routes": []any{map[string]any{"name": "incoming", "disabled": true}, map[string]any{"name": "second", "disabled": true}}})
	snap, err := Validate(encode(t, m), registry())
	if err != nil {
		t.Fatal(err)
	}
	if err := snap.AuthorizeOperation("parent", "run", "declare_outcome"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		scope      domain.ID
		binding, o string
	}{{"narrow", "run", "declare_outcome"}, {"off", "run", "emit"}, {"gone", "run", "emit"}, {"absent", "run", "emit"}, {"parent", "absent", "emit"}, {"parent", "run", "wait"}} {
		if err := snap.AuthorizeOperation(c.scope, c.binding, c.o); !errors.Is(err, ErrDenied) {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	if snap.AuthorizeOperation("narrow", "run", "emit") != nil {
		t.Fatal("narrowed grant denied")
	}
	if snap.AuthorizeRead("parent", "child") != nil || snap.AuthorizeRead("child", "child") != nil {
		t.Fatal("read denied")
	}
	if !errors.Is(snap.AuthorizeRead("child", "parent"), ErrDenied) || !errors.Is(snap.AuthorizeRead("off", "off"), ErrDenied) || !errors.Is(snap.AuthorizeRead("parent", "absent"), ErrDenied) {
		t.Fatal("read widened")
	}
	// Filing is its own grant: read_scopes doesn't imply it, nor it reading.
	if snap.AuthorizeFile("parent", "narrow") != nil || snap.AuthorizeFile("child", "child") != nil {
		t.Fatal("file denied")
	}
	if !errors.Is(snap.AuthorizeFile("parent", "child"), ErrDenied) || !errors.Is(snap.AuthorizeRead("parent", "narrow"), ErrDenied) || !errors.Is(snap.AuthorizeFile("narrow", "parent"), ErrDenied) {
		t.Fatal("file widened")
	}
}

// file_scopes is optional, must name defined scopes, and a child's may only
// narrow its parent's.
func TestFileScopesValidation(t *testing.T) {
	m := generic(t, example(t, "inheritance"))
	scope(m, 0)["authorization"].(map[string]any)["file_scopes"] = []any{"absent"}
	_, err := Validate(encode(t, m), registry())
	if got := diagnostics(t, err); len(got) != 1 || got[0].Path+": "+got[0].Code != "scopes/0/authorization/file_scopes: unknown_reference" {
		t.Fatalf("diagnostics %v", got)
	}
	m = generic(t, example(t, "inheritance"))
	m["scopes"] = append(scopes(m), map[string]any{"id": "wide", "name": "wide", "parent": "parent",
		"authorization": map[string]any{"connections": []any{}, "operations": []any{}, "read_scopes": []any{}, "file_scopes": []any{"parent"}}})
	_, err = Validate(encode(t, m), registry())
	got := diagnostics(t, err)
	if !slices.ContainsFunc(got, func(d Diagnostic) bool {
		return d.Path == "scopes/2/authorization/file_scopes" && d.Code == "authority_widening"
	}) {
		t.Fatalf("diagnostics %v", got)
	}
}

// TestResourceConfigValidation: a registered provider's config check rejects a
// binding's resource config at load time without echoing it.
func TestResourceConfigValidation(t *testing.T) {
	reg := registry()
	reg.ResourceConfig = map[string]func(json.RawMessage) error{"git": func(c json.RawMessage) error {
		if strings.Contains(string(c), "\"mode\":\"clone\"") {
			return errors.New("bad: clone")
		}
		return nil
	}}
	if _, err := Validate(example(t, "git-scope"), reg); err != nil {
		t.Fatal(err)
	}
	m := generic(t, example(t, "git-scope"))
	entry(m, 0, "bindings", 0)["resource"].(map[string]any)["config"].(map[string]any)["mode"] = "clone"
	_, err := Validate(encode(t, m), reg)
	got := diagnostics(t, err)
	if len(got) != 1 || got[0].Path != "scopes/0/bindings/0/resource/config" || got[0].Code != "invalid_config" || strings.Contains(got[0].Message, "clone") {
		t.Fatalf("diagnostics %+v", got)
	}
}

// modeExecutor requests the resource mode its binding config names.
type modeExecutor struct{ fakeExecutor }

func (modeExecutor) ResourceMode(c json.RawMessage) string {
	var m struct {
		Mode string `json:"workspace_mode"`
	}
	_ = json.Unmarshal(c, &m)
	return m.Mode
}

// TestSandboxedResource: a binding that declares a sandbox (a stand-in until
// B09 adds the field) is refused when its provider says the workspace the
// executor would request writes outside the sandbox, with the provider's
// reason, and accepted otherwise.
func TestSandboxedResource(t *testing.T) {
	reg := registry()
	reg.Executors["agent"] = modeExecutor{}
	var asked []string
	reg.ResourceSandbox = map[string]func(json.RawMessage, string) error{"git": func(c json.RawMessage, mode string) error {
		asked = append(asked, mode)
		if mode == "clone" || mode == "" && strings.Contains(string(c), `"mode":"clone"`) {
			return nil
		}
		return errors.New("use mode clone")
	}}
	for _, tc := range []struct {
		config, resource string
		refused          bool
	}{
		{`{"workspace_mode":"work"}`, `{"mode":"clone"}`, true},
		{`{"workspace_mode":"clone"}`, `{"mode":"work"}`, false},
		{`{}`, `{"mode":"clone"}`, false},
		{`{}`, `{}`, true},
	} {
		v := &validator{reg: reg}
		v.sandboxed("scopes/0/bindings/0", Binding{Executor: "agent", Config: json.RawMessage(tc.config), Resource: &Resource{Provider: "git", Config: json.RawMessage(tc.resource)}})
		if tc.refused != (len(v.diags) == 1) || tc.refused && (v.diags[0].Path != "scopes/0/bindings/0/resource/config" || v.diags[0].Code != "sandbox_workspace" || v.diags[0].Message != "use mode clone") {
			t.Errorf("%s with %s: %+v", tc.config, tc.resource, v.diags)
		}
	}
	if strings.Join(asked, ",") != "work,clone,," {
		t.Errorf("modes asked: %q", asked)
	}
	// No resource, or a provider with no sandbox check, is not refused.
	v := &validator{reg: reg}
	v.sandboxed("p", Binding{Executor: "agent"})
	v.sandboxed("p", Binding{Executor: "shell", Resource: &Resource{Provider: "other"}})
	if len(v.diags) != 0 {
		t.Errorf("diagnostics %+v", v.diags)
	}
}

// TestPlacedResource: a binding whose resource can only be made where its
// launch is placed is refused unless its container provider places
// launches; any other resource, and one the provider can make anywhere,
// is not.
func TestPlacedResource(t *testing.T) {
	reg := registry()
	reg.ResourceSite = map[string]func(json.RawMessage) bool{"git": func(c json.RawMessage) bool { return strings.Contains(string(c), "repository") }}
	reg.Placers = map[string]bool{"ssh": true}
	site := &Resource{Provider: "git", Config: json.RawMessage(`{"repository":"https://example.com/r"}`)}
	host := &Resource{Provider: "git", Config: json.RawMessage(`{"checkout":"/srv/r"}`)}
	for _, tc := range []struct {
		name    string
		b       Binding
		refused bool
	}{
		{"placing container", Binding{Resource: site, Container: &Container{Provider: "ssh"}}, false},
		{"container that doesn't place", Binding{Resource: site, Container: &Container{Provider: "docker"}}, true},
		{"no container", Binding{Resource: site}, true},
		{"made on the host", Binding{Resource: host}, false},
		{"another provider", Binding{Resource: &Resource{Provider: "scratch"}}, false},
		{"no resource", Binding{}, false},
	} {
		v := &validator{reg: reg}
		v.placed("p", tc.b)
		if tc.refused != (len(v.diags) == 1) || tc.refused && (v.diags[0].Path != "p/resource/config" || v.diags[0].Code != "site_required") {
			t.Errorf("%s: %+v", tc.name, v.diags)
		}
	}
}

// TestSandboxBinding: a binding's sandbox (B09) is parsed, kept in the
// effective config and checked: a registered provider that accepts its
// config, an executor that can run in one and a workspace a sandbox can use.
func TestSandboxBinding(t *testing.T) {
	reg := registry()
	reg.Sandboxes = map[string]func(json.RawMessage) error{"srt": func(c json.RawMessage) error {
		if strings.Contains(string(c), "bad") {
			return errors.New("invalid srt sandbox config: fixed reason")
		}
		return nil
	}}
	reg.ResourceSandbox = map[string]func(json.RawMessage, string) error{"git": func(c json.RawMessage, _ string) error {
		if !strings.Contains(string(c), `"mode":"clone"`) {
			return errors.New("use mode clone")
		}
		return nil
	}}
	reg.Executors["coding_agent"] = sandboxCheckingExecutor{reg.Executors["coding_agent"].(interruptExecutor)}
	snap, err := Validate(example(t, "sandboxed"), reg)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := snap.Scopes["engineering"].Binding("run")
	if b.Sandbox == nil || b.Sandbox.Provider != "srt" || !strings.Contains(string(b.Sandbox.Config), "{workspace}") {
		t.Fatalf("sandbox %+v", b.Sandbox)
	}
	for _, tc := range []struct {
		name, path, code string
		mutate           func(b map[string]any)
	}{
		{"unknown provider", "scopes/0/bindings/0/sandbox/provider", "unknown_registration", func(b map[string]any) { b["sandbox"].(map[string]any)["provider"] = "docker" }},
		{"invalid policy", "scopes/0/bindings/0/sandbox/config", "invalid_config", func(b map[string]any) { b["sandbox"].(map[string]any)["config"] = map[string]any{"bad": true} }},
		{"executor without sandbox", "scopes/0/bindings/0/sandbox", "unsupported_capability", func(b map[string]any) {
			b["executor"], b["requires"] = "support_agent", map[string]any{}
		}},
		{"worktree workspace", "scopes/0/bindings/0/resource/config", "sandbox_workspace", func(b map[string]any) {
			b["resource"].(map[string]any)["config"].(map[string]any)["mode"] = "work"
		}},
		{"missing provider and config", "scopes/0/bindings/0/sandbox", "schema", func(b map[string]any) { b["sandbox"] = map[string]any{} }},
		{"executor refuses the sandboxed config", "scopes/0/bindings/0/config", "sandbox_config", func(b map[string]any) { b["config"] = map[string]any{"shared": true} }},
		{"executor refuses a grant's sandboxed config", "scopes/0/bindings/0/grants/0/config", "sandbox_config", func(b map[string]any) {
			b["grants"] = []any{map[string]any{"name": "shared", "config": map[string]any{"shared": true}}}
		}},
	} {
		m := generic(t, example(t, "sandboxed"))
		tc.mutate(entry(m, 0, "bindings", 0))
		_, err := Validate(encode(t, m), reg)
		found := false
		for _, d := range diagnostics(t, err) {
			if strings.HasPrefix(d.Path, tc.path) && (tc.code == "schema" || d.Code == tc.code) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: diagnostics %+v, want %s at %s", tc.name, diagnostics(t, err), tc.code, tc.path)
		}
	}
}

// TestContainerBinding: a binding's container is parsed and kept in the
// effective config, and refused when combined with a sandbox, when its
// image isn't pinned by digest, when its provider isn't registered or when
// its executor can't run in a container.
func TestContainerBinding(t *testing.T) {
	const image = "ghcr.io/acme/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	reg := registry()
	reg.Sandboxes = map[string]func(json.RawMessage) error{"srt": nil}
	reg.Containers = map[string]func(json.RawMessage) error{"docker": nil}
	reg.Executors["coding_agent"] = interruptExecutor{fakeExecutor{domain.Capabilities{Toolbelt: "mcp", Interrupt: true, Workspace: true, Sandbox: true, Container: true}}}
	contained := func(b map[string]any) {
		delete(b, "sandbox")
		b["container"] = map[string]any{"provider": "docker", "config": map[string]any{"image": image, "write": []any{"{workspace}"}}}
	}
	m := generic(t, example(t, "sandboxed"))
	contained(entry(m, 0, "bindings", 0))
	snap, err := Validate(encode(t, m), reg)
	if err != nil {
		t.Fatalf("%+v", diagnostics(t, err))
	}
	b, _ := snap.Scopes["engineering"].Binding("run")
	if b.Container == nil || b.Container.Provider != "docker" || !strings.Contains(string(b.Container.Config), image) || b.Sandbox != nil {
		t.Fatalf("container %+v", b.Container)
	}
	// An executor's own sandbox config check (claude-code's config
	// directory) is for a process sandbox: a container gives it the Work's
	// home instead.
	checking := reg.Executors["coding_agent"]
	reg.Executors["coding_agent"] = sandboxCheckingExecutor{interruptExecutor{fakeExecutor{domain.Capabilities{Toolbelt: "mcp", Interrupt: true, Workspace: true, Sandbox: true, Container: true}}}}
	m = generic(t, example(t, "sandboxed"))
	contained(entry(m, 0, "bindings", 0))
	entry(m, 0, "bindings", 0)["config"] = map[string]any{"shared": true}
	if _, err := Validate(encode(t, m), reg); err != nil {
		t.Errorf("a container binding got the sandbox config check: %+v", diagnostics(t, err))
	}
	reg.Executors["coding_agent"] = checking
	for _, tc := range []struct {
		name, path, code string
		mutate           func(b map[string]any)
	}{
		{"with a sandbox", "scopes/0/bindings/0/container", "sandbox_conflict", func(b map[string]any) {
			b["sandbox"] = map[string]any{"provider": "srt", "config": map[string]any{}}
		}},
		{"image by tag", "scopes/0/bindings/0/container/config/image", "invalid_image", func(b map[string]any) {
			b["container"].(map[string]any)["config"].(map[string]any)["image"] = "ghcr.io/acme/agent:latest"
		}},
		{"unknown provider", "scopes/0/bindings/0/container/provider", "unknown_registration", func(b map[string]any) { b["container"].(map[string]any)["provider"] = "podman" }},
		{"executor without container", "scopes/0/bindings/0/container", "unsupported_capability", func(b map[string]any) {
			b["executor"], b["requires"] = "support_agent", map[string]any{}
		}},
		{"worktree workspace", "scopes/0/bindings/0/resource/config", "sandbox_workspace", func(b map[string]any) {
			b["resource"].(map[string]any)["config"].(map[string]any)["mode"] = "work"
		}},
	} {
		reg.ResourceSandbox = map[string]func(json.RawMessage, string) error{"git": func(c json.RawMessage, _ string) error {
			if !strings.Contains(string(c), `"mode":"clone"`) {
				return errors.New("use mode clone")
			}
			return nil
		}}
		m := generic(t, example(t, "sandboxed"))
		contained(entry(m, 0, "bindings", 0))
		tc.mutate(entry(m, 0, "bindings", 0))
		_, err := Validate(encode(t, m), reg)
		found := false
		for _, d := range diagnostics(t, err) {
			if strings.HasPrefix(d.Path, tc.path) && d.Code == tc.code {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: diagnostics %+v, want %s at %s", tc.name, diagnostics(t, err), tc.code, tc.path)
		}
	}
}

// TestContainerGrant: a container grant that could never satisfy what its
// executor says every launch needs (extension.LaunchNeeder) is refused at
// the field to change, with the binding's config alone and with a grant
// applied; one that covers the needs, and any grant for an executor that
// says nothing, passes.
func TestContainerGrant(t *testing.T) {
	const image = "ghcr.io/acme/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	caps := domain.Capabilities{Toolbelt: "mcp", Interrupt: true, Workspace: true, Container: true}
	reg := registry()
	reg.Containers = map[string]func(json.RawMessage) error{"docker": nil}
	reg.Executors["coding_agent"] = needingExecutor{interruptExecutor{fakeExecutor{caps}}}
	build := func(grant map[string]any, grants ...any) map[string]any {
		m := generic(t, example(t, "sandboxed"))
		b := entry(m, 0, "bindings", 0)
		delete(b, "sandbox")
		b["container"] = map[string]any{"provider": "docker", "config": grant}
		b["config"] = map[string]any{"host": "api.example.com"}
		if len(grants) > 0 {
			b["grants"] = grants
		}
		return m
	}
	codes := func(m map[string]any) []string {
		_, err := Validate(encode(t, m), reg)
		if err == nil {
			return nil
		}
		var out []string
		for _, d := range diagnostics(t, err) {
			if d.Code == "container_grant" {
				out = append(out, d.Path+" "+d.Message)
			}
		}
		return out
	}
	full := map[string]any{"image": image, "write": []any{"{workspace}"}, "network": map[string]any{"allow": []any{"*.example.com"}}}
	if got := codes(build(full)); len(got) != 0 {
		t.Fatalf("a grant that covers the needs was refused: %v", got)
	}
	// An absolute write entry might hold the workspace: only a launch can tell.
	if got := codes(build(map[string]any{"image": image, "write": []any{"/srv/work"}, "network": map[string]any{"allow": []any{"api.example.com"}}})); len(got) != 0 {
		t.Fatalf("an absolute write entry was refused: %v", got)
	}
	got := codes(build(map[string]any{"image": image}))
	if len(got) != 2 || !strings.HasPrefix(got[0], "scopes/0/bindings/0/container/config/network/allow ") || !strings.Contains(got[0], "api.example.com") || !strings.Contains(got[0], "sandbox_denied") ||
		!strings.HasPrefix(got[1], "scopes/0/bindings/0/container/config/write ") || !strings.Contains(got[1], "{workspace}") {
		t.Fatalf("an empty grant: %v", got)
	}
	got = codes(build(full, map[string]any{"name": "routed", "config": map[string]any{"host": "openrouter.ai"}}))
	if len(got) != 1 || !strings.Contains(got[0], "openrouter.ai") || !strings.Contains(got[0], "with grant routed applied") {
		t.Fatalf("a grant's host: %v", got)
	}
	// Negative control: an executor that says nothing about its launches
	// is never refused here.
	reg.Executors["coding_agent"] = interruptExecutor{fakeExecutor{caps}}
	if got := codes(build(map[string]any{"image": image})); len(got) != 0 {
		t.Fatalf("an executor without launch needs was refused: %v", got)
	}
}

// TestSandboxGrant: a sandbox policy its provider says could never satisfy what
// the executor needs at every launch is refused, as a container grant is, with
// the config alone and with a grant applied. A stored generation from before the
// rule is not.
func TestSandboxGrant(t *testing.T) {
	reg := registry()
	reg.Sandboxes = map[string]func(json.RawMessage) error{"srt": nil}
	reg.SandboxShortfall = map[string]func(json.RawMessage, extension.SandboxNeeds) []string{"srt": func(c json.RawMessage, needs extension.SandboxNeeds) []string {
		var out []string
		for _, h := range needs.Hosts {
			if !strings.Contains(string(c), h) {
				out = append(out, "host "+h)
			}
		}
		return out
	}}
	caps := domain.Capabilities{Toolbelt: "mcp", Interrupt: true, Workspace: true, Sandbox: true}
	reg.Executors["coding_agent"] = needingExecutor{interruptExecutor{fakeExecutor{caps}}}
	m := generic(t, example(t, "sandboxed"))
	b := entry(m, 0, "bindings", 0)
	b["sandbox"] = map[string]any{"provider": "srt", "config": map[string]any{"network": map[string]any{"allow": []any{"api.example.com"}}}}
	b["config"] = map[string]any{"host": "api.example.com"}
	if _, err := Validate(encode(t, m), reg); err != nil {
		t.Fatalf("a policy that covers the needs: %v", err)
	}
	b["grants"] = []any{map[string]any{"name": "routed", "config": map[string]any{"host": "openrouter.ai"}}}
	_, err := Validate(encode(t, m), reg)
	if d := diagnostics(t, err); len(d) != 1 || d[0].Code != "sandbox_grant" || d[0].Path != "scopes/0/bindings/0/sandbox/config" || !strings.Contains(d[0].Message, "openrouter.ai") || !strings.Contains(d[0].Message, "with grant routed applied") {
		t.Fatalf("a grant's host: %+v", d)
	}
	if _, err = ValidateStored(encode(t, m), reg); err != nil {
		t.Fatalf("a stored generation: %v", err)
	}
	// The binding's own pass_env reaches the executor, which leaves out a host
	// that one of its variables may change.
	delete(b, "grants")
	b["config"] = map[string]any{"host": "elsewhere.example.com"}
	for name, refused := range map[string]bool{"API_HOST": false, "HTTPS_PROXY": true} {
		b["pass_env"] = []any{name}
		if _, err = Validate(encode(t, m), reg); (err != nil) != refused {
			t.Errorf("passing %s: %v", name, err)
		}
	}
}

// needingExecutor needs to write its workspace and reach the host its
// config names (extension.LaunchNeeder), unless a passed API_HOST may say
// another (extension.PassedEnvLaunchNeeder).
type needingExecutor struct{ interruptExecutor }

func (x needingExecutor) LaunchNeedsPassing(c json.RawMessage, passEnv []string) extension.SandboxNeeds {
	needs := x.LaunchNeeds(c)
	if slices.Contains(passEnv, "API_HOST") {
		needs.Hosts = nil
	}
	return needs
}

func (needingExecutor) LaunchNeeds(c json.RawMessage) extension.SandboxNeeds {
	var cfg struct{ Host string }
	if json.Unmarshal(c, &cfg) != nil || cfg.Host == "" {
		return extension.SandboxNeeds{}
	}
	return extension.SandboxNeeds{Write: []string{"{workspace}"}, Hosts: []string{cfg.Host}}
}

// TestContainerConnection: a binding's container config may name a
// connection for its provider (extension.ContainerConfig.Connection) when
// the provider's package declares the connection's type and the scope
// grants it. A connection of another package's type, one the scope doesn't
// grant and one that doesn't exist are refused.
func TestContainerConnection(t *testing.T) {
	const image = "ghcr.io/acme/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	reg := registry()
	reg.Connections["cloud"] = nil
	reg.Containers = map[string]func(json.RawMessage) error{"pod": nil, "docker": nil}
	reg.ContainerOwners = map[string]string{"pod": "cloud", "docker": "docker"}
	reg.ConnectionOwners = map[string]string{"cloud": "cloud", "code": "github"}
	reg.Executors["coding_agent"] = interruptExecutor{fakeExecutor{domain.Capabilities{Toolbelt: "mcp", Interrupt: true, Workspace: true, Container: true}}}
	build := func(provider, conn string, grant bool) map[string]any {
		m := generic(t, example(t, "sandboxed"))
		m["connections"] = append(m["connections"].([]any), map[string]any{"id": "cloud-a", "type": "cloud", "config": map[string]any{}, "secret_refs": map[string]any{"token": "env:CLOUD_A"}})
		if grant {
			auth := m["scopes"].([]any)[0].(map[string]any)["authorization"].(map[string]any)
			auth["connections"] = append(auth["connections"].([]any), "cloud-a")
		}
		b := entry(m, 0, "bindings", 0)
		delete(b, "sandbox")
		b["container"] = map[string]any{"provider": provider, "config": map[string]any{"image": image, "write": []any{"{workspace}"}, "connection": conn}}
		return m
	}
	snap, err := Validate(encode(t, build("pod", "cloud-a", true)), reg)
	if err != nil {
		t.Fatalf("%+v", diagnostics(t, err))
	}
	if b, _ := snap.Scopes["engineering"].Binding("run"); b.Container.ConnectionID() != "cloud-a" {
		t.Fatalf("container %+v", b.Container)
	}
	for _, tc := range []struct {
		name, provider, conn string
		grant                bool
		code                 string
	}{
		{"not granted by the scope", "pod", "cloud-a", false, "connection_denied"},
		{"of another package's type", "pod", "code", true, "connection_type"},
		{"to a provider whose package declares no connection", "docker", "cloud-a", true, "connection_type"},
		{"that doesn't exist", "pod", "nope", true, "unknown_connection"},
	} {
		_, err := Validate(encode(t, build(tc.provider, tc.conn, tc.grant)), reg)
		found := false
		for _, d := range diagnostics(t, err) {
			if d.Path == "scopes/0/bindings/0/container/config/connection" && d.Code == tc.code {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: diagnostics %+v, want %s", tc.name, diagnostics(t, err), tc.code)
		}
	}
}

// TestBindingTimeout: a binding's timeout_seconds (05-02) reaches the domain
// binding the scheduler pins, survives normalization, and is bounded like
// settings.timeout_seconds.
func TestBindingTimeout(t *testing.T) {
	m := generic(t, example(t, "git-scope"))
	entry(m, 0, "bindings", 0)["timeout_seconds"] = 21600
	snap, err := Validate(encode(t, m), registry())
	if err != nil {
		t.Fatal(err)
	}
	if b := snap.DomainScopes()[0].Bindings[0]; b.TimeoutSeconds != 21600 {
		t.Fatalf("domain binding %+v", b)
	}
	if !strings.Contains(string(snap.Redacted()), `"timeout_seconds":21600`) {
		t.Fatal("normalized config dropped the binding timeout")
	}
	for _, bad := range []any{0, -1, "60", 1.5} {
		m := generic(t, example(t, "git-scope"))
		entry(m, 0, "bindings", 0)["timeout_seconds"] = bad
		if _, err := Validate(encode(t, m), registry()); err == nil {
			t.Fatalf("timeout_seconds %v accepted", bad)
		}
	}
}

// TestBindingPassEnv: a binding's pass_env reaches the domain binding the
// scheduler pins and the normalized config, and fails closed on a reserved
// name or one an env: secret reference names (the host passes pass_env
// values to the executor, so they must never carry a secret).
func TestBindingPassEnv(t *testing.T) {
	m := generic(t, example(t, "git-scope"))
	entry(m, 0, "bindings", 0)["pass_env"] = []any{"HTTPS_PROXY", "CLAUDE_CONFIG_DIR"}
	snap, err := Validate(encode(t, m), registry())
	if err != nil {
		t.Fatal(err)
	}
	if b := snap.DomainScopes()[0].Bindings[0]; !slices.Equal(b.PassEnv, []string{"HTTPS_PROXY", "CLAUDE_CONFIG_DIR"}) {
		t.Fatalf("domain binding %+v", b)
	}
	if !strings.Contains(string(snap.Redacted()), `"pass_env":["HTTPS_PROXY","CLAUDE_CONFIG_DIR"]`) {
		t.Fatal("normalized config dropped pass_env")
	}
	for name, tc := range map[string]struct {
		pass []any
		refs map[string]any
		code string
	}{
		"toolbelt":   {[]any{"OS_TOKEN"}, nil, "pass_env_reserved"},
		"daemon":     {[]any{"open_conduit_config"}, nil, "pass_env_reserved"},
		"secret":     {[]any{"OC_TEST_GH_TOKEN"}, map[string]any{"token": "env:OC_TEST_GH_TOKEN"}, "pass_env_secret"},
		"not a name": {[]any{"HTTPS-PROXY"}, nil, "invalid_value"},
		"duplicate":  {[]any{"A", "A"}, nil, "duplicate_value"},
	} {
		m := generic(t, example(t, "git-scope"))
		entry(m, 0, "bindings", 0)["pass_env"] = tc.pass
		if tc.refs != nil {
			m["scopes"].([]any)[0].(map[string]any)["secret_refs"] = tc.refs
		}
		_, err := Validate(encode(t, m), registry())
		found := false
		for _, d := range diagnostics(t, err) {
			found = found || d.Code == tc.code && strings.HasPrefix(d.Path, "scopes/0/bindings/0/pass_env/")
		}
		if !found {
			t.Errorf("%s: diagnostics %+v, want %s", name, diagnostics(t, err), tc.code)
		}
	}
}

// TestPassEnvRefusesEverySecretRef: a variable an env: secret reference
// names is refused in pass_env wherever the document holds the reference,
// and never reaches a package from a document not yet validated.
func TestPassEnvRefusesEverySecretRef(t *testing.T) {
	refs := map[string]any{"token": "env:OC_TEST_SECRET"}
	for name, set := range map[string]func(m, settings map[string]any){
		"backup signing key": func(_, settings map[string]any) {
			settings["backup"] = map[string]any{"signing_key": "env:OC_TEST_SECRET"}
		},
		"webhook forwarder": func(_, settings map[string]any) {
			settings["webhooks"] = map[string]any{"addr": "127.0.0.1:8787", "forwarder": map[string]any{"name": "edge", "secret": "env:OC_TEST_SECRET"}}
		},
		"connection": func(m, _ map[string]any) {
			m["connections"].([]any)[0].(map[string]any)["secret_refs"] = refs
		},
		"scope": func(m, _ map[string]any) {
			m["scopes"].([]any)[0].(map[string]any)["secret_refs"] = refs
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := generic(t, example(t, "git-scope"))
			settings, _ := m["settings"].(map[string]any)
			if settings == nil {
				settings = map[string]any{}
				m["settings"] = settings
			}
			settings["extensions"] = map[string]any{"ssh": map[string]any{"pass_env": []any{"OC_TEST_SECRET", "SSH_AUTH_SOCK"}}}
			entry(m, 0, "bindings", 0)["pass_env"] = []any{"OC_TEST_SECRET"}
			// Without the reference the same names are accepted.
			if _, err := Validate(encode(t, m), registry()); err != nil {
				t.Fatal(err)
			}
			set(m, settings)
			_, err := Validate(encode(t, m), registry())
			var got []string
			for _, d := range diagnostics(t, err) {
				got = append(got, d.Code+" "+d.Path)
			}
			slices.Sort(got)
			if want := []string{"pass_env_secret scopes/0/bindings/0/pass_env/0", "pass_env_secret settings/extensions/ssh/pass_env/0"}; !slices.Equal(got, want) {
				t.Errorf("diagnostics %q, want %q", got, want)
			}
			if got := FileGrants(encode(t, m))["ssh"]; !slices.Equal(got, []string{"SSH_AUTH_SOCK"}) {
				t.Errorf("the package is granted %q", got)
			}
		})
	}
}

// TestResourcePassEnv: a binding's resource has a pass_env of its own, the
// provider's grant apart from the run's, which reaches the normalized
// config and fails closed on the same names as the binding's.
func TestResourcePassEnv(t *testing.T) {
	m := generic(t, example(t, "git-scope"))
	res, ok := entry(m, 0, "bindings", 0)["resource"].(map[string]any)
	if !ok {
		t.Fatal("the git-scope example's first binding has no resource")
	}
	res["pass_env"] = []any{"SSH_AUTH_SOCK"}
	snap, err := Validate(encode(t, m), registry())
	if err != nil {
		t.Fatal(err)
	}
	if b := snap.DomainScopes()[0].Bindings[0]; len(b.PassEnv) != 0 {
		t.Fatalf("the resource's pass_env reached the run's: %+v", b.PassEnv)
	}
	if !strings.Contains(string(snap.Redacted()), `"pass_env":["SSH_AUTH_SOCK"]`) {
		t.Fatal("normalized config dropped the resource's pass_env")
	}
	for name, tc := range map[string]struct {
		pass []any
		refs map[string]any
		code string
	}{
		"toolbelt": {[]any{"OS_TOKEN"}, nil, "pass_env_reserved"},
		"secret":   {[]any{"OC_TEST_GH_TOKEN"}, map[string]any{"token": "env:OC_TEST_GH_TOKEN"}, "pass_env_secret"},
	} {
		m := generic(t, example(t, "git-scope"))
		entry(m, 0, "bindings", 0)["resource"].(map[string]any)["pass_env"] = tc.pass
		if tc.refs != nil {
			m["scopes"].([]any)[0].(map[string]any)["secret_refs"] = tc.refs
		}
		_, err := Validate(encode(t, m), registry())
		found := false
		for _, d := range diagnostics(t, err) {
			found = found || d.Code == tc.code && strings.HasPrefix(d.Path, "scopes/0/bindings/0/resource/pass_env/")
		}
		if !found {
			t.Errorf("%s: diagnostics %+v, want %s", name, diagnostics(t, err), tc.code)
		}
	}
}

// sandboxCheckingExecutor refuses, in a sandbox, a binding config that sets
// "shared".
type sandboxCheckingExecutor struct{ interruptExecutor }

func (sandboxCheckingExecutor) SandboxConfig(c json.RawMessage) error {
	if strings.Contains(string(c), `"shared"`) {
		return errors.New("fixed reason")
	}
	return nil
}

// refusingExecutor rejects a binding config that sets "bad".
type refusingExecutor struct{ interruptExecutor }

func (refusingExecutor) ValidateConfig(c json.RawMessage, _ []string) error {
	if strings.Contains(string(c), `"bad"`) {
		return errors.New("bad")
	}
	return nil
}

// TestBindingGrants: a binding's grants are kept in the normalized config
// and projected onto the domain binding; their operations count towards the
// ceiling but must sit within the scope authorization, and their config is
// checked by the executor as applied over the binding's own.
func TestBindingGrants(t *testing.T) {
	reg := registry()
	reg.Executors["coding_agent"] = refusingExecutor{interruptExecutor{fakeExecutor{domain.Capabilities{Toolbelt: "mcp", Interrupt: true, Workspace: true}}}}
	with := func(grants any) (*Snapshot, error) {
		m := generic(t, example(t, "git-scope"))
		b := entry(m, 0, "bindings", 0)
		b["operations"] = []string{"read_context", "declare_outcome"}
		b["grants"] = grants
		return Validate(encode(t, m), reg)
	}
	snap, err := with([]any{map[string]any{"name": "emitting", "label": "Emit events", "operations": []string{"emit"}, "config": map[string]any{"playbook": "other"}}})
	if err != nil {
		t.Fatal(err)
	}
	b := snap.DomainScopes()[0].Bindings[0]
	if len(b.Grants) != 1 || b.Grants[0].Name != "emitting" || b.Grants[0].Label != "Emit events" || !slices.Equal(b.Grants[0].Operations, []string{"emit"}) {
		t.Fatalf("domain grants %+v", b.Grants)
	}
	if !strings.Contains(string(snap.Redacted()), `"grants":[{"config":{"playbook":"other"},"label":"Emit events","name":"emitting","operations":["emit"]}]`) {
		t.Fatalf("normalized config dropped the grants: %s", snap.Redacted())
	}
	if snap.AuthorizeOperation("engineering", "run", "emit") != nil || snap.AuthorizeOperation("engineering", "run", "wait") == nil {
		t.Fatal("a grant's operation is outside the ceiling, or an unoffered one is inside it")
	}
	for name, c := range map[string]struct {
		grants any
		code   string
	}{
		"outside the authorization": {[]any{map[string]any{"name": "waiting", "operations": []string{"wait"}}}, "operation_denied"},
		"refused config":            {[]any{map[string]any{"name": "worse", "config": map[string]any{"bad": true}}}, "invalid_config"},
		"repeated name":             {[]any{map[string]any{"name": "a"}, map[string]any{"name": "a"}}, "duplicate_name"},
		"unknown field":             {[]any{map[string]any{"name": "a", "connection": "x"}}, "unknown_field"},
		"unknown secret":            {[]any{map[string]any{"name": "a", "secret_names": []string{"nope"}}}, "unknown_secret"},
		"no name":                   {[]any{map[string]any{"operations": []string{"emit"}}}, "missing_field"},
	} {
		_, err := with(c.grants)
		if got := diagnostics(t, err); !slices.ContainsFunc(got, func(d Diagnostic) bool { return d.Code == c.code && strings.Contains(d.Path, "/grants") }) {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// A grant can select more of the scope's secrets. They count only for a Work
// that takes it, and the executor checks the grant's config with them.
func TestBindingGrantSecrets(t *testing.T) {
	b := Binding{SecretNames: []string{"own"}, Config: json.RawMessage(`{"a":1,"b":2}`), Grants: []Grant{
		{Name: "model", SecretNames: []string{"key", "own"}, Config: json.RawMessage(`{"b":3}`)},
		{Name: "other", SecretNames: []string{"more"}},
	}}
	for _, c := range []struct {
		grants, want []string
	}{
		{nil, []string{"own"}},
		{[]string{"unoffered"}, []string{"own"}},
		{[]string{"model"}, []string{"own", "key"}},
		{[]string{"model", "other"}, []string{"own", "key", "more"}},
	} {
		if got := b.SecretNamesWith(c.grants); !slices.Equal(got, c.want) {
			t.Errorf("with %v: %v, want %v", c.grants, got, c.want)
		}
	}
	if got := b.OfferedSecretNames(); !slices.Equal(got, []string{"own", "key", "more"}) {
		t.Errorf("offered: %v", got)
	}
	var cfg map[string]int
	if err := json.Unmarshal(b.GrantedConfig("model"), &cfg); err != nil || cfg["a"] != 1 || cfg["b"] != 3 {
		t.Errorf("granted config: %v %v", cfg, err)
	}

	m := generic(t, example(t, "git-scope"))
	scope(m, 0)["secret_refs"] = map[string]any{"model_key": "stored:model_key"}
	entry(m, 0, "bindings", 0)["grants"] = []any{map[string]any{"name": "model", "secret_names": []string{"model_key"}}}
	snap, err := Validate(encode(t, m), registry())
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`"name":"model"[^}]*"secret_names":\[`).Match(snap.Redacted()) {
		t.Fatalf("normalized config dropped the grant's secrets: %s", snap.Redacted())
	}
}

func TestWebhookSettings(t *testing.T) {
	with := func(hooks any) (*Snapshot, error) {
		m := generic(t, example(t, "git-scope"))
		settings, _ := m["settings"].(map[string]any)
		if settings == nil {
			settings = map[string]any{}
			m["settings"] = settings
		}
		settings["webhooks"] = hooks
		return Validate(encode(t, m), registry())
	}
	plain, err := Validate(example(t, "git-scope"), registry())
	if err != nil {
		t.Fatal(err)
	}
	if !plain.Settings.Webhooks.IsZero() || strings.Contains(string(plain.Normalized), "webhooks") {
		t.Fatalf("no stored listener: %+v %s", plain.Settings.Webhooks, plain.Normalized)
	}
	snap, err := with(map[string]any{"addr": "127.0.0.1:8787", "tunnel": map[string]any{"provider": "ngrok", "config": map[string]any{"domain": "hooks.ngrok.app"}}})
	if err != nil {
		t.Fatal(err)
	}
	want := Webhooks{Addr: "127.0.0.1:8787", Tunnel: &Tunnel{Provider: "ngrok", Config: json.RawMessage(`{"domain":"hooks.ngrok.app"}`)}}
	if !snap.Settings.Webhooks.Equal(want) || snap.Hash == plain.Hash {
		t.Fatalf("stored listener %+v %s", snap.Settings.Webhooks, snap.Settings.Webhooks.Tunnel.Config)
	}
	// The normalized form (what a committed generation restores) keeps it.
	again, err := Validate(snap.Normalized, registry())
	if err != nil || !again.Settings.Webhooks.Equal(want) || again.Hash != snap.Hash {
		t.Fatalf("round trip %+v %v", again, err)
	}
	for _, ok := range []map[string]any{
		{"addr": "127.0.0.1:0"},
		{"addr": ":8787", "tunnel": map[string]any{"provider": "ngrok"}},
		// Any type a package declares, its config opaque to the host.
		{"addr": ":8787", "tunnel": map[string]any{"provider": "tailscale-funnel", "config": map[string]any{"port": 443, "anything": []any{"x"}}}},
		{"addr": "127.0.0.1:8787", "public_url": "https://hooks.example.com"},
		{"addr": "127.0.0.1:8787", "public_url": "http://box.tail.ts.net"},
		{"addr": "127.0.0.1:8787", "public_url": "https://hooks.example.com", "probe": false},
		{"addr": "127.0.0.1:8787", "public_url": "https://hooks.example.com", "probe": true},
		{"addr": "127.0.0.1:8787", "forwarder": map[string]any{"name": "edge", "secret": "env:OC_FORWARDER"}},
		{"addr": "127.0.0.1:8787", "forwarder": map[string]any{"name": "edge", "secret": "keyring:fwd", "max_age_seconds": 3600}},
	} {
		if _, err := with(ok); err != nil {
			t.Fatalf("%v rejected: %v", ok, err)
		}
	}
	for _, c := range []struct {
		hooks any
		path  string
		code  string
	}{
		{map[string]any{"tunnel": map[string]any{"provider": "ngrok"}}, "settings/webhooks/addr", "missing_field"},
		{map[string]any{"addr": "8787"}, "settings/webhooks/addr", "invalid_value"},
		{map[string]any{"addr": "127.0.0.1:8787", "tunnel": map[string]any{"provider": "frp"}}, "settings/webhooks/tunnel/provider", "unknown_registration"},
		{map[string]any{"addr": "127.0.0.1:8787", "tunnel": map[string]any{"provider": "ngrok", "config": map[string]any{"domain": "refused"}}}, "settings/webhooks/tunnel/config", "invalid_config"},
		{map[string]any{"addr": "127.0.0.1:8787", "tunnel": map[string]any{"provider": "ngrok", "config": "x"}}, "settings/webhooks/tunnel/config", "invalid_type"},
		{map[string]any{"addr": "127.0.0.1:8787", "tunnel": map[string]any{"provider": "ngrok", "domain": "x"}}, "settings/webhooks/tunnel/domain", "unknown_field"},
		{map[string]any{"addr": "127.0.0.1:8787", "tunnel": map[string]any{}}, "settings/webhooks/tunnel/provider", "missing_field"},
		{map[string]any{"addr": "127.0.0.1:8787", "tunnel": map[string]any{"provider": "ngrok"}, "public_url": "https://x"}, "settings/webhooks/public_url", "invalid_value"},
		{map[string]any{"addr": "127.0.0.1:8787", "public_url": "https://u:p@x"}, "settings/webhooks/public_url", "invalid_value"},
		{map[string]any{"addr": "127.0.0.1:8787", "port": 8787}, "settings/webhooks/port", "unknown_field"},
		// A tunnel's probe is how its restarts happen; only a static URL turns it off.
		{map[string]any{"addr": "127.0.0.1:8787", "tunnel": map[string]any{"provider": "ngrok"}, "probe": false}, "settings/webhooks/probe", "invalid_value"},
		{map[string]any{"addr": "127.0.0.1:8787", "probe": false}, "settings/webhooks/probe", "invalid_value"},
		{map[string]any{"addr": "127.0.0.1:8787", "public_url": "https://x.example.com", "probe": "no"}, "settings/webhooks/probe", "invalid_type"},
		{map[string]any{"addr": "127.0.0.1:8787", "forwarder": map[string]any{"name": "edge"}}, "settings/webhooks/forwarder/secret", "missing_field"},
		{map[string]any{"addr": "127.0.0.1:8787", "forwarder": map[string]any{"name": "edge", "secret": "hunter2"}}, "settings/webhooks/forwarder/secret", "invalid_value"},
		{map[string]any{"addr": "127.0.0.1:8787", "forwarder": map[string]any{"name": "edge", "secret": "env:F", "max_age_seconds": 30}}, "settings/webhooks/forwarder/max_age_seconds", "invalid_value"},
		{map[string]any{"addr": "127.0.0.1:8787", "forwarder": map[string]any{"name": "edge", "secret": "env:F", "max_age_seconds": MaxForwarderMaxAgeSeconds + 1}}, "settings/webhooks/forwarder/max_age_seconds", "invalid_value"},
		{"127.0.0.1:8787", "settings/webhooks", "invalid_type"},
		// The old per-type form is refused, naming its replacement.
		{map[string]any{"addr": "127.0.0.1:8787", "tunnel": "ngrok"}, "settings/webhooks/tunnel", "moved_field"},
		{map[string]any{"addr": "127.0.0.1:8787", "tunnel": "static", "public_url": "https://x.example.com"}, "settings/webhooks/tunnel", "moved_field"},
		{map[string]any{"addr": "127.0.0.1:8787", "tunnel_domain": "hooks.ngrok.app"}, "settings/webhooks/tunnel_domain", "moved_field"},
		{map[string]any{"addr": "127.0.0.1:8787", "tunnel_name": "oc"}, "settings/webhooks/tunnel_name", "moved_field"},
		{map[string]any{"addr": "127.0.0.1:8787", "tunnel_hostname": "h"}, "settings/webhooks/tunnel_hostname", "moved_field"},
	} {
		_, err := with(c.hooks)
		if err == nil {
			t.Fatalf("%v accepted", c.hooks)
		}
		if d := diagnostics(t, err); len(d) != 1 || d[0].Path != c.path || d[0].Code != c.code {
			t.Fatalf("%v: %v", c.hooks, d)
		}
	}
	// The probe and forwarder are part of the stored listener: they change
	// its hash and survive the normalized form.
	fw, err := with(map[string]any{"addr": "127.0.0.1:8787", "public_url": "https://hooks.example.com", "probe": false, "forwarder": map[string]any{"name": "edge", "secret": "env:OC_FORWARDER", "max_age_seconds": 3600}})
	if err != nil {
		t.Fatal(err)
	}
	wantFw := Webhooks{Addr: "127.0.0.1:8787", PublicURL: "https://hooks.example.com", NoProbe: true, Forwarder: &Forwarder{Name: "edge", Secret: "env:OC_FORWARDER", MaxAgeSeconds: 3600}}
	if !fw.Settings.Webhooks.Equal(wantFw) || fw.Settings.Webhooks.Forwarder.MaxAge() != time.Hour {
		t.Fatalf("forwarder %+v", fw.Settings.Webhooks)
	}
	if again, err := Validate(fw.Normalized, registry()); err != nil || !again.Settings.Webhooks.Equal(wantFw) || again.Hash != fw.Hash {
		t.Fatalf("forwarder round trip %+v %v", again, err)
	}
	if (Forwarder{}).MaxAge() != DefaultForwarderMaxAgeSeconds*time.Second {
		t.Fatal("default max age")
	}
	_, err = with(map[string]any{"addr": "127.0.0.1:8787", "tunnel": "static", "public_url": "https://x.example.com"})
	if d := diagnostics(t, err); len(d) != 1 || !strings.Contains(d[0].Message, "drop tunnel and keep public_url") || strings.Contains(d[0].Message, `"provider"`) {
		t.Fatalf("the old static form: %v", d)
	}
	_, err = with(map[string]any{"addr": "127.0.0.1:8787", "tunnel": "ngrok", "tunnel_domain": "hooks.ngrok.app"})
	if d := diagnostics(t, err); len(d) != 1 || !strings.Contains(d[0].Message, `"provider": "ngrok", "config": {"domain"`) {
		t.Fatalf("the old ngrok form: %v", d)
	}
}

func TestBudgets(t *testing.T) {
	m := generic(t, example(t, "inheritance"))
	settings, _ := m["settings"].(map[string]any)
	if settings == nil {
		settings = map[string]any{}
		m["settings"] = settings
	}
	settings["budgets"] = []any{
		map[string]any{"unit": "attempts", "per": "work", "max": 20},
		map[string]any{"unit": "usd", "per": "scope", "period": "day", "max": 12.5, "warn_at": 0.9, "scope": "child"},
		map[string]any{"unit": "usd", "per": "all", "period": "month", "max": 50},
		map[string]any{"unit": "usd", "per": "person", "period": "month", "max": 10},
		map[string]any{"unit": "usd", "per": "person", "period": "month", "max": 5, "person": "github:Octocat"},
		map[string]any{"unit": "usd", "per": "person", "period": "month", "max": 2, "scope": "child"},
		map[string]any{"unit": "usd", "per": "scope", "period": "day", "max": 3, "scope": "child", "binding": "run"},
		map[string]any{"unit": "usd", "per": "scope", "period": "day", "max": 30, "scope": "parent", "include_children": true},
	}
	snap, err := Validate(encode(t, m), registry())
	if err != nil {
		t.Fatal(err)
	}
	want := []Budget{{Unit: "attempts", Per: "work", Max: 20, WarnAt: DefaultBudgetWarnAt}, {Unit: "usd", Per: "scope", Period: "day", Scope: "child", Max: 12.5, WarnAt: 0.9}, {Unit: "usd", Per: "all", Period: "month", Max: 50, WarnAt: DefaultBudgetWarnAt},
		{Unit: "usd", Per: "person", Period: "month", Max: 10, WarnAt: DefaultBudgetWarnAt}, {Unit: "usd", Per: "person", Period: "month", Person: "github:Octocat", Max: 5, WarnAt: DefaultBudgetWarnAt}, {Unit: "usd", Per: "person", Period: "month", Scope: "child", Max: 2, WarnAt: DefaultBudgetWarnAt},
		{Unit: "usd", Per: "scope", Period: "day", Scope: "child", Binding: "run", Max: 3, WarnAt: DefaultBudgetWarnAt}, {Unit: "usd", Per: "scope", Period: "day", Scope: "parent", IncludeChildren: true, Max: 30, WarnAt: DefaultBudgetWarnAt}}
	if !slices.Equal(snap.Settings.Budgets, want) {
		t.Fatalf("budgets %+v", snap.Settings.Budgets)
	}
	if !strings.Contains(string(snap.Normalized), `"budgets"`) || !strings.Contains(string(snap.Normalized), `"person":"github:Octocat"`) {
		t.Fatalf("budgets not normalized: %s", snap.Normalized)
	}
	if again, err := Parse(snap.Normalized); err != nil || !slices.Equal(again.Settings.Budgets, want) {
		t.Fatalf("normalized budgets %+v, %v", again, err)
	}
	plain, err := Validate(example(t, "inheritance"), registry())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain.Normalized), `"budgets"`) {
		t.Fatal("a config without budgets normalized them, changing its hash")
	}
	for name, b := range map[string]map[string]any{
		"zero max":                {"unit": "usd", "per": "work", "max": 0},
		"reserved per":            {"unit": "usd", "per": "team", "max": 1},
		"other period":            {"unit": "usd", "per": "work", "period": "year", "max": 1},
		"bad unit":                {"unit": "US Dollars", "per": "work", "max": 1},
		"warn too high":           {"unit": "usd", "per": "work", "max": 1, "warn_at": 1},
		"unknown scope":           {"unit": "usd", "per": "scope", "max": 1, "scope": "nowhere"},
		"scope on all":            {"unit": "usd", "per": "all", "max": 1, "scope": "child"},
		"bare person":             {"unit": "usd", "per": "person", "max": 1, "person": "octocat"},
		"person on all":           {"unit": "usd", "per": "all", "max": 1, "person": "github:octocat"},
		"children of every scope": {"unit": "usd", "per": "scope", "max": 1, "include_children": true},
		"unknown binding":         {"unit": "usd", "per": "all", "max": 1, "binding": "coder"},
	} {
		bad := clone(t, m)
		bad["settings"].(map[string]any)["budgets"] = []any{b}
		if _, err := Validate(encode(t, bad), registry()); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

func TestStartFirst(t *testing.T) {
	m := generic(t, example(t, "inheritance"))
	settings, _ := m["settings"].(map[string]any)
	if settings == nil {
		settings = map[string]any{}
		m["settings"] = settings
	}
	settings["start_first"] = []any{map[string]any{"binding": "run"}, map[string]any{"scope": "parent", "binding": "run"}, map[string]any{"scope": "child"}}
	snap, err := Validate(encode(t, m), registry())
	if err != nil {
		t.Fatal(err)
	}
	want := []StartFirst{{Binding: "run"}, {Scope: "parent", Binding: "run"}, {Scope: "child"}}
	if !slices.Equal(snap.Settings.StartFirst, want) {
		t.Fatalf("start_first %+v", snap.Settings.StartFirst)
	}
	// The stored generation keeps the entries and their order.
	again, err := Parse(snap.Normalized)
	if err != nil || !slices.Equal(again.Settings.StartFirst, want) {
		t.Fatalf("normalized start_first %+v, %v", again, err)
	}
	plain, err := Validate(example(t, "inheritance"), registry())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain.Normalized), `"start_first"`) {
		t.Fatal("a config without start_first normalized it, changing its hash")
	}
	for name, list := range map[string][]any{
		"empty entry":     {map[string]any{}},
		"unknown scope":   {map[string]any{"scope": "nowhere"}},
		"unknown binding": {map[string]any{"binding": "coder"}},
		"unknown field":   {map[string]any{"kind": "github.issue"}},
		"repeated":        {map[string]any{"scope": "child"}, map[string]any{"scope": "child"}},
	} {
		bad := clone(t, m)
		bad["settings"].(map[string]any)["start_first"] = list
		if _, err := Validate(encode(t, bad), registry()); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

// TestIsolationRequired: a scope whose authorization requires isolation
// refuses an unconfined binding, naming the scope that set the requirement;
// a child inherits the requirement and can't drop it by restating its
// authorization; a binding in a sandbox, or whose executor runs no process,
// passes. Without the requirement the same config is valid (the control).
func TestIsolationRequired(t *testing.T) {
	reg := registry()
	reg.Executors["chat_agent"] = fakeExecutor{domain.Capabilities{Toolbelt: "sdk", NoProcess: true}}
	base := generic(t, example(t, "inheritance"))
	if _, err := Validate(encode(t, base), reg); err != nil {
		t.Fatalf("control: %+v", diagnostics(t, err))
	}
	require := func(m map[string]any) {
		scope(m, 0)["authorization"].(map[string]any)["isolation"] = "required"
	}
	refused := func(t *testing.T, m map[string]any, path, scopeID string) {
		t.Helper()
		_, err := Validate(encode(t, m), reg)
		if err == nil {
			t.Fatal("an unconfined binding was accepted")
		}
		for _, d := range diagnostics(t, err) {
			if d.Code == "isolation_required" && d.Path == path {
				if !strings.Contains(d.Message, "scope "+scopeID+" requires") {
					t.Errorf("diagnostic %q doesn't name scope %s", d.Message, scopeID)
				}
				return
			}
		}
		t.Fatalf("diagnostics %+v, want isolation_required at %s", diagnostics(t, err), path)
	}

	m := clone(t, base)
	require(m)
	refused(t, m, "scopes/0/bindings/0", "parent")
	refused(t, m, "scopes/1/bindings/0", "parent")

	// The child restates its authorization without the requirement.
	m = clone(t, base)
	require(m)
	scope(m, 1)["authorization"] = clone(t, scope(base, 0))["authorization"]
	for _, b := range scope(m, 0)["bindings"].([]any) {
		b.(map[string]any)["executor"], b.(map[string]any)["requires"] = "chat_agent", map[string]any{"toolbelt": "sdk"}
	}
	refused(t, m, "scopes/1/bindings/0", "parent")
	snap := func(m map[string]any) *Snapshot {
		t.Helper()
		s, err := Validate(encode(t, m), reg)
		if err != nil {
			t.Fatalf("%+v", diagnostics(t, err))
		}
		return s
	}
	entry(m, 1, "bindings", 0)["executor"], entry(m, 1, "bindings", 0)["requires"] = "chat_agent", map[string]any{"toolbelt": "sdk"}
	s := snap(m)
	if c := s.Scopes["child"]; c.Authorization.Isolation != IsolationRequired || c.IsolationScope != "parent" {
		t.Fatalf("child authorization %+v, set by %q", c.Authorization, c.IsolationScope)
	}
	if p := s.Scopes["parent"]; p.IsolationScope != "parent" {
		t.Fatalf("parent set by %q", p.IsolationScope)
	}

	// A child sets it itself: only the child's bindings must be confined.
	m = clone(t, base)
	scope(m, 1)["authorization"] = clone(t, scope(base, 0))["authorization"]
	scope(m, 1)["authorization"].(map[string]any)["isolation"] = "required"
	refused(t, m, "scopes/1/bindings/0", "child")
	entry(m, 1, "bindings", 0)["executor"], entry(m, 1, "bindings", 0)["requires"] = "chat_agent", map[string]any{"toolbelt": "sdk"}
	if s := snap(m); s.Scopes["parent"].IsolationScope != "" || s.Scopes["child"].IsolationScope != "child" {
		t.Fatalf("set by parent %q, child %q", s.Scopes["parent"].IsolationScope, s.Scopes["child"].IsolationScope)
	}

	// A sandboxed binding passes.
	reg.Sandboxes = map[string]func(json.RawMessage) error{"srt": nil}
	reg.ResourceSandbox = map[string]func(json.RawMessage, string) error{"git": func(json.RawMessage, string) error { return nil }}
	sandboxed := generic(t, example(t, "sandboxed"))
	scope(sandboxed, 0)["authorization"].(map[string]any)["isolation"] = "required"
	snap(sandboxed)
	delete(entry(sandboxed, 0, "bindings", 0), "sandbox")
	refused(t, sandboxed, "scopes/0/bindings/0", "engineering")

	m = clone(t, base)
	scope(m, 0)["authorization"].(map[string]any)["isolation"] = "optional"
	if _, err := Validate(encode(t, m), reg); err == nil || !slices.Contains(codes(diagnostics(t, err)), "invalid_value") {
		t.Fatalf("isolation optional: %v", err)
	}
}

// TestAdmissionLimitOptIn: admission_limit has no default. Unset, no scope
// is capped; a scope may set one where no ancestor does, and its
// descendants may only narrow it.
func TestAdmissionLimitOptIn(t *testing.T) {
	base := generic(t, example(t, "inheritance"))
	s, err := Validate(encode(t, base), registry())
	if err != nil {
		t.Fatal(err)
	}
	for id, sc := range s.Scopes {
		if sc.AdmissionLimit != 0 {
			t.Fatalf("scope %s capped at %d without admission_limit", id, sc.AdmissionLimit)
		}
	}
	m := clone(t, base)
	scope(m, 1)["limits"] = map[string]any{"admission_limit": 3}
	if s, err = Validate(encode(t, m), registry()); err != nil {
		t.Fatal(err)
	}
	parent, child := s.Scopes[domain.ID(scope(m, 0)["id"].(string))], s.Scopes[domain.ID(scope(m, 1)["id"].(string))]
	if parent.AdmissionLimit != 0 || child.AdmissionLimit != 3 {
		t.Fatalf("parent %d, child %d", parent.AdmissionLimit, child.AdmissionLimit)
	}
	m = clone(t, base)
	m["settings"].(map[string]any)["admission_limit"] = 2
	scope(m, 1)["limits"] = map[string]any{"admission_limit": 3}
	_, err = Validate(encode(t, m), registry())
	if got := codes(diagnostics(t, err)); !slices.Contains(got, "limit_widening") {
		t.Fatalf("a scope widened settings.admission_limit: %v", got)
	}
}

// TestFinishingSlots: a scope's limits.finishing_slots go with the concurrency
// beside them, so a descendant that sets no concurrency has its parent's and
// one that does has only its own. The two together stay within what the parent
// allows, and a config without them normalizes as before.
func TestFinishingSlots(t *testing.T) {
	base := generic(t, example(t, "inheritance"))
	parse := func(parent, child map[string]any) (*Snapshot, error) {
		m := clone(t, base)
		for i, limits := range []map[string]any{parent, child} {
			if limits != nil {
				scope(m, i)["limits"] = limits
			}
		}
		return Validate(encode(t, m), registry())
	}
	plain, err := parse(map[string]any{"concurrency": 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain.Normalized), "finishing_slots") {
		t.Fatal("a config without finishing_slots normalized it, changing its hash")
	}
	for name, tc := range map[string]struct {
		parent, child map[string]any
		slots         [2]int
	}{
		"inherited with the limit":     {map[string]any{"concurrency": 2, "finishing_slots": 1}, nil, [2]int{1, 1}},
		"not kept beside its own":      {map[string]any{"concurrency": 2, "finishing_slots": 1}, map[string]any{"concurrency": 2}, [2]int{1, 0}},
		"its own":                      {map[string]any{"concurrency": 3}, map[string]any{"concurrency": 2, "finishing_slots": 1}, [2]int{0, 1}},
		"as many as settings leave it": {map[string]any{"concurrency": 1, "finishing_slots": 3}, nil, [2]int{3, 3}},
	} {
		s, err := parse(tc.parent, tc.child)
		if err == nil {
			s, err = Validate(s.Normalized, registry())
		}
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := [2]int{s.Scopes["parent"].FinishingSlots, s.Scopes["child"].FinishingSlots}; got != tc.slots {
			t.Errorf("%s: %v, want %v", name, got, tc.slots)
		}
	}
	for name, tc := range map[string]struct {
		parent, child map[string]any
		want          string
	}{
		"more than settings.concurrency": {map[string]any{"concurrency": 4, "finishing_slots": 1}, nil, "scopes/0/limits/finishing_slots: limit_widening"},
		"more than the parent":           {map[string]any{"concurrency": 2, "finishing_slots": 1}, map[string]any{"concurrency": 2, "finishing_slots": 2}, "scopes/1/limits/finishing_slots: limit_widening"},
		"no concurrency beside it":       {map[string]any{"finishing_slots": 1}, nil, "scopes/0/limits/finishing_slots: missing_field"},
		"none":                           {map[string]any{"concurrency": 2, "finishing_slots": 0}, nil, "scopes/0/limits/finishing_slots: invalid_value"},
	} {
		_, err := parse(tc.parent, tc.child)
		var got []string
		for _, d := range diagnostics(t, err) {
			got = append(got, d.Path+": "+d.Code)
		}
		if !slices.Equal(got, []string{tc.want}) {
			t.Errorf("%s: %v, want %s", name, got, tc.want)
		}
	}
}

// TestFinishFirst: a scope's finish_first reaches its descendants, which
// can't turn it off, and a config without it normalizes as before.
func TestFinishFirst(t *testing.T) {
	base := generic(t, example(t, "inheritance"))
	plain, err := Validate(encode(t, base), registry())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain.Normalized), "finish_first") {
		t.Fatal("a config without finish_first normalized it, changing its hash")
	}
	set := func(parent, child any) (bool, bool) {
		t.Helper()
		m := clone(t, base)
		scope(m, 0)["finish_first"], scope(m, 1)["finish_first"] = parent, child
		s, err := Validate(encode(t, m), registry())
		if err != nil {
			t.Fatal(err)
		}
		if s, err = Validate(s.Normalized, registry()); err != nil {
			t.Fatal(err)
		}
		return s.Scopes[domain.ID(scope(m, 0)["id"].(string))].FinishFirst, s.Scopes[domain.ID(scope(m, 1)["id"].(string))].FinishFirst
	}
	if p, c := set(true, false); !p || !c {
		t.Fatalf("set on the parent: parent %v, child %v", p, c)
	}
	if p, c := set(false, true); p || !c {
		t.Fatalf("set on the child: parent %v, child %v", p, c)
	}
	m := clone(t, base)
	scope(m, 0)["finish_first"] = "yes"
	if _, err = Validate(encode(t, m), registry()); err == nil {
		t.Fatal("a finish_first that isn't a boolean was accepted")
	}
}

func TestArchiveHorizonSettings(t *testing.T) {
	doc := func(settings string) []byte {
		return []byte(`{"version":1,"settings":{` + settings + `},"connections":[],"scopes":[{"id":"org","name":"org"}]}`)
	}
	parsed, err := ParseFile(doc(`"archive_finished_days":30,"archive_unmatched_days":7`))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Settings.ArchiveFinishedDays != 30 || parsed.Settings.ArchiveUnmatchedDays != 7 {
		t.Fatalf("settings = %+v", parsed.Settings)
	}
	unset, err := ParseFile(doc(``))
	if err != nil || unset.Settings.ArchiveFinishedDays != 0 {
		t.Fatalf("unset: %+v, %v", unset, err)
	}
	for name, settings := range map[string]string{
		"unmatched alone":          `"archive_unmatched_days":7`,
		"unmatched longer":         `"archive_finished_days":7,"archive_unmatched_days":30`,
		"zero is not a way to off": `"archive_finished_days":0`,
	} {
		if _, err := ParseFile(doc(settings)); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
}

// TestResourceOnDemand: a resource is made on demand only for an executor that
// can start without it and a run that can ask for it. The setting reaches the
// normalized config, and is off unless it is written.
func TestResourceOnDemand(t *testing.T) {
	check := func(onDemand, able bool, ops, granted []any) (*Snapshot, error) {
		t.Helper()
		m := generic(t, example(t, "git-scope"))
		b := entry(m, 0, "bindings", 0)
		if onDemand {
			b["resource"].(map[string]any)["on_demand"] = true
		}
		b["operations"] = append(b["operations"].([]any), ops...)
		if granted != nil {
			b["grants"] = []any{map[string]any{"name": "more", "operations": granted}}
		}
		auth := m["scopes"].([]any)[0].(map[string]any)["authorization"].(map[string]any)
		auth["operations"] = append(auth["operations"].([]any), "resource.acquire")
		reg := registry()
		reg.Executors[b["executor"].(string)] = demandExecutor{reg.Executors["coding_agent"].(interruptExecutor), able}
		return Validate(encode(t, m), reg)
	}
	ask := []any{"resource.acquire"}
	for name, granted := range map[string][]any{"the binding's": nil, "a grant's": ask} {
		ops := ask
		if granted != nil {
			ops = nil
		}
		snap, err := check(true, true, ops, granted)
		if err != nil {
			t.Fatalf("asking with %s operation: %v", name, err)
		}
		if !strings.Contains(string(snap.Redacted()), `"on_demand":true`) {
			t.Errorf("asking with %s operation: the normalized config dropped on_demand", name)
		}
	}
	if snap, err := check(false, false, nil, nil); err != nil || strings.Contains(string(snap.Redacted()), "on_demand") {
		t.Errorf("a resource made at launch: %v", err)
	}
	for name, tc := range map[string]struct {
		able bool
		ops  []any
		path string
		code string
	}{
		"an executor that can't": {false, ask, "scopes/0/bindings/0/resource/on_demand", "unsupported_capability"},
		"a run that can't ask":   {true, nil, "scopes/0/bindings/0/operations", "on_demand_operation"},
	} {
		_, err := check(true, tc.able, tc.ops, nil)
		if !slices.ContainsFunc(diagnostics(t, err), func(d Diagnostic) bool { return d.Path == tc.path && d.Code == tc.code }) {
			t.Errorf("%s: diagnostics %+v, want %s at %s", name, diagnostics(t, err), tc.code, tc.path)
		}
	}
}

// demandExecutor is an executor that resumes, and says whether it can start
// before its resource is made.
type demandExecutor struct {
	interruptExecutor
	able bool
}

func (e demandExecutor) Capabilities() domain.Capabilities {
	c := e.interruptExecutor.Capabilities()
	c.Resume, c.OnDemand = true, e.able
	return c
}

func (demandExecutor) Resume(context.Context, extension.RunRequest, domain.Payload) (extension.RunHandle, error) {
	return nil, errors.New("unused")
}

// A null in an entry's config is refused, as anywhere, but within a field its
// type declares verbatim, where it is data and reaches the type's own check
// and the snapshot as it is. A stored document reads back the same.
func TestVerbatimFieldHoldsNull(t *testing.T) {
	base := string(example(t, "shell-job"))
	reg := registry()
	var checked string
	reg.Extensions["schedule"] = ExtensionType{Verbatim: []string{"tools"}, Validate: func(raw json.RawMessage, _ []string) error {
		checked = string(raw)
		return nil
	}}
	with := func(config string) string {
		m := generic(t, []byte(base))
		m["scopes"].([]any)[0].(map[string]any)["extensions"].([]any)[0].(map[string]any)["config"] = json.RawMessage(config)
		return string(encode(t, m))
	}
	const schema = `{"tools":[{"schema":{"default":null,"enum":["a",null]}}]}`
	doc := with(schema)
	for range 2 {
		parsed, err := Parse([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ValidateDocument(parsed, reg); err != nil {
			t.Fatal(err)
		}
		if checked != schema {
			t.Fatalf("the type checked %s", checked)
		}
		stored, _ := parsed.Normalize()
		doc = string(stored)
		if !strings.Contains(doc, `"default":null`) {
			t.Fatalf("the document lost the null: %s", doc)
		}
	}
	for name, c := range map[string]struct {
		config, path string
		typ          ExtensionType
	}{
		"another field":           {`{"tools":[],"other":{"a/b":null}}`, "scopes/0/extensions/0/config/other/a~1b", reg.Extensions["schedule"]},
		"the field itself":        {`{"tools":null}`, "scopes/0/extensions/0/config/tools", reg.Extensions["schedule"]},
		"a type that has no such": {schema, "scopes/0/extensions/0/config/tools/0/schema/default", ExtensionType{}},
	} {
		reg.Extensions["schedule"] = c.typ
		_, err := Validate([]byte(with(c.config)), reg)
		if !slices.ContainsFunc(diagnostics(t, err), func(d Diagnostic) bool { return d == nullValue(c.path) }) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// An authorization may leave read_scopes out, which is as if it were empty.
func TestReadScopesMayBeLeftOut(t *testing.T) {
	doc := func(field string) []byte {
		return []byte(`{"version":1,"settings":{},"connections":[],"scopes":[{"id":"root","name":"Root","authorization":{"connections":[],"operations":[]` + field + `}}]}`)
	}
	without, err := Validate(doc(""), registry())
	if err != nil {
		t.Fatal(err)
	}
	with, err := Validate(doc(`,"read_scopes":[]`), registry())
	if err != nil {
		t.Fatal(err)
	}
	if without.Hash != with.Hash {
		t.Fatalf("leaving read_scopes out is another generation: %s", without.Normalized)
	}
}
