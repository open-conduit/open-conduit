package tracker

import (
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
)

// Attributes are what a route's match can name of a service's issues, beside
// the labels, status and title that every service's have.
type Attributes struct {
	// Own are the attributes the service gives its issues (Issue.Attrs).
	Own []string
	// Key is the one of Own whose values are the key and the name of the team
	// or project the issue is in.
	Key string
	// Field reports whether an entry can add an attribute of that name to
	// Own. Nil for a service whose entries add none.
	Field func(name string) bool
	// Reads is what an entry's config says of its issues: the keys of the
	// teams or projects it reads them from, and the attributes it adds.
	Reads func(entry json.RawMessage) (keys, fields []string)
}

// everyIssue are the names of a match that are no attribute of the service's.
var everyIssue = []string{"labels", "status", "title"}

// Names are what match takes, in words.
func (a Attributes) Names() string {
	return strings.Join(append(slices.Clone(everyIssue), a.Own...), ", ")
}

func (a Attributes) own(name string) bool {
	return slices.Contains(everyIssue, name) || slices.Contains(a.Own, name)
}

// reads is Reads, with nothing known of an entry of a service without it.
func (a Attributes) reads(entry json.RawMessage) (keys, fields []string) {
	if a.Reads == nil {
		return nil, nil
	}
	return a.Reads(entry)
}

// keyShape is a team's or project's key as the services write one.
var keyShape = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// unread reports whether value is the key of a team or project that an entry
// of keys reads no issues of. One not written as a key may be its name, which
// no config says.
func unread(keys []string, value string) bool {
	value = strings.TrimSpace(value)
	return len(keys) > 0 && keyShape.MatchString(value) && !slices.Contains(keys, value)
}

// ValidateRoute is the config.Registry route-config validator: ParseRoute, and
// no attribute that the service's issues never have, with which a route would
// claim nothing.
func (k Kind) ValidateRoute(data json.RawMessage) error {
	r, err := ParseRoute(data)
	if err != nil {
		return err
	}
	ce := &extension.ConfigError{}
	for _, name := range slices.Sorted(maps.Keys(r.Match)) {
		if k.Attributes.own(name) || k.Attributes.Field != nil && k.Attributes.Field(name) {
			continue
		}
		says := k.Type + " issues have no attribute of this name; match takes " + k.Attributes.Names()
		if k.Attributes.Field != nil {
			says += " and the fields the entry's fields lists"
		}
		ce.Add(extension.ConfigPointer("match", name), "unknown_attribute", says)
	}
	return ce.Err()
}

// review notes the settings of a scope's entries and routes that are valid
// and do nothing.
func (x *Extension) review(cfg protocol.CheckConfig, scope protocol.CheckScope, n *inproc.ConfigNotes) {
	for _, r := range inproc.Routed(scope, x.k.Type) {
		if !r.Inherited {
			x.reviewMatch(scope.ID, r, Taken(x.k.Type, cfg, scope, r), n)
		}
	}
}

// Taken are the entries of type typ whose news the scope's route r can take:
// the scope's own, and those of the scopes below that have the route from it.
func Taken(typ string, cfg protocol.CheckConfig, scope protocol.CheckScope, r protocol.CheckRoute) []protocol.CheckEntry {
	var out []protocol.CheckEntry
	for _, s := range cfg.Scopes {
		if s.ID != scope.ID && !slices.ContainsFunc(s.Routes, func(o protocol.CheckRoute) bool {
			return o.Inherited && o.Name == r.Name && o.Handler == r.Handler && o.Binding == r.Binding
		}) {
			continue
		}
		for _, e := range s.Entries {
			if e.Type == typ {
				out = append(out, e)
			}
		}
	}
	return out
}

// reviewMatch notes what a route's match names that no issue of entries has.
func (x *Extension) reviewMatch(scope string, r protocol.CheckRoute, entries []protocol.CheckEntry, n *inproc.ConfigNotes) {
	rc, err := ParseRoute(r.Config)
	if err != nil || len(entries) == 0 {
		return
	}
	a := x.k.Attributes
	var keys, fields []string
	for _, e := range entries {
		k, f := a.reads(e.Config)
		keys, fields = append(keys, k...), append(fields, f...)
	}
	for _, name := range slices.Sorted(maps.Keys(rc.Match)) {
		if !a.own(name) && !slices.Contains(fields, name) {
			n.Add(scope, "route %s: match names %s, which no %s entry here lists in fields, so the route claims no issue; add it to the entry's fields, or take it out of match", r.Name, name, x.k.Type)
		}
		if name != a.Key {
			continue
		}
		for _, v := range rc.Match[name] {
			if unread(keys, v) {
				n.Add(scope, "route %s: match has the %s %s, and no %s entry here reads the issues of one with that key (they read %s), so that value claims nothing; add it to an entry, or correct it",
					r.Name, name, strings.TrimSpace(v), x.k.Type, strings.Join(slices.Compact(slices.Sorted(slices.Values(keys))), ", "))
			}
		}
	}
}
