package extproc

import (
	"context"
	"encoding/json"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
)

// processOver is a running process whose extension serves requests with ext.
func processOver(t *testing.T, ext jsonrpc.Handler, enabled ...string) *Process {
	t.Helper()
	ar, bw := io.Pipe()
	br, aw := io.Pipe()
	host := jsonrpc.NewConn(ar, aw, func(context.Context, string, json.RawMessage) (any, error) { return nil, nil }, jsonrpc.Options{})
	peer := jsonrpc.NewConn(br, bw, ext, jsonrpc.Options{})
	t.Cleanup(func() { _ = host.Close(); _ = peer.Close() })
	p := &Process{conn: host, enabled: map[string]bool{}}
	for _, method := range enabled {
		p.enabled[method] = true
	}
	p.o.MinBackoff = time.Microsecond
	return p
}

// TestCallAdmittedAsksAgainAfterARefusal: overloaded means the request was
// not served, so the host repeats it. Call, the negative control, returns
// the refusal, and any other error is not repeated.
func TestCallAdmittedAsksAgainAfterARefusal(t *testing.T) {
	var calls atomic.Int32
	var refusals atomic.Int32
	ext := func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		calls.Add(1)
		if method == "executor.forget" {
			return nil, protocol.Errorf(protocol.CodeConflict, "no")
		}
		if refusals.Add(-1) >= 0 {
			return nil, protocol.Errorf(protocol.CodeOverloaded, "busy")
		}
		return struct{}{}, nil
	}
	p := processOver(t, ext, "executor.stop", "executor.forget")
	ctx := context.Background()

	refusals.Store(1)
	if err := p.Call(ctx, "executor.stop", nil, nil); protocol.ErrorCode(err) != protocol.CodeOverloaded {
		t.Fatalf("call: %v, want overloaded", err)
	}
	refusals.Store(3)
	calls.Store(0)
	if err := p.CallAdmitted(ctx, "executor.stop", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 4 {
		t.Fatalf("%d calls, want 4", got)
	}
	calls.Store(0)
	if err := p.CallAdmitted(ctx, "executor.forget", nil, nil); protocol.ErrorCode(err) != protocol.CodeConflict {
		t.Fatalf("forget: %v, want conflict", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("%d calls of a definite refusal, want 1", got)
	}
}

// TestARouteCallRefusedAsOverloadedIsAskedAgain: the extension is at its
// request limit when the router asks it about an Event, so nothing decided
// and the host asks again rather than fail the route (#1361). A refusal that
// outlasts the router's deadline is the error it gets, not the deadline.
func TestARouteCallRefusedAsOverloadedIsAskedAgain(t *testing.T) {
	var refusals atomic.Int32
	p := processOver(t, func(context.Context, string, json.RawMessage) (any, error) {
		if refusals.Add(-1) >= 0 {
			return nil, protocol.Errorf(protocol.CodeOverloaded, "too many requests in flight")
		}
		return protocol.RouteDecision{Match: true}, nil
	}, "route.match")
	h := (&Remote{p: p}).RouteHandler("issues")
	refusals.Store(3)
	if d, err := h.Match(context.Background(), extension.RouteInput{}); err != nil || !d.Match {
		t.Fatalf("decided %+v, %v", d, err)
	}
	if n := refusals.Load(); n != -1 {
		t.Fatalf("%d refusals left, want each of the 3 asked again once", n)
	}
	refusals.Store(1)
	p.o.MinBackoff = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := h.Match(ctx, extension.RouteInput{}); protocol.ErrorCode(err) != protocol.CodeOverloaded {
		t.Fatalf("still refused as the deadline neared: %v, want the refusal", err)
	}
}
