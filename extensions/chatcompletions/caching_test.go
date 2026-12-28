package chatcompletions_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extensions/chatcompletions"
)

// sendTo sends every request to one server, whatever host it names and
// wherever its API is there.
type sendTo struct{ server *url.URL }

func (s sendTo) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.URL.Path = s.server.Scheme, s.server.Host, strings.TrimPrefix(r.URL.Path, "/api")
	return http.DefaultTransport.RoundTrip(r)
}

// TestAsksForCaching (#1986): each request for a Claude model on OpenRouter asks
// for its prompt to be cached, which OpenRouter otherwise doesn't do; the
// binding's own cache_control stands; and nothing else is sent a field it may
// not know.
func TestAsksForCaching(t *testing.T) {
	const router, ephemeral = "https://openrouter.ai/api/v1", `{"type":"ephemeral"}`
	for name, tc := range map[string]struct {
		base, model string
		request     map[string]any
		want        string
	}{
		"Claude on OpenRouter":          {router, "anthropic/claude-opus-5.6", nil, ephemeral},
		"its latest Claude":             {router, "~anthropic/claude-sonnet-latest", nil, ephemeral},
		"Claude on a regional endpoint": {"https://eu.openrouter.ai/api/v1", "anthropic/claude-opus-5.6", nil, ephemeral},
		"the binding's own":             {router, "anthropic/claude-opus-5.6", map[string]any{"cache_control": map[string]string{"type": "ephemeral", "ttl": "1h"}}, `{"ttl":"1h","type":"ephemeral"}`},
		"another model there":           {router, "openai/gpt-5.2", nil, ""},
		"Claude somewhere else":         {"https://gateway.example.com/v1", "anthropic/claude-opus-5.6", nil, ""},
		"a host that only looks alike":  {"https://notopenrouter.ai/api/v1", "anthropic/claude-opus-5.6", nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t,
				calls([3]string{"c1", "notes_lookup", `{"id":"a"}`}),
				calls([3]string{"c2", "declare_outcome", `{"kind":"completed","summary":"done"}`}))
			server, err := url.Parse(h.ep.url())
			if err != nil {
				t.Fatal(err)
			}
			h.e, err = chatcompletions.New(chatcompletions.Options{Store: h.store, HTTPClient: &http.Client{Transport: sendTo{server}},
				Dial: func(string, string) (chatcompletions.Toolbelt, error) { return h.belt, nil }})
			if err != nil {
				t.Fatal(err)
			}
			config := map[string]any{"base_url": tc.base, "model": tc.model}
			if tc.request != nil {
				config["request"] = tc.request
			}
			res := h.run(h.request(config))
			got := h.ep.requests()
			if len(got) != 2 {
				t.Fatalf("%d requests, want 2: %+v", len(got), res.Outcome)
			}
			for i, r := range got {
				if string(r.Body["cache_control"]) != tc.want {
					t.Fatalf("request %d: cache_control %s, want %q", i+1, r.Body["cache_control"], tc.want)
				}
			}
		})
	}
}
