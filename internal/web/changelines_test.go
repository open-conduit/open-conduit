package web

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
)

// Every value an edit adds or removes is on a line, by its place in words,
// and an edit with none to list still has a line.
func TestChangeLines(t *testing.T) {
	for name, c := range map[string]struct {
		pointer, before, after, want string
	}{
		"value added to a list":    {"/scopes/a/authorization/operations/-", "", `"work.create"`, "scope a › authorization › operations +work.create"},
		"value inserted in a list": {"/scopes/a/authorization/operations/0", "", `"work.create"`, "scope a › authorization › operations +work.create"},
		"list replaced":            {"/scopes/a/authorization/operations", `["x","y"]`, `["y","z"]`, "scope a › authorization › operations +z -x"},
		"scalar replaced":          {"/scopes/a/name", `"A"`, `"B"`, "scope a › name +B -A"},
		"named object appended":    {"/scopes/a/bindings/-", "", `{"name":"agent","executor":"claude-code"}`, "scope a › binding agent › executor +claude-code"},
		"id in the pointer":        {"/scopes/a/bindings/agent/config", `{"model":"opus"}`, `{"model":"opus","tools":["Bash"]}`, "scope a › binding agent › config › tools +Bash"},
		"a scope named settings":   {"/scopes/settings/enabled", `false`, `true`, "scope settings › enabled +true -false"},
		"nested unnamed objects":   {"/settings/budgets", `[]`, `[{"unit":"usd","max":5}]`, "settings › budgets -[]; settings › budgets › 0 › max +5; settings › budgets › 0 › unit +usd"},
		"a restriction removed":    {"/scopes/a/authorization/isolation", `"required"`, "", "scope a › authorization › isolation -required"},
		"whole scope renamed":      {"/scopes/a", `{"id":"a","enabled":true}`, `{"id":"b","enabled":true}`, "scope a › id +b"},
		"empty object":             {"/scopes/a/bindings/x/config", "", `{}`, "scope a › binding x › config +{}"},
		"text that reads as true":  {"/scopes/a/name", "", `"true"`, `scope a › name +"true"`},
		"list reordered":           {"/scopes/a/authorization/operations", `["x","y"]`, `["y","x"]`, "scope a › authorization › operations (same values in another order)"},
		"a value dropped once":     {"/settings/retry_delays_seconds", `[5,5]`, `[5]`, "settings › retry_delays_seconds -5"},
		"redacted both sides":      {"/connections/c/secret_refs/t", `"[redacted]"`, `"[redacted]"`, "connection c › secret_refs › t (set to a value that reads the same here)"},
		"nothing before or after":  {"/scopes/a", "", "", "scope a (removed)"},
	} {
		var got []string
		for _, l := range changeLines([]client.CandidateEdit{{Pointer: c.pointer, Before: json.RawMessage(c.before), After: json.RawMessage(c.after)}}) {
			s := l.Where
			for _, v := range l.Added {
				s += " +" + v
			}
			for _, v := range l.Removed {
				s += " -" + v
			}
			if l.Note != "" {
				s += fmt.Sprintf(" (%s)", l.Note)
			}
			got = append(got, s)
		}
		if g := strings.Join(got, "; "); g != c.want {
			t.Errorf("%s: %q, want %q", name, g, c.want)
		}
	}
}
