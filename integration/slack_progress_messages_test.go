package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	sl "github.com/open-conduit/open-conduit/extensions/slack"
	"github.com/open-conduit/open-conduit/extensions/slack/slacktest"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// write posts a person's replies in the thread close together and routes
// them, with no pass between them, returning each one's ts.
func (e *slEnv) write(root string, texts ...string) []string {
	e.t.Helper()
	var out []string
	for i, text := range texts {
		out = append(out, e.fake.Reply(slChannel, root, []string{slAlice, slBob}[i%2], text))
	}
	e.sync()
	e.reconcile()
	e.route()
	return out
}

// takeTurn starts work's next attempt as the scheduler does: it takes in
// every message waiting.
func (e *slEnv) takeTurn(work domain.ID) domain.ID {
	e.t.Helper()
	attempt := e.startAttempt(work)
	e.takeIn(work, attempt)
	e.moveWork(work, domain.WorkRunning)
	return attempt
}

func (e *slEnv) takeIn(work, attempt domain.ID) {
	e.t.Helper()
	e.read(func(tx storage.Tx) error {
		_, err := runtime.ConsumeInputsInTx(tx, work, attempt)
		return err
	})
}

// wantEach checks the reaction on each message.
func (e *slEnv) wantEach(when string, want map[string]string) {
	e.t.Helper()
	for ts, name := range want {
		var reactions []string
		if name != "" {
			reactions = []string{name}
		}
		if got := e.fake.Reactions(slChannel, ts); !slices.Equal(got, reactions) {
			m, _ := e.fake.Message(slChannel, ts)
			e.t.Fatalf("%s: %q has %v, want %v", when, m.Text, got, reactions)
		}
	}
}

// Messages that arrive between two passes each get eyes on the next, and one
// turn takes them all in: they are one run, with one progress message, and
// each changes with it, whether it hands back, goes on, fails or is stopped.
func TestSlackProgressReactsToEveryMessageOfARun(t *testing.T) {
	for name, c := range map[string]struct {
		end  func(*slEnv, domain.ID, domain.ID)
		want string
		plan string
	}{
		"handed back": {func(e *slEnv, _, attempt domain.ID) { e.finishAttempt(attempt, domain.WorkWaiting, "") }, "white_check_mark", "Done"},
		"completed":   {func(e *slEnv, _, attempt domain.ID) { e.finishAttempt(attempt, domain.WorkCompleted, "") }, "white_check_mark", "Done"},
		"stopped":     {func(e *slEnv, work, _ domain.ID) { e.moveWork(work, domain.WorkCancelled) }, "octagonal_sign", "Stopped"},
		"failed": {func(e *slEnv, _, attempt domain.ID) {
			e.failAttempt(attempt, domain.FailedOutcome(domain.FailureSecret, "secret resolution failed"))
			e.retry = func(context.Context, domain.ID) (inproc.RetryStatus, bool, error) {
				return inproc.RetryStatus{Execution: attempt, Failures: 1, Blocked: true, Exhausted: true}, true, nil
			}
		}, "x", "Failed"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSlackEnv(t, `,"progress":{"enabled":true,"after_seconds":0}`+slFailureReplies, sl.IngressOptions{})
			e.converge()
			root := e.fake.Post(slChannel, slAlice, "Checkout is slow")
			more := e.write(root, "since this morning", "can you look?")
			w, _ := e.workFor(root)
			all := func(name string) map[string]string {
				return map[string]string{root: name, more[0]: name, more[1]: name}
			}
			e.converge()
			e.wantEach("waiting to start", all("eyes"))
			attempt := e.takeTurn(w.ID)
			e.converge()
			e.wantEach("in the run", all("eyes"))
			c.end(e, w.ID, attempt)
			for _, when := range []string{"once over", "a pass later"} {
				e.converge()
				e.wantEach(when, all(c.want))
			}
			shown := e.progress(root)
			if len(shown) != 1 {
				t.Fatalf("progress messages: %+v", shown)
			}
			if title, _, _ := planOf(t, shown[0]); title != c.plan {
				t.Fatalf("plan: %q, want %q", title, c.plan)
			}
			var replies []string
			for _, text := range e.fromApp(root) {
				if text == "Connect a model: https://example.com/connect" {
					replies = append(replies, text)
				}
			}
			if want := map[bool]int{true: 1}[name == "failed"]; len(replies) != want {
				t.Fatalf("%d failure replies, want %d", len(replies), want)
			}
			if name == "handed back" {
				// A timer wakes the run: every message in it goes on.
				e.moveWork(w.ID, domain.WorkRunning)
				e.converge()
				e.wantEach("going on", all("eyes"))
			}
			calls := e.fake.Calls("reactions.add") + e.fake.Calls("reactions.remove")
			e.reopen()
			e.converge()
			if got := e.fake.Calls("reactions.add") + e.fake.Calls("reactions.remove"); got != calls {
				t.Fatalf("a pass with nothing new set %d reactions", got-calls)
			}
		})
	}
}

// An entry's own titles are shown for the states it names, in the plan, its
// one task and the message's text, and the built-in ones for the others.
func TestSlackProgressTakesTheEntrysTitles(t *testing.T) {
	long := strings.Repeat("済", 150)
	e := newSlackEnv(t, `,"progress":{"enabled":true,"after_seconds":0,"titles":{"working":"`+long+`","done":"Fertig & gut"}}`, sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "Checkout is slow")
	e.write(root)
	w, _ := e.workFor(root)
	e.wantPlan("waiting to start", root, "Starting", "eyes", shownTask{"Starting", "in_progress"})
	attempt := e.takeTurn(w.ID)
	e.wantPlan("in the run", root, long, "eyes", shownTask{long, "in_progress"})
	e.finishAttempt(attempt, domain.WorkWaiting, "")
	e.wantPlan("once over", root, "Fertig & gut", "white_check_mark", shownTask{"Fertig & gut", "complete"})
	if got := e.progress(root)[0].Text; got != "Fertig &amp; gut" {
		t.Fatalf("the message's text is %q", got)
	}
}

// A message that arrives while a run goes on gets eyes at once, and ends
// nothing: the run's own message keeps its eyes, and its progress message
// goes on. It then goes with whatever takes it in: the run, when the
// executor took it in mid-turn, or the next one, with any that waited with
// it.
func TestSlackProgressFollowsAMessageWrittenDuringARun(t *testing.T) {
	for _, midTurn := range []bool{true, false} {
		e := newSlackEnv(t, `,"progress":{"enabled":true,"after_seconds":0}`, sl.IngressOptions{})
		root := e.fake.Post(slChannel, slAlice, "Checkout is slow")
		e.write(root)
		w, _ := e.workFor(root)
		first := e.takeTurn(w.ID)
		e.converge()
		m := append(e.write(root, "and search"), e.write(root, "both since this morning")...)
		for range 2 {
			e.converge()
			e.wantEach("during the run", map[string]string{root: "eyes", m[0]: "eyes", m[1]: "eyes"})
		}
		if shown := e.progress(root); len(shown) != 1 {
			t.Fatalf("progress messages during the run: %+v", shown)
		} else if title, _, _ := planOf(t, shown[0]); title != "Working" {
			t.Fatalf("the run going on shows %q", title)
		}
		done := map[string]string{root: "white_check_mark", m[0]: "white_check_mark", m[1]: "white_check_mark"}
		if midTurn {
			e.takeIn(w.ID, first)
			e.finishAttempt(first, domain.WorkWaiting, "")
			e.converge()
			e.converge()
			e.wantEach("taken in mid-turn", done)
			if got := len(e.progress(root)); got != 1 {
				t.Fatalf("%d progress messages for one run", got)
			}
			continue
		}
		e.read(func(tx storage.Tx) error {
			x, err := tx.Execution(first)
			if err != nil {
				return err
			}
			x.State, x.Outcome = domain.ExecutionCompleted, &domain.Outcome{Kind: domain.OutcomeCompleted}
			return tx.PutExecution(x, x.Revision)
		})
		e.moveWork(w.ID, domain.WorkWaiting, domain.WorkReady)
		e.converge()
		e.wantEach("the next run about to start", map[string]string{root: "white_check_mark", m[0]: "eyes", m[1]: "eyes"})
		second := e.takeTurn(w.ID)
		e.converge()
		e.wantEach("the next run", map[string]string{root: "white_check_mark", m[0]: "eyes", m[1]: "eyes"})
		e.finishAttempt(second, domain.WorkWaiting, "")
		e.converge()
		e.wantEach("both over", done)
		if got := len(e.progress(root)); got != 2 {
			t.Fatalf("%d progress messages for two runs", got)
		}
	}
}

// A run over before any pass saw it live still shows on its messages how it
// went: one a later message followed, one that handed back and one whose
// Work finished.
func TestSlackProgressShowsARunOverBetweenPasses(t *testing.T) {
	e := newSlackEnv(t, `,"progress":{"enabled":true}`, sl.IngressOptions{})
	e.converge()
	root := e.fake.Post(slChannel, slAlice, "Checkout is slow")
	e.write(root)
	w, _ := e.workFor(root)
	e.finishAttempt(e.takeTurn(w.ID), domain.WorkReady, "")
	failed := e.write(root, "which service?")
	e.failAttempt(e.takeTurn(w.ID), domain.Outcome{Kind: domain.OutcomeFailed})
	last := e.write(root, "hello?")
	e.finishAttempt(e.takeTurn(w.ID), domain.WorkWaiting, "")
	other := e.fake.Post(slChannel, slBob, "Search is slow")
	e.write(other)
	o, _ := e.workFor(other)
	e.finishAttempt(e.takeTurn(o.ID), domain.WorkCompleted, "")
	for range 2 {
		e.converge()
		e.wantEach("over", map[string]string{root: "white_check_mark", failed[0]: "x", last[0]: "white_check_mark", other: "white_check_mark"})
	}
	if got := append(e.fromApp(root), e.fromApp(other)...); len(got) != 0 {
		t.Fatalf("the app wrote %q", got)
	}
}

// A run that hands off leaves its Work ready with nothing to start on: its
// message gets the tick, and keeps it when an Event that isn't its input yet
// reaches the Work. The next message then starts the next run.
func TestSlackProgressTicksARunThatHandedOff(t *testing.T) {
	e := newSlackEnv(t, `,"progress":{"enabled":true}`, sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "Checkout is slow")
	e.write(root)
	w, _ := e.workFor(root)
	attempt := e.takeTurn(w.ID)
	e.converge()
	e.wantEach("in the run", map[string]string{root: "eyes"})
	e.finishAttempt(attempt, domain.WorkReady, "")
	e.converge()
	e.wantEach("handed off", map[string]string{root: "white_check_mark"})
	next := e.fake.Reply(slChannel, root, slAlice, "any news?")
	e.sync()
	e.reconcile()
	e.converge()
	e.wantEach("before it is routed", map[string]string{root: "white_check_mark", next: ""})
	e.route()
	e.converge()
	e.wantEach("the next run", map[string]string{root: "white_check_mark", next: "eyes"})
}

// A turn that meets its account's usage limit waits with everything it was
// given, and the turn that carries on takes in what was written meanwhile. So
// every message keeps its eyes until then, and none gets a cross, even one
// answered before, when it was an edit of it that met the limit.
func TestSlackProgressFollowsARunThatMeetsAUsageLimit(t *testing.T) {
	for name, edited := range map[string]bool{"its first turn": false, "a turn on an edit, once answered": true} {
		t.Run(name, func(t *testing.T) {
			e := newSlackEnv(t, `,"progress":{"enabled":true,"after_seconds":0}`, sl.IngressOptions{})
			root := e.fake.Post(slChannel, slAlice, "Checkout is slow")
			sent := append(e.write(root, "since this morning"), root)
			w, _ := e.workFor(root)
			all := func(name string) map[string]string {
				want := map[string]string{}
				for _, ts := range sent {
					want[ts] = name
				}
				return want
			}
			if edited {
				first := e.takeTurn(w.ID)
				e.converge()
				e.finishAttempt(first, domain.WorkReady, "")
				e.converge()
				e.wantEach("answered", all("white_check_mark"))
				e.fake.Edit(slChannel, root, "Checkout is very slow")
				e.write(root)
			}
			// The turn's input is left on the queue, where the runtime puts
			// it back.
			attempt := e.startAttempt(w.ID)
			e.moveWork(w.ID, domain.WorkRunning)
			e.converge()
			e.wantEach("in the turn", all("eyes"))
			e.failAttempt(attempt, domain.Outcome{Kind: domain.OutcomeFailed, Data: domain.Payload{Schema: "fixture.v1", Data: []byte(`{"reason":"usage_limit"}`)}})
			asked := 0
			e.holdWork(w.ID, &inproc.HoldStatus{Kind: inproc.HoldUsageLimit, At: e.clock.Now()}, &asked)
			e.converge()
			e.wantEach("at the limit", all("eyes"))
			sent = append(sent, e.write(root, "hello?")...)
			for range 2 {
				e.converge()
				e.wantEach("written at the limit", all("eyes"))
			}
			shown := e.progress(root)
			if title, _, _ := planOf(t, shown[0]); len(shown) != 1 || title != "Waiting for a usage limit to lift" {
				t.Fatalf("at the limit: %q of %d", title, len(shown))
			}
			e.holdWork(w.ID, nil, &asked)
			next := e.takeTurn(w.ID)
			e.converge()
			e.wantEach("carrying on", all("eyes"))
			e.finishAttempt(next, domain.WorkWaiting, "")
			e.converge()
			e.wantEach("over", all("white_check_mark"))
			if got := len(e.progress(root)); got != 1 {
				t.Fatalf("%d progress messages for one run", got)
			}
		})
	}
}

// A run that handed off under an earlier release was left with eyes and a
// message that says it is starting. The first pass after the upgrade puts both
// right, however old the thread, and posts nothing.
func TestSlackProgressSettlesAHandOffLeftByAnEarlierRelease(t *testing.T) {
	e := newSlackEnv(t, `,"progress":{"enabled":true,"after_seconds":0}`, sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "Checkout is slow")
	e.write(root)
	w, _ := e.workFor(root)
	e.converge()
	e.finishAttempt(e.takeTurn(w.ID), domain.WorkReady, "")
	// That release kept nothing of when progress was turned on.
	e.read(func(tx storage.Tx) error { return tx.Delete("slack.projection."+slProjectionNS(), "progress-on") })
	e.wantEach("as it was left", map[string]string{root: "eyes"})
	if title, _, _ := planOf(t, e.progress(root)[0]); title != "Starting" {
		t.Fatalf("as it was left: %q", title)
	}
	e.clock.t = e.clock.t.Add(72 * time.Hour)
	e.reopen()
	for range 2 {
		e.converge()
		e.wantEach("after the upgrade", map[string]string{root: "white_check_mark"})
		shown := e.progress(root)
		if title, _, _ := planOf(t, shown[0]); len(shown) != 1 || title != "Done" {
			t.Fatalf("after the upgrade: %q of %d", title, len(shown))
		}
	}
}

// waitsFail is a store that lists a Work's Waits once, then can't.
type waitsFail struct {
	storage.Store
	read int
}

func (s *waitsFail) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return s.Store.Transact(ctx, g, func(tx storage.Tx) error { return fn(waitsFailTx{tx, s}) })
}

type waitsFailTx struct {
	storage.Tx
	s *waitsFail
}

func (t waitsFailTx) ListWaits(work domain.ID) ([]domain.Wait, error) {
	if t.s.read++; t.s.read > 1 {
		return nil, errors.New("fixture: store unavailable")
	}
	return t.Tx.ListWaits(work)
}

// A pass that can't ask what is unread, or finds which run the messages are
// in and then can't read how it is going, misses no message: each gets its
// reaction on the next pass that can.
func TestSlackProgressMissesNoMessageAfterAFailedPass(t *testing.T) {
	e := newSlackEnv(t, `,"progress":{"enabled":true}`, sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "Checkout is slow")
	m := e.write(root, "since this morning", "can you look?")
	store := &waitsFail{Store: e.store}
	pending, refused := hostPending(e.store, e.clock.Now), true
	p, err := sl.NewProjector(sl.ProjectorOptions{Store: store, Client: e.client, Settings: e.settings, Now: e.clock.Now,
		Pending: func(ctx context.Context, work domain.ID) ([]inproc.PendingInput, error) {
			if refused {
				return nil, errors.New("fixture: host unavailable")
			}
			return pending(ctx, work)
		}})
	if err != nil {
		t.Fatal(err)
	}
	none := map[string]string{root: "", m[0]: "", m[1]: ""}
	if res, err := p.Converge(context.Background(), 50); err != nil || !slices.ContainsFunc(res.Codes, func(c string) bool { return strings.HasPrefix(c, "pending:") }) {
		t.Fatalf("the host refusing: %+v %v", res, err)
	}
	e.wantEach("the host refusing", none)
	refused = false
	if res, err := p.Converge(context.Background(), 50); err != nil || store.read < 2 || len(res.Codes) == 0 {
		t.Fatalf("the store failing after %d reads: %+v %v", store.read, res, err)
	}
	e.wantEach("the store failing", none)
	e.converge()
	e.wantEach("once it can", map[string]string{root: "eyes", m[0]: "eyes", m[1]: "eyes"})
}

// listFails is a store that can't list what it keeps under prefix.
type listFails struct {
	storage.Store
	prefix string
}

func (s listFails) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return s.Store.Transact(ctx, g, func(tx storage.Tx) error { return fn(listFailsTx{tx, s.prefix}) })
}

type listFailsTx struct {
	storage.Tx
	prefix string
}

func (t listFailsTx) List(namespace, prefix string) ([]storage.Entry, error) {
	if prefix == t.prefix {
		return nil, errors.New("fixture: store unavailable")
	}
	return t.Tx.List(namespace, prefix)
}

// Work that finished between two passes is found by when it changed, and a
// pass that fails doesn't move past it: its message still gets its tick once
// a pass works, whatever changed since.
func TestSlackProgressFindsFinishedWorkAfterAFailedPass(t *testing.T) {
	for name, c := range map[string]struct{ refuse, prefix string }{
		"the host can't say what is unread":  {"fixture: host unavailable", ""},
		"the messages can't be read":         {"", "progress/"},
		"a step before the reactions failed": {"", "unfinished/upload/"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSlackEnv(t, `,"progress":{"enabled":true}`, sl.IngressOptions{})
			e.converge()
			root := e.fake.Post(slChannel, slAlice, "Thanks, that's all")
			e.write(root)
			w, _ := e.workFor(root)
			e.finishAttempt(e.takeTurn(w.ID), domain.WorkCompleted, "")
			// Past storage.ChangeLag, a pass that settles both moves its
			// cursor past the first.
			e.fake.Advance(2 * storage.ChangeLag)
			later := e.fake.Post(slChannel, slBob, "Search is slow")
			e.write(later)
			p, err := sl.NewProjector(sl.ProjectorOptions{Store: listFails{e.store, c.prefix}, Client: e.client, Settings: e.settings, Now: e.clock.Now,
				Pending: func(ctx context.Context, work domain.ID) ([]inproc.PendingInput, error) {
					if c.refuse != "" {
						return nil, errors.New(c.refuse)
					}
					return hostPending(e.store, e.clock.Now)(ctx, work)
				}})
			if err != nil {
				t.Fatal(err)
			}
			if res, err := p.Converge(context.Background(), 50); err == nil && len(res.Codes) == 0 {
				t.Fatalf("the pass didn't fail: %+v", res)
			}
			e.wantEach("the failed pass", map[string]string{root: "", later: ""})
			e.converge()
			e.wantEach("the next pass", map[string]string{root: "white_check_mark", later: "eyes"})
		})
	}
}

// Turning progress on leaves the messages of runs already over alone, and
// shows every message of a run still going. Turned off and on again, it
// leaves alone what was written in between.
func TestSlackProgressTurnedOnLeavesEarlierRunsAlone(t *testing.T) {
	const on = `,"progress":{"enabled":true}`
	e := newSlackEnv(t, "", sl.IngressOptions{})
	root := e.fake.Post(slChannel, slAlice, "Checkout is slow")
	old := e.write(root, "can you look?")
	w, _ := e.workFor(root)
	e.finishAttempt(e.takeTurn(w.ID), domain.WorkWaiting, "")
	over := e.fake.Post(slChannel, slBob, "Search is slow")
	e.write(over)
	o, _ := e.workFor(over)
	e.finishAttempt(e.takeTurn(o.ID), domain.WorkWaiting, "")
	done := e.fake.Post(slChannel, slBob, "Login is slow")
	e.write(done)
	d, _ := e.workFor(done)
	e.finishAttempt(e.takeTurn(d.ID), domain.WorkCompleted, "")
	e.converge()
	e.moveWork(w.ID, domain.WorkReady)
	now := e.write(root, "any news?", "it's worse")
	attempt := e.takeTurn(w.ID)

	e.extra = on
	e.reopen()
	want := map[string]string{root: "", old[0]: "", over: "", done: "", now[0]: "eyes", now[1]: "eyes"}
	for range 2 {
		e.converge()
		e.wantEach("turned on", want)
	}
	e.finishAttempt(attempt, domain.WorkWaiting, "")
	e.converge()
	want[now[0]], want[now[1]] = "white_check_mark", "white_check_mark"
	e.wantEach("the run going on, over", want)

	e.extra = ""
	e.reopen()
	e.converge()
	e.moveWork(o.ID, domain.WorkReady)
	quiet := e.write(over, "still slow")
	e.finishAttempt(e.takeTurn(o.ID), domain.WorkWaiting, "")
	e.converge()
	e.extra = on
	e.reopen()
	want[quiet[0]] = ""
	for range 2 {
		e.converge()
		e.wantEach("off and on again", want)
	}
}

// TestDaemonSlackReactsToEveryMessage runs the composed daemon: three
// messages sent close together, and one sent while the agent works on them,
// each get eyes while it does and a tick once it is done.
func TestDaemonSlackReactsToEveryMessage(t *testing.T) {
	if testing.Short() {
		t.Skip("process drills")
	}
	fake := slacktest.New("T0TEAM", "xoxb-test")
	defer fake.Close()
	fake.AddAppToken("xapp-test")
	fake.SetClock(time.Now().Add(-time.Minute))
	fake.Join("C0SUPPORT", "UBOB")
	root := fake.Post("C0SUPPORT", "UALICE", "The VPN drops")
	all := []string{root, fake.Reply("C0SUPPORT", root, "UALICE", "every hour"), fake.Reply("C0SUPPORT", root, "UALICE", "can you look?")}
	t.Setenv("OC_TEST_SLACK_BOT_TOKEN", "xoxb-test")
	t.Setenv("OC_TEST_SLACK_APP_TOKEN", "xapp-test")
	d := newDrill(t)
	done := filepath.Join(d.root, "answer")
	var cfg map[string]any
	_ = json.Unmarshal(slackDaemonConfigWith(fake.URL, map[string]any{"claim_from": "all", "progress": map[string]any{"enabled": true}}), &cfg)
	binding := cfg["scopes"].([]any)[0].(map[string]any)["bindings"].([]any)[0].(map[string]any)
	binding["config"] = map[string]any{"command": `while [ ! -e "$DONE" ]; do sleep 0.1; done; os outcome handoff --summary replied --request-id done >/dev/null`, "env": map[string]string{"DONE": done}}
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(d.config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	each := func(name string) func() bool {
		return func() bool {
			return !slices.ContainsFunc(all, func(ts string) bool { return !slices.Equal(fake.Reactions("C0SUPPORT", ts), []string{name}) })
		}
	}
	t.Cleanup(func() {
		for _, ts := range all {
			t.Logf("%s: %v", ts, fake.Reactions("C0SUPPORT", ts))
		}
	})
	d.start("")
	d.until("every message has eyes", 30*time.Second, each("eyes"))
	d.until("the socket is up", 30*time.Second, func() bool { return fake.SocketsOpen() == 1 })
	late := fake.Reply("C0SUPPORT", root, "UBOB", "same here")
	all = append(all, late)
	fake.SocketSend(fake.MessageEvent("C0SUPPORT", late))
	d.until("the message sent during the run has eyes too", 30*time.Second, each("eyes"))
	if err := os.WriteFile(done, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.until("every message has a tick", 30*time.Second, each("white_check_mark"))
}
