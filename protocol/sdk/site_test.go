package sdk_test

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

// siteProvider runs a command at its acquisition's site, and later at a
// site it resolves through the host.
type siteProvider struct {
	extension.ResourceProvider
	mu    sync.Mutex
	sites extension.SiteResolver
}

func (p *siteProvider) UseSites(r extension.SiteResolver) {
	p.mu.Lock()
	p.sites = r
	p.mu.Unlock()
}
func (*siteProvider) NeedsSite(raw json.RawMessage) bool {
	return strings.Contains(string(raw), "remote")
}

func (p *siteProvider) Acquire(ctx context.Context, a extension.ResourceAcquisition) (extension.Resource, error) {
	if a.Site == nil {
		return extension.Resource{Ref: "on-host"}, nil
	}
	res, err := a.Site.Run(ctx, extension.SiteCommand{Argv: []string{"make"}})
	if err != nil {
		return extension.Resource{}, err
	}
	p.mu.Lock()
	resolve := p.sites
	p.mu.Unlock()
	later, err := resolve(ctx, "pod/b")
	if err != nil {
		return extension.Resource{}, err
	}
	if _, err := later.Run(ctx, extension.SiteCommand{Argv: []string{"rm"}}); err != nil {
		return extension.Resource{}, err
	}
	return extension.Resource{Ref: string(res.Stdout), Site: a.Site.ID()}, nil
}

// Refresh looks for the newest version at the site it is given.
func (*siteProvider) Refresh(ctx context.Context, r extension.ResourceRefresh) (extension.ResourceVersion, error) {
	if !r.Look || r.Site == nil {
		return extension.ResourceVersion{Next: "ask as a run launches"}, nil
	}
	res, err := r.Site.Run(ctx, extension.SiteCommand{Argv: []string{"newest", r.Ref}})
	return extension.ResourceVersion{Latest: string(res.Stdout) + " at " + r.Site.ID()}, err
}

// TestSitesOverTheWire: a provider declared with sites gets its
// acquisition's site, whose commands cross as site.run quoting the
// host's call, and resolves later sites through the host by ID; config
// check's resource_site is answered from NeedsSite.
func TestSitesOverTheWire(t *testing.T) {
	ext := &sdk.Extension{Manifest: manifest(), Providers: map[string]extension.ResourceProvider{"chat-ws": &siteProvider{}}}
	sr, hw := io.Pipe()
	hr, sw := io.Pipe()
	sdk.NewServer(ext, sr, sw)
	var mu sync.Mutex
	var runs []protocol.SiteRunParams
	host := jsonrpc.NewConn(hr, hw, func(_ context.Context, method string, raw json.RawMessage) (any, error) {
		if method != "site.run" {
			return struct{}{}, nil
		}
		var p protocol.SiteRunParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		mu.Lock()
		runs = append(runs, p)
		mu.Unlock()
		return protocol.SiteResult{Stdout: []byte("made")}, nil
	}, jsonrpc.Options{})
	t.Cleanup(func() { _ = host.Close() })
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	var out protocol.ResourceResult
	if err := host.Call(ctx, "provider.acquire", protocol.ProviderAcquireParams{Type: "chat-ws", Site: &protocol.AcquireSite{ID: "pod/a", Call: "c1"}}, &out); err != nil {
		t.Fatal(err)
	}
	if out.Resource.Ref != "made" || out.Resource.Site != "pod/a" {
		t.Fatalf("resource %+v", out.Resource)
	}
	if len(runs) != 2 || runs[0].Call != "c1" || runs[0].Site != "pod/a" || runs[0].Type != "chat-ws" || runs[0].Command.Argv[0] != "make" ||
		runs[1].Call != "" || runs[1].Site != "pod/b" || runs[1].Command.Argv[0] != "rm" {
		t.Fatalf("site.run calls %+v", runs)
	}
	// A look at a site crosses the same way, under its own call.
	var v protocol.ResourceVersion
	if err := host.Call(ctx, "provider.refresh", protocol.ProviderRefreshParams{Type: "chat-ws", Ref: "r1", Look: true, Site: &protocol.AcquireSite{ID: "pod/a", Call: "c2"}}, &v); err != nil || v.Latest != "made at pod/a" {
		t.Fatalf("a look at a site: %+v %v", v, err)
	}
	if len(runs) != 3 || runs[2].Call != "c2" || runs[2].Site != "pod/a" || strings.Join(runs[2].Command.Argv, " ") != "newest r1" {
		t.Fatalf("site.run calls %+v", runs)
	}
	if err := host.Call(ctx, "provider.refresh", protocol.ProviderRefreshParams{Type: "chat-ws", Ref: "r1"}, &v); err != nil || v.Next != "ask as a run launches" {
		t.Fatalf("a refresh an agent asked for: %+v %v", v, err)
	}
	// Without a site, the provider is given none.
	if err := host.Call(ctx, "provider.acquire", protocol.ProviderAcquireParams{Type: "chat-ws"}, &out); err != nil || out.Resource.Ref != "on-host" {
		t.Fatalf("acquire without a site: %+v %v", out.Resource, err)
	}
	for config, want := range map[string]bool{`{"remote":true}`: true, `{}`: false} {
		var v protocol.ValidateResult
		if err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateResourceSite, Type: "chat-ws", Config: json.RawMessage(config)}, &v); err != nil || v.Site != want {
			t.Errorf("resource_site %s: %+v %v, want %v", config, v, err, want)
		}
	}
}

// stepProvider says what it is doing, when it is asked to.
type stepProvider struct{ extension.ResourceProvider }

func (stepProvider) Acquire(_ context.Context, a extension.ResourceAcquisition) (extension.Resource, error) {
	if a.Request.Step == nil {
		return extension.Resource{Ref: "unasked"}, nil
	}
	a.Request.Step("cloning the repository")
	a.Request.Step("running setup")
	return extension.Resource{Ref: "asked"}, nil
}

// TestStepsOverTheWire: what a provider says it is doing crosses as
// provider.step quoting the acquisition's call, in order, and a host that
// refuses it fails nothing. A host that gives no call is told nothing.
func TestStepsOverTheWire(t *testing.T) {
	ext := &sdk.Extension{Manifest: manifest(), Providers: map[string]extension.ResourceProvider{"chat-ws": stepProvider{}}}
	sr, hw := io.Pipe()
	hr, sw := io.Pipe()
	sdk.NewServer(ext, sr, sw)
	var mu sync.Mutex
	var steps []protocol.ProviderStepParams
	host := jsonrpc.NewConn(hr, hw, func(_ context.Context, method string, raw json.RawMessage) (any, error) {
		if method != "provider.step" {
			return struct{}{}, nil
		}
		var p protocol.ProviderStepParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		steps = append(steps, p)
		return nil, protocol.Errorf(protocol.CodeConflict, "no longer listening")
	}, jsonrpc.Options{})
	t.Cleanup(func() { _ = host.Close() })
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	for call, want := range map[string]string{"c1": "asked", "": "unasked"} {
		var out protocol.ResourceResult
		if err := host.Call(ctx, "provider.acquire", protocol.ProviderAcquireParams{Type: "chat-ws", Call: call}, &out); err != nil || out.Resource.Ref != want {
			t.Fatalf("call %q: %+v %v, want %s", call, out.Resource, err, want)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(steps) != 2 || steps[0] != (protocol.ProviderStepParams{Type: "chat-ws", Call: "c1", Step: "cloning the repository"}) || steps[1].Step != "running setup" {
		t.Fatalf("provider.step calls %+v", steps)
	}
}

// sharingProvider answers whether the run x1 has finished, as the host says.
type sharingProvider struct{ extension.ResourceProvider }

func (sharingProvider) Acquire(ctx context.Context, a extension.ResourceAcquisition) (extension.Resource, error) {
	if a.Status == nil {
		return extension.Resource{Ref: "no status"}, nil
	}
	st, err := a.Status(ctx, extension.ResourceOwner{ScopeID: "eng", WorkID: "w1", ExecutionID: "x1"})
	switch {
	case err != nil:
		return extension.Resource{Ref: "no answer"}, nil
	case st.ExecutionDone:
		return extension.Resource{Ref: "finished"}, nil
	}
	return extension.Resource{Ref: "running"}, nil
}

// TestAcquisitionStatusOverTheWire: an acquisition asks about another owner
// with provider.owner_status quoting its call. A host that gives no call
// offers no status, and one that refuses the question is an error to the
// provider, not an answer.
func TestAcquisitionStatusOverTheWire(t *testing.T) {
	ext := &sdk.Extension{Manifest: manifest(), Providers: map[string]extension.ResourceProvider{"chat-ws": sharingProvider{}}}
	sr, hw := io.Pipe()
	hr, sw := io.Pipe()
	sdk.NewServer(ext, sr, sw)
	host := jsonrpc.NewConn(hr, hw, func(_ context.Context, method string, raw json.RawMessage) (any, error) {
		if method != "provider.owner_status" {
			return struct{}{}, nil
		}
		var p protocol.OwnerStatusParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		if p.Owner != (protocol.ResourceOwner{ScopeID: "eng", WorkID: "w1", ExecutionID: "x1"}) || p.Reconcile == "refused" {
			return nil, protocol.Errorf(protocol.CodeConflict, "no such call")
		}
		return protocol.OwnerStatus{Known: true, ExecutionDone: p.Reconcile == "after"}, nil
	}, jsonrpc.Options{})
	t.Cleanup(func() { _ = host.Close() })
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	for call, want := range map[string]string{"after": "finished", "before": "running", "refused": "no answer", "": "no status"} {
		var out protocol.ResourceResult
		if err := host.Call(ctx, "provider.acquire", protocol.ProviderAcquireParams{Type: "chat-ws", Call: call}, &out); err != nil || out.Resource.Ref != want {
			t.Errorf("call %q: %+v %v, want %s", call, out.Resource, err, want)
		}
	}
}
