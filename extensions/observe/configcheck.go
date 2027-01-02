package observe

import (
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// Checks: what an entry and its routes and bindings say that doesn't meet.
func (*Extension) Checks() []inproc.Check {
	return []inproc.Check{inproc.ConfigCheck(reviewConfig)}
}

// inEffect are the scope and each scope that has something of it from it, as
// has tells: an entry, a route and a binding may each be a parent's, and the
// others its child's.
func inEffect(cfg protocol.CheckConfig, scope protocol.CheckScope, has func(protocol.CheckScope) bool) []protocol.CheckScope {
	out := []protocol.CheckScope{scope}
	for _, s := range cfg.Scopes {
		if s.ID != scope.ID && has(s) {
			out = append(out, s)
		}
	}
	return out
}

func declares(scope protocol.CheckScope, source string) bool {
	return slices.ContainsFunc(scope.Entries, func(e protocol.CheckEntry) bool {
		c, err := ParseConfig(e.Config)
		return err != nil || slices.ContainsFunc(c.Sources, func(s Source) bool { return s.Name == source })
	})
}

func takes(scope protocol.CheckScope, source string) bool {
	return slices.ContainsFunc(inproc.Routed(scope, Type), func(r protocol.CheckRoute) bool {
		rc, err := ParseRoute(r.Config)
		return err != nil || rc.Source == source
	})
}

// reviewConfig warns of sources, routes and reporters that are each valid and
// don't meet, so that an item is refused or starts no Work.
func reviewConfig(cfg protocol.CheckConfig, scope protocol.CheckScope, n *inproc.ConfigNotes) {
	for _, r := range inproc.Routed(scope, Type) {
		rc, err := ParseRoute(r.Config)
		if err != nil || r.Inherited {
			continue
		}
		scopes := inEffect(cfg, scope, func(s protocol.CheckScope) bool {
			return slices.ContainsFunc(s.Routes, func(o protocol.CheckRoute) bool {
				return o.Inherited && o.Name == r.Name && o.Handler == r.Handler
			})
		})
		if !slices.ContainsFunc(scopes, func(s protocol.CheckScope) bool { return declares(s, rc.Source) }) {
			n.Add(scope.ID, "route %s takes the source %s, which no observe entry of the scope has, so it takes nothing; correct the route's source, or add it to an entry's sources", r.Name, rc.Source)
		}
	}
	for _, e := range scope.Entries {
		c, err := ParseConfig(e.Config)
		if err != nil || e.Inherited {
			continue
		}
		scopes := inEffect(cfg, scope, func(s protocol.CheckScope) bool {
			return slices.ContainsFunc(s.Entries, func(o protocol.CheckEntry) bool { return o.Inherited && o.Name == e.Name })
		})
		for _, s := range c.Sources {
			if !slices.ContainsFunc(scopes, func(o protocol.CheckScope) bool { return takes(o, s.Name) }) {
				n.Add(scope.ID, "entry %s: no observe route of the scope takes the source %s, so what is recorded for it is stored and starts nothing; add a route with the handler observe and this source, or remove the source", e.Name, s.Name)
			}
			without := slices.DeleteFunc(slices.Clone(s.Reporters), func(name string) bool {
				return slices.ContainsFunc(scopes, func(o protocol.CheckScope) bool {
					return slices.ContainsFunc(inproc.Granted(o, OpRecord), func(b protocol.CheckBinding) bool { return b.Name == name })
				})
			})
			if len(without) > 0 {
				n.Add(scope.ID, "entry %s: the source %s has reporters that aren't granted %s, so they can't record anything: %s; add the operation to their operations, or take them out of reporters", e.Name, s.Name, OpRecord, strings.Join(without, ", "))
			}
		}
	}
}
