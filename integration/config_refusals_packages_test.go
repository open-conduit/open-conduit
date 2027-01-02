package integration_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extensions/pagerduty"
	"github.com/open-conduit/open-conduit/extensions/sentry"
	"github.com/open-conduit/open-conduit/extensions/ssh"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// Where each kind of config object is in a document.
func connectionOf(typ string) place {
	return place{list: "connections", at: "config", item: func(c json.RawMessage) map[string]any {
		return map[string]any{"id": "", "type": typ, "config": c}
	}}
}

func entryOf(typ string) place {
	return place{list: "scopes/0/extensions", at: "config", item: func(c json.RawMessage) map[string]any {
		return connected(map[string]any{"type": typ, "config": c, "secret_names": []string{"key"}})
	}}
}

// connected gives an entry whose type needs one a connection of the type.
func connected(entry map[string]any) map[string]any {
	if slices.Contains([]any{"github", "slack", "email", "linear", "jira", "bitbucket", "aws", "posthog", "pagerduty", "sentry"}, entry["type"]) {
		entry["connection"] = "c-" + entry["type"].(string)
	}
	return entry
}

// entryWithoutSecrets is entryOf for a type that takes no secrets.
func entryWithoutSecrets(typ string) place {
	return place{list: "scopes/0/extensions", at: "config", item: func(c json.RawMessage) map[string]any {
		return connected(map[string]any{"type": typ, "config": c})
	}}
}

func routeOf(handler string) place {
	return place{list: "scopes/0/routes", at: "config", item: func(c json.RawMessage) map[string]any {
		return map[string]any{"handler": handler, "binding": "b0", "active_policy": "queue", "config": c}
	}}
}

// containerOf is a binding in a container of provider, for an executor that can
// run in one and says nothing of what it needs there.
func containerOf(provider string) place {
	return place{list: "scopes/0/bindings", at: "container/config", item: func(c json.RawMessage) map[string]any {
		b := executorBinding("shell")(json.RawMessage(`{"command":"true"}`))
		b["container"] = map[string]any{"provider": provider, "config": c}
		return b
	}}
}

var s3Destinations = place{list: "settings/backup/destinations", at: "config", item: func(c json.RawMessage) map[string]any {
	return map[string]any{"type": "aws-s3", "config": c}
}}

// installed is a config file with these packages installed beside it, as those
// that aren't bundled with the binary are.
func installed(t *testing.T, packages ...protocol.Manifest) string {
	t.Helper()
	dir := t.TempDir()
	for _, m := range packages {
		at := filepath.Join(dir, extproc.Dir, m.Name)
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.MkdirAll(at, 0o700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(at, protocol.ManifestFile), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "config.json")
}

// beside is p in the config file at path.
func beside(path string, p place) place {
	p.file = path
	return p
}

// with is the object base with the fields of more, which replace its own.
func with(base, more string) string {
	fields := map[string]json.RawMessage{}
	for _, object := range []string{base, "{" + more + "}"} {
		if err := json.Unmarshal([]byte(object), &fields); err != nil {
			panic(object + ": " + err.Error())
		}
	}
	out, err := json.Marshal(fields)
	if err != nil {
		panic(err)
	}
	return string(out)
}

// TestPackageConfigRefusalsSayWhy is TestConfigRefusalsSayWhy for the packages
// that serve connections, entries, routes, containers and backup destinations
// (#1809). A setting that doesn't exist is one of each package's cases. An entry
// whose scope is wrong isn't among them, since the host says so as well.
func TestPackageConfigRefusalsSayWhy(t *testing.T) {
	releaseLayout(t)
	const (
		image   = "ghcr.io/acme/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		docker  = `{"image":"` + image + `","provider":{"context":"default"}}`
		hostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f"
		gh      = `{"namespace":"github/acme/app","scope":"s","repo":"acme/app"}`
		sl      = `{"namespace":"slack/acme","scope":"s","team":"T0ACME","channels":["C0MAIN"]}`
		lin     = `{"namespace":"linear/eng","scope":"s","teams":["ENG"]}`
		jr      = `{"namespace":"jira/web","scope":"s","projects":["WEB"]}`
		bb      = `{"namespace":"bitbucket/app","scope":"s","repo":"acme/app"}`
		hook    = `{"scope":"s","webhook_secret":"key","hooks":[{"name":"a"}]}`
		awsRole = `{"name":"read","arn":"arn:aws:iam::111122223333:role/read","for_bindings":["b0"]}`
		aws     = `{"accounts":["111122223333"],"roles":[` + awsRole + `]}`
		s3      = `{"bucket":"backups","region":"eu-west-2"}`
	)
	pin, err := ssh.HostKeyDigest(hostKey)
	if err != nil {
		t.Fatal(err)
	}
	remote := func(settings string) string {
		return `{"image":"runner.test@sha256:` + pin + `","provider":` + with(`{"host":"runner.test","host_key":"`+hostKey+`","network":"host"}`, settings) + `}`
	}
	// gate is a human entry with one gate, sign a webhook entry whose hook has
	// one signature, and role an aws entry with one role.
	gate := func(fields string) string { return `{"gates":[{` + fields + `}]}` }
	sign := func(fields string) string {
		return `{"scope":"s","webhook_secret":"key","hooks":[{"name":"a","signature":{` + fields + `}}]}`
	}
	role := func(fields string) string {
		return `{"accounts":["111122223333"],"roles":[` + with(awsRole, fields) + `]}`
	}
	incidents := installed(t, pagerduty.Manifest(), sentry.Manifest())
	for _, p := range []struct {
		name     string
		at       place
		accepted string
		refusals []refusal
	}{
		{"docker", containerOf("docker"), docker, []refusal{
			{with(docker, `"nonsense":1`), "/nonsense", "allowed fields are image, connection, write"},
			{with(docker, `"image":"alpine:3"`), "/image", "must be pinned by digest"},
			{with(docker, `"write":["{workspace}","relative"]`), "/write/1", "must be absolute, under ~"},
			{with(docker, `"read":["relative"]`), "/read/0", "must be absolute, under ~"},
			{with(docker, `"network":{"allow":["https://example.com"]}`), "/network/allow/0", "without a scheme or path"},
			{with(docker, `"limits":{"cpus":-1}`), "/limits/cpus", "must not be negative"},
			{with(docker, `"limits":{"pids":-1}`), "/limits/pids", "must not be negative"},
			{`{"image":"` + image + `"}`, "/provider/context", "must be the name of a Docker CLI context"},
			{with(docker, `"provider":{"context":"a b"}`), "/provider/context", "must be the name of a Docker CLI context"},
			{with(docker, `"provider":{"context":"default","nonsense":1}`), "/provider/nonsense", "allowed fields are context"},
		}},
		{"ssh", containerOf("ssh"), remote(``), []refusal{
			{with(remote(``), `"nonsense":1`), "/nonsense", "allowed fields are image, connection, write"},
			{remote(`"nonsense":1`), "/provider/nonsense", "allowed fields are host, user, port"},
			{remote(`"host":"-x"`), "/provider/host", "must be a host name or address"},
			{remote(`"user":"A B"`), "/provider/user", "must be a user name"},
			{remote(`"store_user":"A B"`), "/provider/store_user", "must be a user name"},
			{remote(`"store_user":"root"`), "/provider/store_user", "must be an account of its own"},
			{remote(`"port":70000`), "/provider/port", "between 1 and 65535"},
			{remote(`"identity":"key"`), "/provider/identity", "must be absolute or under ~"},
			{remote(`"network":"open"`), "/provider/network", "to enforce network.allow with the egress gateway"},
			{remote(`"host_key":"nope"`), "/provider/host_key", "as in known_hosts"},
			{with(remote(``), `"limits":{"cpus":2}`), "/limits", "can't enforce limits"},
			{with(remote(``), `"image":"`+image+`"`), "/image", "@sha256:" + pin},
		}},
		{"github connection", connectionOf("github"), `{}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are api_url, auth"},
			{`{"api_url":"github.example.com"}`, "/api_url", "must be an http(s) URL"},
			{`{"auth":"nonsense"}`, "/auth", "must be token or app"},
			{`{"app_id":"1"}`, "/app_id", "requires auth app"},
			{`{"auth":"app"}`, "/app_id", "requires app_id, numeric"},
			{`{"bot_app_id":"x"}`, "/bot_app_id", "must be numeric"},
			{`{"auth":"app","app_id":"1","app_api_url":"broker"}`, "/app_api_url", "must be an http(s) URL"},
			{`{"app_api_url":"https://broker.example.com"}`, "/app_api_url", "set auth"},
			{`{"git":"nonsense"}`, "/git", "must be owner or bot"},
			{`{"git":"bot"}`, "/git", "set bot_app_id"},
			{`{"attribution":"no"}`, "/attribution", "must be true or false"},
			{`{"git_permissions":{"workflows":"write"}}`, "/git_permissions", "set git"},
			{`{"git":"bot","bot_app_id":"1","git_permissions":{"Work Flows":"write"}}`, "/git_permissions/Work Flows", "GitHub permission names"},
			{`{"git":"bot","bot_app_id":"1","git_permissions":{"workflows":"all"}}`, "/git_permissions/workflows", "must be read, write or admin"},
		}},
		{"github", entryOf("github"), gh, []refusal{
			{with(gh, `"nonsense":1`), "/nonsense", "allowed fields are namespace, scope, repo"},
			{with(gh, `"namespace":"core.x"`), "/namespace", "outside core.*"},
			{with(gh, `"repo":"app"`), "/repo", "must be owner/name"},
			{with(gh, `"tracker":{"repo":"app","namespace":"n"}`), "/tracker/repo", "must be owner/name"},
			{with(gh, `"tracker":{"repo":"acme/app"}`), "/tracker/namespace", "must be the namespace"},
			{with(gh, `"admit":{"commenters":["octocat","a b"]}`), "/admit/commenters/1", "takes GitHub logins"},
			{with(gh, `"admit":{"authors":[]}`), "/admit/authors", "at least one association"},
			{with(gh, `"admit":{"authors":["FRIEND"]}`), "/admit/authors/0", "takes OWNER, MEMBER, COLLABORATOR"},
			{with(gh, `"labels":{"claimed":" "}`), "/labels/claimed", "must be nonempty names"},
			{with(gh, `"labels":{"skip":["backlog",""]}`), "/labels/skip/1", "must be nonempty names"},
			{with(gh, `"labels":{"require":[""]}`), "/labels/require/0", "must be nonempty names"},
			{with(gh, `"closed_horizon_hours":-1`), "/closed_horizon_hours", "must be 1-8760"},
			{with(gh, `"reconcile_seconds":-1`), "/reconcile_seconds", "must be 1-31536000"},
			{with(gh, `"branch_pattern":"agent"`), "/branch_pattern", "capturing the issue number"},
			{with(gh, `"preview_pattern":"("`), "/preview_pattern", "must be a regex"},
			{with(gh, `"projection":{"verify_seconds":1}`), "/projection/verify_seconds", "must be 10-86400"},
			{with(gh, `"failure_comment":{"text":" "}`), "/failure_comment/text", "must be 1-3000 characters"},
			{with(gh, `"base_branch":"a b"`), "/base_branch", "must be a branch name"},
			{with(gh, `"no_checks_minutes":-2`), "/no_checks_minutes", "-1 to disable"},
			{with(gh, `"workflows":["release.yml","release"]`), "/workflows/1", "such as release.yml"},
			{with(gh, `"read_repos":["acme/shared","shared"]`), "/read_repos/1", "as owner/name, such as acme/shared"},
			{with(gh, `"read_repos":["https://github.com/acme/shared"]`), "/read_repos/0", "as owner/name"},
			{with(gh, `"read_repos":["acme/shared.git"]`), "/read_repos/0", "as owner/name"},
			{with(gh, `"acknowledge_issues":true,"track_issues":false`), "/acknowledge_issues", "needs track_issues"},
			{with(gh, `"manage_webhook":true`), "/webhook_secret", "manage_webhook needs webhook_secret"},
			{with(gh, `"webhook_secret":"other"`), "/webhook_secret", "must name a selected secret"},
		}},
		{"github access", place{list: "scopes/0/bindings", at: "access/github", item: func(c json.RawMessage) map[string]any {
			b := executorBinding("shell")(json.RawMessage(`{"command":"true"}`))
			b["access"] = map[string]any{"github": c}
			return b
		}}, `{"repos":[{"repo":"acme/app","operations":["github.git.read"]}]}`, []refusal{
			{`{"repositories":[]}`, "/repositories", "allowed fields are repos"},
			{`{"repos":[{"repo":"app","operations":["github.git.read"]}]}`, "/repos/0/repo", "as owner/name, such as acme/shared"},
			{`{"repos":[{"repo":"acme/app","operations":["github.git.reads"]}]}`, "/repos/0/operations/0", "names of the GitHub extension's operations"},
		}},
		{"github route", routeOf("github"), `{}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are claim, drafts, authors"},
			{`{"claim":"nonsense"}`, "/claim", "must be issues, pull_requests or acknowledgements"},
			{`{"drafts":true}`, "/drafts", "applies only to claim pull_requests"},
			{`{"claim":"acknowledgements","authors":["octocat"]}`, "/authors", "applies only to claim issues"},
			{`{"authors":["octocat","a b"]}`, "/authors/1", "are GitHub logins"},
		}},
		{"slack connection", connectionOf("slack"), `{}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are api_url"},
			{`{"api_url":"slack.com"}`, "/api_url", "must be an http(s) URL"},
		}},
		{"slack", entryOf("slack"), sl, []refusal{
			{with(sl, `"nonsense":1`), "/nonsense", "allowed fields are namespace, scope, team"},
			{with(sl, `"namespace":""`), "/namespace", "outside core.*"},
			{with(sl, `"team":"acme"`), "/team", "must be a Slack team ID"},
			{with(sl, `"channels":[]`), "/channels", "must list 1-100 channel IDs"},
			{with(sl, `"channels":["C0MAIN","general"]`), "/channels/1", "must be Slack channel IDs"},
			{with(sl, `"channels":["C0MAIN","C0MAIN"]`), "/channels/1", "already in the list"},
			{with(sl, `"admit":{"authors":[]}`), "/admit/authors", "at least one kind of author"},
			{with(sl, `"admit":{"authors":["member","guest"]}`), "/admit/authors/1", "takes member, external"},
			{with(sl, `"admit":{"authors":["external"]}`), "/admit/authors", "must include"},
			{with(sl, `"direct_messages":{}`), "/direct_messages", "must list users or set anyone"},
			{with(sl, `"direct_messages":{"users":["ada"]}`), "/direct_messages/users/0", "must be Slack user IDs"},
			{with(sl, `"progress":{"enabled":true,"stop":["U0ADA"]}`), "/progress/stop/0", "must be slack:<user ID>"},
			{with(sl, `"progress":{"enabled":false,"stop":["slack:U0ADA"]}`), "/progress/stop", "needs progress enabled"},
			{with(sl, `"progress":{"enabled":true,"after_seconds":-1}`), "/progress/after_seconds", "between 0 and 86400"},
			{with(sl, `"progress":{"enabled":false,"after_seconds":1}`), "/progress/after_seconds", "needs progress enabled"},
			{with(sl, `"progress":{"enabled":true,"titles":{"finished":"x"}}`), "/progress/titles/finished", "keyed by the states done, failed"},
			{with(sl, `"progress":{"enabled":true,"titles":{"done":" "}}`), "/progress/titles/done", "one line of 1-150 characters"},
			{with(sl, `"progress":{"enabled":false,"titles":{"done":"x"}}`), "/progress/titles", "needs progress enabled"},
			{with(sl, `"feedback":{"enabled":true,"bindings":["a",""]}`), "/feedback/bindings/1", "must not be empty"},
			{with(sl, `"feedback":{"enabled":false,"bindings":["a"]}`), "/feedback/bindings", "needs feedback enabled"},
			{with(sl, `"failure_replies":{"enabled":false,"text":"x"}`), "/failure_replies", "need failure_replies enabled"},
			{with(sl, `"failure_replies":{"enabled":true,"text":" "}`), "/failure_replies/text", "must be 1-3000 characters"},
			{with(sl, `"failure_replies":{"enabled":true,"reasons":{"No Credit":"x"}}`), "/failure_replies/reasons/No Credit", "keyed by reason codes"},
			{with(sl, `"failure_replies":{"enabled":true,"reasons":{"auth":" "}}`), "/failure_replies/reasons/auth", "must be 1-3000 characters"},
			{with(sl, `"uploads":{"media_types":["*/*"],"max_bytes":-1}`), "/uploads/max_bytes", "must be 1-"},
			{with(sl, `"uploads":{"media_types":[]}`), "/uploads/media_types", "must list 1-100 media types"},
			{with(sl, `"uploads":{"media_types":["image/png","PNG"]}`), "/uploads/media_types/1", "must be lower-case media types"},
			{with(sl, `"projection":{"format":"html"}`), "/projection/format", "must be markdown or mrkdwn"},
			{with(sl, `"start":"never"`), "/start", "must be all or mention"},
			{with(sl, `"bot_user_id":"bot"`), "/bot_user_id", "must be a Slack user ID"},
			{with(sl, `"start":"mention"`), "/bot_user_id", "start mention needs bot_user_id"},
			{with(sl, `"claim_from":"yesterday"`), "/claim_from", "registration, all or an RFC 3339 time"},
			{with(sl, `"earlier_daemon_stopped_at":"yesterday"`), "/earlier_daemon_stopped_at", "must be an RFC 3339 time"},
			{with(sl, `"history_hours":-1`), "/history_hours", "must be 1-2160"},
			{with(sl, `"start_window_hours":-1`), "/start_window_hours", "within history_hours"},
			{with(sl, `"refresh_minutes":-1`), "/refresh_minutes", "must be 1-1440"},
			{with(sl, `"reconcile_seconds":-1`), "/reconcile_seconds", "within history_hours"},
			{with(sl, `"history_page_size":201`), "/history_page_size", "must be 1-200"},
			{with(sl, `"post":[{"binding":"","channels":["C0MAIN"]}]`), "/post/0/binding", "must name a binding"},
			{with(sl, `"post":[{"binding":"b0","channels":[]}]`), "/post/0/channels", "must list 1-100 channels"},
			{with(sl, `"post":[{"binding":"b0","channels":["C0OTHER"]}]`), "/post/0/channels/0", "only seen in a watched channel"},
			{with(sl, `"post":[{"binding":"b0","channels":["C0MAIN"],"follow_up":{"grants":[""]}}]`), "/post/0/follow_up/grants/0", "must not be empty"},
			{with(sl, `"identities":[{"binding":"b0"}]`), "/identities/0", "set a username"},
			{with(sl, `"identities":[{"binding":"b0","username":" x"}]`), "/identities/0/username", "without surrounding spaces"},
			{with(sl, `"identities":[{"binding":"b0","icon_emoji":"wrench"}]`), "/identities/0/icon_emoji", "between colons"},
			{with(sl, `"identities":[{"binding":"b0","icon_url":"http://example.com"}]`), "/identities/0/icon_url", "must be an https URL"},
			{with(sl, `"receiver":"nonsense"`), "/receiver", "must be socket, http or none"},
			{with(sl, `"signing_secret":"other"`), "/signing_secret", "must name a selected secret"},
		}},
		{"slack route", routeOf("slack"), `{}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are channels, direct_messages"},
			{`{"channels":["general"]}`, "/channels/0", "must be Slack channel IDs"},
		}},
		{"linear connection", connectionOf("linear"), `{}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are api_url, agent_account"},
			{`{"api_url":"linear"}`, "/api_url", "must be an http(s) URL"},
			{`{"agent_account":"a\nb"}`, "/agent_account", "on one line"},
		}},
		{"linear", entryOf("linear"), lin, []refusal{
			{with(lin, `"nonsense":1`), "/nonsense", "allowed fields are namespace, scope"},
			{with(lin, `"namespace":""`), "/namespace", "outside core.*"},
			{with(lin, `"teams":[]`), "/teams", "must list Linear team keys"},
			{with(lin, `"teams":["ENG","a b"]`), "/teams/1", "must list Linear team keys"},
			{with(lin, `"states":[" "]`), "/states", "must name state types"},
			{with(lin, `"labels":{"done":" "}`), "/labels/done", "must be nonempty names"},
			{with(lin, `"labels":{"skip":["a",""]}`), "/labels/skip/1", "must be nonempty names"},
			{with(lin, `"admit":{"authors":[]}`), "/admit/authors", "at least one kind of author"},
			{with(lin, `"admit":{"authors":["nobody"]}`), "/admit/authors/0", "admit.authors takes"},
			{with(lin, `"transitions":{"nonsense":"Todo"}`), "/transitions/nonsense", "keys are claimed, building"},
			{with(lin, `"transitions":{"review":" "}`), "/transitions/review", "names a workflow status"},
			{with(lin, `"closed_horizon_hours":-1`), "/closed_horizon_hours", "must be 1-8760"},
			{with(lin, `"reconcile_seconds":-1`), "/reconcile_seconds", "within closed_horizon_hours"},
			{with(lin, `"projection":{"verify_seconds":1}`), "/projection/verify_seconds", "must be 10-86400"},
			{with(lin, `"failure_comment":{"text":" "}`), "/failure_comment/text", "must be 1-3000 characters"},
			{with(lin, `"manage_webhook":true`), "/webhook_secret", "manage_webhook needs webhook_secret"},
			{with(lin, `"webhook_secret":"other"`), "/webhook_secret", "must name a selected secret"},
		}},
		{"linear route", routeOf("linear"), `{"match":{"team":["ENG"]}}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are match"},
			{`{"match":{"Bad Name":["x"]}}`, "/match/Bad Name", "keyed by attribute names"},
			{`{"match":{"team":[]}}`, "/match/team", "at least one value"},
			{`{"match":{"team":["ENG"," "]}}`, "/match/team/1", "not blank"},
		}},
		{"jira connection", connectionOf("jira"), `{"base_url":"https://acme.example.com","email":"a@example.com"}`, []refusal{
			{`{"base_url":"https://acme.example.com","email":"a@example.com","nonsense":1}`, "/nonsense", "allowed fields are base_url, auth"},
			{`{"email":"a@example.com"}`, "/base_url", "must be the site's http(s) URL"},
			{`{"base_url":"https://acme.example.com"}`, "/email", "basic auth needs the account's email"},
			{`{"base_url":"https://acme.example.com","auth":"nonsense"}`, "/auth", "must be basic or bearer"},
			{`{"base_url":"https://acme.example.com","auth":"bearer","agent_account":"a\nb"}`, "/agent_account", "on one line"},
		}},
		{"jira", entryOf("jira"), jr, []refusal{
			{with(jr, `"nonsense":1`), "/nonsense", "allowed fields are namespace, scope"},
			{with(jr, `"projects":["web 1"]`), "/projects/0", "must list Jira project keys"},
			{with(jr, `"projects":[]`), "/projects", "must list Jira project keys"},
			{with(jr, `"labels":{"claimed":"in progress"}`), "/labels/claimed", "cannot contain spaces"},
			{with(jr, `"jql":"a\nb"`), "/jql", "must be one line"},
			{with(jr, `"fields":["customfield_1","a b"]`), "/fields/1", "are field ids"},
		}},
		{"jira route", routeOf("jira"), `{}`, []refusal{{`{"nonsense":1}`, "/nonsense", "allowed fields are match"}}},
		{"bitbucket connection", connectionOf("bitbucket"), `{"username":"ada"}`, []refusal{
			{`{"username":"ada","nonsense":1}`, "/nonsense", "allowed fields are api_url, auth, username"},
			{`{"username":"ada","api_url":"bitbucket"}`, "/api_url", "must be an http(s) URL"},
			{`{}`, "/username", "basic auth needs"},
			{`{"auth":"nonsense"}`, "/auth", "must be basic or bearer"},
		}},
		{"bitbucket", entryOf("bitbucket"), bb, []refusal{
			{with(bb, `"nonsense":1`), "/nonsense", "allowed fields are namespace, scope, repo"},
			{with(bb, `"namespace":""`), "/namespace", "outside core.*"},
			{with(bb, `"repo":"app"`), "/repo", "must be workspace/slug"},
			{with(bb, `"tracker":{"namespace":"","keys":["ENG"]}`), "/tracker/namespace", "its entry's namespace"},
			{with(bb, `"tracker":{"namespace":"jira/web","keys":[]}`), "/tracker/keys", "project or team keys"},
			{with(bb, `"tracker":{"namespace":"jira/web","keys":["WEB","a b"]}`), "/tracker/keys/1", "project or team keys"},
			{with(bb, `"branch_pattern":"agent"`), "/branch_pattern", "capturing the issue key"},
			{with(bb, `"preview_pattern":"("`), "/preview_pattern", "must be a regex"},
			{with(bb, `"issue_ref":"x"`), "/issue_ref", "must contain {key}"},
			{with(bb, `"closed_horizon_hours":-1`), "/closed_horizon_hours", "must be 1-8760"},
			{with(bb, `"reconcile_seconds":-1`), "/reconcile_seconds", "within closed_horizon_hours"},
			{with(bb, `"base_branch":"a b"`), "/base_branch", "must be a branch name"},
			{with(bb, `"manage_webhook":true`), "/webhook_secret", "manage_webhook needs webhook_secret"},
			{with(bb, `"webhook_secret":"other"`), "/webhook_secret", "must name a selected secret"},
		}},
		{"human", entryWithoutSecrets("human"), gate(`"operations":["github.pr.create"]`), []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are responders, surfaces, gates"},
			{`{"responders":["operator:local","a b"]}`, "/responders/1", "a responder is kind:id"},
			{`{"surfaces":["fax"]}`, "/surfaces/0", "must be tui"},
			{gate(``), "/gates/0", "at least one of operations, kinds or bindings"},
			{gate(`"operations":["Bad Name"]`), "/gates/0/operations/0", "takes an operation name"},
			{gate(`"operations":["create_work"]`), "/gates/0/operations/0", "can't hold a builtin toolbelt operation"},
			{gate(`"operations":["human.ask"]`), "/gates/0/operations/0", "human's own operations"},
			{gate(`"kinds":["Bad Kind"]`), "/gates/0/kinds/0", "takes a Work kind"},
			{gate(`"bindings":["a b"]`), "/gates/0/bindings/0", "must be binding names"},
			{gate(`"operations":["a.b"],"for_bindings":["a b"]`), "/gates/0/for_bindings/0", "must be binding names"},
			{gate(`"for_bindings":["b0"]`), "/gates/0/for_bindings", "needs operations"},
			{gate(`"kinds":["a.b"],"input":{"x":1}`), "/gates/0/input", "needs operations"},
			{gate(`"kinds":["a.b"],"valid_for":"5m"`), "/gates/0/valid_for", "needs operations"},
			{gate(`"kinds":["a.b"],"fields":{"x":""}`), "/gates/0/fields", "needs operations"},
			{gate(`"operations":["a.b"],"responders":["a b"]`), "/gates/0/responders/0", "a responder is kind:id"},
			{gate(`"operations":["a.b"],"timeout":"soon"`), "/gates/0/timeout", "from 1m to 8760h"},
			{gate(`"operations":["a.b"],"valid_for":"48h"`), "/gates/0/valid_for", "from 1m to 24h"},
			{gate(`"operations":["a.b"],"label":"a\nb"`), "/gates/0/label", "must be one line"},
			{gate(`"operations":["a.b"],"fields":{"x":"a\nb"}`), "/gates/0/fields/x", "one line of at most"},
			{gate(`"operations":["a.b"],"confirm":"maybe"`), "/gates/0/confirm", "must be approve or refuse"},
			{gate(`"operations":["a.b"],"escalate":{"responders":[]}`), "/gates/0/escalate/responders", "must name who"},
			{gate(`"operations":["a.b"],"escalate":{"responders":["a b"]}`), "/gates/0/escalate/responders/0", "a responder is kind:id"},
			{gate(`"operations":["a.b"],"escalate":{"responders":["operator"],"timeout":"soon"}`), "/gates/0/escalate/timeout", "from 1m to 8760h"},
			{gate(`"operations":["a.b"],"timeout":"8760h","escalate":{"responders":["operator"]}`), "/gates/0/escalate/timeout", "together must be at most 8760h"},
		}},
		{"human with a secret", entryOf("human"), "", []refusal{{`{}`, "", "takes no secrets; remove its secret_names"}}},
		{"human route", routeOf("human"), `{}`, []refusal{{`{"nonsense":1}`, "/nonsense", "takes no config"}}},
		{"introspection", entryWithoutSecrets("introspection"), `{"sweep":{"cron":"0 6 * * *"}}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are notes, sweep, triage"},
			{`{"notes":["a","core.x"]}`, "/notes/1", "not starting core."},
			{`{"sweep":{"cron":"daily"}}`, "/sweep/cron", "standard five-field schedule"},
			{`{"sweep":{"cron":"0 6 * * *","time_zone":"Mars"}}`, "/sweep/time_zone", "IANA time zone name"},
			{`{"sweep":{"cron":"0 6 * * *","land":"nonsense"}}`, "/sweep/land", "must be pr or push"},
			{`{"sweep":{"cron":"0 6 * * *","remote":"a b"}}`, "/sweep/remote", "without spaces"},
			{`{"sweep":{"cron":"0 6 * * *","guide":"a\nb"}}`, "/sweep/guide", "on one line"},
			{`{"sweep":{"cron":"0 6 * * *","rules":["CLAUDE.md",""]}}`, "/sweep/rules/1", "must be files' paths"},
			{`{"sweep":{"cron":"0 6 * * *","file_issues":true}}`, "/sweep/file_issues", "is a triage setting"},
			{`{"triage":{"cron":"0 6 * * *","rules":["CLAUDE.md"]}}`, "/triage/rules", "is a sweep setting"},
			{`{"triage":{"cron":"0 6 * * *","guide":"x"}}`, "/triage/guide", "is a sweep setting"},
			{`{"host_watch":{"interval_seconds":1}}`, "/host_watch/interval_seconds", "at least 5"},
			{`{"host_watch":{"load":-1}}`, "/host_watch/load", "must not be negative"},
			{`{"host_watch":{"memory":101}}`, "/host_watch/memory", "0 to 100"},
			{`{"host_watch":{"disk":101}}`, "/host_watch/disk", "0 to 100"},
			{`{"host_watch":{"disks":["/",""]}}`, "/host_watch/disks/1", "is a path"},
		}},
		{"introspection with a secret", entryOf("introspection"), "", []refusal{{`{}`, "", "takes no secrets; remove its secret_names"}}},
		{"introspection route", routeOf("introspection"), `{}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are work"},
			{`{"work":"nonsense"}`, "/work", "must be report, sweep, triage or fix"},
		}},
		{"posthog connection", connectionOf("posthog"), `{}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are host, distinct_id"},
			{`{"host":"posthog"}`, "/host", "must be an http(s) ingestion host"},
			{`{"distinct_id":"a\nb"}`, "/distinct_id", "must be one line"},
		}},
		{"posthog", entryWithoutSecrets("posthog"), `{}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are turns, telemetry_events, records"},
			{`{"records":["*","a*b"]}`, "/records/1", "takes a record name, a family"},
		}},
		{"observe", entryWithoutSecrets("observe"), `{"sources":[{"name":"a","reporters":["b0"]}]}`, []refusal{
			{`{"sources":[{"name":"a","reporters":["b0"]}],"nonsense":1}`, "/nonsense", "allowed fields are sources"},
			{`{}`, "/sources", "at least one source"},
			{`{"sources":[{"name":"A B","reporters":["b0"]}]}`, "/sources/0/name", "lower case letters"},
			{`{"sources":[{"name":"a","reporters":["b0"]},{"name":"a","reporters":["b0"]}]}`, "/sources/1/name", "another source has this name"},
			{`{"sources":[{"name":"a"}]}`, "/sources/0/reporters", "at least one binding"},
			{`{"sources":[{"name":"a","reporters":["b0",""]}]}`, "/sources/0/reporters/1", "must be a binding name"},
		}},
		{"observe with a secret", entryOf("observe"), "", []refusal{{`{"sources":[{"name":"a","reporters":["b0"]}]}`, "", "takes no secrets; remove its secret_names"}}},
		{"observe route", routeOf("observe"), `{"source":"a"}`, []refusal{
			{`{"source":"a","nonsense":1}`, "/nonsense", "allowed fields are source"},
			{`{}`, "/source", "must name the source"},
		}},
		{"email connection", connectionOf("email"), `{"username":"a@acme.example","imap":{"host":"imap.example.com"},"smtp":{"host":"smtp.example.com"}}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are username, imap, smtp, platform"},
			{`{"username":"a","imap":{"host":"imap.example.com","security":"none"},"smtp":{"host":"smtp.example.com"}}`, "/imap/security", "in the clear"},
			{`{"username":"a","imap":{"host":"imap.example.com"},"smtp":{"host":"smtp.example.com","port":99999}}`, "/smtp/port", "must be from 1 to 65535"},
			{`{"platform":{"url":"http://mail.example.com"}}`, "/platform/url", "must be an https URL"},
		}},
		{"email", entryOf("email"), `{"namespace":"email/a","scope":"s","addresses":["a@acme.example"],"admit":{"authors":["acme.example"]}}`, []refusal{
			{`{"namespace":"email/a","scope":"s","addresses":["a@acme.example"]}`, "/admit/authors", "must list who is heard"},
			{`{"namespace":"email/a","scope":"s","addresses":["acme"],"admit":{"authors":["acme.example"]}}`, "/addresses/0", "must be a plain email address"},
			{`{"namespace":"email/a","scope":"s","addresses":["a@acme.example"],"admit":{"authors":["acme.example","@"]}}`, "/admit/authors/1", "takes addresses"},
		}},
		{"email route", routeOf("email"), `{}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are addresses"},
			{`{"addresses":["acme"]}`, "/addresses/0", "must be a plain email address"},
		}},
		{"sns", entryOf("sns"), `{"scope":"s","webhook_secret":"key"}`, []refusal{
			{`{"scope":"s","webhook_secret":"key","nonsense":1}`, "/nonsense", "allowed fields are scope, webhook_secret"},
			{`{"scope":"s"}`, "/webhook_secret", "must name one of the entry's secret_names"},
			{`{"scope":"s","webhook_secret":"other"}`, "/webhook_secret", "must be one of the entry's secret_names"},
		}},
		{"sns route", routeOf("sns"), `{}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are triggers"},
			{`{"triggers":["alarm","nonsense"]}`, "/triggers/1", "must be alarm or message"},
		}},
		{"webhook", entryOf("webhook"), hook, []refusal{
			{with(hook, `"nonsense":1`), "/nonsense", "allowed fields are scope, webhook_secret, hooks"},
			{with(hook, `"webhook_secret":""`), "/webhook_secret", "must name one of the entry's secret_names"},
			{with(hook, `"webhook_secret":"other"`), "/webhook_secret", "must be one of the entry's secret_names"},
			{with(hook, `"hooks":[]`), "/hooks", "at least one hook"},
			{with(hook, `"hooks":[{"name":"A B"}]`), "/hooks/0/name", "must be lower case letters"},
			{with(hook, `"hooks":[{"name":"a"},{"name":"a"}]`), "/hooks/1/name", "another hook has this name"},
			{with(hook, `"hooks":[{"name":"a","delivery_key":"id"}]`), "/hooks/0/delivery_key", "must be header:<name> or body:<JSON pointer>"},
			{with(hook, `"hooks":[{"name":"a","correlation_key":"body:id"}]`), "/hooks/0/correlation_key", "must have a JSON pointer after body:"},
			{with(hook, `"hooks":[{"name":"a","version":-1}]`), "/hooks/0/version", "must not be negative"},
			{with(hook, `"hooks":[{"name":"a","fan_out":["x","A B"]}]`), "/hooks/0/fan_out/1", "must be lower case letters"},
			{with(hook, `"hooks":[{"name":"a","fan_out":["x","x"]}]`), "/hooks/0/fan_out/1", "already in fan_out"},
			{with(hook, `"hooks":[{"name":"a","fan_out":["a","b","c","d","e"]}]`), "/hooks/0/fan_out", "at most 4 targets"},
			{sign(`"header":"X-Sig"`), "/hooks/0/signature/secret", "needs the secret the sender signs with"},
			{sign(`"secret":"other","header":"X-Sig"`), "/hooks/0/signature/secret", "must be one of the entry's secret_names"},
			{sign(`"secret":"key","header":"a b"`), "/hooks/0/signature/header", "must be the name of the header"},
			{sign(`"secret":"key","header":"X-Sig","algorithm":"md5"`), "/hooks/0/signature/algorithm", "must be hmac-sha256"},
			{sign(`"secret":"key","header":"X-Sig","encoding":"rot13"`), "/hooks/0/signature/encoding", "must be hex or base64"},
			{sign(`"secret":"key","header":"X-Sig","prefix":"a b"`), "/hooks/0/signature/prefix", "without commas or spaces"},
			{sign(`"secret":"key","header":"X-Sig","signed":"{nonsense}"`), "/hooks/0/signature/signed", "takes only {body}"},
			{sign(`"secret":"key","header":"X-Sig","signed":"x"`), "/hooks/0/signature/signed", "must hold {body} once"},
			{sign(`"secret":"key","header":"X-Sig","signed":"{timestamp}{body}"`), "/hooks/0/signature/timestamp", "needs timestamp"},
			{sign(`"secret":"key","header":"X-Sig","tolerance_seconds":5`), "/hooks/0/signature/tolerance_seconds", "needs timestamp"},
			{sign(`"secret":"key","header":"X-Sig","timestamp":"header:X-Ts"`), "/hooks/0/signature/timestamp", "put {timestamp} in signed"},
			{sign(`"secret":"key","header":"X-Sig","timestamp":"nonsense"`), "/hooks/0/signature/timestamp", "must be header:<name>"},
			{sign(`"secret":"key","header":"X-Sig","signed":"{timestamp}{body}","timestamp":"header:X-Ts","tolerance_seconds":-1`), "/hooks/0/signature/tolerance_seconds", "must be 1 to 86400"},
		}},
		{"webhook route", routeOf("webhook"), `{}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are hooks, targets"},
			{`{"hooks":["a","A B"]}`, "/hooks/1", "hooks must be names of lower case letters"},
			{`{"targets":["A B"]}`, "/targets/0", "targets must be names of lower case letters"},
		}},
		{"otlp", entryOf("otlp"), `{"endpoint":"https://collector.example.com:4318"}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are endpoint, traces"},
			{`{"endpoint":"collector"}`, "/endpoint", "http or https URL with a host"},
			{`{"traces_endpoint":"http://collector.example.com"}`, "/traces_endpoint", "use https, or set insecure"},
			{`{"headers":{"A B":"key"}}`, "/headers/A B", "keyed by header names"},
			{`{"headers":{"Authorization":"other"}}`, "/headers/Authorization", "one of the entry's secret_names"},
		}},
		{"aws connection", connectionOf("aws"), `{"region":"eu-west-2"}`, []refusal{
			{`{"region":"eu-west-2","nonsense":1}`, "/nonsense", "allowed fields are region, endpoint"},
			{`{}`, "/region", "such as eu-west-2"},
			{`{"region":"eu-west-2","endpoint":"sts"}`, "/endpoint", "must be an http or https URL"},
			{`{"region":"eu-west-2","run_endpoint":"sts"}`, "/run_endpoint", "must be an http or https URL"},
		}},
		{"aws", entryWithoutSecrets("aws"), aws, []refusal{
			{with(aws, `"nonsense":1`), "/nonsense", "allowed fields are accounts, roles"},
			{with(aws, `"accounts":[]`), "/accounts", "must list the AWS accounts"},
			{with(aws, `"accounts":["111122223333","12"]`), "/accounts/1", "must be a 12-digit AWS account ID"},
			{with(aws, `"accounts":["444455556666"]`), "/roles/0/arn", "add its account there"},
			{with(aws, `"roles":[]`), "/roles", "at least one role"},
			{with(aws, `"roles":[`+awsRole+`,`+awsRole+`]`), "/roles/1/name", "another role has this name"},
			{role(`"name":"A B"`), "/roles/0/name", "must be a lower-case letter"},
			{role(`"arn":"read"`), "/roles/0/arn", "must be an IAM role's ARN"},
			{role(`"for_bindings":[]`), "/roles/0/for_bindings", "must list the bindings"},
			{role(`"duration":"1m"`), "/roles/0/duration", "from 15m to 12h"},
			{role(`"external_id":"a b"`), "/roles/0/external_id", "as STS takes it"},
		}},
		{"aws with a secret", entryOf("aws"), "", []refusal{{aws, "", "takes no secrets: remove its secret_names"}}},
		{"aws-s3", s3Destinations, s3, []refusal{
			{with(s3, `"nonsense":1`), "/nonsense", "allowed fields are bucket, region"},
			{with(s3, `"bucket":"A"`), "/bucket", "must be a valid S3 bucket name"},
			{with(s3, `"region":""`), "/region", "such as eu-west-2"},
			{with(s3, `"prefix":"/a"`), "/prefix", "no leading slash"},
			{with(s3, `"endpoint":"s3"`), "/endpoint", "must be an http(s) URL"},
			{with(s3, `"bucket":"my.backups"`), "/endpoint", "needs an endpoint"},
		}},
		{"pagerduty connection", beside(incidents, connectionOf("pagerduty")), `{}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are"},
			{`{"api_url":"pagerduty"}`, "/api_url", "must be an http or https URL"},
			{`{"from":"ada"}`, "/from", "must be an email address"},
		}},
		{"pagerduty", beside(incidents, entryOf("pagerduty")), `{"scope":"s"}`, []refusal{
			{`{"scope":"s","nonsense":1}`, "/nonsense", "allowed fields are scope"},
			{`{"scope":"s","namespace":"x"}`, "/namespace", "must be pagerduty or begin with pagerduty/"},
			{`{"scope":"s","webhook_secret":"other"}`, "/webhook_secret", "must be one of the entry's secret_names"},
			{`{"scope":"s","interval_seconds":1}`, "/interval_seconds", "at least 60"},
		}},
		{"pagerduty route", beside(incidents, routeOf("pagerduty")), `{}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are urgencies"},
			{`{"urgencies":["high","nonsense"]}`, "/urgencies/1", "must be high or low"},
		}},
		{"sentry connection", beside(incidents, connectionOf("sentry")), `{}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are api_url"},
			{`{"api_url":"sentry"}`, "/api_url", "must be an http or https URL"},
		}},
		{"sentry", beside(incidents, entryOf("sentry")), `{"scope":"s","org":"acme"}`, []refusal{
			{`{"scope":"s","org":"acme","nonsense":1}`, "/nonsense", "allowed fields are scope, org"},
			{`{"scope":"s"}`, "/org", "must be the organization's slug"},
			{`{"scope":"s","org":"acme","namespace":"x"}`, "/namespace", "must be sentry or begin with sentry/"},
			{`{"scope":"s","org":"acme","webhook_secret":"other"}`, "/webhook_secret", "must be one of the entry's secret_names"},
			{`{"scope":"s","org":"acme","interval_seconds":1}`, "/interval_seconds", "at least 60"},
		}},
		{"sentry route", beside(incidents, routeOf("sentry")), `{}`, []refusal{
			{`{"nonsense":1}`, "/nonsense", "allowed fields are triggers, levels"},
			{`{"triggers":["nonsense"]}`, "/triggers/0", "must be opened, regressed or alert"},
		}},
		{"mcp-event route", routeOf("mcp-event"), `{}`, []refusal{{`{"nonsense":1}`, "/nonsense", "allowed fields are entries, events"}}},
	} {
		t.Run(p.name, func(t *testing.T) { checkRefusals(t, p.at, p.accepted, p.refusals) })
	}
}

// TestTunnelConfigRefusalsSayWhy is TestConfigRefusalsSayWhy for the tunnels, of
// which a document has one.
func TestTunnelConfigRefusalsSayWhy(t *testing.T) {
	releaseLayout(t)
	for provider, refusals := range map[string][]refusal{
		"ngrok": {
			{`{}`, "", ""},
			{`{"nonsense":1}`, "/nonsense", "allowed fields are binary, domain"},
			{`{"hostname":"https://hooks.example.com"}`, "/hostname", "allowed fields are binary, domain"},
		},
		"cloudflared": {
			{`{}`, "", ""},
			{`{"nonsense":1}`, "/nonsense", "allowed fields are binary, name, hostname"},
			{`{"domain":"hooks.example.com"}`, "/domain", "allowed fields are binary, name, hostname"},
			{`{"name":"hooks"}`, "/hostname", "needs both name and hostname"},
			{`{"hostname":"https://hooks.example.com"}`, "/name", "needs both name and hostname"},
			{`{"name":"hooks","hostname":"hooks"}`, "/hostname", "its public https URL"},
		},
	} {
		t.Run(provider, func(t *testing.T) {
			for _, r := range refusals {
				const at = "settings/webhooks/tunnel"
				var got []string
				for _, d := range diagnose(t, "", at, map[string]any{"provider": provider, "config": json.RawMessage(r.config)}) {
					got = append(got, d.Path+"  "+d.Message)
				}
				if r.why == "" && len(got) != 0 || r.why != "" && (len(got) != 1 || !strings.HasPrefix(got[0], at+"/config"+r.path+"  ") || !strings.Contains(got[0], r.why)) {
					t.Errorf("%s: shown %q, want %q at %q", r.config, got, r.why, r.path)
				}
			}
		})
	}
}
