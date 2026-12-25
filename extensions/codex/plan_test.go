package codex_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// rollout is a token_count line of codex's session file, as Codex 0.177.1
// writes one.
func rollout(at time.Time, limits string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":1010}},"rate_limits":%s}}`, at.Format("2006-01-02T15:04:05.000Z"), limits)
}

func planLimits(id string, short, long float64, resets time.Time) string {
	return fmt.Sprintf(`{"limit_id":%s,"limit_name":null,"primary":{"used_percent":%v,"window_minutes":300,"resets_at":%[4]d},"secondary":{"used_percent":%[3]v,"window_minutes":10080,"resets_at":%[4]d},"credits":null,"plan_type":"plus"}`, id, short, long, resets.Unix())
}

// planTurn is a turn of work, in a codex home of its own, that codex writes
// lines for and that fails with fail, if any.
func (f *fixture) planTurn(work, execution, fail string, lines ...string) extension.RunRequest {
	return request(work, execution, f.config(nil, map[string]string{"CODEX_HOME": filepath.Join(f.fake, "home-"+work), "FAKE_FAIL": fail, "FAKE_ROLLOUT": strings.Join(lines, "\n")}))
}

// TestPlanConformance: the plan's windows in codex's session file are the
// turn's, and odd ones cost nothing else (#1405).
func TestPlanConformance(t *testing.T) {
	f := newFixture(t)
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	f.clock = &now
	resets, short, long := now.Add(3*time.Hour), 18.0, 62.5
	conformance.RunPlanUsage(t, conformance.PlanFixture{Executor: func() extension.Executor { return f.executor() },
		Told:   f.planTurn("work-told", "exec-told", "", rollout(now, planLimits(`"codex"`, short, long, resets))),
		Silent: f.planTurn("work-silent", "exec-silent", "", rollout(now, "null")),
		Odd:    f.planTurn("work-odd", "exec-odd", "", rollout(now, `{"limit_id":4,"primary":{"used_percent":"lots","window_minutes":"x","resets_at":{}},"secondary":[1]}`)),
		Want: []extension.PlanWindow{
			{ID: "primary", Name: "5 hours", UsedPercent: &short, ResetsAt: &resets, Length: 5 * time.Hour},
			{ID: "secondary", Name: "week", UsedPercent: &long, ResetsAt: &resets, Length: 7 * 24 * time.Hour},
		}})
}

// What a turn was told is what codex wrote since it was launched: a resumed
// thread's file has earlier turns', which may have been on another account.
func TestPlanIsTheTurnsOwn(t *testing.T) {
	f := newFixture(t)
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	f.clock = &now
	resets, launched := now.Add(3*time.Hour), now
	reading := func(r extension.RunRequest) string {
		t.Helper()
		b, err := json.Marshal(run(t, f.executor(), r).Plan)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	first := reading(f.planTurn("work-p", "exec-p-1", "", rollout(launched, planLimits(`"codex"`, 1, 2, resets)), rollout(launched, planLimits(`null`, 3, 4, resets))))
	if want := `{"read_at":"2026-11-03T12:00:00Z","windows":[{"id":"secondary","name":"week","used_percent":4,"resets_at":"2026-11-03T15:00:00Z","length":604800000000000},{"id":"primary","name":"5 hours","used_percent":3,"resets_at":"2026-11-03T15:00:00Z","length":18000000000000}]}`; first != want {
		t.Fatalf("the first turn:\n got %s\nwant %s", first, want)
	}
	now = now.Add(time.Minute)
	if got := reading(f.planTurn("work-p", "exec-p-2", "")); got != "null" {
		t.Fatalf("a turn told nothing reports the one before's: %s", got)
	}
	// A limit that isn't the plan's own keeps its name and gets none of ours,
	// and a line with no time can't say how old it is.
	other := reading(f.planTurn("work-p", "exec-p-3", "model refused", rollout(now, planLimits(`"codex_other"`, 5, 6, resets)), strings.Replace(rollout(now, planLimits(`"codex"`, 7, 8, resets)), "timestamp", "when", 1)))
	if want := `{"read_at":"2026-11-03T12:01:00Z","windows":[{"id":"codex_other/secondary","used_percent":6,"resets_at":"2026-11-03T15:00:00Z","length":604800000000000},{"id":"codex_other/primary","used_percent":5,"resets_at":"2026-11-03T15:00:00Z","length":18000000000000}]}`; other != want {
		t.Fatalf("another limit, on a failed turn:\n got %s\nwant %s", other, want)
	}
}

// A turn that met the limit still says how much of the plan is used, and when
// it lifts.
func TestALimitedTurnSaysHowMuchOfItsPlanIsUsed(t *testing.T) {
	f := newFixture(t)
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	f.clock = &now
	resets := now.Add(3 * time.Hour)
	res := run(t, f.executor(), f.planTurn("work-l", "exec-l", usageLimitText, rollout(now, planLimits(`"codex"`, 100, 40, resets))))
	if res.Outcome.Kind != domain.OutcomeFailed || res.Limit == nil || res.Limit.ResetsAt == nil || !res.Limit.ResetsAt.Equal(resets) || res.Plan == nil || len(res.Plan.Windows) != 2 {
		t.Fatalf("%+v limit %+v plan %+v", res.Outcome, res.Limit, res.Plan)
	}
}
