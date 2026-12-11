package bootstrap

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// ownFamilyIngress produces the families it is given.
type ownFamilyIngress struct{ families []string }

func (f ownFamilyIngress) Spec() extension.IngressSpec {
	var spec extension.IngressSpec
	for _, t := range f.families {
		spec.Families = append(spec.Families, extension.EventFamily{Type: t, Loss: "one-shot"})
	}
	return spec
}
func (ownFamilyIngress) Push(context.Context, extension.Source, extension.Delivery) (extension.PushResult, error) {
	return extension.PushResult{}, nil
}
func (ownFamilyIngress) Reconcile(context.Context, extension.Scan) (extension.Snapshot, error) {
	return extension.Snapshot{Complete: true}, nil
}

// A package's ingress sources register only under its own names and only
// producing its own families; a foreign family is refused even under its
// own name. Only its timed Work kinds are held in a dry run.
func TestPackageSourcesStayOwn(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := func() time.Time { return time.Unix(1700000000, 0).UTC() }
	ingress, err := runtime.NewIngress(store, now, runtime.IngressOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Transact(ctx, storage.Guard{Now: now()}, func(tx storage.Tx) error {
		return tx.PutScope(domain.Scope{ID: "eng", Name: "eng"}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	x := &installed{m: protocol.Manifest{Name: "acme", Provides: protocol.Provides{
		WorkKinds: []protocol.WorkKindDecl{{Kind: "acme.tick", Timed: true}, {Kind: "acme.item"}}}}}
	d := &daemon{coord: store, now: now, log: slog.New(slog.DiscardHandler), ingress: ingress, external: externalState{packages: []*installed{x}}, nudge: make(chan struct{}, 1),
		reported: map[string]string{}, reportedAt: map[string]time.Time{}}
	src := func(name, ns string, families ...string) ingressSource {
		return ingressSource{Name: name, Source: extension.Source{Namespace: ns, ScopeID: "eng"}, Ingress: ownFamilyIngress{families: families}}
	}
	d.registerSources(x, []ingressSource{
		src("acme/own", "acme-ns", "acme.hook"),
		src("acme/foreign", "acme-gh", "acme.hook", "github.delivery"),
		src("other/x", "other-ns", "acme.hook"),
		src("acme/none", "acme-none"),
	})
	for name, want := range map[string]bool{"acme/own": true, "acme/foreign": false, "other/x": false, "acme/none": false} {
		if got := d.external.sources[name]; got != want {
			t.Errorf("source %s registered %v, want %v", name, got, want)
		}
		if !want && d.reportedCode("extension_ingress", name) != "not_own" {
			t.Errorf("source %s refused without not_own", name)
		}
	}
	if timed := d.timedKinds(); !timed["acme.tick"] || timed["acme.item"] {
		t.Fatalf("timed kinds %v", timed)
	}
	if d.packageWebhook("other/hook") != nil || d.packageWebhook("acmehook") != nil {
		t.Fatal("a webhook outside the package's own prefix was routed to it")
	}
}

// Configure carries a package's entries in disabled scopes apart from its
// enabled ones, so it can keep what it holds for them.
func TestConfigureParamsCarryDisabledEntries(t *testing.T) {
	d := &daemon{}
	d.publishGeneration(&config.Snapshot{Order: []domain.ID{"on", "off"}, Scopes: map[domain.ID]*config.EffectiveScope{
		"on":  {ID: "on", Enabled: true, Extensions: []config.Extension{{Name: "a", Type: "acme"}, {Name: "g", Type: "github"}}},
		"off": {ID: "off", Extensions: []config.Extension{{Name: "b", Type: "acme"}, {Name: "g", Type: "github"}}},
	}}, 3)
	p := d.configureParams(map[string]bool{"acme": true}, nil)
	want := func(es []protocol.ConfigEntry, scope, name string) {
		t.Helper()
		if len(es) != 1 || es[0].ScopeID != scope || es[0].Name != name {
			t.Fatalf("entries %+v, want %s/%s", es, scope, name)
		}
	}
	want(p.Entries, "on", "a")
	want(p.Disabled, "off", "b")
}

// Only a pool a setting bounds is known: agent turns ("") and jobs.
// Discovery refuses a manifest naming another, and composition refuses its
// executor rather than run it unbounded.
func TestKnownPool(t *testing.T) {
	for pool, want := range map[string]bool{"": true, protocol.PoolJobs: true, "job": false, "turns": false} {
		if got := knownPool(pool); got != want {
			t.Errorf("knownPool(%q) = %v, want %v", pool, got, want)
		}
	}
}

// A source that declares no interval reconciles at settings.reconcile_seconds,
// as a host that sleeps idle daemons relies on; one that declares its own
// keeps it.
func TestUndeclaredSourceIntervalFollowsSettings(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := func() time.Time { return time.Unix(1700000000, 0).UTC() }
	ingress, err := runtime.NewIngress(store, now, runtime.IngressOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Transact(ctx, storage.Guard{Now: now()}, func(tx storage.Tx) error {
		return tx.PutScope(domain.Scope{ID: "eng", Name: "eng"}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	x := &installed{m: protocol.Manifest{Name: "acme"}}
	d := &daemon{coord: store, now: now, log: slog.New(slog.DiscardHandler), ingress: ingress, external: externalState{packages: []*installed{x}}, nudge: make(chan struct{}, 1),
		reported: map[string]string{}, reportedAt: map[string]time.Time{}}
	d.publishGeneration(&config.Snapshot{Settings: config.Settings{ReconcileSeconds: 21600}}, 1)
	src := func(name string, interval time.Duration) ingressSource {
		return ingressSource{Name: name, Source: extension.Source{Namespace: name, ScopeID: "eng"}, Ingress: ownFamilyIngress{families: []string{"acme.hook"}}, Interval: interval}
	}
	d.registerSources(x, []ingressSource{src("acme/unset", 0), src("acme/own", 2*time.Minute)})
	statuses, err := ingress.Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]time.Duration{}
	for _, s := range statuses {
		got[s.Name] = s.Interval
	}
	if got["acme/unset"] != 6*time.Hour || got["acme/own"] != 2*time.Minute {
		t.Fatalf("intervals %v, want acme/unset 6h and acme/own 2m", got)
	}
}

// An apply that moves an entry to another scope, keeping its namespace,
// hands the namespace to the moved entry at that generation: the source
// the package no longer declares is unregistered, and its stored source and
// checkpoint pass to the new name and scope (#1090). Negative control: while
// the package still declares the old entry, the new one is refused, and
// doctor fails with the code and the fix rather than leaving it to the log.
func TestMovedEntryTakesItsSourceToTheNewScope(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := func() time.Time { return time.Unix(1700000000, 0).UTC() }
	if err := store.Transact(ctx, storage.Guard{Now: now()}, func(tx storage.Tx) error {
		for _, id := range []domain.ID{"workspace", "repo"} {
			if err := tx.PutScope(domain.Scope{ID: id, Name: string(id)}, 0); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	x := &installed{m: protocol.Manifest{Name: "acme"}}
	d := &daemon{coord: store, now: now, log: slog.New(slog.DiscardHandler), external: externalState{packages: []*installed{x}}, nudge: make(chan struct{}, 1),
		reported: map[string]string{}, reportedAt: map[string]time.Time{}}
	if d.ingress, err = runtime.NewIngress(store, now, runtime.IngressOptions{Declared: d.sourceDeclared, Moved: d.sourceMoved}); err != nil {
		t.Fatal(err)
	}
	decl := func(name, scope string) protocol.SourceDecl {
		return protocol.SourceDecl{Name: name, Source: protocol.Source{Namespace: "acme/github.com/o/r", ScopeID: scope}}
	}
	src := func(s protocol.SourceDecl) ingressSource {
		return ingressSource{Name: s.Name, Source: s.Source.Extension(), Ingress: ownFamilyIngress{families: []string{"acme.hook"}}}
	}
	configure := func(decls ...protocol.SourceDecl) {
		x.configured(protocol.ConfigureResult{Sources: decls})
		var sources []ingressSource
		for _, s := range decls {
			sources = append(sources, src(s))
		}
		d.registerSources(x, sources)
	}
	old, moved := decl("acme/workspace/r", "workspace"), decl("acme/repo/r", "repo")
	configure(old)
	if !d.external.sources[old.Name] {
		t.Fatalf("first generation's source not registered: %v", d.reported)
	}

	configure(old, moved)
	if code := d.reportedCode("extension_ingress", moved.Name); code != "ingress_namespace_owned" {
		t.Fatalf("a second entry took a declared entry's namespace: %q", code)
	}
	refusals := d.ingressRefusals()
	if len(refusals) != 1 || refusals[0].code != "ingress_namespace_owned" || !strings.Contains(refusals[0].text, "give one of them its own namespace") {
		t.Fatalf("doctor refusals = %+v", refusals)
	}

	// An entry dropped while refused leaves no refusal behind.
	configure(old)
	if refusals := d.ingressRefusals(); len(refusals) != 0 {
		t.Fatalf("doctor refusals once the refused entry is gone = %+v", refusals)
	}
	configure(old, moved)

	configure(moved)
	if d.external.sources[old.Name] || !d.external.sources[moved.Name] {
		t.Fatalf("registered after the move: %v (%v)", d.external.sources, d.reported)
	}
	if code := d.reportedCode("extension_ingress", moved.Name); code != "" {
		t.Fatalf("moved entry still refused: %q", code)
	}
	if refusals := d.ingressRefusals(); len(refusals) != 0 {
		t.Fatalf("doctor refusals after the move = %+v", refusals)
	}
	statuses, err := d.ingress.Inspect(ctx)
	if err != nil || len(statuses) != 1 || statuses[0].Name != moved.Name || statuses[0].Source.ScopeID != "repo" {
		t.Fatalf("ingress after the move = %+v, %v", statuses, err)
	}

	// A package that stops leaves no refusal behind, though no configure of
	// it runs again.
	configure(old, moved)
	configure(moved, decl("acme/other/r", "other"))
	if refusals := d.ingressRefusals(); len(refusals) != 1 {
		t.Fatalf("refusals before the package stops = %+v", refusals)
	}
	d.external.byName = map[string]*installed{"acme": x}
	d.detachPackages([]string{"acme"})
	if refusals := d.ingressRefusals(); len(refusals) != 0 {
		t.Fatalf("refusals once the package stopped = %+v", refusals)
	}
}
