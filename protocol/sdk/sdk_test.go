package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

func manifest() protocol.Manifest {
	return protocol.Manifest{Protocol: []int{1}, Name: "chat", Version: "1", Command: []string{"./chat"}, Provides: protocol.Provides{
		Families: []protocol.Family{{Type: "chat.message.posted", ReDerivable: true}},
		Schemas:  []protocol.SchemaDecl{{Name: "chat.message", Versions: []int{1, 2, 3}}},
	}}
}

func serve(t *testing.T, ext *sdk.Extension) (*jsonrpc.Conn, *sdk.Server, *io.PipeWriter) {
	t.Helper()
	sr, hw := io.Pipe()
	hr, sw := io.Pipe()
	s := sdk.NewServer(ext, sr, sw)
	host := jsonrpc.NewConn(hr, hw, func(context.Context, string, json.RawMessage) (any, error) { return struct{}{}, nil }, jsonrpc.Options{})
	t.Cleanup(func() { _ = host.Close() })
	return host, s, hw
}

func TestHandshakeVersionsAndLifecycle(t *testing.T) {
	host, s, stdin := serve(t, &sdk.Extension{Manifest: manifest()})
	ctx := context.Background()
	if err := host.Call(ctx, "configure", protocol.ConfigureParams{}, nil); err == nil {
		t.Fatal("configure before initialize accepted")
	}
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{7}}, nil); !errors.Is(err, protocol.ErrIncompatible) {
		t.Fatalf("no common version: %v", err)
	}
	var init protocol.InitializeResult
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1, 7}, StateDir: "/state"}, &init); err != nil || init.ProtocolVersion != 1 {
		t.Fatalf("initialize: %+v %v", init, err)
	}
	if m, err := protocol.ParseManifest(init.Manifest); err != nil || m.Name != "chat" {
		t.Fatalf("manifest: %v", err)
	}
	if s.StateDir() != "/state" {
		t.Fatal("state dir")
	}
	if err := host.Call(ctx, "shutdown", struct{}{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := host.Call(ctx, "configure", protocol.ConfigureParams{}, nil); protocol.ErrorCode(err) != protocol.CodeShuttingDown {
		t.Fatalf("after shutdown: %v", err)
	}
	// EOF on stdin ends the server: an extension never outlives its host.
	_ = stdin.Close()
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("server outlived stdin")
	}
}

func TestUpcastChains(t *testing.T) {
	ups := map[string]sdk.Upcaster{"chat.message": func(from int, data json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(string(data[:len(data)-1]) + `,"v` + string(rune('0'+from+1)) + `":true}`), nil
	}}
	got, err := sdk.Upcast(manifest(), ups, domain.Payload{Schema: "chat.message.v1", Data: []byte(`{"a":1}`)})
	if err != nil || got.Schema != "chat.message.v3" || string(got.Data) != `{"a":1,"v2":true,"v3":true}` {
		t.Fatalf("upcast %s %s %v", got.Schema, got.Data, err)
	}
	for _, s := range []string{"chat.message.v4", "chat.other.v1"} {
		if _, err := sdk.Upcast(manifest(), ups, domain.Payload{Schema: s}); protocol.ErrorCode(err) != protocol.CodeSchema {
			t.Errorf("%s: %v", s, err)
		}
	}
	if p, err := sdk.Upcast(manifest(), nil, domain.Payload{Schema: "github.issue.v1"}); err != nil || p.Schema != "github.issue.v1" {
		t.Error("foreign payload changed")
	}
	if _, err := sdk.Upcast(manifest(), nil, domain.Payload{Schema: "chat.message.v2"}); protocol.ErrorCode(err) != protocol.CodeSchema {
		t.Error("missing upcaster not refused")
	}
}

func TestKVMigrationRunsBeforeConfigure(t *testing.T) {
	var order []string
	m := manifest()
	m.KVVersion = 2
	ext := &sdk.Extension{Manifest: m,
		Migrate: func(_ context.Context, _ *sdk.Host, from, to int) error {
			order = append(order, "migrate")
			if from != 1 || to != 2 {
				t.Errorf("migrate %d→%d", from, to)
			}
			return nil
		},
		Configure: func(context.Context, *sdk.Host, protocol.ConfigureParams) (protocol.ConfigureResult, error) {
			order = append(order, "configure")
			return protocol.ConfigureResult{}, nil
		}}
	host, _, _ := serve(t, ext)
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	var res protocol.ConfigureResult
	if err := host.Call(ctx, "configure", protocol.ConfigureParams{KV: protocol.KVState{Stored: 1, Declared: 2}}, &res); err != nil || res.KVVersion != 2 {
		t.Fatalf("configure: %+v %v", res, err)
	}
	if len(order) != 2 || order[0] != "migrate" {
		t.Fatalf("order %v", order)
	}
}

// TestRequestBeforeServerIsBuilt: a host that writes as soon as the process
// starts (stdin, with nothing ordering it after NewServer) is served by a
// complete server. An operation handler reaches the host from its first
// request, rather than meeting a nil Host and taking the process down; under
// -race, a handler that ran before NewServer had set the server up is
// reported as a race.
func TestRequestBeforeServerIsBuilt(t *testing.T) {
	ext := &sdk.Extension{Manifest: manifest(), Operations: []extension.Operation{{Name: "chat.secret", Handler: func(ctx context.Context, a extension.Authority, _ domain.Payload) (domain.Payload, error) {
		h := sdk.HostFrom(ctx)
		if h == nil {
			return domain.Payload{}, errors.New("no host while serving")
		}
		if _, err := h.ConnectionSecrets(ctx, a.ScopeID, a.Connection, "token"); err != nil {
			return domain.Payload{}, err
		}
		return domain.Payload{Schema: "chat.secret.v1", Data: []byte(`{}`)}, nil
	}}}}
	sr, hw := io.Pipe()
	hr, sw := io.Pipe()
	host := jsonrpc.NewConn(hr, hw, func(context.Context, string, json.RawMessage) (any, error) {
		return protocol.SecretResolveResult{Values: map[string]string{"token": "t"}}, nil
	}, jsonrpc.Options{})
	t.Cleanup(func() { _ = host.Close() })
	// The calls start before NewServer: nothing orders the server's setup
	// before the requests reach it, as with a real process's stdin.
	called := make(chan error, 1)
	go func() {
		ctx := context.Background()
		if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
			called <- err
			return
		}
		called <- host.Call(ctx, "operation.call", protocol.OperationParams{Operation: "chat.secret", Authority: protocol.FromAuthority(extension.Authority{ScopeID: "scope", Connection: "bot"}), Input: protocol.FromPayload(domain.Payload{Schema: "chat.secret.input.v1", Data: []byte(`{}`)})}, nil)
	}()
	sdk.NewServer(ext, sr, sw)
	select {
	case err := <-called:
		if err != nil {
			t.Fatalf("first requests: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the server never answered")
	}
}

// A gate answers operation.gate over the wire: no plan lets the call
// through, a plan parks the caller, and a refusal crosses as the gate's own
// operation error.
func TestOperationGateOverTheWire(t *testing.T) {
	m := manifest()
	m.Permissions = []string{protocol.PermissionOperationGate}
	ext := (&sdk.Extension{Manifest: m}).OperationGate(func(_ context.Context, a extension.Authority, c extension.GateCall) (*extension.WaitPlan, error) {
		switch c.Operation {
		case "acme.read":
			return nil, nil
		case "acme.deploy":
			if c.Wants != "deploy {env}" {
				return nil, &extension.OperationError{Code: "no_wants", Message: "the operation's sentence was lost: " + c.Wants}
			}
			key := domain.CorrelationKey{Source: "chat", ExternalID: "approval/1"}
			return &extension.WaitPlan{Wait: extension.WaitRequest{Match: domain.EventMatch{Types: []string{"chat.approved"}}, Description: "an approval"},
				Dependencies: []extension.Dependency{{ID: "approval", SourceKey: key, Types: []string{"chat.approval"}, AliasType: "chat.approved"}}}, nil
		}
		return nil, &extension.OperationError{Code: "approval_refused", Message: string(a.WorkID) + ": " + c.Owner + " refused"}
	})
	if !ext.Manifest.Provides.OperationGate || !slicesContains(ext.Manifest.Enabled(), "operation.gate") {
		t.Fatal("OperationGate does not declare the gate")
	}
	host, _, _ := serve(t, ext)
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	call := func(op string) (protocol.OperationGateResult, error) {
		var out protocol.OperationGateResult
		err := host.Call(ctx, "operation.gate", protocol.OperationGateParams{Operation: op, Owner: "acme", Authority: protocol.Authority{WorkID: "work/1"}, Input: protocol.Payload{Schema: "acme.in.v1", Data: json.RawMessage(`{}`)}, Wants: "deploy {env}"}, &out)
		return out, err
	}
	if out, err := call("acme.read"); err != nil || out.Wait != nil {
		t.Fatalf("allow: %+v %v", out, err)
	}
	out, err := call("acme.deploy")
	if err != nil || out.Wait == nil || out.Wait.Extension().Dependencies[0].AliasType != "chat.approved" {
		t.Fatalf("park: %+v %v", out, err)
	}
	_, err = call("acme.drop")
	var oe *extension.OperationError
	if !errors.As(err, &oe) || oe.Code != "approval_refused" || oe.Message != "work/1: acme refused" {
		t.Fatalf("refuse: %v", err)
	}
}

func slicesContains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// A start gate answers work.admit over the wire: no hold lets the start
// through, a hold carries its reason, and an error crosses as an error.
func TestStartGateOverTheWire(t *testing.T) {
	m := manifest()
	m.Permissions = []string{protocol.PermissionStartGate}
	ext := (&sdk.Extension{Manifest: m}).StartGate(func(_ context.Context, c extension.StartCall) (*extension.StartHold, error) {
		switch c.Work.Kind {
		case "acme.free":
			return nil, nil
		case "acme.deploy":
			return &extension.StartHold{Reason: "approval for " + string(c.Work.ID) + " on " + c.Binding}, nil
		}
		return nil, errors.New("can't tell")
	})
	if !ext.Manifest.Provides.StartGate || !slicesContains(ext.Manifest.Enabled(), "work.admit") || !slicesContains(ext.Manifest.Enabled(), "work.settle_hold") {
		t.Fatal("StartGate does not declare the gate")
	}
	host, _, _ := serve(t, ext)
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	admit := func(kind string) (protocol.WorkAdmitResult, error) {
		var out protocol.WorkAdmitResult
		err := host.Call(ctx, "work.admit", protocol.WorkAdmitParams{Work: protocol.Work{ID: "work/1", Kind: kind, ScopeID: "eng"}, Binding: "agent", Event: protocol.Event{ID: "e1", Type: "acme.opened"}}, &out)
		return out, err
	}
	if out, err := admit("acme.free"); err != nil || out.Hold != nil {
		t.Fatalf("admit: %+v %v", out, err)
	}
	if out, err := admit("acme.deploy"); err != nil || out.Hold == nil || out.Hold.Reason != "approval for work/1 on agent" {
		t.Fatalf("hold: %+v %v", out, err)
	}
	if _, err := admit("acme.other"); err == nil {
		t.Fatal("an undecided gate answered")
	}
}

// A route handler that binds child Work answers validate with the kinds a
// route config binds, which the host needs before it lets a binding ask
// for them; other kinds of object carry none.
func TestValidateReturnsARouteWorkKinds(t *testing.T) {
	ext := &sdk.Extension{Manifest: manifest(), WorkKinds: func(p protocol.ValidateParams) []protocol.WorkKind {
		var c struct{ Kinds []string }
		_ = json.Unmarshal(p.Config, &c)
		var out []protocol.WorkKind
		for _, k := range c.Kinds {
			out = append(out, protocol.WorkKind{Kind: k, Description: "answers " + k})
		}
		return out
	}}
	host, _, _ := serve(t, ext)
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	var out protocol.ValidateResult
	if err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateRoute, Type: "chat", Config: json.RawMessage(`{"kinds":["chat.task.answer"]}`)}, &out); err != nil || len(out.WorkKinds) != 1 || out.WorkKinds[0] != (protocol.WorkKind{Kind: "chat.task.answer", Description: "answers chat.task.answer"}) {
		t.Fatalf("route: %+v %v", out, err)
	}
	out = protocol.ValidateResult{}
	if err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateExtension, Type: "chat", Config: json.RawMessage(`{"kinds":["chat.task.answer"]}`)}, &out); err != nil || len(out.WorkKinds) != 0 {
		t.Fatalf("an extension entry carried work kinds: %+v %v", out, err)
	}
}

// An entry type whose config declares operations answers validate with
// them, and serves operation.call for one only when the entry's config
// declares it under the name called; anything else is undeclared without
// reaching Serve.
func TestEntryOperationsOverTheWire(t *testing.T) {
	ext := sdk.New("bridge")
	var served []sdk.EntryCall
	ext.EntryOperations("mcp", sdk.EntryType{
		Declared: func(raw json.RawMessage) ([]extension.EntryOperationDecl, error) {
			var c struct{ Tools []string }
			if err := json.Unmarshal(raw, &c); err != nil {
				return nil, err
			}
			var out []extension.EntryOperationDecl
			for _, t := range c.Tools {
				out = append(out, extension.EntryOperationDecl{Name: t, Summary: "a tool"})
			}
			return out, nil
		},
		Serve: func(_ context.Context, _ *sdk.Host, c sdk.EntryCall) (domain.Payload, error) {
			served = append(served, c)
			return domain.Payload{Schema: "bridge.out.v1", Data: []byte(`{"ok":true}`)}, nil
		},
	})
	if x := ext.Manifest.Provides.Extensions; len(x) != 1 || x[0].Type != "mcp" || !x[0].Operations {
		t.Fatalf("manifest extensions = %+v", x)
	}
	host, _, _ := serve(t, ext)
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	config := json.RawMessage(`{"tools":["lookup"]}`)
	var out protocol.ValidateResult
	if err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateExtension, Type: "mcp", Config: config}, &out); err != nil || len(out.Operations) != 1 || out.Operations[0].Name != "lookup" {
		t.Fatalf("validate: %+v %v", out, err)
	}
	if err := host.Call(ctx, "validate", protocol.ValidateParams{Kind: protocol.ValidateExtension, Type: "mcp", Config: json.RawMessage(`[]`)}, &out); protocol.ErrorCode(err) != protocol.CodeInvalid {
		t.Fatalf("a config it can't read declared operations: %v", err)
	}
	call := func(op, local string) error {
		var res protocol.OperationResult
		return host.Call(ctx, "operation.call", protocol.OperationParams{Operation: op, Authority: protocol.Authority{ScopeID: "s"},
			Entry: &protocol.OperationEntry{Type: "mcp", Name: "crm", Operation: local, Config: config}}, &res)
	}
	if err := call("bridge.crm.lookup", "lookup"); err != nil || len(served) != 1 || served[0].Entry != "crm" || served[0].Operation.Name != "lookup" || served[0].Authority.ScopeID != "s" {
		t.Fatalf("a declared entry operation: %v %+v", err, served)
	}
	for _, c := range [][2]string{{"bridge.crm.delete", "delete"}, {"bridge.other.lookup", "lookup"}} {
		if err := call(c[0], c[1]); protocol.ErrorCode(err) != protocol.CodeUndeclared {
			t.Fatalf("%s served: %v", c[0], err)
		}
	}
	if len(served) != 1 {
		t.Fatalf("an undeclared call reached Serve: %+v", served)
	}
}

// An entry operation of kind wait is planned through operation.wait by
// the entry type's Wait, and the kinds never cross: a wait isn't served
// through operation.call, nor a call planned through operation.wait.
func TestEntryWaitOperationsOverTheWire(t *testing.T) {
	ext := sdk.New("bridge")
	var planned []sdk.EntryCall
	ext.EntryOperations("mcp", sdk.EntryType{
		Declared: func(json.RawMessage) ([]extension.EntryOperationDecl, error) {
			return []extension.EntryOperationDecl{{Name: "lookup", Summary: "a tool"}, {Name: "arrived", Summary: "wait for one", Kind: extension.EntryKindWait}}, nil
		},
		Serve: func(context.Context, *sdk.Host, sdk.EntryCall) (domain.Payload, error) {
			return domain.Payload{}, nil
		},
		Wait: func(_ context.Context, _ *sdk.Host, c sdk.EntryCall) (extension.WaitPlan, error) {
			planned = append(planned, c)
			return extension.WaitPlan{Wait: extension.WaitRequest{Match: domain.EventMatch{Types: []string{"bridge.woke"}}, Description: "an email"},
				Dependencies: []extension.Dependency{{ID: "sub", SourceKey: domain.CorrelationKey{Source: "bridge/s/crm", ExternalID: "sub/1"}, Types: []string{"bridge.event"}, AliasType: "bridge.woke"}}}, nil
		},
	})
	host, _, _ := serve(t, ext)
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	params := func(local string) protocol.OperationParams {
		return protocol.OperationParams{Operation: "bridge.crm." + local, Authority: protocol.Authority{ScopeID: "s"},
			Entry: &protocol.OperationEntry{Type: "mcp", Name: "crm", Operation: local, Config: json.RawMessage(`{}`)}}
	}
	var plan protocol.WaitPlan
	if err := host.Call(ctx, "operation.wait", params("arrived"), &plan); err != nil || len(planned) != 1 || planned[0].Operation.Name != "arrived" {
		t.Fatalf("a declared entry wait: %v %+v", err, planned)
	}
	if p := plan.Extension(); p.Wait.Description != "an email" || len(p.Dependencies) != 1 || p.Dependencies[0].SourceKey.ExternalID != "sub/1" {
		t.Fatalf("plan = %+v", p)
	}
	var res protocol.OperationResult
	if err := host.Call(ctx, "operation.call", params("arrived"), &res); protocol.ErrorCode(err) != protocol.CodeUndeclared {
		t.Fatalf("a wait served as a call: %v", err)
	}
	if err := host.Call(ctx, "operation.wait", params("lookup"), &plan); protocol.ErrorCode(err) != protocol.CodeUndeclared {
		t.Fatalf("a call planned as a wait: %v", err)
	}
	if len(planned) != 1 {
		t.Fatalf("a mismatched call reached Wait: %+v", planned)
	}
}

// TestAPanicLeavesTheExtensionServing: an operation that panics fails its
// own call, and another operation of the same process answers after it.
func TestAPanicLeavesTheExtensionServing(t *testing.T) {
	op := func(name string, f func() domain.Payload) extension.Operation {
		return extension.Operation{Name: name, Handler: func(context.Context, extension.Authority, domain.Payload) (domain.Payload, error) { return f(), nil }}
	}
	host, s, _ := serve(t, &sdk.Extension{Manifest: manifest(), Operations: []extension.Operation{
		op("chat.break", func() domain.Payload { var none *domain.Payload; return *none }),
		op("chat.post", func() domain.Payload { return domain.Payload{Schema: "chat.post.v1", Data: []byte(`{}`)} }),
	}})
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := host.Call(ctx, "configure", protocol.ConfigureParams{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := host.Call(ctx, "operation.call", protocol.OperationParams{Operation: "chat.break"}, nil); protocol.ErrorCode(err) != protocol.CodeInternal {
		t.Fatalf("the operation that panics: %v, want an internal error", err)
	}
	if err := host.Call(ctx, "operation.call", protocol.OperationParams{Operation: "chat.post"}, nil); err != nil {
		t.Fatalf("another operation after it: %v", err)
	}
	select {
	case <-s.Done():
		t.Fatal("the panic ended the connection")
	default:
	}
}
