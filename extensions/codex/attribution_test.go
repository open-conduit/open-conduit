package codex_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// turnContext is the line codex's session file gets as each turn starts.
func turnContext(at time.Time, model string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"turn_context","payload":{"cwd":"/w","model":%q}}`, at.Format("2006-01-02T15:04:05.000Z"), model)
}

// TestUsageNamesTheModelAndHowItIsPaidFor (#1339): the model is the one codex
// says the turn ran on, else the binding's, and the sign-in says whether tokens
// are paid for. What can't be told is left out.
func TestUsageNamesTheModelAndHowItIsPaidFor(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	key := map[string]any{"secret_env": map[string]string{"openai": "CODEX_API_KEY"}}
	provider := func(secret string) map[string]any {
		return map[string]any{"provider": map[string]any{"id": "router", "base_url": "https://router.example/v1", "api_key_secret": secret}}
	}
	with := func(m map[string]any, k string, v any) map[string]any {
		out := map[string]any{k: v}
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	for name, c := range map[string]struct {
		config  map[string]any
		login   string
		rollout string
		want    map[string]string
	}{
		"nothing said":                 {nil, "", "", nil},
		"the binding's model":          {with(key, "model", "gpt-set"), "", "", map[string]string{"model": "gpt-set", "billing": "metered"}},
		"codex's default":              {key, "", turnContext(now, "gpt-default"), map[string]string{"model": "gpt-default", "billing": "metered"}},
		"an earlier turn's model":      {key, "", turnContext(now.Add(-time.Hour), "gpt-old"), map[string]string{"billing": "metered"}},
		"a ChatGPT login":              {nil, `{"tokens":{"account_id":"acct-1"}}`, "", map[string]string{"billing": "plan"}},
		"a login that kept a key":      {nil, `{"OPENAI_API_KEY":"sk-1"}`, "", map[string]string{"billing": "metered"}},
		"a login told of its plan":     {nil, "", rollout(now, planLimits(`"codex"`, 1, 2, now.Add(time.Hour))), map[string]string{"billing": "plan"}},
		"a provider with a key":        {provider("openai"), "", "", map[string]string{"billing": "metered"}},
		"a provider that needs no key": {provider(""), "", "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.clock = &now
			home := filepath.Join(f.fake, "home")
			if err := os.MkdirAll(home, 0o700); err != nil {
				t.Fatal(err)
			}
			if c.login != "" {
				if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(c.login), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			r := request("work-1", "exec-1", f.config(c.config, map[string]string{"CODEX_HOME": home, "FAKE_ROLLOUT": c.rollout}))
			r.Context.Secrets = map[string]string{"openai": "sk-1"}
			sameAttribution(t, run(t, f.executor(), r).Usage, c.want)
		})
	}
}

func sameAttribution(t *testing.T, u extension.Usage, want map[string]string) {
	t.Helper()
	if fmt.Sprint(u.Attribution) != fmt.Sprint(want) || len(u.Amounts()) == 0 {
		t.Fatalf("attribution %v of %v, want %v", u.Attribution, u.Amounts(), want)
	}
}
