package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensiontest"
	"github.com/open-conduit/open-conduit/internal/cli"
)

// TestDaemonKeySpendingLimit: GET /v1/doctor?check_secrets=true gives the
// spending limit OpenRouter has for a binding's key at that moment, as
// fields and in words, for as long as one daemon runs: a limit changed or
// removed there shows on the next call, and an answer without one is
// unknown, never none. It takes the one request the check makes anyway, a
// plain doctor makes none, and neither the key nor its label gets out.
//
// The package sends its requests to openrouter.ai through the proxy its
// environment names, which is the fake.
func TestDaemonKeySpendingLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("daemon with an installed package")
	}
	chatPkg, _ := hostPackage(t, t.TempDir(), "chat-completions")

	const key, label = "sk-or-v1-au7canary890", "sk-or-v1-au7...890"
	var mu sync.Mutex
	status, reply := http.StatusOK, ""
	var asked []string
	openRouter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, r.Method+" "+r.URL.String())
		if r.URL.Host != "openrouter.ai" {
			// Another provider, whose list needs the key.
			if r.Header.Get("Authorization") != "Bearer "+key {
				w.WriteHeader(http.StatusUnauthorized)
			}
			_, _ = io.WriteString(w, `{"data":{"label":"`+label+`","limit":20,"limit_remaining":14.5,"limit_reset":"monthly"}}`)
			return
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(openRouter.Close)
	answer := func(s int, body string) {
		mu.Lock()
		defer mu.Unlock()
		status, reply, asked = s, body, nil
	}
	requests := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := slices.Clone(asked)
		slices.Sort(out)
		return out
	}

	binding := func(name, base string) map[string]any {
		return map[string]any{"name": name, "executor": "chat-completions", "requires": map[string]any{"toolbelt": "sdk"}, "operations": []any{"read_context"}, "secret_names": []any{"router"},
			"config": map[string]any{"base_url": base, "model": "m", "api_key_secret": "router"}}
	}
	cfg, _ := json.Marshal(map[string]any{
		"version": 1, "connections": []any{},
		"settings": map[string]any{"extensions": map[string]any{"chat-completions": map[string]any{"pass_env": []any{"HTTP_PROXY"}}}},
		"scopes": []any{map[string]any{
			"id": "eng", "name": "Engineering",
			"authorization": map[string]any{"connections": []any{}, "operations": []any{"read_context"}, "read_scopes": []any{}},
			"bindings":      []any{binding("agent", "http://openrouter.ai/api/v1"), binding("other", "http://models.example/v1")},
			"secret_refs":   map[string]any{"router": "env:KEY_LIMIT_KEY"},
		}},
	})
	d := extensiontest.Daemon(t, extensiontest.Package(chatPkg), extensiontest.Options{Config: cfg, Env: []string{"KEY_LIMIT_KEY=" + key, "HTTP_PROXY=" + openRouter.URL}})
	ctx := context.Background()
	var answers []string // everything the daemon said
	doctor := func(secrets string) (client.Check, bool) {
		t.Helper()
		var raw json.RawMessage
		if err := d.Client().Do(ctx, "GET", "doctor", url.Values{"check_secrets": {secrets}}, nil, "", &raw); err != nil {
			t.Fatal(err)
		}
		answers = append(answers, string(raw))
		var r client.Doctor
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatal(err)
		}
		c := check(r, "chat-completions-auth")
		return c, c.Name != ""
	}

	answer(http.StatusOK, "")
	if c, ok := doctor("false"); ok || len(requests()) != 0 {
		t.Fatalf("a plain doctor ran %+v and sent %q", c, requests())
	}

	described := func(limits string) string {
		return `{"data":{"label":"` + label + `","usage":5.5,"creator_user_id":"user_canary"` + limits + `}}`
	}
	for _, step := range []struct {
		name         string
		status       int
		reply        string
		code         string
		item, fields string
	}{
		{"a limit", 200, described(`,"limit":20,"limit_remaining":14.5,"limit_reset":"monthly"`), "ok",
			"eng/agent: ok (openrouter.ai, api_key_secret, limit $20, $14.50 left, resets monthly)", `"limit":"set","limit_usd":20,"remaining_usd":14.5,"resets":"monthly"`},
		{"the limit raised", 200, described(`,"limit":50,"limit_remaining":44.5,"limit_reset":null`), "ok",
			"eng/agent: ok (openrouter.ai, api_key_secret, limit $50, $44.50 left, never resets)", `"limit":"set","limit_usd":50,"remaining_usd":44.5,"resets":"never"`},
		{"the limit removed", 200, described(`,"limit":null,"limit_remaining":null,"limit_reset":null`), "ok",
			"eng/agent: ok (openrouter.ai, api_key_secret, no spending limit)", `"limit":"none"`},
		{"no limit in the reply", 200, described(""), "ok",
			"eng/agent: ok (openrouter.ai, api_key_secret, spending limit not known)", `"limit":"unknown"`},
		{"not JSON", 200, "<html>" + label, "ok",
			"eng/agent: ok (openrouter.ai, api_key_secret, spending limit not known)", `"limit":"unknown"`},
		{"refused", 401, described(`,"limit":null`), "unauthorised",
			"eng/agent: unauthorised (openrouter.ai, api_key_secret)", `"limit":"unknown"`},
		{"set again", 200, described(`,"limit":20,"limit_remaining":20,"limit_reset":"daily"`), "ok",
			"eng/agent: ok (openrouter.ai, api_key_secret, limit $20, $20 left, resets daily)", `"limit":"set","limit_usd":20,"remaining_usd":20,"resets":"daily"`},
	} {
		answer(step.status, step.reply)
		c, _ := doctor("true")
		if c.Code != step.code || !slices.Equal(c.Items, []string{step.item, "eng/other: ok (models.example, api_key_secret)"}) {
			t.Errorf("%s: %+v, want %s with %q", step.name, c, step.code, step.item)
		}
		want := `{"keys":[{"scope_id":"eng","binding":"agent",` + step.fields + `},{"scope_id":"eng","binding":"other","limit":"unknown"}]}`
		if c.Data == nil || c.Data.Schema != "open-conduit.chat-completions.key_limits.v1" || string(c.Data.Data) != want {
			t.Errorf("%s: data %+v, want %s", step.name, c.Data, want)
		}
		if got, want := requests(), []string{"GET http://models.example/v1/models", "GET http://models.example/v1/models", "GET http://openrouter.ai/api/v1/key"}; !slices.Equal(got, want) {
			t.Errorf("%s: sent %q, want %q", step.name, got, want)
		}
	}

	var out, errOut bytes.Buffer
	env := map[string]string{"HOME": d.Root(), "OPEN_CONDUIT_DATA_DIR": d.StateDir()}
	cli.RunOperator("test", "abc", []string{"doctor", "--check-secrets"}, cli.Env{Getenv: func(k string) string { return env[k] }, Cwd: d.Root()}, &out, &errOut)
	if !strings.Contains(out.String(), "limit $20, $20 left, resets daily") {
		t.Errorf("doctor --check-secrets: %s%s", out.String(), errOut.String())
	}

	audit, err := d.Client().Audit(ctx, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	ledger, _ := json.Marshal(audit)
	for where, text := range map[string]string{"doctor's answers": strings.Join(answers, "\n"), "the command's output": out.String() + errOut.String(), "the daemon's log": d.Log(), "the audit": string(ledger)} {
		for _, leak := range []string{"sk-or", "au7", "canary"} {
			if strings.Contains(text, leak) {
				t.Errorf("%s hold %q", where, leak)
			}
		}
	}
}
