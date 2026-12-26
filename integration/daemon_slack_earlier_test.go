package integration_test

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
)

// lostDrill is a channel whose daemon's state is gone: it answered a mention
// in each of three threads and stopped for good. In one, somebody asked again
// before the time the operator gives for that; in another, a daemon nobody
// here knows has replied since.
type lostDrill struct {
	*drill
	fake    *slacktest.Server
	stopped time.Time
	// plain, late and running are the threads.
	plain, late, running string
}

func newLostDrill(t *testing.T) *lostDrill {
	t.Helper()
	fake := slacktest.New("T0TEAM", "xoxb-test")
	t.Cleanup(fake.Close)
	fake.AddAppToken("xapp-test")
	t.Setenv("OC_TEST_SLACK_BOT_TOKEN", "xoxb-test")
	t.Setenv("OC_TEST_SLACK_APP_TOKEN", "xapp-test")
	now := time.Now()
	d := &lostDrill{drill: newDrill(t), fake: fake, stopped: now.Add(-2 * time.Hour).UTC().Truncate(time.Second)}
	fake.SetClock(now.Add(-4 * time.Hour))
	fake.Join("C0SUPPORT", "UBOB")
	for _, thread := range []*string{&d.plain, &d.late, &d.running} {
		*thread = fake.Post("C0SUPPORT", "UALICE", "<@UBOT> can you help?")
	}
	d.write(nil)
	d.start("")
	for _, thread := range []string{d.plain, d.late, d.running} {
		d.replies(thread, 1)
	}
	d.kill()
	if err := os.RemoveAll(d.state); err != nil {
		t.Fatal(err)
	}
	d.c = nil
	fake.SetClock(now.Add(-3 * time.Hour))
	fake.Reply("C0SUPPORT", d.late, "UALICE", "<@UBOT> are you there?")
	fake.SetClock(now.Add(-time.Hour))
	c, err := sl.NewClient(sl.ConnectionConfig{APIURL: fake.URL}, func(context.Context, string) (string, error) { return "xoxb-test", nil }, sl.ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.PostMessage(context.Background(), sl.Post{Channel: "C0SUPPORT", ThreadTS: d.running, Text: "still here", Metadata: sl.Marker("another-daemon-work", "x", "i-running")}); err != nil {
		t.Fatal(err)
	}
	return d
}

func (d *lostDrill) entry(stopped *time.Time) []byte {
	entry := map[string]any{"start": "mention", "claim_from": "all"}
	if stopped != nil {
		entry["earlier_daemon_stopped_at"] = stopped.Format(time.RFC3339)
	}
	return slackDaemonConfigWith(d.fake.URL, entry)
}

func (d *lostDrill) write(stopped *time.Time) {
	d.t.Helper()
	if err := os.WriteFile(d.config, d.entry(stopped), 0o600); err != nil {
		d.t.Fatal(err)
	}
}

// replies waits until thread has n replies by agents.
func (d *lostDrill) replies(thread string, n int) {
	d.t.Helper()
	d.until("the replies in thread "+thread, 30*time.Second, func() bool { return len(d.fake.AgentReplies("C0SUPPORT", thread)) == n })
}

// say posts a message in thread now, sends it over the socket and waits until
// it is taken, and returns its Event's ID.
func (d *lostDrill) say(thread, text string) string {
	d.t.Helper()
	d.until("socket connected", 30*time.Second, func() bool { return d.fake.SocketsOpen() == 1 })
	d.fake.SetClock(time.Now().Add(-time.Second))
	ts := d.fake.Reply("C0SUPPORT", thread, "UALICE", text)
	env := d.fake.SocketSend(d.fake.MessageEvent("C0SUPPORT", ts))
	d.until("the message taken", 30*time.Second, func() bool { return d.fake.Acked(env) })
	for _, e := range gateEvents(d.c, url.Values{"scope_id": {"support"}}) {
		if strings.Contains(e.DeliveryID, "/message/"+ts+"@") {
			return e.ID
		}
	}
	d.t.Fatalf("no Event for the message %q", text)
	return ""
}

// refused is why the route started nothing for an Event.
func (d *lostDrill) refused(event string) string {
	d.t.Helper()
	var why []string
	d.until("the message routed", 30*time.Second, func() bool {
		r, err := d.c.EventRoute(context.Background(), event)
		if err != nil || !r.Routed {
			return false
		}
		why = nil
		for _, refusal := range r.Refusals {
			why = append(why, refusal.Reason)
		}
		return true
	})
	return strings.Join(why, "\n")
}

func (d *lostDrill) works() []client.Work {
	d.t.Helper()
	page, err := d.c.Works(context.Background(), url.Values{"scope_id": {"support"}})
	if err != nil {
		d.t.Fatal(err)
	}
	return page.Items
}

// scanned waits until the entry's first scan has ended, and returns the slack
// check.
func (d *lostDrill) scanned() (client.Check, string) {
	d.t.Helper()
	var c client.Check
	d.until("the first scan", 30*time.Second, func() bool {
		r, err := d.c.Doctor(context.Background(), false)
		if err != nil || !strings.Contains(strings.Join(check(r, "reconcile_lag").Items, "\n"), ": reconciled") {
			return false
		}
		c = check(r, "slack")
		return true
	})
	return c, strings.Join(c.Items, "\n")
}

// answersInPlain has somebody mention the app in the plain thread and write
// there again, and checks that one Work answers both.
func (d *lostDrill) answersInPlain() {
	d.t.Helper()
	had := len(d.works())
	d.say(d.plain, "<@UBOT> one more thing")
	d.replies(d.plain, 2)
	d.say(d.plain, "and another")
	d.replies(d.plain, 3)
	d.settle()
	works := d.works()
	if n := len(d.fake.AgentReplies("C0SUPPORT", d.plain)); n != 3 || len(works) != had+1 {
		d.t.Fatalf("%d replies by %d more Work, want one each to two messages by one Work", n-1, len(works)-had)
	}
}

// A daemon that starts with no state, and the time the earlier one stopped for
// good, answers a mention in a thread that one replied in, and carries on
// there. It answers nothing written before that time, and nothing in a thread
// some other daemon has replied in since (#1679).
func TestDaemonSlackAnswersInALostDaemonsThreads(t *testing.T) {
	d := newLostDrill(t)
	d.write(&d.stopped)
	d.start("")
	c, items := d.scanned()
	if c.Code != "state_not_moved" || !strings.Contains(items, "1 thread in C0SUPPORT has replies marked by Work this daemon has no record of, posted since earlier_daemon_stopped_at") {
		t.Fatalf("doctor says %s, want only the thread replied in since\n%s", c.Code, items)
	}
	d.settle()
	if works := d.works(); len(works) != 0 {
		t.Fatalf("Work made from what was written to the earlier daemon: %+v", works)
	}
	if why := d.refused(d.say(d.running, "<@UBOT> and you?")); !strings.Contains(why, "another daemon may still run") || !strings.Contains(why, "earlier_daemon_stopped_at") {
		t.Fatalf("a mention where another daemon replied since: %q", why)
	}
	d.answersInPlain()
	for thread, want := range map[string]int{d.late: 1, d.running: 2} {
		if n := len(d.fake.AgentReplies("C0SUPPORT", thread)); n != want {
			t.Errorf("thread %s has %d replies, want %d", thread, n, want)
		}
	}
}

// Without the setting a mention there starts nothing, and both the trace and
// doctor name the setting. Applying it to the running daemon, which by then has
// the thread recorded as another's, lets the next mention be answered.
func TestDaemonSlackLearnsThatTheEarlierDaemonIsGone(t *testing.T) {
	d := newLostDrill(t)
	d.write(nil)
	d.start("")
	c, items := d.scanned()
	if c.Code != "state_not_moved" || !strings.Contains(items, "3 threads in C0SUPPORT have replies marked by Work this daemon has no record of") || !strings.Contains(items, "earlier_daemon_stopped_at") {
		t.Fatalf("doctor says %s without the setting\n%s", c.Code, items)
	}
	if why := d.refused(d.say(d.plain, "<@UBOT> hello?")); !strings.Contains(why, "Work this daemon has no record of") || !strings.Contains(why, "earlier_daemon_stopped_at") {
		t.Fatalf("a mention without the setting: %q", why)
	}
	d.settle()
	if works := d.works(); len(works) != 0 {
		t.Fatalf("Work made without the setting: %+v", works)
	}

	ctx := context.Background()
	current, err := d.c.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}
	next := d.entry(&d.stopped)
	v, err := d.c.ValidateConfig(ctx, json.RawMessage(next))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.c.ApplyConfigText(ctx, next, v.CandidateHash, current.Generation, "earlier-daemon-stopped"); err != nil {
		t.Fatal(err)
	}
	d.until("doctor to leave out the threads it covers", 30*time.Second, func() bool {
		c, items = d.scanned()
		return strings.Contains(items, "1 thread in C0SUPPORT has replies marked by Work this daemon has no record of, posted since earlier_daemon_stopped_at")
	})
	if d.extensionLogged("slack", "restart_required") || strings.Contains(items, "restart") {
		t.Errorf("the setting waits for a restart\n%s", items)
	}
	d.answersInPlain()
}
