package integration_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/domain"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
)

// TestDaemonChatCompletionsSeesAttachedFiles (#1832) runs the composed daemon
// with two agents on chat-completions, each in a Slack thread with a
// screenshot, a log and a PDF attached, all opened with slack.file. The model
// that takes images is sent the screenshot, and the log as text. The one that
// takes none has its request refused, as OpenRouter does, and is asked again and
// told that it can't see the screenshot and why. Neither is told that a file was
// saved, and both are told that they can't see the PDF.
func TestDaemonChatCompletionsSeesAttachedFiles(t *testing.T) {
	const refusal = "No endpoints found that support image input"
	// More than one read of the host's file, so it crosses in parts.
	image := append([]byte(slPNG), bytes.Repeat([]byte{0, 1, 2, 0xff}, 1<<18)...)
	fake := slacktest.New("T0TEAM", "xoxb-test")
	defer fake.Close()
	fake.AddAppToken("xapp-test")
	fake.SetClock(time.Now().Add(-time.Minute))
	channels := map[string]string{"sighted": "C0SIGHTED", "blind": "C0BLIND"}
	files, roots := map[string][]string{}, map[string]string{}
	for model, c := range channels {
		fake.Join(c, "UBOB")
		roots[model] = fake.Post(c, "UALICE", "What is wrong here?")
		files[model] = []string{
			fake.Attach(c, roots[model], "shot.png", "image/png", image),
			fake.Attach(c, roots[model], "app.log", "text/plain", []byte("ERROR: disk full\n")),
			fake.Attach(c, roots[model], "report.pdf", "application/pdf", []byte("%PDF-1.7 figures")),
		}
	}

	// The fake model opens the files, replies, then hands back. sent are the
	// requests it had after opening them, as they came.
	var mu sync.Mutex
	sent := map[string][]string{}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &body)
		results := 0
		for _, m := range body.Messages {
			if m.Role == "tool" {
				results++
			}
		}
		if results > 0 {
			mu.Lock()
			sent[body.Model] = append(sent[body.Model], string(raw))
			mu.Unlock()
		}
		call := func(id, name string, args map[string]any) string {
			a, _ := json.Marshal(args)
			c, _ := json.Marshal(map[string]any{"id": id, "type": "function", "function": map[string]any{"name": name, "arguments": string(a)}})
			return string(c)
		}
		switch {
		case body.Model == "blind" && strings.Contains(string(raw), `"image_url"`):
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"`+refusal+`","code":404}}`)
		case results == 0:
			var opens []string
			for i, f := range files[body.Model] {
				opens = append(opens, call(fmt.Sprintf("open%d", i), "slack_file", map[string]any{"file_id": f, "save_to": "/tmp/file"}))
			}
			_, _ = io.WriteString(w, toolCalls(opens...))
		case results == 3:
			_, _ = io.WriteString(w, toolCalls(call("reply", "slack_reply", map[string]any{"text": "Looked."})))
		default:
			_, _ = io.WriteString(w, toolCalls(call("end", "declare_outcome", map[string]any{"kind": "handoff", "summary": "replied"})))
		}
	}))
	defer model.Close()

	t.Setenv("OC_TEST_SLACK_BOT_TOKEN", "xoxb-test")
	t.Setenv("OC_TEST_SLACK_APP_TOKEN", "xapp-test")
	var cfg map[string]any
	_ = json.Unmarshal(slackDaemonConfigWith(fake.URL, map[string]any{"claim_from": "all", "channels": []string{channels["sighted"], channels["blind"]}}), &cfg)
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	auth := scope["authorization"].(map[string]any)
	ops := append(auth["operations"].([]any), sl.OpFile)
	auth["operations"] = ops
	var bindings, routes []any
	for name, c := range channels {
		bindings = append(bindings, map[string]any{"name": name, "executor": "chat-completions", "requires": map[string]any{"toolbelt": "sdk"}, "operations": ops,
			"secret_names": []any{}, "config": map[string]any{"base_url": model.URL + "/v1", "model": name}})
		routes = append(routes, map[string]any{"name": name, "handler": "slack", "binding": name, "active_policy": "queue", "config": map[string]any{"channels": []any{c}}})
	}
	scope["bindings"], scope["routes"] = bindings, routes
	raw, _ := json.Marshal(cfg)
	d := newDrill(t)
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	// A turn ends after its reply, with a request more, so it is the attempts'
	// ends that say every request has been made.
	d.until("both agents' turns end", 60*time.Second, func() bool {
		page, err := d.c.Works(context.Background(), url.Values{"scope_id": {"support"}})
		if err != nil || len(page.Items) != len(channels) {
			return false
		}
		for _, w := range page.Items {
			xs := d.executions(w.ID)
			if len(xs) == 0 || slices.ContainsFunc(xs, func(x client.Execution) bool { return !domain.ExecutionState(x.State).Terminal() }) {
				return false
			}
		}
		return true
	})
	for name, c := range channels {
		if len(fake.AgentReplies(c, roots[name])) != 1 {
			t.Errorf("the %s agent didn't reply once", name)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	shown := `"image_url":{"url":"data:image/png;base64,` + base64.StdEncoding.EncodeToString(image) + `"}`
	for name, requests := range sent {
		for n, r := range requests {
			if !strings.Contains(r, "ERROR: disk full") || !strings.Contains(r, "it is application/pdf") || strings.Contains(r, "%PDF") {
				t.Errorf("%s, request %d after the files: the log or the PDF isn't told as it is", name, n)
			}
			if strings.Contains(r, `\"save_to\"`) && strings.Contains(r, `\"sha256\"`) {
				t.Errorf("%s, request %d after the files is given a saved file's details", name, n)
			}
		}
	}
	if got := sent["sighted"]; len(got) != 2 || !strings.Contains(got[0], shown) || !strings.Contains(got[1], shown) {
		t.Errorf("the model that takes images had %d requests after the files, want 2 with the image", len(got))
	}
	if got := sent["blind"]; len(got) != 3 || !strings.Contains(got[0], shown) || strings.Contains(got[1], "image_url") || strings.Contains(got[2], "image_url") ||
		!strings.Contains(got[1], `You can't see \"shot.png\"`) || !strings.Contains(got[1], refusal) {
		t.Errorf("the model that takes none had %d requests after the files, want one refused, then two that say why it can't see the image", len(got))
	}
}
