package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// Config is the strictly checked binding `config` object. Every field is
// optional.
type Config struct {
	// Binary is the Codex CLI (default "codex", found on PATH).
	Binary string `json:"binary,omitempty"`
	// Model is passed as --model; empty keeps Codex's own default.
	Model string `json:"model,omitempty"`
	// Sandbox is Codex's own sandbox_mode for the commands the agent runs:
	// read-only, workspace-write or danger-full-access (the default, like
	// Claude Code's bypassPermissions: the agent pushes and calls the
	// network). Approvals are always off: nobody is there to answer them.
	Sandbox string `json:"sandbox,omitempty"`
	// Playbook is the playbook a turn starts on: its text is the start of
	// the turn's prompt. "-" or empty means none.
	Playbook string `json:"playbook,omitempty"`
	// PluginDir holds the playbooks, as <dir>/skills/<playbook>/SKILL.md.
	// Default: the host's own (ExecutionContext.PlaybookDir).
	PluginDir string `json:"plugin_dir,omitempty"`
	// Args is the playbook's argument template (default {number}).
	Args string `json:"args,omitempty"`
	// Structured ends each turn with a status (default true) and maps it to
	// the outcome.
	Structured *bool `json:"structured,omitempty"`
	// Asks says which statuses leave the Work with a person and for what,
	// over the playbooks' own (modelprovider.DefaultAsks).
	Asks modelprovider.Asks `json:"asks,omitempty"`
	// Branch and WorkspaceMode are the workspace request. Branch's {key} is
	// the item the Work is on (extension.ItemOf).
	Branch        string `json:"branch,omitempty"`
	WorkspaceMode string `json:"workspace_mode,omitempty"`
	// Dir is an absolute folder a workspace-free binding's sessions run in.
	Dir string `json:"dir,omitempty"`
	// Env adds explicit non-secret variables after the baseline.
	Env map[string]string `json:"env,omitempty"`
	// PassEnv names additional variables of the executor's own process
	// admitted to the baseline. Out of process that environment is
	// sanitized: the daemon's variables come through the binding's
	// pass_env (ExecutionContext.HostEnv) instead, and validating a config
	// that sets this warns so.
	PassEnv []string `json:"pass_env,omitempty"`
	// SecretEnv maps binding secret names to variable names.
	SecretEnv map[string]string `json:"secret_env,omitempty"`
	// ExtraArgs are added to every `codex exec`; they may not set the
	// session, the output files, the sandbox, the approval policy, the
	// model or the toolbelt's MCP server, by flag or -c override.
	ExtraArgs []string `json:"extra_args,omitempty"`
	// TimeoutSeconds bounds a segment; the deadline survives restart.
	TimeoutSeconds int64 `json:"timeout_seconds,omitempty"`
	// HandoffMinutes is how long after a turn the thread counts as cold
	// (default 55, as Claude Code's).
	HandoffMinutes *int `json:"handoff_minutes,omitempty"`
	// ColdTurns is what a cold turn does: "handoff" starts a new thread from
	// the last turn's handoff note, "resume" resumes the thread (default
	// "handoff").
	ColdTurns string `json:"cold_turns,omitempty"`
	// HandoffTokens starts a fresh thread from the last turn's handoff note
	// when that turn ended with more context than this (default 200000; 0
	// turns it off and always resumes).
	HandoffTokens *int64 `json:"handoff_tokens,omitempty"`
	// Provider is a model provider other than Codex's default, written as
	// Codex's model_provider and model_providers.<id> overrides.
	Provider *Provider `json:"provider,omitempty"`
	// AutoCompactTokens is where Codex compacts a thread in the middle of a
	// turn, passed as -c model_auto_compact_token_limit (default 250000; 0
	// leaves Codex's own). A -c in extra_args overrides it.
	AutoCompactTokens *int64 `json:"auto_compact_tokens,omitempty"`
}

// What a cold turn does (Config.ColdTurns).
const (
	ColdHandoff = "handoff"
	ColdResume  = "resume"
)

// The context limits on by default, under the context windows of Codex's
// models: a turn after one that ended with more context than
// DefaultHandoffTokens starts a fresh thread from the handoff note, and
// Codex compacts in the middle of a turn at DefaultAutoCompactTokens.
const (
	DefaultHandoffTokens     int64 = 200_000
	DefaultAutoCompactTokens int64 = 250_000
)

const maxTimeoutSeconds = 365 * 24 * 60 * 60

var (
	envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// ErrConfig is returned for a binding config the executor rejects.
	// Messages never echo configured values.
	ErrConfig = errors.New("invalid codex binding config")
	sandboxes = []string{"read-only", "workspace-write", "danger-full-access"}
	// forbidden are the flags extra_args may not carry: the session, the
	// output the executor reads and the approval and sandbox it sets.
	forbidden = []string{"--json", "--output-schema", "-o", "--output-last-message", "--last", "-s", "--sandbox", "-a", "--ask-for-approval", "-C", "--cd", "--ephemeral", "-m", "--model", "--full-auto", "--dangerously-bypass-approvals-and-sandbox", "--yolo"}
	// forbiddenKeys are the config keys a -c/--config override in
	// extra_args may not set; a later -c wins in Codex, so these would
	// replace the executor's own.
	forbiddenKeys = []string{"sandbox_mode", "approval_policy", "model"}
)

// errReservedArg refuses one of extra_args that sets what the executor does.
const errReservedArg = "extra_args may not set the session, output, sandbox, approvals, model or toolbelt"

// refuse is ce as the executor's refusal of a binding config, nil when it holds
// nothing: ErrConfig, with the diagnostics that say which field is wrong and
// why. They are all of it that a person is shown.
func refuse(ce *extension.ConfigError) error { return ce.RefusedAs(ErrConfig) }

// reserved names no earlier environment layer may set.
func reserved(name string) bool { return strings.HasPrefix(strings.ToUpper(name), "OS_") }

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
	for _, f := range [][2]string{{"/binary", c.Binary}, {"/model", c.Model}, {"/args", c.Args}, {"/branch", c.Branch}, {"/workspace_mode", c.WorkspaceMode}, {"/dir", c.Dir}, {"/plugin_dir", c.PluginDir}} {
		nul(f[0], f[1])
	}
	for i, a := range c.ExtraArgs {
		nul(extension.ConfigPointer("extra_args", i), a)
	}
	if c.Binary == "" {
		c.Binary = "codex"
	}
	if c.Sandbox == "" {
		c.Sandbox = "danger-full-access"
	}
	if !slices.Contains(sandboxes, c.Sandbox) {
		ce.Add("/sandbox", "unknown_sandbox", "sandbox must be read-only, workspace-write or danger-full-access")
	}
	if asks, err := c.Asks.Resolve(); err != nil {
		ce.Add("/asks", "invalid_asks", err.Error())
	} else {
		c.Asks = asks
	}
	if c.Args == "" {
		c.Args = "{number}"
	}
	if c.Structured == nil {
		t := true
		c.Structured = &t
	}
	if c.Playbook != "" && c.Playbook != "-" && !regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`).MatchString(c.Playbook) {
		ce.Add("/playbook", "invalid_playbook", "playbook must be a skill name (lower-case letters, digits and dashes), or - for none")
	}
	for _, f := range [][2]string{{"dir", c.Dir}, {"plugin_dir", c.PluginDir}} {
		if p := f[1]; p != "" && (!filepath.IsAbs(p) || filepath.Clean(p) != p) {
			ce.Add("/"+f[0], "invalid_path", f[0]+" must be a clean absolute path")
		}
	}
	if c.HandoffMinutes == nil {
		n := 55
		c.HandoffMinutes = &n
	}
	if *c.HandoffMinutes < 0 || *c.HandoffMinutes > 7*24*60 {
		ce.Add("/handoff_minutes", "out_of_range", "handoff_minutes must be between 0 and 10080")
	}
	switch c.ColdTurns {
	case "":
		c.ColdTurns = ColdHandoff
	case ColdHandoff, ColdResume:
	default:
		ce.Add("/cold_turns", "unknown_cold_turns", "cold_turns must be handoff or resume")
	}
	if c.HandoffTokens == nil {
		n := DefaultHandoffTokens
		c.HandoffTokens = &n
	}
	if c.AutoCompactTokens == nil {
		n := DefaultAutoCompactTokens
		c.AutoCompactTokens = &n
	}
	if *c.HandoffTokens < 0 {
		ce.Add("/handoff_tokens", "out_of_range", "handoff_tokens must not be negative; 0 turns it off")
	}
	if *c.AutoCompactTokens < 0 {
		ce.Add("/auto_compact_tokens", "out_of_range", "auto_compact_tokens must not be negative; 0 leaves Codex's own")
	}
	c.checkExtraArgs(ce)
	for _, name := range slices.Sorted(maps.Keys(c.Env)) {
		if !envName.MatchString(name) || reserved(name) || strings.ContainsRune(c.Env[name], 0) {
			ce.Add(extension.ConfigPointer("env", name), "invalid_env_name", "env names must be valid, non-reserved (OS_*) variables")
		}
	}
	for i, name := range c.PassEnv {
		if !envName.MatchString(name) || reserved(name) {
			ce.Add(extension.ConfigPointer("pass_env", i), "invalid_env_name", "pass_env names must be valid, non-reserved (OS_*) variables")
		}
	}
	for _, secret := range slices.Sorted(maps.Keys(c.SecretEnv)) {
		if name := c.SecretEnv[secret]; secret == "" || !envName.MatchString(name) || reserved(name) {
			ce.Add(extension.ConfigPointer("secret_env", secret), "invalid_env_name", "secret_env must map secret names to valid, non-reserved (OS_*) variables")
		}
	}
	if c.TimeoutSeconds < 0 || c.TimeoutSeconds > maxTimeoutSeconds {
		ce.Add("/timeout_seconds", "out_of_range", "timeout_seconds must be between 0 and 31536000")
	}
	c.checkProvider(ce)
	if err := refuse(ce); err != nil {
		return Config{}, err
	}
	return c, nil
}

// checkExtraArgs adds to ce each of extra_args that sets, as a flag or as a
// -c/--config override, what the executor sets itself: the session, output,
// sandbox, approval policy, model and toolbelt server, and the provider's
// overrides (overrideConflict).
func (c Config) checkExtraArgs(ce *extension.ConfigError) {
	for i := 0; i < len(c.ExtraArgs); i++ {
		a, path := c.ExtraArgs[i], extension.ConfigPointer("extra_args", i)
		flag, _, _ := strings.Cut(a, "=")
		if slices.Contains(forbidden, flag) || a == "resume" {
			ce.Add(path, "reserved_argument", errReservedArg)
			continue
		}
		var override string
		switch {
		case a == "-c" || a == "--config":
			if i+1 == len(c.ExtraArgs) {
				ce.Add(path, "missing_value", "-c and --config must be followed by the key=value they set")
				continue
			}
			i++
			override, path = c.ExtraArgs[i], extension.ConfigPointer("extra_args", i)
		case strings.HasPrefix(a, "--config="):
			override = strings.TrimPrefix(a, "--config=")
		case strings.HasPrefix(a, "-c"):
			override = strings.TrimPrefix(strings.TrimPrefix(a, "-c"), "=")
		default:
			continue
		}
		key, value, _ := strings.Cut(override, "=")
		key = strings.NewReplacer(" ", "", "\t", "", `"`, "", "'", "").Replace(key)
		if slices.Contains(forbiddenKeys, key) || key == "mcp_servers" || key == "mcp_servers."+mcpServer || strings.HasPrefix(key, "mcp_servers."+mcpServer+".") {
			ce.Add(path, "reserved_argument", errReservedArg)
		} else if msg := c.overrideConflict(key, value); msg != "" {
			ce.Add(path, "provider_conflict", msg)
		}
	}
}

// workspaceRequest is where c's turns are to run.
func (c Config) workspaceRequest() modelprovider.Workspace {
	return modelprovider.Workspace{Branch: c.Branch, Mode: c.WorkspaceMode, Dir: c.Dir}
}

// secretVariable is the environment name for one selected secret.
func (c Config) secretVariable(secret string) string {
	if name, ok := c.SecretEnv[secret]; ok {
		return name
	}
	b := []byte(strings.ToUpper(secret))
	for i, ch := range b {
		if !(ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_') {
			b[i] = '_'
		}
	}
	name := string(b)
	if name == "" || name[0] >= '0' && name[0] <= '9' {
		name = "_" + name
	}
	return name
}

// ValidateConfig rejects an invalid binding before any execution is
// scheduled. secretNames are the binding's selected secrets.
func ValidateConfig(raw json.RawMessage, secretNames []string) error {
	return ValidateConfigWithResource(raw, secretNames, false)
}

// ValidateConfigWithResource is ValidateConfig for a binding that has a resource
// or doesn't.
func ValidateConfigWithResource(raw json.RawMessage, secretNames []string, resource bool) error {
	c, err := ParseConfig(raw)
	if err != nil {
		return err
	}
	ce := &extension.ConfigError{}
	for _, secret := range slices.Sorted(maps.Keys(c.SecretEnv)) {
		if !slices.Contains(secretNames, secret) {
			ce.Add(extension.ConfigPointer("secret_env", secret), "secret_not_selected", "secret_env names a secret the binding does not select; add it to the binding's secret_names or remove it here")
		}
	}
	if c.Provider != nil && c.Provider.APIKeySecret != "" && !slices.Contains(secretNames, c.Provider.APIKeySecret) {
		ce.Add("/provider/api_key_secret", "secret_not_selected", "provider.api_key_secret names a secret the binding does not select; add it to the binding's secret_names")
	}
	for _, secret := range secretNames {
		if c.providerKey(secret) {
			continue
		}
		if reserved(c.secretVariable(secret)) {
			ce.Add("/secret_env", "reserved_env", "a selected secret maps to a reserved OS_* variable; set secret_env")
		}
	}
	modelprovider.CheckSecretVariables(ce, secretNames, c.SecretEnv, func(secret string) string {
		if c.providerKey(secret) {
			return providerKeyVar
		}
		return c.secretVariable(secret)
	})
	c.workspaceRequest().Validate(ce, resource)
	return refuse(ce)
}

// ConfigWarnings are what the executor warns an operator about in a valid
// binding config (extension.ConfigWarner): an executor-config pass_env,
// which reaches only the executor's own sanitized process.
func ConfigWarnings(raw json.RawMessage) []string {
	c, err := ParseConfig(raw)
	if err != nil || len(c.PassEnv) == 0 {
		return nil
	}
	return []string{"config.pass_env admits only variables of the executor's own process, which runs as a package with a sanitized environment; to pass variables of the daemon's environment (a proxy, CODEX_HOME), name them in the binding's pass_env"}
}

// ResourceMode is the workspace mode a binding requests (default "work":
// the session belongs to the Work, so its folder must last across turns).
func ResourceMode(raw json.RawMessage) string {
	c, err := ParseConfig(raw)
	if err != nil || c.WorkspaceMode == "" {
		return "work"
	}
	return c.WorkspaceMode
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

// expand fills an argument template: {key} is the Work's first
// correlation key other than its lineage key (domain.SubjectKey), {number} the first number in it (the key when it has
// none) and {work} the Work ID.
func expand(template string, w domain.Work) string {
	key := ""
	if k, ok := domain.SubjectKey(w.CorrelationKeys); ok {
		key = k.ExternalID
	}
	return fill(template, key, w.ID)
}

func fill(template, key string, work domain.ID) string {
	number := regexp.MustCompile(`\d+`).FindString(key)
	if number == "" {
		number = key
	}
	return strings.NewReplacer("{key}", key, "{number}", number, "{work}", string(work)).Replace(template)
}

// branch is the workspace branch w asks for. Its {key} is the item w is on
// (extension.ItemOf), so all Work on one item shares the branch.
func (c Config) branch(w domain.Work) string { return fill(c.Branch, extension.ItemOf(w), w.ID) }
