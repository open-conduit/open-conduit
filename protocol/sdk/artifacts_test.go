package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/storage"
)

// A host with no artifact store refuses in the store's own terms, so a
// storage.Publisher doesn't wait for one to come back.
func TestArtifactsOfAHostWithNoStore(t *testing.T) {
	er, hw := io.Pipe()
	hr, ew := io.Pipe()
	host := jsonrpc.NewConn(hr, hw, func(context.Context, string, json.RawMessage) (any, error) {
		return nil, protocol.Errorf(protocol.CodeUnsupported, "artifacts")
	}, jsonrpc.Options{})
	ext := jsonrpc.NewConn(er, ew, nil, jsonrpc.Options{})
	t.Cleanup(func() { _ = host.Close(); _ = ext.Close() })
	if _, err := sdk.NewArtifacts(sdk.NewHost(ext)).Create(context.Background(), "text/plain"); !errors.Is(err, storage.ErrUnsupported) {
		t.Fatalf("err = %v, want storage.ErrUnsupported", err)
	}
}
