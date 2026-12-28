package extproc

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
)

// TestProbeGrantEndsWithTheRun checks that a probe's grant reads only its
// own connection in its own scope, and nothing once the run is over.
func TestProbeGrantEndsWithTheRun(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"./acme"}}
	s, err := NewService(m, Deps{Now: time.Now, Scopes: func() []domain.ID { return nil },
		ProbeConnection: func(scope domain.ID, id string) (protocol.ConnectionEntry, bool) {
			return protocol.ConnectionEntry{ID: id, Type: "acme"}, scope == "eng" && id == "conn"
		},
		ProbeSecrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
			return map[string]string{"token": "value"}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), probeScopeKey{}, domain.ID("eng"))
	if _, err = s.grantProbeConnection(ctx, &protocol.ProbeRunParams{}, "other"); err == nil {
		t.Fatal("granted a connection the scope doesn't have")
	}
	if _, err = s.grantProbeConnection(context.Background(), &protocol.ProbeRunParams{}, "conn"); err == nil {
		t.Fatal("granted a connection with no scope checked by probe.run")
	}
	var params protocol.ProbeRunParams
	closeGrant, err := s.grantProbeConnection(ctx, &params, "conn")
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(scope, connection string) error {
		raw, _ := json.Marshal(protocol.SecretResolveParams{ScopeID: scope, Connection: connection, ProbeGrant: params.Grant, Names: []string{"token"}})
		_, err := s.Handle(ctx, "secret.resolve", raw)
		return err
	}
	if err = resolve("eng", "conn"); err != nil {
		t.Fatalf("during the run: %v", err)
	}
	if resolve("other", "conn") == nil || resolve("eng", "other") == nil {
		t.Fatal("the grant read outside its scope and connection")
	}
	closeGrant()
	if resolve("eng", "conn") == nil {
		t.Fatal("the grant outlived the run")
	}
}

// TestGivenSecretsEndWithTheRun checks that the secrets an operator gives a
// run are read only under its grant, by the names given and until it ends, and
// that a probe that takes none is given none.
func TestGivenSecretsEndWithTheRun(t *testing.T) {
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"./acme"}}
	s, err := NewService(m, Deps{Now: time.Now, Scopes: func() []domain.ID { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var params protocol.ProbeRunParams
	closeGrant, err := s.grantProbeSecrets(&params, map[string]string{"b": "two", "a": "one"})
	if err != nil || !slices.Equal(params.Secrets, []string{"a", "b"}) {
		t.Fatalf("params %+v, %v", params, err)
	}
	resolve := func(p protocol.SecretResolveParams) (map[string]string, error) {
		raw, _ := json.Marshal(p)
		out, err := s.Handle(ctx, "secret.resolve", raw)
		if err != nil {
			return nil, err
		}
		return out.(protocol.SecretResolveResult).Values, nil
	}
	if v, err := resolve(protocol.SecretResolveParams{ProbeGrant: params.Grant, Names: []string{"a"}}); err != nil || len(v) != 1 || v["a"] != "one" {
		t.Fatalf("during the run: %v %v", v, err)
	}
	for what, p := range map[string]protocol.SecretResolveParams{
		"a name it wasn't given": {ProbeGrant: params.Grant, Names: []string{"a", "c"}},
		"a connection":           {ProbeGrant: params.Grant, Connection: "conn", Names: []string{"a"}},
		"another grant":          {ProbeGrant: "other", Names: []string{"a"}},
	} {
		if v, err := resolve(p); err == nil {
			t.Errorf("%s: read %v", what, v)
		}
	}
	closeGrant()
	if _, err := resolve(protocol.SecretResolveParams{ProbeGrant: params.Grant, Names: []string{"a"}}); err == nil {
		t.Fatal("the grant outlived the run")
	}

	ran := false
	probes := map[string]extension.SetupProbe{"acme.look": {Name: "look", Run: func(context.Context, map[string]string) (extension.ProbeResult, error) {
		ran = true
		return extension.ProbeResult{}, nil
	}}}
	if _, err := RunProbe(ctx, probes, protocol.ProbeRunParams{Name: "acme.look"}, map[string]string{"a": "one"}, nil); protocol.ErrorCode(err) != protocol.CodeInvalid || ran {
		t.Fatalf("a probe that takes no secrets: %v, ran %v", err, ran)
	}
}
