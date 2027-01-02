package linear_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/linear"
	"github.com/open-conduit/open-conduit/extensions/linear/lineartest"
	"github.com/open-conduit/open-conduit/protocol"
)

// warnings are what the config check says of scopes.
func warnings(t *testing.T, scopes ...protocol.CheckScope) []string {
	t.Helper()
	for _, c := range linear.New().Checks() {
		if c.Config {
			return c.Run(context.Background(), protocol.CheckConfig{Scopes: scopes}).Items
		}
	}
	t.Fatal("no config check")
	return nil
}

// said reports whether the warnings are the ones that hold each of want, in
// order, and no other.
func said(got []string, want ...string) bool {
	return slices.EqualFunc(got, want, func(g, w string) bool { return strings.Contains(g, w) })
}

func reads(teams string) []protocol.CheckEntry {
	return []protocol.CheckEntry{{Name: "issues", Type: linear.Type, Config: json.RawMessage(`{"teams":[` + teams + `]}`)}}
}

func takes(match string) []protocol.CheckRoute {
	return []protocol.CheckRoute{{Name: "work", Handler: linear.Type, Binding: "run", Config: json.RawMessage(`{"match":{` + match + `}}`)}}
}

// A route's match takes what Linear's issues have, and no other name.
func TestMatchNamesLinearsAttributes(t *testing.T) {
	for name, ok := range map[string]bool{"labels": true, "status": true, "title": true, "team": true, "cycle": true, "statetype": true,
		"components": false, "issuetype": false, "customfield_10010": false, "teams": false, "assignees": false} {
		err := linear.Kind().ValidateRoute(json.RawMessage(`{"match":{"` + name + `":["x"]}}`))
		if (err == nil) != ok {
			t.Errorf("match on %s: %v", name, err)
		}
		if d := extension.ConfigDiagnostics(err); err != nil && (len(d) != 1 || d[0].Path != "/match/"+name || !strings.Contains(d[0].Message, "labels, status, title, creator, team")) {
			t.Errorf("match on %s is refused with %+v", name, d)
		}
	}
	// What the client gives an issue is all declared.
	f := lineartest.New("k", "ENG")
	defer f.Close()
	f.AddIssue("ENG", 1, "first", "Todo")
	c, _ := newClient(t, f, entry, "k")
	i, err := c.Issue(context.Background(), "ENG-1")
	if err != nil {
		t.Fatal(err)
	}
	for name := range i.Attrs {
		if !slices.Contains(linear.Kind().Attributes.Own, name) {
			t.Errorf("issues have %s, which no match may name", name)
		}
	}
}

func TestWarnsOfATeamNobodyReads(t *testing.T) {
	eng := protocol.CheckScope{ID: "eng", Entries: reads(`"ENG"`), Routes: takes(`"team":["ENG","OPS"]`)}
	if got := warnings(t, eng); !said(got, "scope eng route work: match has the team OPS, and no linear entry here reads the issues of one with that key (they read ENG)") {
		t.Errorf("warned %q", got)
	}
	// A name, which the config can't tell, another attribute and a team an
	// entry has are all right, and so is the route of a scope above the one
	// that reads the team.
	eng.Routes = takes(`"team":["eng","ENG","Platform team"],"project":["OPS"],"labels":["OPS"]`)
	inherited := takes(`"team":["OPS"]`)
	inherited[0].Inherited = true
	org := protocol.CheckScope{ID: "org", Entries: reads(`"ENG"`), Routes: takes(`"team":["OPS"]`)}
	if got := warnings(t, eng, org, protocol.CheckScope{ID: "ops", Entries: reads(`"OPS"`), Routes: inherited}); len(got) != 0 {
		t.Errorf("warned %q", got)
	}
	// An inherited route is the scope's it is from to answer for.
	if got := warnings(t, protocol.CheckScope{ID: "ops", Entries: reads(`"ENG"`), Routes: inherited}); len(got) != 0 {
		t.Errorf("warned of an inherited route: %q", got)
	}
}

// An entry does something when a route takes its issues, or an agent may read
// and open them. A route does when its scope, or one that has it from there, has
// an entry.
func TestWarnsOfAnEntryOrARouteAlone(t *testing.T) {
	scope := func(id string, entries []protocol.CheckEntry, routes ...protocol.CheckRoute) protocol.CheckScope {
		return protocol.CheckScope{ID: id, Entries: entries, Routes: routes}
	}
	granted := func(s protocol.CheckScope, ops ...string) protocol.CheckScope {
		s.Bindings = []protocol.CheckBinding{{Name: "run", Operations: ops}}
		return s
	}
	eng, route, slack := reads(`"ENG"`), takes("")[0], protocol.CheckRoute{Name: "chat", Handler: "slack", Binding: "run"}
	above, from := reads(`"ENG"`), route
	above[0].Inherited, from.Inherited = true, true
	for name, c := range map[string]struct {
		scopes []protocol.CheckScope
		want   []string
	}{
		"both":                                 {[]protocol.CheckScope{scope("eng", eng, route)}, nil},
		"an entry alone":                       {[]protocol.CheckScope{granted(scope("eng", eng, slack), "slack.reply")}, []string{"scope eng entry issues reads issues, no route in the scope has the handler linear"}},
		"an entry a thread's agent files in":   {[]protocol.CheckScope{granted(scope("eng", eng, slack), "linear.issue.create")}, nil},
		"an entry another scope's agent reads": {[]protocol.CheckScope{scope("eng", eng), granted(scope("desk", nil, slack), "linear.issue.list")}, nil},
		"a grant to an agent nothing starts":   {[]protocol.CheckScope{granted(scope("eng", eng), "linear.issue.create")}, []string{"scope eng entry issues"}},
		"a route alone":                        {[]protocol.CheckScope{scope("eng", nil, route)}, []string{"scope eng route work takes Linear issues, and the scope has no linear entry"}},
		"a route for the scopes below":         {[]protocol.CheckScope{scope("org", nil, route), scope("eng", eng, from)}, nil},
		"both from above":                      {[]protocol.CheckScope{scope("a", above), scope("b", nil, from)}, nil},
	} {
		if got := warnings(t, c.scopes...); !said(got, c.want...) {
			t.Errorf("%s: warned %q, want %q", name, got, c.want)
		}
	}
}
