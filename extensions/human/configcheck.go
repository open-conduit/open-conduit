package human

import (
	"strings"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// Checks: what an entry's config says that isn't what it does.
func (*Extension) Checks() []inproc.Check {
	return []inproc.Check{inproc.ConfigCheck(reviewGates)}
}

// reviewGates warns of a gate that names operations and bindings, which reads
// as the calls of those bindings and is every binding's calls, and the start of
// those bindings' Work too. One with for_bindings says whose calls it means.
func reviewGates(_ protocol.CheckConfig, scope protocol.CheckScope, n *inproc.ConfigNotes) {
	for _, e := range scope.Entries {
		if e.Inherited {
			continue
		}
		c, err := ParseConfig(e.Config)
		if err != nil {
			continue
		}
		for i, g := range c.Gates {
			if len(g.Operations) == 0 || len(g.Bindings) == 0 || len(g.ForBindings) > 0 {
				continue
			}
			n.Add(scope.ID, "entry %s: gates[%d] has operations and bindings, and neither narrows the other: a call of its operations from any binding waits for approval, and so does Work on %s before it starts; to hold only those bindings' calls, name them in for_bindings instead of bindings",
				e.Name, i, strings.Join(g.Bindings, ", "))
		}
	}
}
