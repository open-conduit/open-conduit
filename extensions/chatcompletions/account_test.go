package chatcompletions_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/chatcompletions"
)

func TestAccountConformance(t *testing.T) {
	e := &chatcompletions.Executor{}
	const first, second = "sk-or-first-0123456789", "sk-or-second-0123456789"
	ask := func(config string, secrets map[string]string) extension.AccountRequest {
		return extension.AccountRequest{Config: domain.Payload{Data: json.RawMessage(config)}, Secrets: secrets, Key: []byte("host key")}
	}
	keyed := `{"base_url":"https://openrouter.ai/api/v1","model":"m","api_key_secret":"router"}`
	conformance.RunAccount(t, conformance.AccountFixture{
		Executor:    e,
		Binding:     ask(keyed, map[string]string{"router": first}),
		Replaced:    ask(keyed, map[string]string{"router": second}),
		Credentials: []string{first, second},
	})
	if a, err := e.Account(context.Background(), ask(`{"base_url":"http://localhost:11434/v1","model":"m"}`, nil)); err != nil || a.Name != "localhost:11434" {
		t.Fatalf("an endpoint that needs no key: %+v %v", a, err)
	}
	if _, err := e.Account(context.Background(), ask(keyed, nil)); !errors.Is(err, extension.ErrNoAccount) {
		t.Fatalf("a key that didn't resolve: %v", err)
	}
}
