package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
)

// refusalDrill is a daemon whose Slack conversations run in the containers of
// an installed provider, a process of its own that refuses every launch while
// the drill says so.
type refusalDrill struct {
	*drill
	fake *slacktest.Server
	file string
}

func newRefusalDrill(t *testing.T, entry map[string]any) *refusalDrill {
	t.Helper()
	if testing.Short() {
		t.Skip("runs a daemon")
	}
	fake := slacktest.New("T0TEAM", "xoxb-test")
	t.Cleanup(fake.Close)
	fake.AddAppToken("xapp-test")
	fake.SetClock(time.Now().Add(-time.Minute))
	fake.Join("C0SUPPORT", "UBOB")
	t.Setenv("OC_TEST_SLACK_BOT_TOKEN", "xoxb-test")
	t.Setenv("OC_TEST_SLACK_APP_TOKEN", "xapp-test")
	d := &refusalDrill{drill: newDrill(t), fake: fake}
	d.file = filepath.Join(d.root, "refuse")
	bin := filepath.Join(d.root, "onepool-extension")
	if out, err := exec.Command("go", "build", "-o", bin, "./testdata/onepool").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	assemble(t, filepath.Join(d.root, "extensions"), bin)
	entry["claim_from"], entry["progress"] = "all", map[string]any{"enabled": true, "after_seconds": 0}
	var cfg map[string]any
	_ = json.Unmarshal(slackDaemonConfigWith(fake.URL, entry), &cfg)
	binding := cfg["scopes"].([]any)[0].(map[string]any)["bindings"].([]any)[0].(map[string]any)
	binding["container"] = map[string]any{"provider": "onepool", "config": map[string]any{
		"image": "example.test/pool@sha256:" + strings.Repeat("a", 64), "provider": map[string]any{"refuse": d.file}}}
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return d
}

// refuse has every launch from now on refused with r, asked again in three
// hours: only a release tries one sooner than the hour the daemon allows.
func (d *refusalDrill) refuse(r extension.NoCapacityError) {
	d.t.Helper()
	later := time.Now().Add(3 * time.Hour)
	r.RetryAt = &later
	raw, _ := json.Marshal(r)
	if err := os.WriteFile(d.file+".new", raw, 0o600); err != nil {
		d.t.Fatal(err)
	}
	if err := os.Rename(d.file+".new", d.file); err != nil {
		d.t.Fatal(err)
	}
}

// connected waits for the n-th connection of the daemon's socket to Slack.
func (d *refusalDrill) connected(n int) {
	d.t.Helper()
	d.until("the socket connected", 30*time.Second, func() bool { return d.fake.SocketConnects() >= n && d.fake.SocketsOpen() == 1 })
	d.fake.SetClock(time.Now())
}

// deliver pushes the message ts to the daemon.
func (d *refusalDrill) deliver(ts string) {
	d.t.Helper()
	if d.fake.SocketSend(d.fake.MessageEvent("C0SUPPORT", ts)) == "" {
		d.t.Fatal("no socket open")
	}
}

// post starts a thread and returns it.
func (d *refusalDrill) post(text string) string {
	d.t.Helper()
	root := d.fake.Post("C0SUPPORT", "UALICE", text)
	d.deliver(root)
	return root
}

// told is what the daemon said in a thread, its progress message apart, and
// title what that message shows ("" with none).
func (d *refusalDrill) told(root string) (out []string, title string) {
	for _, m := range d.fake.AgentReplies("C0SUPPORT", root) {
		if len(m.Blocks) > 0 && m.Blocks[0]["type"] == "plan" {
			title, _, _ = planOf(d.t, m)
			continue
		}
		out = append(out, m.Text)
	}
	return out, title
}

// waits waits for a thread to be shown waiting for a runner and told n times.
func (d *refusalDrill) waits(root string, n int) []string {
	d.t.Helper()
	var said []string
	d.until("the thread waiting for a runner and told", time.Minute, func() bool {
		var title string
		said, title = d.told(root)
		return len(said) >= n && title == "Waiting for a runner"
	})
	return said
}

// held is the capacity hold of the one Work held by a hold other than those
// in not.
func (d *refusalDrill) held(not ...string) (work client.Work) {
	d.t.Helper()
	d.until("work held for capacity", 30*time.Second, func() bool {
		page, err := d.c.Works(context.Background(), nil)
		if err != nil {
			return false
		}
		for _, w := range page.Items {
			if full, err := d.c.Work(context.Background(), w.ID); err == nil && full.Hold != nil && full.Hold.Kind == "capacity" && !slices.Contains(not, full.Hold.EventID) {
				work = full
				return true
			}
		}
		return false
	})
	return work
}

func (d *refusalDrill) release(w client.Work) {
	d.t.Helper()
	if _, err := d.c.ReleaseWork(context.Background(), w.ID, w.Revision, "try now", "release-"+w.Hold.EventID); err != nil {
		d.t.Fatal(err)
	}
}

// slackTime is a time as a reply carries it: Slack shows it in each reader's
// own time zone.
func slackTime(t time.Time) string {
	return fmt.Sprintf("<!date^%d^{date_short} at {time}|%s>", t.Unix(), t.UTC().Format("2 Jan at 15:04 UTC"))
}

// TestDaemonSlackSaysWhyARunCantStart (#1678): a person whose message can't
// start because the provider refuses it with a reason code is told once why and
// until when, the whole time and not the next try's. The code and the time come
// from a provider in its own process and outlast a restart. A refusal without a
// code is only shown. Once there is room, each runs and answers in its thread.
func TestDaemonSlackSaysWhyARunCantStart(t *testing.T) {
	d := newRefusalDrill(t, map[string]any{"failure_replies": map[string]any{"enabled": true, "text": "It broke.",
		"reasons": map[string]any{"runner_minutes": "Out of runner-minutes until {resets_at}. Connect a model provider to go on now."}}})
	ends := time.Now().Add(5 * 24 * time.Hour).Truncate(time.Second)
	const used = "the plan's 300 runner-minutes for this month are used up"
	quota := "Out of runner-minutes until " + slackTime(ends) + ". Connect a model provider to go on now."
	d.refuse(extension.NoCapacityError{Reason: used, ReasonCode: "runner_minutes", EndsAt: &ends})
	d.start("")
	d.connected(1)

	first := d.post("The VPN drops every hour")
	if got := d.waits(first, 1); !slices.Equal(got, []string{quota}) {
		t.Fatalf("told %q, want %q", got, quota)
	}
	// Refused again at the next try, which is within the hour.
	w := d.held()
	if at, err := time.Parse(time.RFC3339, w.Hold.Until); err != nil || time.Until(at) > time.Hour {
		t.Fatalf("next tried at %v (%v), want within the hour", at, err)
	}
	if at, err := time.Parse(time.RFC3339, w.Hold.EndsAt); err != nil || !at.Equal(ends) || w.Hold.Capacity != "container" || w.Hold.Detail != used {
		t.Fatalf("held until %v (%v) by %+v, want the quota's end and why", at, err, w.Hold)
	}
	d.release(w)
	w = d.held(w.Hold.EventID)
	d.settle()
	if got := d.waits(first, 1); !slices.Equal(got, []string{quota}) {
		t.Fatalf("refused again, told %q", got)
	}
	// A new message is told from the hold the daemon that placed it left.
	d.kill()
	d.start("")
	d.connected(2)
	d.deliver(d.fake.Reply("C0SUPPORT", first, "UALICE", "Any news?"))
	if got := d.waits(first, 2); !slices.Equal(got, []string{quota, quota}) {
		t.Fatalf("after a new message, told %q", got)
	}
	if h := d.held().Hold; h.EventID != w.Hold.EventID {
		t.Fatalf("held by %s after the restart, want the same hold %s", h.EventID, w.Hold.EventID)
	}

	d.refuse(extension.NoCapacityError{Reason: used, ReasonCode: "over_plan", EndsAt: &ends})
	second := d.post("I can't print")
	if got, want := d.waits(second, 1), "I can't start yet: "+used+". I'll carry on by myself "+slackTime(ends)+"."; !slices.Equal(got, []string{want}) {
		t.Fatalf("with no words for the code, told %q, want %q", got, want)
	}
	d.refuse(extension.NoCapacityError{Reason: "runs are paused for the moment", ReasonCode: "paused"})
	third := d.post("My laptop is slow")
	if got, want := d.waits(third, 1), "I can't start yet: runs are paused for the moment. I'll carry on by myself when that changes."; !slices.Equal(got, []string{want}) {
		t.Fatalf("with no end, told %q, want %q", got, want)
	}
	d.refuse(extension.NoCapacityError{Reason: "four runners are busy"})
	fourth := d.post("The door won't open")
	d.waits(fourth, 0)
	d.settle()
	if got, title := d.told(fourth); len(got) != 0 || title != "Waiting for a runner" {
		t.Fatalf("a busy pool: told %q, shown as %q", got, title)
	}

	if err := os.Remove(d.file); err != nil {
		t.Fatal(err)
	}
	// The provider has one place: a run that finds it taken is held with no
	// code, and goes on as the place is freed.
	var waiting []client.Work
	var seen []string
	for range 4 {
		waiting = append(waiting, d.held(seen...))
		seen = append(seen, waiting[len(waiting)-1].Hold.EventID)
	}
	for _, w := range waiting {
		d.release(w)
	}
	for root, n := range map[string]int{first: 3, second: 2, third: 2, fourth: 1} {
		d.until("the answer in its thread", time.Minute, func() bool {
			got, title := d.told(root)
			return len(got) == n && got[n-1] == "Looking into it." && title == "Done"
		})
	}
}

// TestDaemonSlackKeepsQuietAboutARefusal: with failure_replies off nobody is
// told, whatever the refusal says. The run is still shown waiting.
func TestDaemonSlackKeepsQuietAboutARefusal(t *testing.T) {
	d := newRefusalDrill(t, map[string]any{})
	ends := time.Now().Add(5 * 24 * time.Hour)
	d.refuse(extension.NoCapacityError{Reason: "all used up", ReasonCode: "runner_minutes", EndsAt: &ends})
	d.start("")
	d.connected(1)
	root := d.post("The VPN drops every hour")
	d.waits(root, 0)
	d.settle()
	if got, title := d.told(root); len(got) != 0 || title != "Waiting for a runner" {
		t.Fatalf("told %q, shown as %q", got, title)
	}
}
