package extension

import (
	"encoding/json"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

// The item is what the Work's context says, in any schema and beside whatever
// else is there. Nothing is read out of a key: one that looks like another
// extension's later Work is an item of its own unless its context says not.
func TestItemOf(t *testing.T) {
	keys := []domain.CorrelationKey{domain.LineageKey("w"), {Source: "desk/eng", ExternalID: "ticket/7/claim/2"}, {Source: "other", ExternalID: "x"}}
	context := func(data string) domain.Payload {
		return domain.Payload{Schema: "desk.work.v1", Data: json.RawMessage(data)}
	}
	for name, c := range map[string]struct {
		work domain.Work
		want string
	}{
		"named":               {domain.Work{CorrelationKeys: keys, Context: ItemContext("desk.work.v1", "ticket/7")}, "ticket/7"},
		"named beside others": {domain.Work{CorrelationKeys: keys, Context: context(`{"model":"small","item":"ticket/7"}`)}, "ticket/7"},
		"no context":          {domain.Work{CorrelationKeys: keys}, "ticket/7/claim/2"},
		"another context":     {domain.Work{CorrelationKeys: keys, Context: context(`{"model":"small"}`)}, "ticket/7/claim/2"},
		"blank":               {domain.Work{CorrelationKeys: keys, Context: context(`{"item":" "}`)}, "ticket/7/claim/2"},
		"not a name":          {domain.Work{CorrelationKeys: keys, Context: context(`{"item":7}`)}, "ticket/7/claim/2"},
		"not an object":       {domain.Work{CorrelationKeys: keys, Context: context(`["item"]`)}, "ticket/7/claim/2"},
		"no key":              {domain.Work{ID: "w"}, ""},
	} {
		if got := ItemOf(c.work); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
