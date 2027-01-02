package runview

import (
	"slices"
	"testing"

	"github.com/open-conduit/open-conduit/client"
)

// TestTurns: a run that waited twice and was recovered once is four turns, each
// with its own times, trigger and artifacts, and only the last has its outcome.
func TestTurns(t *testing.T) {
	r := client.Run{Trigger: &client.Trigger{ID: "e1", Type: "core.work.created"}, CurrentTrigger: &client.Trigger{ID: "e3", Type: "core.wait.timeout"}}
	r.State, r.Outcome, r.Artifacts = "completed", &client.Outcome{Kind: "completed"}, []client.Artifact{{ID: "a4"}}
	r.Segments = []client.RunSegment{
		{StartedAt: "2026-12-26T10:00:00Z", EndedAt: "2026-12-26T10:00:05Z", Parked: true, Artifacts: []client.Artifact{{ID: "a1"}}},
		{StartedAt: "2026-12-26T11:00:00Z", EndedAt: "2026-12-26T11:00:07Z", Parked: true, WakeEventID: "e2"},
		{StartedAt: "2026-12-26T12:00:00Z", EndedAt: "2026-12-26T12:00:01Z", WakeEventID: "e3"},
		{StartedAt: "2026-12-26T12:00:01Z", EndedAt: "2026-12-26T12:00:03Z", WakeEventID: "e3", Recovered: true},
	}
	type row struct {
		state, trigger, outcome string
		ms                      int64
		artifacts               int
	}
	var got []row
	for _, x := range Turns(r) {
		got = append(got, row{x.State, TriggerText(x), Outcome(x), x.DurationMS, len(x.Artifacts)})
	}
	want := []row{
		{TurnWaited, "core.work.created", "", 5000, 1},
		{TurnWaited, "e2", "", 7000, 0},
		{TurnLost, "core.wait.timeout", "", 1000, 0},
		{"completed", "core.wait.timeout", "completed", 2000, 1},
	}
	if !slices.Equal(got, want) {
		t.Errorf("turns\n%+v, want\n%+v", got, want)
	}
	if x := Turns(client.Run{}); len(x) != 1 {
		t.Errorf("a run that hasn't started: %+v", x)
	}
}

// TestLatestTurns: the turns a run no longer keeps count, and so does a run
// that isn't listed.
func TestLatestTurns(t *testing.T) {
	run := func(attempt uint32, kept, dropped int) client.Run {
		r := client.Run{Segments: make([]client.RunSegment, kept), SegmentsDropped: dropped}
		r.Attempt = attempt
		return r
	}
	if got := LatestTurns([]client.Run{run(2, 2, 0), run(3, 50, 10), run(4, 0, 0)}); !slices.Equal(got, []int{3, 63, 64}) {
		t.Errorf("got %v", got)
	}
}
