package management

import (
	"time"

	"github.com/open-conduit/open-conduit/internal/runtime"
)

// PlanUsage is GET /plan-usage, and what the plan.usage operation answers an
// agent: each account the reader's bindings sign in with whose plan has a
// reading, with the latest one. An account whose provider gives no figures (an
// API key) isn't listed.
type PlanUsage struct {
	Accounts []PlanAccount `json:"accounts"`
}

// PlanAccount is one account's latest reading.
type PlanAccount struct {
	// Account is what a person knows it by: a secret's name, or "Claude
	// login". Two accounts may share a name, and differ in their bindings.
	Account  string `json:"account"`
	Agent    string `json:"agent"`
	Executor string `json:"executor"`
	// Bindings are the ones that sign in with it, of those the reader sees.
	Bindings []PlanBinding `json:"bindings"`
	ReadAt   string        `json:"read_at"`
	Windows  []PlanWindow  `json:"windows"`
}

// PlanBinding is a binding by the scope it is in and its name.
type PlanBinding struct {
	ScopeID string `json:"scope_id"`
	Name    string `json:"name"`
}

// PlanWindow is one of the plan's limits. It began at resets_at less
// length_seconds. What the provider didn't say is left out.
type PlanWindow struct {
	// ID is the provider's own name for the limit, and Name what a person
	// calls it: runtime.UnknownPlanWindow for one we have no name for.
	ID   string `json:"id"`
	Name string `json:"name"`
	// Class is the only use the limit counts, such as a family of models.
	Class         string   `json:"class,omitempty"`
	UsedPercent   *float64 `json:"used_percent,omitempty"`
	ResetsAt      string   `json:"resets_at,omitempty"`
	LengthSeconds int64    `json:"length_seconds,omitempty"`
}

// PlanUsageOf is the accounts' readings as they are answered.
func PlanUsageOf(accounts []runtime.PlanAccount) PlanUsage {
	out := PlanUsage{Accounts: []PlanAccount{}}
	for _, a := range accounts {
		w := PlanAccount{Account: a.Name, Agent: a.Agent, Executor: a.Executor, Bindings: []PlanBinding{}, ReadAt: ts(a.ReadAt), Windows: []PlanWindow{}}
		for _, b := range a.Bindings {
			w.Bindings = append(w.Bindings, PlanBinding{ScopeID: string(b.ScopeID), Name: b.Name})
		}
		for _, x := range a.Windows {
			y := PlanWindow{ID: x.ID, Name: x.Name, Class: x.Class, UsedPercent: x.UsedPercent, LengthSeconds: int64(x.Length / time.Second)}
			if y.Name == "" {
				y.Name = runtime.UnknownPlanWindow
			}
			if x.ResetsAt != nil {
				y.ResetsAt = ts(*x.ResetsAt)
			}
			w.Windows = append(w.Windows, y)
		}
		out.Accounts = append(out.Accounts, w)
	}
	return out
}

func (s *Server) planUsage(c *call) (int, *PlanUsage, error) {
	if err := noQuery(c); err != nil {
		return 0, nil, err
	}
	var accounts []runtime.PlanAccount
	if s.o.Scheduler != nil {
		var err error
		if accounts, err = s.o.Scheduler.PlanUsage(c.ctx, c.sees); err != nil {
			return 0, nil, err
		}
	}
	return 200, ptr(PlanUsageOf(accounts)), nil
}
