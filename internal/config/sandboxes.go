package config

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
)

// SandboxWarnings are what doctor and config check report about sandbox
// policies that are valid but should change, in each provider's own words
// (Registry.SandboxWarnings), prefixed with the scope and the binding or
// extension entry that has the policy. One a scope inherits unchanged is
// reported once, at the scope that declares it. Disabled scopes are left out.
//
// unchecked are the providers that couldn't say of every policy of theirs. One
// that gives no answer at all is not asked again.
func SandboxWarnings(s *Snapshot, reg Registry) (warnings, unchecked []string) {
	if s == nil {
		return nil, nil
	}
	silent := map[string]bool{}
	ask := func(at string, box *Sandbox) {
		warn := reg.SandboxWarnings[box.Provider]
		if warn == nil || silent[box.Provider] {
			return
		}
		found, err := warn(box.Config)
		if err != nil {
			silent[box.Provider] = errors.As(err, new(*UnaskedError))
			if !slices.Contains(unchecked, box.Provider) {
				unchecked = append(unchecked, box.Provider)
			}
			return
		}
		for _, w := range found {
			warnings = append(warnings, fmt.Sprintf("%s: its %s sandbox's %s", at, box.Provider, w))
		}
	}
	for _, id := range s.Order {
		sc := s.Scopes[id]
		if sc == nil || !sc.Enabled {
			continue
		}
		parent := s.Scopes[sc.ParentID]
		if sc.ParentID == "" || parent == nil || !parent.Enabled {
			parent = &EffectiveScope{}
		}
		for _, b := range sc.Bindings {
			if b.Sandbox != nil && !slices.ContainsFunc(parent.Bindings, func(p Binding) bool { return p.Name == b.Name && sameSandbox(p.Sandbox, b.Sandbox) }) {
				ask(fmt.Sprintf("scope %s binding %s", sc.ID, b.Name), b.Sandbox)
			}
		}
		for _, x := range sc.Extensions {
			if x.Sandbox != nil && !slices.ContainsFunc(parent.Extensions, func(p Extension) bool { return p.Name == x.Name && sameSandbox(p.Sandbox, x.Sandbox) }) {
				ask(fmt.Sprintf("scope %s extension %s", sc.ID, x.Name), x.Sandbox)
			}
		}
	}
	return warnings, unchecked
}

func sameSandbox(a, b *Sandbox) bool {
	return a != nil && b != nil && a.Provider == b.Provider && bytes.Equal(a.Config, b.Config)
}
