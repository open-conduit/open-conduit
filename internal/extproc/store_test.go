package extproc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

// storeContainers is a container provider with a store, which echoes what it
// was asked to run.
type storeContainers struct{ extension.ContainerProvider }

func (storeContainers) Place(context.Context, extension.ResourceOwner, extension.ContainerPolicy, string) (extension.Placement, error) {
	return extension.Placement{ID: "a", Daemon: "d", Store: "shared"}, nil
}

func (storeContainers) SiteRun(context.Context, string, extension.SiteCommand) (extension.SiteResult, error) {
	return extension.SiteResult{Stdout: []byte("at the site")}, nil
}

func (storeContainers) StoreRun(_ context.Context, placement string, cmd extension.StoreCommand) (extension.StoreResult, error) {
	if placement != "a" {
		return extension.StoreResult{}, extension.ErrSiteUnavailable
	}
	out := extension.StoreResult{From: extension.SiteResult{ExitCode: 3, Stderr: []byte(cmd.Key + " " + cmd.From.Argv[0] + " " + cmd.From.Toolbelt)}}
	if cmd.To != nil {
		out.From.ExitCode = 0
		out.To = &extension.SiteResult{Stdout: []byte(cmd.To.Argv[0] + " in " + cmd.To.Dir)}
	}
	return out, nil
}

// storeUser is a resource provider that uses its site's store, when it has
// one.
type storeUser struct{ extension.ResourceProvider }

func (storeUser) UseSites(extension.SiteResolver) {}
func (storeUser) NeedsSite(json.RawMessage) bool  { return true }
func (storeUser) Acquire(ctx context.Context, a extension.ResourceAcquisition) (extension.Resource, error) {
	st, ok := extension.StoreAt(a.Site)
	if !ok {
		return extension.Resource{Kind: "dir", Ref: "none"}, nil
	}
	res, err := st.StoreRun(ctx, extension.StoreCommand{Key: "k", From: extension.SiteCommand{Argv: []string{"give"}}, To: &extension.SiteCommand{Argv: []string{"take"}, Dir: "/ws"}})
	if err != nil {
		return extension.Resource{}, err
	}
	return extension.Resource{Kind: "dir", Ref: st.Store(), Dir: string(res.To.Stdout), Summary: string(res.From.Stderr)}, nil
}

// A resource provider in one package uses the store of a container provider
// in another: the host names the store, makes the key the scope's and the
// resource type's own and gives the command the run's toolbelt. A provider
// not declared with a store is given none.
func TestStoreOverTheWire(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"acme"},
		Provides: protocol.Provides{Resources: []protocol.ResourceDecl{{Type: "acme-tree", Modes: []string{"work"}, Sites: true}},
			Containers: []protocol.ContainerDecl{{Type: "acme-pool", Place: true, Store: true}, {Type: "acme-pool-plain", Place: true}}}}
	s, err := NewService(m, Deps{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	hr, ew := io.Pipe()
	er, hw := io.Pipe()
	host := jsonrpc.NewConn(hr, hw, s.Handle, jsonrpc.Options{})
	sdk.NewServer(&sdk.Extension{Manifest: m, Providers: map[string]extension.ResourceProvider{"acme-tree": storeUser{}},
		Containers: map[string]extension.ContainerProvider{"acme-pool": storeContainers{}, "acme-pool-plain": storeContainers{}}}, er, ew)
	t.Cleanup(func() { _ = host.Close() })
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{protocol.Version}}, nil); err != nil {
		t.Fatal(err)
	}
	remote := &Remote{m: m, s: s, p: &Process{enabled: s.enabled, conn: host}}
	tree, _ := remote.Provider("acme-tree")
	for _, tc := range []struct{ typ, ref, dir, summary string }{
		{"acme-pool", "acme-pool/shared", "take in /ws", extension.StoreKey("host/scope", "acme-tree", "k") + " give /tb"},
		{"acme-pool-plain", "none", "", ""},
	} {
		p, ok := remote.Container(tc.typ)
		if !ok {
			t.Fatalf("no provider %s", tc.typ)
		}
		placer := p.(extension.ContainerPlacer)
		at, err := placer.Place(ctx, extension.ResourceOwner{}, extension.ContainerPolicy{}, "")
		if err != nil {
			t.Fatal(err)
		}
		site := extension.PlacedSite{Provider: tc.typ, Placer: placer, At: at, Toolbelt: "/tb", TokenFile: "/tb.token", StoreSpace: "host/scope", StoreFor: "acme-tree"}
		res, err := tree.Acquire(ctx, extension.ResourceAcquisition{Site: site})
		if err != nil || res.Ref != tc.ref || res.Dir != tc.dir || res.Summary != tc.summary {
			t.Errorf("%s: %+v %v, want %+v", tc.typ, res, err, tc)
		}
		if tc.ref == "none" {
			if _, err := p.(extension.ContainerStorer).StoreRun(ctx, "a", extension.StoreCommand{Key: "k"}); !errors.Is(err, extension.ErrSiteUnavailable) {
				t.Errorf("%s ran a command in a store it doesn't declare: %v", tc.typ, err)
			}
		}
	}
}

// site.store_run is only for an acquisition, whose run signs in to what the
// store holds: never for a site the host resolves, and not once the
// acquisition is over.
func TestStoreRunIsOnlyForAnAcquisition(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"acme"},
		Provides: protocol.Provides{Resources: []protocol.ResourceDecl{{Type: "acme-tree", Modes: []string{"work"}, Sites: true}, {Type: "acme-plain", Modes: []string{"work"}}}}}
	stored := extension.PlacedSite{Provider: "acme-pool", Placer: storeContainers{}, At: extension.Placement{ID: "a", Store: "shared"}, StoreSpace: "host/scope", StoreFor: "acme-tree"}
	s, err := NewService(m, Deps{Now: time.Now, Sites: func(context.Context, string, string) (extension.Site, error) { return stored, nil }})
	if err != nil {
		t.Fatal(err)
	}
	s.sites["stored"] = acquireSite{typ: "acme-tree", site: stored}
	s.sites["bare"] = acquireSite{typ: "acme-tree", site: &recordingSite{id: "pod/a"}}
	for _, tc := range []struct{ typ, call, want string }{
		{"acme-tree", "stored", ""},
		{"acme-tree", "", protocol.CodeInvalid},
		{"acme-tree", "over", protocol.CodeConflict},
		{"acme-plain", "stored", protocol.CodeUnauthorized},
		{"acme-tree", "bare", protocol.CodeSiteUnavailable},
	} {
		raw, _ := json.Marshal(protocol.SiteStoreRunParams{Type: tc.typ, Call: tc.call, Command: protocol.StoreCommand{Key: "k", From: protocol.SiteCommand{Argv: []string{"give"}}}})
		out, err := s.Handle(t.Context(), "site.store_run", raw)
		if tc.want == "" {
			if r, ok := out.(protocol.StoreResult); err != nil || !ok || r.From.ExitCode != 3 || r.To != nil {
				t.Errorf("an acquisition's store: %+v %v", out, err)
			}
			continue
		}
		if tc.want == protocol.CodeSiteUnavailable && errors.Is(err, extension.ErrSiteUnavailable) {
			continue
		}
		if string(protocol.ErrorCode(err)) != tc.want {
			t.Errorf("%s under %q: %v, want %s", tc.typ, tc.call, err, tc.want)
		}
	}
}
