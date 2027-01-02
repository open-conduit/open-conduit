package antigravity

import (
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/protocol"
)

const (
	// ConfigCheckName is what in a binding's config does nothing.
	ConfigCheckName = Name + "-config"
	// PlaybookCheckName is whether each binding's plugin_dir has its playbook.
	PlaybookCheckName = Name + "-playbook"
)

// ConfigCheck is antigravity-config, which config check runs too.
func ConfigCheck() inproc.Check {
	return modelprovider.ConfigCheck(Name, func(b protocol.CheckBinding) []string {
		c, err := ParseConfig(b.Config)
		if err != nil {
			return nil // ValidateConfig reports it
		}
		return append(c.workspaceRequest().Review(b), modelprovider.ReviewTimeout(c.TimeoutSeconds, b)...)
	})
}

// PlaybookCheck is antigravity-playbook.
func PlaybookCheck() inproc.Check {
	return modelprovider.PlaybookCheck(Name, func(b protocol.CheckBinding) (string, string) {
		c, err := ParseConfig(b.Config)
		if err != nil {
			return "", ""
		}
		return c.PluginDir, c.Playbook
	}, modelprovider.SkillFile)
}
