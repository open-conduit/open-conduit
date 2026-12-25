package conformance_test

import (
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/conformance/reference"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// TestPlanUsage: the plan case accepts an executor that reports what it was
// told, and refuses the ways one gets it wrong.
func TestPlanUsage(t *testing.T) {
	read := time.Date(2026, 12, 25, 13, 30, 0, 0, time.UTC)
	resets, used, none := read.Add(20*time.Hour), 62.0, 0.0
	week := extension.PlanWindow{ID: "seven_day", Name: "week", UsedPercent: &used, ResetsAt: &resets, Length: 7 * 24 * time.Hour}
	good := &extension.PlanUsage{ReadAt: read, Windows: []extension.PlanWindow{week}}
	reading := func(change func(*extension.PlanWindow)) *extension.PlanUsage {
		w := week
		change(&w)
		return &extension.PlanUsage{ReadAt: read, Windows: []extension.PlanWindow{w}}
	}
	done := domain.Outcome{Kind: domain.OutcomeCompleted}
	check := func(told, silent, odd extension.Result) error {
		results := []extension.Result{told, silent, odd}
		return conformance.CheckPlanUsage(conformance.PlanFixture{
			Executor: func() extension.Executor {
				r := results[0]
				results = results[1:]
				return &reference.Executor{Result: r}
			},
			Told: usageRequest("told"), Silent: usageRequest("silent"), Odd: usageRequest("odd"),
			Want: []extension.PlanWindow{week},
		})
	}
	told, silent := extension.Result{Outcome: done, Plan: good}, extension.Result{Outcome: done}
	if err := check(told, silent, silent); err != nil {
		t.Fatalf("the control was refused: %v", err)
	}
	for _, c := range []struct {
		name              string
		told, silent, odd extension.Result
		want              string
	}{
		{"nothing reported", silent, silent, silent, "reports nothing"},
		{"no time", extension.Result{Outcome: done, Plan: &extension.PlanUsage{Windows: good.Windows}}, silent, silent, "can't keep"},
		{"a fraction for a percentage", extension.Result{Outcome: done, Plan: reading(func(w *extension.PlanWindow) { f := 0.62; w.UsedPercent = &f })}, silent, silent, "for seven_day"},
		{"no reset", extension.Result{Outcome: done, Plan: reading(func(w *extension.PlanWindow) { w.ResetsAt = nil })}, silent, silent, "for seven_day"},
		{"a window made up", extension.Result{Outcome: done, Plan: &extension.PlanUsage{ReadAt: read, Windows: []extension.PlanWindow{week, {ID: "x", UsedPercent: &used}}}}, silent, silent, "wasn't told of"},
		{"0% for no figures", told, extension.Result{Outcome: done, Plan: reading(func(w *extension.PlanWindow) { w.UsedPercent = &none })}, silent, "told nothing"},
		{"a turn lost to odd figures", told, silent, extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeFailed}}, "made a completed turn failed"},
		{"0% for odd figures", told, silent, extension.Result{Outcome: done, Plan: reading(func(w *extension.PlanWindow) { w.UsedPercent = &none })}, "can't be read were reported"},
	} {
		if err := check(c.told, c.silent, c.odd); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}
