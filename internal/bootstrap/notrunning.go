package bootstrap

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
)

// launchNeed is something the host asks a package for as it launches an
// attempt: what it is to the Work, and whether a package provides it.
type launchNeed struct {
	what string
	from func(protocol.Manifest) bool
}

// launchNeeds are what launching the attempt asks packages for: its executor,
// its binding's resource, sandbox and container, the secrets the host resolves
// for it, and its run environment. Without any of them the launch fails or, for
// the environment, goes ahead without what it should have had: a run whose
// GitHub layer is missing would sign in to git as the operator.
//
// What a run asks for later isn't here: the operations its binding is granted,
// its connection's among them, and its granted resources. A call to one is
// refused while its package is down, and the run goes on. What the binding asks
// for but the config no longer gives isn't either: that launch fails on what is
// wrong.
func (d *daemon) launchNeeds(ctx context.Context, state runtime.AttemptState) []launchNeed {
	needs := []launchNeed{{"its executor", func(m protocol.Manifest) bool {
		return slices.ContainsFunc(m.Provides.Executors, func(e protocol.ExecutorDecl) bool { return e.Name == state.Executor })
	}}}
	if r, err := d.configs.Resource(state); err == nil && r != nil {
		needs = append(needs, launchNeed{"its workspace", func(m protocol.Manifest) bool {
			return slices.ContainsFunc(m.Provides.Resources, func(x protocol.ResourceDecl) bool { return x.Type == r.Provider })
		}})
	}
	if s, err := d.configs.Sandbox(state); err == nil && s != nil {
		needs = append(needs, launchNeed{"its sandbox", func(m protocol.Manifest) bool {
			return slices.ContainsFunc(m.Provides.Sandboxes, func(x protocol.SandboxDecl) bool { return x.Type == s.Provider })
		}})
	}
	current, _ := d.extensionSnapshot()
	refs, _ := d.configs.SecretRefs(state)
	if c, err := d.configs.Container(state); err == nil && c != nil {
		needs = append(needs, launchNeed{"its container", func(m protocol.Manifest) bool {
			return slices.ContainsFunc(m.Provides.Containers, func(x protocol.ContainerDecl) bool { return x.Type == c.Provider })
		}})
		// The host resolves these to keep them out of the container
		// (containerCredentials).
		if id := c.ConnectionID(); id != "" && current != nil {
			for _, conn := range current.Connections {
				if conn.ID == id {
					refs = slices.AppendSeq(refs, maps.Values(conn.SecretRefs))
				}
			}
		}
	}
	schemes := map[string]bool{}
	for _, ref := range refs {
		if scheme := d.resolver.ProviderOf(ctx, ref); scheme != "" {
			schemes[scheme] = true
		}
	}
	if len(schemes) > 0 {
		needs = append(needs, launchNeed{"its secrets", func(m protocol.Manifest) bool {
			return slices.ContainsFunc(m.Provides.SecretSchemes, func(x protocol.SecretSchemeDecl) bool { return schemes[x.Scheme] })
		}})
	}
	if current != nil {
		// As RunLayer asks.
		if scope := current.Scopes[state.ScopeID]; scope != nil && scope.Enabled {
			needs = append(needs, launchNeed{"its run environment", func(m protocol.Manifest) bool {
				return m.Provides.RunEnvironment && usesExtension(current, scope, m)
			}})
		}
	}
	return needs
}

// launchWaitsFor is the scheduler's NotRunning: the packages launching the
// attempt needs that are down, with what each is for.
func (d *daemon) launchWaitsFor(ctx context.Context, state runtime.AttemptState) string {
	down := d.downPackages()
	if len(down) == 0 {
		return ""
	}
	needs := d.launchNeeds(ctx, state)
	var waits []string
	for _, m := range down {
		var whats []string
		for _, n := range needs {
			if n.from(m) {
				whats = append(whats, n.what)
			}
		}
		if len(whats) > 0 {
			waits = append(waits, "the "+m.Name+" extension ("+strings.Join(whats, ", ")+")")
		}
	}
	switch len(waits) {
	case 0:
		return ""
	case 1:
		return "waiting for " + waits[0] + ", which isn't running; open-conduit doctor says why"
	}
	return "waiting for " + strings.Join(waits, " and ") + ", which aren't running; open-conduit doctor says why"
}

// downPackages are the manifests, in discovery order, of the packages the
// daemon should be running and that can't be asked anything now: one that
// failed to start (absent), one that crashed and is being started again or was
// refused when it was, and one that has only just started and has yet to hear
// of its entries. A package nothing uses isn't down: nothing will start it, so
// nothing may wait for it.
func (d *daemon) downPackages() []protocol.Manifest {
	x := &d.external
	x.mu.Lock()
	defer x.mu.Unlock()
	var out []protocol.Manifest
	for _, c := range x.catalogue {
		name := c.Name()
		pkg, absent := x.byName[name], x.absent[name] != nil
		if pkg == nil && absent || pkg != nil && !pkg.up() {
			out = append(out, c.m)
		}
	}
	return out
}

// down reports whether the daemon should be running the named package and it
// has no process that takes calls: it failed to start, or exited and hasn't
// been started again.
func (d *daemon) down(name string) bool {
	x := &d.external
	x.mu.Lock()
	defer x.mu.Unlock()
	if pkg := x.byName[name]; pkg != nil {
		return !pkg.r.Process().Running()
	}
	return x.absent[name] != nil
}

// up reports whether a package that started can be asked for what a launch
// needs.
func (x *installed) up() bool {
	return x.introduced.Load() && x.r != nil && x.r.Process().Running()
}
