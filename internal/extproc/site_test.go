package extproc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

type recordingSite struct {
	id  string
	ran []extension.SiteCommand
}

func (s *recordingSite) ID() string { return s.id }
func (s *recordingSite) Run(_ context.Context, cmd extension.SiteCommand) (extension.SiteResult, error) {
	s.ran = append(s.ran, cmd)
	return extension.SiteResult{ExitCode: 0, Stdout: []byte("ok")}, nil
}

// provider.step reaches the acquisition that gave its call, while it runs
// and from its own resource type. Anything else is refused.
func TestProviderStepIsBoundToItsAcquisition(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"acme"},
		Provides: protocol.Provides{Resources: []protocol.ResourceDecl{{Type: "acme", Modes: []string{"work"}}, {Type: "acme-other", Modes: []string{"work"}}}}}
	s, err := NewService(m, Deps{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	s.steps["call-1"] = acquireStep{typ: "acme", step: func(step string) { said = append(said, step) }}
	step := func(p protocol.ProviderStepParams) error {
		raw, _ := json.Marshal(p)
		_, err := s.Handle(context.Background(), "provider.step", raw)
		return err
	}
	if err := step(protocol.ProviderStepParams{Type: "acme", Call: "call-1", Step: "making it"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []protocol.ProviderStepParams{{Type: "acme", Call: "call-2", Step: "x"}, {Type: "acme-other", Call: "call-1", Step: "x"}, {Type: "acme", Step: "x"}} {
		if err := step(p); protocol.ErrorCode(err) != protocol.CodeConflict {
			t.Errorf("%+v: %v, want conflict", p, err)
		}
	}
	if len(said) != 1 || said[0] != "making it" {
		t.Fatalf("steps %q", said)
	}
}

// An acquisition's owner status is answered under its call while it runs, and
// refused once it is over. A host that gives neither steps nor status names
// no call.
func TestOwnerStatusDuringAnAcquisition(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"acme"},
		Provides: protocol.Provides{Resources: []protocol.ResourceDecl{{Type: "acme", Modes: []string{"shared"}}}}}
	s, err := NewService(m, Deps{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	hr, ew := io.Pipe()
	er, hw := io.Pipe()
	host := jsonrpc.NewConn(hr, hw, s.Handle, jsonrpc.Options{})
	var ext *jsonrpc.Conn
	other := protocol.ResourceOwner{ScopeID: "eng", WorkID: "w1", ExecutionID: "x1"}
	ask := func(ctx context.Context, call string) (out protocol.OwnerStatus, err error) {
		err = ext.Call(ctx, "provider.owner_status", protocol.OwnerStatusParams{Reconcile: call, Owner: other}, &out)
		return out, err
	}
	var calls []string
	ready := make(chan struct{})
	ext = jsonrpc.NewConn(er, ew, func(ctx context.Context, _ string, raw json.RawMessage) (any, error) {
		<-ready
		var p protocol.ProviderAcquireParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		calls = append(calls, p.Call)
		if p.Call == "" {
			return protocol.ResourceResult{Resource: protocol.Resource{Ref: "unasked"}}, nil
		}
		st, err := ask(ctx, p.Call)
		if err != nil {
			return nil, err
		}
		return protocol.ResourceResult{Resource: protocol.Resource{Ref: fmt.Sprintf("done=%v", st.ExecutionDone)}}, nil
	}, jsonrpc.Options{})
	close(ready)
	t.Cleanup(func() { _ = host.Close(); _ = ext.Close() })
	p, ok := (&Remote{m: m, s: s, p: &Process{enabled: s.enabled, conn: host}}).Provider("acme")
	if !ok {
		t.Fatal("no such provider")
	}
	ctx := context.Background()
	res, err := p.Acquire(ctx, extension.ResourceAcquisition{Status: func(_ context.Context, o extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
		return extension.ResourceOwnerStatus{Known: true, ExecutionDone: o == other.Extension()}, nil
	}})
	if err != nil || res.Ref != "done=true" {
		t.Fatalf("acquired %+v %v", res, err)
	}
	if _, err := ask(ctx, calls[0]); protocol.ErrorCode(err) != protocol.CodeConflict {
		t.Errorf("asked once the acquisition was over: %v, want conflict", err)
	}
	if res, err := p.Acquire(ctx, extension.ResourceAcquisition{}); err != nil || res.Ref != "unasked" {
		t.Errorf("with nothing to answer: %+v %v", res, err)
	}
}

// A look for a newer version is given the site of the launch that waits for
// it, under a call site.run reaches that site by only while the look lasts. A
// provider declared without sites is given none.
func TestLookIsGivenItsLaunchsSite(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"acme"},
		Provides: protocol.Provides{Resources: []protocol.ResourceDecl{{Type: "acme", Modes: []string{"work"}, Sites: true, Refresh: true}, {Type: "acme-plain", Modes: []string{"work"}, Refresh: true}}}}
	s, err := NewService(m, Deps{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	hr, ew := io.Pipe()
	er, hw := io.Pipe()
	host := jsonrpc.NewConn(hr, hw, s.Handle, jsonrpc.Options{})
	var ext *jsonrpc.Conn
	var asked []protocol.ProviderRefreshParams
	run := func(ctx context.Context, p protocol.ProviderRefreshParams) (out protocol.SiteResult, err error) {
		err = ext.Call(ctx, "site.run", protocol.SiteRunParams{Type: p.Type, Call: p.Site.Call, Command: protocol.SiteCommand{Argv: []string{"newest"}}}, &out)
		return out, err
	}
	ready := make(chan struct{})
	ext = jsonrpc.NewConn(er, ew, func(ctx context.Context, _ string, raw json.RawMessage) (any, error) {
		<-ready
		var p protocol.ProviderRefreshParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		asked = append(asked, p)
		if p.Site == nil {
			return protocol.ResourceVersion{Next: "nowhere"}, nil
		}
		out, err := run(ctx, p)
		return protocol.ResourceVersion{Latest: string(out.Stdout)}, err
	}, jsonrpc.Options{})
	close(ready)
	t.Cleanup(func() { _ = host.Close(); _ = ext.Close() })
	remote := &Remote{m: m, s: s, p: &Process{enabled: s.enabled, conn: host}}
	ctx, at := context.Background(), &recordingSite{id: "pod/a"}
	for typ, want := range map[string]extension.ResourceVersion{"acme": {Latest: "ok"}, "acme-plain": {Next: "nowhere"}} {
		p, ok := remote.Provider(typ)
		if !ok {
			t.Fatalf("no provider %s", typ)
		}
		v, err := p.(extension.ResourceRefresher).Refresh(ctx, extension.ResourceRefresh{Ref: "r1", Look: true, Site: at})
		if err != nil || v != want {
			t.Errorf("%s: %+v %v, want %+v", typ, v, err, want)
		}
		last := asked[len(asked)-1]
		if !last.Look || last.Ref != "r1" {
			t.Errorf("%s was asked %+v", typ, last)
		}
		if last.Site == nil {
			continue
		}
		if _, err := run(ctx, last); protocol.ErrorCode(err) != protocol.CodeConflict {
			t.Errorf("the site was reached once the look was over: %v, want conflict", err)
		}
	}
	if len(at.ran) != 1 {
		t.Errorf("%d commands ran at the site", len(at.ran))
	}
}

// site.run reaches only a site the host gave: an acquisition's, under its
// call while it runs, or one the host resolves for a resource type the
// package declares with sites. Anything else is refused.
func TestSiteRunIsBoundByTheHost(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"acme"},
		Provides: protocol.Provides{Resources: []protocol.ResourceDecl{{Type: "acme", Modes: []string{"work"}, Sites: true}, {Type: "acme-plain", Modes: []string{"work"}}}}}
	resolved := &recordingSite{id: "pod/b"}
	var asked []string
	s, err := NewService(m, Deps{Now: time.Now, Sites: func(_ context.Context, typ, id string) (extension.Site, error) {
		asked = append(asked, typ+" "+id)
		if id != resolved.id {
			return nil, extension.ErrSiteUnavailable
		}
		return resolved, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	acquired := &recordingSite{id: "pod/a"}
	s.sites["call-1"] = acquireSite{typ: "acme", site: acquired}
	call := func(p protocol.SiteRunParams) (protocol.SiteResult, error) {
		p.Command = protocol.SiteCommand{Argv: []string{"true"}}
		raw, _ := json.Marshal(p)
		out, err := s.Handle(context.Background(), "site.run", raw)
		r, _ := out.(protocol.SiteResult)
		return r, err
	}
	if r, err := call(protocol.SiteRunParams{Type: "acme", Call: "call-1"}); err != nil || string(r.Stdout) != "ok" || len(acquired.ran) != 1 {
		t.Fatalf("the acquisition's site: %+v %v", r, err)
	}
	if _, err := call(protocol.SiteRunParams{Type: "acme", Call: "call-1", Site: "pod/b"}); protocol.ErrorCode(err) != protocol.CodeUnauthorized {
		t.Errorf("a call naming another site: %v", err)
	}
	if _, err := call(protocol.SiteRunParams{Type: "acme", Call: "call-2"}); protocol.ErrorCode(err) != protocol.CodeConflict {
		t.Errorf("a call no acquisition holds: %v", err)
	}
	if _, err := call(protocol.SiteRunParams{Type: "acme-plain", Call: "call-1"}); protocol.ErrorCode(err) != protocol.CodeUnauthorized {
		t.Errorf("a type declared without sites: %v", err)
	}
	if _, err := call(protocol.SiteRunParams{Type: "acme", Site: "pod/b"}); err != nil || len(resolved.ran) != 1 {
		t.Errorf("a site the host resolves: %v", err)
	}
	if _, err := call(protocol.SiteRunParams{Type: "acme", Site: "pod/c"}); !errors.Is(err, extension.ErrSiteUnavailable) {
		t.Errorf("a site the host refuses: %v", err)
	}
	if _, err := call(protocol.SiteRunParams{Type: "acme"}); protocol.ErrorCode(err) != protocol.CodeInvalid {
		t.Errorf("no call and no site: %v", err)
	}
	if len(asked) != 2 || asked[0] != "acme pod/b" {
		t.Fatalf("the host was asked %v", asked)
	}
}

// The host is told of each container a package removed, and not of one it
// couldn't remove.
func TestRemovedContainersAreTold(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"acme"},
		Provides: protocol.Provides{Containers: []protocol.ContainerDecl{{Type: "acme"}}}}
	s, err := NewService(m, Deps{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	hr, ew := io.Pipe()
	er, hw := io.Pipe()
	host := jsonrpc.NewConn(hr, hw, s.Handle, jsonrpc.Options{})
	ext := jsonrpc.NewConn(er, ew, func(_ context.Context, _ string, raw json.RawMessage) (any, error) {
		var p protocol.ContainerProviderRefParams
		if err := json.Unmarshal(raw, &p); err != nil || p.Ref.ID == "stuck" {
			return nil, errors.Join(err, errors.New("still there"))
		}
		return struct{}{}, nil
	}, jsonrpc.Options{})
	t.Cleanup(func() { _ = host.Close(); _ = ext.Close() })
	var told []string
	p, ok := (&Remote{m: m, s: s, p: &Process{enabled: s.enabled, conn: host, o: Options{ContainerRemoved: func(typ string, ref extension.ContainerRef) {
		told = append(told, typ+" "+ref.ID+" "+ref.Labels["run"])
	}}}}).Container("acme")
	if !ok {
		t.Fatal("no such provider")
	}
	if err := p.Remove(context.Background(), extension.ContainerRef{ID: "stuck"}); err == nil {
		t.Fatal("a removal that failed said it worked")
	}
	if err := p.Remove(context.Background(), extension.ContainerRef{ID: "c1", Labels: map[string]string{"run": "x"}}); err != nil {
		t.Fatal(err)
	}
	if len(told) != 1 || told[0] != "acme c1 x" {
		t.Fatalf("told %q", told)
	}
}

// packaged is the host's side of a package that serves p as its provider acme.
func packaged(t *testing.T, decl protocol.ResourceDecl, p extension.ResourceProvider) extension.ResourceProvider {
	t.Helper()
	decl.Type, decl.Modes = "acme", []string{"work"}
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"acme"}, Provides: protocol.Provides{Resources: []protocol.ResourceDecl{decl}}}
	s, err := NewService(m, Deps{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	hr, ew := io.Pipe()
	er, hw := io.Pipe()
	host := jsonrpc.NewConn(hr, hw, s.Handle, jsonrpc.Options{})
	sdk.NewServer(&sdk.Extension{Manifest: m, Providers: map[string]extension.ResourceProvider{"acme": p}}, er, ew)
	t.Cleanup(func() { _ = host.Close() })
	if err := host.Call(context.Background(), "initialize", protocol.InitializeParams{ProtocolVersions: []int{protocol.Version}}, nil); err != nil {
		t.Fatal(err)
	}
	remote, ok := (&Remote{m: m, s: s, p: &Process{enabled: s.enabled, conn: host}}).Provider("acme")
	if !ok {
		t.Fatal("no such provider")
	}
	return remote
}

// The version to make a resource at crosses to the provider, and its refusal
// of one that is gone comes back as itself, since the host answers the agent
// that asked rather than failing its launch.
func TestAcquisitionCarriesItsVersion(t *testing.T) {
	p := packaged(t, protocol.ResourceDecl{}, versionProvider{})
	for version, want := range map[string]error{"": nil, "v1": nil, "gone": extension.ErrResourceVersion} {
		res, err := p.Acquire(context.Background(), extension.ResourceAcquisition{Request: extension.ResourceRequest{Version: version}})
		if !errors.Is(err, want) || err == nil && res.Snapshot != "at "+version {
			t.Errorf("at %q: %+v %v, want %v", version, res, err, want)
		}
	}
}

// So does a read, at the site of the launch that waits for it. A provider that
// isn't declared with read is asked nothing.
func TestReadCrosses(t *testing.T) {
	r := extension.ResourceRead{Owner: extension.ResourceOwner{WorkID: "w1"}, HostEnv: map[string]string{"K": "v"}, Version: "v1", Files: []string{"a", "b/"}, Site: &recordingSite{id: "pod/a"}}
	p := packaged(t, protocol.ResourceDecl{Read: true, Sites: true}, versionProvider{})
	got, err := p.(extension.ResourceReader).ReadResource(context.Background(), r)
	if want := "w1 v at v1 on pod/a: ok"; err != nil || len(got) != 2 || got["a"] != want || got["b/"] != want {
		t.Errorf("read %q, %v", got, err)
	}
	r.Version = "gone"
	if _, err = p.(extension.ResourceReader).ReadResource(context.Background(), r); !errors.Is(err, extension.ErrResourceVersion) {
		t.Errorf("a version that is gone gave %v", err)
	}
	p = packaged(t, protocol.ResourceDecl{}, versionProvider{})
	if _, err = p.(extension.ResourceReader).ReadResource(context.Background(), r); !errors.Is(err, extension.ErrUnsupported) {
		t.Errorf("a provider that can't read gave %v", err)
	}
}

// versionProvider has a resource at any version but "gone".
type versionProvider struct{ extension.ResourceProvider }

func (versionProvider) Acquire(_ context.Context, a extension.ResourceAcquisition) (extension.Resource, error) {
	if a.Request.Version == "gone" {
		return extension.Resource{}, extension.ErrResourceVersion
	}
	return extension.Resource{Kind: "dir", Ref: "r", Dir: "/r", Snapshot: "at " + a.Request.Version}, nil
}

func (versionProvider) ReadResource(ctx context.Context, r extension.ResourceRead) (map[string]string, error) {
	if r.Version == "gone" {
		return nil, extension.ErrResourceVersion
	}
	ran, err := r.Site.Run(ctx, extension.SiteCommand{Argv: []string{"read"}})
	out := map[string]string{}
	for _, name := range r.Files {
		out[name] = fmt.Sprintf("%s %s at %s on %s: %s", r.Owner.WorkID, r.HostEnv["K"], r.Version, r.Site.ID(), ran.Stdout)
	}
	return out, err
}
