package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
)

// slackChannelsConfig is a generation of two scopes with a Slack entry each,
// on the Events API. The support entry watches the channels given, lets its
// binding post in those of post, and claims threads begun since an hour ago.
// The ops entry watches the channels given and claims from each one's own
// start point. The agent stand-in answers in the thread, posts to C0NEW when
// asked for the news, and when told to take its time answers only once the
// release file exists, by a call and again in its outcome.
func slackChannelsConfig(apiURL, out string, since time.Time, support, post, ops []string, extra map[string]any) []byte {
	const script = `case "$(cat "$OS_INPUT_FILE")" in
*"post the news"*) os call slack.post --data '{"channel":"C0NEW","text":"The news"}' --request-id news > "$OUT/news" 2>&1 || true ;;
*"take your time"*)
	touch "$OUT/started"
	while [ ! -e "$OUT/release" ]; do sleep 0.05; done
	os call slack.reply --data '{"text":"Done at last"}' --request-id late > "$OUT/late" 2>&1 || true
	exec os outcome handoff --summary late --schema slack.reply.v1 --data '{"text":"Done, says the outcome"}' --request-id done ;;
*) os call slack.reply --data '{"text":"Looking into it."}' --request-id ack >/dev/null ;;
esac
os outcome handoff --summary replied --request-id done >/dev/null`
	operations := []string{"read_context", "declare_outcome", "slack.reply", "slack.post"}
	scope := func(id string, entry map[string]any) any {
		entry["namespace"], entry["scope"], entry["team"], entry["bot_user_id"] = "slack/"+id, id, "T0TEAM", "UBOT"
		entry["receiver"], entry["signing_secret"] = "http", "signing"
		return map[string]any{"id": id, "name": id,
			"authorization": map[string]any{"connections": []string{"slack"}, "operations": operations, "read_scopes": []any{}},
			"bindings": []any{map[string]any{"name": "run", "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": operations,
				"secret_names": []any{}, "config": map[string]any{"command": script, "env": map[string]string{"OUT": out}}}},
			"routes":      []any{map[string]any{"name": "threads", "handler": "slack", "binding": "run", "active_policy": "queue", "config": map[string]any{}}},
			"extensions":  []any{map[string]any{"name": "helpdesk", "type": "slack", "connection": "slack", "secret_names": []string{"signing"}, "config": entry}},
			"secret_refs": map[string]any{"signing": "env:OC_TEST_SLACK_SIGNING"},
		}
	}
	first := map[string]any{"channels": support, "claim_from": since.UTC().Format(time.RFC3339)}
	if len(post) > 0 {
		first["post"] = []any{map[string]any{"binding": "run", "channels": post}}
	}
	for k, v := range extra {
		first[k] = v
	}
	b, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{"reconcile_seconds": 3600},
		"connections": []any{map[string]any{"id": "slack", "type": "slack", "config": map[string]any{"api_url": apiURL},
			"secret_refs": map[string]any{"bot_token": "env:OC_TEST_SLACK_BOT_TOKEN"}}},
		"scopes": []any{scope("support", first), scope("ops", map[string]any{"channels": ops})}})
	return b
}

// TestDaemonSlackFollowsItsChannels applies a config whose only change to its
// Slack entries is their channels and who may post in them, with the daemon
// running throughout (#1351). An added channel is served at once, a message
// refused there just before the apply included; a removed one is left alone,
// by a turn already running there too; and one that stays carries on.
func TestDaemonSlackFollowsItsChannels(t *testing.T) {
	fake := slacktest.New("T0TEAM", "xoxb-test")
	defer fake.Close()
	began := time.Now()
	fake.SetClock(began.Add(-time.Minute))
	for _, ch := range []string{"C0STAY", "C0GONE", "C0NEW", "C0OPS", "C0LATE"} {
		fake.Join(ch, "UBOB")
	}
	t.Setenv("OC_TEST_SLACK_BOT_TOKEN", "xoxb-test")
	t.Setenv("OC_TEST_SLACK_SIGNING", "signing-secret")
	d := newDrill(t)
	config := func(support, post, ops []string, extra map[string]any) []byte {
		return slackChannelsConfig(fake.URL, d.root, began.Add(-time.Hour), support, post, ops, extra)
	}
	if err := os.WriteFile(d.config, config([]string{"C0GONE", "C0STAY"}, nil, []string{"C0OPS"}, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	d.extra = []string{"--webhook-addr", "127.0.0.1:0"}
	d.start("")
	ctx := context.Background()
	doctor := func(name string) (client.Check, string) {
		r, err := d.c.Doctor(ctx, false)
		if err != nil {
			return client.Check{}, ""
		}
		c := check(r, name)
		return c, strings.Join(c.Items, "\n")
	}
	var addr string
	ready := func() bool {
		c, _ := doctor("webhooks")
		m := listenerAddr.FindStringSubmatch(c.Detail)
		_, lag := doctor("reconcile_lag")
		if m == nil || strings.Count(lag, ": reconciled") != 2 {
			return false
		}
		addr = m[1]
		return true
	}
	d.until("both entries reconciled", 30*time.Second, ready)
	push := func(scope string, body []byte) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/slack/"+scope+"/helpdesk", bytes.NewReader(body))
		req.Header = slacktest.Headers("signing-secret", body, time.Now())
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	// say posts a message now and pushes it, for the answer it gets.
	say := func(scope, channel, thread, text string, want int) (string, []byte) {
		t.Helper()
		fake.SetClock(time.Now().Add(-time.Second))
		ts := ""
		if thread == "" {
			ts = fake.Post(channel, "UALICE", text)
		} else {
			ts = fake.Reply(channel, thread, "UALICE", text)
		}
		body := fake.MessageEvent(channel, ts)
		if code := push(scope, body); code != want {
			t.Fatalf("%s in %s: answered %d, want %d", text, channel, code, want)
		}
		return ts, body
	}
	answered := func(channel, thread string, n int) {
		t.Helper()
		d.until("reply "+channel, 30*time.Second, func() bool { return len(fake.AgentReplies(channel, thread)) == n })
	}
	works := func(scope string) []client.Work {
		page, err := d.c.Works(ctx, url.Values{"scope_id": {scope}, "limit": {"200"}})
		if err != nil {
			t.Fatal(err)
		}
		return page.Items
	}
	apply := func(next []byte) {
		t.Helper()
		current, err := d.c.Config(ctx)
		if err != nil {
			t.Fatal(err)
		}
		v, err := d.c.ValidateConfig(ctx, json.RawMessage(next))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = d.c.ApplyConfigText(ctx, next, v.CandidateHash, current.Generation, "channels-"+v.CandidateHash[:12]); err != nil {
			t.Fatal(err)
		}
	}
	reported := func() bool { return d.extensionLogged("slack", "restart_required") }
	starts := func() []string {
		_, items := doctor("slack")
		for _, item := range strings.Split(items, "\n") {
			if strings.HasPrefix(item, "slack/ops: ") {
				_, note, _ := strings.Cut(item, "claims threads begun from ")
				return regexp.MustCompile(`20[0-9-]+T[0-9:]+Z`).FindAllString(note, -1)
			}
		}
		return nil
	}

	stay, _ := say("support", "C0STAY", "", "The VPN drops every hour", http.StatusOK)
	answered("C0STAY", stay, 1)
	gone, _ := say("support", "C0GONE", "", "Look into this, take your time", http.StatusOK)
	d.until("a turn under way in the channel to go", 30*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(d.root, "started"))
		return err == nil
	})
	early, refused := say("support", "C0NEW", "", "You're invited: can you help?", http.StatusMisdirectedRequest)
	// The ops entry has no claim_from, so what it claims in the channel turns
	// on when it was written: one that long before the apply is history,
	// though it was delivered, and refused, only now.
	fake.SetClock(time.Now().Add(-2 * slack.MaxSkew))
	old := fake.Post("C0LATE", "UALICE", "Asked long before the channel was added")
	history := fake.MessageEvent("C0LATE", old)
	if code := push("ops", history); code != http.StatusMisdirectedRequest {
		t.Fatalf("a message from before the channel was added: %d", code)
	}
	invited, asked := say("ops", "C0LATE", "", "You're invited: can you help?", http.StatusMisdirectedRequest)
	first := starts()
	if len(first) != 1 {
		t.Fatalf("the ops entry's start points before the apply: %v", first)
	}
	before := works("support")

	apply(config([]string{"C0NEW", "C0STAY"}, []string{"C0NEW"}, []string{"C0LATE", "C0OPS"}, nil))

	t.Run("an added channel", func(t *testing.T) {
		if code := push("support", refused); code != http.StatusOK {
			t.Fatalf("the refused message, delivered again: %d", code)
		}
		answered("C0NEW", early, 1)
		fresh, _ := say("support", "C0NEW", "", "And another thing", http.StatusOK)
		answered("C0NEW", fresh, 1)
	})
	t.Run("a channel that stays", func(t *testing.T) {
		say("support", "C0STAY", stay, "It dropped again: post the news", http.StatusOK)
		d.until("the post in the added channel", 30*time.Second, func() bool {
			b, _ := os.ReadFile(filepath.Join(d.root, "news"))
			return bytes.Contains(b, []byte(`"posted"`))
		})
		n := 0
		for _, w := range works("support") {
			for _, k := range w.CorrelationKeys {
				if strings.Contains(k.ExternalID, "C0STAY") {
					n++
					if w.ID != before[0].ID && w.ID != before[1].ID {
						t.Errorf("the thread's message started Work %s", w.ID)
					}
				}
			}
		}
		if n != 1 {
			t.Errorf("%d Work in the thread, want the one it had", n)
		}
	})
	t.Run("a removed channel", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(d.root, "release"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		d.until("the turn there to end", 30*time.Second, func() bool {
			for _, w := range works("support") {
				for _, k := range w.CorrelationKeys {
					if strings.Contains(k.ExternalID, gone) {
						return w.State == "ready"
					}
				}
			}
			return false
		})
		if b, _ := os.ReadFile(filepath.Join(d.root, "late")); !bytes.Contains(b, []byte("no longer watches channel C0GONE")) {
			t.Errorf("the turn's reply was answered %s", b)
		}
		say("support", "C0GONE", gone, "Are you there?", http.StatusMisdirectedRequest)
		say("support", "C0GONE", "", "Hello?", http.StatusMisdirectedRequest)
		s, err := d.c.Scope(ctx, "support")
		if err != nil {
			t.Fatal(err)
		}
		count := len(works("support"))
		if _, err := d.c.ReconcileScope(ctx, "support", s.Revision, "after-the-apply"); err != nil {
			t.Fatal(err)
		}
		d.settle()
		if n := len(fake.AgentReplies("C0GONE", gone)); n != 0 {
			t.Errorf("%d messages posted in the channel", n)
		}
		if n := len(works("support")); n != count {
			t.Errorf("a scan made %d more Work", n-count)
		}
		inGone := 0
		for _, e := range gateEvents(d.c, url.Values{"scope_id": {"support"}}) {
			if e.CorrelationKey != nil && strings.Contains(e.CorrelationKey.ExternalID, "C0GONE") {
				inGone++
			}
		}
		if inGone != 1 {
			t.Errorf("%d messages observed in the channel, want only the one before the apply", inGone)
		}
	})
	t.Run("start points", func(t *testing.T) {
		// The added channel's is the message refused there just before the
		// apply, so that is claimed when it is delivered again, by default
		// too. What was said there before it is history, as after a restart.
		for _, body := range [][]byte{history, asked} {
			if code := push("ops", body); code != http.StatusOK {
				t.Fatalf("a refused message, delivered again: %d", code)
			}
		}
		answered("C0LATE", invited, 1)
		fresh, _ := say("ops", "C0LATE", "", "Asked since", http.StatusOK)
		answered("C0LATE", fresh, 1)
		if n := len(works("ops")); n != 2 || len(fake.AgentReplies("C0LATE", old)) != 0 {
			t.Errorf("%d Work in the ops scope, want the refused message's and the later one's", n)
		}
		at, _ := slack.TSTime(invited)
		if now := starts(); len(now) != 2 || now[0] != first[0] || now[1] != at.Format(time.RFC3339) {
			t.Errorf("start points %v after the apply, want %s and the refused message's %s", now, first[0], at.Format(time.RFC3339))
		}
	})
	// A message refused in the removed channel is logged after anything the
	// apply reported.
	say("support", "C0GONE", "", "Anyone?", http.StatusMisdirectedRequest)
	d.until("the refusal in the log", 30*time.Second, func() bool {
		return d.extensionLogged("slack", `callback for no configured entry.*"C0GONE"`)
	})
	if c, items := doctor("slack"); c.Code != "ok" || reported() {
		t.Errorf("doctor's slack check after the apply: %s, restart_required reported: %v\n%s", c.Code, reported(), items)
	}
	// The control: another setting still waits for a restart, and says so.
	apply(config([]string{"C0NEW", "C0STAY"}, []string{"C0NEW"}, []string{"C0LATE", "C0OPS"}, map[string]any{"history_hours": 48}))
	d.until("a changed history_hours to report restart_required", 30*time.Second, reported)
	if c, items := doctor("slack"); c.Code != "restart_required" || !strings.Contains(items, "slack/support/helpdesk") || strings.Contains(items, "slack/ops/helpdesk doesn't") {
		t.Errorf("doctor's slack check once a restart is needed: %s\n%s", c.Code, items)
	}
	kept := starts()
	d.kill()
	d.start("")
	d.until("both entries after a restart", 30*time.Second, ready)
	if again := starts(); strings.Join(again, " ") != strings.Join(kept, " ") {
		t.Errorf("start points %v after a restart, were %v", again, kept)
	}
}
