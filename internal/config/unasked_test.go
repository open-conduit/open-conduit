package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// ownedExecutor is an executor whose owner judges its binding configs.
type ownedExecutor struct {
	interruptExecutor
	err error
}

func (e ownedExecutor) ValidateConfig(json.RawMessage, []string) error { return e.err }
func (e ownedExecutor) FolderConfig(c json.RawMessage, _ string, _ bool) (json.RawMessage, error) {
	return c, e.err
}

// TestUnaskedExtension (#1619): whatever an extension is asked to check, one
// that couldn't be asked refuses it as extension_unavailable, and the error
// names it. The control is the same check refusing: that is the config's fault,
// so its code is the check's own and no extension is named.
func TestUnaskedExtension(t *testing.T) {
	capabilities := domain.Capabilities{Toolbelt: "mcp", Interrupt: true, Workspace: true, Sandbox: true, Container: true}
	sandboxed := example(t, "sandboxed")
	contained := generic(t, sandboxed)
	delete(entry(contained, 0, "bindings", 0), "sandbox")
	entry(contained, 0, "bindings", 0)["container"] = map[string]any{"provider": "docker", "config": map[string]any{"image": "ghcr.io/acme/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "write": []any{"{workspace}"}}}
	granted := generic(t, sandboxed)
	entry(granted, 0, "bindings", 0)["grants"] = []any{map[string]any{"name": "deep", "label": "Deep", "config": map[string]any{"playbook": "deep"}}}
	settings := func(key string, value any) []byte {
		m := generic(t, sandboxed)
		m["settings"] = map[string]any{key: value}
		return encode(t, m)
	}
	object := func(err error) func(json.RawMessage) error {
		return func(json.RawMessage) error { return err }
	}
	for _, tc := range []struct {
		name, path, refused string
		data                []byte
		set                 func(*Registry, error)
	}{
		{"connection", "connections/0/config", "invalid_config", sandboxed, func(r *Registry, err error) { r.Connections["code"] = object(err) }},
		{"entry", "scopes/0/extensions/0/config", "invalid_config", entryConfig(entryScope{id: "eng", ops: []string{"read_context"}, entries: map[string]string{"crm": `{"tools":["lookup","archive"]}`}}), func(r *Registry, err error) {
			mcp := r.Extensions["mcp"]
			mcp.Validate = func(json.RawMessage, []string) error { return err }
			r.Extensions["mcp"] = mcp
		}},
		{"route", "scopes/0/routes/0/config", "invalid_config", sandboxed, func(r *Registry, err error) {
			r.HandlerConfig = map[string]func(json.RawMessage) error{"issue": object(err)}
		}},
		{"binding", "scopes/0/routes/0/binding", "binding_refused", sandboxed, func(r *Registry, err error) {
			r.HandlerBinding = map[string]func(extension.RouteBinding) error{"issue": func(extension.RouteBinding) error { return err }}
		}},
		{"executor", "scopes/0/bindings/0/config", "invalid_config", sandboxed, func(r *Registry, err error) {
			r.Executors["coding_agent"] = ownedExecutor{interruptExecutor{fakeExecutor{capabilities}}, err}
		}},
		{"resource", "scopes/0/bindings/0/resource/config", "invalid_config", sandboxed, func(r *Registry, err error) {
			r.ResourceConfig = map[string]func(json.RawMessage) error{"git": object(err)}
		}},
		{"resource in a sandbox", "scopes/0/bindings/0/resource/config", "sandbox_workspace", sandboxed, func(r *Registry, err error) {
			r.ResourceSandbox = map[string]func(json.RawMessage, string) error{"git": func(json.RawMessage, string) error { return err }}
		}},
		{"sandbox", "scopes/0/bindings/0/sandbox/config", "invalid_config", sandboxed, func(r *Registry, err error) { r.Sandboxes["srt"] = object(err) }},
		{"container", "scopes/0/bindings/0/container/config", "invalid_config", encode(t, contained), func(r *Registry, err error) { r.Containers["docker"] = object(err) }},
		{"tunnel", "settings/webhooks/tunnel/config", "invalid_config", settings("webhooks", map[string]any{"addr": "127.0.0.1:0", "tunnel": map[string]any{"provider": "ngrok", "config": map[string]any{}}}), func(r *Registry, err error) { r.Tunnels["ngrok"] = object(err) }},
		{"backup destination", "settings/backup/destinations/0/config", "invalid_config", settings("backup", map[string]any{"destinations": []any{map[string]any{"name": "offsite", "type": "s3", "config": map[string]any{}}}}), func(r *Registry, err error) {
			r.BackupDestinations = map[string]func(json.RawMessage) error{"s3": object(err)}
		}},
		{"entry sandbox", "scopes/0/extensions/0/sandbox/config", "invalid_config", sandboxConfig(`{"name":"crm","type":"either","config":{},"secret_names":[],"sandbox":{"provider":"srt","config":{}}}`), func(r *Registry, err error) {
			r.Extensions["either"] = ExtensionType{Owner: "bridge", Sandbox: "optional"}
			r.Sandboxes["srt"] = object(err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			validate := func(err error) error {
				reg := entryRegistry()
				reg.Sandboxes = map[string]func(json.RawMessage) error{"srt": nil}
				reg.Containers = map[string]func(json.RawMessage) error{"docker": nil}
				reg.Executors["coding_agent"] = interruptExecutor{fakeExecutor{capabilities}}
				tc.set(&reg, err)
				_, err = Validate(tc.data, reg)
				return err
			}
			if err := validate(nil); err != nil {
				t.Fatalf("control: accepted by its extension: %v", err)
			}
			for _, want := range []struct {
				err     error
				code    string
				unasked []string
			}{
				{errors.New("no"), tc.refused, nil},
				{fmt.Errorf("asking: %w", &UnaskedError{Extension: "acme", Err: errors.New("cause")}), ExtensionUnavailable, []string{"acme"}},
			} {
				err := validate(want.err)
				at := slices.IndexFunc(diagnostics(t, err), func(d Diagnostic) bool { return d.Path == tc.path && d.Code == want.code })
				if ve := err.(*ValidationError); at < 0 || !slices.Equal(ve.Unasked, want.unasked) {
					t.Errorf("%v: unasked %q, diagnostics %+v", want.err, ve.Unasked, ve.Diagnostics)
				} else if want.unasked != nil && ve.Diagnostics[at].Message != (&UnaskedError{Extension: "acme"}).Error() {
					t.Errorf("message %q", ve.Diagnostics[at].Message)
				}
			}
			if tc.refused != "invalid_config" {
				return // the check's one reason, about the object, is its message
			}
			// Whichever kind of extension owns the config, its own diagnostics
			// are shown at their fields and nothing else of its error is
			// (#1797), least of all when it gives none.
			why := Diagnostic{tc.path + "/mode", "unknown_mode", "mode must be a or b"}
			if got := diagnostics(t, validate(errors.Join(errors.New("inner"), extension.Invalid("/mode", why.Code, why.Message)))); !slices.Contains(got, why) || strings.Contains(fmt.Sprint(got), "inner") {
				t.Errorf("the owner's diagnostics: %+v", got)
			}
			if got := diagnostics(t, validate(errors.New("inner"))); strings.Contains(fmt.Sprint(got), "inner") {
				t.Errorf("a plain error's text is shown: %+v", got)
			}
		})
	}

	// A grant's config is judged apart from its binding's own.
	reg := entryRegistry()
	reg.Sandboxes = map[string]func(json.RawMessage) error{"srt": nil}
	reg.Executors["coding_agent"] = grantRefuser{interruptExecutor{fakeExecutor{capabilities}}}
	_, err := Validate(encode(t, granted), reg)
	if ds := diagnostics(t, err); len(ds) != 1 || ds[0].Path != "scopes/0/bindings/0/grants/0/config" || ds[0].Code != ExtensionUnavailable || !slices.Equal(err.(*ValidationError).Unasked, []string{"acme"}) {
		t.Errorf("grant: %+v", err)
	}
}

// grantRefuser can't be asked about a config a grant changed.
type grantRefuser struct{ interruptExecutor }

func (grantRefuser) ValidateConfig(c json.RawMessage, _ []string) error {
	var set struct{ Playbook string }
	if _ = json.Unmarshal(c, &set); set.Playbook == "deep" {
		return &UnaskedError{Extension: "acme"}
	}
	return nil
}

// TestUnaskedExtensionOfAFile: an extension that couldn't be asked is still
// named once a file's includes are composed, whether it was asked to adapt a
// folder's binding or to check it, and each is named once.
func TestUnaskedExtensionOfAFile(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "web")
	writeFragment(t, folder, fragment, 0o644)
	down := func(name string) error { return &UnaskedError{Extension: name} }

	reg := registry()
	reg.Executors["folder_agent"] = ownedExecutor{interruptExecutor{fakeExecutor{domain.Capabilities{Toolbelt: "cli"}}}, down("acme")}
	_, err := ValidateFile(central(folder), reg, Includes{})
	if ds := diagnostics(t, err); len(ds) != 1 || ds[0].Path != "includes/0/scopes/0/bindings/0/config" || ds[0].Code != ExtensionUnavailable || !slices.Equal(err.(*ValidationError).Unasked, []string{"acme"}) {
		t.Errorf("adapting: %+v", err)
	}

	reg = includeRegistry()
	reg.HandlerConfig = map[string]func(json.RawMessage) error{"manual": func(json.RawMessage) error { return down("zeta") }}
	reg.HandlerBinding = map[string]func(extension.RouteBinding) error{"manual": func(extension.RouteBinding) error { return errors.Join(down("acme"), down("zeta")) }}
	_, err = ValidateFile(central(folder), reg, Includes{})
	if ds := diagnostics(t, err); len(ds) != 2 || ds[0].Path != "includes/0/scopes/0/routes/0/binding" || ds[1].Path != "includes/0/scopes/0/routes/0/config" || !slices.Equal(err.(*ValidationError).Unasked, []string{"acme", "zeta"}) {
		t.Errorf("checking: %+v", err)
	}
}

// TestEntrySources: the sources a configuration would declare are its enabled
// scopes' entries', as their extensions say. A type that doesn't say is left
// out, and an extension that can't be asked is said to be, not taken for one
// with no sources.
func TestEntrySources(t *testing.T) {
	reg := entryRegistry()
	s, err := Validate(entryConfig(entryScope{id: "eng", ops: []string{"read_context"}, entries: map[string]string{"crm": crm}}), reg)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.EntrySources(reg); err != nil || len(got) != 0 {
		t.Fatalf("a type that doesn't say: %+v, %v", got, err)
	}
	mcp := reg.Extensions["mcp"]
	mcp.Sources = func(_ *Snapshot, scope domain.ID, x Extension) ([]extension.Source, error) {
		return []extension.Source{{Namespace: "bridge/" + x.Name, ScopeID: scope}}, nil
	}
	reg.Extensions["mcp"] = mcp
	if got, err := s.EntrySources(reg); err != nil || !slices.Equal(got, []extension.Source{{Namespace: "bridge/crm", ScopeID: "eng"}}) {
		t.Fatalf("sources %+v, %v", got, err)
	}
	s.Scopes["eng"].Enabled = false
	if got, err := s.EntrySources(reg); err != nil || len(got) != 0 {
		t.Fatalf("a disabled scope's entries: %+v, %v", got, err)
	}
	s.Scopes["eng"].Enabled = true
	mcp.Sources = func(*Snapshot, domain.ID, Extension) ([]extension.Source, error) {
		return nil, &UnaskedError{Extension: "acme"}
	}
	reg.Extensions["mcp"] = mcp
	_, err = s.EntrySources(reg)
	if ds := diagnostics(t, err); len(ds) != 1 || ds[0].Code != ExtensionUnavailable || !slices.Equal(err.(*ValidationError).Unasked, []string{"acme"}) {
		t.Fatalf("an extension that can't be asked: %+v", err)
	}
}
