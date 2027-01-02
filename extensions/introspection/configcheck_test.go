package introspection

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

func TestConfigCheck(t *testing.T) {
	entry := func(config string, inherited bool) []protocol.CheckEntry {
		return []protocol.CheckEntry{{Name: "introspection", Type: Type, Inherited: inherited, Config: json.RawMessage(config)}}
	}
	route := func(work string, inherited bool) protocol.CheckRoute {
		return protocol.CheckRoute{Name: work, Handler: Type, Binding: "b", Inherited: inherited, Config: json.RawMessage(`{"work":"` + work + `"}`)}
	}
	const both = `{"sweep":{"cron":"41 8 * * *"},"triage":{"cron":"51 8 * * *"}}`
	for name, c := range map[string]struct {
		scopes []protocol.CheckScope
		want   []string // what each warning holds, in order
	}{
		"each run has its route": {scopes: []protocol.CheckScope{{ID: "eng", Entries: entry(both, false), Routes: []protocol.CheckRoute{route("sweep", false), route("triage", false)}}}},
		"reporting alone":        {scopes: []protocol.CheckScope{{ID: "eng", Entries: entry(`{}`, false)}}},
		"a run has none": {scopes: []protocol.CheckScope{{ID: "eng", Entries: entry(both, false), Routes: []protocol.CheckRoute{route("sweep", false), {Name: "m", Handler: "manual"}}}},
			want: []string{`scope eng entry introspection: triage has a schedule, and no introspection route of the scope takes it, so nothing runs when it is due; add a route with the handler introspection and the config {"work": "triage"}`}},
		"a second entry has the run": {scopes: []protocol.CheckScope{{ID: "eng", Entries: append(entry(`{}`, true), protocol.CheckEntry{Name: "daily", Type: Type, Config: json.RawMessage(`{"sweep":{"cron":"41 8 * * *"}}`)})}},
			want: []string{"scope eng entry daily: sweep has a schedule"}},
		"a route with no entry": {scopes: []protocol.CheckScope{{ID: "eng", Routes: []protocol.CheckRoute{route("report", false), route("sweep", false), route("fix", true)}}},
			want: []string{"scope eng route sweep takes introspection's sweep, and the scope has no introspection entry"}},
		"a parent holds the entry and its child the route": {scopes: []protocol.CheckScope{{ID: "top", Entries: entry(both, false)},
			{ID: "eng", Entries: entry(both, true), Routes: []protocol.CheckRoute{route("sweep", false), route("triage", false)}}}},
		"a parent holds the route and its child the entry": {scopes: []protocol.CheckScope{{ID: "top", Routes: []protocol.CheckRoute{route("sweep", false)}},
			{ID: "eng", Entries: entry(`{"sweep":{"cron":"41 8 * * *"}}`, false), Routes: []protocol.CheckRoute{route("sweep", true)}}}},
		"a parent's entry is reported there": {scopes: []protocol.CheckScope{{ID: "eng", Entries: entry(both, true)}}},
	} {
		checks := New().Checks()
		check := checks[len(checks)-1]
		if !check.Config {
			t.Fatal("config check wouldn't run it")
		}
		r := check.Run(context.Background(), protocol.CheckConfig{Scopes: c.scopes})
		ok := len(r.Items) == len(c.want) && (r.Status == inproc.CheckWarn) == (len(c.want) > 0)
		for i := range c.want {
			ok = ok && strings.Contains(r.Items[i], c.want[i])
		}
		if !ok {
			t.Errorf("%s: %s %q; want %q", name, r.Status, r.Items, c.want)
		}
	}
}
