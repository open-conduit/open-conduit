package modelprovider

import (
	"testing"

	"github.com/open-conduit/open-conduit/domain"
)

// Every Work on an item has the item's branch: a reopened issue's, and those a
// claim by hand starts after another. Work on anything else keeps its own.
func TestByItemKeysWorkByWhatItIsOn(t *testing.T) {
	for id, want := range map[string]string{
		"issue/ENG-1":                             "issue/ENG-1",
		"issue/ENG-1/claim/2":                     "issue/ENG-1",
		"issue/ENG-1/generation/reopen-9":         "issue/ENG-1",
		"issue/ENG-1/generation/reopen-9/claim/3": "issue/ENG-1",
		"issue/12/generation/reopen-9":            "issue/12",
		"job/nightly/2026-10-01":                  "job/nightly/2026-10-01",
		"thread/claim/2/x":                        "thread/claim/2/x",
	} {
		w := domain.Work{ID: "w", CorrelationKeys: []domain.CorrelationKey{domain.LineageKey("w/claim/2"), {Source: "linear/eng", ExternalID: id}, {Source: "other", ExternalID: "x/claim/2"}}}
		got := ByItem(w)
		if k, _ := domain.SubjectKey(got.CorrelationKeys); k.ExternalID != want || k.Source != "linear/eng" {
			t.Errorf("%s is on %+v, want %s", id, k, want)
		}
		if got.CorrelationKeys[0] != w.CorrelationKeys[0] || got.CorrelationKeys[2] != w.CorrelationKeys[2] || w.CorrelationKeys[1].ExternalID != id {
			t.Errorf("%s: other keys changed: %+v of %+v", id, got.CorrelationKeys, w.CorrelationKeys)
		}
	}
	if got := ByItem(domain.Work{ID: "w"}); len(got.CorrelationKeys) != 0 {
		t.Errorf("keyless Work got %+v", got.CorrelationKeys)
	}
}
