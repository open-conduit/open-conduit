// Package jira is the first-party Jira extension (06-01): the issue tracker
// of one or more Jira projects, Cloud or Data Center, through REST API v2
// (whose bodies are wiki markup, converted to and from the Markdown agents
// write), on the shared tracker kit. An agent's comment carries the
// `open-conduit` entity property naming its Work and intent; workflow
// transitions move the issue as the agent's state changes.
package jira

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/tracker"
)

// Type is the registered connection, extension and route handler name.
const Type = "jira"

// SecretToken is the connection secret: an API token (basic, with the
// account's email) or a personal access token (bearer, Data Center).
const SecretToken = "token"

var (
	projectPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,31}$`)
	fieldPattern   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
)

// ConnectionConfig is the nonsecret config of a `jira` connection.
type ConnectionConfig struct {
	BaseURL string `json:"base_url"`
	// Auth is basic (email + API token, Cloud; the default) or bearer (a
	// personal access token, Data Center).
	Auth  string `json:"auth,omitempty"`
	Email string `json:"email,omitempty"`
	// AgentAccount is an account id or name whose comments always count as
	// an agent's (leave empty when agents post as you).
	AgentAccount string `json:"agent_account,omitempty"`
}

// What a refused config is of, before what is wrong with it.
var (
	errConnection = errors.New("jira connection")
	errExtension  = errors.New("jira extension")
)

// ParseConnection decodes and defaults connection config. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseConnection(data []byte) (ConnectionConfig, error) {
	var c ConnectionConfig
	if err := extension.DecodeConfig(data, &c); err != nil {
		return c, fmt.Errorf("%w: %w", errConnection, err)
	}
	ce := &extension.ConfigError{}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	u, err := url.Parse(c.BaseURL)
	if c.BaseURL == "" || err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		ce.Add("/base_url", "invalid_url", "base_url must be the site's http(s) URL without credentials")
	}
	if c.Auth == "" {
		c.Auth = "basic"
	}
	switch c.Auth {
	case "basic":
		if c.Email == "" || len(c.Email) > 254 || strings.ContainsAny(c.Email, " \r\n") {
			ce.Add("/email", "invalid_email", "basic auth needs the account's email")
		}
	case "bearer":
	default:
		ce.Add("/auth", "unknown_auth", "auth must be basic or bearer")
	}
	if len(c.AgentAccount) > 200 || strings.ContainsAny(c.AgentAccount, "\r\n") {
		ce.Add("/agent_account", "invalid_account", "agent_account must be an account id or name, on one line")
	}
	return c, ce.RefusedAs(errConnection)
}

// ValidateConnection is the config.Registry connection validator.
func ValidateConnection(data json.RawMessage) error {
	_, err := ParseConnection(data)
	return err
}

// ExtensionConfig is a `jira` extension entry: the kit's common fields plus
// the projects, extra JQL and the extra fields routes match on.
type ExtensionConfig struct {
	tracker.Common
	// Projects are project keys ("PROJ"); several make a source whose
	// routes match issues to scopes.
	Projects []string `json:"projects"`
	// JQL is ANDed with the project and open filter ("component = Web").
	JQL string `json:"jql,omitempty"`
	// Fields are extra field ids routes can match on ("customfield_10010").
	Fields []string `json:"fields,omitempty"`
}

// Settings is a parsed, defaulted entry.
type Settings struct {
	tracker.Settings
	Projects []string
	JQL      string
	Fields   []string
}

// attributes are what Client.issue gives an issue, and what an entry's fields
// add to it.
func attributes() tracker.Attributes {
	return tracker.Attributes{Key: "project", Own: []string{"project", "issuetype", "priority", "assignee", "parent", "components", "fixversions"},
		Field: func(name string) bool { return customField.MatchString(name) || slices.Contains(systemFields, name) },
		Reads: func(entry json.RawMessage) (keys, fields []string) {
			var c struct{ Projects, Fields []string }
			if json.Unmarshal(entry, &c) != nil {
				return nil, nil
			}
			keys, _ = tracker.SplitKeys(c.Projects, projectPattern)
			for _, f := range c.Fields {
				fields = append(fields, strings.ToLower(f))
			}
			return keys, fields
		}}
}

var customField = regexp.MustCompile(`^customfield_[0-9]+$`)

// systemFields are the ids of Jira's own fields, in lower case, that an entry
// can list and whose values a route can match.
var systemFields = []string{"aggregatetimeestimate", "aggregatetimeoriginalestimate", "aggregatetimespent", "created", "creator", "description",
	"duedate", "environment", "lastviewed", "reporter", "resolution", "resolutiondate", "security", "statuscategory", "statuscategorychangedate",
	"subtasks", "summary", "timeestimate", "timeoriginalestimate", "timespent", "updated", "versions", "workratio"}

// ParseExtension decodes, validates and defaults an entry. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseExtension(data []byte, secretNames []string) (Settings, error) {
	var c ExtensionConfig
	if err := extension.DecodeConfig(data, &c); err != nil {
		return Settings{}, fmt.Errorf("%w: %w", errExtension, err)
	}
	ce := &extension.ConfigError{}
	common := c.Common.Settings(ce, Type, secretNames, true)
	authorKinds().Check(ce, common.Authors)
	common.Keys = tracker.ConfigKeys(ce, "/projects", c.Projects, projectPattern, "projects must list Jira project keys (PROJ)")
	for _, l := range common.Labels.Named() {
		if strings.TrimSpace(l.Label) != "" && strings.ContainsAny(l.Label, " \t") {
			ce.Add(l.Path, "invalid_label", "Jira labels cannot contain spaces")
		}
	}
	if len(c.JQL) > 2000 || strings.ContainsAny(c.JQL, "\r\n") {
		ce.Add("/jql", "invalid_jql", "jql must be one line of at most 2000 bytes")
	}
	for i, f := range c.Fields {
		if !fieldPattern.MatchString(f) {
			ce.Add(extension.ConfigPointer("fields", i), "invalid_field", "fields are field ids (customfield_10010)")
		}
	}
	return Settings{Settings: common, Projects: common.Keys, JQL: strings.TrimSpace(c.JQL), Fields: c.Fields}, ce.RefusedAs(errExtension)
}

// ValidateExtension is the config.Registry extension validator.
func ValidateExtension(data json.RawMessage, secretNames []string) error {
	_, err := ParseExtension(data, secretNames)
	return err
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
