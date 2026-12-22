package domain

import "encoding/json"

// FailureSchema is the outcome data schema of a failure the host itself
// records (a secret that didn't resolve, a sandbox that couldn't be made):
// a Failure.
const FailureSchema = "core.failure.v1"

// Reasons of a FailureSchema outcome.
const (
	FailureToolbelt    = "toolbelt_unavailable"
	FailureSecret      = "secret_unavailable"
	FailureEnvironment = "environment_unavailable"
	FailureResource    = "resource_unavailable"
	FailureSandbox     = "sandbox_unavailable"
	FailureContainer   = "container_unavailable"
	FailureIsolation   = "isolation_required"
	FailureExecutor    = "executor_failed"
	FailureTimeout     = "timeout"
)

// Failure is the FailureSchema payload. An executor's own result data says
// why it failed in the same field, under whatever schema it uses, so a
// reader asks FailureReason and needs to know neither.
type Failure struct {
	Reason string `json:"reason"`
}

// FailedOutcome is a failure the host records, with its reason.
func FailedOutcome(reason, summary string) Outcome {
	data, _ := json.Marshal(Failure{Reason: reason})
	return Outcome{Kind: OutcomeFailed, Summary: summary, Data: Payload{Schema: FailureSchema, Data: data}}
}

// FailureReason is the stable code a failed outcome gives for why it
// failed: the host's, or the executor's own. It is "" for an outcome that
// didn't fail, gives none, or gives something that isn't a code (a code has
// the shape of a turn status, ValidTurnStatus), so it is safe to show.
func FailureReason(o *Outcome) string {
	var f Failure
	if o == nil || o.Kind != OutcomeFailed || json.Unmarshal(o.Data.Data, &f) != nil || !ValidTurnStatus(f.Reason) {
		return ""
	}
	return f.Reason
}
