package config

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

// TestSandboxWarnings: a provider's words about a policy are prefixed with
// where the policy is, a binding's or an extension entry's; one inherited
// unchanged is reported once, unless the scope it comes from is disabled; and a
// provider that doesn't answer is named, and asked only once.
func TestSandboxWarnings(t *testing.T) {
	asked := 0
	reg := Registry{SandboxWarnings: map[string]func(json.RawMessage) ([]string, error){
		"jail": func(raw json.RawMessage) ([]string, error) {
			if strings.Contains(string(raw), "link") {
				return []string{"write/0 is a link"}, nil
			}
			return nil, nil
		},
		"down": func(json.RawMessage) ([]string, error) { asked++; return nil, errors.New("no answer") },
	}}
	box := func(provider, config string) *Sandbox {
		return &Sandbox{Provider: provider, Config: json.RawMessage(config)}
	}
	linked, fine := box("jail", `{"write":["/link"]}`), box("jail", `{"write":["/real"]}`)
	snap := &Snapshot{Order: []domain.ID{"root", "child", "off", "under"}, Scopes: map[domain.ID]*EffectiveScope{
		"root": {ID: "root", Enabled: true, Bindings: []Binding{
			{Name: "agent", Sandbox: linked},
			{Name: "fine", Sandbox: fine},
			{Name: "plain"},
			{Name: "unknown", Sandbox: box("other", `{}`)},
			{Name: "a", Sandbox: box("down", `{}`)},
			{Name: "b", Sandbox: box("down", `{"x":1}`)},
		}, Extensions: []Extension{{Name: "tools", Sandbox: linked}, {Name: "bare"}}},
		"child": {ID: "child", ParentID: "root", Enabled: true, Bindings: []Binding{{Name: "agent", Sandbox: linked}, {Name: "fine", Sandbox: linked}},
			Extensions: []Extension{{Name: "tools", Sandbox: linked}}},
		"off":   {ID: "off", Bindings: []Binding{{Name: "agent", Sandbox: linked}}},
		"under": {ID: "under", ParentID: "off", Enabled: true, Bindings: []Binding{{Name: "agent", Sandbox: linked}}},
	}}
	got, unasked := SandboxWarnings(snap, reg)
	want := []string{
		"scope root binding agent: its jail sandbox's write/0 is a link",
		"scope root extension tools: its jail sandbox's write/0 is a link",
		"scope child binding fine: its jail sandbox's write/0 is a link",
		"scope under binding agent: its jail sandbox's write/0 is a link",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
	if !slices.Equal(unasked, []string{"down"}) || asked != 1 {
		t.Errorf("unasked %q, asked %d times, want the provider that is down asked once", unasked, asked)
	}
	if w, u := SandboxWarnings(nil, reg); w != nil || u != nil {
		t.Error("no snapshot warned")
	}
}
