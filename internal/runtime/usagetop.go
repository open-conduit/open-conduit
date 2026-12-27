package runtime

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// UsageOf is what one Work, or one of its runs, used over some days: a row for
// each binding, executor and attribution, with no Day, the one that used the
// most first.
type UsageOf struct {
	WorkID domain.ID
	// ExecutionID is the run, or "" for a whole Work.
	ExecutionID domain.ID
	ScopeID     domain.ID
	// Runs is how many runs of the Work used something in those days.
	Runs int
	Uses []UsageDay
}

// amount is how much of a unit it used, and whether any turn reported it.
func (u UsageOf) amount(unit string) (total float64, reported bool) {
	for _, use := range u.Uses {
		v, ok := use.Amounts[unit]
		total, reported = total+v, reported || ok
	}
	return total, reported
}

// UsageTop is the Work and the runs that used the most from one day to another
// (YYYY-MM-DD, both included) in the scopes sees allows, up to n of each. They
// are ordered by the first of units, then by the next where that is equal, and
// one that reported none of them is left out. behind is as UsageDays has it.
func (s *Scheduler) UsageTop(ctx context.Context, from, to string, units []string, n int, sees func(domain.ID) bool) (work, runs []UsageOf, behind bool, err error) {
	if n < 1 || len(units) == 0 {
		return nil, nil, false, storage.ErrInvalid
	}
	days, behind, err := s.usageRowsOf(ctx, usageByRun, from, to, sees)
	if err != nil {
		return nil, nil, false, err
	}
	byWork, byRun, ran := map[domain.ID]usageRows{}, map[domain.ID]usageRows{}, map[domain.ID]map[domain.ID]bool{}
	for _, u := range days {
		if ran[u.WorkID] == nil {
			byWork[u.WorkID], ran[u.WorkID] = usageRows{}, map[domain.ID]bool{}
		}
		if byRun[u.ExecutionID] == nil {
			byRun[u.ExecutionID] = usageRows{}
		}
		ran[u.WorkID][u.ExecutionID] = true
		// Rows of another day, or another of the Work's runs, are the same use
		// once their key names neither.
		run := u.ExecutionID
		u.Day, u.ExecutionID = "", ""
		key, err := u.key()
		if err != nil {
			return nil, nil, false, err
		}
		byWork[u.WorkID].add(key, u)
		u.ExecutionID = run
		byRun[run].add(key, u)
	}
	for id, rows := range byWork {
		work = append(work, usageOf(rows, units, len(ran[id])))
	}
	for _, rows := range byRun {
		runs = append(runs, usageOf(rows, units, 1))
	}
	return mostUsed(work, units, n), mostUsed(runs, units, n), behind, nil
}

func usageOf(rows usageRows, units []string, runs int) UsageOf {
	out := UsageOf{Runs: runs}
	for _, u := range rows {
		out.Uses = append(out.Uses, u)
	}
	slices.SortFunc(out.Uses, func(a, b UsageDay) int {
		for _, unit := range units {
			if c := cmp.Compare(b.Amounts[unit], a.Amounts[unit]); c != 0 {
				return c
			}
		}
		x, _ := a.key()
		y, _ := b.key()
		return strings.Compare(x, y)
	})
	most := out.Uses[0]
	out.WorkID, out.ExecutionID, out.ScopeID = most.WorkID, most.ExecutionID, most.ScopeID
	return out
}

// mostUsed is the n that used the most.
func mostUsed(all []UsageOf, units []string, n int) []UsageOf {
	all = slices.DeleteFunc(all, func(u UsageOf) bool {
		return !slices.ContainsFunc(units, func(unit string) bool { _, ok := u.amount(unit); return ok })
	})
	slices.SortFunc(all, func(a, b UsageOf) int {
		for _, unit := range units {
			x, _ := a.amount(unit)
			y, _ := b.amount(unit)
			if c := cmp.Compare(y, x); c != 0 {
				return c
			}
		}
		return cmp.Or(strings.Compare(string(a.WorkID), string(b.WorkID)), strings.Compare(string(a.ExecutionID), string(b.ExecutionID)))
	})
	return all[:min(n, len(all))]
}
