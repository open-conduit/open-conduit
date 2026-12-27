package conformance_test

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
)

// Said fills every kind of field that can hold a word, and Saying finds each,
// so an eraser's test that lists what stays can't miss one.
func TestSaidIsFoundWhereverItIs(t *testing.T) {
	type part struct {
		Text string `json:"text"`
	}
	type record struct {
		Name  string            `json:"name"`
		List  []string          `json:"list"`
		Parts []part            `json:"parts"`
		One   *part             `json:"one"`
		Map   map[string]string `json:"map"`
		Raw   json.RawMessage   `json:"raw"`
		At    time.Time         `json:"at"`
		N     int               `json:"n"`
	}
	r := conformance.Records{}
	if err := r.Keep("fixture", "a", conformance.Said[record]("zanzibar")); err != nil {
		t.Fatal(err)
	}
	if err := r.Keep("fixture", "b", record{Name: "somebody else"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"a: list", "a: map", "a: map.zanzibar", "a: name", "a: one.text", "a: parts.text", "a: raw"}
	if got := r.Saying("zanzibar"); !reflect.DeepEqual(got, want) {
		t.Fatalf("found %q, want %q", got, want)
	}
}
