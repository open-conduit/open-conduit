package bootstrap

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// Composition. Every extension, first-party or installed, runs as a
// package (installed), and bootstrap composes each surface by iterating
// the running packages: nothing here names an extension.

// typeSets are an extension's own entry and connection types: what its
// configure carries and which secrets it may resolve.
func typeSets(x *installed) (entries, connections map[string]bool) {
	entries, connections = map[string]bool{}, map[string]bool{}
	for _, c := range x.m.Provides.Extensions {
		entries[c.Type] = true
	}
	for _, c := range x.m.Provides.Connections {
		connections[c.Type] = true
	}
	return entries, connections
}

// packageRegistry adds the packages' config types, operations, toolsets,
// playbooks and route handler names to a registry. These surfaces need no
// host services, so offline validation uses them too.
func packageRegistry(reg *config.Registry, xs []*installed) {
	if reg.Connections == nil {
		reg.Connections = map[string]func(json.RawMessage) error{}
	}
	if reg.Extensions == nil {
		reg.Extensions = map[string]config.ExtensionType{}
	}
	if reg.Handlers == nil {
		reg.Handlers = map[string]bool{}
	}
	if reg.HandlerConfig == nil {
		reg.HandlerConfig = map[string]func(json.RawMessage) error{}
	}
	if reg.HandlerBinding == nil {
		reg.HandlerBinding = map[string]func(extension.RouteBinding) error{}
	}
	for _, x := range xs {
		for _, c := range x.Types() {
			v := c.Validate
			if v == nil {
				v = func(json.RawMessage, []string) error { return nil }
			}
			switch c.Kind {
			case protocol.ValidateConnection:
				reg.Connections[c.Type] = func(raw json.RawMessage) error { return v(raw, nil) }
				if reg.ConnectionOwners == nil {
					reg.ConnectionOwners = map[string]string{}
				}
				reg.ConnectionOwners[c.Type] = x.Name()
			case protocol.ValidateExtension:
				reg.Extensions[c.Type] = config.ExtensionType{Ingress: c.Ingress, Validate: v, Settings: c.Settings, Describe: c.Describe, Bindings: c.Bindings, References: c.References, Operations: c.Operations, OperationsUnasked: c.Unasked && c.Operations != nil, Sources: c.Sources, Owner: x.Name(), Sandbox: c.Sandbox, Verbatim: c.Verbatim, Connection: c.Connection}
			case protocol.ValidateRoute:
				reg.HandlerConfig[c.Type] = func(raw json.RawMessage) error { return v(raw, nil) }
				if c.Binding != nil {
					reg.HandlerBinding[c.Type] = c.Binding
				}
				if c.WorkKinds != nil {
					if reg.HandlerWorkKinds == nil {
						reg.HandlerWorkKinds = map[string]func(json.RawMessage) []extension.WorkKind{}
					}
					reg.HandlerWorkKinds[c.Type] = c.WorkKinds
					if c.Unasked {
						if reg.HandlerWorkKindsUnasked == nil {
							reg.HandlerWorkKindsUnasked = map[string]bool{}
						}
						reg.HandlerWorkKindsUnasked[c.Type] = true
					}
				}
				if describe := c.Describe; describe != nil {
					if reg.HandlerDescribe == nil {
						reg.HandlerDescribe = map[string]func(json.RawMessage) string{}
					}
					reg.HandlerDescribe[c.Type] = func(raw json.RawMessage) string {
						var parts []string
						for _, e := range describe(raw) {
							parts = append(parts, e.Detail)
						}
						return strings.Join(parts, "; ")
					}
				}
			}
		}
		if x.m.Provides.Access != nil {
			if reg.Access == nil {
				reg.Access = map[string]func(json.RawMessage) error{}
			}
			check := x.validator(protocol.ValidateAccess, x.Name())
			reg.Access[x.Name()] = func(raw json.RawMessage) error {
				if check == nil {
					return nil
				}
				return check(raw, nil)
			}
		}
		for _, sc := range x.m.Provides.SecretSchemes {
			if reg.SecretSchemes == nil {
				reg.SecretSchemes = map[string]string{}
			}
			reg.SecretSchemes[sc.Scheme] = x.Name()
			if sc.Writable {
				if reg.WritableSecretSchemes == nil {
					reg.WritableSecretSchemes = map[string]bool{}
				}
				reg.WritableSecretSchemes[sc.Scheme] = true
				if check := x.validator(protocol.ValidateSecretStore, sc.Scheme); sc.StoreConfig && check != nil {
					if reg.SecretStoreConfig == nil {
						reg.SecretStoreConfig = map[string]func(json.RawMessage) error{}
					}
					reg.SecretStoreConfig[sc.Scheme] = func(raw json.RawMessage) error { return check(raw, nil) }
				}
			}
		}
		reg.Operations = append(reg.Operations, x.Operations()...)
		for _, k := range x.m.Provides.WorkKinds {
			if reg.WorkKinds == nil {
				reg.WorkKinds = map[string]bool{}
			}
			reg.WorkKinds[k.Kind] = true
		}
		if reg.Toolsets == nil {
			reg.Toolsets = map[string]extension.Toolset{}
		}
		for _, ts := range x.Toolsets() {
			// One outside the package's namespace, or granting another's
			// operations, is never registered: config that names it fails
			// closed (and discovery refuses the manifest for it).
			if extension.CheckToolset(x.Name(), ts) == nil {
				reg.Toolsets[ts.Name] = ts
			}
		}
		addPlaybooks(reg, x.Playbooks())
		for name := range x.Routes() {
			reg.Handlers[name] = true
		}
	}
}

// addPlaybooks registers the operations each playbook declares it relies
// on. The first playbook of a name is the one written to the plugin
// (packagePlaybooks), so it is the one kept.
func addPlaybooks(reg *config.Registry, books map[string]string) {
	if reg.Playbooks == nil {
		reg.Playbooks = map[string][]string{}
	}
	for name, text := range books {
		if _, ok := reg.Playbooks[name]; !ok {
			reg.Playbooks[name] = extension.PlaybookOperations(text)
		}
	}
}

// packageHandlers adds the packages' route handlers for one generation.
func packageHandlers(into map[string]extension.RouteHandler, xs []*installed) {
	for _, x := range xs {
		for name, h := range x.Routes() {
			into[name] = h
		}
	}
}

// ownsFamily says whether an Event type is one of the package's own
// families: the types named after it.
func (x *installed) ownsFamily(eventType string) bool {
	return strings.HasPrefix(eventType, x.m.Name+".")
}

// errNoGeneration refuses a timer call before the first generation is
// built; the extension's next pass retries.
var errNoGeneration = errors.New("no active generation")

// packageExecutors adds the packages' executors to executors, and the
// capacity pool of each that names one to pools. An executor naming a pool
// no setting bounds is not registered, so it can never run unbounded; its
// name is returned for the host to report.
func packageExecutors(xs []*installed, executors map[string]extension.Executor, pools map[string]string) (refused []string) {
	for _, x := range xs {
		for name, reg := range x.Executors() {
			if !knownPool(reg.Pool) {
				refused = append(refused, name)
				continue
			}
			executors[name] = reg.Executor
			if reg.Pool != "" {
				pools[name] = reg.Pool
			}
		}
	}
	sort.Strings(refused)
	return refused
}

// knownPool reports whether a capacity pool is one a setting bounds: ""
// (agent turns, settings.concurrency) or jobs (settings.job_concurrency).
// Discovery holds a package's manifest to the same rule.
func knownPool(pool string) bool { return pool == "" || pool == jobPool }

// workKinds are the scheduler's Work kind policies: the packages' own
// kinds.
func workKinds(xs []*installed) map[string]runtime.WorkKindPolicy {
	kinds := map[string]runtime.WorkKindPolicy{}
	for _, x := range xs {
		for _, w := range x.WorkKinds() {
			kinds[w.Kind] = runtime.WorkKindPolicy{Standing: w.Standing, RunOnce: w.RunOnce, Trigger: w.Trigger}
		}
	}
	return kinds
}

// timedKinds are the packages' Work kinds that run on a clock, which a dry
// run never starts.
func (d *daemon) timedKinds() map[string]bool {
	out := map[string]bool{}
	s, _ := d.extensionSnapshot()
	for _, x := range d.composedPackages(s) {
		for _, w := range x.WorkKinds() {
			if w.Timed {
				out[w.Kind] = true
			}
		}
	}
	return out
}

// standing reports whether a composed package's Work kind is standing, such as
// a scheduled job's.
func (d *daemon) standing(kind string) bool {
	s, _ := d.extensionSnapshot()
	return workKinds(d.composedPackages(s))[kind].Standing
}

// recurrences are the timer recurrences: the packages' own kinds.
func recurrences(xs []*installed) map[string]runtime.RecurrenceFunc {
	r := map[string]runtime.RecurrenceFunc{}
	for _, x := range xs {
		for kind, f := range x.Recurrences() {
			r[kind] = f
		}
	}
	return r
}

// flushTimeout bounds the wait for the telemetry still queued when the
// daemon stops.
const flushTimeout = 5 * time.Second

// stopRunning stops every running package and validation process (the
// daemon's shutdown, or a start that got no further than its config). flush
// runs first, while the packages can still receive what it sends. They then
// leave the running set before their processes stop, so telemetry recorded
// while they stop still reaches the host's own exporters and is never sent
// to a stopped package.
func (d *daemon) stopRunning(flush func(context.Context)) {
	ctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
	flush(ctx)
	cancel()
	d.external.mu.Lock()
	stopping := d.external.packages
	d.external.packages = nil
	d.external.mu.Unlock()
	var wg sync.WaitGroup
	for _, c := range d.catalogued() {
		if v := c.offline; v != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				v.stop()
			}()
		}
	}
	stopAll(stopping)
	wg.Wait()
}

// stopAll stops packages at once and waits for the slowest, as they start
// at once: each package's process is told to go and given time to exit,
// so stopping them in turn would add those times together.
func stopAll(xs []*installed) {
	var wg sync.WaitGroup
	for _, x := range xs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			x.Stop()
		}()
	}
	wg.Wait()
}

// configurePackages sends each of the running packages xs configure for the
// current generation, then registers the ingress sources it declares.
func (d *daemon) configurePackages(ctx context.Context, xs []*installed) {
	for _, x := range xs {
		x.Configure(ctx)
		d.registerSources(x, x.Sources())
	}
}

// registerSources registers a package's ingress sources: only under its
// own registration names, and only producing its own Event families. A
// source's namespace is the operator's to choose (a schedule entry's
// `namespace`); the ingress refuses one another source holds. A source the
// package declared before and no longer declares, or now declares for
// another namespace or scope, is unregistered first, so an entry the
// generation renamed, moved to another scope or pointed at another account
// is handed over at this boundary. A source declared as before keeps its
// registration until its package stops (detachPackages), which unregisters
// it, and is reconciled by the interval it has now.
func (d *daemon) registerSources(x *installed, sources []ingressSource) {
	if d.ingress == nil {
		return
	}
	name := x.Name()
	keep := make(map[string]bool, len(sources))
	declared := make(map[string]extension.Source, len(sources))
	for _, s := range sources {
		keep[s.Name], declared[s.Name] = true, s.Source
	}
	d.external.mu.Lock()
	var dropped []string
	for registered, source := range d.external.sources {
		if protocol.SourceNamespace(name, registered) && (!keep[registered] || declared[registered] != source) {
			dropped = append(dropped, registered)
			delete(d.external.sources, registered)
		}
	}
	d.external.mu.Unlock()
	for _, s := range dropped {
		d.ingress.Unregister(s)
		d.log.Info("extension ingress unregistered: the generation no longer declares this source", "extension", name, "name", s)
	}
	// A refusal of a source no longer declared is over too.
	d.clearIngressRefusals(name, keep)
	var pending []ingressSource
	for _, s := range sources {
		if !protocol.SourceNamespace(name, s.Name) || s.Ingress == nil || !ownFamilies(x, s.Ingress.Spec()) {
			d.reportIn("extension_ingress", domain.ID(s.Name), diagnosis{scope: s.Source.ScopeID}, "not_own")
			continue
		}
		d.external.mu.Lock()
		if d.external.sources == nil {
			d.external.sources = map[string]extension.Source{}
		}
		_, done := d.external.sources[s.Name]
		if !done {
			d.external.sources[s.Name] = s.Source
		}
		d.external.mu.Unlock()
		if !done {
			pending = append(pending, s)
			continue
		}
		// One whose registration another call still has under way isn't found:
		// it gets its interval there.
		if err := d.ingress.SetInterval(d.lifetime(), s.Name, d.sourceInterval(s)); err != nil && !errors.Is(err, storage.ErrNotFound) {
			d.log.Warn("extension ingress interval not changed; the next configure tries again", "extension", name, "name", s.Name, "error", err.Error())
		}
	}
	// A name is refused while it is stored for a namespace another entry
	// declares. That entry's own registration, later in the list, moves the
	// namespace to its name and frees this one, so what was refused is tried
	// again for as long as others register.
	for progress := true; progress && len(pending) > 0; {
		progress = false
		var refused []ingressSource
		var refusals []error
		for _, s := range pending {
			err := d.registerSource(name, s)
			if err != nil {
				refused, refusals = append(refused, s), append(refusals, err)
				continue
			}
			progress = true
			if d.losesWebhooks() && x.takesWebhooks(s.Name) {
				// Until now nobody was here to take the source's webhooks, and
				// a sender may never send one again. Its next scan could be a
				// whole interval away.
				d.ingress.Missed(s.Name)
			}
		}
		pending = refused
		if progress {
			continue
		}
		for n, s := range refused {
			d.external.mu.Lock()
			delete(d.external.sources, s.Name)
			d.external.mu.Unlock()
			d.reportIn("extension_ingress", domain.ID(s.Name), diagnosis{scope: s.Source.ScopeID, detail: ingressConflict(refusals[n])}, errorCode(refusals[n]), refusals[n].Error())
		}
	}
}

// sourceInterval is how often a source is reconciled. What the operator set
// wins: the entry's own interval, then settings.reconcile_seconds. With
// neither, a source that asks for a pace of its own gets it when no webhook
// can reach this daemon, since reconcile is then the only way in.
func (d *daemon) sourceInterval(s ingressSource) time.Duration {
	if s.Interval >= time.Second {
		return s.Interval
	}
	if snapshot, _ := d.extensionSnapshot(); snapshot != nil && snapshot.Settings.ReconcileSeconds > 0 {
		return time.Duration(snapshot.Settings.ReconcileSeconds) * time.Second
	}
	if s.PollInterval >= time.Second && !d.takesWebhooks() {
		return s.PollInterval
	}
	return config.DefaultReconcileSeconds * time.Second
}

// registerSource registers one of a package's sources with the ingress.
func (d *daemon) registerSource(pkg string, s ingressSource) error {
	if err := d.ingress.Register(d.lifetime(), s.Name, s.Source, s.Ingress, d.sourceInterval(s)); err != nil {
		return err
	}
	d.clear("extension_ingress", domain.ID(s.Name))
	d.log.Info("extension ingress registered", "extension", pkg, "name", s.Name, "namespace", s.Source.Namespace)
	return nil
}

// clearIngressRefusals clears the ingress refusals reported for a
// package's source names, except those in keep: sources the package no
// longer declares, or all of them once it stops.
func (d *daemon) clearIngressRefusals(pkg string, keep map[string]bool) {
	d.mu.Lock()
	var stale []domain.ID
	for key := range d.reported {
		if s, ok := strings.CutPrefix(key, "extension_ingress\x00"); ok && protocol.SourceNamespace(pkg, s) && !keep[s] {
			stale = append(stale, domain.ID(s))
		}
	}
	d.mu.Unlock()
	for _, s := range stale {
		d.clear("extension_ingress", s)
	}
}

// declaredSources are the ingress sources the running packages' latest
// configure results declare, each name with its namespace: the active
// generation's entries. The ingress passes on only what the store holds for
// an entry that isn't among them.
func (d *daemon) declaredSources() map[string]string {
	out := map[string]string{}
	for _, x := range d.extensionPackages() {
		x.declared(out)
	}
	return out
}

// sourceMoved records an ingress namespace that passed to a renamed or
// moved entry, with its checkpoint and history: from now on its Events go
// to the new scope.
func (d *daemon) sourceMoved(m runtime.IngressMove) {
	d.log.Info("extension ingress moved", "namespace", m.Namespace, "from", m.From, "to", m.To, "from_scope", string(m.FromScope), "to_scope", string(m.ToScope))
	d.capture(d.lifetime(), "ingress.moved", map[string]any{"namespace": m.Namespace, "from": m.From, "to": m.To, "from_scope": string(m.FromScope), "to_scope": string(m.ToScope)})
}

// sourceReassigned records an entry's name that passed to another
// namespace: from now on the entry's Events are the new account's, and the
// old one's checkpoint and history wait for an entry that declares it.
func (d *daemon) sourceReassigned(r runtime.IngressReassignment) {
	d.log.Info("extension ingress reassigned", "name", r.Name, "from", r.From.Namespace, "to", r.To.Namespace, "from_scope", string(r.From.ScopeID), "to_scope", string(r.To.ScopeID))
	d.capture(d.lifetime(), "ingress.reassigned", map[string]any{"name": r.Name, "from": r.From.Namespace, "to": r.To.Namespace, "from_scope": string(r.From.ScopeID), "to_scope": string(r.To.ScopeID)})
}

// sourceLeftOut records an observation of a delivery that wasn't accepted,
// because its Work is in another scope than its source.
func (d *daemon) sourceLeftOut(l runtime.IngressLeftOut) {
	d.log.Info("extension ingress left out an item whose work is in another scope", "name", l.Name, "scope", string(l.Source.ScopeID), "type", l.EventType, "delivery", l.DeliveryID, "work", string(l.WorkID), "work_scope", string(l.WorkScopeID))
	d.capture(d.lifetime(), "ingress.left_out", map[string]any{"name": l.Name, "namespace": l.Source.Namespace, "scope": string(l.Source.ScopeID), "type": l.EventType, "delivery": l.DeliveryID, "work": string(l.WorkID), "work_scope": string(l.WorkScopeID)})
}

// adoptionEnds logs the unfinished Work that will end, or lose a source it
// hears from, because the config file is about to replace a stored generation
// that no longer validates.
func (d *daemon) adoptionEnds(ends []runtime.WorkLeftBehind) {
	for _, w := range ends {
		if w.GoesOn {
			d.log.Warn("adopting the config file leaves unfinished work without news it follows: it moves the entry that gives it to another scope", "work", string(w.WorkID), "scope", string(w.ScopeID), "namespace", w.Source)
			continue
		}
		d.log.Warn("adopting the config file ends unfinished work: it moves the entry the work came from to another scope", "work", string(w.WorkID), "scope", string(w.ScopeID), "namespace", w.Source)
	}
}

// workLeftBehind records a Work the ingress ended, or told that it no longer
// hears from a source, because the source moved to another scope. It has the
// scheduler look, to stop an attempt it had running or to start one on the news.
func (d *daemon) workLeftBehind(w runtime.WorkLeftBehind) {
	if w.GoesOn {
		d.log.Info("work told: a source it heard from moved to another scope", "work", string(w.WorkID), "scope", string(w.ScopeID), "namespace", w.Source)
		d.capture(d.lifetime(), "ingress.work_unheard", map[string]any{"work": string(w.WorkID), "scope": string(w.ScopeID), "namespace": w.Source})
		d.poke()
		return
	}
	d.log.Info("work ended: its source moved to another scope", "work", string(w.WorkID), "scope", string(w.ScopeID), "namespace", w.Source)
	d.capture(d.lifetime(), "ingress.work_ended", map[string]any{"work": string(w.WorkID), "scope": string(w.ScopeID), "namespace": w.Source})
	d.poke()
}

// sourceLate logs an Event that was slow to be accepted, so an operator can
// tell why Work slept through it.
func (d *daemon) sourceLate(l runtime.IngressLate) {
	about := []any{"event", string(l.EventID), "type", l.EventType, "work", string(l.WorkID), "source", l.Name, "scope", string(l.Source.ScopeID), "delivery", l.DeliveryID, "after", round(l.After)}
	if l.Scan {
		// The only way in for a source without webhooks, so no warning.
		item := "new"
		if l.Known {
			item = "changed"
		}
		d.log.Info("a scan found an event that no delivery had brought", append(about, "item", item)...)
		return
	}
	d.log.Warn("an event was slow to be accepted", append(about, "waited_its_turn", round(l.Held), "extension_read_it", round(l.Read), "database_write", round(l.Stored))...)
}

// ownFamilies reports whether an ingress produces only the package's own
// Event families.
func ownFamilies(x *installed, spec extension.IngressSpec) bool {
	if len(spec.Families) == 0 {
		return false
	}
	for _, f := range spec.Families {
		if !x.ownsFamily(f.Type) {
			return false
		}
	}
	return true
}

// packageWebhook returns the handler a package gives a webhook path under
// /<name>/, or nil. The paths a package takes are known only once it has been
// configured, so until then every path under its name is answered 503: a 404
// would tell the sender the address is wrong.
func (d *daemon) packageWebhook(path string) http.Handler {
	for _, x := range d.extensionPackages() {
		if rest, ok := strings.CutPrefix(path, x.Name()+"/"); ok {
			if x.m.Provides.Webhooks && !x.wasConfigured() {
				return webhookNotYet
			}
			return x.Webhook(rest)
		}
	}
	s, _ := d.extensionSnapshot()
	for _, x := range d.standIns(s) {
		if x.m.Provides.Webhooks && strings.HasPrefix(path, x.Name()+"/") {
			return webhookNotYet
		}
	}
	return nil
}

// webhookNotYet answers a webhook of a package that isn't running yet, so a
// sender that tries again does.
var webhookNotYet = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Retry-After", "5")
	http.Error(w, "extension not running yet", http.StatusServiceUnavailable)
})

// authorize answers whether scope from may read ("read") or file in
// ("file") scope to under the operator's authorization config.
func (d *daemon) authorize(kind string, from, to domain.ID) error {
	switch kind {
	case "read":
		return d.mayRead(from, to)
	case "file":
		return d.mayFile(from, to)
	}
	return fmt.Errorf("unknown authorization %q", kind)
}

// waitTarget resolves a named wait target of kind ("job:<name>") through
// the packages that resolve that kind.
func (d *daemon) waitTarget(kind string) func(context.Context, domain.ID, string) (domain.CorrelationKey, []string, bool) {
	return func(ctx context.Context, scope domain.ID, name string) (domain.CorrelationKey, []string, bool) {
		for _, x := range d.extensionPackages() {
			if f := x.Targets()[kind]; f != nil {
				if key, types, ok := f(ctx, scope, name); ok {
					return key, types, true
				}
			}
		}
		return domain.CorrelationKey{}, nil, false
	}
}

// registerPackageTools registers the toolbelt registration of each of xs,
// with the operations the generation's entries of its types declare
// (config.Snapshot.EntryOperations); one with neither operations, event
// families nor a gate adds nothing and is skipped, as is an entry-gated
// one (provides.entry_gated) no enabled scope of the generation has an
// entry for.
func (d *daemon) registerPackageTools(belt *runtime.Toolbelt, s *config.Snapshot, xs []*installed) error {
	for _, x := range xs {
		if x.entryGated() && !hasEntry(s, x) {
			continue
		}
		reg := x.Registration()
		if ops := s.EntryOperations[x.Name()]; len(ops) > 0 {
			reg.EntryOperations = ops
			reg.EntryHandler = x.r.EntryHandler(entryIn(s, x))
			reg.EntryWaitHandler = x.r.EntryWaitHandler(entryIn(s, x))
		}
		if len(reg.Operations) == 0 && len(reg.EntryOperations) == 0 && len(reg.EventTypes) == 0 && reg.Gate == nil && reg.StartGate == nil {
			continue
		}
		if err := belt.Register(reg); err != nil {
			return fmt.Errorf("extension %s toolbelt registration: %w", x.Name(), err)
		}
	}
	return nil
}

// entryIn finds, in a scope of the generation, the entry of one of the
// package's operation-declaring types by its name: its type and config.
func entryIn(s *config.Snapshot, x *installed) func(scope domain.ID, name string) (string, json.RawMessage, bool) {
	return func(scope domain.ID, name string) (string, json.RawMessage, bool) {
		sc := s.Scopes[scope]
		if sc == nil || !sc.Enabled {
			return "", nil, false
		}
		for _, e := range sc.Extensions {
			if e.Name == name && slices.ContainsFunc(x.m.Provides.Extensions, func(d protocol.ExtensionDecl) bool { return d.Type == e.Type && d.Operations }) {
				return e.Type, e.Config, true
			}
		}
		return "", nil, false
	}
}

// hasEntry reports whether an enabled scope of the generation has an entry
// of one of the package's types.
func hasEntry(s *config.Snapshot, x *installed) bool {
	entries, _ := typeSets(x)
	if s == nil {
		return false
	}
	for _, id := range s.Order {
		scope := s.Scopes[id]
		if scope == nil || !scope.Enabled {
			continue
		}
		for _, e := range scope.Extensions {
			if entries[e.Type] {
				return true
			}
		}
	}
	return false
}

func (d *daemon) packageActions(scope domain.ID, out map[string]extension.ActionProvider) {
	for _, x := range d.extensionPackages() {
		for name, p := range x.Actions(scope) {
			out[name] = p
		}
	}
}

// annotators are the packages that declare annotations, by package name;
// management asks them concurrently and remembers which time out.
func (d *daemon) annotators() []management.Annotator {
	var out []management.Annotator
	for _, x := range d.extensionPackages() {
		if x.m.Provides.Annotate {
			out = append(out, management.Annotator{Name: x.Name(), Annotate: x.Annotate})
		}
	}
	return out
}

// describers are the packages that describe their own Events for a Work's
// history, by package name, which their families are prefixed by.
func (d *daemon) describers() map[string]extension.EventDescriber {
	out := map[string]extension.EventDescriber{}
	for _, x := range d.extensionPackages() {
		if x.m.Provides.DescribeEvents {
			out[x.Name()] = x
		}
	}
	return out
}

// addresses are the packages that say where outside services send what
// their entries take, by package name, which their sources are prefixed by.
func (d *daemon) addresses() map[string]management.AddressProvider {
	out := map[string]management.AddressProvider{}
	for _, x := range d.extensionPackages() {
		if x.m.Provides.Addresses {
			out[x.Name()] = x
		}
	}
	return out
}

// choices asks the package that owns an entry's type what a field of the
// entry can name, for an entry in effect in the scope of the applied
// generation: the package is never asked about any other.
func (d *daemon) choices(ctx context.Context, q extension.ChoiceQuery) (extension.ChoiceList, error) {
	s, _ := d.extensionSnapshot()
	if s == nil || s.Scopes[q.Scope] == nil {
		return extension.ChoiceList{}, storage.ErrNotFound
	}
	scope := s.Scopes[q.Scope]
	if !slices.ContainsFunc(scope.Extensions, func(e config.Extension) bool { return e.Type == q.Type && e.Name == q.Entry }) {
		return extension.ChoiceList{}, storage.ErrNotFound
	}
	if !scope.Enabled {
		return extension.ChoiceList{}, runtime.ErrScopeInactive
	}
	for _, x := range d.extensionPackages() {
		if entries, _ := typeSets(x); entries[q.Type] && x.r != nil {
			return x.r.Choices(ctx, q)
		}
	}
	return extension.ChoiceList{}, storage.ErrNotFound
}

func (d *daemon) packageRender(e domain.Event) (string, bool) {
	for _, x := range d.extensionPackages() {
		ctx, cancel := context.WithTimeout(d.lifetime(), 5*time.Second)
		text, ok := x.Render(ctx, e)
		cancel()
		if ok {
			return text, true
		}
	}
	return "", false
}

// runPackageTasks starts each task that is due: at its pace, or, for one that
// handed its waiting back, at its time or when what it named happens
// (taskclock.go).
func (d *daemon) runPackageTasks(ctx context.Context) {
	packages := d.extensionPackages()
	d.loadTaskSleeps(ctx)
	d.wakeSleepingTasks(ctx, packages)
	for _, x := range packages {
		for _, task := range x.Tasks() {
			d.runTask(ctx, x, x.Name()+"/"+task.Name, task)
		}
	}
}

// packageChecks are the packages' doctor checks, ordinary or deep: each is
// listed under its own name, and runs on the package's view of the current
// configuration (checkConfig). The extensions check keeps only the
// packages' own health.
func (d *daemon) packageChecks(deep bool) []func(context.Context) runtime.Check {
	var out []func(context.Context) runtime.Check
	for _, x := range d.extensionPackages() {
		for _, check := range x.Checks() {
			if check.Deep != deep {
				continue
			}
			run := check.Run
			out = append(out, func(ctx context.Context) runtime.Check {
				s, _ := d.configs.Current()
				cfg := checkConfig(s, x, d.executorMap(), filepath.Dir(d.o.ConfigPath), probingContainers(d.extensionPackages()))
				d.hooks.mu.Lock()
				cfg.Tunnel = tunnelView(x, d.hooks.options)
				d.hooks.mu.Unlock()
				cfg.Webhooks, cfg.Playbooks = listens(d.o, s), playbookNames(d.extensionPackages())
				return run(ctx, cfg)
			})
		}
	}
	return out
}

// offlineChecks are the extensions' Offline checks on a config validated
// without a daemon; dir is the config file's directory. A package's run
// only when an enabled scope uses it, so offline doctor starts no package
// the configuration doesn't use (as offline validation starts none).
func offlineChecks(ctx context.Context, s *config.Snapshot, executors map[string]extension.Executor, dir string, pkgs []*installed) []runtime.Check {
	return runOffline(ctx, s, executors, dir, pkgs, func(c packageCheck) bool { return c.Offline })
}

// extensionWarnings are what the extensions' own Config checks say of a valid
// config, for config check: each item of each that warns, after the check's
// name. What the extension couldn't be asked is left out, as doctor says it.
func extensionWarnings(ctx context.Context, s *config.Snapshot, executors map[string]extension.Executor, pkgs []*installed) []string {
	var out []string
	for _, c := range runOffline(ctx, s, executors, "", pkgs, func(c packageCheck) bool { return c.Config }) {
		if c.Status == runtime.CheckWarn && c.Code != "extension_check_failed" && c.Code != "extension_check_invalid" {
			out = append(out, c.Items...)
		}
	}
	return out
}

// playbookNames are the names of the playbooks the packages declare.
func playbookNames(pkgs []*installed) []string {
	names := map[string]bool{}
	for _, x := range pkgs {
		for name := range x.Playbooks() {
			names[name] = true
		}
	}
	return slices.Sorted(maps.Keys(names))
}

// listens reports whether serve, started with o on s, has a webhook listener.
func listens(o Options, s *config.Snapshot) bool {
	var stored config.Webhooks
	if s != nil {
		stored = s.Settings.Webhooks
	}
	addr, _, _, _ := exposure(o, stored)
	return addr != ""
}

// runOffline runs the checks of pkgs that need no daemon and take accepts.
func runOffline(ctx context.Context, s *config.Snapshot, executors map[string]extension.Executor, dir string, pkgs []*installed, take func(packageCheck) bool) []runtime.Check {
	var out []runtime.Check
	var tunnel TunnelOptions
	if s != nil {
		_, _, tunnel, _ = exposure(Options{}, s.Settings.Webhooks)
	}
	for _, x := range pkgs {
		if !usedBy(s, x.m) && tunnelView(x, tunnel) == nil {
			continue
		}
		for _, check := range x.Checks() {
			if take(check) && !check.Deep {
				cfg := checkConfig(s, x, executors, dir, probingContainers(pkgs))
				cfg.Tunnel = tunnelView(x, tunnel)
				cfg.Webhooks, cfg.Playbooks = listens(Options{}, s), playbookNames(pkgs)
				out = append(out, check.Run(ctx, cfg))
			}
		}
	}
	return out
}

// tunnelView is the webhook tunnel in x's check view
// (protocol.CheckConfig.Tunnel): t, when x provides its type; nil
// otherwise.
func tunnelView(x *installed, t TunnelOptions) *protocol.CheckTunnel {
	if t.Kind == "" {
		return nil
	}
	for _, d := range x.m.Provides.Tunnels {
		if d.Type == t.Kind {
			return &protocol.CheckTunnel{Type: t.Kind, Config: tunnelConfig(t).Data}
		}
	}
	return nil
}

// checkConfig is an extension's read-only view of a configuration for its
// checks (protocol.CheckConfig): each enabled scope that uses it (an entry,
// a route, a binding of its executor, resource, sandbox or container, or
// one granted its operations), with the scope's routes and bindings, its
// own entries, the sandboxes and containers of its own providers, and the
// connections of its own types they name. Secret reference text never enters it.
//
// probing are the container provider types whose package runs an
// executor's version probe in its checks (containers[].probe): a binding
// in one of them, whose executor gives a probe, is marked Probed in every
// view, and carries the probe in its provider's own.
func checkConfig(s *config.Snapshot, x *installed, executors map[string]extension.Executor, dir string, probing map[string]bool) protocol.CheckConfig {
	cfg := protocol.CheckConfig{Dir: dir}
	if s == nil {
		return cfg
	}
	entries, connections := typeSets(x)
	handlers, operations := map[string]bool{}, map[string]bool{}
	for name := range x.Routes() {
		handlers[name] = true
	}
	for _, op := range x.Operations() {
		operations[op] = true
	}
	own := ownExecutors(x)
	ownSandboxes, ownContainers := map[string]bool{}, map[string]bool{}
	for _, s := range x.m.Provides.Sandboxes {
		ownSandboxes[s.Type] = true
	}
	for _, c := range x.m.Provides.Containers {
		ownContainers[c.Type] = true
	}
	uses := func(scope *config.EffectiveScope) bool {
		if usesExtension(s, scope, x.m) {
			return true
		}
		for _, e := range scope.Extensions {
			if entries[e.Type] {
				return true
			}
		}
		for _, r := range scope.Routes {
			if handlers[r.Handler] {
				return true
			}
		}
		for _, b := range scope.Bindings {
			if own[b.Executor] || slices.ContainsFunc(b.Operations, func(op string) bool { return operations[op] }) {
				return true
			}
		}
		return false
	}
	connType := map[string]string{}
	for _, c := range s.Connections {
		connType[c.ID] = c.Type
	}
	named := map[string]bool{}
	for _, id := range s.Order {
		scope := s.Scopes[id]
		if scope == nil || !scope.Enabled {
			continue
		}
		ownConn := false
		for _, b := range scope.Bindings {
			ownConn = ownConn || connections[connType[b.Connection]]
		}
		if !ownConn && !uses(scope) {
			continue
		}
		v := protocol.CheckScope{ID: string(id)}
		for _, e := range scope.Extensions {
			if entries[e.Type] {
				v.Entries = append(v.Entries, protocol.CheckEntry{Name: e.Name, Type: e.Type, Connection: e.Connection, Config: e.Config, SecretNames: e.SecretNames, Inherited: scope.Inherited(config.KindExtension, e.Name)})
				named[e.Connection] = true
			}
		}
		for _, r := range scope.Routes {
			cr := protocol.CheckRoute{Name: r.Name, Handler: r.Handler, Binding: r.Binding, Inherited: scope.Inherited(config.KindRoute, r.Name)}
			if handlers[r.Handler] {
				cr.Config = r.Config
			}
			v.Routes = append(v.Routes, cr)
		}
		for _, b := range scope.Bindings {
			cb := protocol.CheckBinding{Name: b.Name, Executor: b.Executor, Operations: b.Operations, Connection: b.Connection, Access: b.Access[x.Name()], Inherited: scope.Inherited(config.KindBinding, b.Name), TimeoutSeconds: cmp.Or(b.TimeoutSeconds, s.Settings.TimeoutSeconds)}
			for _, g := range b.Grants {
				cb.OfferedOperations = append(cb.OfferedOperations, g.Operations...)
			}
			if e, ok := executors[b.Executor]; ok {
				cb.Toolbelt = e.Capabilities().Toolbelt
			}
			if own[b.Executor] {
				cb.Config, cb.SecretNames, cb.PassEnv = b.Config, b.SecretNames, b.PassEnv
				for _, g := range b.Grants {
					if len(g.SecretNames) > 0 {
						cb.Grants = append(cb.Grants, protocol.CheckBindingGrant{Name: g.Name, Config: b.GrantedConfig(g.Name), SecretNames: b.SecretNamesWith([]string{g.Name})})
					}
				}
			}
			if b.Resource != nil {
				cb.Resource = &protocol.CheckResource{Provider: b.Resource.Provider, Config: b.Resource.Config}
			}
			if b.Sandbox != nil && ownSandboxes[b.Sandbox.Provider] {
				cb.Sandbox = &protocol.CheckSandbox{Provider: b.Sandbox.Provider, Config: b.Sandbox.Config}
			}
			if b.Container != nil && ownContainers[b.Container.Provider] {
				cb.Container = &protocol.CheckContainer{Provider: b.Container.Provider, Config: b.Container.Config}
			}
			if b.Container != nil && probing[b.Container.Provider] {
				if p, ok := executors[b.Executor].(extension.VersionProber); ok {
					if argv, env := p.VersionProbe(b.Config); len(argv) > 0 {
						cb.Probed = true
						if cb.Container != nil {
							cb.Probe = &protocol.Probe{Argv: argv, Env: env}
						}
					}
				}
			}
			switch {
			case b.Sandbox != nil:
				cb.Isolation = protocol.IsolationSandbox
			case b.Container != nil:
				cb.Isolation = protocol.IsolationContainer
			}
			v.Bindings = append(v.Bindings, cb)
			named[b.Connection] = true
		}
		cfg.Scopes = append(cfg.Scopes, v)
	}
	for _, c := range s.Connections {
		if connections[c.Type] && named[c.ID] {
			cfg.Connections = append(cfg.Connections, protocol.CheckConnection{ID: c.ID, Type: c.Type, Config: c.Config})
		}
	}
	return cfg
}

// probingContainers are the container provider types whose package
// declares it runs executors' version probes (containers[].probe).
func probingContainers(pkgs []*installed) map[string]bool {
	out := map[string]bool{}
	for _, x := range pkgs {
		for _, c := range x.m.Provides.Containers {
			if c.Probe {
				out[c.Type] = true
			}
		}
	}
	return out
}

// ownExecutors are the executors a package declares, whether or not it is
// running.
func ownExecutors(x *installed) map[string]bool {
	out := map[string]bool{}
	for _, e := range x.m.Provides.Executors {
		out[e.Name] = true
	}
	return out
}

// packagePlaybooks adds the catalogued packages' playbooks, running or not:
// a playbook is the package's file, not its process. A package's playbook never
// replaces one already there, and its `{{bin}}` is how a turn runs Open
// Conduit. Packages that share a playbook (the trackers'
// work-tracker-issue) give the same text, which is no conflict.
func (d *daemon) packagePlaybooks(into map[string]string) {
	for _, x := range d.catalogued() {
		for name, text := range x.Playbooks() {
			text = extproc.RenderPlaybook(text, "open-conduit")
			if have, taken := into[name]; taken {
				if have == text {
					continue
				}
				d.log.Warn("extension playbook not written: the name is taken", "extension", x.Name(), "playbook", name)
				continue
			}
			into[name] = text
		}
	}
}

func (d *daemon) packageExporters() []observability.Exporter {
	var out []observability.Exporter
	for _, x := range d.extensionPackages() {
		out = append(out, x.Exporter())
	}
	return out
}

// telemetryFanout writes the host's telemetry events to the events log,
// then hands them to every extension that takes them; a forwarding failure
// never fails the log.
type telemetryFanout struct {
	primary interface {
		Capture(ctx context.Context, scope, name string, at time.Time, props map[string]any) error
	}
	// sinks are the packages, read per event since they join the list
	// after the log opens; each forwards the events only with the
	// telemetry.sink permission.
	sinks func() []*installed
}

func (f telemetryFanout) Capture(ctx context.Context, scope, name string, at time.Time, props map[string]any) error {
	err := f.primary.Capture(ctx, scope, name, at, props)
	if f.sinks != nil {
		for _, s := range f.sinks() {
			_ = s.Capture(ctx, scope, name, at, props)
		}
	}
	return err
}

func (d *daemon) sinks() []*installed { return d.extensionPackages() }

// usedBy says whether an enabled scope of the configuration uses the
// package (usesExtension).
func usedBy(s *config.Snapshot, m protocol.Manifest) bool {
	if s == nil {
		return false
	}
	for _, scope := range s.Scopes {
		if scope != nil && scope.Enabled && usesExtension(s, scope, m) {
			return true
		}
	}
	return false
}
