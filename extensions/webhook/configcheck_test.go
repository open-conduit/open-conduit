package webhook

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/protocol"
)

func TestConfigCheck(t *testing.T) {
	ops := func(hooks string, routes ...protocol.CheckRoute) protocol.CheckScope {
		return protocol.CheckScope{ID: "ops", Routes: routes, Entries: []protocol.CheckEntry{{Name: "inbox", Type: Name, SecretNames: []string{"hook"}, Config: json.RawMessage(`{"scope":"ops","webhook_secret":"hook","hooks":[` + hooks + `]}`)}}}
	}
	route := func(name, config string) protocol.CheckRoute {
		return protocol.CheckRoute{Name: name, Handler: Name, Binding: "b", Config: json.RawMessage(config)}
	}
	inherited := func(r protocol.CheckRoute) protocol.CheckRoute { r.Inherited = true; return r }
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
		"each hook has its route":     {scopes: []protocol.CheckScope{ops(`{"name":"tickets"},{"name":"deploys"}`, route("a", `{"hooks":["tickets"]}`), route("b", `{"hooks":["deploys"]}`))}},
		"a route that takes them all": {scopes: []protocol.CheckScope{ops(`{"name":"tickets","fan_out":["triage","log"]}`, route("all", `{}`))}},
		"a route for each target":     {scopes: []protocol.CheckScope{ops(`{"name":"tickets","fan_out":["triage","log"]}`, route("a", `{"targets":["triage"]}`), route("b", `{"targets":["log"]}`))}},
		"names there aren't": {scopes: []protocol.CheckScope{ops(`{"name":"tickets","fan_out":["triage"]}`, route("all", `{}`), route("a", `{"hooks":["tickets","tickts"],"targets":["triage","tirage"]}`))},
			want: []string{"scope ops route a names hooks that no webhook entry of the scope has, so it takes nothing for them: tickts;", "scope ops route a names targets that none of its hooks has in fan_out, so it takes nothing for them: tirage;"}},
		"a hook has no route": {scopes: []protocol.CheckScope{ops(`{"name":"tickets"},{"name":"deploys"}`, route("a", `{"hooks":["tickets"]}`))},
			want: []string{"scope ops entry inbox: no webhook route of the scope takes these hooks, so what is sent to them is stored and starts nothing: deploys;"}},
		"a route with targets leaves a hook without any":   {scopes: []protocol.CheckScope{ops(`{"name":"tickets","fan_out":["triage"]},{"name":"deploys"}`, route("a", `{"targets":["triage"]}`))}, want: []string{"starts nothing: deploys;"}},
		"a target has no route":                            {scopes: []protocol.CheckScope{ops(`{"name":"tickets","fan_out":["triage","log"]}`, route("a", `{"targets":["triage"]}`))}, want: []string{"entry inbox: hook tickets has fan_out targets that no webhook route of the scope takes, so a delivery starts nothing for them: log;"}},
		"a route with no entry":                            {scopes: []protocol.CheckScope{{ID: "ops", Routes: []protocol.CheckRoute{route("all", `{}`)}}}, want: []string{"scope ops route all takes webhook deliveries, and the scope has no webhook entry"}},
		"one from the parent is reported there":            {scopes: []protocol.CheckScope{{ID: "ops", Routes: []protocol.CheckRoute{inherited(route("all", `{}`))}}}},
		"a parent holds the route and its child the entry": {scopes: []protocol.CheckScope{{ID: "top", Routes: []protocol.CheckRoute{route("a", `{"hooks":["tickets"]}`)}}, ops(`{"name":"tickets"}`, inherited(route("a", `{"hooks":["tickets"]}`)))}},
		"no listener": {scopes: []protocol.CheckScope{ops(`{"name":"tickets"}`, route("all", `{}`))}, noListener: true, want: []string{"entry inbox: the config sets up no webhook listener, so unless serve is started with --webhook-addr nothing can be sent to its hooks; set settings.webhooks"}},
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
