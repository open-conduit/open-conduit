package human

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

func TestCheckWarnsOfAGateWithOperationsAndBindings(t *testing.T) {
	items := func(gates string, inherited bool) []string {
		t.Helper()
		raw := json.RawMessage(`{"gates":[` + gates + `]}`)
		if err := ValidateExtension(raw, nil); err != nil {
			t.Fatal(err)
		}
		checks := New().Checks()
		if len(checks) != 1 || !checks[0].Config {
			t.Fatalf("checks: %+v", checks)
		}
		r := checks[0].Run(context.Background(), protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "eng", Entries: []protocol.CheckEntry{{Name: "decisions", Type: Type, Config: raw, Inherited: inherited}}}}})
		if (r.Status == inproc.CheckWarn) != (len(r.Items) > 0) {
			t.Errorf("status %s with %v", r.Status, r.Items)
		}
		return r.Items
	}
	both := `{"operations":["deploy.*"],"bindings":["newbie","helper"]}`
	got := items(`{"kinds":["github.issue"]},`+both, false)
	if len(got) != 1 || !strings.HasPrefix(got[0], "scope eng entry decisions: gates[1] has operations and bindings") || !strings.Contains(got[0], "Work on newbie, helper before it starts") || !strings.Contains(got[0], "for_bindings") {
		t.Errorf("both: %q", got)
	}
	for name, gate := range map[string]string{
		"operations alone":                `{"operations":["deploy.*"]}`,
		"bindings alone":                  `{"bindings":["newbie"]}`,
		"operations of some bindings":     `{"operations":["deploy.*"],"for_bindings":["newbie"]}`,
		"and the start of their Work too": `{"operations":["deploy.*"],"for_bindings":["newbie"],"bindings":["newbie"]}`,
	} {
		if got := items(gate, false); len(got) != 0 {
			t.Errorf("%s: %q", name, got)
		}
	}
	if got := items(both, true); len(got) != 0 {
		t.Errorf("a scope that takes the entry from its parent repeats the warning: %q", got)
	}
}
