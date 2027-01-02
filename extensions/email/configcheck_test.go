package email

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// checkedScope is a scope named id with an entry for a@x.example changed by
// extra, unless it is "-", a route for each config, and a binding agent with the
// operations.
func checkedScope(t *testing.T, id, extra string, routes []string, operations ...string) protocol.CheckScope {
	t.Helper()
	s := protocol.CheckScope{ID: id, Bindings: []protocol.CheckBinding{{Name: "agent", Operations: operations}, {Name: "other"}}}
	if extra != "-" {
		raw := json.RawMessage(`{"namespace": "email/` + id + `", "scope": "` + id + `", "addresses": ["a@x.example"], "admit": {"authors": ["*"]}` + extra + `}`)
		if err := ValidateExtension(raw, nil); err != nil {
			t.Fatal(err)
		}
		s.Entries = []protocol.CheckEntry{{Name: "mail", Type: Type, Config: raw}}
	}
	for i, cfg := range routes {
		s.Routes = append(s.Routes, protocol.CheckRoute{Name: fmt.Sprintf("r%d", i+1), Handler: Type, Binding: "agent", Config: json.RawMessage(cfg)})
	}
	return s
}

// heir is a scope as a child takes its routes and bindings.
func heir(parent, child protocol.CheckScope) protocol.CheckScope {
	child.Routes, child.Bindings = nil, nil
	for _, r := range parent.Routes {
		r.Inherited = true
		child.Routes = append(child.Routes, r)
	}
	for _, b := range parent.Bindings {
		b.Inherited = true
		child.Bindings = append(child.Bindings, b)
	}
	return child
}

func TestConfigCheckWarnsOfWhatNeverMeets(t *testing.T) {
	t.Parallel()
	type scopes = []protocol.CheckScope
	all, send, read := []string{`{}`}, `, "send": [{"binding": "agent", "to": ["b@y.example"]}]`, `, "read": [{"binding": "agent"}]`
	parent := checkedScope(t, "team", "-", []string{`{"addresses": ["a@x.example"]}`}, OpSend)
	for name, c := range map[string]struct {
		scopes scopes
		want   []string // words of each warning
	}{
		"a plain config":           {scopes{checkedScope(t, "desk", "", all, OpReply)}, nil},
		"everything in use":        {scopes{checkedScope(t, "desk", send+read, []string{`{"addresses": ["A@x.example"]}`}, OpSend, OpList)}, nil},
		"an address nobody has":    {scopes{checkedScope(t, "desk", "", []string{`{"addresses": ["a@x.example", "c@x.example"]}`})}, []string{"scope desk route r1 names addresses that no email entry of the scope has (c@x.example)"}},
		"no entry":                 {scopes{checkedScope(t, "desk", "-", all)}, []string{"route r1 takes email, and the scope has no email entry"}},
		"an email nobody allows":   {scopes{checkedScope(t, "desk", "", all, OpSend)}, []string{"binding agent is granted email.send"}},
		"a send nobody is granted": {scopes{checkedScope(t, "desk", send, all)}, []string{"entry mail: send lets binding agent write"}},
		"a read nobody is granted": {scopes{checkedScope(t, "desk", read, all, OpFile)}, []string{"entry mail: read lets binding agent read"}},
		"an entry no route takes":  {scopes{checkedScope(t, "desk", "", nil)}, []string{"entry mail: no email route"}},
		"one only to send with":    {scopes{checkedScope(t, "desk", send, nil, OpSend)}, nil},
		"one only to read":         {scopes{checkedScope(t, "desk", "", nil, OpList)}, nil},
		"one nobody may read":      {scopes{checkedScope(t, "desk", `, "read": []`, nil, OpList)}, []string{"entry mail: no email route"}},
		"a child with the entry":   {scopes{parent, heir(parent, checkedScope(t, "desk", send, nil))}, nil},
		// The parent's say is made once, where it is written.
		"a child without it": {scopes{parent, heir(parent, checkedScope(t, "desk", "-", nil))}, []string{"scope team route r1", "scope team binding agent is granted email.send"}},
	} {
		check := New().Checks()[2]
		if !check.Config {
			t.Fatal("the third check isn't the config check")
		}
		got := check.Run(t.Context(), protocol.CheckConfig{Scopes: c.scopes})
		if len(got.Items) != len(c.want) || (got.Status == inproc.CheckWarn) != (len(c.want) > 0) {
			t.Errorf("%s: %s %q, want %q", name, got.Status, got.Items, c.want)
			continue
		}
		for i, want := range c.want {
			if !strings.Contains(got.Items[i], want) {
				t.Errorf("%s: %q, want %q", name, got.Items[i], want)
			}
		}
	}
}
