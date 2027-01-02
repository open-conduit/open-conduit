package bootstrap

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/runtime"
)

// budgetUnitDays is how far back doctor looks for a unit a budget counts.
const budgetUnitDays = 30

// budgetsCheck is doctor's check of the budgets' units: any name is valid, since
// an executor may report any, so a misspelt one would never fill. It says which
// units no turn of the last budgetUnitDays gave an amount in, once some gave
// one in another.
func (d *daemon) budgetsCheck(ctx context.Context) runtime.Check {
	s, _ := d.configs.Current()
	if s == nil || len(s.Settings.Budgets) == 0 {
		return budgetUnits(nil, nil)
	}
	now := d.now().UTC()
	days, _, err := d.current.Load().scheduler.UsageDays(ctx, now.AddDate(0, 0, -budgetUnitDays).Format(time.DateOnly), now.Format(time.DateOnly), func(domain.ID) bool { return true })
	if err != nil {
		return runtime.Check{Name: "budgets", Status: runtime.CheckWarn, Code: "storage_unavailable", Detail: "what turns used could not be read"}
	}
	return budgetUnits(s.Settings.Budgets, days)
}

func budgetUnits(budgets []config.Budget, days []runtime.UsageDay) runtime.Check {
	reported := map[string]bool{}
	for _, day := range days {
		for unit := range day.Amounts {
			reported[unit] = true
		}
	}
	check := runtime.Check{Name: "budgets", Status: runtime.CheckOK, Code: "ok", Detail: "no budget is in a unit that nothing reports"}
	if len(reported) == 0 {
		return check
	}
	units := strings.Join(slices.Sorted(maps.Keys(reported)), ", ")
	for i, b := range budgets {
		if !reported[b.Unit] && !slices.Contains(extension.ReservedUnits, b.Unit) {
			check.Items = append(check.Items, fmt.Sprintf("settings.budgets %d counts %s, which no turn has reported in the last %d days, so it has limited nothing; turns reported %s, and the daemon counts %s itself",
				i, b.Unit, budgetUnitDays, units, strings.Join(extension.ReservedUnits, ", ")))
		}
	}
	if len(check.Items) > 0 {
		check.Status, check.Code, check.Detail = runtime.CheckWarn, "unit_not_reported", "budgets in a unit that nothing reports"
	}
	return check
}
