package mcpext

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extensions/mcp"
	"github.com/open-conduit/open-conduit/protocol"
)

func TestConfigCheck(t *testing.T) {
	entry := func(subscriptions string, inherited bool) []protocol.CheckEntry {
		raw := json.RawMessage(`{"url":"https://mcp.example.test/mcp","events":[
			{"name":"email.received","description":"An email came.","input_schema":{"type":"object"},"payload_schema":{"type":"object"}},
			{"name":"email.bounced","description":"An email bounced.","input_schema":{"type":"object"},"payload_schema":{"type":"object"}}],"subscriptions":[` + subscriptions + `]}`)
		if err := mcp.Validate(mcp.HTTPType, raw, nil); err != nil {
			t.Fatal(err)
		}
		return []protocol.CheckEntry{{Name: "mail", Type: mcp.HTTPType, Inherited: inherited, Config: raw}}
	}
	route := func(config string, inherited bool) []protocol.CheckRoute {
		return []protocol.CheckRoute{{Name: "mail", Handler: mcp.RouteHandler, Binding: "b", Inherited: inherited, Config: json.RawMessage(config)}}
	}
	const received, both = `{"event":"email.received"}`, `{"event":"email.received"},{"event":"email.bounced"}`
	for name, c := range map[string]struct {
		scopes []protocol.CheckScope
		want   []string // what each warning holds, in order
	}{
		"a route that takes them all":            {scopes: []protocol.CheckScope{{ID: "ops", Entries: entry(both, false), Routes: route(`{}`, false)}}},
		"a route that names them":                {scopes: []protocol.CheckScope{{ID: "ops", Entries: entry(received, false), Routes: route(`{"entries":["mail"],"events":["email.received"]}`, false)}}},
		"events an agent waits on need no route": {scopes: []protocol.CheckScope{{ID: "ops", Entries: entry("", false)}}},
		"a subscription has no route": {scopes: []protocol.CheckScope{{ID: "ops", Entries: entry(both, false), Routes: route(`{"events":["email.received"]}`, false)}},
			want: []string{"scope ops entry mail: no mcp-event route of the scope takes its subscriptions to these events, so each is stored and starts nothing: email.bounced;"}},
		"names there aren't": {scopes: []protocol.CheckScope{{ID: "ops", Entries: entry(received, false), Routes: append(route(`{}`, false), protocol.CheckRoute{Name: "b", Handler: mcp.RouteHandler, Config: json.RawMessage(`{"entries":["mail","mial"],"events":["email.received","email.bounced"]}`)})}},
			want: []string{"scope ops route b names entries that aren't MCP entries of the scope with subscriptions, so it takes nothing from them: mial;", "scope ops route b names events that no entry it takes subscribes to, so it takes nothing for them: email.bounced;"}},
		"a route with no subscription":                     {scopes: []protocol.CheckScope{{ID: "ops", Entries: entry("", false), Routes: route(`{}`, false)}}, want: []string{"scope ops route mail takes the events of standing MCP subscriptions, and no mcp-http or mcp-stdio entry of the scope has any"}},
		"a parent holds the entry and its child the route": {scopes: []protocol.CheckScope{{ID: "top", Entries: entry(received, false)}, {ID: "ops", Entries: entry(received, true), Routes: route(`{"events":["email.received"]}`, false)}}},
		"a parent holds the route and its child the entry": {scopes: []protocol.CheckScope{{ID: "top", Routes: route(`{"entries":["mail"]}`, false)}, {ID: "ops", Entries: entry(received, false), Routes: route(`{"entries":["mail"]}`, true)}}},
		"a parent's are reported there":                    {scopes: []protocol.CheckScope{{ID: "ops", Entries: entry(received, true)}, {ID: "web", Routes: route(`{}`, true)}}},
	} {
		ext := Build(mcp.New(mcp.Options{}))
		if last := ext.Manifest.Provides.Checks[len(ext.Manifest.Provides.Checks)-1]; last.Name != configCheckName || !last.Config {
			t.Fatal("config check wouldn't run it")
		}
		r, err := ext.CheckRuns[configCheckName](context.Background(), nil, protocol.CheckRunParams{Config: protocol.CheckConfig{Scopes: c.scopes}})
		ok := err == nil && len(r.Items) == len(c.want) && r.OK == (len(c.want) == 0)
		for i := range c.want {
			ok = ok && strings.Contains(r.Items[i], c.want[i])
		}
		if !ok {
			t.Errorf("%s: %+v, %v; want %q", name, r, err, c.want)
		}
	}
}
