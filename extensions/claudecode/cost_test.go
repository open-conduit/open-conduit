package claudecode_test

import (
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extensions/claudecode"
)

// TestProviderTurnCostsWhatTheProviderLists (#1949): a turn on a provider's model
// claude has no price for costs its tokens at the provider's prices, a resumed
// one only its own; and it has no cost, not claude's guess, when the provider
// lists no prices.
func TestProviderTurnCostsWhatTheProviderLists(t *testing.T) {
	h := newHarness(t)
	script := strings.Replace(fakeClaude, `"modelUsage":{"claude-x":{`, `"modelUsage":{"z-ai/glm-5.4":{"costBasis":"unknown",`, 1)
	if script == fakeClaude {
		t.Fatal("the fake's result has changed")
	}
	if err := os.WriteFile(h.binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	asked := 0
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/models" {
			http.NotFound(w, r)
			return
		}
		asked++
		if r.Header.Get("Authorization") != "" {
			t.Error("the provider's key was sent to ask for its prices")
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"z-ai/glm-5.4","pricing":{"prompt":"0.0000014","completion":"0.0000044","input_cache_read":"0.00000026"}}]}`))
	}))
	defer provider.Close()
	e := h.executorWith(func(o *claudecode.Options) { o.HTTP = provider.Client() })
	bind := func(base string) map[string]any {
		return map[string]any{"model": "z-ai/glm-5.4", "provider": map[string]string{"base_url": base, "auth_token_secret": "or"}}
	}
	const want = 13*1.4e-6 + 5*4.4e-6 + 100*2.6e-7
	for i, id := range []string{"exec-1", "exec-2"} {
		r, _ := h.request("work/1", id, uint64(i+1), bind(provider.URL+"/api"))
		r.Context.Secrets = map[string]string{"or": "sk-or-secret"}
		res := h.run(e, r)
		if res.Outcome.Kind == domain.OutcomeFailed {
			t.Fatalf("turn failed: %+v", res.Outcome)
		}
		u := res.Usage
		if u.Cost == nil || math.Abs(*u.Cost-want) > 1e-12 || u.Currency != "USD" || u.Attribution["price"] != "provider" || u.Attribution["billing"] != "metered" || u.Attribution["model"] != "z-ai/glm-5.4" {
			t.Errorf("turn %d: cost %v %v, want %g at the provider's prices", i+1, u.Cost, u.Attribution, want)
		}
	}
	if asked != 1 {
		t.Errorf("the provider was asked for its prices %d times", asked)
	}
	r, _ := h.request("work/2", "exec-3", 1, bind(provider.URL+"/elsewhere"))
	r.Context.Secrets = map[string]string{"or": "sk-or-secret"}
	u := h.run(e, r).Usage
	if u.Cost != nil || u.Currency != "" || u.Attribution["price"] != "" || u.InputTokens == nil || *u.InputTokens != 113 {
		t.Errorf("a turn nobody can price: %+v", u)
	}
}
