package github

import "github.com/open-conduit/open-conduit/protocol"

// connectionFields describe the github connection's config and
// secret_refs for the operator's catalogue (manifest fields).
func connectionFields() []protocol.FieldDecl {
	return []protocol.FieldDecl{
		{Name: "api_url", Help: "or an Enterprise /api/v3", Default: "https://api.github.com"},
		{Name: "auth", Default: "token", Options: []string{"token", "app"}},
		{Name: "app_id", Help: "for auth app"},
		{Name: "bot_app_id", Help: "an App that performs writes"},
		{Name: "app_api_url", Help: "a broker that holds the App's key and answers its App calls; the key secrets are then the daemon's own"},
		{Name: "git", Help: "who git works as in the runs: owner (your own credentials) or bot (tokens the App mints)", Default: "owner", Options: []string{"owner", "bot"}},
		{Name: "git_permissions", Help: "with git bot, GitHub permissions added to every git token the connection mints, beyond contents: write and what the binding's operations need, such as {\"workflows\": \"write\"}; each only while the App's installation holds it"},
		{Name: "attribution", Help: "end each comment, review, issue and PR description written as this connection with a line saying an agent on Open Conduit wrote it; false leaves the line out", Default: "true"},
		{Name: SecretToken, Help: "token auth (cmd:gh auth token for the gh login)", Secret: true},
		{Name: SecretAppPrivateKey, Help: "app auth (with app_api_url, the daemon's key the broker registered)", Secret: true},
		{Name: SecretBotPrivateKey, Help: "the bot App (with app_api_url, the daemon's key the broker registered)", Secret: true},
		{Name: SecretWebhook, Help: "verifies the connection's webhook (POST /github/<connection>), such as the App's", Secret: true},
	}
}

// entryFields describe a github entry's config.
func entryFields() []protocol.FieldDecl {
	return []protocol.FieldDecl{
		{Name: "namespace", Help: "stable source identity and correlation-key source", Required: true},
		{Name: "scope", Help: "the containing scope's id", Required: true},
		{Name: "repo", Help: "owner/name", Required: true},
		{Name: "tracker", Help: "shared tracker {repo, namespace}"},
		{Name: "track_issues", Default: "true"},
		{Name: "labels", Help: "claimed, help, review, done, skip[], require[] (defaults agent-in-progress, agent-needs-help, ready-for-review, might-be-done; skip backlog, human, milestone)"},
		{Name: "closed_horizon_hours", Help: "how long after closing an issue or PR stays observed", Default: "1"},
		{Name: "reconcile_seconds", Help: "this entry's reconcile interval, 1-31536000 (default settings.reconcile_seconds, or 60 when that is unset too and there is no webhook listener); longer means a lost webhook delivery stays lost longer"},
		{Name: "branch_pattern", Default: `^agent/issue-(\d+)$`},
		{Name: "preview_pattern", Default: "deploy-preview"},
		{Name: "projection", Help: "disabled, verify_seconds (default 900), dry_run"},
		{Name: "failure_comment", Help: `the comment left when an agent failed and won't try again: {"text": "…"} for your own words, {"reasons": {"auth": "…"}} for others by the failure's reason, {"disabled": true} for none. reasons' secret_unavailable and person_budget, and disabled, also cover the comments that say it waits for a missing secret or its person's budget`},
		{Name: "webhook_secret", Help: "names a selected scope secret that verifies deliveries"},
		{Name: "manage_webhook", Help: "create or re-point the repository webhook at the listener's public URL (needs admin)"},
		{Name: "base_branch"},
		{Name: "no_checks_minutes", Help: "-1 disables", Default: "10"},
		{Name: "workflows", Help: "workflow files github.workflow.run may start, such as release.yml (none by default)"},
		{Name: "read_repos", Help: "other repositories, as owner/name, that this repository's runs may read and never write, with their git (git bot) and with the operations that read files, commits and branches; the connection's App must be installed on each (none by default)"},
	}
}
