package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

// checkedProvider answers config check's workspace checks; only those
// methods are called.
type checkedProvider struct{ extension.ResourceProvider }

func (checkedProvider) ModeDefault(raw json.RawMessage) string {
	var c struct{ Mode string }
	_ = json.Unmarshal(raw, &c)
	return c.Mode
}

func (checkedProvider) SandboxWorkspace(_ json.RawMessage, mode string) error {
	if mode == "shared" {
		return errors.New("a shared directory is outside the sandbox; use mode work")
	}
	return nil
}

// modedExecutor says which mode its config requests; only that is called.
type modedExecutor struct{ extension.Executor }

func (modedExecutor) ResourceMode(raw json.RawMessage) string {
	var c struct {
		WorkspaceMode string `json:"workspace_mode"`
	}
	_ = json.Unmarshal(raw, &c)
	return c.WorkspaceMode
}

// TestWorkspaceChecks: validate's resource_mode, resource_sandbox and
// executor_mode kinds are answered from the provider's and executor's
// optional interfaces, with the sandbox refusal's reason kept for the
// operator, and never reach Validate. A provider or executor without the
// interfaces names no mode and passes (the negative control).
func TestWorkspaceChecks(t *testing.T) {
	validated := false
	ext := &sdk.Extension{Manifest: manifest(),
		Providers: map[string]extension.ResourceProvider{"checked": checkedProvider{}, "plain": struct{ extension.ResourceProvider }{}},
		Executors: map[string]extension.Executor{"moded": modedExecutor{}, "plain": struct{ extension.Executor }{}},
		Validate: func(context.Context, protocol.ValidateParams) error {
			validated = true
			return errors.New("not for these kinds")
		},
	}
	host, _, _ := serve(t, ext)
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	mode := func(kind, typ, config string) string {
		t.Helper()
		var out protocol.ValidateResult
		if err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: kind, Type: typ, Config: json.RawMessage(config)}, &out); err != nil {
			t.Fatalf("%s %s: %v", kind, typ, err)
		}
		return out.Mode
	}
	if got := mode(protocol.ValidateResourceMode, "checked", `{"mode":"fresh"}`); got != "fresh" {
		t.Fatalf("resource mode %q", got)
	}
	if got := mode(protocol.ValidateExecutorMode, "moded", `{"workspace_mode":"work"}`); got != "work" {
		t.Fatalf("executor mode %q", got)
	}
	err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateResourceSandbox, Type: "checked", Config: json.RawMessage(`{}`), Mode: "shared"}, nil)
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Code != protocol.CodeInvalid || pe.Message != "a shared directory is outside the sandbox; use mode work" {
		t.Fatalf("sandbox refusal: %v", err)
	}
	if err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateResourceSandbox, Type: "checked", Config: json.RawMessage(`{}`), Mode: "work"}, nil); err != nil {
		t.Fatalf("sandbox pass: %v", err)
	}
	// Without the interfaces: no mode, and the sandbox check passes.
	if got := mode(protocol.ValidateResourceMode, "plain", `{"mode":"fresh"}`); got != "" {
		t.Fatalf("plain provider named mode %q", got)
	}
	if got := mode(protocol.ValidateExecutorMode, "plain", `{"workspace_mode":"work"}`); got != "" {
		t.Fatalf("plain executor requested mode %q", got)
	}
	if err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateResourceSandbox, Type: "plain", Mode: "shared"}, nil); err != nil {
		t.Fatalf("plain provider refused: %v", err)
	}
	if validated {
		t.Fatal("a workspace check reached Validate")
	}
}

// warningExecutor warns about every config; only that is called.
type warningExecutor struct{ extension.Executor }

func (warningExecutor) ConfigWarnings(json.RawMessage) []string {
	return []string{"config.old is deprecated"}
}

// TestExecutorConfigWarnings: validate with kind executor answers an
// executor's ConfigWarner warnings once Validate passes; a refused config
// and an executor without the interface give none (the negative control).
func TestExecutorConfigWarnings(t *testing.T) {
	ext := &sdk.Extension{Manifest: manifest(),
		Executors: map[string]extension.Executor{"warned": warningExecutor{}, "plain": struct{ extension.Executor }{}},
		Validate: func(_ context.Context, p protocol.ValidateParams) error {
			if string(p.Config) == `{"bad":true}` {
				return errors.New("bad")
			}
			return nil
		},
	}
	host, _, _ := serve(t, ext)
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	warnings := func(typ, config string) ([]string, error) {
		var out protocol.ValidateResult
		err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateExecutor, Type: typ, Config: json.RawMessage(config)}, &out)
		return out.Warnings, err
	}
	if got, err := warnings("warned", `{}`); err != nil || len(got) != 1 || got[0] != "config.old is deprecated" {
		t.Fatalf("warnings %q %v", got, err)
	}
	if got, err := warnings("warned", `{"bad":true}`); err == nil || len(got) != 0 {
		t.Fatalf("a refused config answered %q %v", got, err)
	}
	if got, err := warnings("plain", `{}`); err != nil || len(got) != 0 {
		t.Fatalf("an executor without ConfigWarner warned %q %v", got, err)
	}
}

// warningSandbox warns about every policy; only that is called.
type warningSandbox struct{ extension.SandboxProvider }

func (warningSandbox) ConfigWarnings(json.RawMessage) []string {
	return []string{"write/0 is a symbolic link"}
}

// brokenSandbox can't say what it would warn of.
type brokenSandbox struct{ extension.SandboxProvider }

func (brokenSandbox) ConfigWarnings(json.RawMessage) []string { panic("no such path") }

// TestSandboxConfigWarnings: validate with kind sandbox answers a provider's
// ConfigWarner warnings when it is asked for them, and one without the interface
// gives none (the negative control). Asked only whether a policy is valid, it
// never looks for any, so one that fails to can't have the policy refused.
func TestSandboxConfigWarnings(t *testing.T) {
	host, _, _ := serve(t, &sdk.Extension{Manifest: manifest(),
		Sandboxes: map[string]extension.SandboxProvider{"warned": warningSandbox{}, "plain": struct{ extension.SandboxProvider }{}, "broken": brokenSandbox{}}})
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		typ   string
		asked bool
		want  []string
		fails bool
	}{
		{"warned", true, []string{"write/0 is a symbolic link"}, false},
		{"plain", true, nil, false},
		{"broken", true, nil, true},
		{"warned", false, nil, false},
		{"broken", false, nil, false},
	} {
		var out protocol.ValidateResult
		err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateSandbox, Type: c.typ, Config: json.RawMessage(`{}`), Warnings: c.asked}, &out)
		if (err != nil) != c.fails || !slices.Equal(out.Warnings, c.want) {
			t.Errorf("%s, asked for warnings %v: %q (%v), want %q", c.typ, c.asked, out.Warnings, err, c.want)
		}
	}
}

type shortSandbox struct{ extension.SandboxProvider }

func (shortSandbox) SandboxShortfall(_ json.RawMessage, needs extension.SandboxNeeds) []string {
	return []string{"host " + needs.Hosts[0]}
}

// TestSandboxShortfall: validate with kind sandbox and needs answers which of
// them the policy could never satisfy, and a provider that doesn't say answers
// none (the negative control).
func TestSandboxShortfall(t *testing.T) {
	host, _, _ := serve(t, &sdk.Extension{Manifest: manifest(),
		Sandboxes: map[string]extension.SandboxProvider{"short": shortSandbox{}, "plain": struct{ extension.SandboxProvider }{}}})
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	for typ, want := range map[string][]string{"short": {"host a.example"}, "plain": nil} {
		var out protocol.ValidateResult
		if err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateSandbox, Type: typ, Config: json.RawMessage(`{}`), Needs: &protocol.SandboxNeeds{Hosts: []string{"a.example"}}}, &out); err != nil || !slices.Equal(out.Shortfall, want) {
			t.Errorf("%s: %q (%v), want %q", typ, out.Shortfall, err, want)
		}
	}
}

// folderExecutor adapts a binding config to its folder; only that is called.
type folderExecutor struct{ extension.Executor }

func (folderExecutor) FolderConfig(raw json.RawMessage, folder string, resource bool) (json.RawMessage, error) {
	var c map[string]any
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	if c["refuse"] == true {
		return nil, errors.New("secret detail")
	}
	if !resource {
		c["dir"] = folder
	}
	return json.Marshal(c)
}

// TestExecutorFolder: validate's executor_folder kind answers with the
// executor's adapted config (extension.FolderConfigurer), refuses without
// echoing the executor's error, and never reaches Validate. An executor
// without the interface keeps its config (the negative control).
func TestExecutorFolder(t *testing.T) {
	validated := false
	ext := &sdk.Extension{Manifest: manifest(),
		Executors: map[string]extension.Executor{"folder": folderExecutor{}, "plain": struct{ extension.Executor }{}},
		Validate: func(context.Context, protocol.ValidateParams) error {
			validated = true
			return errors.New("not for this kind")
		},
	}
	host, _, _ := serve(t, ext)
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	adapt := func(typ, config string, resource bool) (string, error) {
		t.Helper()
		var out protocol.ValidateResult
		err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateExecutorFolder, Type: typ, Config: json.RawMessage(config), Folder: "/work/web", Resource: resource}, &out)
		return string(out.Config), err
	}
	if got, err := adapt("folder", `{"model":"m"}`, false); err != nil || got != `{"dir":"/work/web","model":"m"}` {
		t.Fatalf("adapted %s: %v", got, err)
	}
	if got, err := adapt("folder", `{"model":"m"}`, true); err != nil || got != `{"model":"m"}` {
		t.Fatalf("with a resource %s: %v", got, err)
	}
	_, err := adapt("folder", `{"refuse":true}`, false)
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Code != protocol.CodeInvalid || pe.Message == "secret detail" {
		t.Fatalf("refusal: %v", err)
	}
	if got, err := adapt("plain", `{"model":"m"}`, false); err != nil || got != `{"model":"m"}` {
		t.Fatalf("plain executor changed its config to %s: %v", got, err)
	}
	if validated {
		t.Fatal("executor_folder reached Validate")
	}
}

// probeExecutor gives a version probe naming its binding config.
type probeExecutor struct{ extension.Executor }

func (probeExecutor) VersionProbe(raw json.RawMessage) ([]string, []string) {
	return []string{"tool", "--version", string(raw)}, []string{"PATH=/bin"}
}

// needingExecutor needs the host its binding config names.
type needingExecutor struct{ extension.Executor }

func (needingExecutor) LaunchNeeds(raw json.RawMessage) extension.SandboxNeeds {
	return extension.SandboxNeeds{Write: []string{"{workspace}"}, Hosts: []string{string(raw)}}
}

// passedExecutor needs the host too, unless the binding passes a variable.
type passedExecutor struct{ needingExecutor }

func (x passedExecutor) LaunchNeedsPassing(raw json.RawMessage, passEnv []string) extension.SandboxNeeds {
	needs := x.LaunchNeeds(raw)
	if len(passEnv) > 0 {
		needs.Hosts = nil
	}
	return needs
}

// TestExecutorNeeds: validate's executor_needs kind answers with what every
// confined launch of a binding config needs (extension.LaunchNeeder) and
// never reaches Validate. An executor without the interface answers none
// (the negative control).
func TestExecutorNeeds(t *testing.T) {
	validated := false
	ext := &sdk.Extension{Manifest: manifest(),
		Executors: map[string]extension.Executor{"needing": needingExecutor{}, "passed": passedExecutor{}, "plain": struct{ extension.Executor }{}},
		Validate: func(context.Context, protocol.ValidateParams) error {
			validated = true
			return errors.New("not for this kind")
		},
	}
	host, _, _ := serve(t, ext)
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	needs := func(typ string, passEnv ...string) (*protocol.SandboxNeeds, error) {
		t.Helper()
		var out protocol.ValidateResult
		err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateExecutorNeeds, Type: typ, Config: json.RawMessage(`"api.example.com"`), PassEnv: passEnv}, &out)
		return out.Needs, err
	}
	if n, err := needs("needing"); err != nil || n == nil || !slices.Equal(n.Hosts, []string{`"api.example.com"`}) || !slices.Equal(n.Write, []string{"{workspace}"}) {
		t.Fatalf("needs %+v: %v", n, err)
	}
	if n, err := needs("passed", "API_HOST"); err != nil || n == nil || len(n.Hosts) != 0 || len(n.Write) != 1 {
		t.Fatalf("needs with a variable passed %+v: %v", n, err)
	}
	// An executor that doesn't go by pass_env answers as before.
	for typ, pass := range map[string][]string{"passed": nil, "needing": {"API_HOST"}} {
		if n, err := needs(typ, pass...); err != nil || n == nil || len(n.Hosts) != 1 {
			t.Fatalf("%s passing %v needs %+v: %v", typ, pass, n, err)
		}
	}
	if n, err := needs("plain"); err != nil || n != nil {
		t.Fatalf("an executor without LaunchNeeder needs %+v: %v", n, err)
	}
	if validated {
		t.Fatal("executor_needs reached Validate")
	}
}

// TestExecutorProbe: validate's executor_probe kind answers with the
// executor's version probe (extension.VersionProber) and never reaches
// Validate. An executor without the interface answers none (the negative
// control).
func TestExecutorProbe(t *testing.T) {
	validated := false
	ext := &sdk.Extension{Manifest: manifest(),
		Executors: map[string]extension.Executor{"probe": probeExecutor{}, "plain": struct{ extension.Executor }{}},
		Validate: func(context.Context, protocol.ValidateParams) error {
			validated = true
			return errors.New("not for this kind")
		},
	}
	host, _, _ := serve(t, ext)
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	probe := func(typ string) (*protocol.Probe, error) {
		t.Helper()
		var out protocol.ValidateResult
		err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateExecutorProbe, Type: typ, Config: json.RawMessage(`{"a":1}`)}, &out)
		return out.Probe, err
	}
	if p, err := probe("probe"); err != nil || p == nil || !slices.Equal(p.Argv, []string{"tool", "--version", `{"a":1}`}) || !slices.Equal(p.Env, []string{"PATH=/bin"}) {
		t.Fatalf("probe %+v: %v", p, err)
	}
	if p, err := probe("plain"); err != nil || p != nil {
		t.Fatalf("an executor without VersionProber probes %+v: %v", p, err)
	}
	if validated {
		t.Fatal("executor_probe reached Validate")
	}
}

// TestEntrySources: validate's sources kind is answered by the entry type's
// EntrySources from the entry the host sends, and never reaches Validate. A
// type that registers none refuses it, rather than answering as if the entry
// declared nothing.
func TestEntrySources(t *testing.T) {
	ext := &sdk.Extension{Manifest: manifest(),
		Validate: func(context.Context, protocol.ValidateParams) error { return errors.New("not for this kind") },
	}
	ext.EntrySources("chat", func(e protocol.ConfigEntry) ([]protocol.Source, error) {
		if string(e.Config) == `{}` {
			return nil, errors.New("no team")
		}
		return []protocol.Source{{Namespace: "chat/" + e.Name, ScopeID: e.ScopeID}}, nil
	})
	host, _, _ := serve(t, ext)
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	ask := func(typ string, e *protocol.ConfigEntry) ([]protocol.Source, error) {
		var out protocol.ValidateResult
		err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateSources, Type: typ, Entry: e}, &out)
		return out.Sources, err
	}
	got, err := ask("chat", &protocol.ConfigEntry{ScopeID: "s1", Type: "chat", Name: "main", Config: json.RawMessage(`{"team":"T1"}`)})
	if err != nil || len(got) != 1 || got[0] != (protocol.Source{Namespace: "chat/main", ScopeID: "s1"}) {
		t.Fatalf("sources %+v, %v", got, err)
	}
	for name, c := range map[string]struct {
		typ string
		e   *protocol.ConfigEntry
	}{
		"an entry it refuses":      {"chat", &protocol.ConfigEntry{ScopeID: "s1", Type: "chat", Config: json.RawMessage(`{}`)}},
		"no entry":                 {"chat", nil},
		"another type's entry":     {"chat", &protocol.ConfigEntry{ScopeID: "s1", Type: "mail"}},
		"a type that says nothing": {"mail", &protocol.ConfigEntry{ScopeID: "s1", Type: "mail"}},
	} {
		if got, err := ask(c.typ, c.e); protocol.ErrorCode(err) != protocol.CodeInvalid {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}

// A refusal only by rules added later is an answer, with what else the host
// asks of a valid object, since a config applied before them still loads. One
// by any other rule is an error, whatever later rules it breaks as well.
func TestLaterRefusalsAreAnswered(t *testing.T) {
	ext := &sdk.Extension{Manifest: manifest()}
	ext.Validate = func(_ context.Context, p protocol.ValidateParams) error {
		ce := &extension.ConfigError{}
		ce.AddLater("/old", "old_rule", "this was accepted once")
		if strings.Contains(string(p.Config), "bad") {
			ce.Add("/bad", "bad_value", "this never was")
		}
		return ce.Err()
	}
	ext.Bindings = func(protocol.ValidateParams) []string { return []string{"b"} }
	host, _, _ := serve(t, ext)
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	var out protocol.ValidateResult
	if err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateExtension, Type: "acme", Config: json.RawMessage(`{}`)}, &out); err != nil ||
		!slices.Equal(out.LaterRefusals, []protocol.ConfigDiagnostic{{Path: "/old", Code: "old_rule", Message: "this was accepted once"}}) || !slices.Equal(out.Bindings, []string{"b"}) {
		t.Errorf("later rules alone: %+v %v", out, err)
	}
	if err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateExtension, Type: "acme", Config: json.RawMessage(`{"bad":1}`)}, nil); protocol.ErrorCode(err) != protocol.CodeInvalid {
		t.Errorf("another rule as well: %v", err)
	}
}
