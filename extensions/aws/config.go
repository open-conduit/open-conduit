package aws

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// Connection secrets: a base key pair. Without them the daemon's own
// environment gives the base identity.
const (
	SecretAccessKeyID     = "access_key_id"
	SecretSecretAccessKey = "secret_access_key"
)

// Role durations. STS issues no session shorter than 15 minutes, and none
// longer than 12 hours (the role's own maximum session duration may be
// shorter; STS refuses a longer ask).
const (
	DefaultDuration = 15 * time.Minute
	MinDuration     = 15 * time.Minute
	MaxDuration     = 12 * time.Hour
)

// Connection is an aws connection's config.
type Connection struct {
	// Region is the STS region, which every profile the run gets uses
	// too.
	Region string `json:"region"`
	// Endpoint replaces the STS endpoint the host calls (an emulator such
	// as LocalStack, an STS VPC endpoint). The run never calls it.
	Endpoint string `json:"endpoint,omitempty"`
	// RunEndpoint, when set, is where the run's profiles send every AWS
	// call (endpoint_url): an emulator that serves every service at one
	// address. A real deployment leaves it unset, so each service's own
	// endpoint is used.
	RunEndpoint string `json:"run_endpoint,omitempty"`
	// Profile is the AWS CLI profile that gives the daemon's ambient
	// identity when the connection has no key pair ("" for the default
	// chain).
	Profile string `json:"profile,omitempty"`
}

// Settings is an aws entry's config.
type Settings struct {
	// Accounts are the AWS account IDs a role may be in.
	Accounts []string `json:"accounts"`
	// Roles are the roles a run may get credentials for.
	Roles []Role `json:"roles"`
}

// Role is one role of an entry.
type Role struct {
	// Name is what a run asks for and its profile's name.
	Name string `json:"name"`
	// ARN is the IAM role's ARN.
	ARN string `json:"arn"`
	// ForBindings are the bindings that may ask for the role.
	ForBindings []string `json:"for_bindings"`
	// Duration is how long its credentials last, a Go duration from 15m
	// to 12h. Default 15m.
	Duration string `json:"duration,omitempty"`
	// TagSession sends the scope, binding and Work as session tags; the
	// role's trust policy must allow sts:TagSession.
	TagSession bool `json:"tag_session,omitempty"`
	// ExternalID is sent as sts:AssumeRole's ExternalId, when the role's
	// trust policy asks for one.
	ExternalID string `json:"external_id,omitempty"`
	// Models are the Claude models on Amazon Bedrock, each an ID or an
	// inference profile's ID or ARN, that the role must be able to call in
	// the connection's region. The deep doctor check calls each once.
	Models []string `json:"models,omitempty"`

	duration time.Duration
	account  string
}

// Account is the role's account ID.
func (r Role) Account() string { return r.account }

// Lifetime is the role's credential lifetime.
func (r Role) Lifetime() time.Duration { return r.duration }

var (
	accountRE  = regexp.MustCompile(`^\d{12}$`)
	roleARNRE  = regexp.MustCompile(`^arn:aws[a-z-]*:iam::(\d{12}):role/[\w+=,.@/-]{1,512}$`)
	roleNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	regionRE   = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-\d$`)
	modelRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,999}$`)
	externalRE = regexp.MustCompile(`^[\w+=,.@:/-]+$`)
)

// AccountOf is the account ID in a role ARN, or "" when it isn't one.
func AccountOf(arn string) string {
	m := roleARNRE.FindStringSubmatch(arn)
	if m == nil {
		return ""
	}
	return m[1]
}

// ParseConnection parses and checks a connection's config. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseConnection(raw json.RawMessage) (Connection, error) {
	var c Connection
	if err := extension.DecodeConfig(raw, &c); err != nil {
		return c, err
	}
	ce := &extension.ConfigError{}
	if !regionRE.MatchString(c.Region) {
		ce.Add("/region", "invalid_region", "an aws connection needs its region, such as eu-west-2")
	}
	for _, f := range [][2]string{{"endpoint", c.Endpoint}, {"run_endpoint", c.RunEndpoint}} {
		if u := f[1]; u != "" && !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") || strings.ContainsAny(u, " \t\r\n") {
			ce.Add("/"+f[0], "invalid_url", f[0]+" must be an http or https URL")
		}
	}
	return c, ce.Err()
}

// ParseSettings parses and checks an entry's config: every role is in an
// allowed account, named once, and lasts from 15 minutes to 12 hours. Its
// refusal is an *extension.ConfigError naming every field that is wrong.
func ParseSettings(raw json.RawMessage) (Settings, error) {
	var s Settings
	if err := extension.DecodeConfig(raw, &s); err != nil {
		return s, err
	}
	ce := &extension.ConfigError{}
	if len(s.Accounts) == 0 {
		ce.Add("/accounts", "missing_accounts", "accounts must list the AWS accounts the entry's roles may be in")
	}
	for i, a := range s.Accounts {
		if !accountRE.MatchString(a) {
			ce.Add(extension.ConfigPointer("accounts", i), "invalid_account", "an account must be a 12-digit AWS account ID")
		}
	}
	if len(s.Roles) == 0 {
		ce.Add("/roles", "missing_roles", "roles must list at least one role")
	}
	seen := map[string]bool{}
	for i := range s.Roles {
		r := &s.Roles[i]
		at := func(field string) string { return extension.ConfigPointer("roles", i, field) }
		if !roleNameRE.MatchString(r.Name) {
			ce.Add(at("name"), "invalid_name", "a role's name must be a lower-case letter then up to 31 lower-case letters, digits, _ or -")
		} else if seen[r.Name] {
			ce.Add(at("name"), "duplicate_name", "another role has this name; give each role its own")
		}
		seen[r.Name] = true
		r.account = AccountOf(r.ARN)
		if r.account == "" {
			ce.Add(at("arn"), "invalid_arn", "arn must be an IAM role's ARN, such as arn:aws:iam::111122223333:role/agent-read")
		} else if len(s.Accounts) > 0 && !slices.Contains(s.Accounts, r.account) {
			ce.Add(at("arn"), "account_not_allowed", "the role is in an account that accounts doesn't list; add its account there")
		}
		if len(r.ForBindings) == 0 {
			ce.Add(at("for_bindings"), "missing_bindings", "for_bindings must list the bindings that may ask for the role")
		}
		r.duration = DefaultDuration
		if r.Duration != "" {
			d, err := time.ParseDuration(r.Duration)
			if err != nil || d < MinDuration || d > MaxDuration {
				ce.Add(at("duration"), "out_of_range", "duration must be from 15m to 12h")
			}
			r.duration = d
		}
		for j, m := range r.Models {
			if !modelRE.MatchString(m) {
				ce.Add(extension.ConfigPointer("roles", i, "models", j), "invalid_model", "a model must be an Amazon Bedrock model ID, or an inference profile's ID or ARN, such as us.anthropic.claude-opus-5-5")
			}
		}
		if r.ExternalID != "" && (len(r.ExternalID) < 2 || len(r.ExternalID) > 1224 || !externalRE.MatchString(r.ExternalID)) {
			ce.Add(at("external_id"), "invalid_external_id", "external_id must be 2 to 1224 letters, digits or any of _+=,.@:/-, as STS takes it")
		}
	}
	return s, ce.Err()
}

// Role is the named role, if the entry has it.
func (s Settings) Role(name string) (Role, bool) {
	for _, r := range s.Roles {
		if r.Name == name {
			return r, true
		}
	}
	return Role{}, false
}

// RolesFor are the roles a binding may ask for, in config order.
func (s Settings) RolesFor(binding string) []Role {
	var out []Role
	for _, r := range s.Roles {
		if slices.Contains(r.ForBindings, binding) {
			out = append(out, r)
		}
	}
	return out
}

// Bindings are the bindings the entry's roles name, each once, for config
// check to find in the scope.
func (s Settings) Bindings() []string {
	var out []string
	for _, r := range s.Roles {
		for _, b := range r.ForBindings {
			if !slices.Contains(out, b) {
				out = append(out, b)
			}
		}
	}
	return out
}
