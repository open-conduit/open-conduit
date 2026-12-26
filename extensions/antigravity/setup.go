package antigravity

import "github.com/open-conduit/open-conduit/extensions/modelprovider"

// Setup is `open-conduit init antigravity`: a scope where Antigravity does
// tasks given by hand. On Linux its sign-in may be in the desktop's keyring,
// which it reaches over the session bus.
var Setup = modelprovider.TaskSetup{Executor: Name, Title: "Antigravity", LoginEnv: busVar}
