package human

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/protocol"
)

// Every readable entry of a scope counts, in config order, and they share one
// action provider, under the first one's name as the host gives it. One that
// can't be read holds nothing and drops nothing else, wherever it comes, and
// the log says which it is.
func TestExtensionConfigureKeepsEveryEntry(t *testing.T) {
	x := New()
	var log bytes.Buffer
	x.host.Log = slog.New(slog.NewTextHandler(&log, nil))
	gates := func(op string) json.RawMessage { return json.RawMessage(`{"gates":[{"operations":["` + op + `"]}]}`) }
	bad := json.RawMessage(`{"unknown":1}`)
	x.Configure(context.Background(), protocol.ConfigureParams{Entries: []protocol.ConfigEntry{
		{ScopeID: "eng", Type: Type, Name: "decisions", Config: gates("x.a")},
		{ScopeID: "eng", Type: Type, Name: "broken", Config: bad},
		{ScopeID: "eng", Type: Type, Name: "team", Config: gates("x.b")},
		{ScopeID: "ops", Type: Type, Name: "broken-first", Config: bad},
		{ScopeID: "ops", Type: Type, Name: "team", Config: gates("x.b")},
		{ScopeID: "none", Type: Type, Name: "broken-only", Config: bad},
		{ScopeID: "web", Type: "other", Name: "x"},
	}})
	holders := func(scope domain.ID, op string) []string {
		var out []string
		for _, h := range x.scopeEntries(scope).holds(op, nil, "", false) {
			out = append(out, h.entry.Name)
		}
		return out
	}
	for _, c := range []struct {
		scope    domain.ID
		op, want string
	}{{"eng", "x.a", "[decisions]"}, {"eng", "x.b", "[team]"}, {"eng", "x.c", "[]"}, {"ops", "x.b", "[team]"}, {"none", "x.b", "[]"}, {"web", "x.a", "[]"}} {
		if got := fmt.Sprint(holders(c.scope, c.op)); got != c.want {
			t.Errorf("%s %s: held by %s, want %s", c.scope, c.op, got, c.want)
		}
	}
	for scope, want := range map[domain.ID]string{"eng": "decisions", "ops": "broken-first"} {
		if a := x.Actions(scope); a[want] == nil || len(a) != 1 {
			t.Errorf("%s: actions %v, want one provider named %s", scope, a, want)
		}
	}
	for _, scope := range []domain.ID{"none", "web"} {
		if a := x.Actions(scope); a != nil {
			t.Errorf("%s: actions %v with no readable human entry", scope, a)
		}
	}
	if e, ok := x.scopeEntries("ops").asks(); !ok || e.Name != "team" {
		t.Errorf("questions go to %+v, want the first readable entry", e)
	}
	for _, name := range []string{"entry=broken ", "entry=broken-first ", "entry=broken-only "} {
		if !strings.Contains(log.String(), name) {
			t.Errorf("the log doesn't name %s:\n%s", name, log.String())
		}
	}
	x.Configure(context.Background(), protocol.ConfigureParams{})
	if len(x.scopeEntries("eng")) != 0 || x.Actions("eng") != nil {
		t.Error("a later generation without the entries removes them")
	}
}
