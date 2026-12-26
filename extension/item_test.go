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

// A Work's context says how to refer to its item, in any schema and beside
// whatever else is there. Half a reference, or one that would break the line it
// is written on, is none.
func TestRefOf(t *testing.T) {
	ref := ItemRef{Key: "ENG-12", Text: "Closes ENG-12"}
	made := RefContext("desk.work.v1", "ticket/12", ref)
	if got := ItemOf(domain.Work{Context: made}); got != "ticket/12" {
		t.Errorf("the item beside a reference: %q", got)
	}
	for data, want := range map[string]bool{
		string(made.Data): true,
		`{"model":"small","ref":{"key":"ENG-12","text":" Closes ENG-12 "}}`: true,
		``:                                 false,
		`{"item":"ticket/12"}`:             false,
		`{"ref":"Closes ENG-12"}`:          false,
		`{"ref":{"key":"ENG-12"}}`:         false,
		`{"ref":{"text":"Closes ENG-12"}}`: false,
		`{"ref":{"key":"ENG-12","text":"Closes\n# ENG-12"}}`:  false,
		`{"ref":{"key":"ENG-12","text":["Closes","ENG-12"]}}`: false,
	} {
		got, ok := RefOf(domain.Work{Context: domain.Payload{Schema: "desk.work.v1", Data: json.RawMessage(data)}})
		if ok != want || ok && got != ref {
			t.Errorf("%s: %+v %v", data, got, ok)
		}
	}
}

// A text that doesn't name the item gets the reference once; one that does is
// left as its writer put it.
func TestItemRefAddTo(t *testing.T) {
	ref := ItemRef{Key: "ENG-12", Text: "Closes ENG-12"}
	for text, want := range map[string]string{
		"":                                    "Closes ENG-12",
		"Pins the header.\n":                  "Pins the header.\n\nCloses ENG-12",
		"Pins the header.\n\nPart of eng-12.": "Pins the header.\n\nPart of eng-12.",
		"(ENG-12)":                            "(ENG-12)",
		"See ENG-123 and XENG-12.":            "See ENG-123 and XENG-12.\n\nCloses ENG-12",
		"After ENG-123, ENG-12.":              "After ENG-123, ENG-12.",
	} {
		if got := ref.AddTo(text); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
		if again := ref.AddTo(want); again != want {
			t.Errorf("%q: written twice: %q", text, again)
		}
	}
}
