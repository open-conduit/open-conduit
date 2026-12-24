package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensiontest"
)

// chatEndpoint is a fake Chat Completions endpoint answering from a script,
// one reply a request. The reply "hold" is never sent: the request stays in
// flight until its sender goes. Doctor asking for its models isn't part of
// the script.
type chatEndpoint struct {
	*httptest.Server
	mu      sync.Mutex
	replies []string
	got     [][]map[string]any
}

func newChatEndpoint(t *testing.T, replies ...string) *chatEndpoint {
	e := &chatEndpoint{replies: replies}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"data":[]}`)
			return
		}
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		e.mu.Lock()
		e.got = append(e.got, body.Messages)
		reply := `{"error":{"message":"script exhausted"}}`
		if len(e.replies) > 0 {
			reply, e.replies = e.replies[0], e.replies[1:]
		}
		e.mu.Unlock()
		if reply == "hold" {
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(e.Close)
	return e
}

func (e *chatEndpoint) requests() [][]map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.got)
}

// chatDrillConfig is one scope whose Events go to a chat-completions
// binding on the endpoint.
func chatDrillConfig(e *chatEndpoint) []byte {
	ops := []string{"read_context", "declare_outcome", "wait"}
	cfg, _ := json.Marshal(map[string]any{
		"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{1}}, "connections": []any{},
		"scopes": []any{map[string]any{
			"id": "drill", "name": "Drill",
			"authorization": map[string]any{"connections": []any{}, "operations": ops, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "agent", "executor": "chat-completions", "requires": map[string]any{"toolbelt": "sdk", "inject": true, "resume": true}, "operations": ops, "secret_names": []any{},
				"config": map[string]any{"base_url": e.URL + "/v1", "model": "fake-model"}}},
			"routes":      []any{map[string]any{"name": "incoming", "handler": "manual", "binding": "agent", "active_policy": "inject", "config": map[string]any{}}},
			"extensions":  []any{},
			"secret_refs": map[string]any{},
		}},
	})
	return cfg
}

func chatDrillEvent(t *testing.T, c *client.Client, typ, delivery string) {
	t.Helper()
	if _, err := c.SubmitEvent(context.Background(), client.EventRequest{ScopeID: "drill", Type: typ, DeliveryID: delivery, CorrelationKey: &client.Key{Source: "drill", ExternalID: "one"}}, "submit-"+delivery); err != nil {
		t.Fatal(err)
	}
}

func chatDrillWork(t *testing.T, c *client.Client) client.Work {
	t.Helper()
	page, err := c.Works(context.Background(), url.Values{"scope_id": {"drill"}})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("work: %+v %v", page.Items, err)
	}
	return page.Items[0]
}

const (
	chatReadContext = `{"id":"c1","type":"function","function":{"name":"read_context","arguments":"{}"}}`
	chatWait        = `{"id":"c2","type":"function","function":{"name":"wait","arguments":"{\"match\":{\"types\":[\"drill.more\"],\"keys\":[{\"source\":\"drill\",\"external_id\":\"one\"}]},\"description\":\"more from drill\"}"}}`
	chatComplete    = `{"id":"c3","type":"function","function":{"name":"declare_outcome","arguments":"{\"kind\":\"completed\",\"summary\":\"all done\"}"}}`
)

// TestDaemonChatCompletionsTakeover replaces the daemon twice, each time
// with one on an empty state directory and the same store (#1106). The
// first goes while the Work is parked on a wait, and the wake carries on
// with the whole conversation. The second goes with a request in flight
// partway through a turn, and the next attempt carries that turn on.
func TestDaemonChatCompletionsTakeover(t *testing.T) {
	if testing.Short() {
		t.Skip("process kill drills")
	}
	e := newChatEndpoint(t, toolCalls(chatReadContext), toolCalls(chatWait), toolCalls(chatReadContext), "hold", toolCalls(chatComplete))
	pkg, _ := hostPackage(t, t.TempDir(), "chat-completions")
	d := newDrill(t)
	shared := filepath.Join(d.root, "shared.db")
	if out, err := exec.Command(daemonBinary(t), "--data-dir", d.state, "extension", "install", pkg, "--config", d.config).CombinedOutput(); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	if err := os.WriteFile(d.config, chatDrillConfig(e), 0o600); err != nil {
		t.Fatal(err)
	}
	replace := func(old *instanceDaemon, name string) *instanceDaemon {
		t.Helper()
		if err := old.cmd.Process.Signal(syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		<-old.exited
		if _, err := os.Stat(filepath.Join(d.root, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("host %s has a state directory already: %v", name, err)
		}
		i := startInstance(t, d, name, shared)
		waitFor(t, "host "+name+" serving", i.serving)
		return i
	}

	a := startInstance(t, d, "a", shared)
	waitFor(t, "host a serving", a.serving)
	chatDrillEvent(t, a.c, "drill.start", "d1")
	waitFor(t, "the turn parked on its wait", func() bool {
		return len(e.requests()) == 2 && chatDrillWork(t, a.c).State == "waiting"
	})
	parked := e.requests()[1]

	b := replace(a, "b")
	chatDrillEvent(t, b.c, "drill.more", "d2")
	waitFor(t, "the woken turn's second request", func() bool { return len(e.requests()) == 4 })
	woken, cut := e.requests()[2], e.requests()[3]
	// The wait's call and answer, then the wake's message.
	if len(woken) != len(parked)+3 || fmt.Sprint(woken[1:len(parked)]) != fmt.Sprint(parked[1:]) {
		t.Fatalf("the wake on another host lost the conversation: %d messages after %d:\n%v", len(woken), len(parked), woken)
	}
	if last := fmt.Sprint(woken[len(woken)-1]["content"]); !strings.Contains(last, "## Since your last turn") || !strings.Contains(last, "drill.more") {
		t.Fatalf("the wake's message: %s", last)
	}

	c := replace(b, "c")
	waitFor(t, "the Work completed", func() bool { return chatDrillWork(t, c.c).State == "completed" })
	all := e.requests()
	if len(all) != 5 {
		t.Fatalf("%d requests, want 5", len(all))
	}
	if carried := all[4]; len(carried) < len(cut) || fmt.Sprint(carried[1:len(cut)]) != fmt.Sprint(cut[1:]) || strings.Count(fmt.Sprint(carried), "drill.start") != strings.Count(fmt.Sprint(cut), "drill.start") {
		t.Fatalf("the cut-off turn wasn't carried on: %d messages after %d:\n%v", len(carried), len(cut), carried)
	}
}

// TestDaemonContinuity shows what a Work's executor keeps for it, and
// clears it, with the CLI: the next turn starts afresh, the Work's history
// says why, and once the Work has finished nothing is kept.
func TestDaemonContinuity(t *testing.T) {
	if testing.Short() {
		t.Skip("daemon with installed packages")
	}
	e := newChatEndpoint(t, toolCalls(chatWait), "hold", toolCalls(chatComplete))
	pkg, _ := hostPackage(t, t.TempDir(), "chat-completions")
	d := extensiontest.Daemon(t, extensiontest.Package(pkg), extensiontest.Options{Config: chatDrillConfig(e)})
	c := d.Client()
	cli := func(args ...string) (string, string, error) {
		cmd := exec.Command(daemonBinary(t), append([]string{"--data-dir", d.StateDir()}, args...)...)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err := cmd.Run()
		return out.String(), errOut.String(), err
	}
	chatDrillEvent(t, c, "drill.start", "d1")
	d.Until("the turn parked on its wait", extensiontest.Deadline, func() bool {
		return len(e.requests()) == 1 && chatDrillWork(t, c).State == "waiting"
	})
	id := chatDrillWork(t, c).ID
	out, errOut, err := cli("work", "continuity", id)
	if err != nil || !strings.Contains(out, "drill.start") || !strings.Contains(out, `"note":"more from drill"`) {
		t.Fatalf("work continuity: %v %s\n%s", err, errOut, out)
	}
	if out, errOut, err = cli("work", "continuity", id, "--clear", "--reason", "it holds a password"); err != nil || !strings.Contains(out, "event_id") {
		t.Fatalf("work continuity --clear: %v %s\n%s", err, errOut, out)
	}
	if _, errOut, err = cli("work", "continuity", id); err == nil || !strings.Contains(errOut, "no_continuity") {
		t.Fatalf("after clearing: %v %s", err, errOut)
	}
	events, err := c.Events(context.Background(), url.Values{"work_id": {id}, "type": {"core.manual.clear_continuity"}})
	if err != nil || len(events.Items) != 1 || !strings.Contains(string(events.Items[0].Data.Data), "it holds a password") {
		t.Fatalf("the history: %+v %v", events.Items, err)
	}
	if w := chatDrillWork(t, c); w.State != "waiting" {
		t.Fatalf("clearing moved the Work to %s", w.State)
	}

	chatDrillEvent(t, c, "drill.more", "d2")
	d.Until("the woken turn's request", extensiontest.Deadline, func() bool { return len(e.requests()) == 2 })
	if woken := e.requests()[1]; len(woken) != 2 || strings.Contains(fmt.Sprint(woken), "drill.start") {
		t.Fatalf("the turn after clearing didn't start afresh: %v", woken)
	}
	if _, errOut, err = cli("work", "continuity", id, "--clear"); err == nil || !strings.Contains(errOut, "state_conflict") {
		t.Fatalf("clearing under a running turn: %v %s", err, errOut)
	}
	d.Restart()
	d.WaitWork(id, "completed")
	d.Until("the finished Work's conversation released", extensiontest.Deadline, func() bool {
		_, err := c.WorkContinuity(context.Background(), id, 0)
		var api *client.Error
		return errors.As(err, &api) && api.Code == "no_continuity"
	})
}
