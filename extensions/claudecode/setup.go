package claudecode

import "github.com/open-conduit/open-conduit/extensions/modelprovider"

// Setup is `open-conduit init claude-code`: a scope where Claude Code does
// tasks given by hand.
var Setup = modelprovider.TaskSetup{Executor: Name, Title: "Claude Code", LoginEnv: "CLAUDE_CONFIG_DIR"}
