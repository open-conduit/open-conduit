package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/extproc"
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
		spec.Families = append(spec.Families, extension.EventFamily{Type: t, ReDerivable: true})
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
		if _, got := d.external.sources[name]; got != want {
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

// A package is asked what a field can name only for an entry of its own, in
// effect in an enabled scope of the applied generation. The package here
// declares no choices, so ErrUnsupported is its answer to being asked.
func TestChoicesAreOfAnEntryInEffect(t *testing.T) {
	acme := &installed{m: protocol.Manifest{Name: "acme", Provides: protocol.Provides{Extensions: []protocol.ExtensionDecl{{Type: "acme"}}}}, r: &extproc.Remote{}}
	d := &daemon{external: externalState{packages: []*installed{acme}}}
	ask := func(scope, typ, entry string) error {
		_, err := d.choices(context.Background(), extension.ChoiceQuery{Scope: domain.ID(scope), Type: typ, Entry: entry, Field: "room"})
		return err
	}
	if err := ask("on", "acme", "a"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("before any config is applied: %v", err)
	}
	d.publishGeneration(&config.Snapshot{Order: []domain.ID{"on", "off"}, Scopes: map[domain.ID]*config.EffectiveScope{
		"on":  {ID: "on", Enabled: true, Extensions: []config.Extension{{Name: "a", Type: "acme"}, {Name: "g", Type: "gone"}}},
		"off": {ID: "off", Extensions: []config.Extension{{Name: "b", Type: "acme"}}},
	}}, 3)
	for _, c := range []struct {
		scope, typ, entry string
		want              error
	}{
		{"on", "acme", "a", extension.ErrUnsupported},
		{"off", "acme", "b", runtime.ErrScopeInactive},
		{"on", "acme", "b", storage.ErrNotFound},
		{"on", "gone", "a", storage.ErrNotFound},
		{"on", "gone", "g", storage.ErrNotFound}, // no package has the type
		{"other", "acme", "a", storage.ErrNotFound},
	} {
		if err := ask(c.scope, c.typ, c.entry); !errors.Is(err, c.want) {
			t.Errorf("%s/%s/%s: %v, want %v", c.scope, c.typ, c.entry, err, c.want)
		}
	}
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

// How often a source is reconciled is the operator's to say: the entry's own
// interval wins, then settings.reconcile_seconds, as a host that sleeps idle
// daemons relies on. With neither, a source that asks for a pace without
// webhooks gets it only on a serve with no webhook listener (#1350), and any
// other source keeps the host's default.
func TestSourceIntervals(t *testing.T) {
	const own, poll, unset = 2 * time.Minute, time.Minute, 15 * time.Minute
	stored := config.Webhooks{Addr: "127.0.0.1:8787"}
	for _, tc := range []struct {
		name     string
		o        Options
		stored   config.Webhooks
		settings int
		// The interval of a source that declares nothing, one that asks for
		// a pace without webhooks, and one whose entry sets its own as well.
		plain, polled, entry time.Duration
	}{
		{name: "no listener", plain: unset, polled: poll, entry: own},
		{name: "no listener, set", settings: 21600, plain: 6 * time.Hour, polled: 6 * time.Hour, entry: own},
		{name: "no listener, set to the default", settings: 900, plain: unset, polled: unset, entry: own},
		{name: "stored listener", stored: stored, plain: unset, polled: unset, entry: own},
		{name: "stored listener, set", stored: stored, settings: 30, plain: 30 * time.Second, polled: 30 * time.Second, entry: own},
		{name: "listener from the flags", o: Options{WebhookAddr: "127.0.0.1:0"}, plain: unset, polled: unset, entry: own},
		{name: "stored listener, serve --no-tunnel", o: Options{NoTunnel: true}, stored: stored, plain: unset, polled: poll, entry: own},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			d := &daemon{o: tc.o, coord: store, now: now, log: slog.New(slog.DiscardHandler), ingress: ingress, external: externalState{packages: []*installed{x}}, nudge: make(chan struct{}, 1),
				reported: map[string]string{}, reportedAt: map[string]time.Time{}}
			d.hooks.stored = tc.stored
			d.publishGeneration(&config.Snapshot{Settings: config.Settings{ReconcileSeconds: tc.settings}}, 1)
			src := func(name string, interval, poll time.Duration) ingressSource {
				return ingressSource{Name: name, Source: extension.Source{Namespace: name, ScopeID: "eng"}, Ingress: ownFamilyIngress{families: []string{"acme.hook"}}, Interval: interval, PollInterval: poll}
			}
			d.registerSources(x, []ingressSource{src("acme/plain", 0, 0), src("acme/polled", 0, poll), src("acme/entry", own, poll)})
			statuses, err := ingress.Inspect(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]time.Duration{}
			for _, s := range statuses {
				got[s.Name] = s.Interval
			}
			want := map[string]time.Duration{"acme/plain": tc.plain, "acme/polled": tc.polled, "acme/entry": tc.entry}
			if !maps.Equal(got, want) {
				t.Fatalf("intervals %v, want %v", got, want)
			}
			// Declared again with another, a source keeps its registration
			// and takes the interval.
			d.registerSources(x, []ingressSource{src("acme/plain", time.Hour, 0), src("acme/polled", 0, poll), src("acme/entry", 0, poll)})
			if statuses, err = ingress.Inspect(ctx); err != nil {
				t.Fatal(err)
			}
			for _, s := range statuses {
				got[s.Name] = s.Interval
			}
			want["acme/plain"], want["acme/entry"] = time.Hour, tc.polled
			if !maps.Equal(got, want) {
				t.Fatalf("intervals declared again %v, want %v", got, want)
			}
		})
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
	if d.ingress, err = runtime.NewIngress(store, now, runtime.IngressOptions{Declared: d.declaredSources, Moved: d.sourceMoved, Reassigned: d.sourceReassigned}); err != nil {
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
	registered := func(name string) bool { _, ok := d.external.sources[name]; return ok }
	old, moved := decl("acme/workspace/r", "workspace"), decl("acme/repo/r", "repo")
	configure(old)
	if !registered(old.Name) {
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
	if registered(old.Name) || !registered(moved.Name) {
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

// accountIngress answers a scan with one page that names the account it was
// asked for, and records the checkpoint each scan carried.
type accountIngress struct {
	ownFamilyIngress
	scans *[]extension.Scan
}

func (a accountIngress) Reconcile(_ context.Context, s extension.Scan) (extension.Snapshot, error) {
	*a.scans = append(*a.scans, s)
	return extension.Snapshot{ScanID: "scan", Complete: true, Checkpoint: "seen " + s.Source.Namespace}, nil
}

// An apply that points an entry at another account under the same name hands
// the name over at that apply, with or without a generation between that
// drops the entry, and going back resumes the first account's checkpoint
// (#1194). Entries that trade a name for a new one in one apply all register,
// whatever their order. Negative control: a name stored for a namespace
// another entry holds is refused, and doctor says so.
func TestEntryPointedAtAnotherAccountIsHandedOver(t *testing.T) {
	for _, removed := range []bool{false, true} {
		t.Run(fmt.Sprintf("removed between %v", removed), func(t *testing.T) {
			ctx := context.Background()
			store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			now := func() time.Time { return time.Unix(1700000000, 0).UTC() }
			if err := store.Transact(ctx, storage.Guard{Now: now()}, func(tx storage.Tx) error {
				return tx.PutScope(domain.Scope{ID: "eng", Name: "eng"}, 0)
			}); err != nil {
				t.Fatal(err)
			}
			x := &installed{m: protocol.Manifest{Name: "acme"}}
			d := &daemon{coord: store, now: now, log: slog.New(slog.DiscardHandler), external: externalState{packages: []*installed{x}}, nudge: make(chan struct{}, 1),
				reported: map[string]string{}, reportedAt: map[string]time.Time{}}
			if d.ingress, err = runtime.NewIngress(store, now, runtime.IngressOptions{Declared: d.declaredSources, Moved: d.sourceMoved, Reassigned: d.sourceReassigned}); err != nil {
				t.Fatal(err)
			}
			var scans []extension.Scan
			decl := func(name, account string) protocol.SourceDecl {
				return protocol.SourceDecl{Name: "acme/eng/" + name, Source: protocol.Source{Namespace: "acme/" + account, ScopeID: "eng"}}
			}
			configure := func(decls ...protocol.SourceDecl) {
				x.configured(protocol.ConfigureResult{Sources: decls})
				var sources []ingressSource
				for _, s := range decls {
					sources = append(sources, ingressSource{Name: s.Name, Source: s.Source.Extension(), Ingress: accountIngress{ownFamilyIngress{families: []string{"acme.hook"}}, &scans}})
				}
				d.registerSources(x, sources)
			}
			// scan reads the named entry once and returns what it was asked.
			scan := func(name string) extension.Scan {
				t.Helper()
				scans = nil
				if _, err := d.ingress.Reconcile(ctx, "acme/eng/"+name); err != nil || len(scans) != 1 {
					t.Fatalf("scan of %s = %+v, %v (%v)", name, scans, err, d.reported)
				}
				return scans[0]
			}
			want := func(name, account, checkpoint string) {
				t.Helper()
				if got := scan(name); got.Source.Namespace != "acme/"+account || got.Checkpoint != checkpoint {
					t.Fatalf("scan of %s = %+v, want account %s from checkpoint %q", name, got, account, checkpoint)
				}
				if refusals := d.ingressRefusals(); len(refusals) != 0 {
					t.Fatalf("refusals = %+v", refusals)
				}
			}
			between := func() {
				if removed {
					configure()
				}
			}

			configure(decl("chat", "a"))
			want("chat", "a", "")
			between()
			configure(decl("chat", "b"))
			want("chat", "b", "")
			between()
			configure(decl("chat", "a"))
			want("chat", "a", "seen acme/a")

			// b now takes the name and a goes to a new entry, listed after it.
			between()
			configure(decl("chat", "b"), decl("other", "a"))
			want("chat", "b", "seen acme/b")
			want("other", "a", "seen acme/a")

			// Negative control: each name is stored for the account the other
			// entry declares.
			configure(decl("chat", "a"), decl("other", "b"))
			refusals := d.ingressRefusals()
			if len(refusals) != 2 || refusals[0].code != "ingress_name_taken" || !strings.Contains(refusals[0].text, "another entry declares") {
				t.Fatalf("refusals of swapped names = %+v", refusals)
			}
			// What doctor advises settles it.
			configure(decl("chat", "a"))
			configure(decl("chat", "a"), decl("other", "b"))
			want("chat", "a", "seen acme/a")
			want("other", "b", "seen acme/b")
		})
	}
}
