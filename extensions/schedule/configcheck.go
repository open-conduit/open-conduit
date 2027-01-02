package schedule

import (
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// githubEvents are the events GitHub sends webhooks for, from its "Webhook
// events and payloads" page.
var githubEvents = []string{
	"branch_protection_configuration", "branch_protection_rule", "check_run", "check_suite",
	"code_scanning_alert", "code_scanning_analysis", "commit_comment", "create", "custom_property",
	"custom_property_values", "delete", "dependabot_alert", "deploy_key", "deployment",
	"deployment_protection_rule", "deployment_review", "deployment_status", "discussion", "discussion_comment",
	"fork", "github_app_authorization", "gollum", "installation", "installation_repositories",
	"installation_target", "issue_comment", "issue_dependencies", "issue_relates_to", "issues", "label",
	"marketplace_purchase", "member", "membership", "merge_group", "meta", "milestone", "org_block",
	"organization", "package", "page_build", "personal_access_token_request", "ping", "project", "project_card",
	"project_column", "projects_v2", "projects_v2_item", "projects_v2_status_update", "public", "pull_request",
	"pull_request_review", "pull_request_review_comment", "pull_request_review_thread", "push",
	"registry_package", "release", "repository", "repository_advisory", "repository_dispatch",
	"repository_import", "repository_ruleset", "repository_vulnerability_alert", "secret_scanning_alert",
	"secret_scanning_alert_location", "secret_scanning_custom_pattern", "secret_scanning_scan",
	"security_advisory", "security_and_analysis", "sponsorship", "star", "status", "sub_issues", "team",
	"team_add", "watch", "workflow_dispatch", "workflow_job", "workflow_run",
}

// githubRequests begin the names of events GitHub sends and doesn't document,
// for what a person may ask to be let past.
var githubRequests = []string{"bypass_request_", "dismissal_request_", "exemption_request_"}

// sentByGitHub reports whether an on.events item names an event GitHub sends.
// Its action isn't judged: GitHub adds those to events it has.
func sentByGitHub(event string) bool {
	name, _, _ := strings.Cut(event, ".")
	return slices.Contains(githubEvents, name) ||
		slices.ContainsFunc(githubRequests, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
}

// checkedEntry is an entry of the config under check, with its settings.
type checkedEntry struct {
	name string
	Settings
}

// checkedEntries are the schedule entries that run a scope's jobs. One that
// doesn't parse is refused, and one the scope takes from its parent names the
// parent's scope and runs there.
func checkedEntries(scope protocol.CheckScope) []checkedEntry {
	var out []checkedEntry
	for _, e := range scope.Entries {
		if s, err := ParseExtension(e.Config, e.SecretNames); err == nil && !e.Inherited && s.Scope == scope.ID {
			out = append(out, checkedEntry{e.Name, s})
		}
	}
	return out
}

// takers are the entries whose jobs the scope's route r can take: the scope's
// own, and those of each scope that has the route from it, since a scope may
// hold routes for its children and leave them the entries.
func takers(cfg protocol.CheckConfig, scope protocol.CheckScope, r protocol.CheckRoute) []checkedEntry {
	out := checkedEntries(scope)
	for _, s := range cfg.Scopes {
		if s.ID != scope.ID && slices.ContainsFunc(s.Routes, func(o protocol.CheckRoute) bool {
			return o.Inherited && o.Name == r.Name && o.Handler == r.Handler
		}) {
			out = append(out, checkedEntries(s)...)
		}
	}
	return out
}

// reviewConfig warns of jobs and routes that are each valid and don't meet, and
// of triggers that can't arrive, so that a job never runs as it says.
func reviewConfig(cfg protocol.CheckConfig, scope protocol.CheckScope, n *inproc.ConfigNotes) {
	routes := inproc.Routed(scope, Type)
	for _, r := range routes {
		if rc, err := ParseRoute(r.Config); err == nil && !r.Inherited {
			reviewRoute(scope.ID, r.Name, rc, takers(cfg, scope, r), n)
		}
	}
	for _, e := range checkedEntries(scope) {
		var unrouted, pushed []string
		for _, j := range e.Jobs {
			if !slices.ContainsFunc(routes, func(r protocol.CheckRoute) bool {
				rc, err := ParseRoute(r.Config)
				return err != nil || len(rc.Jobs) == 0 || slices.Contains(rc.Jobs, j.Name)
			}) {
				unrouted = append(unrouted, j.Name)
			}
			if j.On == nil {
				continue
			}
			if !cfg.Webhooks {
				pushed = append(pushed, j.Name)
			}
			for _, ev := range j.On.Events {
				if !sentByGitHub(ev) {
					n.Add(scope.ID, "entry %s: job %s has %s in on.events, which isn't an event GitHub sends, so it never starts the job; use the name GitHub gives the event, such as push, release.published or check_suite.completed", e.name, j.Name, ev)
				}
			}
		}
		if len(unrouted) > 0 {
			n.Add(scope.ID, "entry %s: no schedule route of the scope takes these jobs, so they never run: %s; add a route with the handler schedule, name them in the jobs of one there is, or remove them", e.name, strings.Join(unrouted, ", "))
		}
		if len(pushed) > 0 {
			n.Add(scope.ID, "entry %s: these jobs have a webhook or events in on, and the config sets up no webhook listener to receive them, so unless serve is started with --webhook-addr nothing sent starts them: %s; set settings.webhooks", e.name, strings.Join(pushed, ", "))
		}
	}
}

func reviewRoute(scope, name string, rc RouteConfig, entries []checkedEntry, n *inproc.ConfigNotes) {
	if len(entries) == 0 {
		n.Add(scope, "route %s takes scheduled jobs, and the scope has no schedule entry to declare any, so it takes nothing; add a schedule entry to the scope, or remove the route", name)
		return
	}
	var unknown []string
	for _, job := range rc.Jobs {
		if !slices.ContainsFunc(entries, func(e checkedEntry) bool { _, ok := e.Job(job); return ok }) {
			unknown = append(unknown, job)
		}
	}
	if len(unknown) > 0 {
		n.Add(scope, "route %s names jobs that no schedule entry of the scope has, so it takes nothing for them: %s; correct the names in the route's jobs, or add the jobs to an entry", name, strings.Join(unknown, ", "))
	}
}
