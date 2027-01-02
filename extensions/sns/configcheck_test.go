package sns

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/protocol"
)

func TestConfigCheck(t *testing.T) {
	entry := []protocol.CheckEntry{{Name: "alarms", Type: Name, SecretNames: []string{"hook"}, Config: json.RawMessage(`{"scope":"ops","webhook_secret":"hook"}`)}}
	route := []protocol.CheckRoute{{Name: "alarms", Handler: Name, Binding: "b", Config: json.RawMessage(`{}`)}}
	inherited := []protocol.CheckRoute{{Name: "alarms", Handler: Name, Binding: "b", Config: json.RawMessage(`{}`), Inherited: true}}
	ext := Build(Options{})
	declared := false
	for _, c := range ext.Manifest.Provides.Checks {
		declared = declared || c.Name == Name+"-config" && c.Config
	}
	if !declared {
		t.Fatal("config check wouldn't run it")
	}
	for name, c := range map[string]struct {
		scopes     []protocol.CheckScope
		noListener bool
		want       []string // what each warning holds, in order
	}{
		"an entry and its route": {scopes: []protocol.CheckScope{{ID: "ops", Entries: entry, Routes: route}}},
		"no route":               {scopes: []protocol.CheckScope{{ID: "ops", Entries: entry, Routes: []protocol.CheckRoute{{Name: "m", Handler: "manual"}}}}, want: []string{"scope ops entry alarms: no sns route of the scope takes what its topics send"}},
		"no entry":               {scopes: []protocol.CheckScope{{ID: "ops", Routes: route}}, want: []string{"scope ops route alarms takes SNS notifications, and the scope has no sns entry"}},
		"a parent holds the route and its child the entry": {scopes: []protocol.CheckScope{{ID: "top", Routes: route}, {ID: "ops", Entries: entry, Routes: inherited}}},
		"a route from the parent is reported there":        {scopes: []protocol.CheckScope{{ID: "ops", Routes: inherited}}},
		"no listener": {scopes: []protocol.CheckScope{{ID: "ops", Entries: entry, Routes: route}}, noListener: true, want: []string{"entry alarms: the config sets up no webhook listener, so unless serve is started with --webhook-addr no topic can send to it; set settings.webhooks"}},
	} {
		r, err := ext.CheckRuns[Name+"-config"](context.Background(), nil, protocol.CheckRunParams{Config: protocol.CheckConfig{Scopes: c.scopes, Webhooks: !c.noListener}})
		ok := err == nil && len(r.Items) == len(c.want) && r.OK == (len(c.want) == 0) && (r.Status == "warn") == (len(c.want) > 0)
		for i := range c.want {
			ok = ok && strings.Contains(r.Items[i], c.want[i])
		}
		if !ok {
			t.Errorf("%s: %+v, %v; want %q", name, r, err, c.want)
		}
	}
}
