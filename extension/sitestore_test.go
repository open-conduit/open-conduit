package extension_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

// storingPlacer is a placer with a store, unless storing is false.
type storingPlacer struct {
	*fakePlacer
	storing bool
	stored  []extension.StoreCommand
}

func (f *storingPlacer) Storing() bool { return f.storing }
func (f *storingPlacer) StoreRun(_ context.Context, _ string, cmd extension.StoreCommand) (extension.StoreResult, error) {
	f.stored = append(f.stored, cmd)
	return extension.StoreResult{}, nil
}

// A site's store is one scope's and one resource provider's: the same key
// from another reaches another directory. The command there has the run's
// toolbelt and environment, and the one that takes its output has neither.
func TestPlacedSiteStore(t *testing.T) {
	p := &storingPlacer{fakePlacer: newFakePlacer(), storing: true}
	site := extension.PlacedSite{Provider: "farm", Placer: p, At: extension.Placement{ID: "node-1", Store: "disk"}, Toolbelt: "/tb", TokenFile: "/tb.token",
		Env: map[string]string{"RUN": "layer", "HOME": "/runs/home", "PATH": "/runs/bin"}, StoreSpace: "host/s1", StoreFor: "git"}
	use := func(site extension.PlacedSite, key string) string {
		t.Helper()
		st, ok := extension.StoreAt(site)
		if !ok || st.Store() != "farm/disk" {
			t.Fatalf("the site's store is %q, %v", site.Store(), ok)
		}
		if _, err := st.StoreRun(t.Context(), extension.StoreCommand{Key: key, From: extension.SiteCommand{Argv: []string{"give"}},
			To: &extension.SiteCommand{Argv: []string{"take"}, Dir: "/ws", Stdin: []byte("not this")}}); err != nil {
			t.Fatal(err)
		}
		return p.stored[len(p.stored)-1].Key
	}
	key := use(site, "k")
	got := p.stored[0]
	if got.From.Toolbelt != "/tb" || got.From.TokenFile != "/tb.token" || !slices.Contains(got.From.Env, "RUN=layer") || !slices.Contains(got.From.Env, "OS_ENDPOINT=unix:///tb") {
		t.Errorf("the command in the store has %+v, want the run's toolbelt and environment", got.From)
	}
	if slices.Contains(got.From.Env, "HOME=/runs/home") || slices.Contains(got.From.Env, "PATH=/runs/bin") {
		t.Errorf("the command in the store has the run's home or PATH: %q", got.From.Env)
	}
	if got.To.Toolbelt != "" || got.To.TokenFile != "" || len(got.To.Env) != 0 || got.To.Stdin != nil || got.To.Dir != "/ws" {
		t.Errorf("the command at the site has %+v, want its directory alone", got.To)
	}
	if !extension.ValidStoreKey(key) || use(site, "k") != key {
		t.Errorf("the key is %q, want 64 hex digits, the same each time", key)
	}
	scope, provider := site, site
	scope.StoreSpace, provider.StoreFor = "host/s2", "tree"
	for name, other := range map[string]string{"another key": use(site, "k2"), "another scope": use(scope, "k"), "another resource provider": use(provider, "k")} {
		if other == key {
			t.Errorf("%s reaches the same directory", name)
		}
	}
	// Parts that read the same when joined are still not the same.
	if extension.StoreKey("a", "bc", "d") == extension.StoreKey("ab", "c", "d") {
		t.Error("two spaces share a directory")
	}

	for name, bare := range map[string]extension.PlacedSite{
		"no scope":             {Provider: "farm", Placer: p, At: site.At, StoreFor: "git"},
		"no resource provider": {Provider: "farm", Placer: p, At: site.At, StoreSpace: "host/s1"},
		"no store named":       {Provider: "farm", Placer: p, At: extension.Placement{ID: "node-1"}, StoreSpace: "host/s1", StoreFor: "git"},
		"a placer without one": {Provider: "farm", Placer: p.fakePlacer, At: site.At, StoreSpace: "host/s1", StoreFor: "git"},
		"not declared":         {Provider: "farm", Placer: &storingPlacer{fakePlacer: p.fakePlacer}, At: site.At, StoreSpace: "host/s1", StoreFor: "git"},
	} {
		if _, ok := extension.StoreAt(bare); ok {
			t.Errorf("%s: the site has a store", name)
		}
		if _, err := bare.StoreRun(t.Context(), extension.StoreCommand{Key: "k", From: extension.SiteCommand{Argv: []string{"give"}}}); !errors.Is(err, extension.ErrSiteUnavailable) {
			t.Errorf("%s: a command ran in its store: %v", name, err)
		}
	}
	for name, cmd := range map[string]extension.StoreCommand{
		"no key":         {From: extension.SiteCommand{Argv: []string{"give"}}},
		"no command":     {Key: "k"},
		"a directory":    {Key: "k", From: extension.SiteCommand{Argv: []string{"give"}, Dir: "/elsewhere"}},
		"an input":       {Key: "k", From: extension.SiteCommand{Argv: []string{"give"}, Stdin: []byte("x")}},
		"an empty taker": {Key: "k", From: extension.SiteCommand{Argv: []string{"give"}}, To: &extension.SiteCommand{}},
	} {
		if _, err := site.StoreRun(t.Context(), cmd); err == nil {
			t.Errorf("%s: the command ran", name)
		}
	}
}
