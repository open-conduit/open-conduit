package codex_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

const usageLimitText = "You've hit your usage limit. Try again later."

const awayText = "unexpected status 503 Service Unavailable: down, url: http://127.0.0.1/v1/responses"

// TestUsageLimitReset: the reset is the last one of the plan's windows that
// are used up, as codex's session file gives them, and absent when the file
// names none still to come (#1404).
func TestUsageLimitReset(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	soon, later, past := now.Add(2*time.Hour), now.Add(70*time.Hour), now.Add(-time.Minute)
	window := func(used float64, at time.Time) string {
		return fmt.Sprintf(`{"used_percent":%v,"window_minutes":300,"resets_at":%d}`, used, at.Unix())
	}
	for _, c := range []struct {
		name, limits string
		want         *time.Time
	}{
		{"no session file", "", nil},
		{"the short window", `{"primary":` + window(100, soon) + `,"secondary":` + window(40, later) + `}`, &soon},
		{"the weekly window", `{"primary":` + window(12.5, soon) + `,"secondary":` + window(100, later) + `}`, &later},
		{"both", `{"primary":` + window(100, soon) + `,"secondary":` + window(100, later) + `}`, &later},
		{"neither used up", `{"primary":` + window(99, soon) + `,"secondary":null}`, nil},
		{"already reset", `{"primary":` + window(100, past) + `}`, nil},
		{"no windows", `{"primary":null,"secondary":null}`, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.clock = &now
			env := map[string]string{"CODEX_HOME": filepath.Join(f.fake, "home"), "FAKE_FAIL": usageLimitText, "FAKE_LIMITS": c.limits}
			res := run(t, f.executor(), request("work-l", "exec-l", f.config(nil, env)))
			if res.Outcome.Kind != domain.OutcomeFailed || res.Limit == nil || res.RetryHint == nil {
				t.Fatalf("%+v limit %+v hint %+v", res.Outcome, res.Limit, res.RetryHint)
			}
			for _, got := range []*time.Time{res.Limit.ResetsAt, res.RetryHint.ResetAt} {
				if (got == nil) != (c.want == nil) || got != nil && !got.Equal(*c.want) {
					t.Fatalf("resets at %v, want %v", got, c.want)
				}
			}
		})
	}
	// Any other failure is no limit, whatever the file says.
	f := newFixture(t)
	f.clock = &now
	res := run(t, f.executor(), request("work-e", "exec-e", f.config(nil, map[string]string{"CODEX_HOME": filepath.Join(f.fake, "home"), "FAKE_FAIL": "model refused", "FAKE_LIMITS": `{"primary":` + window(100, soon) + `}`})))
	if res.Limit != nil || res.RetryHint != nil {
		t.Fatalf("an ordinary failure is a limit: %+v %+v", res.Limit, res.RetryHint)
	}
}

// TestALimitedTurnCarriesOnInItsThread: however long the limit or the outage
// lasted, the turn after it resumes the thread it stopped in. An ordinary
// failure's next turn still follows cold_turns.
func TestALimitedTurnCarriesOnInItsThread(t *testing.T) {
	for _, fail := range []string{usageLimitText, awayText, "model refused"} {
		t.Run(fail, func(t *testing.T) {
			f := newFixture(t)
			now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
			f.clock = &now
			if err := os.WriteFile(filepath.Join(f.fake, "context"), []byte("1000"), 0o600); err != nil {
				t.Fatal(err)
			}
			home := map[string]string{"CODEX_HOME": filepath.Join(f.fake, "home")}
			failing := map[string]string{"CODEX_HOME": home["CODEX_HOME"], "FAKE_FAIL": fail}
			e := f.executor()
			run(t, e, request("work-s", "exec-s-1", f.config(nil, home)))
			run(t, e, request("work-s", "exec-s-2", f.config(nil, failing)))
			now = now.Add(5 * 24 * time.Hour)
			run(t, e, request("work-s", "exec-s-3", f.config(nil, home)))
			if resumed := strings.HasPrefix(f.read("call-3"), "exec\nresume\n"); resumed != (fail != "model refused") {
				t.Fatalf("resumed %v after %q:\n%s", resumed, fail, f.read("call-3"))
			}
		})
	}
}

func accountRequest(config string, secrets map[string]string) extension.AccountRequest {
	return extension.AccountRequest{Config: domain.Payload{Data: json.RawMessage(config)}, Secrets: secrets, Key: []byte("host key")}
}

func TestAccountConformance(t *testing.T) {
	e := newFixture(t).executor()
	const first, second = "sk-proj-first-0123456789", "sk-proj-second-0123456789"
	for name, config := range map[string]string{
		"secret":   `{"secret_env":{"openai":"CODEX_API_KEY"}}`,
		"provider": `{"provider":{"id":"openrouter","base_url":"https://openrouter.ai/api/v1","api_key_secret":"openai"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			conformance.RunAccount(t, conformance.AccountFixture{
				Executor:    e,
				Binding:     accountRequest(config, map[string]string{"openai": first}),
				Replaced:    accountRequest(config, map[string]string{"openai": second}),
				Credentials: []string{first, second},
			})
		})
	}
}

// TestAccountIsWhatCodexSignsInWith: the key a binding gives, else the login
// in codex's home, told by the ChatGPT account and person it names.
func TestAccountIsWhatCodexSignsInWith(t *testing.T) {
	f := newFixture(t)
	e := f.executor()
	home := filepath.Join(f.fake, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	ask := func(r extension.AccountRequest) extension.Account {
		t.Helper()
		a, err := e.Account(context.Background(), r)
		if err != nil || a.Agent != "Codex" {
			t.Fatalf("%+v %v", a, err)
		}
		return a
	}
	atHome := `{"env":{"CODEX_HOME":"` + home + `"}}`
	signIn := func(account, person, token string) string {
		t.Helper()
		claims := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + person + `","iat":` + fmt.Sprint(len(token)) + `}`))
		auth := `{"OPENAI_API_KEY":null,"tokens":{"account_id":"` + account + `","access_token":"` + token + `","id_token":"h.` + claims + `.s"}}`
		if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(auth), 0o600); err != nil {
			t.Fatal(err)
		}
		a := ask(accountRequest(atHome, nil))
		if a.Name != "Codex login" {
			t.Fatalf("a login is named %q", a.Name)
		}
		return a.ID
	}
	first := signIn("team", "ann", "token-a")
	if signIn("team", "ann", "token-refreshed") != first {
		t.Fatal("a refreshed token reads as another account")
	}
	if signIn("team", "bob", "token-b") == first || signIn("other", "ann", "token-c") == first {
		t.Fatal("another login reads as the same account")
	}
	key := ask(accountRequest(`{"secret_env":{"openai":"CODEX_API_KEY"},"env":{"CODEX_HOME":"`+home+`"}}`, map[string]string{"openai": "sk-1"}))
	if key.Name != "openai" || key.ID == first {
		t.Fatalf("a binding with a key signs in with %+v", key)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if a := ask(accountRequest(atHome, nil)); a.ID != key.ID || a.Name != "Codex login" {
		t.Fatalf("the same key kept by codex login is %+v, want account %s", a, key.ID)
	}
	if local := ask(accountRequest(`{"provider":{"id":"local","base_url":"http://localhost:4000/v1"}}`, nil)); local.Name != "local" {
		t.Fatalf("a provider that needs no key is %+v", local)
	}
	contained := accountRequest(atHome, nil)
	contained.Container = true
	for _, r := range []extension.AccountRequest{contained, accountRequest(`{"extra_args":["-c","model_provider=\"mine\""]}`, nil), accountRequest(`{"nope":1}`, nil)} {
		if _, err := e.Account(context.Background(), r); !errors.Is(err, extension.ErrNoAccount) {
			t.Fatalf("%s: %v, want ErrNoAccount", r.Config.Data, err)
		}
	}
}
