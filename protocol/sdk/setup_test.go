package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

// refusingSetup refuses as its args say: a usage error, a question it
// couldn't ask, a command it couldn't run, or a failure of its own.
type refusingSetup struct{}

func (refusingSetup) SetupInfo() extension.SetupInfo {
	return extension.SetupInfo{Type: "acme", Usage: "[--region R]"}
}

func (refusingSetup) Setup(ctx context.Context, host extension.SetupHost, args []string) (extension.SetupResult, error) {
	switch args[0] {
	case "usage":
		return extension.SetupResult{}, fmt.Errorf("%w: --region is one of eu, us", extension.ErrSetupUsage)
	case "prompt":
		if _, err := host.Prompt("Acme region?", extension.Prompt{}); err != nil {
			return extension.SetupResult{}, fmt.Errorf("acme region: %w", err)
		}
	case "run":
		if err := host.Run(ctx, "/", "acme", "login"); err != nil {
			return extension.SetupResult{}, fmt.Errorf("acme login: %w", err)
		}
	}
	return extension.SetupResult{}, errors.New("token=hunter2 rejected")
}

// TestSetupRefusalsCrossWithTheirText: a setup flow's usage error crosses
// as invalid and a question or command the host couldn't serve as
// unsupported, each with the flow's text, as the TypeScript SDK's do, so
// the host can say what the flow needs. The control: any other failure
// still crosses as internal, without its text.
func TestSetupRefusalsCrossWithTheirText(t *testing.T) {
	ext := &sdk.Extension{Manifest: manifest(), Setups: map[string]extension.Setup{"acme": refusingSetup{}}}
	ext.Manifest.Provides.Setup = &protocol.SetupDecl{Type: "acme", Usage: "[--region R]"}
	sr, hw := io.Pipe()
	hr, sw := io.Pipe()
	sdk.NewServer(ext, sr, sw)
	// The host has no operator: it can ask nothing and run nothing.
	host := jsonrpc.NewConn(hr, hw, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		switch method {
		case "setup.prompt", "setup.run_command":
			return nil, protocol.Errorf(protocol.CodeUnsupported, "no interactive input")
		}
		return struct{}{}, nil
	}, jsonrpc.Options{})
	t.Cleanup(func() { _ = host.Close() })
	ctx := context.Background()
	if err := host.Call(ctx, "initialize", protocol.InitializeParams{ProtocolVersions: []int{1}}, nil); err != nil {
		t.Fatal(err)
	}
	run := func(arg string) *protocol.Error {
		t.Helper()
		err := host.Call(ctx, "setup.run", protocol.SetupRunParams{Run: "r", Type: "acme", Args: []string{arg}}, nil)
		var pe *protocol.Error
		if !errors.As(err, &pe) {
			t.Fatalf("%s: %v", arg, err)
		}
		return pe
	}
	for _, c := range []struct{ arg, code, message string }{
		{"usage", protocol.CodeInvalid, "--region is one of eu, us"},
		{"prompt", protocol.CodeUnsupported, "acme region: no interactive input"},
		{"run", protocol.CodeUnsupported, "acme login: no interactive input"},
		{"crash", protocol.CodeInternal, "internal error"},
	} {
		if got := run(c.arg); got.Code != c.code || got.Message != c.message {
			t.Errorf("%s: %s %q, want %s %q", c.arg, got.Code, got.Message, c.code, c.message)
		}
	}
}
