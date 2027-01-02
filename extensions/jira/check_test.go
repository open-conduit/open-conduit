package jira_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/jira"
	"github.com/open-conduit/open-conduit/protocol"
)

// A route's match takes what Jira's issues have and the fields an entry can
// add, and no other name.
func TestMatchNamesJirasAttributes(t *testing.T) {
	for name, ok := range map[string]bool{"labels": true, "components": true, "issuetype": true, "fixversions": true, "customfield_10010": true, "duedate": true,
		"team": false, "cycle": false, "component": false, "customfield": false} {
		err := jira.Kind().ValidateRoute(json.RawMessage(`{"match":{"` + name + `":["x"]}}`))
		if (err == nil) != ok || err != nil && !strings.Contains(err.Error(), "and the fields the entry's fields lists") {
			t.Errorf("match on %s: %v", name, err)
		}
	}
}

// A field no entry lists is one its issues are never read with, so the route
// is warned about, and its samples aren't claimed.
func TestAMatchNeedsItsFieldRead(t *testing.T) {
	for entry, want := range map[string]string{
		`"fields":["customfield_10020"]`:                    "match names customfield_10010, which no jira entry here lists in fields",
		`"fields":["customfield_10010"]`:                    "",
		`"fields":["customfield_10010"],"projects":["WEB"]`: "match has the project OPS, and no jira entry here reads the issues of one with that key (they read WEB)",
	} {
		config := json.RawMessage(`{"namespace":"jira/acme","scope":"web",` + entry + `}`)
		match := json.RawMessage(`{"match":{"customfield_10010":["Rocket"],"project":["OPS"]}}`)
		var got string
		for _, c := range jira.New().Checks() {
			if c.Config {
				got = strings.Join(c.Run(context.Background(), protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "web",
					Entries: []protocol.CheckEntry{{Name: "issues", Type: jira.Type, Config: config}},
					Routes:  []protocol.CheckRoute{{Name: "work", Handler: jira.Type, Config: match}}}}}).Items, "\n")
			}
		}
		if !strings.Contains(got, want) || (got == "") != (want == "") {
			t.Errorf("%s: warned %q, want %q", entry, got, want)
		}
		meta, _ := json.Marshal(map[string]any{"extensions": []any{map[string]any{"type": jira.Type, "config": config}}})
		scope, route := domain.Scope{ID: "web", Config: domain.Payload{Data: meta}}, domain.Route{Config: domain.Payload{Data: match}}
		handler := jira.New().Routes()[jira.Type]
		samples := handler.(extension.RouteSampler).Samples(context.Background(), extension.SampleInput{Scope: scope, Route: route})
		d, err := handler.Match(context.Background(), extension.RouteInput{Event: domain.AcceptedEvent{Event: samples[0].Event}, Scope: scope, Route: route})
		if err != nil || d.Match != (want == "") {
			t.Errorf("%s: a new issue traces as %+v %v", entry, d, err)
		}
	}
}
