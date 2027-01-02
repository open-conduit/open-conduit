package email

import (
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// checkedEntry is an entry of the config under check, with its settings.
type checkedEntry struct {
	name string
	Settings
}

// checkedEntries are a scope's entries that parse: config check reports the
// others.
func checkedEntries(scope protocol.CheckScope) []checkedEntry {
	var out []checkedEntry
	for _, e := range scope.Entries {
		if s, err := ParseExtension(e.Config); err == nil && !e.Inherited {
			out = append(out, checkedEntry{e.Name, s})
		}
	}
	return out
}

// served are the entries that something the scope declares can meet: its own,
// and those of each scope that inherits it, since a scope may hold routes and
// bindings for its children and leave them the entries. inherits says whether
// another scope has it from an ancestor.
func served(cfg protocol.CheckConfig, scope protocol.CheckScope, inherits func(protocol.CheckScope) bool) []checkedEntry {
	out := checkedEntries(scope)
	for _, other := range cfg.Scopes {
		if other.ID != scope.ID && inherits(other) {
			out = append(out, checkedEntries(other)...)
		}
	}
	return out
}

// reviewConfig warns of routes, entries and grants that are each valid and
// don't meet, so that what one of them says never happens.
func reviewConfig(cfg protocol.CheckConfig, scope protocol.CheckScope, n *inproc.ConfigNotes) {
	for _, r := range inproc.Routed(scope, Type) {
		if rc, err := ParseRoute(r.Config); err == nil && !r.Inherited {
			reviewRoute(cfg, scope, r.Name, rc, n)
		}
	}
	for _, b := range inproc.Granted(scope, OpSend) {
		if b.Inherited {
			continue
		}
		entries := served(cfg, scope, func(s protocol.CheckScope) bool {
			return slices.ContainsFunc(s.Bindings, func(o protocol.CheckBinding) bool { return o.Name == b.Name && o.Inherited })
		})
		if !slices.ContainsFunc(entries, func(e checkedEntry) bool { return len(e.Send[b.Name]) > 0 }) {
			n.Add(scope.ID, "binding %s is granted %s, and no email entry of the scope lists it in send, so every new email is refused; add the binding and whom it may write to to the entry's send, or take the operation away", b.Name, OpSend)
		}
	}
	for _, e := range checkedEntries(scope) {
		reviewEntry(scope, e, n)
	}
}

func reviewRoute(cfg protocol.CheckConfig, scope protocol.CheckScope, name string, rc RouteConfig, n *inproc.ConfigNotes) {
	entries := served(cfg, scope, func(s protocol.CheckScope) bool {
		return slices.ContainsFunc(s.Routes, func(o protocol.CheckRoute) bool { return o.Name == name && o.Inherited })
	})
	if len(entries) == 0 {
		n.Add(scope.ID, "route %s takes email, and the scope has no email entry to bring it in, so it takes none; add an email entry to the scope, or remove the route", name)
		return
	}
	var unread []string
	for _, a := range rc.Addresses {
		if !slices.ContainsFunc(entries, func(e checkedEntry) bool { return e.Owns(a) }) {
			unread = append(unread, a)
		}
	}
	if len(unread) > 0 {
		n.Add(scope.ID, "route %s names addresses that no email entry of the scope has (%s), so no mail to them reaches it; add them to the entry's addresses, or take them off the route", name, strings.Join(unread, ", "))
	}
}

func reviewEntry(scope protocol.CheckScope, e checkedEntry, n *inproc.ConfigNotes) {
	used := slices.ContainsFunc(inproc.Routed(scope, Type), func(r protocol.CheckRoute) bool {
		rc, err := ParseRoute(r.Config)
		return err != nil || slices.ContainsFunc(e.Addresses, rc.Selects)
	})
	for _, b := range scope.Bindings {
		granted := func(ops ...string) bool {
			return slices.ContainsFunc(ops, func(op string) bool {
				return slices.Contains(b.Operations, op) || slices.Contains(b.OfferedOperations, op)
			})
		}
		sends := e.Send[b.Name]
		_, listed := e.Read[b.Name]
		writes, reads := granted(OpSend), granted(OpList, OpRead)
		if len(sends) > 0 && !writes {
			n.Add(scope.ID, "entry %s: send lets binding %s write new emails, and the binding isn't granted %s, so it can't; add the operation to the binding's operations, or take the binding out of send", e.name, b.Name, OpSend)
		}
		if listed && !reads {
			n.Add(scope.ID, "entry %s: read lets binding %s read the entry's mail, and the binding is granted neither %s nor %s, so it can't; add them to the binding's operations, or take the binding out of read", e.name, b.Name, OpList, OpRead)
		}
		used = used || len(sends) > 0 && writes || reads && (e.Read == nil || listed)
	}
	if !used {
		n.Add(scope.ID, "entry %s: no email route of the scope takes mail to its addresses and no binding sends or reads through it, so what people write reaches no agent; add a route with the handler email, or remove the entry", e.name)
	}
}
