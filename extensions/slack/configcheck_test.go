package slack_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/protocol"
)

// checkedScope is a scope named id with an entry for chanA changed by extra,
// unless it is "-", a route to agent for each config, and a binding agent with
// the operations.
func checkedScope(t *testing.T, id, extra string, routes []string, operations ...string) protocol.CheckScope {
	t.Helper()
	s := protocol.CheckScope{ID: id, Bindings: []protocol.CheckBinding{{Name: "agent", Operations: operations}, {Name: "other"}}}
	if extra != "-" {
		raw := json.RawMessage(`{"namespace":"slack/` + id + `","scope":"` + id + `","team":"` + team + `","channels":["` + chanA + `"]` + extra + `}`)
		if err := slack.ValidateExtension(raw, nil); err != nil {
			t.Fatal(err)
		}
		s.Entries = []protocol.CheckEntry{{Name: "desk", Type: slack.Type, Connection: "app-" + id, Config: raw}}
	}
	for i, cfg := range routes {
		if err := slack.ValidateRoute(json.RawMessage(cfg)); err != nil {
			t.Fatal(err)
		}
		s.Routes = append(s.Routes, protocol.CheckRoute{Name: "r" + string(rune('1'+i)), Handler: slack.Type, Binding: "agent", Config: json.RawMessage(cfg)})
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
	type scopes = []protocol.CheckScope
	all := []string{`{}`}
	post := `,"post":[{"binding":"agent","channels":["` + chanA + `"]}]`
	uploads := `,"uploads":{"media_types":["*/*"]}`
	parent := checkedScope(t, "team", "-", []string{`{"channels":["` + chanA + `"]}`}, slack.OpPost, slack.OpUpload)
	onApp := func(s protocol.CheckScope) protocol.CheckScope { s.Entries[0].Connection = "app"; return s }
	for name, c := range map[string]struct {
		scopes scopes
		want   []string // words of each warning
	}{
		"a plain config":               {scopes{checkedScope(t, "eng", "", all, slack.OpReply)}, nil},
		"everything in use":            {scopes{checkedScope(t, "eng", post+uploads+`,"direct_messages":{"anyone":true},"bot_user_id":"`+botUser+`"`, []string{`{"direct_messages":true}`, `{"channels":["` + chanA + `"],"start":"mention"}`}, slack.OpPost, slack.OpUpload)}, nil},
		"a channel nobody watches":     {scopes{checkedScope(t, "eng", "", []string{`{"channels":["` + chanA + `","` + chanB + `"]}`})}, []string{"scope eng route r1 names channels that no slack entry of the scope watches (" + chanB + ")"}},
		"direct messages that are off": {scopes{checkedScope(t, "eng", "", []string{`{"direct_messages":true}`, `{}`})}, []string{"route r1 takes direct messages"}},
		"no entry":                     {scopes{checkedScope(t, "eng", "-", []string{`{"channels":["` + chanB + `"]}`})}, []string{"route r1 takes Slack messages, and the scope has no slack entry"}},
		"a mention nobody can tell":    {scopes{checkedScope(t, "eng", "", []string{`{"start":"mention"}`})}, []string{"entry desk has no bot_user_id"}},
		"a post nobody allows":         {scopes{checkedScope(t, "eng", "", all, slack.OpPost)}, []string{"binding agent is granted slack.post"}},
		"an upload nobody allows":      {scopes{checkedScope(t, "eng", "", all, slack.OpUpload)}, []string{"binding agent is granted slack.upload"}},
		"a post nobody is granted":     {scopes{checkedScope(t, "eng", post, all)}, []string{"entry desk: post lets binding agent post"}},
		"uploads nobody is granted":    {scopes{checkedScope(t, "eng", uploads, all)}, []string{"entry desk: uploads is set"}},
		"an entry no route takes":      {scopes{checkedScope(t, "eng", "", nil)}, []string{"entry desk: no slack route of the scope takes its messages"}},
		"a route for something else":   {scopes{checkedScope(t, "eng", "", []string{`{"direct_messages":true}`})}, []string{"route r1 takes direct messages", "entry desk: no slack route of the scope takes its messages"}},
		"an entry only to post with":   {scopes{checkedScope(t, "eng", post, nil, slack.OpPost)}, nil},
		"one only for requests":        {scopes{checkedScope(t, "eng", `,"request_messages":{"enabled":true}`, nil)}, nil},
		"one connection, two sockets":  {scopes{onApp(checkedScope(t, "eng", "", all)), onApp(checkedScope(t, "ops", "", all))}, []string{"scope ops entry desk uses connection app over Socket Mode, and so does entry desk of scope eng"}},
		"one connection over HTTP":     {scopes{onApp(checkedScope(t, "eng", `,"receiver":"http"`, all)), onApp(checkedScope(t, "ops", "", all))}, nil},
		"a connection each":            {scopes{checkedScope(t, "eng", "", all), checkedScope(t, "ops", "", all)}, nil},
		"a child with the entry":       {scopes{parent, heir(parent, checkedScope(t, "eng", post+uploads, nil))}, nil},
		// The parent's say is made once, where it is written.
		"a child without it": {scopes{parent, heir(parent, checkedScope(t, "eng", "-", nil))}, []string{"scope team route r1", "scope team binding agent is granted slack.post", "scope team binding agent is granted slack.upload"}},
	} {
		check := slack.New().Checks()[2]
		if !check.Config {
			t.Fatal("the third check isn't the config check")
		}
		got := check.Run(context.Background(), protocol.CheckConfig{Scopes: c.scopes})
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
