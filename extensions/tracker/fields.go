package tracker

import "github.com/open-conduit/open-conduit/protocol"

// EntryFields are the entry config fields every tracker kind takes, for
// the operator's catalogue (manifest fields); a kind adds its own after
// them (Kind.EntryFields).
func EntryFields(k AuthorKinds) []protocol.FieldDecl {
	return []protocol.FieldDecl{
		{Name: "namespace", Help: "stable source identity and correlation-key source", Required: true},
		{Name: "scope", Help: "the containing scope's id, which it is when left out"},
		{Name: "labels", Help: "claimed, help, review, done, skip[], require[] (defaults agent-in-progress, agent-needs-help, ready-for-review, might-be-done; skip backlog, human, milestone)"},
		admitField(k),
		{Name: "transitions", Help: "workflow status per state: claimed, building, review, help, done, finished (missing leaves it alone)"},
		{Name: "closed_horizon_hours", Help: "how long closed issues stay observed", Default: "168"},
		{Name: "reconcile_seconds", Help: "this entry's reconcile interval, up to closed_horizon_hours (default settings.reconcile_seconds); longer means a lost delivery stays lost longer"},
		{Name: "projection", Help: "disabled, verify_seconds (default 900), dry_run"},
		{Name: "failure_comment", Help: `the comment left when an agent failed and won't try again: {"text": "…"} for your own words, {"reasons": {"auth": "…"}} for others by the failure's reason, {"disabled": true} for none. reasons' secret_unavailable and person_budget, and disabled, also cover the comments that say it waits for a missing secret or its person's budget`},
		{Name: "webhook_secret", Help: "names a selected scope secret that verifies deliveries"},
		{Name: "manage_webhook", Help: "create or re-point the service webhook at the listener's public URL (needs admin)"},
	}
}

// RouteFields are the route config fields of a tracker whose issues have a.
func RouteFields(a Attributes) []protocol.FieldDecl {
	takes := a.Names()
	if a.Field != nil {
		takes += " and what the entry's fields lists"
	}
	return []protocol.FieldDecl{
		{Name: "match", Help: "attribute -> values the route claims (" + takes + "); one entry per scope for multi-scope routing"},
	}
}
