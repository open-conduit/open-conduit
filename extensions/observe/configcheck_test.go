package observe

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

func TestConfigCheck(t *testing.T) {
	entry := func(inherited bool) []protocol.CheckEntry {
		return []protocol.CheckEntry{{Name: "help", Type: Type, Inherited: inherited, Config: json.RawMessage(`{"sources":[{"name":"slack-help","reporters":["watcher","script"]}]}`)}}
	}
	route := func(source string, inherited bool) []protocol.CheckRoute {
		return []protocol.CheckRoute{{Name: "threads", Handler: Type, Binding: "b", Inherited: inherited, Config: json.RawMessage(`{"source":"` + source + `"}`)}}
	}
	may := []protocol.CheckBinding{{Name: "watcher", Operations: []string{OpRecord}}, {Name: "script", OfferedOperations: []string{OpRecord}}}
	for name, c := range map[string]struct {
		scopes []protocol.CheckScope
		want   []string // what each warning holds, in order
	}{
		"all three meet": {scopes: []protocol.CheckScope{{ID: "help", Entries: entry(false), Routes: route("slack-help", false), Bindings: may}}},
		"a source misspelt": {scopes: []protocol.CheckScope{{ID: "help", Entries: entry(false), Routes: route("slack-hlep", false), Bindings: may}},
			want: []string{"scope help route threads takes the source slack-hlep, which no observe entry of the scope has", "scope help entry help: no observe route of the scope takes the source slack-help"}},
		"a route with no entry": {scopes: []protocol.CheckScope{{ID: "help", Routes: route("slack-help", false)}}, want: []string{"route threads takes the source slack-help, which no observe entry"}},
		"a reporter not granted": {scopes: []protocol.CheckScope{{ID: "help", Entries: entry(false), Routes: route("slack-help", false), Bindings: []protocol.CheckBinding{{Name: "watcher", Operations: []string{"read_context"}}, may[1]}}},
			want: []string{"entry help: the source slack-help has reporters that aren't granted observe.record, so they can't record anything: watcher;"}},
		"a parent's are reported there":                               {scopes: []protocol.CheckScope{{ID: "help", Entries: entry(true), Bindings: nil}, {ID: "web", Routes: route("x", true)}}},
		"a parent holds the entry, its child the route and the grant": {scopes: []protocol.CheckScope{{ID: "top", Entries: entry(false)}, {ID: "help", Entries: entry(true), Routes: route("slack-help", false), Bindings: may}}},
		"a parent holds the route, its child the entry":               {scopes: []protocol.CheckScope{{ID: "top", Routes: route("slack-help", false)}, {ID: "help", Entries: entry(false), Routes: route("slack-help", true), Bindings: may}}},
	} {
		checks := New().Checks()
		if len(checks) != 1 || !checks[0].Config {
			t.Fatal("config check wouldn't run it")
		}
		r := checks[0].Run(context.Background(), protocol.CheckConfig{Scopes: c.scopes})
		ok := len(r.Items) == len(c.want) && (r.Status == inproc.CheckWarn) == (len(c.want) > 0)
		for i := range c.want {
			ok = ok && strings.Contains(r.Items[i], c.want[i])
		}
		if !ok {
			t.Errorf("%s: %s %q; want %q", name, r.Status, r.Items, c.want)
		}
	}
}
