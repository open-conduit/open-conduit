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
)

// A package is asked only about a field its manifest declares choices for,
// and a list it gives that can't be shown is refused whole: with the bad part
// left out, it would pass for everything there is.
func TestChoicesAreHeldToTheManifestAndTheirLimits(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"acme"},
		Provides: protocol.Provides{Extensions: []protocol.ExtensionDecl{{Type: "acme", Choices: []string{"room"}}, {Type: "acme-plain"}}}}
	s, err := NewService(m, Deps{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	hr, ew := io.Pipe()
	er, hw := io.Pipe()
	host := jsonrpc.NewConn(hr, hw, s.Handle, jsonrpc.Options{})
	var asked []protocol.ChoiceListParams
	answer := protocol.ChoiceListResult{}
	ext := jsonrpc.NewConn(er, ew, func(_ context.Context, _ string, raw json.RawMessage) (any, error) {
		var p protocol.ChoiceListParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		asked = append(asked, p)
		return answer, nil
	}, jsonrpc.Options{})
	t.Cleanup(func() { _ = host.Close(); _ = ext.Close() })
	r := &Remote{m: m, s: s, p: &Process{enabled: s.enabled, conn: host}}
	ctx := context.Background()

	q := extension.ChoiceQuery{Scope: "eng", Type: "acme", Entry: "main", Field: "room"}
	if l, err := r.Choices(ctx, q); err != nil || len(l.Items) != 0 || l.Truncated {
		t.Fatalf("nothing to name: %+v %v", l, err)
	}
	if len(asked) != 1 || asked[0] != (protocol.ChoiceListParams{ScopeID: "eng", Type: "acme", Entry: "main", Field: "room"}) {
		t.Fatalf("asked %+v", asked)
	}
	answer = protocol.ChoiceListResult{Choices: []protocol.Choice{{Value: "R1", Name: "Atrium"}, {Name: "nameless"}}}
	var refusal *extension.OperationError
	if l, err := r.Choices(ctx, q); !errors.As(err, &refusal) || refusal.Code != "choices_invalid" || len(l.Items) != 0 {
		t.Fatalf("a choice with no value: %+v %v", l, err)
	}
	for _, q := range []extension.ChoiceQuery{{Scope: "eng", Type: "acme", Entry: "main", Field: "floor"}, {Scope: "eng", Type: "acme-plain", Entry: "main", Field: "room"}} {
		if _, err := r.Choices(ctx, q); !errors.Is(err, extension.ErrUnsupported) {
			t.Errorf("%+v: %v", q, err)
		}
	}
	if len(asked) != 2 {
		t.Errorf("asked about a field it doesn't declare: %+v", asked)
	}
}
