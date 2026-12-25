package extension

import (
	"math"
	"time"
)

// PlanUsage is how much of its account's plan a turn was told is used
// (Result.Plan): what the provider said on the way, never something asked for.
// The host keeps the latest for each account (AccountExecutor), so an executor
// that doesn't say which account its runs sign in with has none kept.
type PlanUsage struct {
	// ReadAt is when the provider said it. The host keeps no reading without
	// it, since how old a reading is says how far to trust it.
	ReadAt time.Time `json:"read_at"`
	// Windows are the plan's limits, each counted over a window of its own.
	Windows []PlanWindow `json:"windows,omitempty"`
}

// PlanWindow is one limit of a plan and how much of it is used. Everything but
// ID is optional: leave out what the provider didn't say.
type PlanWindow struct {
	// ID is the provider's own name for the limit, unique in the reading.
	ID string `json:"id"`
	// Name is what a person calls it ("week", "5 hours"). Leave it empty for
	// a limit the executor doesn't know, rather than guess: it is shown as
	// another limit on the plan.
	Name string `json:"name,omitempty"`
	// Class is the only use the limit counts (Account.Class), "" for all of
	// the account's, or when that isn't known.
	Class string `json:"class,omitempty"`
	// UsedPercent is how much is used, in percent, and may pass 100. nil is
	// not known, which is never 0.
	UsedPercent *float64 `json:"used_percent,omitempty"`
	// ResetsAt is when the count starts again, and Length how long it runs
	// for, so the window began at the one less the other.
	ResetsAt *time.Time    `json:"resets_at,omitempty"`
	Length   time.Duration `json:"length,omitempty"`
}

const (
	// MaxPlanWindows bounds the windows of one reading.
	MaxPlanWindows = 16
	// maxPlanWindow is the longest window, and the furthest reset, believed.
	maxPlanWindow = 400 * 24 * time.Hour
)

// Clean is the reading without what can't be kept or shown, and false when
// that leaves nothing said to be used. A provider's figures aren't an interface
// it promises, so an odd one costs that figure and never the turn: an executor
// calls this before it returns a reading, and the host again before it keeps
// one.
func (p PlanUsage) Clean(now time.Time) (PlanUsage, bool) {
	if p.ReadAt.IsZero() {
		return PlanUsage{}, false
	}
	out := PlanUsage{ReadAt: p.ReadAt.UTC()}
	if now = now.UTC(); out.ReadAt.After(now) {
		out.ReadAt = now // another machine's clock
	}
	seen, told := map[string]bool{}, false
	for _, w := range p.Windows {
		if w.ID == "" || seen[w.ID] || !shownText(w.ID) || len(out.Windows) == MaxPlanWindows {
			continue
		}
		if !shownText(w.Name) {
			w.Name = ""
		}
		if !shownText(w.Class) {
			// Without its class it would read as a limit on everything.
			continue
		}
		if u := w.UsedPercent; u != nil && (math.IsNaN(*u) || math.IsInf(*u, 0) || *u < 0) {
			w.UsedPercent = nil
		}
		if at := w.ResetsAt; at != nil {
			w.ResetsAt = nil
			if t := at.UTC(); t.Unix() > 0 && t.Before(now.Add(maxPlanWindow)) {
				w.ResetsAt = &t
			}
		}
		if w.Length < 0 || w.Length > maxPlanWindow {
			w.Length = 0
		}
		if w.UsedPercent == nil && w.ResetsAt == nil {
			continue
		}
		seen[w.ID], told = true, told || w.UsedPercent != nil
		out.Windows = append(out.Windows, w)
	}
	return out, told
}

// Over reports whether the window has ended by now, so that what is said of it
// is about a count that has since started again.
func (w PlanWindow) Over(readAt, now time.Time) bool {
	if w.ResetsAt != nil {
		return !w.ResetsAt.After(now)
	}
	// It had begun when it was read, so it can't outlast its length from then.
	return w.Length > 0 && !readAt.Add(w.Length).After(now)
}

func shownText(s string) bool { return len(s) <= MaxAccountField && plainText(s) }
