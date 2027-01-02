package extproc

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
)

// A package hears which operations a run is granted, and whether the run is
// signed in only to read, and its manifest says which of its operations only
// read. An extension can refuse no run it isn't told about, so each has to
// cross as it is.
func TestAReadOnlyRunCrossesToAPackage(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"acme"},
		Provides: protocol.Provides{RunEnvironment: true, Resources: []protocol.ResourceDecl{{Type: "acme-ws", Modes: []string{extension.ResourceWork}}}, Operations: []protocol.OperationDecl{
			{Name: "acme.git.read", Kind: protocol.OperationHandler, Serves: extension.CapabilityGitCredential, ReadOnly: true},
			{Name: "acme.git.push", Kind: protocol.OperationHandler, Serves: extension.CapabilityGitCredential},
		}}}
	s, err := NewService(m, Deps{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	hr, ew := io.Pipe()
	er, hw := io.Pipe()
	host := jsonrpc.NewConn(hr, hw, s.Handle, jsonrpc.Options{})
	var ran protocol.RunEnvironmentParams
	var acquired protocol.ProviderAcquireParams
	ext := jsonrpc.NewConn(er, ew, func(_ context.Context, method string, raw json.RawMessage) (any, error) {
		if method == "run.environment" {
			ran = protocol.RunEnvironmentParams{}
			return protocol.RunEnvironmentResult{}, json.Unmarshal(raw, &ran)
		}
		acquired = protocol.ProviderAcquireParams{}
		return protocol.ResourceResult{}, json.Unmarshal(raw, &acquired)
	}, jsonrpc.Options{})
	t.Cleanup(func() { _ = host.Close(); _ = ext.Close() })
	r := &Remote{m: m, s: s, p: &Process{enabled: s.enabled, conn: host}}

	for _, op := range r.Registration().Operations {
		if op.ReadOnly != (op.Name == "acme.git.read") {
			t.Errorf("%s registered read-only: %v", op.Name, op.ReadOnly)
		}
	}
	for _, readOnly := range []bool{true, false} {
		ops := []string{"acme.git.push"}
		if readOnly {
			ops = []string{"acme.git.read"}
		}
		if _, err := r.RunLayer(t.Context(), extension.RunEnvironmentRequest{Operations: ops}); err != nil || !slices.Equal(ran.Operations, ops) {
			t.Errorf("run.environment was told of %q, %v, want %q", ran.Operations, err, ops)
		}
		if _, err := (&remoteProvider{r: r, typ: "acme-ws"}).Acquire(t.Context(), extension.ResourceAcquisition{ReadOnly: readOnly}); err != nil || acquired.ReadOnly != readOnly {
			t.Errorf("provider.acquire was told %v, %v, want %v", acquired.ReadOnly, err, readOnly)
		}
	}
}
