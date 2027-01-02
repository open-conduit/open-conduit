package antigravity

import (
	"encoding/json"
	"errors"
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
	// Binary is the Antigravity CLI (default "agy", found on PATH).
	Binary string `json:"binary,omitempty"`
	// Model is passed as --model, a name `agy models` lists; empty keeps the
	// CLI's own default. Effort is passed as --effort. The CLI refuses one it
	// doesn't know, and a pair that conflicts.
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	// PermissionMode is what the agent may do unasked: always-proceed (the
	// default, --dangerously-skip-permissions: the agent pushes and calls the
	// network, held only by deny rules), or the CLI's accept-edits or auto
	// mode. Nobody is there to approve what a mode would ask about, so the CLI
	// refuses it and ends the turn.
	PermissionMode string `json:"permission_mode,omitempty"`
	// Allow are the CLI's permission rules, such as command(git), for what
	// accept-edits or auto would ask about.
	Allow []string `json:"allow,omitempty"`
	// Deny are the CLI's permission rules for what the agent may never do,
	// whatever the mode, beside those in the settings.json of the CLI's home
	// (denied). The CLI tells the agent it was refused, and the turn goes on.
	Deny []string `json:"deny,omitempty"`
	// Playbook is the playbook a turn starts on: its text is the start of
	// the turn's prompt. "-" or empty means none.
	Playbook string `json:"playbook,omitempty"`
	// PluginDir holds the playbooks, as <dir>/skills/<playbook>/SKILL.md.
	// Default: the host's own (ExecutionContext.PlaybookDir).
	PluginDir string `json:"plugin_dir,omitempty"`
	// Args is the playbook's argument template (default {number}).
	Args string `json:"args,omitempty"`
	// Structured asks for the turn status with --json-schema (default true)
	// and maps it to the outcome.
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
	// ExtraArgs are added to every launch of the CLI; they may not set what
	// the executor sets itself (forbidden).
	ExtraArgs []string `json:"extra_args,omitempty"`
	// TimeoutSeconds bounds a segment; the deadline survives restart.
	TimeoutSeconds int64 `json:"timeout_seconds,omitempty"`
	// HandoffMinutes is how long after a turn the conversation counts as cold
	// (default 55, as Claude Code's).
	HandoffMinutes *int `json:"handoff_minutes,omitempty"`
	// ColdTurns is what a cold turn does: "handoff" starts a new conversation
	// from the last turn's handoff note, "resume" resumes the old one
	// (default "handoff").
	ColdTurns string `json:"cold_turns,omitempty"`
	// HandoffTokens starts a fresh conversation from the last turn's handoff
	// note when that turn ended with more context than this (default 200000;
	// 0 turns it off and always resumes).
	HandoffTokens *int64 `json:"handoff_tokens,omitempty"`
}

// What a cold turn does (Config.ColdTurns).
const (
	ColdHandoff = "handoff"
	ColdResume  = "resume"
)

// What the agent may do unasked (Config.PermissionMode).
const (
	AlwaysProceed = "always-proceed"
	AcceptEdits   = "accept-edits"
	Auto          = "auto"
)

// DefaultHandoffTokens is the context a turn may end with and still be
// resumed by the next.
const DefaultHandoffTokens int64 = 200_000

const maxTimeoutSeconds = 365 * 24 * 60 * 60

var (
	envName      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	playbookName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	// ErrConfig is returned for a binding config the executor rejects.
	// Messages never echo configured values.
	ErrConfig       = errors.New("invalid antigravity binding config")
	permissionModes = []string{AlwaysProceed, AcceptEdits, Auto}
	// forbidden are the flags extra_args may not carry, without their dashes
	// (the CLI takes one or two): the prompt, the conversation, the output
	// the executor reads, what the agent may do, the model, and those that
	// run something other than one turn on this machine. --sandbox has a
	// message of its own.
	forbidden = []string{"p", "print", "prompt", "i", "prompt-interactive", "print-timeout", "c", "continue", "conversation", "r", "resume",
		"input-format", "output-format", "json-schema", "disable-slash-commands", "settings", "mode", "dangerously-skip-permissions",
		"model", "effort", "hub", "hub-port", "server", "remote-agent", "remote-control", "version", "help", "h"}
	// unsupported are settings of the other coding-agent executors that this
	// CLI can't honour, and what to do instead. A binding moved over from one
	// of them is told so, not just that a field is unknown.
	unsupported = map[string]string{
		"sandbox":             errOwnSandbox,
		"provider":            "provider isn't supported: the Antigravity CLI speaks only the Gemini API. To use another endpoint that speaks it, set env GOOGLE_GEMINI_BASE_URL to its URL, and select its key as GEMINI_API_KEY with secret_env",
		"auto_compact_tokens": "auto_compact_tokens isn't supported: the Antigravity CLI decides for itself when to compact a conversation. handoff_tokens starts a fresh one between turns",
		"usage":               "usage isn't supported: doctor can't read the Antigravity CLI's quota. Run agy usage to see it",
		"builtin_tools":       "builtin_tools isn't supported: the Antigravity CLI can't be started without its own tools. Use permission_mode, allow and deny to limit what they may do",
		"models":              "models isn't supported: a Work can't pick the model of an antigravity binding. Give each model a binding of its own",
		"reply":               "reply isn't supported: an antigravity turn ends with its status, so its text isn't a reply. Have the agent reply with an operation",
		"status_schema":       "status_schema isn't supported: an antigravity turn's status is always core.turn.v1. Set structured to false for a turn without one",
	}
)

// errOwnSandbox refuses the CLI's own terminal sandbox. It is no boundary to
// rely on: where the machine can't run it, the CLI goes on without it and
// says nothing, and on macOS it can't start inside a process sandbox.
const errOwnSandbox = "the Antigravity CLI's own sandbox isn't supported: where the machine can't run it, the CLI carries on without it and doesn't say so. Declare a sandbox or a container on the binding itself, which Open Conduit enforces"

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
		ce := &extension.ConfigError{}
		if !errors.As(err, &ce) {
			ce = extension.Invalid("", "malformed_config", "config must be one JSON object")
		}
		for i, d := range ce.Diagnostics {
			if msg := unsupported[strings.TrimPrefix(d.Path, "/")]; msg != "" {
				ce.Diagnostics[i].Code, ce.Diagnostics[i].Message = "unsupported_setting", msg
			}
		}
		return Config{}, refuse(ce)
	}
	ce := &extension.ConfigError{}
	strs := slices.Concat([]string{c.Binary, c.Model, c.Effort, c.PermissionMode, c.Playbook, c.PluginDir, c.Args, c.Branch, c.WorkspaceMode, c.Dir}, c.ExtraArgs, c.PassEnv, c.Allow, c.Deny)
	if slices.ContainsFunc(strs, func(s string) bool { return strings.ContainsRune(s, 0) }) {
		ce.Add("", "invalid_string", "strings must not contain NUL")
	}
	if c.Binary == "" {
		c.Binary = "agy"
	}
	if c.PermissionMode == "" {
		c.PermissionMode = AlwaysProceed
	}
	if !slices.Contains(permissionModes, c.PermissionMode) {
		ce.Add("/permission_mode", "unknown_permission_mode", "permission_mode must be "+AlwaysProceed+", "+AcceptEdits+" or "+Auto)
	}
	if len(c.Allow) > 0 && c.PermissionMode == AlwaysProceed {
		ce.Add("/allow", "unused_setting", "allow does nothing with permission_mode "+AlwaysProceed+", which asks about nothing; set permission_mode to "+AcceptEdits+" or "+Auto+", or remove allow")
	}
	checkRules(ce, "allow", c.Allow)
	checkRules(ce, "deny", c.Deny)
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
	if c.Playbook != "" && c.Playbook != "-" && !playbookName.MatchString(c.Playbook) {
		ce.Add("/playbook", "invalid_playbook", "playbook must be a skill name")
	}
	for _, f := range [][2]string{{"/dir", c.Dir}, {"/plugin_dir", c.PluginDir}} {
		if p := f[1]; p != "" && (!filepath.IsAbs(p) || filepath.Clean(p) != p) {
			ce.Add(f[0], "invalid_path", "dir and plugin_dir must be clean absolute paths")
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
	if *c.HandoffTokens < 0 {
		ce.Add("/handoff_tokens", "out_of_range", "handoff_tokens must not be negative")
	}
	for i, a := range c.ExtraArgs {
		flag, ok := strings.CutPrefix(a, "-")
		flag, _, _ = strings.Cut(strings.TrimPrefix(flag, "-"), "=")
		path := extension.ConfigPointer("extra_args", i)
		switch {
		case !ok:
		case flag == "sandbox":
			ce.Add(path, "unsupported_setting", errOwnSandbox)
		case slices.Contains(forbidden, flag):
			ce.Add(path, "reserved_argument", "extra_args may not set the prompt, conversation, output, permissions, settings or model, or run a server or a remote agent")
		}
	}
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
	if err := refuse(ce); err != nil {
		return Config{}, err
	}
	return c, nil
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
	for _, secret := range secretNames {
		if reserved(c.secretVariable(secret)) {
			ce.Add("/secret_env", "reserved_env", "a selected secret maps to a reserved OS_* variable; set secret_env")
		}
	}
	modelprovider.CheckSecretVariables(ce, secretNames, c.SecretEnv, c.secretVariable)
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
	return []string{"config.pass_env admits only variables of the executor's own process, which runs as a package with a sanitized environment; to pass variables of the daemon's environment (a proxy, GEMINI_API_KEY), name them in the binding's pass_env"}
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
