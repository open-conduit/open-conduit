package mcpext

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/open-conduit/open-conduit/extensions/mcp"
	"github.com/open-conduit/open-conduit/protocol"
)

// The manifest is valid, declares both entry types' operations, and
// requires a sandbox for the stdio type only.
func TestManifest(t *testing.T) {
	m := Manifest()
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{mcp.StdioType: protocol.EntrySandboxRequired, mcp.HTTPType: ""}
	if len(m.Provides.Extensions) != len(want) {
		t.Fatalf("extensions = %+v", m.Provides.Extensions)
	}
	for _, x := range m.Provides.Extensions {
		if sb, ok := want[x.Type]; !ok || !x.Operations || x.Sandbox != sb || !x.Ingress || x.IngressScope != protocol.IngressScopeInEffect {
			t.Errorf("extension type %+v", x)
		}
	}
	if !m.Provides.Webhooks || len(m.Provides.Families) != 6 {
		t.Fatalf("webhooks %v, families %+v", m.Provides.Webhooks, m.Provides.Families)
	}
	for _, f := range m.Provides.Families {
		if f.ReDerivable || f.Loss == "" {
			t.Errorf("family %+v", f)
		}
	}
}

// The fixture's delivery is one the bridge's ingress accepts.
func TestFixture(t *testing.T) {
	f, err := NewFixture()
	if err != nil || f.Ingress == nil || len(f.Entries) != 1 {
		t.Fatalf("fixture = %+v, %v", f, err)
	}
	if _, err := mcp.Parse(f.Entries[0].Type, f.Entries[0].Config); err != nil {
		t.Fatal(err)
	}
}

// The fixture's route cases are the mcp-event route's own decisions, as
// the conformance runner will check.
func TestFixtureRoutes(t *testing.T) {
	f, err := NewFixture()
	if err != nil || len(f.Routes) != 5 {
		t.Fatalf("routes = %+v, %v", f.Routes, err)
	}
	for i, c := range f.Routes {
		d, err := mcp.Route{}.Match(context.Background(), c.Input.Extension())
		if err != nil {
			t.Fatal(err)
		}
		got, _ := json.Marshal(protocol.FromRouteDecision(d))
		want, _ := json.Marshal(c.Want)
		if string(got) != string(want) {
			t.Errorf("case %d: got %s, want %s", i, got, want)
		}
	}
}

// The drift checks ask the server, so they are declared deep and run under
// doctor --check-secrets; the checks of what was last seen are ordinary.
func TestChecksDeclared(t *testing.T) {
	want := map[string]bool{"mcp-subscriptions": false, "mcp-subscriptions-drift": true, "mcp-tools": false, "mcp-tools-drift": true}
	for _, c := range Manifest().Provides.Checks {
		deep, ok := want[c.Name]
		if !ok {
			continue
		}
		if c.Deep != deep {
			t.Errorf("check %s deep = %v", c.Name, c.Deep)
		}
		delete(want, c.Name)
	}
	if len(want) != 0 {
		t.Fatalf("undeclared checks: %v", want)
	}
}

// The probe is declared as it is served, and takes secrets an operator gives.
func TestProbeDeclared(t *testing.T) {
	ext := Build(mcp.New(mcp.Options{}))
	ps := ext.Manifest.Provides.Probes
	if len(ps) != 1 || ps[0].Name != mcp.ServerProbe || !ps[0].Secrets || len(ps[0].Args) != 7 || len(ext.Probes) != 1 {
		t.Fatalf("probes = %+v", ps)
	}
}
