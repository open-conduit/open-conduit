package chatcompletions

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/textproto"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/protocol"
)

// Config is the strictly checked binding `config` object. base_url and
// model are required; every other field is optional.
type Config struct {
	// BaseURL is the endpoint's API root: requests go to
	// <base_url>/chat/completions (https://openrouter.ai/api/v1,
	// http://localhost:11434/v1).
	BaseURL string `json:"base_url"`
	// Model is the request's model.
	Model string `json:"model"`
	// Models are models a Work may choose for its turns through a "model"
	// field in its context (one an operator picked when starting it, as a
	// setup session's start does). A Work that names none, or one not
	// listed, uses Model. The choice stays on the Work, never in config.
	Models []string `json:"models,omitempty"`
	// APIKeySecret names a secret the binding selects, sent as the bearer
	// token. Unset sends no Authorization header (a local Ollama).
	APIKeySecret string `json:"api_key_secret,omitempty"`
	// Headers are added to every request. They may not carry credentials:
	// a header whose name is an authorization, cookie, key, token or secret
	// header is refused, and so is any value holding a selected secret.
	Headers map[string]string `json:"headers,omitempty"`
	// Playbook is the playbook a turn starts on: its text is the start of
	// the turn's first message. "-" or empty means none.
	Playbook string `json:"playbook,omitempty"`
	// PluginDir holds the playbooks, as <dir>/skills/<playbook>/SKILL.md.
	// Default: the host's own (ExecutionContext.PlaybookDir).
	PluginDir string `json:"plugin_dir,omitempty"`
	// Args is the playbook's argument template (default {number}).
	Args string `json:"args,omitempty"`
	// Asks says which statuses leave the Work with a person and for what,
	// over the playbooks' own (modelprovider.DefaultAsks).
	Asks modelprovider.Asks `json:"asks,omitempty"`
	// Operations narrows which granted operations become tools: exact
	// names, or a namespace as "github.*". Each denied, as "!github.pr.merge"
	// or "!github.*", is left out whatever else names it. Unset, or with
	// denials alone, every other granted operation is offered. wait and
	// declare_outcome are always offered when granted.
	// It grants nothing: the host still checks each call.
	Operations []string `json:"operations,omitempty"`
	// MaxRounds bounds the requests one attempt makes (default 30).
	MaxRounds int `json:"max_rounds,omitempty"`
	// TimeoutSeconds bounds one request (default 300). A request that runs
	// out ends the attempt with a retry hint.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// HandoffTokens starts a fresh conversation from the last turn's note
	// when that turn's last request carried more prompt tokens than this
	// (default 100000; 0 always resumes).
	HandoffTokens *int64 `json:"handoff_tokens,omitempty"`
	// Request is passed through in every request's body (temperature,
	// max_tokens, provider routing). The executor's own fields are
	// reserved. A cache_control here takes the place of the one a Claude
	// model on OpenRouter is asked with (asksForCaching).
	Request map[string]json.RawMessage `json:"request,omitempty"`
}

// Defaults.
const (
	DefaultMaxRounds      = 30
	DefaultTimeoutSeconds = 300
	DefaultHandoffTokens  = int64(100_000)
	maxRounds             = 500
	maxTimeoutSeconds     = 3600
)

// reservedRequest are the body fields the executor sets itself, which
// request may not.
var reservedRequest = []string{"model", "messages", "tools", "tool_choice", "functions", "function_call", "stream", "stream_options", "n"}

// executorHeaders are the headers the executor sets itself.
var executorHeaders = []string{"Content-Type", "Content-Length", "Host", "Accept", "Accept-Encoding", "Transfer-Encoding", "Connection"}

// credentialHeader matches header names that carry credentials.
var credentialHeader = regexp.MustCompile(`(?i)(auth|cookie|key|token|secret|session|password|signature)`)

var (
	// ErrConfig is returned for a binding config the executor rejects.
	// Messages never echo configured values.
	ErrConfig     = errors.New("invalid chat-completions binding config")
	playbookName  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	operationName = regexp.MustCompile(`^[a-z][a-z0-9_-]*(\.[a-z0-9_-]+)*(\.\*)?$`)
	toolsetName   = regexp.MustCompile(`^!?@`)
)

// refuse is ce as the executor's refusal of a binding config, nil when it holds
// nothing: ErrConfig, with the diagnostics that say which field is wrong and
// why. They are all of it that a person is shown.
func refuse(ce *extension.ConfigError) error { return ce.RefusedAs(ErrConfig) }

// ParseConfig strictly decodes, validates and defaults a binding config. Its
// refusal is ErrConfig and an *extension.ConfigError naming every field that is
// wrong.
func ParseConfig(data []byte) (Config, error) {
	var c Config
	if err := extension.DecodeConfig(data, &c); err != nil {
		return Config{}, fmt.Errorf("%w: %w", ErrConfig, err)
	}
	ce := &extension.ConfigError{}
	nul := func(path, s string) {
		if strings.ContainsRune(s, 0) {
			ce.Add(path, "invalid_string", "strings must not contain NUL")
		}
	}
	for _, f := range [][2]string{{"/model", c.Model}, {"/api_key_secret", c.APIKeySecret}, {"/plugin_dir", c.PluginDir}, {"/args", c.Args}} {
		nul(f[0], f[1])
	}
	if u, err := url.Parse(c.BaseURL); c.BaseURL == "" || err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		ce.Add("/base_url", "invalid_base_url", "base_url must be an http or https URL with a host and no credentials, query or fragment")
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if strings.TrimSpace(c.Model) == "" {
		ce.Add("/model", "model_required", "model is required")
	}
	for i, m := range c.Models {
		nul(extension.ConfigPointer("models", i), m)
		if strings.TrimSpace(m) == "" {
			ce.Add(extension.ConfigPointer("models", i), "invalid_model", "models must be model names")
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Headers)) {
		path := extension.ConfigPointer("headers", name)
		if name == "" || strings.ContainsAny(name, " \t\r\n:") || strings.ContainsAny(c.Headers[name], "\r\n\x00") {
			ce.Add(path, "invalid_header", "headers must be valid header names and single-line values")
		} else if slices.Contains(executorHeaders, textproto.CanonicalMIMEHeaderKey(name)) || credentialHeader.MatchString(name) {
			ce.Add(path, "reserved_header", "headers may not set the executor's own headers or carry credentials (authorization, cookie, key, token or secret headers); use api_key_secret")
		}
	}
	if c.Playbook != "" && c.Playbook != "-" && !playbookName.MatchString(c.Playbook) {
		ce.Add("/playbook", "invalid_playbook", "playbook must be a skill name (lower-case letters, digits and dashes), or - for none")
	}
	if c.PluginDir != "" && (!filepath.IsAbs(c.PluginDir) || filepath.Clean(c.PluginDir) != c.PluginDir) {
		ce.Add("/plugin_dir", "invalid_path", "plugin_dir must be a clean absolute path")
	}
	if c.Args == "" {
		c.Args = "{number}"
	}
	if asks, err := c.Asks.Resolve(); err != nil {
		ce.Add("/asks", "invalid_asks", err.Error())
	} else {
		c.Asks = asks
	}
	for i, op := range c.Operations {
		at := extension.ConfigPointer("operations", i)
		name, denied := strings.CutPrefix(op, "!")
		switch {
		case toolsetName.MatchString(op):
			// The daemon tells a run which operations it is granted, and
			// not which toolset each came from.
			ce.Add(at, "toolset_unsupported", "config.operations can't name a toolset: name its operations here, or a namespace as name.*. The binding's own operations, beside config, take toolsets, and what they grant is offered when config.operations is left out")
		case !operationName.MatchString(name):
			ce.Add(at, "invalid_operation", "operations must be operation names or namespaces as name.*, each denied with ! before it")
		case denied && (name == extension.Wait || name == extension.DeclareOutcome):
			ce.Add(at, "always_offered", "wait and declare_outcome can't be denied here, since a turn ends with one of them; a binding that may not wait leaves wait out of its own operations")
		}
	}
	if c.MaxRounds == 0 {
		c.MaxRounds = DefaultMaxRounds
	}
	if c.MaxRounds < 1 || c.MaxRounds > maxRounds {
		ce.Add("/max_rounds", "out_of_range", "max_rounds must be between 1 and 500")
	}
	if c.TimeoutSeconds == 0 {
		c.TimeoutSeconds = DefaultTimeoutSeconds
	}
	if c.TimeoutSeconds < 1 || c.TimeoutSeconds > maxTimeoutSeconds {
		ce.Add("/timeout_seconds", "out_of_range", "timeout_seconds must be between 1 and 3600")
	}
	if c.HandoffTokens == nil {
		n := DefaultHandoffTokens
		c.HandoffTokens = &n
	}
	if *c.HandoffTokens < 0 {
		ce.Add("/handoff_tokens", "out_of_range", "handoff_tokens must not be negative; 0 turns it off")
	}
	for _, k := range slices.Sorted(maps.Keys(c.Request)) {
		if slices.Contains(reservedRequest, k) {
			ce.Add(extension.ConfigPointer("request", k), "reserved_request_field", "request may not set "+strings.Join(reservedRequest, ", "))
		}
	}
	if err := refuse(ce); err != nil {
		return Config{}, err
	}
	return c, nil
}

// ValidateConfig rejects an invalid binding before any execution is
// scheduled. secretNames are the binding's selected secrets.
func ValidateConfig(raw json.RawMessage, secretNames []string) error {
	c, err := ParseConfig(raw)
	if err != nil {
		return err
	}
	if c.APIKeySecret != "" && !slices.Contains(secretNames, c.APIKeySecret) {
		return refuse(extension.Invalid("/api_key_secret", "secret_not_selected", "api_key_secret names a secret the binding does not select; add it to the binding's secret_names"))
	}
	return nil
}

// Playbook is the playbook a binding config starts turns on
// (extension.PlaybookNamer), "" for none.
func Playbook(raw json.RawMessage) string {
	c, err := ParseConfig(raw)
	if err != nil || c.Playbook == "-" {
		return ""
	}
	return c.Playbook
}

// offers reports whether the config's operations narrowing lets op become
// a tool.
func (c Config) offers(op string) bool {
	named, offered := false, false
	for _, pattern := range c.Operations {
		if denied, ok := strings.CutPrefix(pattern, "!"); !ok {
			named = true
			offered = offered || matches(pattern, op)
		} else if matches(denied, op) {
			return false
		}
	}
	return offered || !named
}

// matches reports whether pattern, an operation or a namespace as name.*, is or
// holds op.
func matches(pattern, op string) bool {
	prefix, ok := strings.CutSuffix(pattern, ".*")
	return ok && strings.HasPrefix(op, prefix+".") || pattern == op
}

// BindingFields describe a binding's config for the operator's catalogue
// (manifest fields).
func BindingFields() []protocol.FieldDecl {
	return []protocol.FieldDecl{
		{Name: "base_url", Help: "the endpoint's API root; requests go to <base_url>/chat/completions", Required: true},
		{Name: "model", Help: "the request's model", Required: true},
		{Name: "models", Help: "models a Work may pick with model in its context; any other Work uses model"},
		{Name: "api_key_secret", Help: "a selected secret sent as the bearer token"},
		{Name: "headers", Help: "added to every request; may not carry credentials"},
		{Name: "playbook", Help: "the playbook a turn starts on; none (or -) starts it on the rendered Work alone"},
		{Name: "plugin_dir", Help: "holds the playbooks as <dir>/skills/<playbook>/SKILL.md; the host's own by default", Playbooks: true},
		{Name: "args", Help: "the playbook's argument template", Default: "{number}"},
		{Name: "asks", Help: "which turn statuses leave the Work with a person, and for what, as {status: words}, over the default of help: an answer and review: a review; an empty value asks for nothing"},
		{Name: "operations", Help: "narrows which granted operations become tools: names, name.* for a namespace, or either with ! before it to leave it out"},
		{Name: "max_rounds", Help: "the most requests one attempt makes", Default: "30"},
		{Name: "timeout_seconds", Help: "one request's time limit", Default: "300"},
		{Name: "handoff_tokens", Help: "a turn after one whose last request carried more prompt tokens starts afresh from the note; 0 turns it off", Default: "100000"},
		{Name: "request", Help: "passed through in every request's body (temperature, max_tokens); the executor's own fields are reserved"},
	}
}

// expand fills an argument template: {key} is the Work's first
// correlation key other than its lineage key (domain.SubjectKey), {number}
// the first number in it (the key when it has none) and {work} the Work ID.
func expand(template string, w domain.Work) string {
	key := ""
	if k, ok := domain.SubjectKey(w.CorrelationKeys); ok {
		key = k.ExternalID
	}
	number := regexp.MustCompile(`\d+`).FindString(key)
	if number == "" {
		number = key
	}
	return strings.NewReplacer("{key}", key, "{number}", number, "{work}", string(w.ID)).Replace(template)
}

// model is the model for w's turns: the one its context names when the
// binding lists it in models, else the binding's model.
func (c Config) model(w domain.Work) string {
	if len(c.Models) == 0 || len(w.Context.Data) == 0 {
		return c.Model
	}
	var ctx struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(w.Context.Data, &ctx) == nil && slices.Contains(c.Models, ctx.Model) {
		return ctx.Model
	}
	return c.Model
}
