package integration_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
	"github.com/open-conduit/open-conduit/storage"
)

// failRun starts work's next attempt and fails it with o, leaving the Work
// ready as the scheduler does, its input kept for the next attempt; what follows is e.retry's to say.
func (e *slEnv) failRun(work domain.ID, o domain.Outcome) domain.ID {
	e.t.Helper()
	return e.failAttempt(e.startAttempt(work), o)
}

// failAttempt fails a started attempt with o, leaving its Work ready.
func (e *slEnv) failAttempt(attempt domain.ID, o domain.Outcome) domain.ID {
	e.t.Helper()
	e.read(func(tx storage.Tx) error {
		for _, st := range []domain.ExecutionState{domain.ExecutionRunning, domain.ExecutionFailed} {
			x, err := tx.Execution(attempt)
			if err != nil {
				return err
			}
			if x.State == st {
				continue
			}
			x.State = st
			if st == domain.ExecutionFailed {
				x.Outcome = &o
			}
			if err := tx.PutExecution(x, x.Revision); err != nil {
				return err
			}
		}
		x, err := tx.Execution(attempt)
		if err != nil {
			return err
		}
		w, err := tx.Work(x.WorkID)
		if err != nil || w.State == domain.WorkReady {
			return err
		}
		w.State = domain.WorkReady
		return tx.PutWork(w, w.Revision)
	})
	return attempt
}

const slFailureReplies = `,"failure_replies":{"enabled":true,"text":"It broke.","reasons":{"secret_unavailable":"Connect a model: https://example.com/connect","auth":"Reconnect your model."}}`

// With failure_replies on, a run that failed and isn't tried again soon gets
// one reply for the person's message, in the operator's words for its
// reason; later failures for the same message and a restart post nothing
// more, and the person's next message is told of its own failure.
func TestSlackFailedRunIsToldOncePerMessage(t *testing.T) {
	e := newSlackEnv(t, slFailureReplies+`,"progress":{"enabled":true,"after_seconds":0}`, sl.IngressOptions{})
	var next inproc.RetryStatus
	e.retry = func(context.Context, domain.ID) (inproc.RetryStatus, bool, error) { return next, true, nil }
	root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
	e.sync()
	e.reconcile()
	e.route()
	w, _ := e.workFor(root)
	said := func() []string {
		var out []string
		for _, m := range e.fake.Thread(slChannel, root) {
			if m.TS != root && m.User != slAlice && (len(m.Blocks) == 0 || m.Blocks[0]["type"] != "plan") {
				out = append(out, m.Text)
			}
		}
		return out
	}
	plan := func(i int) string {
		title, _, _ := planOf(t, e.progress(root)[i])
		return title
	}

	// Tried again within seconds: nothing is said.
	x := e.failRun(w.ID, domain.FailedOutcome(domain.FailureSecret, "secret resolution failed"))
	next = inproc.RetryStatus{Execution: x, Failures: 1, Blocked: true, EligibleAt: e.clock.Now().Add(10 * time.Second)}
	e.converge()
	if got := said(); len(got) != 0 || plan(0) != "Starting" {
		t.Fatalf("a failure about to be retried: %q, plan %q", got, plan(0))
	}
	// The retry is due, so the attempt is about to start.
	next = inproc.RetryStatus{Execution: x, Failures: 1}
	e.converge()
	if got := said(); len(got) != 0 {
		t.Fatalf("a retry about to start: %q", got)
	}

	// The next one is minutes away.
	x = e.failRun(w.ID, domain.FailedOutcome(domain.FailureSecret, "secret resolution failed"))
	next = inproc.RetryStatus{Execution: x, Failures: 2, Blocked: true, EligibleAt: e.clock.Now().Add(10 * time.Minute)}
	e.converge()
	want := []string{"Connect a model: https://example.com/connect"}
	if got := said(); !slices.Equal(got, want) || plan(0) != "Failed" {
		t.Fatalf("a failure that stands: %q, plan %q", got, plan(0))
	}
	if got := e.fake.Reactions(slChannel, root); !slices.Equal(got, []string{"x"}) {
		t.Fatalf("reactions: %v", got)
	}
	// Retries spent, for another reason, and a restart: still the one.
	x = e.failRun(w.ID, domain.Outcome{Kind: domain.OutcomeFailed, Summary: "raw provider error", Data: domain.Payload{Schema: "fixture.v1", Data: []byte(`{"reason":"auth"}`)}})
	next = inproc.RetryStatus{Execution: x, Failures: 3, Blocked: true, Exhausted: true}
	e.converge()
	e.reopen()
	e.clock.t = e.clock.t.Add(time.Minute)
	e.converge()
	if got := said(); !slices.Equal(got, want) {
		t.Fatalf("told again for the same message: %q", got)
	}

	// The next message is told of its own failure, in that reason's words;
	// the first run stays shown as failed.
	e.fake.Reply(slChannel, root, slAlice, "Any news?")
	e.sync()
	e.reconcile()
	e.route()
	next = inproc.RetryStatus{Execution: x}
	e.converge()
	if got := said(); !slices.Equal(got, want) || plan(0) != "Failed" || plan(1) != "Starting" {
		t.Fatalf("after the next message: %q, plans %q %q", got, plan(0), plan(1))
	}
	x = e.failRun(w.ID, domain.Outcome{Kind: domain.OutcomeFailed, Summary: "raw provider error", Data: domain.Payload{Schema: "fixture.v1", Data: []byte(`{"reason":"auth"}`)}})
	next = inproc.RetryStatus{Execution: x, Failures: 1, Blocked: true, Exhausted: true}
	e.converge()
	want = append(want, "Reconnect your model.")
	if got := said(); !slices.Equal(got, want) || plan(1) != "Failed" {
		t.Fatalf("the second message's failure: %q, plan %q", got, plan(1))
	}
}

// A failure with no text of its own gets the default, a run that declared
// its own reply speaks for itself, and an old failure or one while the
// setting is off is not told.
func TestSlackFailedRunRepliesOnlyWhereAsked(t *testing.T) {
	spoke, _ := json.Marshal(sl.ReplyDeclaration{Text: "I couldn't reach the database."})
	for name, c := range map[string]struct {
		extra string
		o     domain.Outcome
		later time.Duration
		want  []string
	}{
		"another reason": {slFailureReplies, domain.FailedOutcome(domain.FailureSandbox, "sandbox unavailable"), 0, []string{"It broke."}},
		"no reason":      {slFailureReplies, domain.Outcome{Kind: domain.OutcomeFailed, Summary: "raw error"}, 0, []string{"It broke."}},
		"built-in text":  {`,"failure_replies":{"enabled":true}`, domain.Outcome{Kind: domain.OutcomeFailed}, 0, []string{sl.DefaultFailureText}},
		"its own reply":  {slFailureReplies, domain.Outcome{Kind: domain.OutcomeFailed, Data: domain.Payload{Schema: sl.ReplySchema, Data: spoke}}, 0, []string{"I couldn't reach the database."}},
		"days ago":       {slFailureReplies, domain.Outcome{Kind: domain.OutcomeFailed}, 48 * time.Hour, nil},
		"off":            {"", domain.Outcome{Kind: domain.OutcomeFailed}, 0, nil},
		"dry run":        {slFailureReplies + `,"projection":{"dry_run":true}`, domain.Outcome{Kind: domain.OutcomeFailed}, 0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSlackEnv(t, c.extra, sl.IngressOptions{})
			root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
			e.sync()
			e.reconcile()
			e.route()
			w, _ := e.workFor(root)
			x := e.failRun(w.ID, c.o)
			e.retry = func(context.Context, domain.ID) (inproc.RetryStatus, bool, error) {
				return inproc.RetryStatus{Execution: x, Failures: 1, Blocked: true, Exhausted: true}, true, nil
			}
			e.clock.t = e.clock.t.Add(c.later)
			e.converge()
			e.converge()
			var got []string
			for _, m := range e.fake.AgentReplies(slChannel, root) {
				got = append(got, m.Text)
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("replies %q, want %q", got, c.want)
			}
		})
	}
}

// TestDaemonSlackFailureReplies runs the composed daemon with a conversation
// whose model key isn't stored, one whose key is refused (401) and one out
// of credit (402): each thread gets one reply, the operator's for that
// reason, and a restart posts nothing again.
func TestDaemonSlackFailureReplies(t *testing.T) {
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(raw), "poor-model") {
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte(`{"error":{"message":"raw: insufficient credits"}}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"raw: bad key"}}`))
	}))
	defer model.Close()
	fake := slacktest.New("T0TEAM", "xoxb-test")
	defer fake.Close()
	fake.AddAppToken("xapp-test")
	fake.SetClock(time.Now().Add(-time.Minute))
	want := map[string]string{"C0NOKEY": "Connect OpenRouter: https://example.com/connect", "C0BADKEY": "Your key was refused.", "C0POOR": "You are out of credit."}
	roots := map[string]string{}
	var channels []string
	for _, c := range []string{"C0NOKEY", "C0BADKEY", "C0POOR"} {
		fake.Join(c, "UBOB")
		channels = append(channels, c)
		roots[c] = fake.Post(c, "UALICE", "The VPN drops every hour")
	}
	t.Setenv("OC_TEST_SLACK_BOT_TOKEN", "xoxb-test")
	t.Setenv("OC_TEST_SLACK_APP_TOKEN", "xapp-test")
	t.Setenv("OC_TEST_MODEL_KEY", "sk-test")
	var cfg map[string]any
	_ = json.Unmarshal(slackDaemonConfigWith(fake.URL, map[string]any{"claim_from": "all", "channels": channels,
		"failure_replies": map[string]any{"enabled": true, "text": "It broke.", "reasons": map[string]any{
			"secret_unavailable": want["C0NOKEY"], "auth": want["C0BADKEY"], "no_credit": want["C0POOR"]}}}), &cfg)
	scope := cfg["scopes"].([]any)[0].(map[string]any)
	scope["secret_refs"] = map[string]any{"missing": "env:OC_TEST_UNSET_KEY", "key": "env:OC_TEST_MODEL_KEY"}
	ops := scope["bindings"].([]any)[0].(map[string]any)["operations"]
	var bindings, routes []any
	for _, b := range []struct{ name, channel, secret, model string }{
		{"nokey", "C0NOKEY", "missing", "m"}, {"badkey", "C0BADKEY", "key", "m"}, {"poor", "C0POOR", "key", "poor-model"}} {
		bindings = append(bindings, map[string]any{"name": b.name, "executor": "chat-completions", "requires": map[string]any{"toolbelt": "sdk"}, "operations": ops,
			"secret_names": []any{b.secret}, "config": map[string]any{"base_url": model.URL + "/v1", "model": b.model, "api_key_secret": b.secret}})
		routes = append(routes, map[string]any{"name": b.name, "handler": "slack", "binding": b.name, "active_policy": "queue", "config": map[string]any{"channels": []any{b.channel}}})
	}
	scope["bindings"], scope["routes"] = bindings, routes
	raw, _ := json.Marshal(cfg)
	d := newDrill(t)
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		for c, text := range want {
			if got := fake.AgentReplies(c, roots[c]); len(got) != 1 || got[0].Text != text {
				t.Fatalf("%s, %s: %+v, want %q once", when, c, got, text)
			}
		}
	}
	d.start("")
	d.until("every thread is told", 60*time.Second, func() bool {
		for c := range want {
			if len(fake.AgentReplies(c, roots[c])) == 0 {
				return false
			}
		}
		return true
	})
	d.settle()
	check("first run")
	d.kill()
	d.start("")
	d.until("socket reconnected", 30*time.Second, func() bool { return fake.SocketConnects() >= 2 && fake.SocketsOpen() == 1 })
	d.settle()
	check("after a restart")
}

// TestDaemonSlackFailureRepliesFollowTheConfig changes failure_replies on the
// running daemon (#1680): the next failed run is told in the new words, told
// nothing while they are off, and told again once they are back, with no
// restart asked for.
func TestDaemonSlackFailureRepliesFollowTheConfig(t *testing.T) {
	fake := slacktest.New("T0TEAM", "xoxb-test")
	defer fake.Close()
	fake.AddAppToken("xapp-test")
	fake.SetClock(time.Now().Add(-time.Minute))
	fake.Join("C0SUPPORT", "UBOB")
	t.Setenv("OC_TEST_SLACK_BOT_TOKEN", "xoxb-test")
	t.Setenv("OC_TEST_SLACK_APP_TOKEN", "xapp-test")
	config := func(replies map[string]any) []byte {
		entry := map[string]any{"claim_from": "all"}
		if replies != nil {
			entry["failure_replies"] = replies
		}
		var cfg map[string]any
		_ = json.Unmarshal(slackDaemonConfigWith(fake.URL, entry), &cfg)
		binding := cfg["scopes"].([]any)[0].(map[string]any)["bindings"].([]any)[0].(map[string]any)
		binding["config"] = map[string]any{"command": "exit 1"}
		raw, _ := json.Marshal(cfg)
		return raw
	}
	says := func(text string) map[string]any { return map[string]any{"enabled": true, "text": text} }
	d := newDrill(t)
	if err := os.WriteFile(d.config, config(says("Connect Claude Code again.")), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	d.until("socket connected", 30*time.Second, func() bool { return fake.SocketsOpen() == 1 })
	ctx := context.Background()
	apply := func(key string, replies map[string]any) {
		t.Helper()
		next := config(replies)
		current, err := d.c.Config(ctx)
		if err != nil {
			t.Fatal(err)
		}
		v, err := d.c.ValidateConfig(ctx, json.RawMessage(next))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = d.c.ApplyConfigText(ctx, next, v.CandidateHash, current.Generation, key); err != nil {
			t.Fatal(err)
		}
		report, err := d.c.Doctor(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		if c := check(report, "slack"); c.Code != "ok" {
			t.Fatalf("%s: doctor's slack check after the apply: %+v", key, c)
		}
	}
	// ask starts a conversation whose run fails, and returns its thread.
	ask := func() string {
		t.Helper()
		fake.SetClock(time.Now())
		root := fake.Post("C0SUPPORT", "UALICE", "The VPN drops every hour")
		if fake.SocketSend(fake.MessageEvent("C0SUPPORT", root)) == "" {
			t.Fatal("no socket open")
		}
		d.until("its run to fail", 30*time.Second, func() bool {
			works, err := d.c.Works(ctx, url.Values{"scope_id": {"support"}, "limit": {"200"}})
			if err != nil {
				return false
			}
			for _, w := range works.Items {
				for _, k := range w.CorrelationKeys {
					if strings.Contains(k.ExternalID, root) {
						runs, err := d.c.Executions(ctx, url.Values{"work_id": {w.ID}})
						return err == nil && len(runs.Items) == 1 && runs.Items[0].State == "failed"
					}
				}
			}
			return false
		})
		return root
	}
	told := func(when, root, want string) {
		t.Helper()
		d.until("the reply "+when, 30*time.Second, func() bool { return len(fake.AgentReplies("C0SUPPORT", root)) > 0 })
		d.settle()
		if got := fake.AgentReplies("C0SUPPORT", root); len(got) != 1 || got[0].Text != want {
			t.Fatalf("%s: %+v, want %q once", when, got, want)
		}
	}

	first := ask()
	told("before any change", first, "Connect Claude Code again.")
	apply("other-words", says("Add credit at OpenRouter."))
	told("with other words", ask(), "Add credit at OpenRouter.")
	told("for the run before them", first, "Connect Claude Code again.")
	apply("off", nil)
	quiet := ask()
	d.settle()
	if got := fake.AgentReplies("C0SUPPORT", quiet); len(got) != 0 {
		t.Fatalf("told while the replies are off: %+v", got)
	}
	apply("on", says("It broke."))
	told("turned on again", ask(), "It broke.")
}

// eventReads records where each read of a Work's Events starts.
type eventReads struct {
	storage.Store
	after []uint64
}

func (s *eventReads) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return s.Store.Transact(ctx, g, func(tx storage.Tx) error { return fn(eventReadsTx{tx, s}) })
}

type eventReadsTx struct {
	storage.Tx
	s *eventReads
}

func (t eventReadsTx) WorkEvents(work domain.ID, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	t.s.after = append(t.s.after, after)
	return t.Tx.WorkEvents(work, after, limit)
}

// Work whose retries are spent stays ready and is looked at every pass: once
// its message is found, a pass reads only the Events since, and still sees
// the person's next message.
func TestSlackFailedRunReadsOnlyNewEvents(t *testing.T) {
	e := newSlackEnv(t, slFailureReplies, sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "Why is checkout slow?")
	e.sync()
	e.reconcile()
	e.route()
	w, _ := e.workFor(root)
	x := e.failRun(w.ID, domain.Outcome{Kind: domain.OutcomeFailed})
	reads := &eventReads{Store: e.store}
	p, err := sl.NewProjector(sl.ProjectorOptions{Store: reads, Client: e.client, Settings: e.settings, Now: e.clock.Now,
		Retry: func(context.Context, domain.ID) (inproc.RetryStatus, bool, error) {
			return inproc.RetryStatus{Execution: x, Failures: 1, Blocked: true}, true, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	pass := func(want int) []uint64 {
		t.Helper()
		reads.after = nil
		if _, err := p.Converge(context.Background(), 50); err != nil {
			t.Fatal(err)
		}
		if got := len(e.fake.AgentReplies(slChannel, root)); got != want {
			t.Fatalf("%d replies, want %d", got, want)
		}
		return reads.after
	}
	pass(1)
	if got := pass(1); len(got) != 1 || got[0] == 0 {
		t.Fatalf("a told failure's events were read from %v, want once, after its message", got)
	}
	e.fake.Reply(slChannel, root, slAlice, "Any news?")
	e.sync()
	e.reconcile()
	e.route()
	pass(2)
}
