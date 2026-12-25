package chatcompletions_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extensions/chatcompletions"
	"github.com/open-conduit/open-conduit/protocol"
)

// TestAuthCheckPublicModelList: a provider whose model list answers any
// key can't vouch for one there. OpenRouter is asked GET <base_url>/key,
// which refuses an unknown key; any other endpoint whose list answers
// a made-up key too reports the key not_checked, never ok.
func TestAuthCheckPublicModelList(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	// Both providers list their models to anyone; only OpenRouter's /key
	// looks at the key.
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Host+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/key") && r.Header.Get("Authorization") != "Bearer sk-good" {
			http.Error(w, `{"error":{"message":"User not found.","code":401}}`, http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(api.Close)
	client := routed(api.URL)
	keys := map[string]string{"good": "sk-good", "wrong": "sk-wrong", "other": "sk-any"}
	b := func(name, base string) protocol.CheckBinding {
		raw, _ := json.Marshal(map[string]any{"base_url": base, "model": "m", "api_key_secret": "key"})
		return protocol.CheckBinding{Name: name, Executor: chatcompletions.Name, Config: raw, SecretNames: []string{"key"}}
	}
	cfg := protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "eng", Bindings: []protocol.CheckBinding{
		b("good", "https://openrouter.ai/api/v1"), b("wrong", "https://OpenRouter.ai/api/v1"), b("other", "https://models.example/v1"),
	}}}}
	got := chatcompletions.CheckAuth(context.Background(), cfg, chatcompletions.AuthOptions{
		HTTP: client,
		Secrets: func(_ context.Context, _ domain.ID, binding string, _ []string) (map[string]string, error) {
			return map[string]string{"key": keys[binding]}, nil
		},
	})
	want := []string{
		"eng/good: ok (openrouter.ai, api_key_secret, spending limit not known)",
		"eng/wrong: unauthorised (OpenRouter.ai, api_key_secret)",
		"eng/other: not_checked (models.example, api_key_secret, the model list takes any key)",
	}
	if got.OK || got.Status != "fail" || got.Code != "unauthorised" || !slices.Equal(got.Items, want) {
		t.Fatalf("check %+v\nwant items %q", got, want)
	}
	if want := []string{
		"models.example /v1/models Bearer open-conduit-doctor-not-a-key", "models.example /v1/models Bearer sk-any",
		"openrouter.ai /api/v1/key Bearer sk-good", "openrouter.ai /api/v1/key Bearer sk-wrong",
	}; !slices.Equal(sorted(lower(seen)), want) {
		t.Errorf("requests %q, want %q", sorted(lower(seen)), want)
	}
}

// routed is a client whose every request reaches the fake at base whatever
// host it names, keeping the name it was sent to.
func routed(base string) *http.Client {
	target, _ := url.Parse(base)
	return &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.Host = r.URL.Host
		r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
		return http.DefaultTransport.RoundTrip(r)
	})}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func lower(s []string) []string {
	out := make([]string, len(s))
	for i, v := range s {
		host, rest, _ := strings.Cut(v, " ")
		out[i] = strings.ToLower(host) + " " + rest
	}
	return out
}

func sorted(s []string) []string { s = slices.Clone(s); slices.Sort(s); return s }
