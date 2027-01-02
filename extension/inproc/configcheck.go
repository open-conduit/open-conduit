package inproc

import (
	"context"
	"fmt"
	"slices"

	"github.com/open-conduit/open-conduit/protocol"
)

// ConfigNotes collects what a Config check finds: settings that are valid and
// can't do what they say. Each becomes a warning of `config check`.
type ConfigNotes struct{ items []string }

// Add notes something about the scope, in words that name the setting and what
// to do. It must not show a config value that could hold a secret.
func (n *ConfigNotes) Add(scope, format string, a ...any) {
	n.items = append(n.items, "scope "+scope+" "+fmt.Sprintf(format, a...))
}

// Result is the check's: a warning with every note, or ok with none.
func (n *ConfigNotes) Result() CheckResult {
	if len(n.items) == 0 {
		return CheckResult{Status: CheckOK, Code: "ok"}
	}
	return CheckResult{Status: CheckWarn, Code: "no_effect", Items: n.items}
}

// ConfigCheck is a Config check that runs look on each scope of the view.
func ConfigCheck(look func(cfg protocol.CheckConfig, scope protocol.CheckScope, n *ConfigNotes)) Check {
	return Check{Config: true, Run: func(_ context.Context, cfg protocol.CheckConfig) CheckResult {
		var n ConfigNotes
		for _, scope := range cfg.Scopes {
			look(cfg, scope, &n)
		}
		return n.Result()
	}}
}

// Routed are the scope's routes on one of the handlers.
func Routed(scope protocol.CheckScope, handlers ...string) []protocol.CheckRoute {
	var out []protocol.CheckRoute
	for _, r := range scope.Routes {
		if slices.Contains(handlers, r.Handler) {
			out = append(out, r)
		}
	}
	return out
}

// Granted are the scope's bindings that are granted the operation, or offer it
// in a grant.
func Granted(scope protocol.CheckScope, operation string) []protocol.CheckBinding {
	var out []protocol.CheckBinding
	for _, b := range scope.Bindings {
		if slices.Contains(b.Operations, operation) || slices.Contains(b.OfferedOperations, operation) {
			out = append(out, b)
		}
	}
	return out
}
