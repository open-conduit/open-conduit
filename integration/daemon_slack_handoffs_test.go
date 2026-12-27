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

// handOffFront hands the thread's task on and waits for news of it. Told that the
// other agent failed, it says so and waits for news again. Else it asks the
// person what the other agent couldn't find.
const handOffFront = `set -e
if [ ! -e "$HO_DIR/asked" ]; then
  : > "$HO_DIR/asked"
  os work create --kind support.task --request-id child > /dev/null
  os wait --type core.work.child.ended,core.work.child.reported --request-id news > /dev/null
  exit 0
fi
if [ "$OS_TRIGGER_TYPE" = core.work.child.failed ]; then
  os call slack.reply --data '{"text":"The specialist failed."}' --request-id failed > /dev/null
  os wait --type core.work.child.ended,core.work.child.reported --request-id more > /dev/null
  exit 0
fi
os call slack.reply --data '{"text":"Which file is it in?"}' --request-id ask > /dev/null
os outcome handoff --summary asked --schema core.turn.v1 --data '{"status":"help","asks":"an answer"}' --request-id done > /dev/null
`

// handOffSpecialist works each turn until the file "busy" is gone, and fails it
// while there is a file "broken". Its first to go well reports back and leaves
// its Work open; the next reports nothing more.
const handOffSpecialist = `set -e
while [ -e "$HO_DIR/busy" ]; do sleep 0.1; done
[ ! -e "$HO_DIR/broken" ]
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
		"version": 1, "settings": map[string]any{"reconcile_seconds": 3600, "retry_delays_seconds": []int{1}},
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

// handOffDrill is the composed daemon with the two agents of handOffConfig, and
// a thread whose task the one hands to the other.
type handOffDrill struct {
	*drill
	fake *slacktest.Server
	root string
}

// handOffShown is what the thread shows: its progress message's title and one
// task, and the reaction on the message that started it.
type handOffShown struct {
	title, task, reaction string
}

var (
	drillHandedOn = handOffShown{"Waiting for hand-offs", "The specialist in_progress", "eyes"}
	drillAsked    = handOffShown{"Waiting for your reply", "The specialist complete", "white_check_mark"}
)

// newHandOffDrill starts the daemon with files there for the specialist.
func newHandOffDrill(t *testing.T, files ...string) *handOffDrill {
	t.Helper()
	if testing.Short() {
		t.Skip("process drills")
	}
	fake := slacktest.New("T0TEAM", "xoxb-test")
	t.Cleanup(fake.Close)
	fake.AddAppToken("xapp-test")
	fake.SetClock(time.Now().Add(-time.Minute))
	fake.Join("C0SUPPORT", "UBOB")
	root := fake.Post("C0SUPPORT", "UALICE", "Fix the VPN config")
	t.Setenv("OC_TEST_SLACK_BOT_TOKEN", "xoxb-test")
	t.Setenv("OC_TEST_SLACK_APP_TOKEN", "xapp-test")
	d := &handOffDrill{newDrill(t), fake, root}
	for _, f := range files {
		d.put(f)
	}
	if err := os.WriteFile(d.config, handOffConfig(fake.URL, d.drill.root), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { t.Logf("the thread shows %+v", d.now()) })
	d.start("")
	return d
}

func (d *handOffDrill) put(file string) {
	d.t.Helper()
	if err := os.WriteFile(filepath.Join(d.drill.root, file), nil, 0o600); err != nil {
		d.t.Fatal(err)
	}
}

func (d *handOffDrill) remove(file string) {
	d.t.Helper()
	if err := os.Remove(filepath.Join(d.drill.root, file)); err != nil {
		d.t.Fatal(err)
	}
}

func (d *handOffDrill) now() (s handOffShown) {
	for _, m := range d.fake.Thread("C0SUPPORT", d.root) {
		if len(m.Blocks) > 0 && m.Blocks[0]["type"] == "plan" {
			title, tasks, _ := planOf(d.t, m)
			s.title = title
			if len(tasks) == 1 {
				s.task = tasks[0].Title + " " + tasks[0].Status
			}
		}
	}
	if r := d.fake.Reactions("C0SUPPORT", d.root); len(r) == 1 {
		s.reaction = r[0]
	}
	return s
}

func (d *handOffDrill) shows(what string, want handOffShown) {
	d.t.Helper()
	d.until(what, 60*time.Second, func() bool { return d.now() == want })
}

// specialist is the other agent's Work, which stays open.
func (d *handOffDrill) specialist() client.Work {
	d.t.Helper()
	page, err := d.c.Works(context.Background(), url.Values{"scope_id": {"support"}, "kind": {"support.task"}})
	if err != nil || len(page.Items) != 1 || page.Items[0].State != "ready" {
		d.t.Fatalf("the other agent's Work isn't open: %+v %v", page.Items, err)
	}
	return page.Items[0]
}

// TestDaemonSlackAsksOnceTheHandOffHasReported runs the composed daemon with
// two agents: the one the thread's task is handed to reports back and keeps
// its Work open, and the conversation's then asks the person something. The
// thread waits for their reply, not for the hand-off, except while the other
// agent works again. That agent is held at work until the thread shows it: a
// run that is over between two of Slack's passes gets no progress message.
func TestDaemonSlackAsksOnceTheHandOffHasReported(t *testing.T) {
	d := newHandOffDrill(t, "busy")
	d.shows("the hand-off", drillHandedOn)
	d.remove("busy")
	d.shows("the question, with the hand-off reported", drillAsked)
	child := d.specialist()
	if replies := d.fake.AgentReplies("C0SUPPORT", d.root); !slices.ContainsFunc(replies, func(m sl.Message) bool { return m.Text == "Which file is it in?" }) {
		t.Fatalf("replies %+v", replies)
	}
	d.settle()
	if got := d.now(); got != drillAsked {
		t.Fatalf("once settled: %+v", got)
	}

	d.put("busy")
	if _, err := d.c.SubmitEvent(context.Background(), client.EventRequest{ScopeID: "support", Type: "operator.check.failed", DeliveryID: "check", WorkID: child.ID}, "check"); err != nil {
		t.Fatal(err)
	}
	d.shows("the other agent working again", drillHandedOn)
	d.remove("busy")
	d.shows("the question again", drillAsked)
}

// TestDaemonSlackSaysTheHandOffFailedUntilItIsRetried has the other agent fail
// until its retries are spent, with nothing reported. The conversation's agent
// hears of it once, though it waited only for the other's end or report, and
// tells the person. The thread says so too, and a message written meanwhile is
// queued, as that agent waits for the other's news alone again. An operator's
// retry has the thread wait for the hand-off again, and its answer reaches the
// conversation.
func TestDaemonSlackSaysTheHandOffFailedUntilItIsRetried(t *testing.T) {
	d := newHandOffDrill(t, "busy", "broken")
	d.shows("the hand-off", drillHandedOn)
	d.remove("busy")
	failed := handOffShown{"Hand-off failed", "The specialist error", "x"}
	said := func() (n int) {
		for _, m := range d.fake.AgentReplies("C0SUPPORT", d.root) {
			if m.Text == "The specialist failed." {
				n++
			}
		}
		return n
	}
	d.until("the agent to say that the other failed", 60*time.Second, func() bool { return said() > 0 })
	d.shows("the hand-off failed", failed)
	child := d.specialist()
	if runs := d.runsOf(child.ID); len(runs) != 2 {
		t.Fatalf("the other agent ran %d times, want one retry before it failed for good", len(runs))
	}
	d.fake.SetClock(time.Now())
	next := d.fake.Reply("C0SUPPORT", d.root, "UALICE", "Any news?")
	if d.fake.SocketSend(d.fake.MessageEvent("C0SUPPORT", next)) == "" {
		t.Fatal("no socket open")
	}
	reacted := func(name string) func() bool {
		return func() bool { return slices.Equal(d.fake.Reactions("C0SUPPORT", next), []string{name}) }
	}
	d.until("the message to be seen", 45*time.Second, reacted("eyes"))
	d.settle()
	if got := d.now(); got != failed || said() != 1 {
		t.Fatalf("written to: %+v, and the agent said %d times that the other failed", got, said())
	}

	d.put("busy")
	d.remove("broken")
	if _, err := d.c.RetryWork(context.Background(), child.ID, d.specialist().Revision, "the config is fixed", "retry"); err != nil {
		t.Fatal(err)
	}
	d.shows("the hand-off again, once retried", drillHandedOn)
	d.remove("busy")
	d.shows("the question, with the hand-off reported", drillAsked)
	d.until("the message to be answered", 45*time.Second, reacted("white_check_mark"))
}
