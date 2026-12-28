package protocol_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// A package describes its own config types' fields (#494): the manifest
// accepts well-formed field declarations on every kind of type, and refuses
// malformed ones, each for its own reason.
func TestFieldDeclarations(t *testing.T) {
	ok := []protocol.FieldDecl{
		{Name: "service", Help: "the service's name", Required: true},
		{Name: "mode", Default: "fast", Options: []string{"fast", "slow"}},
		{Name: "watch", Default: "true"},
	}
	secret := protocol.FieldDecl{Name: "token", Help: "an API token", Secret: true}
	m := func(conn, entry, route, exec, res []protocol.FieldDecl) protocol.Manifest {
		return protocol.Manifest{Protocol: []int{1}, Name: "acme", Version: "1", Command: []string{"./acme"}, Provides: protocol.Provides{
			Connections: []protocol.TypeDecl{{Type: "acme", Fields: conn}},
			Extensions:  []protocol.ExtensionDecl{{Type: "acme", Fields: entry}},
			Routes:      []protocol.RouteDecl{{Handler: "acme", Fields: route}},
			Executors:   []protocol.ExecutorDecl{{Name: "acme", Capabilities: protocol.Capabilities{Toolbelt: "cli"}, Fields: exec}},
			Resources:   []protocol.ResourceDecl{{Type: "acme", Modes: []string{"shared"}, Fields: res}},
		}}
	}
	// A connection's secret_refs key may share a config field's name.
	named := []protocol.FieldDecl{{Name: "plugin_dir", Playbooks: true}}
	if err := m(nil, nil, nil, named, nil).Validate(); err != nil {
		t.Errorf("an executor's playbooks field: %v", err)
	}
	if err := m(nil, named, nil, nil, nil).Validate(); err == nil || !strings.Contains(err.Error(), "only an executor") {
		t.Errorf("another type's playbooks field: %v, want refused", err)
	}
	verbatim := []protocol.FieldDecl{{Name: "schema", Verbatim: true}}
	if err := m(nil, verbatim, nil, nil, nil).Validate(); err != nil {
		t.Errorf("an extension type's verbatim field: %v", err)
	}
	if err := m(nil, nil, verbatim, nil, nil).Validate(); err == nil || !strings.Contains(err.Error(), "only an extension type") {
		t.Errorf("another type's verbatim field: %v, want refused", err)
	}
	conn := append([]protocol.FieldDecl{secret, {Name: "token", Help: "a config field of the same name"}}, ok...)
	if err := m(conn, ok, ok, ok, ok).Validate(); err != nil {
		t.Fatalf("well-formed fields: %v", err)
	}
	bad := map[string]protocol.FieldDecl{
		"must be a distinct field name":           {Name: "has space"},
		"help must be one line":                   {Name: "f", Help: "two\nlines"},
		"without surrounding spaces":              {Name: "f", Help: " padded"},
		"is required, so it has no default":       {Name: "f", Required: true, Default: "x"},
		"options must be distinct":                {Name: "f", Options: []string{"a", "a"}},
		"is not one of its options":               {Name: "f", Default: "c", Options: []string{"a", "b"}},
		"default must be one line":                {Name: "f", Default: "a\nb"},
		"only a connection type's fields are sec": {Name: "f", Secret: true},
	}
	bad["help must be one line"+" (long)"] = protocol.FieldDecl{Name: "f", Help: strings.Repeat("x", protocol.MaxFieldHelp+1)}
	for want, f := range bad {
		want, _, _ = strings.Cut(want, " (")
		fields := []protocol.FieldDecl{f}
		for kind, man := range map[string]protocol.Manifest{
			"entry":    m(nil, fields, nil, nil, nil),
			"route":    m(nil, nil, fields, nil, nil),
			"executor": m(nil, nil, nil, fields, nil),
			"resource": m(nil, nil, nil, nil, fields),
		} {
			err := man.Validate()
			if !errors.Is(err, protocol.ErrManifest) || !strings.Contains(err.Error(), want) {
				t.Errorf("%s field %+v: got %v, want %q", kind, f, err, want)
			}
		}
	}
	// The same name twice in one type is refused, on a connection too.
	dup := []protocol.FieldDecl{{Name: "f"}, {Name: "f"}}
	if err := m(dup, nil, nil, nil, nil).Validate(); err == nil || !strings.Contains(err.Error(), "distinct field name") {
		t.Errorf("duplicate connection field: %v", err)
	}
	if err := m([]protocol.FieldDecl{secret, secret}, nil, nil, nil, nil).Validate(); err == nil || !strings.Contains(err.Error(), "distinct field name") {
		t.Errorf("duplicate secret: %v", err)
	}
	// The manifest file carries them: a manifest with fields parses.
	raw := `{"protocol":[1],"name":"acme","version":"1","command":["./acme"],"provides":{"connections":[{"type":"acme","fields":[{"name":"token","help":"an API token","secret":true}]}]}}`
	parsed, err := protocol.ParseManifest([]byte(raw))
	if err != nil || len(parsed.Provides.Connections[0].Fields) != 1 || !parsed.Provides.Connections[0].Fields[0].Secret {
		t.Fatalf("parse: %+v %v", parsed.Provides.Connections, err)
	}
}

// A field a type's settings also declare states its default once: the
// catalogue takes the setting's (WithSettingDefaults), and a field default
// that disagrees with it is refused, so the operator's two views of the
// field can't drift apart.
func TestFieldDefaultsAgreeWithSettings(t *testing.T) {
	settings := []protocol.SettingDecl{
		{Field: "mode", Type: protocol.SettingString, Default: json.RawMessage(`"shared"`)},
		{Field: "sign", Type: protocol.SettingBoolean, Default: json.RawMessage(`false`)},
	}
	m := func(fields []protocol.FieldDecl) protocol.Manifest {
		return protocol.Manifest{Protocol: []int{1}, Name: "acme", Version: "1", Command: []string{"./acme"}, Provides: protocol.Provides{
			Extensions: []protocol.ExtensionDecl{{Type: "acme", Settings: settings, Fields: fields}},
			Resources:  []protocol.ResourceDecl{{Type: "acme", Modes: []string{"shared"}, Settings: settings, Fields: fields}},
		}}
	}
	if err := m([]protocol.FieldDecl{{Name: "mode", Default: "shared"}, {Name: "sign", Default: "false"}, {Name: "other", Default: "x"}}).Validate(); err != nil {
		t.Fatalf("agreeing defaults: %v", err)
	}
	err := m([]protocol.FieldDecl{{Name: "mode", Default: "work"}}).Validate()
	if !errors.Is(err, protocol.ErrManifest) || !strings.Contains(err.Error(), `extension type "acme" field "mode" default "work" is not its setting's "shared"`) ||
		!strings.Contains(err.Error(), `resource provider "acme" field "mode"`) {
		t.Fatalf("disagreeing default: %v", err)
	}
	got := protocol.WithSettingDefaults([]protocol.FieldDecl{{Name: "mode"}, {Name: "sign", Help: "h"}, {Name: "other"}}, settings)
	if got[0].Default != "shared" || got[1].Default != "false" || got[2].Default != "" {
		t.Fatalf("filled defaults: %+v", got)
	}
}

// A setup says what each of its flags does, for `init TYPE --help`, and the
// host lists them as declared. A flag the help couldn't print is refused; a
// setup that declares none is not.
func TestSetupFlagDeclarations(t *testing.T) {
	m := func(flags ...protocol.SetupFlag) protocol.Manifest {
		return protocol.Manifest{Protocol: []int{1}, Name: "acme", Version: "1", Command: []string{"./acme"}, Provides: protocol.Provides{
			Setup: &protocol.SetupDecl{Type: "acme", Summary: "add an acme scope", Usage: "[--region R] [--holds]", Flags: flags, Trial: true}}}
	}
	region, holds := protocol.SetupFlag{Name: "region", Value: "R", Summary: "where it runs"}, protocol.SetupFlag{Name: "holds", Summary: "hold issues"}
	data, err := json.Marshal(m(region, holds))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := protocol.ParseManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	info := parsed.Provides.Setup.Info()
	if want := []extension.SetupFlag{{Name: "region", Value: "R", Summary: "where it runs"}, {Name: "holds", Summary: "hold issues"}}; !reflect.DeepEqual(info.Flags, want) {
		t.Errorf("the host lists %+v, want %+v", info.Flags, want)
	}
	if !info.Trial {
		t.Error("the host doesn't know the setup needs no service")
	}
	if again := protocol.DeclareSetup(info); !reflect.DeepEqual(again, parsed.Provides.Setup) {
		t.Errorf("declared again as %+v, want %+v", again, parsed.Provides.Setup)
	}
	if err := m().Validate(); err != nil {
		t.Errorf("a setup that explains no flags: %v", err)
	}
	for want, f := range map[string]protocol.SetupFlag{
		"without its leading dashes": {Name: "--region", Summary: "where it runs"},
		"needs a summary":            {Name: "region"},
		"must each be one line":      {Name: "region", Value: "R\x1b[2J", Summary: "where it runs"},
		"duplicate setup flag":       holds,
	} {
		if err := m(holds, f).Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: %v, want %q", f, err, want)
		}
	}
}
