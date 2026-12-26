package claudecode_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/claudecode"
)

// TestUsageLimitIsReported: a turn the limit stopped says so with the reset
// claude gave and the model family it is on, and refuses nothing else: which
// Work the account's limit holds is the host's to say (#1404).
func TestUsageLimitIsReported(t *testing.T) {
	h := newHarness(t)
	reset := h.clock.Now().Add(time.Hour).Truncate(time.Second)
	h.mode("limit")
	e := h.executor()
	cfg := map[string]any{"env": map[string]string{"FAKE_DIR": h.fake, "FAKE_RESET": strconv.FormatInt(reset.Unix(), 10), "FAKE_LIMIT": "seven_day_opus"}}
	r, _ := h.request("work/l", "exec-l-1", 1, cfg)
	res := h.run(e, r)
	if res.Outcome.Kind != domain.OutcomeFailed || res.Limit == nil || res.Limit.ResetsAt == nil || !res.Limit.ResetsAt.Equal(reset) || res.Limit.Class != "opus" {
		t.Fatalf("limit result %+v limit %+v", res.Outcome, res.Limit)
	}
	// A host that knows no limits still gets when to try again.
	if res.RetryHint == nil || res.RetryHint.ResetAt == nil || !res.RetryHint.ResetAt.Equal(reset.Add(2*time.Minute)) {
		t.Fatalf("limit hint %+v", res.RetryHint)
	}
	if d := dataOf(t, res); d.Reason != "usage_limit" || !d.Limited {
		t.Fatalf("limit data %+v", d)
	}
	h.mode("review")
	r2, _ := h.request("work/m", "exec-m-1", 1, cfg)
	if other := h.run(e, r2); other.Outcome.Kind != domain.OutcomeHandoff {
		t.Fatalf("another Work's turn was refused: %+v", other.Outcome)
	}
}

// TestALimitedTurnCarriesOnInItsSession: however long the limit or the outage
// lasted and however large the session, the turn after it resumes the session it
// stopped in, rather than starting again from a note written before it. An
// ordinary failure's next turn still follows cold_turns.
func TestALimitedTurnCarriesOnInItsSession(t *testing.T) {
	for _, mode := range []string{"limit", "overloaded", "error"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			e := h.executor()
			turn := func(n int, mode string) string {
				h.mode(mode)
				r, _ := h.request("work/s", "exec-s-"+strconv.Itoa(n), 1, nil)
				h.run(e, r)
				return h.store.record(t, "work/s")["session"].(string)
			}
			session := turn(1, "review")
			turn(2, mode)
			h.clock.Advance(5 * 24 * time.Hour)
			after := turn(3, "review")
			if (after == session) != (mode != "error") {
				t.Fatalf("after a turn that ended in %s, session %s then %s", mode, session, after)
			}
			if mode == "error" {
				return
			}
			if inv := h.invocations(); !strings.Contains(inv[2], "session="+session+" resume=1") {
				t.Fatalf("the turn after the limit didn't resume: %v", inv)
			}
			// Once a turn has ended, a cold one starts afresh again.
			h.clock.Advance(5 * 24 * time.Hour)
			if again := turn(4, "review"); again == session {
				t.Fatal("a cold turn resumed after the limit was over")
			}
		})
	}
}

func accountRequest(config string, secrets map[string]string) extension.AccountRequest {
	return extension.AccountRequest{Config: domain.Payload{Data: json.RawMessage(config)}, Secrets: secrets, Key: []byte("host key")}
}

func TestAccountConformance(t *testing.T) {
	e := newHarness(t).executor()
	const first, second = "sk-ant-first-0123456789", "sk-ant-second-0123456789"
	for name, config := range map[string]string{
		"secret":   `{"secret_env":{"claude-key":"ANTHROPIC_API_KEY"}}`,
		"provider": `{"provider":{"base_url":"https://openrouter.ai/api","auth_token_secret":"claude-key"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			conformance.RunAccount(t, conformance.AccountFixture{
				Executor:    e,
				Binding:     accountRequest(config, map[string]string{"claude-key": first}),
				Replaced:    accountRequest(config, map[string]string{"claude-key": second}),
				Credentials: []string{first, second},
			})
		})
	}
}

// TestAccountIsTheCredentialClaudePrefers: a binding's account is the
// credential claude would use of those it is given, and is named by the secret
// that gives it.
func TestAccountIsTheCredentialClaudePrefers(t *testing.T) {
	h := newHarness(t)
	e := h.executor()
	ask := func(r extension.AccountRequest) extension.Account {
		t.Helper()
		a, err := e.Account(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	login := ask(accountRequest(`{"model":"opus"}`, nil))
	if login.Name != "Claude login" || login.Agent != "Claude Code" || login.Class != "opus" {
		t.Fatalf("a binding with no credential signs in with %+v", login)
	}
	key := ask(accountRequest(`{"secret_env":{"api":"ANTHROPIC_API_KEY"}}`, map[string]string{"api": "sk-1"}))
	token := ask(accountRequest(`{"secret_env":{"plan":"CLAUDE_CODE_OAUTH_TOKEN"}}`, map[string]string{"plan": "oat-1"}))
	both := ask(accountRequest(`{"secret_env":{"plan":"CLAUDE_CODE_OAUTH_TOKEN","api":"ANTHROPIC_API_KEY"}}`, map[string]string{"plan": "oat-1", "api": "sk-1"}))
	if key.Name != "api" || token.Name != "plan" || both != key {
		t.Fatalf("key %+v token %+v both %+v", key, token, both)
	}
	if login.ID == key.ID || key.ID == token.ID || login.ID == token.ID {
		t.Fatal("two credentials share an account")
	}
	router := ask(accountRequest(`{"provider":{"base_url":"https://openrouter.ai/api","auth_token_secret":"api"}}`, map[string]string{"api": "sk-1"}))
	if router.ID == key.ID || router.Name != "api" {
		t.Fatalf("the same key at another endpoint is %+v", router)
	}
	local := ask(accountRequest(`{"provider":{"base_url":"http://localhost:11434"}}`, nil))
	if local.Name != "localhost:11434" || local.ID == login.ID {
		t.Fatalf("a provider that needs no token is %+v", local)
	}
	passed := accountRequest(`{"pass_env":["ANTHROPIC_API_KEY"]}`, nil)
	passed.HostEnv = map[string]string{"ANTHROPIC_API_KEY": "sk-1"}
	if a := ask(passed); a.ID != key.ID || a.Name != "ANTHROPIC_API_KEY" {
		t.Fatalf("the same key from the environment is %+v, want account %s", a, key.ID)
	}
	if a := ask(accountRequest(`{"env":{"CLAUDE_CODE_USE_BEDROCK":"1","AWS_REGION":"eu-west-1"}}`, nil)); a.Name != "Amazon Bedrock" || a.ID == login.ID {
		t.Fatalf("a cloud provider's binding is %+v", a)
	}
	// In a container the host's login isn't there.
	contained := accountRequest(`{}`, nil)
	contained.Container = true
	if _, err := e.Account(context.Background(), contained); !errors.Is(err, extension.ErrNoAccount) {
		t.Fatalf("a container binding with no credential: %v", err)
	}
	if _, err := e.Account(context.Background(), accountRequest(`{"nope":1}`, nil)); !errors.Is(err, extension.ErrNoAccount) {
		t.Fatalf("an invalid config: %v", err)
	}
}

// TestLoginAccountIsTheOneSignedIn: signing in again as the same account
// changes nothing, and as another is another account, however the tokens
// rotate.
func TestLoginAccountIsTheOneSignedIn(t *testing.T) {
	h := newHarness(t)
	e := h.executorWith(func(*claudecode.Options) {})
	signIn := func(account, token string) string {
		t.Helper()
		state := `{"oauthAccount":{"accountUuid":"` + account + `","organizationUuid":"org-1"},"numStartups":` + strconv.Itoa(len(token)) + `}`
		if err := os.WriteFile(filepath.Join(h.config, ".claude.json"), []byte(state), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(h.config, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"`+token+`"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		a, err := e.Account(context.Background(), accountRequest(`{}`, nil))
		if err != nil || a.Name != "Claude login" || strings.Contains(a.ID, account) {
			t.Fatalf("%+v %v", a, err)
		}
		return a.ID
	}
	first := signIn("account-one", "token-a")
	if again := signIn("account-one", "token-refreshed"); again != first {
		t.Fatal("a refreshed token reads as another account")
	}
	if other := signIn("account-two", "token-b"); other == first {
		t.Fatal("another login reads as the same account")
	}
}
