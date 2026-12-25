package inproc

import (
	"fmt"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/protocol"
)

// CodeOutsideUnconfined is the doctor code of an entry that hears people
// outside the organisation on a binding that runs unconfined.
const CodeOutsideUnconfined = "outside_unconfined"

// Unconfined names the bindings an entry of a scope can start that run on the
// host with no sandbox or container, as "binding <name>": those the scope's
// routes to handler start, and also, which the entry starts another way.
func Unconfined(cfg protocol.CheckConfig, scope, handler string, also ...string) []string {
	var out []string
	for _, sc := range cfg.Scopes {
		if sc.ID != scope {
			continue
		}
		started := slices.Clone(also)
		for _, r := range sc.Routes {
			if r.Handler == handler {
				started = append(started, r.Binding)
			}
		}
		for _, name := range started {
			i := slices.IndexFunc(sc.Bindings, func(b protocol.CheckBinding) bool { return b.Name == name })
			if i >= 0 && sc.Bindings[i].Isolation == "" && !slices.Contains(out, "binding "+name) {
				out = append(out, "binding "+name)
			}
		}
	}
	return out
}

// OutsideUnconfined is doctor's note on such an entry: the kinds of outside
// author it admits, and the unconfined bindings.
func OutsideUnconfined(kinds, bindings []string) string {
	return fmt.Sprintf("admit.authors admits people outside your organisation (%s) and %s run unsandboxed on this machine: what they write is untrusted text an agent acts on with your access; run the binding in a sandbox or container",
		strings.Join(kinds, ", "), strings.Join(bindings, ", "))
}
