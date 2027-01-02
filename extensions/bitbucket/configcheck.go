package bitbucket

import (
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/extensions/tracker"
	"github.com/open-conduit/open-conduit/protocol"
)

// reviewConfig notes an entry or a route that is valid and does nothing. That
// an entry's tracker is one the scope has, with the same keys, can't be seen
// from here: the view has only this extension's own entries.
func reviewConfig(cfg protocol.CheckConfig, scope protocol.CheckScope, n *inproc.ConfigNotes) {
	routes := inproc.Routed(scope, Type)
	for _, e := range scope.Entries {
		s, err := parseSettings(e.Config, e.SecretNames, false)
		if e.Type != Type || e.Inherited || err != nil {
			continue
		}
		if s.TrackerNS == "" {
			n.Add(scope.ID, "entry %s has no tracker, so its pull requests belong to no issue: no agent hears of them, or can open or read one; set tracker to the namespace and keys of the scope's Linear or Jira entry", e.Name)
		}
		if len(routes) == 0 {
			n.Add(scope.ID, "entry %s reads pull requests, and no route in the scope has the handler bitbucket, so their checks, comments and merges don't wake the issue's agent; add a bitbucket route for the agent's binding", e.Name)
		}
	}
	for _, r := range routes {
		if !r.Inherited && len(tracker.Taken(Type, cfg, scope, r)) == 0 {
			n.Add(scope.ID, "route %s takes Bitbucket pull requests, and the scope has no bitbucket entry to read any, so it takes nothing; add a bitbucket entry to the scope, or remove the route", r.Name)
		}
	}
}
