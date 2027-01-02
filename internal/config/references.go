package config

import (
	"bytes"
	"fmt"
	"maps"
	"slices"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// references refuses, at its own path, each operation the config of the
// entry at p names exactly and nothing registers (ExtensionType.References):
// whatever the entry does with the operation, it would never do.
//
// Only the config its author is applying answers for that, as for a scope's
// limits (refusesScopeLimits). A committed generation from before this was
// checked still loads, so an upgrade never stops a daemon over an entry that
// already did nothing, and a team's apply isn't refused for an entry only the
// root's author can change. ReferenceWarnings reports those, and a prefix or
// a kind of Work that matches nothing.
func (v *validator) references(p, source string, x Extension, t ExtensionType) {
	if t.References == nil || !v.mode.refusesScopeLimits(source) {
		return
	}
	for _, ref := range t.References(x.Config) {
		op := ref.Operation
		if op == "" || extension.NamePrefix(op) || v.operation(op) || v.unaskedOperation(op) {
			continue
		}
		hint := "use a registered operation, or install the extension that has it"
		if near := nearest(op, v.reg.Operations); near != "" {
			hint = fmt.Sprintf("did you mean %q?", near)
		}
		v.fail(p+"/config"+ref.Path, "unknown_reference", "config names an unregistered operation: "+op+"; "+hint)
	}
}

// ReferenceWarnings are the names in extension entries' configs that match
// nothing (ExtensionType.References), so what the entry would do with them it
// never does: a prefix no registered operation is under, a kind of Work no
// extension makes and no route binds, and an exact operation nothing
// registers, in a generation committed before that was refused. An entry a
// scope inherits unchanged is reported once, at the scope that declares it.
// Disabled scopes are left out.
func ReferenceWarnings(s *Snapshot, reg Registry) []string {
	if s == nil {
		return nil
	}
	operations := slices.Concat(Builtins, reg.Operations)
	for owner, ops := range s.EntryOperations {
		for _, op := range ops {
			operations = append(operations, extension.EntryOperationName(owner, op.Entry, op.Name))
		}
	}
	kinds, kindsKnown := knownWorkKinds(s, reg)
	matched := func(pattern string, names []string) bool {
		return slices.ContainsFunc(names, func(name string) bool { return extension.MatchName(pattern, name) })
	}
	var out []string
	for _, id := range s.Order {
		sc := s.Scopes[id]
		if sc == nil || !sc.Enabled {
			continue
		}
		for _, x := range sc.Extensions {
			t := reg.Extensions[x.Type]
			if t.References == nil || inheritedEntry(s, sc, x) {
				continue
			}
			for _, ref := range t.References(x.Config) {
				at := fmt.Sprintf("scope %s extension %s: config%s names", sc.ID, x.Name, ref.Path)
				switch {
				case ref.Operation != "" && !matched(ref.Operation, operations):
					what := "the operation " + ref.Operation + ", which nothing registers"
					if extension.NamePrefix(ref.Operation) {
						what = ref.Operation + ", and no registered operation is under it"
					}
					out = append(out, fmt.Sprintf("%s %s, so it applies to no call; correct the name, or install the extension that has it", at, what))
				case ref.WorkKind != "" && kindsKnown && !matched(ref.WorkKind, kinds):
					out = append(out, fmt.Sprintf("%s the Work kind %s, which no extension makes and no route binds, so it applies only to Work created by hand with such a kind (open-conduit work create --kind); correct the name unless you create some", at, ref.WorkKind))
				}
			}
		}
	}
	return out
}

// knownWorkKinds are the kinds of Work the registered extensions make and
// the scopes' routes bind for child Work. known is false when a route's
// extension couldn't be asked which it binds, so a kind may be missing.
func knownWorkKinds(s *Snapshot, reg Registry) (kinds []string, known bool) {
	kinds = slices.Collect(maps.Keys(reg.WorkKinds))
	for _, sc := range s.Scopes {
		for _, r := range sc.Routes {
			if reg.HandlerWorkKindsUnasked[r.Handler] {
				return nil, false
			}
			if of := reg.HandlerWorkKinds[r.Handler]; of != nil {
				for _, k := range of(r.Config) {
					kinds = append(kinds, k.Kind)
				}
			}
		}
	}
	return kinds, true
}

// inheritedEntry reports whether x is the same entry sc's parent has, so its
// warning belongs to the parent.
func inheritedEntry(s *Snapshot, sc *EffectiveScope, x Extension) bool {
	parent := s.Scopes[domain.ID(sc.ParentID)]
	if sc.ParentID == "" || parent == nil || !parent.Enabled {
		return false
	}
	return slices.ContainsFunc(parent.Extensions, func(p Extension) bool {
		return p.Name == x.Name && p.Type == x.Type && bytes.Equal(p.Config, x.Config)
	})
}
