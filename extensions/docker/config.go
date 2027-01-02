package docker

import (
	"encoding/json"
	"regexp"

	"github.com/open-conduit/open-conduit/extension"
)

// Settings are the provider's own part of a binding's container config
// (ContainerConfig.Provider): the Docker context every call uses.
type Settings struct {
	// Context names the Docker CLI context (`docker context ls`), so the
	// daemon a binding runs on never changes with the CLI's current one.
	Context string `json:"context"`
}

var contextPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.+-]*$`)

// ParseConfig strictly reads a binding's container config and the
// provider's settings in it. Its refusal is an *extension.ConfigError naming
// what is wrong.
func ParseConfig(raw json.RawMessage) (extension.ContainerConfig, Settings, error) {
	cfg, err := extension.ParseContainerConfig(raw)
	if err != nil {
		return extension.ContainerConfig{}, Settings{}, err
	}
	var s Settings
	ce := &extension.ConfigError{}
	if err := extension.DecodeConfig(cfg.Provider, &s); err != nil {
		ce.Merge("/provider", &extension.ConfigError{Diagnostics: extension.ConfigDiagnostics(err)})
	} else if !contextPattern.MatchString(s.Context) {
		ce.Add("/provider/context", "invalid_context", "provider.context must be the name of a Docker CLI context, as docker context ls lists them")
	}
	if cfg.Limits.Memory != "" {
		if _, err := extension.ParseMemory(cfg.Limits.Memory); err != nil {
			ce.AddLater("/limits/memory", "invalid_memory", "limits.memory must be a memory size, such as 512m or 4g")
		}
	}
	if err := ce.Err(); err != nil {
		return extension.ContainerConfig{}, Settings{}, err
	}
	return cfg, s, nil
}

// ValidateConfig is ParseConfig for configuration validation.
func ValidateConfig(raw json.RawMessage) error {
	_, _, err := ParseConfig(raw)
	return err
}
