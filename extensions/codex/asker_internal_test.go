package codex

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// A turn somebody asked for has a result to answer them in, which codex, as
// strict output schemas go, must always give (#1766). A route's Work has the
// schema it always had, so it isn't asked for its reply again.
func TestStatusSchemaAsksForTheAnswer(t *testing.T) {
	before, _ := json.Marshal(StatusSchema)
	for _, asker := range []modelprovider.Asker{modelprovider.AskedByPerson, modelprovider.AskedByAgent} {
		schema := statusSchema(asker)
		fields := schema["properties"].(map[string]any)
		required := slices.Sorted(slices.Values(schema["required"].([]string)))
		if fields["result"] == nil || !slices.Equal(required, slices.Sorted(maps.Keys(fields))) {
			t.Errorf("asked by %q: fields %v, required %v", asker, fields, required)
		}
		if got := fields["result"].(map[string]any)["description"] == modelprovider.PersonResult; got != (asker == modelprovider.AskedByPerson) {
			t.Errorf("asked by %q: the result is described as a person's: %v", asker, got)
		}
	}
	if got := statusSchema(modelprovider.AskedByNobody); !reflect.DeepEqual(got, StatusSchema) || got["properties"].(map[string]any)["result"] != nil {
		t.Errorf("a route's turn: %v", got)
	}
	if after, _ := json.Marshal(StatusSchema); string(after) != string(before) {
		t.Errorf("StatusSchema itself changed:\n%s\nwas\n%s", after, before)
	}
}
