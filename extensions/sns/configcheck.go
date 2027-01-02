package sns

import (
	"context"
	"fmt"
	"slices"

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

// reviewConfig warns of an entry and a route that are each valid and have no
// other half, and of an entry nothing can reach, so that an alarm starts no
// Work.
func reviewConfig(cfg protocol.CheckConfig, scope protocol.CheckScope, w warn) {
	routed := false
	for _, r := range scope.Routes {
		if r.Handler != Name {
			continue
		}
		routed = true
		if !r.Inherited && !receives(cfg, scope, r) {
			w("route %s takes SNS notifications, and the scope has no sns entry to receive any, so it takes nothing; add an sns entry to the scope, or remove the route", r.Name)
		}
	}
	for _, e := range scope.Entries {
		if e.Inherited {
			continue
		}
		if !routed {
			w("entry %s: no sns route of the scope takes what its topics send, so an alarm is stored and starts nothing; add a route with the handler sns, or remove the entry", e.Name)
		}
		if !cfg.Webhooks {
			w("entry %s: the config sets up no webhook listener, so unless serve is started with --webhook-addr no topic can send to it; set settings.webhooks", e.Name)
		}
	}
}

// receives reports whether an entry brings the scope's route r anything: one of
// the scope's own, or of a scope that has the route from it, since a scope may
// hold routes for its children and leave them the entries.
func receives(cfg protocol.CheckConfig, scope protocol.CheckScope, r protocol.CheckRoute) bool {
	return len(scope.Entries) > 0 || slices.ContainsFunc(cfg.Scopes, func(s protocol.CheckScope) bool {
		return len(s.Entries) > 0 && slices.ContainsFunc(s.Routes, func(o protocol.CheckRoute) bool {
			return o.Inherited && o.Name == r.Name && o.Handler == r.Handler
		})
	})
}
