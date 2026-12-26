package antigravity_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

const (
	usedUpText = "You have exhausted your quota on this model."
	awayText   = "There was a network issue connecting to the server, please try again."
)

// TestALimitedTurnCarriesOnInItsConversation: however long a used-up plan or an
// outage lasted, the turn after it resumes the conversation it stopped in. An
// ordinary failure's next turn still follows cold_turns.
func TestALimitedTurnCarriesOnInItsConversation(t *testing.T) {
	t.Parallel()
	for _, fail := range []string{usedUpText, awayText, "model refused"} {
		t.Run(fail, func(t *testing.T) {
			f := newFixture(t)
			now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
			f.clock = &now
			e := f.executor()
			run(t, e, request("work-s", "exec-s-1", f.config(nil, nil)))
			run(t, e, request("work-s", "exec-s-2", f.config(nil, map[string]string{"FAKE_FAIL": fail})))
			now = now.Add(5 * 24 * time.Hour)
			run(t, e, request("work-s", "exec-s-3", f.config(nil, nil)))
			if resumed := resumes(f.read("call-3")) != ""; resumed != (fail != "model refused") {
				t.Fatalf("resumed %v after %q:\n%s", resumed, fail, f.read("call-3"))
			}
		})
	}
}

func accountRequest(config string, secrets map[string]string) extension.AccountRequest {
	return extension.AccountRequest{Config: domain.Payload{Data: json.RawMessage(config)}, Secrets: secrets, Key: []byte("host key")}
}

func TestAccountConformance(t *testing.T) {
	const first, second = "key-first-0123456789", "key-second-0123456789"
	const config = `{"secret_env":{"gemini":"GEMINI_API_KEY"}}`
	conformance.RunAccount(t, conformance.AccountFixture{
		Executor:    newFixture(t).executor(),
		Binding:     accountRequest(config, map[string]string{"gemini": first}),
		Replaced:    accountRequest(config, map[string]string{"gemini": second}),
		Credentials: []string{first, second},
	})
}

// TestAccountIsWhatTheCLISignsInWith: the key a binding gives, at the endpoint
// it is sent to, else the sign-in of the CLI's home, which is never read. A
// container has no sign-in, and Google Cloud's credentials name no account
// here.
func TestAccountIsWhatTheCLISignsInWith(t *testing.T) {
	e := newFixture(t).executor()
	ask := func(r extension.AccountRequest) extension.Account {
		t.Helper()
		a, err := e.Account(context.Background(), r)
		if err != nil || a.Agent != "Antigravity" {
			t.Fatalf("%+v %v", a, err)
		}
		return a
	}
	login, other := ask(accountRequest(`{"env":{"HOME":"/srv/a"}}`, nil)), ask(accountRequest(`{"env":{"HOME":"/srv/b"}}`, nil))
	if login.Name != "Antigravity login" || login.ID == other.ID {
		t.Fatalf("logins %+v and %+v", login, other)
	}
	key := ask(accountRequest(`{"secret_env":{"gemini":"GEMINI_API_KEY"},"env":{"HOME":"/srv/a"}}`, map[string]string{"gemini": "key-1"}))
	if key.Name != "gemini" || key.ID == login.ID {
		t.Fatalf("a binding with a key signs in with %+v", key)
	}
	if elsewhere := ask(accountRequest(`{"secret_env":{"gemini":"GEMINI_API_KEY"},"env":{"GOOGLE_GEMINI_BASE_URL":"https://gemini.example.com"}}`, map[string]string{"gemini": "key-1"})); elsewhere.ID == key.ID {
		t.Fatal("the same key at another endpoint reads as the same account")
	}
	daemons := accountRequest(`{}`, nil)
	daemons.HostEnv = map[string]string{"GEMINI_API_KEY": "key-1"}
	if a := ask(daemons); a.ID != key.ID || a.Name != "GEMINI_API_KEY" {
		t.Fatalf("the same key from the daemon's environment is %+v, want account %s", a, key.ID)
	}
	contained := accountRequest(`{}`, nil)
	contained.Container = true
	for _, r := range []extension.AccountRequest{contained, accountRequest(`{"env":{"AGY_ADC_AUTH":"true"}}`, nil), accountRequest(`{"nope":1}`, nil)} {
		if _, err := e.Account(context.Background(), r); !errors.Is(err, extension.ErrNoAccount) {
			t.Fatalf("%s: %v, want ErrNoAccount", r.Config.Data, err)
		}
	}
}
