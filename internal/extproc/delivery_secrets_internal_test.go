package extproc

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/protocol"
)

// A secret asked for to check a webhook delivery is resolved by
// DeliverySecrets, which may answer with one it holds, and any other by
// Secrets. The two have the same bounds, and a binding's or a probe's is
// never a delivery's.
func TestDeliverySecretsAreResolvedApart(t *testing.T) {
	answer := func(from string) func(context.Context, domain.ID, string, []string) (map[string]string, error) {
		return func(_ context.Context, scope domain.ID, connection string, names []string) (map[string]string, error) {
			return map[string]string{names[0]: from + " " + string(scope) + "/" + connection}, nil
		}
	}
	m := protocol.Manifest{Protocol: []int{protocol.Version}, Name: "acme", Version: "1.0.0", Command: []string{"./acme"}}
	deps := Deps{Now: time.Now, Scopes: func() []domain.ID { return []domain.ID{"eng"} }, Secrets: answer("resolved"), DeliverySecrets: answer("held"),
		BindingSecrets: func(context.Context, domain.ID, string, []string) (map[string]string, error) {
			return map[string]string{"hook": "binding"}, nil
		}}
	resolve := func(p protocol.SecretResolveParams) (string, error) {
		t.Helper()
		s, err := NewService(m, deps)
		if err != nil {
			t.Fatal(err)
		}
		p.Names = []string{"hook"}
		raw, _ := json.Marshal(p)
		out, err := s.Handle(context.Background(), "secret.resolve", raw)
		if err != nil {
			return "", err
		}
		return out.(protocol.SecretResolveResult).Values["hook"], nil
	}
	for _, c := range []struct {
		p    protocol.SecretResolveParams
		want string
	}{
		{protocol.SecretResolveParams{ScopeID: "eng"}, "resolved eng/"},
		{protocol.SecretResolveParams{ScopeID: "eng", Connection: "app"}, "resolved eng/app"},
		{protocol.SecretResolveParams{ScopeID: "eng", Delivery: true}, "held eng/"},
		{protocol.SecretResolveParams{ScopeID: "eng", Connection: "app", Delivery: true}, "held eng/app"},
		{protocol.SecretResolveParams{ScopeID: "eng", Binding: "run"}, "binding"},
		{protocol.SecretResolveParams{ScopeID: "eng", Binding: "run", Delivery: true}, ""},
		{protocol.SecretResolveParams{ScopeID: "eng", Connection: "app", ProbeGrant: "g", Delivery: true}, ""},
		{protocol.SecretResolveParams{ScopeID: "ops", Delivery: true}, ""},
	} {
		got, err := resolve(c.p)
		if got != c.want || (err != nil) != (c.want == "") {
			t.Errorf("%+v: %q, %v, want %q", c.p, got, err, c.want)
		}
	}
	// A host that holds nothing resolves each.
	deps.DeliverySecrets = nil
	if got, err := resolve(protocol.SecretResolveParams{ScopeID: "eng", Delivery: true}); err != nil || got != "resolved eng/" {
		t.Errorf("with none held: %q, %v", got, err)
	}
}
