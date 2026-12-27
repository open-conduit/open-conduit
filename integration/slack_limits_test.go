package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
	"github.com/open-conduit/open-conduit/storage"
)

// holdWork holds work with h, changing the Work as the runtime does; nil ends
// the hold. asked counts what the host is asked.
func (e *slEnv) holdWork(work domain.ID, h *inproc.HoldStatus, asked *int) {
	e.t.Helper()
	e.hold = func(_ context.Context, id domain.ID) (inproc.HoldStatus, bool, error) {
		*asked++
		if h == nil || id != work {
			return inproc.HoldStatus{}, false, nil
		}
		return *h, true, nil
	}
	e.read(func(tx storage.Tx) error {
		w, err := tx.Work(work)
		if err != nil {
			return err
		}
		return tx.PutWork(w, w.Revision)
	})
}

// A message whose run met the account's usage limit, and one that arrived
// while the account was already at it, each get one reply in the operator's
// words for usage_limit, with the reset in Slack's own date format where the
// text asks for it. The run is shown waiting, not failed (#1404).
func TestSlackUsageLimitIsToldOncePerMessage(t *testing.T) {
	resets := time.Date(2026, 12, 25, 5, 46, 0, 0, time.UTC)
	date := fmt.Sprintf("<!date^%d^{date_short} at {time}|25 Dec at 05:46 UTC>", resets.Unix())
	for name, c := range map[string]struct {
		text   string
		format string
		resets time.Time
		want   string
		blocks bool
	}{
		"plain text":        {"I'm at my limit. I'll carry on later.", "", resets, "I'm at my limit. I'll carry on later.", true},
		"with the reset":    {"**At my limit**: back {resets_at}. [Why?](https://example.com/limits?a=1&b=2)", "", resets, "*At my limit*: back " + date + ". <https://example.com/limits?a=1&amp;b=2|Why?>", false},
		"in Slack's syntax": {"*At my limit*: back {resets_at}.", "mrkdwn", resets, "*At my limit*: back " + date + ".", false},
		"no known reset":    {"I'll carry on {resets_at}.", "", time.Time{}, "I'll carry on when the limit resets.", true},
	} {
		for _, met := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, met by its run %v", name, met), func(t *testing.T) {
				text, _ := json.Marshal(c.text)
				extra := `,"failure_replies":{"enabled":true,"text":"It broke.","reasons":{"usage_limit":` + string(text) + `}},"progress":{"enabled":true,"after_seconds":0}`
				if c.format != "" {
					extra += `,"projection":{"format":"` + c.format + `"}`
				}
				e := newSlackEnv(t, extra, sl.IngressOptions{})
				root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
				e.sync()
				e.reconcile()
				e.route()
				w, _ := e.workFor(root)
				limited := domain.Outcome{Kind: domain.OutcomeFailed, Summary: "raw: hit your limit", Data: domain.Payload{Schema: "fixture.v1", Data: []byte(`{"reason":"usage_limit"}`)}}
				if met {
					e.failRun(w.ID, limited)
				}
				said := func() (out []sl.Message) {
					for _, m := range e.fake.Thread(slChannel, root) {
						if m.TS != root && m.User != slAlice && (len(m.Blocks) == 0 || m.Blocks[0]["type"] != "plan") {
							out = append(out, m)
						}
					}
					return out
				}
				asked := 0
				hold := &inproc.HoldStatus{Kind: inproc.HoldUsageLimit, Reason: "at its limit", At: e.clock.Now(), Until: e.clock.Now().Add(time.Hour), ResetsAt: c.resets}
				e.holdWork(w.ID, hold, &asked)
				e.converge()
				got := said()
				if len(got) != 1 || got[0].Text != c.want || (len(got[0].Blocks) > 0) != c.blocks {
					t.Fatalf("told %+v, want %q", got, c.want)
				}
				if title, _, _ := planOf(t, e.progress(root)[0]); title != "Waiting for a usage limit to lift" || !slices.Equal(e.fake.Reactions(slChannel, root), []string{"eyes"}) {
					t.Fatalf("shown as %q with reactions %v", title, e.fake.Reactions(slChannel, root))
				}
				// Nothing changes for hours: the host isn't asked again.
				before := asked
				for range 5 {
					e.converge()
				}
				if asked != before {
					t.Fatalf("a hold that didn't change was asked about %d times more", asked-before)
				}
				// Tried and held again, and after a restart: still the one.
				e.holdWork(w.ID, nil, &asked)
				e.converge()
				e.failRun(w.ID, limited)
				e.holdWork(w.ID, hold, &asked)
				e.converge()
				e.reopen()
				e.converge()
				if got := said(); len(got) != 1 {
					t.Fatalf("told again for the same message: %+v", got)
				}
				// The person's next message, while it is still held, is told.
				e.fake.Reply(slChannel, root, slAlice, "Any news?")
				e.sync()
				e.reconcile()
				e.route()
				e.converge()
				e.converge()
				if got := said(); len(got) != 2 || got[1].Text != c.want {
					t.Fatalf("after the next message: %+v", got)
				}
			})
		}
	}
}

// Nobody is told of an operator's own hold or one of another kind, of a limit
// that keeps back something other than their message, or with the setting off.
func TestSlackUsageLimitIsToldOnlyToWhoeverWaits(t *testing.T) {
	for name, c := range map[string]struct {
		extra string
		hold  inproc.HoldStatus
		read  bool
		want  int
	}{
		"control":             {slFailureReplies, inproc.HoldStatus{Kind: inproc.HoldUsageLimit}, false, 1},
		"an operator's hold":  {slFailureReplies, inproc.HoldStatus{Reason: "not today"}, false, 0},
		"a busy pool":         {slFailureReplies, inproc.HoldStatus{Kind: inproc.HoldCapacity}, false, 0},
		"a named refusal":     {slFailureReplies, inproc.HoldStatus{Kind: inproc.HoldCapacity, ReasonCode: "paused"}, false, 1},
		"named, long read":    {slFailureReplies, inproc.HoldStatus{Kind: inproc.HoldCapacity, ReasonCode: "paused"}, true, 0},
		"named, replies off":  {"", inproc.HoldStatus{Kind: inproc.HoldCapacity, ReasonCode: "paused"}, false, 0},
		"message long read":   {slFailureReplies, inproc.HoldStatus{Kind: inproc.HoldUsageLimit}, true, 0},
		"failure replies off": {"", inproc.HoldStatus{Kind: inproc.HoldUsageLimit}, false, 0},
		"an outage":           {slFailureReplies, slOutage(5 * time.Minute), false, 1},
		"an outage, read":     {slFailureReplies, slOutage(5 * time.Minute), true, 0},
		"an outage, no reply": {"", slOutage(5 * time.Minute), false, 0},
		"an outage's start":   {slFailureReplies, slOutage(time.Minute), false, 0},
		"an outage's try":     {slFailureReplies, slOutage(-time.Second), false, 0},
		"dry run":             {slFailureReplies + `,"projection":{"dry_run":true}`, inproc.HoldStatus{Kind: inproc.HoldUsageLimit}, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSlackEnv(t, c.extra, sl.IngressOptions{})
			root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
			e.sync()
			e.reconcile()
			e.route()
			w, _ := e.workFor(root)
			if c.read {
				e.inputsRead = true
			}
			c.hold.At = e.clock.Now()
			if c.hold.Kind == inproc.HoldOutage {
				c.hold.Until = e.clock.Now().Add(time.Duration(c.hold.Until.UnixNano()))
			}
			asked := 0
			e.holdWork(w.ID, &c.hold, &asked)
			e.converge()
			e.converge()
			if got := e.fake.AgentReplies(slChannel, root); len(got) != c.want {
				t.Fatalf("told %+v, want %d", got, c.want)
			}
		})
	}
}

// slOutage is a hold for an outage that is next tried after d.
func slOutage(d time.Duration) inproc.HoldStatus {
	return inproc.HoldStatus{Kind: inproc.HoldOutage, Reason: "for the operator", Until: time.Unix(0, int64(d)), ReasonCode: "provider_unavailable", Detail: "Anthropic isn't answering"}
}

// A message whose run met an outage is told once, in the entry's words for
// provider_unavailable or a built-in sentence, once the next try is some way
// off. The run is shown waiting for the service all along, not failed (#1681).
func TestSlackOutageIsToldOncePerMessage(t *testing.T) {
	for name, c := range map[string]struct{ reasons, want string }{
		"the entry's words": {`"provider_unavailable":"The model is down. I'll carry on by myself."`, "The model is down. I'll carry on by myself."},
		"built in":          {`"usage_limit":"At my limit."`, "I can't go on yet: Anthropic isn't answering. I'll carry on by myself once that changes."},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSlackEnv(t, `,"failure_replies":{"enabled":true,"text":"It broke.","reasons":{`+c.reasons+`}},"progress":{"enabled":true,"after_seconds":0}`, sl.IngressOptions{})
			root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
			e.sync()
			e.reconcile()
			e.route()
			w, _ := e.workFor(root)
			said := func() (out []string) {
				for _, m := range e.fake.AgentReplies(slChannel, root) {
					if len(m.Blocks) == 0 || m.Blocks[0]["type"] != "plan" {
						out = append(out, m.Text)
					}
				}
				return out
			}
			asked := 0
			for n, wait := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute} {
				e.failRun(w.ID, domain.Outcome{Kind: domain.OutcomeFailed, Summary: "raw: 529", Data: domain.Payload{Schema: "fixture.v1", Data: []byte(`{"reason":"provider_unavailable"}`)}})
				h := slOutage(0)
				h.At, h.Until = e.clock.Now(), e.clock.Now().Add(wait)
				e.holdWork(w.ID, &h, &asked)
				e.converge()
				e.converge()
				if got := said(); len(got) != min(n, 1) || n > 0 && got[0] != c.want {
					t.Fatalf("held for %s: told %q, want %q from the second try", wait, got, c.want)
				}
				if title, _, _ := planOf(t, e.progress(root)[0]); title != "Waiting: Anthropic isn't answering" || !slices.Equal(e.fake.Reactions(slChannel, root), []string{"eyes"}) {
					t.Fatalf("shown as %q with reactions %v", title, e.fake.Reactions(slChannel, root))
				}
				e.clock.Add(wait)
				e.holdWork(w.ID, nil, &asked)
				e.converge()
			}
		})
	}
}

// A message whose run needs a secret that isn't stored is told once, in the
// words a run that failed on it gets: the entry's for secret_unavailable, else
// its general text. The run is shown waiting, not failed, and neither says which
// secret (#1823).
func TestSlackMissingSecretIsToldOncePerMessage(t *testing.T) {
	for name, c := range map[string]struct{ reasons, want string }{
		"the entry's words": {`"secret_unavailable":"Connect a model: https://example.com/connect"`, "Connect a model: https://example.com/connect"},
		"its general text":  {`"usage_limit":"At my limit."`, "It broke."},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSlackEnv(t, `,"failure_replies":{"enabled":true,"text":"It broke.","reasons":{`+c.reasons+`}},"progress":{"enabled":true,"after_seconds":0}`, sl.IngressOptions{})
			root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
			e.sync()
			e.reconcile()
			e.route()
			w, _ := e.workFor(root)
			said := func() (out []string) {
				for _, m := range e.fake.AgentReplies(slChannel, root) {
					if len(m.Blocks) == 0 || m.Blocks[0]["type"] != "plan" {
						out = append(out, m.Text)
					}
				}
				return out
			}
			asked := 0
			for _, when := range []string{"held", "held again", "held after a restart"} {
				e.holdWork(w.ID, &inproc.HoldStatus{Kind: inproc.HoldSecret, Reason: "Waiting for the secret `openrouter` to be stored.", At: e.clock.Now(), ReasonCode: domain.FailureSecret, Detail: "the secret `openrouter` isn't stored"}, &asked)
				e.converge()
				e.converge()
				if got := said(); !slices.Equal(got, []string{c.want}) {
					t.Fatalf("%s: told %q, want %q once", when, got, c.want)
				}
				if title, _, _ := planOf(t, e.progress(root)[0]); title != "Waiting for a secret to be stored" || !slices.Equal(e.fake.Reactions(slChannel, root), []string{"eyes"}) {
					t.Fatalf("%s: shown as %q with reactions %v", when, title, e.fake.Reactions(slChannel, root))
				}
				e.holdWork(w.ID, nil, &asked)
				e.converge()
				if when == "held again" {
					e.reopen()
				}
			}
		})
	}
}

// A message whose launch was refused with a reason code is told in the entry's
// words for that code, or in a sentence around the provider's text, never in
// the entry's general text. Nothing in the provider's text is a mention or a
// link, with an end or without: the sentence is posted in Slack's own syntax,
// where it is escaped, and never in a markdown block, also when a later pass
// finishes the post from its record. With a code or without, the run is shown
// waiting for a runner (#1678).
func TestSlackCapacityRefusalIsTold(t *testing.T) {
	ends := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	date := fmt.Sprintf("<!date^%d^{date_short} at {time}|1 Jan at 00:00 UTC>", ends.Unix())
	const minutes = "the plan's 300 runner-minutes for this month are used up"
	for name, c := range map[string]struct {
		code, detail string
		ends         time.Time
		want         string
	}{
		"the entry's words":           {"runner_minutes", minutes, ends, "Out of *minutes* until " + date + "."},
		"the entry's words, no end":   {"runner_minutes", minutes, time.Time{}, "Out of **minutes** until when that changes."},
		"built in":                    {"over_quota", minutes, ends, "I can't start yet: " + minutes + ". I'll carry on by myself " + date + "."},
		"built in, no end":            {"paused", "runs are paused for the moment", time.Time{}, "I can't start yet: runs are paused for the moment. I'll carry on by myself when that changes."},
		"a text that is a sentence":   {"paused", "Runs are\npaused. ", time.Time{}, "I can't start yet: Runs are paused. I'll carry on by myself when that changes."},
		"no text":                     {"paused", "", time.Time{}, "I can't start yet. I'll carry on by myself when that changes."},
		"a text that would ping":      {"paused", "<!channel> {resets_at}", ends, "I can't start yet: &lt;!channel&gt; {resets_at}. I'll carry on by myself " + date + "."},
		"a text with markup, no end":  {"paused", "paused, see [status](https://example.test) <https://example.test|here> **now**", time.Time{}, "I can't start yet: paused, see [status](https://example.test) &lt;https://example.test|here&gt; **now**. I'll carry on by myself when that changes."},
		"a busy pool, which is quiet": {"", "", ends, ""},
	} {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, posted late %v", name, late), func(t *testing.T) {
				e := newSlackEnv(t, `,"failure_replies":{"enabled":true,"text":"It broke.","reasons":{"runner_minutes":"Out of **minutes** until {resets_at}.","usage_limit":"At my limit."}},"progress":{"enabled":true,"after_seconds":0}`, sl.IngressOptions{})
				root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
				e.sync()
				e.reconcile()
				e.route()
				w, _ := e.workFor(root)
				asked := 0
				e.holdWork(w.ID, &inproc.HoldStatus{Kind: inproc.HoldCapacity, Reason: "for the operator", At: e.clock.Now(), Until: e.clock.Now().Add(time.Hour), ResetsAt: c.ends, ReasonCode: c.code, Detail: c.detail}, &asked)
				if late {
					e.fake.RateLimit("chat.postMessage", 1, 1)
					var limit *sl.RateLimitError
					if _, err := e.projector.Converge(context.Background(), 50); !errors.As(err, &limit) || len(e.fake.AgentReplies(slChannel, root)) != 0 {
						t.Fatalf("the first post wasn't held back: %v", err)
					}
					e.clock.Add(time.Minute)
				}
				e.converge()
				e.converge()
				var got []sl.Message
				for _, m := range e.fake.AgentReplies(slChannel, root) {
					if len(m.Blocks) == 0 || m.Blocks[0]["type"] != "plan" {
						got = append(got, m)
					}
				}
				// Only the operator's own markdown, with no time in it, is
				// posted as markdown.
				markdown := c.code == "runner_minutes" && c.ends.IsZero()
				if c.want == "" && len(got) != 0 || c.want != "" && (len(got) != 1 || got[0].Text != c.want || (len(got[0].Blocks) > 0) != markdown) {
					t.Fatalf("told %+v, want %q, in a markdown block %v", got, c.want, markdown)
				}
				if title, _, _ := planOf(t, e.progress(root)[0]); title != "Waiting for a runner" || !slices.Equal(e.fake.Reactions(slChannel, root), []string{"eyes"}) {
					t.Fatalf("shown as %q with reactions %v", title, e.fake.Reactions(slChannel, root))
				}
			})
		}
	}
}

// TestDaemonSlackUsageLimit runs the composed daemon with Claude Code at its
// usage limit: the thread whose message met the limit and one that started
// while the account was already held are each told once, and a restart posts
// nothing again.
func TestDaemonSlackUsageLimit(t *testing.T) {
	fake := slacktest.New("T0TEAM", "xoxb-test")
	defer fake.Close()
	fake.AddAppToken("xapp-test")
	fake.SetClock(time.Now().Add(-time.Minute))
	fake.Join("C0SUPPORT", "UBOB")
	t.Setenv("OC_TEST_SLACK_BOT_TOKEN", "xoxb-test")
	t.Setenv("OC_TEST_SLACK_APP_TOKEN", "xapp-test")
	t.Setenv("OC_TEST_CLAUDE_PLAN", "plan-one")
	d := &limitDrill{drill: newDrill(t), reset: time.Now().Add(3 * time.Hour).Truncate(time.Second)}
	binary := filepath.Join(d.root, "claude")
	if err := os.WriteFile(binary, []byte(limitClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	d.set("reset", strconv.FormatInt(d.reset.Unix(), 10))
	d.set("limited", "plan-one")
	var cfg map[string]any
	_ = json.Unmarshal(slackDaemonConfigWith(fake.URL, map[string]any{"claim_from": "all",
		"failure_replies": map[string]any{"enabled": true, "text": "It broke.", "reasons": map[string]any{"usage_limit": "I'm at my limit until {resets_at}."}}}), &cfg)
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	scope["secret_refs"] = map[string]any{"plan": "env:OC_TEST_CLAUDE_PLAN"}
	b := scope["bindings"].([]any)[0].(map[string]any)
	b["executor"], b["requires"], b["secret_names"] = "claude-code", map[string]any{"toolbelt": "mcp"}, []string{"plan"}
	b["config"] = map[string]any{"binary": binary, "playbook": "-", "secret_env": map[string]string{"plan": "CLAUDE_CODE_OAUTH_TOKEN"}, "env": map[string]string{"FAKE_DIR": d.root, "CLAUDE_CONFIG_DIR": filepath.Join(d.root, "claude-config")}}
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("I'm at my limit until <!date^%d^{date_short} at {time}|%s>.", d.reset.Unix(), d.reset.UTC().Format("2 Jan at 15:04 UTC"))
	told := func(root string) []string {
		var out []string
		for _, m := range fake.AgentReplies("C0SUPPORT", root) {
			out = append(out, m.Text)
		}
		return out
	}
	first := fake.Post("C0SUPPORT", "UALICE", "The VPN drops every hour")
	d.start("")
	d.until("the first thread told", 60*time.Second, func() bool { return len(told(first)) > 0 })
	d.until("socket connected", 30*time.Second, func() bool { return fake.SocketsOpen() == 1 })
	fake.SetClock(time.Now())
	second := fake.Post("C0SUPPORT", "UCAROL", "I can't print")
	if fake.SocketSend(fake.MessageEvent("C0SUPPORT", second)) == "" {
		t.Fatal("no socket open")
	}
	d.until("the second thread told", 60*time.Second, func() bool { return len(told(second)) > 0 })
	d.kill()
	d.start("")
	d.until("socket reconnected", 30*time.Second, func() bool { return fake.SocketConnects() >= 2 && fake.SocketsOpen() == 1 })
	d.settle()
	for _, root := range []string{first, second} {
		if got := told(root); !slices.Equal(got, []string{want}) {
			t.Fatalf("told %q, want %q once", got, want)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(d.root, "launches")); strings.Count(string(b), "\n") != 1 {
		t.Fatalf("the second thread's run started though its account was at its limit:\n%s", b)
	}
}
