// Package github is the first-party GitHub extension: an ingress pair (push
// webhooks and reconcile scans) that normalizes issues, comments, reviews,
// checks, merges, closes and reopenings into canonical observations; a
// deterministic route handler holding the opt-in/skip claim policy; and a
// projector that converges claim/status labels and marked comments from durable
// Work state. Labels are projections: the runtime never reads them as state.
//
// It depends only on public contracts. Credentials are resolved lazily through
// an injected secret function and never form identity, payloads or errors.
package github

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// Type is the registered connection, extension and route handler name.
const Type = "github"

// Connection secret names (keys of a connection's secret_refs).
const (
	SecretToken         = "token"
	SecretAppPrivateKey = "app_private_key"
	SecretBotPrivateKey = "bot_private_key"
	// SecretWebhook verifies the deliveries to the connection's own
	// webhook route (POST /github/<connection>), for a sender with one URL
	// for every repository: a GitHub App's or an organisation's webhook.
	SecretWebhook = "webhook_secret"
)

var (
	repoPattern  = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	idPattern    = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	digitPattern = regexp.MustCompile(`^[0-9]{1,20}$`)
	// brokerIDPattern is an App ID as a broker knows a daemon by.
	brokerIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
	// permissionPattern is a GitHub App permission's name.
	permissionPattern = regexp.MustCompile(`^[a-z][a-z_]{0,62}$`)
	// workflowPattern is a workflow file's name in .github/workflows.
	workflowPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}\.ya?ml$`)
)

// ConnectionConfig is the nonsecret config of a `github` connection. Token
// auth reads secret `token` (use `cmd:gh auth token` for the gh CLI login);
// app auth reads `app_private_key`. An optional bot App performs writes.
// Git is who git works as in the runs of the connection's repositories:
// GitOwner (the default) leaves the operator's own credentials and
// identity; GitBot pushes with tokens the App mints and commits as its bot
// user, and needs an App (auth app, or a bot App).
//
// AppAPIURL sends the calls that authenticate as the App itself (its
// installation on a repository, minting an installation token and GET
// /app) to a broker the operator runs instead of api_url. The broker holds
// the App's private key; the connection's key secrets are then the
// daemon's own keys, which the broker registered, and app_id and
// bot_app_id are the IDs the broker knows them by. Everything else
// (installation tokens, scoping, revocation) is GitHub's as before.
//
// GitPermissions are what the operator adds to every git token the
// connection mints (github.git.credential), on top of contents: write and
// what the binding's granted operations need: GitHub's repository
// permission names and levels ({"workflows": "write"}). They widen the
// token and never narrow it, and like the rest each is left out of the
// token when the App's installation doesn't hold it (doctor warns
// git_permission_missing). A binding gets its own by naming its own
// connection. They need git "bot", the only setting that mints tokens.
//
// Attribution false leaves out the line at the end of the comments, reviews,
// issues and PR descriptions written as the connection that says Open Conduit
// wrote them. Left out, it is there: under the operator's own login nothing
// else a reader can see tells an agent's words from theirs.
type ConnectionConfig struct {
	APIURL         string            `json:"api_url,omitempty"`
	Auth           string            `json:"auth,omitempty"`
	AppID          string            `json:"app_id,omitempty"`
	BotAppID       string            `json:"bot_app_id,omitempty"`
	AppAPIURL      string            `json:"app_api_url,omitempty"`
	Git            string            `json:"git,omitempty"`
	GitPermissions map[string]string `json:"git_permissions,omitempty"`
	Attribution    *bool             `json:"attribution,omitempty"`
}

// Brokered reports whether the connection's App calls go to a broker
// (app_api_url) rather than GitHub.
func (c ConnectionConfig) Brokered() bool { return c.AppAPIURL != "" }

// AppAPI is where the calls that authenticate as the App go: the broker
// when app_api_url is set, else GitHub's API.
func (c ConnectionConfig) AppAPI() string {
	if c.AppAPIURL != "" {
		return c.AppAPIURL
	}
	return c.APIURL
}

// Who git works as (ConnectionConfig.Git).
const (
	GitOwner = "owner"
	GitBot   = "bot"
)

func strict(data []byte, out any) error {
	if len(bytes.TrimSpace(data)) == 0 {
		data = []byte("{}")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	if d.More() {
		return errors.New("trailing data")
	}
	return nil
}

// What a refused config is of, before what is wrong with it.
var (
	errConnection = errors.New("github connection")
	errExtension  = errors.New("github extension")
	errRoute      = errors.New("github route")
)

// ParseConnection decodes and defaults connection config. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseConnection(data []byte) (ConnectionConfig, error) {
	var c ConnectionConfig
	if err := extension.DecodeConfig(data, &c); err != nil {
		return c, fmt.Errorf("%w: %w", errConnection, err)
	}
	ce := &extension.ConfigError{}
	if c.APIURL == "" {
		c.APIURL = "https://api.github.com"
	}
	c.APIURL = strings.TrimRight(c.APIURL, "/")
	if c.Auth == "" {
		c.Auth = "token"
	}
	if !httpURL(c.APIURL) {
		ce.Add("/api_url", "invalid_url", "api_url must be an http(s) URL without credentials")
	}
	app := c.Auth == "app" || c.BotAppID != ""
	appID, idRule := digitPattern, "numeric"
	if c.AppAPIURL != "" {
		c.AppAPIURL = strings.TrimRight(c.AppAPIURL, "/")
		if !httpURL(c.AppAPIURL) || strings.ContainsAny(c.AppAPIURL, "?#") {
			ce.Add("/app_api_url", "invalid_url", "app_api_url must be an http(s) URL without credentials, a query or a fragment")
		}
		if !app {
			ce.Add("/app_api_url", "app_required", `app_api_url brokers a GitHub App's calls: set auth "app" or bot_app_id`)
		}
		appID, idRule = brokerIDPattern, "the ID the broker knows this daemon by (letters, digits and _.:-)"
	}
	switch c.Auth {
	case "token":
		if c.AppID != "" {
			ce.Add("/app_id", "app_required", "app_id requires auth app")
		}
	case "app":
		if !appID.MatchString(c.AppID) {
			ce.Add("/app_id", "invalid_app_id", "auth app requires app_id, "+idRule)
		}
	default:
		ce.Add("/auth", "unknown_auth", "auth must be token or app")
	}
	if c.BotAppID != "" && !appID.MatchString(c.BotAppID) {
		ce.Add("/bot_app_id", "invalid_app_id", "bot_app_id must be "+idRule)
	}
	switch c.Git {
	case "":
		c.Git = GitOwner
	case GitOwner:
	case GitBot:
		if !app {
			ce.Add("/git", "app_required", `git "bot" pushes and commits as a GitHub App: set bot_app_id (or auth "app")`)
		}
	default:
		ce.Add("/git", "unknown_git", "git must be owner or bot")
	}
	if len(c.GitPermissions) > 0 && c.Git == GitOwner {
		ce.Add("/git_permissions", "bot_required", `git_permissions are added to the tokens git "bot" mints: set git "bot"`)
	}
	for _, name := range slices.Sorted(maps.Keys(c.GitPermissions)) {
		at := extension.ConfigPointer("git_permissions", name)
		if !permissionPattern.MatchString(name) {
			ce.Add(at, "unknown_permission", "git_permissions is keyed by GitHub permission names (lower case and _, as in workflows or pull_requests)")
		}
		if levels[c.GitPermissions[name]] == 0 {
			ce.Add(at, "unknown_level", "a git permission must be read, write or admin")
		}
	}
	return c, ce.RefusedAs(errConnection)
}

// httpURL reports whether s is an absolute http(s) URL without credentials.
func httpURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") && u.User == nil
}

// ValidateConnection is the config.Registry connection validator.
func ValidateConnection(data json.RawMessage) error {
	_, err := ParseConnection(data)
	return err
}

// Labels are the projected and admission labels.
type Labels struct {
	Claimed   string   `json:"claimed,omitempty"`
	Scheduled string   `json:"scheduled,omitempty"`
	Help      string   `json:"help,omitempty"`
	Review    string   `json:"review,omitempty"`
	Done      string   `json:"done,omitempty"`
	Skip      []string `json:"skip,omitempty"`
	Require   []string `json:"require,omitempty"`
}

// DefaultLabels are the labels a scope uses unless it names its own.
func DefaultLabels() Labels {
	return Labels{Claimed: "agent-in-progress", Scheduled: "scheduled", Help: "agent-needs-help",
		Review: "ready-for-review", Done: "might-be-done", Skip: []string{"backlog", "human", "milestone"}}
}

func (l Labels) merge(base Labels) Labels {
	pick := func(a, b string) string {
		if a != "" {
			return a
		}
		return b
	}
	out := Labels{Claimed: pick(l.Claimed, base.Claimed), Scheduled: pick(l.Scheduled, base.Scheduled),
		Help: pick(l.Help, base.Help), Review: pick(l.Review, base.Review), Done: pick(l.Done, base.Done),
		Skip: l.Skip, Require: l.Require}
	if out.Skip == nil {
		out.Skip = base.Skip
	}
	return out
}

// Backlog is the skip label that puts a new issue on the backlog: the one
// named backlog when it is configured, else the first skip label ("" when
// none is, so nothing keeps an issue back).
func (l Labels) Backlog() string {
	for _, s := range l.Skip {
		if strings.EqualFold(s, "backlog") {
			return s
		}
	}
	if len(l.Skip) > 0 {
		return l.Skip[0]
	}
	return ""
}

// Statuses are the projected status labels; they are excluded from issue
// observations so status projection never generates input.
func (l Labels) Statuses() []string { return []string{l.Help, l.Review, l.Done} }

// Status maps a projected status name onto its label.
func (l Labels) Status(status string) string {
	switch status {
	case "help":
		return l.Help
	case "review":
		return l.Review
	case "done":
		return l.Done
	}
	return ""
}

// Tracker names a shared issue tracker repository whose issues PRs here
// reference as owner/repo#N.
type Tracker struct {
	Repo      string `json:"repo"`
	Namespace string `json:"namespace"`
}

// Projection controls label/comment convergence.
type Projection struct {
	Disabled      bool `json:"disabled,omitempty"`
	VerifySeconds int  `json:"verify_seconds,omitempty"`
	DryRun        bool `json:"dry_run,omitempty"`
}

// ExtensionConfig is the opaque config of a `github` extension entry.
type ExtensionConfig struct {
	Namespace string   `json:"namespace"`
	Scope     string   `json:"scope"`
	Repo      string   `json:"repo"`
	Tracker   *Tracker `json:"tracker,omitempty"`
	// TrackIssues=false observes only PRs/comments/reviews/checks (a code repo
	// whose issues live in a shared tracker).
	TrackIssues        *bool   `json:"track_issues,omitempty"`
	Labels             *Labels `json:"labels,omitempty"`
	ClosedHorizonHours int     `json:"closed_horizon_hours,omitempty"`
	// ReconcileSeconds is how often this entry reconciles, 1 to 31536000
	// (default settings.reconcile_seconds, or pollInterval when that is
	// unset too and the host has no webhook listener).
	ReconcileSeconds int        `json:"reconcile_seconds,omitempty"`
	BranchPattern    *string    `json:"branch_pattern,omitempty"`
	PreviewPattern   *string    `json:"preview_pattern,omitempty"`
	Projection       Projection `json:"projection,omitempty"`
	// FailureComment is what the entry says on an issue or PR whose agent
	// failed and won't try again.
	FailureComment FailureComment `json:"failure_comment,omitempty"`
	// WebhookSecret names a selected scope secret used to verify deliveries.
	WebhookSecret string `json:"webhook_secret,omitempty"`
	// ManageWebhook lets the host create or re-point the repository's
	// webhook at the listener's public URL (needs hook admin permission).
	ManageWebhook bool `json:"manage_webhook,omitempty"`
	// BaseBranch is the branch PRs target (default: the repository's).
	BaseBranch string `json:"base_branch,omitempty"`
	// NoChecksMinutes is how long a PR head with no checks at all waits
	// before the agent hears none ran (default 10; -1 disables).
	NoChecksMinutes int `json:"no_checks_minutes,omitempty"`
	// TrackPullRequests also observes everything about each PR (its state,
	// comments, reviews, checks and conflicts) under the PR's own key
	// (`pull_request/N`), which a route
	// with `claim: pull_requests` claims as Work of its own, alongside any
	// Work that owns the PR's issue.
	TrackPullRequests bool `json:"track_pull_requests,omitempty"`
	// AcknowledgeIssues also observes a copy of each newly opened issue
	// under its own key (`issue/N/ack`), which a route with
	// `claim: acknowledgements` claims as Work of its own when the issue's
	// author is one admit.authors doesn't admit. The copy never owns the
	// issue's key, so the issue can still be claimed.
	AcknowledgeIssues bool `json:"acknowledge_issues,omitempty"`
	// Admit is who may start Work by opening an issue or a PR, and whose
	// comments its agent hears (default: the repository's owner, members
	// and collaborators, never a fork).
	Admit *Admit `json:"admit,omitempty"`
	// Workflows are the workflow files (`release.yml`) github.workflow.run
	// may start in the repository; none by default.
	Workflows []string `json:"workflows,omitempty"`
	// ReadRepos are the other repositories (owner/name) that the runs of this
	// entry's Work may read, and those of Work in another scope whose binding
	// grants the entry's repository on its connection: git may fetch from them,
	// with git "bot", and the operations that read a repository without a
	// checkout take them (Tools.readSource). None by default, because someone
	// who can start an agent there may not be allowed to see them.
	ReadRepos []string `json:"read_repos,omitempty"`
}

// Admit widens or narrows who may start Work and who its agent hears.
// Authors are GitHub author associations (OWNER, MEMBER, COLLABORATOR,
// CONTRIBUTOR, FIRST_TIME_CONTRIBUTOR, FIRST_TIMER, MANNEQUIN, NONE), or "*"
// for anyone; Forks lets a PR from a fork start Work, or join its issue's,
// too. Commenters are logins (a bot's included), or "*" for anyone, whose
// comments and reviews are heard as well as those of the people Authors
// admits; they start no Work.
type Admit struct {
	Authors    []string `json:"authors,omitempty"`
	Forks      bool     `json:"forks,omitempty"`
	Commenters []string `json:"commenters,omitempty"`
}

// DefaultAdmitAuthors are the associations admitted when admit.authors is
// not set: people the repository's owner already trusts with it.
var DefaultAdmitAuthors = []string{"OWNER", "MEMBER", "COLLABORATOR"}

// CollaboratorAssociation is the association write or admin permission on
// the repository counts as.
const CollaboratorAssociation = "COLLABORATOR"

// AnyAuthor in admit.authors admits every author, and in admit.commenters
// every commenter.
const AnyAuthor = "*"

var associations = []string{"OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR", "FIRST_TIMER", "MANNEQUIN", "NONE"}

// Settings is a parsed, defaulted extension entry.
type Settings struct {
	Namespace, Scope, Repo     string
	TrackerRepo, TrackerNS     string
	SharedTracker, TrackIssues bool
	Labels                     Labels
	ClosedHorizon              time.Duration
	// Reconcile is the entry's own reconcile interval; zero is the host's.
	Reconcile       time.Duration
	Branch, Preview *regexp.Regexp
	Projection      Projection
	FailureComment  FailureComment
	VerifyInterval  time.Duration
	WebhookSecret   string
	ManageWebhook   bool
	BaseBranch      string
	NoChecks        time.Duration
	TrackPulls      bool
	AckIssues       bool
	// Authors are the admitted author associations (upper case, or
	// AnyAuthor); Forks admits PRs from forks; Commenters are the logins
	// (or AnyAuthor) heard besides.
	Authors    []string
	Forks      bool
	Commenters []string
	// Workflows are the workflow files github.workflow.run may start.
	Workflows []string
	// ReadRepos are the other repositories its runs may read, each once. A
	// registration's are those it started with: Tools.readLists has them as
	// they are now.
	ReadRepos []string
}

// validLogin reports whether s can be a GitHub login.
func validLogin(s string) bool {
	return strings.TrimSpace(s) != "" && !strings.ContainsAny(s, " \t\r\n/*")
}

// namesLogin reports whether logins names login, compared as GitHub does.
func namesLogin(logins []string, login string) bool {
	return login != "" && slices.ContainsFunc(logins, func(l string) bool { return strings.EqualFold(l, login) })
}

// namesRepo reports whether repos names repo, compared as GitHub does.
func namesRepo(repos []string, repo string) bool {
	return slices.ContainsFunc(repos, func(r string) bool { return strings.EqualFold(r, repo) })
}

func validNamespace(ns string) bool {
	return ns != "" && len(ns) <= 1024 && !strings.HasPrefix(ns, "core.") && !strings.ContainsAny(ns, " \t\r\n")
}

// ParseExtension decodes, validates and defaults an extension entry. Its
// refusal is an *extension.ConfigError naming every field that is wrong.
func ParseExtension(data []byte, secretNames []string) (Settings, error) {
	return parseSettings(data, secretNames, true)
}

func parseSettings(data []byte, secretNames []string, checkSecrets bool) (Settings, error) {
	var c ExtensionConfig
	if err := extension.DecodeConfig(data, &c); err != nil {
		return Settings{}, fmt.Errorf("%w: %w", errExtension, err)
	}
	ce := &extension.ConfigError{}
	if !validNamespace(c.Namespace) {
		ce.Add("/namespace", "invalid_namespace", "namespace must be a stable secret-free identifier outside core.*")
	}
	if !idPattern.MatchString(c.Scope) {
		ce.Add("/scope", "invalid_scope", "scope must be a scope id")
	}
	if !repoPattern.MatchString(c.Repo) {
		ce.Add("/repo", "invalid_repo", "repo must be owner/name")
	}
	s := Settings{Namespace: c.Namespace, Scope: c.Scope, Repo: c.Repo, TrackerRepo: c.Repo, TrackerNS: c.Namespace, TrackIssues: true,
		Labels: DefaultLabels(), ClosedHorizon: time.Hour, Projection: c.Projection, FailureComment: c.FailureComment, WebhookSecret: c.WebhookSecret, ManageWebhook: c.ManageWebhook,
		TrackPulls: c.TrackPullRequests, AckIssues: c.AcknowledgeIssues, Authors: DefaultAdmitAuthors}
	if c.Admit != nil {
		s.Forks = c.Admit.Forks
		for i, login := range c.Admit.Commenters {
			if login != AnyAuthor && !validLogin(login) {
				ce.Add(extension.ConfigPointer("admit", "commenters", i), "invalid_login", "admit.commenters takes GitHub logins, such as octocat or dependabot[bot], or \"*\" for anyone")
			}
			s.Commenters = append(s.Commenters, login)
		}
		if c.Admit.Authors != nil {
			if len(c.Admit.Authors) == 0 {
				ce.Add("/admit/authors", "missing_authors", "admit.authors must name at least one association, or \"*\" for anyone")
			}
			s.Authors = nil
			for i, a := range c.Admit.Authors {
				a = strings.ToUpper(strings.TrimSpace(a))
				if a != AnyAuthor && !slices.Contains(associations, a) {
					ce.Add(extension.ConfigPointer("admit", "authors", i), "unknown_author", "admit.authors takes "+strings.Join(associations, ", ")+" or \"*\"")
				}
				s.Authors = append(s.Authors, a)
			}
		}
	}
	if c.Tracker != nil {
		if !repoPattern.MatchString(c.Tracker.Repo) {
			ce.Add("/tracker/repo", "invalid_repo", "tracker.repo must be owner/name")
		}
		if !validNamespace(c.Tracker.Namespace) {
			ce.Add("/tracker/namespace", "invalid_namespace", "tracker.namespace must be the namespace of the tracker's own entry")
		}
		s.TrackerRepo, s.TrackerNS = c.Tracker.Repo, c.Tracker.Namespace
		s.SharedTracker = !strings.EqualFold(c.Tracker.Repo, c.Repo) || c.Tracker.Namespace != c.Namespace
	}
	if c.TrackIssues != nil {
		s.TrackIssues = *c.TrackIssues
	}
	if c.Labels != nil {
		s.Labels = c.Labels.merge(DefaultLabels())
	}
	s.Labels.check(ce)
	if c.ClosedHorizonHours != 0 {
		if c.ClosedHorizonHours < 1 || c.ClosedHorizonHours > 24*365 {
			ce.Add("/closed_horizon_hours", "out_of_range", "closed_horizon_hours must be 1-8760")
		}
		s.ClosedHorizon = time.Duration(c.ClosedHorizonHours) * time.Hour
	}
	if c.ReconcileSeconds != 0 {
		if c.ReconcileSeconds < 1 || c.ReconcileSeconds > 365*24*3600 {
			ce.Add("/reconcile_seconds", "out_of_range", "reconcile_seconds must be 1-31536000")
		}
		s.Reconcile = time.Duration(c.ReconcileSeconds) * time.Second
	}
	branch := `^agent/issue-(\d+)$`
	if c.BranchPattern != nil {
		branch = *c.BranchPattern
	}
	if branch != "" {
		re, err := regexp.Compile(branch)
		if err != nil || re.NumSubexp() < 1 {
			ce.Add("/branch_pattern", "invalid_pattern", "branch_pattern must be a regex capturing the issue number")
		}
		s.Branch = re
	}
	preview := "deploy-preview"
	if c.PreviewPattern != nil {
		preview = *c.PreviewPattern
	}
	if preview != "" {
		re, err := regexp.Compile(preview)
		if err != nil {
			ce.Add("/preview_pattern", "invalid_pattern", "preview_pattern must be a regex")
		}
		s.Preview = re
	}
	s.VerifyInterval = 15 * time.Minute
	if c.Projection.VerifySeconds != 0 {
		if c.Projection.VerifySeconds < 10 || c.Projection.VerifySeconds > 86400 {
			ce.Add("/projection/verify_seconds", "out_of_range", "projection.verify_seconds must be 10-86400")
		}
		s.VerifyInterval = time.Duration(c.Projection.VerifySeconds) * time.Second
	}
	c.FailureComment.check(ce)
	if c.BaseBranch != "" {
		if strings.ContainsAny(c.BaseBranch, " \t\r\n~^:?*[\\") || len(c.BaseBranch) > 255 {
			ce.Add("/base_branch", "invalid_branch", "base_branch must be a branch name")
		}
		s.BaseBranch = c.BaseBranch
	}
	s.NoChecks = 10 * time.Minute
	switch {
	case c.NoChecksMinutes == -1:
		s.NoChecks = 0
	case c.NoChecksMinutes < -1 || c.NoChecksMinutes > 24*60:
		ce.Add("/no_checks_minutes", "out_of_range", "no_checks_minutes must be 1-1440, or -1 to disable")
	case c.NoChecksMinutes > 0:
		s.NoChecks = time.Duration(c.NoChecksMinutes) * time.Minute
	}
	for i, w := range c.Workflows {
		if !workflowPattern.MatchString(w) {
			ce.Add(extension.ConfigPointer("workflows", i), "invalid_workflow", "workflows takes workflow file names in .github/workflows, such as release.yml")
		}
		if !slices.Contains(s.Workflows, w) {
			s.Workflows = append(s.Workflows, w)
		}
	}
	for i, r := range c.ReadRepos {
		if !repoPattern.MatchString(r) || strings.HasSuffix(r, ".git") {
			ce.Add(extension.ConfigPointer("read_repos", i), "invalid_repo", "read_repos takes repositories as owner/name, such as acme/shared")
		}
		if !namesRepo(s.ReadRepos, r) {
			s.ReadRepos = append(s.ReadRepos, r)
		}
	}
	if s.AckIssues && !s.TrackIssues {
		ce.Add("/acknowledge_issues", "needs_track_issues", "acknowledge_issues needs track_issues")
	}
	if c.ManageWebhook && c.WebhookSecret == "" {
		ce.Add("/webhook_secret", "missing_webhook_secret", "manage_webhook needs webhook_secret")
	}
	if c.WebhookSecret != "" && checkSecrets && !slices.Contains(secretNames, c.WebhookSecret) {
		ce.Add("/webhook_secret", "secret_not_selected", "webhook_secret must name a selected secret (secret_names)")
	}
	return s, ce.RefusedAs(errExtension)
}

// check adds to ce each label that is no label's name.
func (l Labels) check(ce *extension.ConfigError) {
	name := func(path, label string) {
		if strings.TrimSpace(label) == "" || len(label) > 100 {
			ce.Add(path, "invalid_label", "labels must be nonempty names of at most 100 bytes")
		}
	}
	for _, f := range [][2]string{{"claimed", l.Claimed}, {"scheduled", l.Scheduled}, {"help", l.Help}, {"review", l.Review}, {"done", l.Done}} {
		name(extension.ConfigPointer("labels", f[0]), f[1])
	}
	for i, s := range l.Skip {
		name(extension.ConfigPointer("labels", "skip", i), s)
	}
	for i, s := range l.Require {
		name(extension.ConfigPointer("labels", "require", i), s)
	}
}

// ValidateExtension is the config.Registry extension validator.
func ValidateExtension(data json.RawMessage, secretNames []string) error {
	_, err := ParseExtension(data, secretNames)
	return err
}

// ExtensionSettings lists the extension entry fields safe to show an
// operator, with defaults applied (config.ExtensionType.Settings).
func ExtensionSettings(data json.RawMessage) []extension.Setting {
	s, err := parseSettings(data, nil, false)
	if err != nil {
		return nil
	}
	out := []extension.Setting{{Name: "repo", Value: s.Repo}, {Name: "track_issues", Value: s.TrackIssues}}
	if s.SharedTracker {
		out = append(out, extension.Setting{Name: "tracker", Value: s.TrackerRepo})
	}
	out = append(out,
		extension.Setting{Name: "base_branch", Value: s.BaseBranch},
		extension.Setting{Name: "manage_webhook", Value: s.ManageWebhook},
		extension.Setting{Name: "track_pull_requests", Value: s.TrackPulls},
		extension.Setting{Name: "acknowledge_issues", Value: s.AckIssues},
		extension.Setting{Name: "admit_authors", Value: strings.Join(s.Authors, ", ")},
		extension.Setting{Name: "admit_forks", Value: s.Forks},
		extension.Setting{Name: "closed_horizon_hours", Value: int(s.ClosedHorizon.Hours())})
	if len(s.Commenters) > 0 {
		out = append(out, extension.Setting{Name: "admit_commenters", Value: strings.Join(s.Commenters, ", ")})
	}
	if s.Reconcile > 0 {
		out = append(out, extension.Setting{Name: "reconcile_seconds", Value: int(s.Reconcile.Seconds())})
	}
	if len(s.Workflows) > 0 {
		out = append(out, extension.Setting{Name: "workflows", Value: strings.Join(s.Workflows, ", ")})
	}
	if len(s.ReadRepos) > 0 {
		out = append(out, extension.Setting{Name: "read_repos", Value: strings.Join(s.ReadRepos, ", ")})
	}
	return out
}
