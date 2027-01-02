package chatcompletions

import (
	"strings"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/protocol"
)

const (
	// ConfigCheckName is what on a binding does nothing with this executor.
	ConfigCheckName = Name + "-config"
	// PlaybookCheckName is whether each binding's plugin_dir has its playbook.
	PlaybookCheckName = Name + "-playbook"
)

// ConfigCheck is chat-completions-config, which config check runs too. A turn is
// requests this package makes: it starts no process and opens no workspace, so
// what a binding sets for either reaches nothing.
func ConfigCheck() inproc.Check {
	return modelprovider.ConfigCheck(Name, func(b protocol.CheckBinding) []string {
		var notes []string
		// The GitHub tools take the repository they may use from the resource,
		// so a binding granted one may have a resource for that alone.
		if b.Resource != nil && !granted(b, "github.*") {
			notes = append(notes, "resource gives its turns no workspace: this executor runs no commands and reads no files, so none is made. All it does is say which GitHub repository the binding's tools may use, and the binding is granted no GitHub operation; remove resource, or use an executor that works in a checkout")
		}
		if len(b.PassEnv) > 0 {
			notes = append(notes, "pass_env does nothing: this executor starts no process to give the variables to; remove it. For the executor's own requests to see a variable of the daemon's, such as a proxy, name it in settings.extensions."+Name+".pass_env")
		}
		return notes
	})
}

// granted reports whether the binding is granted, or offers in a grant, an
// operation that pattern matches: a name, or name.* for a namespace.
func granted(b protocol.CheckBinding, pattern string) bool {
	prefix, namespace := strings.CutSuffix(pattern, "*")
	for _, ops := range [][]string{b.Operations, b.OfferedOperations} {
		for _, op := range ops {
			if op == pattern || namespace && strings.HasPrefix(op, prefix) {
				return true
			}
		}
	}
	return false
}

// PlaybookCheck is chat-completions-playbook.
func PlaybookCheck() inproc.Check {
	return modelprovider.PlaybookCheck(Name, func(b protocol.CheckBinding) (string, string) {
		c, err := ParseConfig(b.Config)
		if err != nil {
			return "", ""
		}
		return c.PluginDir, c.Playbook
	}, modelprovider.SkillFile)
}
