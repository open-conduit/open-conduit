package integration_test

import (
	"fmt"
	"strings"
	"testing"
)

// routeKeyAnswer is what `route KEY` prints, as the tests read it.
type routeKeyAnswer struct {
	Works []struct {
		ID, State string
	} `json:"works"`
	Events []struct {
		EventID     string `json:"event_id"`
		Disposition string `json:"disposition"`
	} `json:"events"`
	Note string `json:"note"`
}

func (a routeKeyAnswer) works() string {
	ids := []string{}
	for _, w := range a.Works {
		ids = append(ids, w.ID)
	}
	return strings.Join(ids, " ")
}
func (a routeKeyAnswer) events() string {
	ids := []string{}
	for _, e := range a.Events {
		ids = append(ids, e.EventID)
	}
	return strings.Join(ids, " ")
}

// noise accepts n Events and Work of other issues, more than a page.
func (s keySeed) noise(from, n int) {
	s.t.Helper()
	for i := from; i < from+n; i++ {
		id := fmt.Sprintf("noise-%d", i)
		if i%50 == 0 {
			s.work("work-"+id, "test.github", fmt.Sprintf("issue/%d", 1000+i))
		}
	}
	for i := from; i < from+n; i += 50 {
		var ids []string
		for j := i; j < min(i+50, from+n); j++ {
			ids = append(ids, fmt.Sprintf("noise-%d", j))
		}
		s.events("test.github", fmt.Sprintf("issue/%d", 1000+i), "work-"+fmt.Sprintf("noise-%d", i), ids...)
	}
}

// `route KEY` asks the daemon for the key: with far more history on either
// side than it shows, it finds the key's Work and its newest Events, says
// when there are older ones, and says there are none only when there are none
// (#1442).
func TestRouteKeyFindsTheNewestOnABusyDaemon(t *testing.T) {
	h := newManagementHarness(t)
	s := keySeed{t, h}
	s.noise(0, 250)
	s.work("first", "test.github", "issue/12")
	s.events("test.github", "issue/12", "first", "a1", "a2")
	// A PR's news goes to the Work that opened it, under the PR's own key.
	s.events("test.github", "pr/34", "first", "a3")
	s.work("longer", "test.github", "issue/120")
	s.events("test.github", "issue/120", "longer", "b1")
	s.work("second", "test.github", "issue/12/generation/reopen-9")
	s.events("test.github", "issue/12/generation/reopen-9", "second", "a4", "a5")
	s.work("tracker", "test.linear", "issue/ENG-12")
	s.events("test.linear", "issue/ENG-12", "tracker", "c1", "c2")
	s.events("test.github", "issue/77", "", "d1")
	s.work("thread", "test.slack", "channel/C1/thread/1.2")
	s.events("test.slack", "channel/C1/thread/1.2", "thread", "e1")
	s.noise(250, 250)
	s.events("test.github", "issue/12/ack", "", "a6")

	const older = "only the newest 3 Events are shown; raise --limit to see older ones"
	for _, q := range []struct {
		args          []string
		works, events string
		note          string
	}{
		{[]string{"#12"}, "second first", "a6 a5 a4 a3 a2 a1", ""},
		{[]string{"#12", "--limit", "3"}, "second first", "a6 a5 a4", older},
		{[]string{"#12", "--limit", "3", "--scope", "ops"}, "second first", "a6 a5 a4", older},
		{[]string{"#12", "--limit", "6"}, "second first", "a6 a5 a4 a3 a2 a1", ""},
		{[]string{"12"}, "second first", "a6 a5 a4 a3 a2 a1", ""},
		{[]string{"issue/12", "--scope", "ops"}, "second first", "a6 a5 a4 a3 a2 a1", ""},
		{[]string{"issue/12/generation/reopen-9"}, "second", "a5 a4", ""},
		{[]string{"pr/34"}, "", "a3", ""},
		{[]string{"ENG-12"}, "tracker", "c2 c1", ""},
		{[]string{"eng-12"}, "tracker", "c2 c1", ""},
		{[]string{"issue/ENG-12"}, "tracker", "c2 c1", ""},
		{[]string{"channel/C1/thread/1.2"}, "thread", "e1", ""},
		{[]string{"#77"}, "", "d1", ""},
		{[]string{"#1"}, "", "", "no Work or Event carries that key"},
		{[]string{"ENG-404"}, "", "", "no Work or Event carries that key"},
		{[]string{"ENG-404", "--limit", "1"}, "", "", "no Work or Event carries that key"},
		{[]string{"#12", "--scope", "elsewhere"}, "", "", "no Work or Event in scope elsewhere carries that key"},
	} {
		var got routeKeyAnswer
		h.mustCLI(&got, append([]string{"route"}, q.args...)...)
		if got.works() != q.works || got.events() != q.events || got.Note != q.note {
			t.Errorf("route %v:\n got Work %q, Events %q, note %q\nwant Work %q, Events %q, note %q", q.args, got.works(), got.events(), got.Note, q.works, q.events, q.note)
		}
	}
	// Each Event still says how it was routed.
	var got routeKeyAnswer
	h.mustCLI(&got, "route", "#77")
	if len(got.Events) != 1 || got.Events[0].Disposition != "unmatched" {
		t.Errorf("route #77: %+v", got.Events)
	}
	// More than one page of the key's own Events.
	h.mustCLI(&got, "route", "issue/1000", "--limit", "49")
	if len(got.Events) != 49 || got.Events[0].EventID != "noise-49" || got.Events[48].EventID != "noise-1" || got.Note == "" {
		t.Errorf("route issue/1000: %d Events, note %q", len(got.Events), got.Note)
	}
	// A KEY with a great many Work beneath it shows the newest of them.
	for i := range 51 {
		s.work(fmt.Sprintf("busy-%02d", i), "test.slack", fmt.Sprintf("channel/C2/thread/%d", i))
	}
	h.mustCLI(&got, "route", "channel/C2")
	if len(got.Works) != 50 || got.Works[0].ID != "busy-50" || !strings.Contains(got.Note, "only the newest 50 Work are shown") {
		t.Errorf("route channel/C2: %d Work, note %q", len(got.Works), got.Note)
	}
}
