package slack

import (
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// aDirectMessage stands for any direct message with the app.
const aDirectMessage = "D0"

// checkedEntry is an entry of the config under check, with its settings.
type checkedEntry struct {
	scope, name, connection string
	Settings
}

// checkedEntries are a scope's entries that parse: config check reports the
// others.
func checkedEntries(scope protocol.CheckScope) []checkedEntry {
	var out []checkedEntry
	for _, e := range scope.Entries {
		if s, err := parseSettings(e.Config, nil, false); err == nil && !e.Inherited {
			out = append(out, checkedEntry{scope.ID, e.Name, e.Connection, s})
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
	entries := checkedEntries(scope)
	for _, r := range inproc.Routed(scope, Type) {
		rc, err := ParseRoute(r.Config)
		if err != nil {
			continue
		}
		if !r.Inherited {
			reviewRoute(cfg, scope, r, rc, n)
		}
		if rc.Start != StartMention {
			continue
		}
		for _, e := range entries {
			if e.BotUser == "" && slices.ContainsFunc(e.Channels, rc.Selects) {
				n.Add(scope.ID, "route %s starts a conversation on a mention, and entry %s has no bot_user_id, so nothing there counts as one and the route starts nothing; set bot_user_id to the app's bot user", r.Name, e.name)
			}
		}
	}
	for _, b := range scope.Bindings {
		if !b.Inherited {
			reviewGrants(cfg, scope, b, n)
		}
	}
	for _, e := range entries {
		reviewEntry(cfg, scope, e, n)
	}
}

func reviewRoute(cfg protocol.CheckConfig, scope protocol.CheckScope, r protocol.CheckRoute, rc RouteConfig, n *inproc.ConfigNotes) {
	entries := served(cfg, scope, func(s protocol.CheckScope) bool {
		return slices.ContainsFunc(s.Routes, func(o protocol.CheckRoute) bool { return o.Name == r.Name && o.Inherited })
	})
	if len(entries) == 0 {
		n.Add(scope.ID, "route %s takes Slack messages, and the scope has no slack entry to bring them in, so it takes none; add a slack entry to the scope, or remove the route", r.Name)
		return
	}
	var unwatched []string
	for _, ch := range rc.Channels {
		if !slices.ContainsFunc(entries, func(e checkedEntry) bool { return e.Watches(ch) }) {
			unwatched = append(unwatched, ch)
		}
	}
	if len(unwatched) > 0 {
		n.Add(scope.ID, "route %s names channels that no slack entry of the scope watches (%s), so nothing comes from them; add them to the entry's channels, or take them off the route", r.Name, strings.Join(unwatched, ", "))
	}
	if rc.DirectMessages && !slices.ContainsFunc(entries, func(e checkedEntry) bool { return e.DirectMessages }) {
		n.Add(scope.ID, "route %s takes direct messages, and no slack entry of the scope has direct_messages, so none come; set direct_messages on the entry, or take it off the route", r.Name)
	}
}

// reviewGrants warns of an operation a binding is granted and every entry
// refuses it.
func reviewGrants(cfg protocol.CheckConfig, scope protocol.CheckScope, b protocol.CheckBinding, n *inproc.ConfigNotes) {
	granted := func(op string) bool {
		return slices.Contains(b.Operations, op) || slices.Contains(b.OfferedOperations, op)
	}
	if !granted(OpPost) && !granted(OpUpload) {
		return
	}
	entries := served(cfg, scope, func(s protocol.CheckScope) bool {
		return slices.ContainsFunc(s.Bindings, func(o protocol.CheckBinding) bool { return o.Name == b.Name && o.Inherited })
	})
	if granted(OpPost) && !slices.ContainsFunc(entries, func(e checkedEntry) bool { return len(e.Post[b.Name]) > 0 }) {
		n.Add(scope.ID, "binding %s is granted %s, and no slack entry of the scope lists it in post, so every post is refused; add the binding and its channels to the entry's post, or take the operation away", b.Name, OpPost)
	}
	if granted(OpUpload) && !slices.ContainsFunc(entries, func(e checkedEntry) bool { return e.Uploads }) {
		n.Add(scope.ID, "binding %s is granted %s, and no slack entry of the scope has uploads, so every upload is refused; set uploads on the entry, or take the operation away", b.Name, OpUpload)
	}
}

func reviewEntry(cfg protocol.CheckConfig, scope protocol.CheckScope, e checkedEntry, n *inproc.ConfigNotes) {
	posters := inproc.Granted(scope, OpPost)
	posts := false
	for _, b := range scope.Bindings {
		if len(e.Post[b.Name]) == 0 {
			continue
		}
		if slices.ContainsFunc(posters, func(p protocol.CheckBinding) bool { return p.Name == b.Name }) {
			posts = true
		} else {
			n.Add(scope.ID, "entry %s: post lets binding %s post, and the binding isn't granted %s, so it can't; add the operation to the binding's operations, or take the binding out of post", e.name, b.Name, OpPost)
		}
	}
	if e.Uploads && len(inproc.Granted(scope, OpUpload)) == 0 {
		n.Add(scope.ID, "entry %s: uploads is set, and no binding of the scope is granted %s, so nothing is uploaded; add the operation to a binding's operations, or remove uploads", e.name, OpUpload)
	}
	routed := slices.ContainsFunc(inproc.Routed(scope, Type), func(r protocol.CheckRoute) bool {
		rc, err := ParseRoute(r.Config)
		return err != nil || e.DirectMessages && rc.Selects(aDirectMessage) || slices.ContainsFunc(e.Channels, rc.Selects)
	})
	if !routed && !posts && !e.RequestMessages {
		n.Add(scope.ID, "entry %s: no slack route of the scope takes its messages and no binding posts through it, so what people write there reaches no agent; add a route with the handler slack, or remove the entry", e.name)
	}
	if e.Receiver != ReceiverSocket {
		return
	}
	// The first entry of a connection is the one the others are told of.
	for _, s := range cfg.Scopes {
		for _, o := range checkedEntries(s) {
			if o.connection != e.connection || o.Receiver != ReceiverSocket {
				continue
			}
			if o.scope != e.scope || o.name != e.name {
				n.Add(scope.ID, "entry %s uses connection %s over Socket Mode, and so does entry %s of scope %s: Slack gives each message to only one of an app's connections, so either entry misses some until it next reads the channel; put the channels on one entry with a route for each, give each entry an app of its own, or set receiver to http", e.name, e.connection, o.name, o.scope)
			}
			return
		}
	}
}
