package bootstrap

import (
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// A budget in a unit no turn reports is named once turns have reported others;
// the daemon's own units, and a new daemon's budgets, never are.
func TestBudgetUnits(t *testing.T) {
	budgets := []config.Budget{{Unit: "usd"}, {Unit: "usdd"}, {Unit: "turns"}, {Unit: "active_seconds"}}
	days := []runtime.UsageDay{{Amounts: map[string]float64{"usd": 1}}, {Amounts: map[string]float64{"tokens": 9}}}
	got := budgetUnits(budgets, days)
	if got.Status != runtime.CheckWarn || len(got.Items) != 1 || !strings.Contains(got.Items[0], "settings.budgets 1 counts usdd") || !strings.Contains(got.Items[0], "turns reported tokens, usd") {
		t.Errorf("%+v", got)
	}
	if got = budgetUnits(budgets, nil); got.Status != runtime.CheckOK {
		t.Errorf("before any turn: %+v", got)
	}
	if got = budgetUnits(budgets[:1], days); got.Status != runtime.CheckOK {
		t.Errorf("a unit turns report: %+v", got)
	}
}
