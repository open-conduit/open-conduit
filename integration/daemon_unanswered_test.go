package integration_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/extensions/email/emailtest"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
)

// forgetfulModel is a model that reads the conversation with the calls in reads,
// then ends its turn as completed without a word to anyone, as a small one did in
// production (#1960). Told that nobody has been answered, it answers with reply.
// told are what it was told, one for each time.
func forgetfulModel(t *testing.T, reply string, reads ...string) (url string, told func() []string) {
	t.Helper()
	var mu sync.Mutex
	var heard []string
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		call := func(name string, args map[string]any) string {
			a, _ := json.Marshal(args)
			c, _ := json.Marshal(map[string]any{"id": name, "type": "function", "function": map[string]any{"name": name, "arguments": string(a)}})
			return string(c)
		}
		last := body.Messages[len(body.Messages)-1]
		said, _ := last.Content.(string)
		switch {
		case last.Role != "tool":
			var calls []string
			for _, op := range reads {
				calls = append(calls, call(op, map[string]any{}))
			}
			_, _ = io.WriteString(w, toolCalls(calls...))
		case strings.HasPrefix(said, "not run: someone wrote to you"):
			mu.Lock()
			heard = append(heard, said)
			mu.Unlock()
			_, _ = io.WriteString(w, toolCalls(call(reply, map[string]any{"text": "42"})))
		default:
			_, _ = io.WriteString(w, toolCalls(call("declare_outcome", map[string]any{"kind": "completed", "summary": "Not yet replied."})))
		}
	}))
	t.Cleanup(model.Close)
	return model.URL + "/v1", func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(heard)
	}
}

// TestDaemonUnansweredEmail (#1960): on the composed daemon, over a real IMAP and a
// real SMTP server, a model that ends its turn with nobody answered is told once,
// and its answer then goes out.
func TestDaemonUnansweredEmail(t *testing.T) {
	const support, ana = "support@acme.example", "ana@customer.example"
	d := newEmailDesk(t)
	url, told := forgetfulModel(t, "email_reply", "read_context", "email_context", "email_thread")
	binding, _ := json.Marshal(map[string]any{"name": "agent", "executor": "chat-completions", "requires": map[string]any{"toolbelt": "sdk"},
		"operations": []string{"read_context", "wait", "declare_outcome", "email.context", "email.thread", "email.reply"}, "secret_names": []any{},
		"config": map[string]any{"base_url": url, "model": "small"}})
	d.o.must(nil, "config", "set", "/scopes/email/bindings/agent", string(binding))
	d.run()
	client, err := d.mail.Dial(ana)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.Send(emailtest.Message{From: ana, To: []string{support}, Subject: "Sums", MessageID: "sums@customer.example", Plain: "What is 6 times 7? Answer in one line."}); err != nil {
		t.Fatal(err)
	}
	var inbox [][]byte
	d.until("the answer", 60*time.Second, func() bool {
		inbox, err = d.mail.Inbox(ana)
		return err == nil && len(inbox) > 0
	})
	m, err := emailtest.Read(inbox[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(m.Plain, "42") || !slices.Equal(m.InReplyTo, []string{"sums@customer.example"}) {
		t.Errorf("answered %q to %v", m.Plain, m.InReplyTo)
	}
	d.settle()
	if got := told(); len(got) != 1 || !strings.Contains(got[0], "send it now with email_reply.") {
		t.Errorf("told %q, want once, with how to answer", got)
	}
}

// TestDaemonUnansweredSlack (#1960) is the same in a Slack thread.
func TestDaemonUnansweredSlack(t *testing.T) {
	const channel = "C0SUPPORT"
	fake := slacktest.New("T0TEAM", "xoxb-test")
	defer fake.Close()
	fake.AddAppToken("xapp-test")
	fake.SetClock(time.Now().Add(-time.Minute))
	fake.Join(channel, "UBOB")
	root := fake.Post(channel, "UALICE", "What is 6 times 7? Answer in one line.")
	url, told := forgetfulModel(t, "slack_reply", "read_context", "slack_context", "slack_thread")
	t.Setenv("OC_TEST_SLACK_BOT_TOKEN", "xoxb-test")
	t.Setenv("OC_TEST_SLACK_APP_TOKEN", "xapp-test")
	var cfg map[string]any
	if err := json.Unmarshal(slackDaemonConfig(fake.URL), &cfg); err != nil {
		t.Fatal(err)
	}
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	binding := scope["bindings"].([]any)[0].(map[string]any)
	binding["executor"], binding["requires"] = "chat-completions", map[string]any{"toolbelt": "sdk"}
	binding["config"] = map[string]any{"base_url": url, "model": "small"}
	raw, _ := json.Marshal(cfg)
	d := newDrill(t)
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	d.until("the answer", 60*time.Second, func() bool { return len(fake.AgentReplies(channel, root)) > 0 })
	d.settle()
	if got := fake.AgentReplies(channel, root); len(got) != 1 {
		t.Errorf("%d replies, want one", len(got))
	}
	if got := told(); len(got) != 1 || !strings.Contains(got[0], "send it now with slack_reply.") {
		t.Errorf("told %q, want once, with how to answer", got)
	}
}
