// Package linear is the first-party Linear extension (06-01): a tracker over one
// or more Linear teams' issues through Linear's GraphQL API and its webhooks, on
// the shared tracker kit. Linear keeps Markdown but drops HTML comments, so an
// agent's comment ends with a visible line naming its Work and intent.
// Workflow states are moved by name as the agent's state changes.
package linear

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/tracker"
)

// Type is the registered connection, extension and route handler name.
const Type = "linear"

// SecretToken is the connection secret: a personal API key, or an OAuth
// token (lin_oauth_…), sent as a bearer token.
const SecretToken = "token"

// DefaultAPIURL is Linear's GraphQL endpoint.
const DefaultAPIURL = "https://api.linear.app/graphql"

var teamPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,31}$`)

// ConnectionConfig is the nonsecret config of a `linear` connection.
type ConnectionConfig struct {
	APIURL string `json:"api_url,omitempty"`
	// AgentAccount is a user's name, email or id whose comments always count
	// as an agent's (leave empty when agents post as you).
	AgentAccount string `json:"agent_account,omitempty"`
}

// What a refused config is of, before what is wrong with it.
var (
	errConnection = errors.New("linear connection")
	errExtension  = errors.New("linear extension")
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
	u, err := url.Parse(c.APIURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		ce.Add("/api_url", "invalid_url", "api_url must be an http(s) URL without credentials")
	}
	if len(c.AgentAccount) > 200 || strings.ContainsAny(c.AgentAccount, "\r\n") {
		ce.Add("/agent_account", "invalid_account", "agent_account must be a user's name, email or id, on one line")
	}
	return c, ce.RefusedAs(errConnection)
}

// ValidateConnection is the config.Registry connection validator.
func ValidateConnection(data json.RawMessage) error {
	_, err := ParseConnection(data)
	return err
}

// ExtensionConfig is a `linear` extension entry: the kit's common fields plus
// the teams and the states issues are claimed from.
type ExtensionConfig struct {
	tracker.Common
	// Teams are team keys ("ENG"); several make a source whose routes match
	// issues to scopes.
	Teams []string `json:"teams"`
	// States are the workflow state types (triage, backlog, unstarted,
	// started) or names whose issues are claimed; issues elsewhere wait
	// (default unstarted, started).
	States []string `json:"states,omitempty"`
}

// Settings is a parsed, defaulted entry.
type Settings struct {
	tracker.Settings
	Teams  []string
	States []string
}

// attributes are what Client.issue gives an issue.
func attributes() tracker.Attributes {
	return tracker.Attributes{Key: "team", Own: []string{"creator", "team", "project", "statetype", "priority", "estimate", "cycle", "assignee", "parent"},
		Reads: func(entry json.RawMessage) (keys, fields []string) {
			var c struct{ Teams []string }
			if json.Unmarshal(entry, &c) != nil {
				return nil, nil
			}
			keys, _ = tracker.SplitKeys(c.Teams, teamPattern)
			return keys, nil
		}}
}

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
	common.Keys = tracker.ConfigKeys(ce, "/teams", c.Teams, teamPattern, "teams must list Linear team keys (ENG)")
	s := Settings{Settings: common, Teams: common.Keys, States: []string{"unstarted", "started"}}
	if len(c.States) > 0 {
		s.States = nil
		for _, st := range c.States {
			if st = strings.ToLower(strings.TrimSpace(st)); st != "" {
				s.States = append(s.States, st)
			}
		}
		if len(s.States) == 0 {
			ce.Add("/states", "missing_states", "states must name state types or names")
		}
	}
	return s, ce.RefusedAs(errExtension)
}

// ValidateExtension is the config.Registry extension validator.
func ValidateExtension(data json.RawMessage, secretNames []string) error {
	_, err := ParseExtension(data, secretNames)
	return err
}
