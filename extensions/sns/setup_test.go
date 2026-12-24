package sns_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/sns"
	"github.com/open-conduit/open-conduit/extensions/sns/playbooks"
)

// setupHost is an operator at a terminal, or with choice < 0 nobody.
type setupHost struct {
	extension.SetupHost
	config string
	choice int
	stored map[string]string
}

func (h *setupHost) Config() []byte { return []byte(h.config) }
func (h *setupHost) Choose(string, []string) (int, error) {
	if h.choice < 0 {
		return 0, extension.ErrSetupNoInput
	}
	return h.choice, nil
}
func (h *setupHost) StoreSecret(name, value string) (string, error) {
	h.stored[name] = value
	return "keyring:" + name, nil
}

const projects = `"scopes":[{"id":"web","extensions":[{"type":"github"}]},{"id":"chat","extensions":[{"type":"slack"}]},{"id":"api","extensions":[{"type":"github"}]}]`

func TestSetup(t *testing.T) {
	run := func(h *setupHost, args ...string) (extension.SetupResult, error) {
		h.stored = map[string]string{}
		return sns.Setup{}.Setup(context.Background(), h, args)
	}
	h := &setupHost{config: `{"settings":{"webhooks":{"public_url":"https://hooks.example.test/"}},` + projects + `}`, choice: 1}
	r, err := run(h)
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		ID            string
		Authorization struct {
			Operations []string
			FileScopes []string `json:"file_scopes"`
		}
		Bindings []struct {
			Operations []string
			Config     struct{ Playbook, Args string }
		}
		Extensions []struct {
			Name   string
			Config json.RawMessage
		}
		SecretRefs map[string]string `json:"secret_refs"`
	}
	if err := json.Unmarshal(r.Scope, &s); err != nil {
		t.Fatal(err)
	}
	if s.ID != "alarms" || !slices.Equal(s.Authorization.FileScopes, []string{"api"}) || s.Bindings[0].Config.Args != "api" || s.SecretRefs["sns"] != "keyring:alarms-sns" {
		t.Fatalf("scope %s", r.Scope)
	}
	if _, err := sns.ParseSettings(s.Extensions[0].Config, []string{"sns"}); err != nil {
		t.Fatal(err)
	}
	// The playbook the binding starts on ships with the package, and the
	// binding grants what it says it needs.
	text, ok := sns.Playbooks()[s.Bindings[0].Config.Playbook]
	needs := extension.PlaybookOperations(text)
	if !ok || s.Bindings[0].Config.Playbook != playbooks.FileAlarm || len(needs) == 0 {
		t.Fatalf("playbook %q", s.Bindings[0].Config.Playbook)
	}
	for _, op := range needs {
		if !slices.Contains(s.Bindings[0].Operations, op) || !slices.Contains(s.Authorization.Operations, op) {
			t.Errorf("%s isn't granted", op)
		}
	}
	// The secret is made here, stored and never shown but as the URL's
	// token.
	value := h.stored["alarms-sns"]
	ns := sns.Namespace("alarms", s.Extensions[0].Name)
	all := string(r.Scope) + strings.Join(r.Summary, "\n") + strings.Join(r.Next, "\n")
	if len(value) != 64 || strings.Contains(all, value) || !strings.Contains(all, "https://hooks.example.test/"+ns+"/"+sns.Token(value, ns)) {
		t.Fatalf("secret %d bytes; %s", len(value), all)
	}
	if again := (&setupHost{config: h.config}); true {
		if _, err := run(again, "--file-in", "web"); err != nil || again.stored["alarms-sns"] == value {
			t.Fatalf("a second secret is the first: %v", err)
		}
	}
	// Without a webhook listener, the first thing to do is to store one.
	bare := &setupHost{config: "{" + projects + "}"}
	r, err = run(bare, "--file-in", "web", "--scope", "aws-alarms", "--webhook-secret", "stored:mine")
	if err != nil || len(bare.stored) != 0 || !strings.Contains(r.Next[0], "/settings/webhooks") || !strings.Contains(string(r.Scope), `"sns":"stored:mine"`) {
		t.Fatalf("%v %v %s", err, r.Next, r.Scope)
	}
	for _, c := range []struct {
		config, says string
		args         []string
	}{
		{"", "init github", nil},
		{"{" + projects + "}", "web, api", nil},
		{"{" + projects + "}", "web, api", []string{"--file-in", "chat"}},
		{"{" + projects + "}", "can't be the project", []string{"--file-in", "web", "--scope", "web"}},
		{"{" + projects + "}", "never a value", []string{"--file-in", "web", "--webhook-secret", "hunter2"}},
		{"{" + projects + "}", "--scope", []string{"--file-in", "web", "--scope", "A B"}},
		{"{" + projects + "}", "--file-in SCOPE", []string{"--project", "web"}},
	} {
		h := &setupHost{config: c.config, choice: -1}
		if _, err := run(h, c.args...); !errors.Is(err, extension.ErrSetupUsage) || !strings.Contains(err.Error(), c.says) || len(h.stored) != 0 {
			t.Errorf("%v: %v, stored %d", c.args, err, len(h.stored))
		}
	}
}
