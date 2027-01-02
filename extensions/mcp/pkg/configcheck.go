package mcpext

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extensions/mcp"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

// configCheckName is the check of what the configuration says and can't do.
const configCheckName = "mcp-config"

// configCheck warns of standing subscriptions and mcp-event routes that are
// each valid and don't meet, so that an occurrence starts no Work.
func configCheck(_ context.Context, _ *sdk.Host, p protocol.CheckRunParams) (protocol.CheckRunResult, error) {
	var items []string
	for _, scope := range p.Config.Scopes {
		warn := func(format string, a ...any) {
			items = append(items, "scope "+scope.ID+" "+fmt.Sprintf(format, a...))
		}
		for _, r := range scope.Routes {
			if r.Handler == mcp.RouteHandler && !r.Inherited {
				reviewRoute(p.Config, scope, r, warn)
			}
		}
		for _, e := range scope.Entries {
			if !e.Inherited {
				reviewEntry(p.Config, scope, e, warn)
			}
		}
	}
	if len(items) > 0 {
		return protocol.CheckRunResult{Status: "warn", Code: "no_effect", Items: items}, nil
	}
	return protocol.CheckRunResult{OK: true, Status: "ok", Code: "ok"}, nil
}

// subscribed are the events the scope's entries have standing subscriptions to,
// by entry. An entry works in each scope that has it, so a parent's counts.
func subscribed(scope protocol.CheckScope) map[string][]string {
	out := map[string][]string{}
	for _, e := range scope.Entries {
		c, err := mcp.Parse(e.Type, e.Config)
		if err != nil {
			continue
		}
		for _, s := range c.Subscriptions {
			out[e.Name] = append(out[e.Name], s.Event)
		}
	}
	return out
}

func reviewRoute(cfg protocol.CheckConfig, scope protocol.CheckScope, r protocol.CheckRoute, warn func(string, ...any)) {
	rc, err := mcp.ParseRoute(r.Config)
	if err != nil {
		return
	}
	have := subscribed(scope)
	// A scope may hold routes for its children and leave them the entries.
	for _, s := range cfg.Scopes {
		if s.ID != scope.ID && slices.ContainsFunc(s.Routes, func(o protocol.CheckRoute) bool {
			return o.Inherited && o.Name == r.Name && o.Handler == r.Handler
		}) {
			for entry, events := range subscribed(s) {
				have[entry] = append(have[entry], events...)
			}
		}
	}
	if len(have) == 0 {
		warn("route %s takes the events of standing MCP subscriptions, and no mcp-http or mcp-stdio entry of the scope has any, so it takes nothing; add subscriptions to an entry, or remove the route", r.Name)
		return
	}
	var entries, events []string
	for _, e := range rc.Entries {
		if len(have[e]) == 0 {
			entries = append(entries, e)
		}
	}
	for _, ev := range rc.Events {
		found := false
		for entry, names := range have {
			found = found || (len(rc.Entries) == 0 || slices.Contains(rc.Entries, entry)) && slices.Contains(names, ev)
		}
		if !found {
			events = append(events, ev)
		}
	}
	if len(entries) > 0 {
		warn("route %s names entries that aren't MCP entries of the scope with subscriptions, so it takes nothing from them: %s; correct the names in the route's entries, or add subscriptions to those entries", r.Name, strings.Join(entries, ", "))
	}
	if len(events) > 0 {
		warn("route %s names events that no entry it takes subscribes to, so it takes nothing for them: %s; correct the names in the route's events, or add them to an entry's subscriptions", r.Name, strings.Join(events, ", "))
	}
}

func reviewEntry(cfg protocol.CheckConfig, scope protocol.CheckScope, e protocol.CheckEntry, warn func(string, ...any)) {
	c, err := mcp.Parse(e.Type, e.Config)
	if err != nil {
		return
	}
	var untaken []string
	for _, s := range c.Subscriptions {
		// The route may be a child's, which has the entry from here.
		if slices.Contains(untaken, s.Event) || slices.ContainsFunc(cfg.Scopes, func(o protocol.CheckScope) bool {
			return (o.ID == scope.ID || slices.ContainsFunc(o.Entries, func(x protocol.CheckEntry) bool { return x.Inherited && x.Name == e.Name })) && takes(o, e.Name, s.Event)
		}) {
			continue
		}
		untaken = append(untaken, s.Event)
	}
	if len(untaken) > 0 {
		warn("entry %s: no mcp-event route of the scope takes its subscriptions to these events, so each is stored and starts nothing: %s; add a route with the handler mcp-event that takes them, or remove the subscriptions", e.Name, strings.Join(untaken, ", "))
	}
}

func takes(scope protocol.CheckScope, entry, event string) bool {
	return slices.ContainsFunc(scope.Routes, func(r protocol.CheckRoute) bool {
		if r.Handler != mcp.RouteHandler {
			return false
		}
		rc, err := mcp.ParseRoute(r.Config)
		return err != nil || (len(rc.Entries) == 0 || slices.Contains(rc.Entries, entry)) && (len(rc.Events) == 0 || slices.Contains(rc.Events, event))
	})
}
