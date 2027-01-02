package runview

import (
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// A turn is one stretch of an agent working: a run has one for its start and
// one for each time it was resumed after a wait or recovered. Every view counts
// them here, so that Work has had as many turns wherever it is looked at.

// TurnCount is how many turns r has had, the ones its history no longer keeps
// included. A run that has yet to start, or is from before segments were
// recorded, is one.
func TurnCount(r client.Run) int { return max(r.SegmentsDropped+len(r.Segments), 1) }

// LatestTurns numbers the latest turn of each of a Work's runs among all the
// Work has had, from 1. The runs are in the order of their attempts; one that
// is missing between them counts as one turn, the fewest it can have had.
func LatestTurns(runs []client.Run) []int {
	out := make([]int, len(runs))
	n, attempt := 0, 0
	for i, r := range runs {
		n += max(int(r.Attempt)-attempt-1, 0) + TurnCount(r)
		out[i], attempt = n, int(r.Attempt)
	}
	return out
}

// The states of an earlier turn of a run: it ended for the Work to wait, or the
// daemon lost it and the next one carried on.
const (
	TurnWaited = "waited"
	TurnLost   = "lost"
)

// Turns are the turns r's history keeps, oldest first, each as a run Row can
// show: with its own times, trigger, state and artifacts. The last has the
// run's own state and outcome.
func Turns(r client.Run) []client.Run {
	if len(r.Segments) == 0 {
		return []client.Run{r}
	}
	out := make([]client.Run, len(r.Segments))
	for i, g := range r.Segments {
		t := r
		t.StartedAt, t.FinishedAt, t.DurationMS = g.StartedAt, g.EndedAt, 0
		start, err := time.Parse(time.RFC3339Nano, g.StartedAt)
		if end, endErr := time.Parse(time.RFC3339Nano, g.EndedAt); err == nil && endErr == nil {
			t.DurationMS = max(end.Sub(start).Milliseconds(), 0)
		}
		if i < len(r.Segments)-1 {
			t.State = TurnLost
			if g.Parked {
				t.State = TurnWaited
			}
			t.Outcome, t.WaitID, t.LaunchState, t.Interrupt, t.InterruptEventID = nil, "", "", nil, ""
			t.Artifacts = g.Artifacts
			// The run knows the type of the events behind its first and latest
			// turns; of one between them it has only the event's ID.
			t.CurrentTrigger = nil
			if i > 0 || r.SegmentsDropped > 0 {
				if c := r.CurrentTrigger; c != nil && c.ID == g.WakeEventID {
					t.Trigger = c
				} else if r.Trigger == nil || r.Trigger.ID != g.WakeEventID {
					t.Trigger, t.TriggerID = nil, g.WakeEventID
				}
			}
		}
		out[i] = t
	}
	return out
}
