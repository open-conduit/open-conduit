package shell

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
)

// Config is the strictly checked binding `config` object owned by this executor.
// Exactly one of Command (run by /bin/sh -c) or Argv is required.
type Config struct {
	Command string   `json:"command,omitempty"`
	Argv    []string `json:"argv,omitempty"`
	// Dir is an absolute working directory. Without it the command runs in a
	// private per-segment scratch directory: no workspace is required.
	Dir string `json:"dir,omitempty"`
	// Env adds explicit non-secret variables after the sanitized baseline.
	Env map[string]string `json:"env,omitempty"`
	// SecretEnv maps binding secret names to variable names. Unmapped selected
	// secrets use their upper-cased name with other characters replaced by _.
	SecretEnv map[string]string `json:"secret_env,omitempty"`
	// TimeoutSeconds bounds the process tree; the deadline survives restart.
	TimeoutSeconds int64 `json:"timeout_seconds,omitempty"`
}

const maxTimeoutSeconds = 365 * 24 * 60 * 60

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// reserved reports toolbelt protocol variables that no earlier environment layer
// may set or override.
func reserved(name string) bool { return strings.HasPrefix(strings.ToUpper(name), "OS_") }

// ErrConfig is returned for a binding config the executor rejects. Messages never
// echo configured values.
var ErrConfig = errors.New("invalid shell binding config")

// refuse is ce as the executor's refusal of a binding config, nil when it holds
// nothing: ErrConfig, with the diagnostics that say which field is wrong and
// why. They are all of it that a person is shown.
func refuse(ce *extension.ConfigError) error { return ce.RefusedAs(ErrConfig) }

// ParseConfig strictly decodes and validates a binding config object. Its
// refusal is ErrConfig and an *extension.ConfigError naming every field that is
// wrong.
func ParseConfig(data []byte) (Config, error) {
	var c Config
	if err := extension.DecodeConfig(data, &c); err != nil {
		return Config{}, fmt.Errorf("%w: %w", ErrConfig, err)
	}
	ce := &extension.ConfigError{}
	switch {
	case c.Command == "" && len(c.Argv) == 0:
		ce.Add("", "command_required", "exactly one of command or argv is required")
	case c.Command != "" && len(c.Argv) > 0:
		ce.Add("/argv", "command_conflict", "exactly one of command or argv is required; remove one")
	case len(c.Argv) > 0 && c.Argv[0] == "":
		ce.Add("/argv/0", "program_required", "argv[0] must name a program")
	}
	nul := func(path, s string) {
		if strings.ContainsRune(s, 0) {
			ce.Add(path, "invalid_string", "strings must not contain NUL")
		}
	}
	nul("/command", c.Command)
	for i, a := range c.Argv {
		nul(extension.ConfigPointer("argv", i), a)
	}
	if nul("/dir", c.Dir); c.Dir != "" && (!filepath.IsAbs(c.Dir) || filepath.Clean(c.Dir) != c.Dir) {
		ce.Add("/dir", "invalid_path", "dir must be a clean absolute path")
	}
	for _, name := range slices.Sorted(maps.Keys(c.Env)) {
		if !envName.MatchString(name) || reserved(name) || strings.ContainsRune(c.Env[name], 0) {
			ce.Add(extension.ConfigPointer("env", name), "invalid_env_name", "env names must be valid, non-reserved (OS_*) variables")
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

// ValidateConfig lets configuration loading reject an invalid binding before
// any execution is scheduled. secretNames are the binding's selected secrets.
func (e *Executor) ValidateConfig(raw json.RawMessage, secretNames []string) error {
	return e.ValidateConfigWithResource(raw, secretNames, false)
}

// ValidateConfigWithResource is ValidateConfig for a binding that has a resource
// or doesn't (extension.ResourceConfigValidator).
func (e *Executor) ValidateConfigWithResource(raw json.RawMessage, secretNames []string, resource bool) error {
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
	taken := map[string]string{}
	for _, secret := range secretNames {
		name := c.secretVariable(secret)
		if first, ok := taken[name]; !ok {
			taken[name] = secret
		} else if first != secret {
			path := "/secret_env"
			if _, ok := c.SecretEnv[secret]; ok {
				path = extension.ConfigPointer("secret_env", secret)
			}
			ce.AddLater(path, "duplicate_env", "two of the binding's secrets go to the variable "+name+", which can hold only one; map each to a variable of its own in secret_env")
		}
	}
	if resource && c.Dir != "" {
		ce.AddLater("/dir", "resource_conflict", "dir is where the runs of a binding without a resource run, and this one has a resource; remove one of them")
	}
	return refuse(ce)
}

// Settings lists the binding config fields safe to show an operator
// (extension.SettingsDescriber): only the timeout, never the command, its
// arguments or environment.
func (e *Executor) Settings(raw json.RawMessage) []extension.Setting {
	c, err := ParseConfig(raw)
	if err != nil {
		return nil
	}
	return []extension.Setting{{Name: "timeout_seconds", Value: c.TimeoutSeconds}}
}
