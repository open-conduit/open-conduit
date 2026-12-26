package codex

import "github.com/open-conduit/open-conduit/extensions/modelprovider"

// Setup is `open-conduit init codex`: a scope where Codex does tasks given by
// hand.
var Setup = modelprovider.TaskSetup{Executor: Name, Title: "Codex", LoginEnv: "CODEX_HOME"}
