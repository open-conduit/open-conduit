package claudecode_test

import (
	"fmt"
	"testing"
	"time"
)

// TestUsageSaysHowItIsPaidFor (#1339): a plan's cost is an estimate nobody is
// charged, and a key's isn't. A login may be either, so it is a plan's only once
// the turn is told of the plan's limits.
func TestUsageSaysHowItIsPaidFor(t *testing.T) {
	provider := func(secret string) map[string]any {
		p := map[string]any{"base_url": "https://router.example/api"}
		if secret != "" {
			p["auth_token_secret"] = secret
		}
		return map[string]any{"provider": p}
	}
	for name, c := range map[string]struct {
		config map[string]any
		told   bool
		want   string
	}{
		"an API key":                   {map[string]any{"secret_env": map[string]string{"claude": "ANTHROPIC_API_KEY"}}, false, "metered"},
		"a plan's token":               {map[string]any{"secret_env": map[string]string{"claude": "CLAUDE_CODE_OAUTH_TOKEN"}}, false, "plan"},
		"a provider with a key":        {provider("claude"), false, "metered"},
		"a provider that needs no key": {provider(""), false, ""},
		"a login":                      {nil, false, ""},
		"a login told of its plan":     {nil, true, "plan"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.mode("review")
			line := noPlan
			if c.told {
				line = weekEvent(h.clock.Now().Add(time.Hour), h.clock.Now())
			}
			extra := map[string]any{"env": map[string]string{"FAKE_DIR": h.fake, "FAKE_PLAN": line}}
			for k, v := range c.config {
				extra[k] = v
			}
			r, _ := h.request("work/1", "exec-1", 1, extra)
			r.Context.Secrets = map[string]string{"claude": "credential-1"}
			want := map[string]string{"model": "claude-x", "price": "agent"}
			if c.want != "" {
				want["billing"] = c.want
			}
			if u := h.run(h.executor(), r).Usage; fmt.Sprint(u.Attribution) != fmt.Sprint(want) || u.Cost == nil {
				t.Fatalf("attribution %v with cost %v, want %v", u.Attribution, u.Cost, want)
			}
		})
	}
}
