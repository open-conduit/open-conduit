package aws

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

// reviewConfig warns of a role for a binding that isn't granted the operation
// its profile calls, so every use of the profile fails.
func reviewConfig(cfg protocol.CheckConfig, scope protocol.CheckScope, w warn) {
	for _, e := range scope.Entries {
		s, err := ParseSettings(e.Config)
		if err != nil || e.Inherited {
			continue
		}
		// A scope that has the entry from this one may have given the binding
		// the operation itself.
		scopes := slices.DeleteFunc(slices.Clone(cfg.Scopes), func(o protocol.CheckScope) bool {
			return o.ID != scope.ID && !slices.ContainsFunc(o.Entries, func(x protocol.CheckEntry) bool { return x.Inherited && x.Name == e.Name })
		})
		for _, r := range s.Roles {
			var without []string
			for _, b := range r.ForBindings {
				if !slices.ContainsFunc(scopes, func(o protocol.CheckScope) bool { return mayAsk(o, b) }) {
					without = append(without, b)
				}
			}
			if len(without) > 0 {
				w("entry %s: role %s is for bindings that aren't granted %s, so their runs have its profile and every use of it is refused: %s; add the operation to their operations, or take them out of the role's for_bindings", e.Name, r.Name, OpCredentials, strings.Join(without, ", "))
			}
		}
	}
}

// mayAsk reports whether the scope's binding is granted aws.credentials, or a
// grant offers it.
func mayAsk(scope protocol.CheckScope, binding string) bool {
	return slices.ContainsFunc(scope.Bindings, func(b protocol.CheckBinding) bool {
		return b.Name == binding && (slices.Contains(b.Operations, OpCredentials) || slices.Contains(b.OfferedOperations, OpCredentials))
	})
}
