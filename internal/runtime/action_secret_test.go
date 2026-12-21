package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
)

type secretActions struct {
	list []extension.Action
	err  error
}

func (p secretActions) Actions(context.Context, extension.ActionTarget) ([]extension.Action, error) {
	return p.list, p.err
}

func (secretActions) Invoke(context.Context, extension.ActionCall) (extension.ActionPlan, error) {
	return extension.ActionPlan{}, nil
}

// An action asking for a secret takes only the secret's name, so a value
// can't reach the provider or an Event from any surface. The plain action
// is the negative control: its input is untouched.
func TestSecretActionRefusesAValue(t *testing.T) {
	const canary = "canary-secret-value"
	p := secretActions{list: []extension.Action{{ID: "give", Label: "Token", Prompt: "Paste", Secret: "gh_token"}, {ID: "say", Label: "Say", Prompt: "Text"}}}
	ctx := context.Background()
	err := refuseInput(ctx, p, extension.ActionCall{Action: "give", Input: canary})
	var oe *extension.OperationError
	if !errors.As(err, &oe) || oe.Code != "secret_in_input" || strings.Contains(err.Error(), canary) {
		t.Fatalf("a value as input: %v", err)
	}
	if err := refuseInput(ctx, p, extension.ActionCall{Action: "give", Input: "gh_token"}); err != nil {
		t.Fatalf("the name as input: %v", err)
	}
	if err := refuseInput(ctx, p, extension.ActionCall{Action: "say", Input: canary}); err != nil {
		t.Fatalf("a plain action: %v", err)
	}
	if err := refuseInput(ctx, secretActions{err: errors.New("down")}, extension.ActionCall{Action: "give", Input: canary}); err == nil {
		t.Fatal("a provider that can't list must fail closed")
	}
}

// An opening message reaches only an action that takes one: any other
// provider would drop the person's words unseen.
func TestOpeningOnlyForAnActionThatTakesOne(t *testing.T) {
	p := secretActions{list: []extension.Action{{ID: "start", Label: "Start", Opening: "What do you want?"}, {ID: "say", Label: "Say", Prompt: "Text"}, {ID: "give", Label: "Token", Prompt: "Paste", Secret: "gh_token", Opening: "Why?"}}}
	ctx := context.Background()
	if err := refuseInput(ctx, p, extension.ActionCall{Action: "start", Opening: "Set up acme/web"}); err != nil {
		t.Fatalf("an action that takes one: %v", err)
	}
	for _, c := range []extension.ActionCall{{Action: "say", Opening: "hello"}, {Action: "give", Input: "gh_token", Opening: "hello"}, {Action: "gone", Opening: "hello"}} {
		var oe *extension.OperationError
		if err := refuseInput(ctx, p, c); !errors.As(err, &oe) || oe.Code != "opening_not_taken" {
			t.Fatalf("%s: %v, want opening_not_taken", c.Action, err)
		}
	}
}
