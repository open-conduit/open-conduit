package claudecode_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

const (
	noPlan  = `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed"}}`
	oddPlan = `{"type":"rate_limit_event","rate_limit_info":{"rateLimitType":7,"unifiedWindows":{"seven_day":{"utilization":"lots","resetsAt":"soon"},"five_hour":[1]},"usageScopes":"none"},"written_at":12}`
)

// planTurn is a turn whose claude says line before it ends.
func (h *harness) planTurn(id, line string) extension.RunRequest {
	r, _ := h.request("work/"+id, "exec-"+id, 1, map[string]any{"env": map[string]string{"FAKE_DIR": h.fake, "FAKE_PLAN": line}})
	return r
}

// weekEvent is the event of a turn told that 29% of the week is used.
func weekEvent(resets, written time.Time) string {
	return fmt.Sprintf(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":%[1]d,"rateLimitType":"seven_day","unifiedWindows":{"seven_day":{"utilization":0.29,"resetsAt":%[1]d,"status":"allowed"}}},"written_at":%[2]q}`, resets.Unix(), written.Format(time.RFC3339Nano))
}

// TestSharedPlanConformance: a plan's figures in a turn's output are the
// turn's, and odd ones cost nothing else (#1405).
func TestSharedPlanConformance(t *testing.T) {
	h := newHarness(t)
	h.mode("review")
	used, resets := 29.0, h.clock.Now().Add(20*time.Hour)
	conformance.RunPlanUsage(t, conformance.PlanFixture{Executor: func() extension.Executor { return h.executor() },
		Told: h.planTurn("told", weekEvent(resets, h.clock.Now())), Silent: h.planTurn("silent", noPlan), Odd: h.planTurn("odd", oddPlan),
		Want: []extension.PlanWindow{{ID: "seven_day", Name: "week", UsedPercent: &used, ResetsAt: &resets, Length: 7 * 24 * time.Hour}}})
}

// A turn that fails, at the plan's limit or otherwise, was told of its plan all
// the same.
func TestAFailedTurnSaysHowMuchOfItsPlanIsUsed(t *testing.T) {
	for _, mode := range []string{"limit", "ratelimit", "error"} {
		h := newHarness(t)
		h.mode(mode)
		written := h.clock.Now().Add(-time.Minute)
		result := h.run(h.executor(), h.planTurn("failed", weekEvent(h.clock.Now().Add(time.Hour), written)))
		if p := result.Plan; result.Outcome.Kind != domain.OutcomeFailed || p == nil || !p.ReadAt.Equal(written) || len(p.Windows) != 1 || *p.Windows[0].UsedPercent != 29 {
			t.Errorf("%s: %s with the reading %+v", mode, result.Outcome.Kind, p)
		}
	}
}
