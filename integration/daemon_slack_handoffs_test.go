package integration_test

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
)

// handOffFront hands the thread's task on and waits for news of it, then asks
// the person what the other agent couldn't find.
const handOffFront = `set -e
if [ ! -e "$HO_DIR/asked" ]; then
  : > "$HO_DIR/asked"
  os work create --kind support.task --request-id child > /dev/null
  os wait --type core.work.child.ended,core.work.child.reported --request-id news > /dev/null
  exit 0
fi
os call slack.reply --data '{"text":"Which file is it in?"}' --request-id ask > /dev/null
os outcome handoff --summary asked --schema core.turn.v1 --data '{"status":"help","asks":"an answer"}' --request-id done > /dev/null
`

// handOffSpecialist works each turn until the file "busy" is gone. Its first
// reports back and leaves its Work open; the next reports nothing more.
const handOffSpecialist = `set -e
while [ -e "$HO_DIR/busy" ]; do sleep 0.1; done
if [ ! -e "$HO_DIR/reported" ]; then
  : > "$HO_DIR/reported"
  os outcome handoff --summary stuck --schema core.turn.v1 --data '{"status":"help","result":"I need the file."}' --request-id first > /dev/null
  exit 0
fi
os outcome handoff --summary pushed --schema core.turn.v1 --data '{"status":"building"}' --request-id next > /dev/null
`

func handOffConfig(apiURL, dir string) []byte {
	shell := func(name, script string, ops, kinds []string) map[string]any {
		return map[string]any{"name": name, "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": ops, "work_kinds": kinds,
			"secret_names": []any{}, "config": map[string]any{"command": script, "env": map[string]string{"HO_DIR": dir}}}
	}
	front := []string{"read_context", "declare_outcome", "create_work", "wait", "slack.reply"}
	cfg := map[string]any{
		"version": 1, "settings": map[string]any{"reconcile_seconds": 3600},
		"connections": []any{map[string]any{"id": "slack", "type": "slack", "config": map[string]any{"api_url": apiURL},
			"secret_refs": map[string]any{"bot_token": "env:OC_TEST_SLACK_BOT_TOKEN", "app_token": "env:OC_TEST_SLACK_APP_TOKEN"}}},
		"scopes": []any{map[string]any{
			"id": "support", "name": "Support",
			"authorization": map[string]any{"connections": []string{"slack"}, "operations": front, "read_scopes": []any{}, "work_kinds": []string{"support.task"}},
			"bindings": []any{
				shell("front", handOffFront, front, []string{"support.task"}),
				shell("specialist", handOffSpecialist, []string{"read_context", "declare_outcome"}, []string{}),
			},
			"routes": []any{
				map[string]any{"name": "threads", "handler": "slack", "binding": "front", "active_policy": "queue", "config": map[string]any{}},
				map[string]any{"name": "children", "handler": "work", "binding": "specialist", "active_policy": "queue", "config": map[string]any{"kinds": []any{map[string]any{"kind": "support.task", "description": "The specialist"}}}},
			},
			"extensions": []any{map[string]any{"name": "helpdesk", "type": "slack", "connection": "slack", "secret_names": []any{},
				"config": slackEntry(map[string]any{"claim_from": "all", "progress": map[string]any{"enabled": true, "after_seconds": 0}})}},
			"secret_refs": map[string]any{},
		}},
	}
	b, _ := json.Marshal(cfg)
	return b
}

// TestDaemonSlackAsksOnceTheHandOffHasReported runs the composed daemon with
// two agents: the one the thread's task is handed to reports back and keeps
// its Work open, and the conversation's then asks the person something. The
// thread waits for their reply, not for the hand-off, except while the other
// agent works again.
func TestDaemonSlackAsksOnceTheHandOffHasReported(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	fake := slacktest.New("T0TEAM", "xoxb-test")
	defer fake.Close()
	fake.AddAppToken("xapp-test")
	fake.SetClock(time.Now().Add(-time.Minute))
	fake.Join("C0SUPPORT", "UBOB")
	root := fake.Post("C0SUPPORT", "UALICE", "Fix the VPN config")
	t.Setenv("OC_TEST_SLACK_BOT_TOKEN", "xoxb-test")
	t.Setenv("OC_TEST_SLACK_APP_TOKEN", "xapp-test")
	d := newDrill(t)
	// The other agent is held at work until the thread shows it: a run that is
	// over between two of Slack's passes gets no progress message.
	hold := func() {
		t.Helper()
		if err := os.WriteFile(filepath.Join(d.root, "busy"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	release := func() {
		t.Helper()
		if err := os.Remove(filepath.Join(d.root, "busy")); err != nil {
			t.Fatal(err)
		}
	}
	hold()
	if err := os.WriteFile(d.config, handOffConfig(fake.URL, d.root), 0o600); err != nil {
		t.Fatal(err)
	}
	type shown struct {
		title, task, reaction string
	}
	now := func() (s shown) {
		for _, m := range fake.Thread("C0SUPPORT", root) {
			if len(m.Blocks) > 0 && m.Blocks[0]["type"] == "plan" {
				title, tasks, _ := planOf(t, m)
				s.title = title
				if len(tasks) == 1 {
					s.task = tasks[0].Title + " " + tasks[0].Status
				}
			}
		}
		if r := fake.Reactions("C0SUPPORT", root); len(r) == 1 {
			s.reaction = r[0]
		}
		return s
	}
	t.Cleanup(func() { t.Logf("the thread shows %+v", now()) })
	handedOn := shown{"Waiting for hand-offs", "The specialist in_progress", "eyes"}
	asked := shown{"Waiting for your reply", "The specialist complete", "white_check_mark"}
	ctx := context.Background()
	d.start("")
	d.until("the hand-off", 60*time.Second, func() bool { return now() == handedOn })
	release()
	d.until("the question, with the hand-off reported", 60*time.Second, func() bool { return now() == asked })
	page, err := d.c.Works(ctx, url.Values{"scope_id": {"support"}, "kind": {"support.task"}})
	if err != nil || len(page.Items) != 1 || page.Items[0].State != "ready" {
		t.Fatalf("the other agent's Work isn't open: %+v %v", page.Items, err)
	}
	if replies := fake.AgentReplies("C0SUPPORT", root); !slices.ContainsFunc(replies, func(m sl.Message) bool { return m.Text == "Which file is it in?" }) {
		t.Fatalf("replies %+v", replies)
	}
	d.settle()
	if got := now(); got != asked {
		t.Fatalf("once settled: %+v", got)
	}

	hold()
	if _, err := d.c.SubmitEvent(ctx, client.EventRequest{ScopeID: "support", Type: "operator.check.failed", DeliveryID: "check", WorkID: page.Items[0].ID}, "check"); err != nil {
		t.Fatal(err)
	}
	d.until("the other agent working again", 45*time.Second, func() bool { return now() == handedOn })
	release()
	d.until("the question again", 45*time.Second, func() bool { return now() == asked })
}
