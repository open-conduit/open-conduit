package schedule

import (
	"encoding/json"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
)

// Delivery is a code-host webhook delivery as the composition reads it from
// the host's raw delivery Event (for GitHub, github.delivery). Such raw
// deliveries are non-re-derivable by their own ingress declaration, so a job
// triggered by them shares that declared loss; timed and manual runs do not.
type Delivery struct {
	// EventID is the accepted raw delivery Event, the trigger's causal parent.
	EventID domain.ID
	// ID is the provider's delivery identity.
	ID               string
	Event, Action    string
	Ref, Before, SHA string
	// Conclusion is how a finished check suite or run ended ("failure");
	// empty for other events.
	Conclusion string
	Files      []string
	// Truncated marks a changed-file list that may be incomplete (the
	// delivery hit its commit or file cap): path filters then treat the
	// changed files as unknown and run, rather than skip on a partial list.
	Truncated bool
}

// zeroSHA is the head a push names for a created or deleted branch.
func zeroSHA(sha string) bool { return sha != "" && strings.Trim(sha, "0") == "" }

// Matches reports whether a job runs on the delivery: one of its events
// names it ("push") or it and its action ("release.published"), its ref is on
// one of the job's branches when it has any, and a push changes a file its
// paths take, and a check suite or
// run ended one of its conclusions when it lists any. A push whose changed
// files are unknown, or possibly truncated, runs anyway (05-02
// decided against a `git diff` in the checkout: the extension reads no
// repository); a deleted branch changes nothing.
func (j Job) Matches(d Delivery) bool {
	if j.On == nil {
		return false
	}
	named := false
	for _, e := range j.On.Events {
		name, action, hasAction := strings.Cut(e, ".")
		if name == d.Event && (!hasAction || action == d.Action) {
			named = true
			break
		}
	}
	if !named {
		return false
	}
	if len(j.On.Branches) > 0 {
		branch, ok := strings.CutPrefix(d.Ref, "refs/heads/")
		if !ok || !globsTake(j.On.Branches, branch) {
			return false
		}
	}
	if len(j.On.Conclusions) > 0 {
		in := false
		for _, c := range j.On.Conclusions {
			if strings.EqualFold(c, d.Conclusion) {
				in = true
				break
			}
		}
		if !in {
			return false
		}
	}
	if len(j.On.Paths) > 0 && d.Event == "push" {
		if zeroSHA(d.SHA) {
			return false
		}
		if len(d.Files) > 0 && !d.Truncated && !PathsMatch(j.On.Paths, d.Files) {
			return false
		}
	}
	return true
}

func short(sha string) string { return sha[:min(7, len(sha))] }

// EventTrigger is the trigger Event for a job selected by a delivery. Its
// identity is the job plus the raw delivery Event, so reading the same
// delivery twice yields one trigger, and its parent is that delivery.
func EventTrigger(namespace string, j Job, d Delivery, received domain.Event) domain.Event {
	label := d.Event
	if d.Action != "" {
		label += "." + d.Action
	}
	if d.SHA != "" {
		label += " " + short(d.SHA)
	}
	if d.Conclusion != "" {
		label += " " + d.Conclusion
	}
	p := TriggerPayload{Job: j.Name, Kind: KindEvent, Trigger: label, Event: d.Event, Action: d.Action, Ref: d.Ref, Before: d.Before, SHA: d.SHA, Conclusion: d.Conclusion, Files: d.Files, Delivery: d.ID}
	data, _ := json.Marshal(p)
	return domain.Event{ID: domain.ID("schedule-" + digest(namespace, "event", j.Name, string(d.EventID))[:40]), Type: TypeEvent, Source: namespace,
		DeliveryID: "event/" + j.Name + "/" + string(d.EventID), OccurredAt: received.OccurredAt, CausationID: d.EventID,
		CorrelationKey: &domain.CorrelationKey{Source: namespace, ExternalID: JobKey(j.Name)},
		Data:           domain.Payload{Schema: SchemaTrigger, Data: data}}
}
