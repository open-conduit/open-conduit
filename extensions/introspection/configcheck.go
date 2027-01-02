package introspection

import (
	"slices"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// processes reports whether a route of the scope takes its run of that work.
func processes(scope protocol.CheckScope, run string) bool {
	return slices.ContainsFunc(inproc.Routed(scope, Type), func(r protocol.CheckRoute) bool {
		rc, err := ParseRoute(r.Config)
		return err != nil || rc.Work == run
	})
}

// reviewConfig warns of a daily run nothing takes, and of a route in a scope
// where nothing makes what it takes. A route for reports is left alone: a scope
// can have it ready, and reports wait for the triage without one.
func reviewConfig(cfg protocol.CheckConfig, scope protocol.CheckScope, n *inproc.ConfigNotes) {
	for _, r := range inproc.Routed(scope, Type) {
		rc, err := ParseRoute(r.Config)
		if err != nil || r.Inherited || rc.Work == WorkReport {
			continue
		}
		// A scope may hold routes for its children and leave them the entry.
		if len(scope.Entries) == 0 && !slices.ContainsFunc(cfg.Scopes, func(s protocol.CheckScope) bool {
			return len(s.Entries) > 0 && slices.ContainsFunc(s.Routes, func(o protocol.CheckRoute) bool {
				return o.Inherited && o.Name == r.Name && o.Handler == r.Handler
			})
		}) {
			n.Add(scope.ID, "route %s takes introspection's %s, and the scope has no introspection entry to start one, so it takes nothing; add an introspection entry to the scope, or remove the route", r.Name, rc.Work)
		}
	}
	for _, run := range Runs {
		// The last entry that has it is the one that counts (Config.over).
		var e protocol.CheckEntry
		for _, x := range scope.Entries {
			if c, err := ParseConfig(x.Config); err == nil && (run == WorkSweep && c.Sweep != nil || run == WorkTriage && c.Triage != nil) {
				e = x
			}
		}
		if e.Name == "" || e.Inherited || processes(scope, run) {
			continue
		}
		// The route may be a child's, which has the entry from here.
		if slices.ContainsFunc(cfg.Scopes, func(s protocol.CheckScope) bool {
			return slices.ContainsFunc(s.Entries, func(o protocol.CheckEntry) bool { return o.Inherited && o.Name == e.Name }) && processes(s, run)
		}) {
			continue
		}
		n.Add(scope.ID, `entry %s: %s has a schedule, and no introspection route of the scope takes it, so nothing runs when it is due; add a route with the handler introspection and the config {"work": %q}, or remove %s from the entry`, e.Name, run, run, run)
	}
}
