package management

import (
	"fmt"
	"testing"
)

// An answer about a Work with many turns is cut to what a client shows: the
// earliest go first, and are counted.
func TestUsageWorkAnswerFits(t *testing.T) {
	turns := func(n int) (out []usageTurn) {
		for i := range n {
			out = append(out, usageTurn{Turn: i + 1, StartedAt: "2026-12-25T01:13:24Z", EndedAt: "2026-12-25T01:13:43Z", WokenBy: "github.comment.agent",
				Attribution: map[string]string{"model": "opus", "billing": "plan"}, Amounts: map[string]float64{"usd": 0.25, "tokens": 609054, "input_tokens": 607842, "output_tokens": 1212, "cached_tokens": 592739}})
		}
		return out
	}
	for _, c := range []struct {
		name        string
		runs, turns int
		cut         bool
	}{{"a few runs", 3, 2, false}, {"many runs", 40, 2, true}, {"one long run", 1, 200, true}} {
		a := UsageWorkAnswer{WorkID: "work", RunsLeftOut: 2}
		for i := range c.runs {
			a.Runs = append(a.Runs, usageWorkRun{RunID: fmt.Sprintf("work/attempt/%d", i+1), Attempt: uint32(i + 1), Uses: []usageUse{}, Turns: turns(c.turns)})
		}
		a.fit()
		last := a.Runs[len(a.Runs)-1]
		if shownSize(a) > maxUsageAnswer || len(a.Runs)+a.RunsLeftOut != c.runs+2 || len(last.Turns)+last.TurnsLeftOut != c.turns || int(last.Attempt) != c.runs || last.Turns[len(last.Turns)-1].Turn != c.turns {
			t.Errorf("%s: %d bytes, %d runs with %d left out, the last with %d turns and %d left out", c.name, shownSize(a), len(a.Runs), a.RunsLeftOut, len(last.Turns), last.TurnsLeftOut)
		}
		if cut := a.RunsLeftOut > 2 || last.TurnsLeftOut > 0; cut != c.cut {
			t.Errorf("%s: cut %v, want %v", c.name, cut, c.cut)
		}
	}
}
