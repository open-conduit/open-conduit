package bootstrap

import (
	"context"
	"encoding/json"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/management"
)

const (
	// planTools is the name the host registers its operation on plans under,
	// which no package may take (takenNames).
	planTools = "plan"
	// planUsageSchema is extension.ReadPlanUsage's output.
	planUsageSchema = "core.plan.usage.v1"
)

// planOperations is the host's operation on the plans agents run on. The host
// serves it because the readings, and which binding is on which account, are
// the host's own record, whichever executor they came from.
func (d *daemon) planOperations(c *components) []extension.Operation {
	return []extension.Operation{{
		Name:     extension.ReadPlanUsage,
		Summary:  "See how much of each plan your project's agents run on is used, and when it resets.",
		Input:    extension.InputSchema[struct{}](),
		Wants:    "see how much of a plan is used",
		Guidance: planUsageGuidance,
		Handler: func(ctx context.Context, a extension.Authority, in domain.Payload) (domain.Payload, error) {
			if err := noInput(extension.ReadPlanUsage, in); err != nil {
				return domain.Payload{}, err
			}
			accounts, err := c.scheduler.PlanUsage(ctx, func(scope domain.ID) bool { return d.mayRead(a.ScopeID, scope) == nil })
			if err != nil {
				return domain.Payload{}, err
			}
			data, err := json.Marshal(management.PlanUsageOf(accounts))
			return domain.Payload{Schema: planUsageSchema, Data: data}, err
		},
	}}
}

const planUsageGuidance = "## See how much of a plan is left (`plan.usage`)\n\n" +
	"Agents that run on a Claude or ChatGPT plan stop when it reaches a limit, and the people whose plan it is may use it too. " +
	"Before you start or hand out a lot of work, call `plan.usage`. For each account it answers with the bindings on it and the plan's `windows`: `used_percent`, and `resets_at`, when the count starts again.\n\n" +
	"The figures are from the last turn that ended on the account, at `read_at`, so more may be used by now. An account that isn't listed has given no figures, which doesn't mean that nothing is used."
