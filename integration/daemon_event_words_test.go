package integration_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
	"github.com/open-conduit/open-conduit/extensions/webhook"
	"github.com/open-conduit/open-conduit/extensiontest"
	"github.com/open-conduit/open-conduit/internal/bootstrap"
)

// firstMessage is what the agent under test was sent first, "" until it was.
type firstMessage func() string

// wordedAgents makes each bundled executor for agents a fake of what it runs, in
// dir, whose turn ends at once: its binding's config, and what it was sent.
var wordedAgents = map[string]func(t *testing.T, dir string) (map[string]any, firstMessage){
	"antigravity": func(t *testing.T, dir string) (map[string]any, firstMessage) {
		fake, err := extensiontest.FakeAntigravity(dir, wordedTurn)
		return cliAgent(t, err, fake.Path, nil, fake.Turn)
	},
	"claude-code": func(t *testing.T, dir string) (map[string]any, firstMessage) {
		fake, err := extensiontest.FakeClaude(dir, wordedTurn)
		return cliAgent(t, err, fake.Path, map[string]string{"CLAUDE_CONFIG_DIR": filepath.Join(dir, "login")}, fake.Turn)
	},
	"codex": func(t *testing.T, dir string) (map[string]any, firstMessage) {
		fake, err := extensiontest.FakeCodex(dir, wordedTurn)
		return cliAgent(t, err, fake.Path, nil, fake.Turn)
	},
	"chat-completions": func(t *testing.T, _ string) (map[string]any, firstMessage) {
		var mu sync.Mutex
		first := ""
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			defer mu.Unlock()
			for _, m := range body.Messages {
				if m.Role == "user" && first == "" {
					first = m.Content
				}
			}
			_, _ = io.WriteString(w, toolCalls(`{"id":"end","type":"function","function":{"name":"declare_outcome","arguments":"{\"kind\":\"handoff\",\"summary\":\"read it\"}"}}`))
		}))
		t.Cleanup(model.Close)
		return map[string]any{"base_url": model.URL + "/v1", "model": "fake-model", "playbook": "-"}, func() string {
			mu.Lock()
			defer mu.Unlock()
			return first
		}
	},
}

var wordedTurn = extensiontest.Turn{State: "review", Summary: "read it"}

func cliAgent(t *testing.T, err error, path string, env map[string]string, turn func(int) (extensiontest.TurnRecord, bool)) (map[string]any, firstMessage) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{"binary": path, "playbook": "-"}
	if env != nil {
		cfg["env"] = env
	}
	return cfg, func() string { r, _ := turn(1); return r.Input }
}

// TestDaemonAgentsAreToldEventsInTheirOwnersWords (#1891): on the served daemon,
// an agent on any bundled executor is told of a Slack message with a file in the
// Slack extension's words: who wrote it, that a file came with it and how to
// open that, and how to reply. It is told of a webhook's delivery in the webhook
// extension's words. A new executor for agents fails here until it is listed in
// wordedAgents and does the same.
func TestDaemonAgentsAreToldEventsInTheirOwnersWords(t *testing.T) {
	releaseLayout(t)
	var agents []string
	for _, m := range bootstrap.BundledManifests() {
		for _, x := range m.Provides.Executors {
			if x.Playbook {
				agents = append(agents, x.Name)
			}
		}
	}
	slices.Sort(agents)
	if len(agents) != len(wordedAgents) {
		t.Fatalf("the bundled executors for agents are %v, and wordedAgents has %d", agents, len(wordedAgents))
	}

	fake := slacktest.New("T0TEAM", "xoxb-test")
	defer fake.Close()
	fake.AddAppToken("xapp-test")
	fake.SetClock(time.Now().Add(-time.Minute))
	t.Setenv("OC_TEST_SLACK_BOT_TOKEN", "xoxb-test")
	t.Setenv("OC_TEST_SLACK_APP_TOKEN", "xapp-test")
	t.Setenv("OC_TEST_HOOK_SECRET", "hook-secret")

	d := newDrill(t)
	ops := []string{"read_context", "declare_outcome", "wait", "slack.reply", "slack.thread", "slack.file"}
	var bindings, routes, hooks []any
	var channels []string
	files, slackSaid, hookSaid := map[string]string{}, map[string]firstMessage{}, map[string]firstMessage{}
	for i, name := range agents {
		agent := wordedAgents[name]
		if agent == nil {
			t.Fatalf("wordedAgents has no %s", name)
		}
		channel := "C0AGENT" + string(rune('A'+i))
		channels = append(channels, channel)
		fake.Join(channel, "UBOB")
		files[name] = fake.Attach(channel, fake.Post(channel, "UALICE", "<@UBOT> what does this error say?"), "shot.png", "image/png", []byte(slPNG))
		for source, said := range map[string]map[string]firstMessage{"slack": slackSaid, "webhook": hookSaid} {
			cfg, sent := agent(t, filepath.Join(d.root, source+"-"+name))
			said[name] = sent
			bindings = append(bindings, map[string]any{"name": source + "-" + name, "executor": name, "requires": map[string]any{}, "operations": ops, "secret_names": []any{}, "config": cfg})
			match := map[string]any{"channels": []string{channel}}
			if source == "webhook" {
				match = map[string]any{"hooks": []string{name}}
			}
			routes = append(routes, map[string]any{"name": source + "-" + name, "handler": source, "binding": source + "-" + name, "active_policy": "queue", "config": match})
		}
		hooks = append(hooks, map[string]any{"name": name})
	}
	var cfg map[string]any
	if err := json.Unmarshal(slackDaemonConfigWith(fake.URL, map[string]any{"claim_from": "all", "channels": channels}), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["settings"] = map[string]any{"concurrency": 2 * len(agents)}
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	scope["authorization"].(map[string]any)["operations"] = ops
	scope["bindings"], scope["routes"] = bindings, routes
	scope["secret_refs"] = map[string]any{"hook": "env:OC_TEST_HOOK_SECRET"}
	scope["extensions"] = append(scope["extensions"].([]any), map[string]any{"name": "inbox", "type": "webhook", "secret_names": []string{"hook"},
		"config": map[string]any{"scope": "support", "webhook_secret": "hook", "hooks": hooks}})
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	d.extra = []string{"--webhook-addr", "127.0.0.1:0", "--public-url", "https://hooks.example.test"}
	d.start("")

	addr := ""
	d.until("the webhook listener", 60*time.Second, func() bool {
		r, err := d.c.Doctor(t.Context(), false)
		if err != nil {
			return false
		}
		m := listenerAddr.FindStringSubmatch(check(r, "webhooks").Detail)
		if m != nil {
			addr = m[1]
		}
		return m != nil && strings.Contains(check(r, "webhook").Detail, "hook "+agents[0]+": POST")
	})
	ns := webhook.Namespace("support", "inbox")
	for _, name := range agents {
		res, err := http.Post("http://"+addr+"/"+ns+"/"+name+"/"+webhook.Token("hook-secret", ns, name, 0), "application/json", bytes.NewReader([]byte(`{"build":"red"}`)))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusAccepted {
			t.Fatalf("the delivery for %s: %d", name, res.StatusCode)
		}
	}
	d.until("every agent has been sent both", 90*time.Second, func() bool {
		for _, name := range agents {
			if slackSaid[name]() == "" || hookSaid[name]() == "" {
				return false
			}
		}
		return true
	})

	// Each agent's message is in a thread and has a file of its own.
	at := regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ|\d{10}\.\d{6}`)
	same := map[string]string{}
	for i, name := range agents {
		_, said, _ := strings.Cut(slackSaid[name](), "## Already waiting\n\n")
		// Codex is asked for its status in the message, after the events.
		said, _, _ = strings.Cut(said, "\n\n## How to end this turn\n\n")
		for _, want := range []string{"### Message starting the thread by <@UALICE> (", "reply with `call slack.reply {", "<@UBOT> what does this error say?", "(Files: shot.png)", "`call slack.file {", files[name]} {
			if !strings.Contains(said, want) {
				t.Errorf("the agent on %s isn't told %q:\n%s", name, want, said)
			}
		}
		same[name] = strings.NewReplacer(channels[i], "CHANNEL", files[name], "FILE").Replace(at.ReplaceAllString(said, "TIME"))
		if _, said, _ := strings.Cut(hookSaid[name](), "## Already waiting\n\n"); !strings.HasPrefix(said, "### A delivery to the "+name+" webhook\n") || !strings.Contains(said, `{"build":"red"}`) {
			t.Errorf("the agent on %s isn't told of the delivery in the webhook extension's words:\n%s", name, said)
		}
	}
	for _, name := range agents {
		if same[name] != same["claude-code"] {
			t.Errorf("the agent on %s is told\n%s\nand one on claude-code\n%s", name, same[name], same["claude-code"])
		}
	}
}
