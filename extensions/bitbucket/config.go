// Package bitbucket is the first-party Bitbucket Cloud extension (06-01): the
// code host for a repository whose issues live in a tracker (Jira or
// Linear). Pull requests, their comments and commit statuses are observed
// through the 2.0 REST API and its webhooks, and correlated with the
// tracker issue they belong to (the branch first, then a key in the title
// or description), so PR state reaches the issue's Work without a route
// attaching keys. Agents open and comment on PRs through its tools; comments
// carry an invisible Markdown mark naming the Work and intent, so a lost
// answer is never posted twice. It reaches the tracker only through the
// public tracker kit.
package bitbucket

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/tracker"
)

// Type is the registered connection, extension and route handler name.
const Type = "bitbucket"

// SecretToken is the connection secret: an API token (basic, with the
// Atlassian account email) or a repository/project/workspace access token
// (bearer).
const SecretToken = "token"

// DefaultAPIURL is Bitbucket Cloud's API.
const DefaultAPIURL = "https://api.bitbucket.org/2.0"

var (
	repoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	keyPrefix   = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,31}$`)
	idPattern   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
)

// ConnectionConfig is the nonsecret config of a `bitbucket` connection.
type ConnectionConfig struct {
	APIURL   string `json:"api_url,omitempty"`
	Auth     string `json:"auth,omitempty"`
	Username string `json:"username,omitempty"`
}

// What a refused config is of, before what is wrong with it.
var (
	errConnection = errors.New("bitbucket connection")
	errExtension  = errors.New("bitbucket extension")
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
		c.APIURL = DefaultAPIURL
	}
	c.APIURL = strings.TrimRight(c.APIURL, "/")
	u, err := url.Parse(c.APIURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		ce.Add("/api_url", "invalid_url", "api_url must be an http(s) URL without credentials")
	}
	if c.Auth == "" {
		c.Auth = "basic"
	}
	switch c.Auth {
	case "basic":
		if c.Username == "" || strings.ContainsAny(c.Username, " \r\n:") || len(c.Username) > 254 {
			ce.Add("/username", "invalid_username", "basic auth needs the account email or username")
		}
	case "bearer":
	default:
		ce.Add("/auth", "unknown_auth", "auth must be basic or bearer")
	}
	return c, ce.RefusedAs(errConnection)
}

// ValidateConnection is the config.Registry connection validator.
func ValidateConnection(data json.RawMessage) error {
	_, err := ParseConnection(data)
	return err
}

// TrackerRef names the tracker whose issues the repository's PRs belong to:
// its entry's namespace and the key prefixes (Jira project or Linear team
// keys) a PR may mention.
type TrackerRef struct {
	Namespace string   `json:"namespace"`
	Keys      []string `json:"keys"`
}

// ExtensionConfig is the opaque config of a `bitbucket` extension entry.
type ExtensionConfig struct {
	Namespace string      `json:"namespace"`
	Scope     string      `json:"scope"`
	Repo      string      `json:"repo"`
	Tracker   *TrackerRef `json:"tracker,omitempty"`
	// BranchPattern captures the issue key from a PR's source branch
	// (default `^agent/issue/([A-Za-z][A-Za-z0-9_]*-[0-9]+)(?:/|$)`, the
	// claude-code `agent/{key}` branch); "" disables it.
	BranchPattern *string `json:"branch_pattern,omitempty"`
	// PreviewPattern matches commit status keys and names; a successful
	// match's URL is the deploy preview (default `preview|deploy`).
	PreviewPattern *string `json:"preview_pattern,omitempty"`
	// IssueRef is how a PR body refers to its issue ({key}); default
	// "{key}" (Jira links it), "Closes {key}" for Linear.
	IssueRef           string `json:"issue_ref,omitempty"`
	ClosedHorizonHours int    `json:"closed_horizon_hours,omitempty"`
	// ReconcileSeconds is how often this entry reconciles (default
	// settings.reconcile_seconds), from 1 up to closed_horizon_hours.
	ReconcileSeconds int    `json:"reconcile_seconds,omitempty"`
	BaseBranch       string `json:"base_branch,omitempty"`
	WebhookSecret    string `json:"webhook_secret,omitempty"`
	ManageWebhook    bool   `json:"manage_webhook,omitempty"`
	// Admit is whose comments the issues' agents hear and whose pull requests
	// join an issue (default: the workspace's members, never from a fork).
	Admit *Admit `json:"admit,omitempty"`
	// DryRun makes the tools write nothing (the daemon's --dry-run sets it).
	DryRun bool `json:"dry_run,omitempty"`
}

// Settings is a parsed, defaulted entry.
type Settings struct {
	Namespace, Scope, Repo string
	Workspace, Slug        string
	TrackerNS              string
	TrackerKeys            []string
	Branch, Preview, Refs  *regexp.Regexp
	IssueRef               string
	ClosedHorizon          time.Duration
	Reconcile              time.Duration
	BaseBranch             string
	WebhookSecret          string
	ManageWebhook          bool
	// Authors are the admitted kinds of author (Admit), nil for the default,
	// and Forks admits pull requests from forks.
	Authors []string
	Forks   bool
	DryRun  bool
}

func validNamespace(ns string) bool {
	return ns != "" && len(ns) <= 1024 && !strings.HasPrefix(ns, "core.") && !strings.ContainsAny(ns, " \t\r\n")
}

// ParseExtension decodes, validates and defaults an entry. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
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
		ce.Add("/repo", "invalid_repo", "repo must be workspace/slug")
	}
	ws, slug, _ := strings.Cut(c.Repo, "/")
	s := Settings{Namespace: c.Namespace, Scope: c.Scope, Repo: c.Repo, Workspace: ws, Slug: slug, IssueRef: "{key}",
		ClosedHorizon: 168 * time.Hour, BaseBranch: c.BaseBranch, WebhookSecret: c.WebhookSecret, ManageWebhook: c.ManageWebhook, DryRun: c.DryRun}
	if c.Admit != nil {
		s.Authors, s.Forks = tracker.ConfigAuthors(ce, c.Admit.Authors), c.Admit.Forks
		authorKinds().Check(ce, s.Authors)
	}
	if c.Tracker != nil {
		if !validNamespace(c.Tracker.Namespace) {
			ce.Add("/tracker/namespace", "invalid_namespace", "tracker needs its entry's namespace")
		}
		keys := tracker.ConfigKeys(ce, "/tracker/keys", c.Tracker.Keys, keyPrefix, "tracker keys are project or team keys (PROJ, ENG)")
		s.TrackerNS, s.TrackerKeys = c.Tracker.Namespace, keys
		quoted := make([]string, len(keys))
		for i, k := range keys {
			quoted[i] = regexp.QuoteMeta(k)
		}
		s.Refs = regexp.MustCompile(`(?i)\b(?:` + strings.Join(quoted, "|") + `)-[0-9]+\b`)
	}
	branch := `^agent/issue/([A-Za-z][A-Za-z0-9_]*-[0-9]+)(?:/|$)`
	if c.BranchPattern != nil {
		branch = *c.BranchPattern
	}
	if branch != "" {
		re, err := regexp.Compile(branch)
		if err != nil || re.NumSubexp() < 1 {
			ce.Add("/branch_pattern", "invalid_pattern", "branch_pattern must be a regex capturing the issue key")
		}
		s.Branch = re
	}
	preview := "preview|deploy"
	if c.PreviewPattern != nil {
		preview = *c.PreviewPattern
	}
	if preview != "" {
		re, err := regexp.Compile("(?i)" + preview)
		if err != nil {
			ce.Add("/preview_pattern", "invalid_pattern", "preview_pattern must be a regex")
		}
		s.Preview = re
	}
	if c.IssueRef != "" {
		if !strings.Contains(c.IssueRef, "{key}") || len(c.IssueRef) > 200 || strings.ContainsAny(c.IssueRef, "\r\n") {
			ce.Add("/issue_ref", "invalid_issue_ref", "issue_ref must contain {key}, on one line of at most 200 bytes")
		}
		s.IssueRef = c.IssueRef
	}
	if c.ClosedHorizonHours != 0 {
		if c.ClosedHorizonHours < 1 || c.ClosedHorizonHours > 24*365 {
			ce.Add("/closed_horizon_hours", "out_of_range", "closed_horizon_hours must be 1-8760")
		} else {
			s.ClosedHorizon = time.Duration(c.ClosedHorizonHours) * time.Hour
		}
	}
	if c.ReconcileSeconds != 0 {
		// A pass looks back only the horizon, so a longer gap loses closes.
		if c.ReconcileSeconds < 1 || c.ReconcileSeconds > 365*24*3600 || time.Duration(c.ReconcileSeconds)*time.Second > s.ClosedHorizon {
			ce.Add("/reconcile_seconds", "out_of_range", "reconcile_seconds must be at least 1 and within closed_horizon_hours")
		}
		s.Reconcile = time.Duration(c.ReconcileSeconds) * time.Second
	}
	if c.BaseBranch != "" && (strings.ContainsAny(c.BaseBranch, " \t\r\n~^:?*[\\") || len(c.BaseBranch) > 255) {
		ce.Add("/base_branch", "invalid_branch", "base_branch must be a branch name")
	}
	if c.ManageWebhook && c.WebhookSecret == "" {
		ce.Add("/webhook_secret", "missing_webhook_secret", "manage_webhook needs webhook_secret")
	}
	if c.WebhookSecret != "" && checkSecrets && !slices.Contains(secretNames, c.WebhookSecret) {
		ce.Add("/webhook_secret", "secret_not_selected", "webhook_secret must name a selected secret (secret_names)")
	}
	return s, ce.RefusedAs(errExtension)
}

// ValidateExtension is the config.Registry extension validator.
func ValidateExtension(data json.RawMessage, secretNames []string) error {
	_, err := ParseExtension(data, secretNames)
	return err
}

// IssueOf finds the tracker issue key a PR names: the branch first, then a key
// of the tracker in the title or description. Whether the PR is one of that
// issue's is for Client.joins.
func (s Settings) IssueOf(branch, title, body string) string {
	if s.TrackerNS == "" {
		return ""
	}
	if key := s.branchIssue(branch); key != "" {
		return key
	}
	for _, text := range []string{title, body} {
		if m := s.Refs.FindString(text); m != "" {
			return strings.ToUpper(m)
		}
	}
	return ""
}

// branchIssue is the issue whose agent works on branch, "" for none.
func (s Settings) branchIssue(branch string) string {
	if s.Branch != nil {
		if m := s.Branch.FindStringSubmatch(branch); m != nil && tracker.ValidKey(m[1]) && s.ownsKey(m[1]) {
			return strings.ToUpper(m[1])
		}
	}
	return ""
}

func (s Settings) ownsKey(key string) bool {
	for _, k := range s.TrackerKeys {
		if strings.HasPrefix(strings.ToUpper(key), k+"-") {
			return true
		}
	}
	return false
}
