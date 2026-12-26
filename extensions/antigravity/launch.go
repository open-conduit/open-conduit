package antigravity

import "github.com/open-conduit/open-conduit/extension"

// InteractiveLaunch is the command that starts the Antigravity CLI on a
// playbook in the operator's terminal. The CLI has no command to start one of
// its skills with: the playbook, without its skill frontmatter, is the
// session's first message. It runs in the mode the operator has chosen for it,
// and asks them about what that mode doesn't allow. The request's allowed
// commands therefore may still ask, which is the safe side of what the host
// allowed.
func InteractiveLaunch(r extension.InteractiveLaunchRequest) extension.InteractiveLaunchSpec {
	program := r.Program
	if program == "" {
		program = "agy"
	}
	return extension.InteractiveLaunchSpec{Argv: []string{program, "--prompt-interactive", stripFrontmatter(r.Playbook)}}
}

// LaunchNames: `init --with agy` picks this executor too.
func LaunchNames() []string { return []string{"agy"} }
