package claudecode

import "github.com/open-conduit/open-conduit/protocol"

// bindingFields describe a claude-code binding's config for the operator's
// catalogue (manifest fields).
func bindingFields() []protocol.FieldDecl {
	return []protocol.FieldDecl{
		{Name: "binary", Default: "claude"},
		{Name: "model", Default: "opus"},
		{Name: "permission_mode", Default: "bypassPermissions"},
		{Name: "playbook", Help: "the playbook skill turns start on, as the extension's setup writes it; none (or -) starts them on the rendered Work alone"},
		{Name: "plugin_dir", Playbooks: true},
		{Name: "args", Help: "a template of {key}, {number} and {work}", Default: "{number}"},
		{Name: "structured", Help: "end each turn with a status, which the outcome comes from; without one, a turn that ends completes the Work", Default: "true"},
		{Name: "status_schema", Default: "core.turn.v1"},
		{Name: "asks", Help: "which turn statuses leave the Work with a person, and for what, as {status: words}, over the default of help: an answer and review: a review; an empty value asks for nothing"},
		{Name: "reply", Help: "text: a turn's final text is its reply, and a turn that ends without one is asked for it once", Options: []string{"text"}},
		{Name: "branch", Help: "the workspace branch template, of {key}, {number} and {work}"},
		{Name: "workspace_mode", Help: "the mode asked of the binding's resource; git has work, fresh, shared and clone", Default: "work"},
		{Name: "dir", Help: "a folder a workspace-free binding runs in, as-is"},
		{Name: "handoff_minutes", Help: "how long after a turn the session counts as cold", Default: "55"},
		{Name: "cold_turns", Help: "what a turn does once the session is handoff_minutes old", Default: "handoff", Options: []string{"handoff", "resume"}},
		{Name: "handoff_tokens", Help: "a turn after one that ended with more context starts afresh from the handoff note; 0 turns it off", Default: "400000"},
		{Name: "auto_compact_tokens", Help: "where Claude Code compacts mid-turn (CLAUDE_CODE_AUTO_COMPACT_WINDOW); 0 leaves its own", Default: "600000"},
		{Name: "env"},
		{Name: "pass_env"},
		{Name: "secret_env"},
		{Name: "extra_args"},
		{Name: "builtin_tools", Help: "the only built-in tools offered; [] turns them all off"},
		{Name: "strict_mcp", Help: "the toolbelt is the only MCP server: none of the operator's, a project's or claude.ai's load", Default: "false"},
		{Name: "models", Help: "models a Work may pick with model in its context"},
		{Name: "provider", Help: "an Anthropic-compatible endpoint other than Anthropic's: base_url, and auth_token_secret, a selected secret sent as the bearer token"},
		{Name: "usage", Help: "doctor reads the subscription usage windows of this binding's Claude login; not with a provider", Default: "false"},
		{Name: "home_seed", Help: "a folder copied into a container binding's home for a Work on its first use, without its .credentials.json"},
	}
}
