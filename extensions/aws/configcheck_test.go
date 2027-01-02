package aws

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/protocol"
)

func TestConfigCheck(t *testing.T) {
	entry := func(inherited bool) []protocol.CheckEntry {
		return []protocol.CheckEntry{{Name: "cloud", Type: Name, Connection: "aws", Inherited: inherited,
			Config: json.RawMessage(`{"accounts":["111122223333"],"roles":[{"name":"read","arn":"arn:aws:iam::111122223333:role/agent-read","for_bindings":["helper","job"]}]}`)}}
	}
	ext := Build(Options{})
	declared := false
	for _, c := range ext.Manifest.Provides.Checks {
		declared = declared || c.Name == Name+"-config" && c.Config
	}
	if !declared {
		t.Fatal("config check wouldn't run it")
	}
	for name, c := range map[string]struct {
		scopes []protocol.CheckScope
		want   []string // what each warning holds, in order
	}{
		"each may ask": {scopes: []protocol.CheckScope{{ID: "ops", Entries: entry(false), Bindings: []protocol.CheckBinding{{Name: "helper", Operations: []string{OpCredentials}}, {Name: "job", OfferedOperations: []string{OpCredentials}}}}}},
		"one may not": {scopes: []protocol.CheckScope{{ID: "ops", Entries: entry(false), Bindings: []protocol.CheckBinding{{Name: "helper", Operations: []string{"read_context"}}, {Name: "job", Operations: []string{OpCredentials}}}}},
			want: []string{"scope ops entry cloud: role read is for bindings that aren't granted aws.credentials, so their runs have its profile and every use of it is refused: helper;"}},
		"an inherited entry is reported where it is written": {scopes: []protocol.CheckScope{{ID: "ops", Entries: entry(true), Bindings: []protocol.CheckBinding{{Name: "helper"}, {Name: "job"}}}}},
		"a child grants it": {scopes: []protocol.CheckScope{{ID: "top", Entries: entry(false), Bindings: []protocol.CheckBinding{{Name: "helper"}, {Name: "job", Operations: []string{OpCredentials}}}},
			{ID: "ops", Entries: entry(true), Bindings: []protocol.CheckBinding{{Name: "helper", Operations: []string{OpCredentials}}, {Name: "job", Operations: []string{OpCredentials}}}}}},
	} {
		r, err := ext.CheckRuns[Name+"-config"](context.Background(), nil, protocol.CheckRunParams{Config: protocol.CheckConfig{Scopes: c.scopes}})
		ok := err == nil && len(r.Items) == len(c.want) && r.OK == (len(c.want) == 0) && (r.Status == "warn") == (len(c.want) > 0)
		for i := range c.want {
			ok = ok && strings.Contains(r.Items[i], c.want[i])
		}
		if !ok {
			t.Errorf("%s: %+v, %v; want %q", name, r, err, c.want)
		}
	}
}
