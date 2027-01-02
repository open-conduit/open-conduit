package webhook

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

// warn adds a warning of the scope under review, in words that name the setting
// and what to do.
type warn func(format string, a ...any)

// configCheck is a check that runs review on each scope of the configuration:
// a warning with everything it found, or ok.
func configCheck(review func(cfg protocol.CheckConfig, scope protocol.CheckScope, w warn)) func(context.Context, *sdk.Host, protocol.CheckRunParams) (protocol.CheckRunResult, error) {
	return func(_ context.Context, _ *sdk.Host, p protocol.CheckRunParams) (protocol.CheckRunResult, error) {
		var items []string
		for _, scope := range p.Config.Scopes {
			review(p.Config, scope, func(format string, a ...any) {
				items = append(items, "scope "+scope.ID+" "+fmt.Sprintf(format, a...))
			})
		}
		if len(items) > 0 {
			return protocol.CheckRunResult{Status: "warn", Code: "no_effect", Items: items}, nil
		}
		return protocol.CheckRunResult{OK: true, Status: "ok", Code: "ok"}, nil
	}
}

// checkedEntry is an entry of the config under check, with its settings.
type checkedEntry struct {
	name string
	Settings
}

func checkedEntries(scope protocol.CheckScope) []checkedEntry {
	var out []checkedEntry
	for _, e := range scope.Entries {
		if s, err := ParseSettings(e.Config, nil); err == nil && !e.Inherited {
			out = append(out, checkedEntry{e.Name, s})
		}
	}
	return out
}

// senders are the entries whose deliveries the scope's route r can take: the
// scope's own, and those of each scope that has the route from it, since a scope
// may hold routes for its children and leave them the entries.
func senders(cfg protocol.CheckConfig, scope protocol.CheckScope, r protocol.CheckRoute) []checkedEntry {
	out := checkedEntries(scope)
	for _, s := range cfg.Scopes {
		if s.ID != scope.ID && slices.ContainsFunc(s.Routes, func(o protocol.CheckRoute) bool {
			return o.Inherited && o.Name == r.Name && o.Handler == r.Handler
		}) {
			out = append(out, checkedEntries(s)...)
		}
	}
	return out
}

// takes reports whether the route takes the hook's deliveries for the target,
// "" for a hook without fan_out.
func (c RouteConfig) takes(hook, target string) bool {
	return (len(c.Hooks) == 0 || contains(c.Hooks, hook)) && (len(c.Targets) == 0 || contains(c.Targets, target))
}

// reviewConfig warns of hooks and routes that are each valid and don't meet, and
// of hooks nothing can reach, so that a delivery starts no Work.
func reviewConfig(cfg protocol.CheckConfig, scope protocol.CheckScope, w warn) {
	var routes []RouteConfig
	unread := false
	for _, r := range scope.Routes {
		if r.Handler != Name {
			continue
		}
		rc, err := ParseRoute(r.Config)
		if err != nil {
			unread = true
			continue
		}
		routes = append(routes, rc)
		if !r.Inherited {
			reviewRoute(r.Name, rc, senders(cfg, scope, r), w)
		}
	}
	for _, e := range checkedEntries(scope) {
		var unrouted []string
		for _, h := range e.Hooks {
			targets := h.FanOut
			if len(targets) == 0 {
				targets = []string{""}
			}
			missed := slices.DeleteFunc(slices.Clone(targets), func(t string) bool {
				return unread || slices.ContainsFunc(routes, func(rc RouteConfig) bool { return rc.takes(h.Name, t) })
			})
			switch {
			case len(missed) == len(targets):
				unrouted = append(unrouted, h.Name)
			case len(missed) > 0:
				w("entry %s: hook %s has fan_out targets that no webhook route of the scope takes, so a delivery starts nothing for them: %s; add a route that takes them, or remove them from fan_out", e.name, h.Name, strings.Join(missed, ", "))
			}
		}
		if len(unrouted) > 0 {
			w("entry %s: no webhook route of the scope takes these hooks, so what is sent to them is stored and starts nothing: %s; add a route with the handler webhook, name them in the hooks of one there is, or remove them", e.name, strings.Join(unrouted, ", "))
		}
		if !cfg.Webhooks {
			w("entry %s: the config sets up no webhook listener, so unless serve is started with --webhook-addr nothing can be sent to its hooks; set settings.webhooks", e.name)
		}
	}
}

func reviewRoute(name string, rc RouteConfig, entries []checkedEntry, w warn) {
	if len(entries) == 0 {
		w("route %s takes webhook deliveries, and the scope has no webhook entry to receive any, so it takes nothing; add a webhook entry to the scope, or remove the route", name)
		return
	}
	var hooks, targets []string
	for _, e := range entries {
		for _, h := range e.Hooks {
			hooks = append(hooks, h.Name)
			if len(rc.Hooks) == 0 || contains(rc.Hooks, h.Name) {
				targets = append(targets, h.FanOut...)
			}
		}
	}
	missing := func(named, have []string) string {
		return strings.Join(slices.DeleteFunc(slices.Clone(named), func(n string) bool { return contains(have, n) }), ", ")
	}
	if m := missing(rc.Hooks, hooks); m != "" {
		w("route %s names hooks that no webhook entry of the scope has, so it takes nothing for them: %s; correct the names in the route's hooks, or add the hooks to an entry", name, m)
	}
	if m := missing(rc.Targets, targets); m != "" {
		w("route %s names targets that none of its hooks has in fan_out, so it takes nothing for them: %s; correct the names in the route's targets, or add them to a hook's fan_out", name, m)
	}
}
