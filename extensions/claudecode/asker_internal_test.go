package claudecode

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// A turn of Work a person started by hand must give a result, described as
// what they read (#1766). Any other turn's schema is the one it always was, so
// Work that answers on an issue or in a thread isn't asked for its reply again.
func TestStatusSchemaAsksForThePersonsAnswer(t *testing.T) {
	before, _ := json.Marshal(StatusSchema)
	person := statusSchema(modelprovider.AskedByPerson)
	result := person["properties"].(map[string]any)["result"].(map[string]any)
	if !slices.Contains(person["required"].([]string), "result") || result["description"] != modelprovider.PersonResult {
		t.Errorf("a person's turn isn't asked for their answer: %v", person)
	}
	for name := range StatusSchema["properties"].(map[string]any) {
		if person["properties"].(map[string]any)[name] == nil {
			t.Errorf("a person's turn has no %s", name)
		}
	}
	for _, asker := range []modelprovider.Asker{modelprovider.AskedByNobody, modelprovider.AskedByAgent} {
		if got := statusSchema(asker); !reflect.DeepEqual(got, StatusSchema) || slices.Contains(got["required"].([]string), "result") {
			t.Errorf("asked by %q: %v", asker, got)
		}
	}
	if after, _ := json.Marshal(StatusSchema); string(after) != string(before) {
		t.Errorf("StatusSchema itself changed:\n%s\nwas\n%s", after, before)
	}
}

// Who asked reaches the outcome: an unstructured turn's text is the result
// when somebody is owed one, and not otherwise.
func TestUnstructuredResultGoesToWhoeverAsked(t *testing.T) {
	for _, asked := range []bool{true, false} {
		var f resultFields
		out, _ := mapOutcome(parsed{OK: true, Asked: asked, Text: " The answer. "}, &f)
		if out.Kind != domain.OutcomeCompleted || (f.Result == "The answer.") != asked {
			t.Errorf("asked %v: %+v, result %q", asked, out, f.Result)
		}
	}
}
