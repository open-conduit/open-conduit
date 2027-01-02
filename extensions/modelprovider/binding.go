package modelprovider

import "github.com/open-conduit/open-conduit/extension"

// Workspace is what an agent executor's binding config says about where its
// turns run: the branch and mode it asks the binding's resource for, or the
// folder they run in without one.
type Workspace struct{ Branch, Mode, Dir string }

// Check adds to ce what would fail every turn of a binding that has a resource.
func (w Workspace) Check(ce *extension.ConfigError, resource bool) {
	if resource && w.Dir != "" {
		ce.Add("/dir", "resource_conflict", "dir is where the turns of a binding without a resource run, and this one has a resource; remove one of them")
	}
}
