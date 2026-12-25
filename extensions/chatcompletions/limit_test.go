package chatcompletions_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extensions/chatcompletions"
	"github.com/open-conduit/open-conduit/protocol"
)

// keyReply is OpenRouter's reply to GET /key with these limit fields among
// the others it sends, its label showing part of the key.
func keyReply(limits string) string {
	return `{"data":{"label":"sk-or-v1-au7...890","usage":25.5,"is_free_tier":false,"creator_user_id":"user_canary",` +
		`"rate_limit":{"requests":-1,"interval":"1h","note":"canary"},"effective_budget":{"limit_usd":7,"remaining_usd":3}` + limits + `}}`
}

// TestAuthCheckSpendingLimit: chat-completions-auth gives each key's limit
// as data and in words. OpenRouter's null is no limit; a refusal, no reply,
// a reply that can't be read and another provider are unknown, never none;
// the verdict is the status's alone; and nothing else in the reply is
// passed on.
func TestAuthCheckSpendingLimit(t *testing.T) {
	const ok = "ok (openrouter.ai, api_key_secret, "
	cases := []struct {
		name string
		// reply is the body, or what the endpoint does instead: "401",
		// "silent" (it never answers) or "stalls" (its body never ends).
		reply, base string
		item, data  string
	}{
		{name: "monthly", reply: keyReply(`,"limit":20,"limit_remaining":14.5,"limit_reset":"monthly"`),
			item: ok + "limit $20, $14.50 left, resets monthly)", data: `"limit":"set","limit_usd":20,"remaining_usd":14.5,"resets":"monthly"`},
		{name: "for-good", reply: keyReply(`,"limit":0.5,"limit_remaining":0,"limit_reset":null`),
			item: ok + "limit $0.50, $0 left, never resets)", data: `"limit":"set","limit_usd":0.5,"remaining_usd":0,"resets":"never"`},
		{name: "overspent", reply: keyReply(`,"limit":0,"limit_remaining":-0.25,"limit_reset":"daily"`),
			item: ok + "limit $0, -$0.25 left, resets daily)", data: `"limit":"set","limit_usd":0,"remaining_usd":-0.25,"resets":"daily"`},
		{name: "limit-alone", reply: keyReply(`,"limit":20`),
			item: ok + "limit $20)", data: `"limit":"set","limit_usd":20`},
		{name: "odd-period", reply: keyReply(`,"limit":20,"limit_remaining":"sk-or-v1-au7","limit_reset":"sk-or-v1-au7"`),
			item: ok + "limit $20)", data: `"limit":"set","limit_usd":20`},
		{name: "none", reply: keyReply(`,"limit":null,"limit_remaining":null,"limit_reset":null`),
			item: ok + "no spending limit)", data: `"limit":"none"`},
		{name: "absent", reply: keyReply(``), item: ok + "spending limit not known)", data: `"limit":"unknown"`},
		{name: "text", reply: keyReply(`,"limit":"20"`), item: ok + "spending limit not known)", data: `"limit":"unknown"`},
		{name: "negative", reply: keyReply(`,"limit":-1`), item: ok + "spending limit not known)", data: `"limit":"unknown"`},
		{name: "not-json", reply: `<html>sk-or-v1-au7</html>`, item: ok + "spending limit not known)", data: `"limit":"unknown"`},
		{name: "empty", reply: ``, item: ok + "spending limit not known)", data: `"limit":"unknown"`},
		{name: "stalls", reply: "stalls", item: ok + "spending limit not known)", data: `"limit":"unknown"`},
		{name: "silent", reply: "silent", item: "unreachable (openrouter.ai, api_key_secret)", data: `"limit":"unknown"`},
		{name: "refused", reply: "401", item: "unauthorised (openrouter.ai, api_key_secret)", data: `"limit":"unknown"`},
		// Another provider that answers in OpenRouter's shape isn't read.
		{name: "elsewhere", base: "https://models.example/v1", reply: keyReply(`,"limit":20,"limit_remaining":14.5,"limit_reset":"monthly"`),
			item: "not_checked (models.example, api_key_secret, the model list takes any key)", data: `"limit":"unknown"`},
	}
	replies := map[string]string{}
	var asked atomic.Int64
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "openrouter.ai" {
			asked.Add(1)
		}
		switch reply := replies[r.Header.Get("Authorization")]; reply {
		case "401":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, keyReply(`,"limit":null`))
		case "silent":
			<-r.Context().Done()
		case "stalls":
			_, _ = io.WriteString(w, `{"data":{"limit":null,`)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			_, _ = io.WriteString(w, reply)
		}
	}))
	t.Cleanup(api.Close)
	var bindings []protocol.CheckBinding
	openRouter := 0
	for _, c := range cases {
		base := c.base
		if base == "" {
			base = "https://openrouter.ai/api/v1"
			openRouter++
		}
		raw, _ := json.Marshal(map[string]any{"base_url": base, "model": "m", "api_key_secret": "key"})
		bindings = append(bindings, protocol.CheckBinding{Name: c.name, Executor: chatcompletions.Name, Config: raw, SecretNames: []string{"key"}})
		replies["Bearer sk-or-v1-"+c.name] = c.reply
	}
	got := chatcompletions.CheckAuth(context.Background(), protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "eng", Bindings: bindings}}}, chatcompletions.AuthOptions{
		Budget: 2 * time.Second, HTTP: routed(api.URL),
		Secrets: func(_ context.Context, _ domain.ID, binding string, _ []string) (map[string]string, error) {
			return map[string]string{"key": "sk-or-v1-" + binding}, nil
		},
	})
	if got.Status != "fail" || got.Code != "unauthorised" || len(got.Items) != len(cases) || got.Data == nil || got.Data.Schema != chatcompletions.KeyLimitsSchema {
		t.Fatalf("check %+v", got)
	}
	var data struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(got.Data.Data, &data); err != nil || len(data.Keys) != len(cases) {
		t.Fatalf("data %s: %v", got.Data.Data, err)
	}
	for i, c := range cases {
		if want := "eng/" + c.name + ": " + c.item; got.Items[i] != want {
			t.Errorf("item %q, want %q", got.Items[i], want)
		}
		if want := `{"scope_id":"eng","binding":"` + c.name + `",` + c.data + `}`; string(data.Keys[i]) != want {
			t.Errorf("data %s, want %s", data.Keys[i], want)
		}
	}
	if n := asked.Load(); n != int64(openRouter) {
		t.Errorf("OpenRouter was asked %d times for %d keys", n, openRouter)
	}
	all, _ := json.Marshal(got)
	for _, leak := range []string{"sk-or", "canary", "au7", "label", "usage"} {
		if strings.Contains(string(all), leak) {
			t.Errorf("the check passes on %q: %s", leak, all)
		}
	}
}
