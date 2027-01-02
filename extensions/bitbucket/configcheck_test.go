package bitbucket_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/bitbucket"
	"github.com/open-conduit/open-conduit/protocol"
)

func TestConfigCheck(t *testing.T) {
	const trackless = `{"namespace":"bitbucket/acme/app","scope":"web","repo":"acme/app"}`
	whole := strings.TrimSuffix(trackless, "}") + `,"webhook_secret":"hook","tracker":{"namespace":"jira/acme","keys":["WEB"]}}`
	scope := func(id, config string, handlers ...string) protocol.CheckScope {
		s := protocol.CheckScope{ID: id}
		if config != "" {
			s.Entries = []protocol.CheckEntry{{Name: "code", Type: bitbucket.Type, Config: json.RawMessage(config)}}
		}
		for _, h := range handlers {
			s.Routes = append(s.Routes, protocol.CheckRoute{Name: h + "-news", Handler: h, Binding: "run"})
		}
		return s
	}
	inherits := scope("web", whole, bitbucket.Type)
	inherits.Routes[0].Inherited = true
	inherited := scope("below", trackless, "jira")
	inherited.Entries[0].Inherited = true
	for name, c := range map[string]struct {
		scopes []protocol.CheckScope
		want   []string
	}{
		"all there":           {[]protocol.CheckScope{scope("web", whole, "jira", bitbucket.Type)}, nil},
		"no tracker":          {[]protocol.CheckScope{scope("web", trackless, bitbucket.Type)}, []string{"scope web entry code has no tracker"}},
		"no route":            {[]protocol.CheckScope{scope("web", whole, "jira")}, []string{"scope web entry code reads pull requests, and no route"}},
		"no entry":            {[]protocol.CheckScope{scope("web", "", "jira", bitbucket.Type)}, []string{"scope web route bitbucket-news takes Bitbucket pull requests, and the scope has no bitbucket entry"}},
		"a route from above":  {[]protocol.CheckScope{scope("org", "", bitbucket.Type), inherits}, nil},
		"an entry from above": {[]protocol.CheckScope{inherited}, nil},
	} {
		var got []string
		for _, check := range bitbucket.New().Checks() {
			if check.Config {
				got = check.Run(context.Background(), protocol.CheckConfig{Scopes: c.scopes}).Items
			}
		}
		if !slices.EqualFunc(got, c.want, strings.HasPrefix) {
			t.Errorf("%s: warned %q, want %q", name, got, c.want)
		}
	}
}

// A bitbucket route has no settings, so one given is a mistake.
func TestARouteTakesNoConfig(t *testing.T) {
	for _, config := range []string{"", "null", "{}"} {
		if err := bitbucket.ValidateRoute(json.RawMessage(config)); err != nil {
			t.Errorf("%q refused: %v", config, err)
		}
	}
	if d := extension.ConfigDiagnostics(bitbucket.ValidateRoute(json.RawMessage(`{"match":{}}`))); len(d) != 1 || d[0].Path != "/match" || d[0].Code != "unknown_field" {
		t.Errorf("a match is refused with %+v", d)
	}
	for _, c := range bitbucket.New().Types() {
		if c.Kind == protocol.ValidateRoute && c.Type == bitbucket.Type && c.Validate(json.RawMessage(`{"match":{}}`), nil) != nil {
			return
		}
	}
	t.Error("the host isn't given the route's rules")
}
