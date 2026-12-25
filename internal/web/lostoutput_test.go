package web

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/client"
)

// #1177: what a run wrote and could not keep is said where a person looks
// for it, whether or not anything else of the run was kept.
func TestConversationSaysWhatWasLost(t *testing.T) {
	s, err := New(newFake(), Options{Addr: addr})
	if err != nil {
		t.Fatal(err)
	}
	r := client.Run{Execution: client.Execution{ID: "r", State: "completed"}, Segments: []client.RunSegment{{OutputError: "the transcript could not be stored: the artifact store failed"}}}
	for _, a := range []activity{{Run: r, Missing: "run has no artifacts", Lost: r.OutputError()}, {Run: r, Conv: &conversation{}, Lost: r.OutputError()}} {
		var b strings.Builder
		if err := s.template("view", httptest.NewRequest("GET", "/", nil)).ExecuteTemplate(&b, "conversation", a); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(b.String(), "not kept: the transcript could not be stored: the artifact store failed.") {
			t.Errorf("the page doesn't say what was lost:\n%s", b.String())
		}
	}
}

// #1496: a transcript in a form that isn't read as activity is pointed to,
// not said to be nothing.
func TestActivityPointsToATranscriptItCannotRead(t *testing.T) {
	s, err := New(newFake(), Options{Addr: addr})
	if err != nil {
		t.Fatal(err)
	}
	c := parseConversation(`{"role":"assistant","content":"Done."}`, 0, "")
	var b strings.Builder
	a := activity{Run: client.Run{Execution: client.Execution{ID: "r", State: "completed"}}, Conv: &c}
	if err := s.template("view", httptest.NewRequest("GET", "/", nil)).ExecuteTemplate(&b, "conversation", a); err != nil {
		t.Fatal(err)
	}
	if out := b.String(); !strings.Contains(out, `href="/output?run=r&amp;pick=transcript"`) || strings.Contains(out, "recorded no activity") {
		t.Errorf("activity:\n%s", out)
	}
}
