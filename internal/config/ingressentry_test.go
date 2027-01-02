package config

import (
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

// An entry that brings events in stays with the scope that declares it: a child
// is valid without disabling it, and can still disable it or put its own in its
// place. Its scope may be left out, and is stored either way.
func TestIngressEntryStaysWithItsScope(t *testing.T) {
	const top = `{"id":"top","name":"Top","authorization":{"connections":[],"operations":[],"read_scopes":[]},
		"extensions":[{"name":"chat","type":"chat_ingress","config":{}},{"name":"jobs","type":"schedule","config":{}}]}`
	names := func(s *Snapshot, id string) string {
		var out []string
		for _, x := range s.Scopes[domain.ID(id)].Extensions {
			out = append(out, x.Name+string(x.Config))
		}
		return strings.Join(out, " ")
	}
	for name, c := range map[string]struct{ child, want string }{
		"plain":    {``, `jobs{}`},
		"disabled": {`,"extensions":[{"name":"chat","disabled":true}]`, `jobs{}`},
		"its own":  {`,"extensions":[{"name":"chat","type":"chat_ingress","config":{"scope":"under"}}]`, `chat{"scope":"under"} jobs{}`},
	} {
		s, err := Validate([]byte(`{"version":1,"settings":{},"connections":[],"scopes":[`+top+`,{"id":"under","name":"Under","parent":"top"`+c.child+`},{"id":"deep","name":"Deep","parent":"under"}]}`), registry())
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := names(s, "under"); got != c.want {
			t.Errorf("%s: the child's entries are %s, want %s", name, got, c.want)
		}
		if got := names(s, "deep"); got != `jobs{}` {
			t.Errorf("%s: the grandchild's entries are %s", name, got)
		}
		if got := names(s, "top"); got != `chat{"scope":"top"} jobs{}` || !strings.Contains(string(s.Normalized), `"scope":"top"`) {
			t.Errorf("%s: the scope's entries are %s, stored as %s", name, got, s.Normalized)
		}
	}
	// Another scope's ID is still refused, in the scope that writes it.
	_, err := Validate([]byte(strings.Replace(`{"version":1,"settings":{},"connections":[],"scopes":[`+top+`]}`, `"config":{}},{"name":"jobs"`, `"config":{"scope":"other"}},{"name":"jobs"`, 1)), registry())
	if err == nil || !strings.Contains(err.Error(), "ingress_target_mismatch") {
		t.Errorf("another scope's ID: %v", err)
	}
}
