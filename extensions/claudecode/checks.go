package claudecode

import (
	"slices"
	"strings"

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

// configCheck is claude-code-config, run as a config is validated too. It goes by the
// config as written, which has no workspace_mode where the default applies.
func configCheck() inproc.Check {
	return modelprovider.ConfigCheck(Name, playbookOf, func(b protocol.CheckBinding) []string {
		c, err := ParseConfig(b.Config)
		if err != nil {
			return nil // ValidateConfig reports it
		}
		w := c.workspaceRequest()
		if !sets(b.Config, "workspace_mode") {
			w.Mode = ""
		}
		return w.Review(b)
	})
}

// playbookCheck is claude-code-playbook. A plugin may give a skill as a command.
func playbookCheck() inproc.Check {
	return modelprovider.PlaybookCheck(Name, playbookOf, func(playbook string) []string {
		return append(modelprovider.SkillFile(playbook), "commands/"+playbook+".md")
	})
}

// playbookOf is the playbook a binding starts its turns on and the plugin_dir
// that has it. Another plugin_dir in extra_args may have it, and what a container
// has isn't seen from here.
func playbookOf(b protocol.CheckBinding) (pluginDir, playbook string) {
	c, err := ParseConfig(b.Config)
	if err != nil || b.Isolation == protocol.IsolationContainer || slices.ContainsFunc(c.ExtraArgs, func(a string) bool { return strings.HasPrefix(a, "--plugin-") }) {
		return "", ""
	}
	return c.PluginDir, c.Playbook
}
