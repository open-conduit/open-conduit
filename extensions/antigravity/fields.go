package antigravity

import "github.com/open-conduit/open-conduit/protocol"

// BindingFields describe an antigravity binding's config (Config) for the
// operator's catalogue (manifest fields).
func BindingFields() []protocol.FieldDecl {
	return []protocol.FieldDecl{
		{Name: "binary", Default: "agy"},
		{Name: "model", Help: "passed as --model, a name agy models lists; empty keeps the CLI's own default"},
		{Name: "effort", Help: "passed as --effort, for a model whose name doesn't say its own"},
		{Name: "permission_mode", Help: "what the agent may do unasked; nobody is there to approve the rest, so the CLI refuses it and ends the turn", Default: AlwaysProceed, Options: permissionModes},
		{Name: "allow", Help: "the CLI's permission rules, such as command(git), for what accept-edits or auto would ask about; they take the place of the allow rules in its own settings.json"},
		{Name: "deny", Help: "the CLI's permission rules, such as command(git push), for what the agent may never do, whatever the mode; the deny rules in its own settings.json hold too"},
		{Name: "playbook", Help: "the playbook a turn starts on; none (or -) starts it on the rendered Work alone"},
		{Name: "plugin_dir", Help: "holds the playbooks as <dir>/skills/<playbook>/SKILL.md; the host's own by default", Playbooks: true},
		{Name: "args", Help: "the playbook's argument template", Default: "{number}"},
		{Name: "structured", Help: "ask for the turn status with --json-schema", Default: "true"},
		{Name: "asks", Help: "which turn statuses leave the Work with a person, and for what, as {status: words}, over the default of help: an answer and review: a review; an empty value asks for nothing"},
		{Name: "branch", Help: "the workspace branch template, of {key}, {number} and {work}"},
		{Name: "workspace_mode", Help: "the mode asked of the binding's resource; git has work, fresh, shared and clone", Default: "work"},
		{Name: "dir", Help: "an absolute folder a workspace-free binding runs in"},
		{Name: "env"},
		{Name: "pass_env"},
		{Name: "secret_env"},
		{Name: "extra_args", Help: "added to every launch of the CLI; may not set the prompt, conversation, output, permissions, settings or model"},
		{Name: "timeout_seconds", Help: "ends a turn sooner than the binding's own timeout_seconds, which is the setting for how long one may run"},
		{Name: "handoff_minutes", Default: "55"},
		{Name: "cold_turns", Help: "what a turn does once the conversation is handoff_minutes old", Default: ColdHandoff, Options: []string{ColdHandoff, ColdResume}},
		{Name: "handoff_tokens", Help: "a turn after one that ended with more context starts afresh from the handoff note; 0 turns it off", Default: "200000"},
	}
}
