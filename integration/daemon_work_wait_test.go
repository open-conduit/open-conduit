package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/storage"
)

// waitEnded is what `work wait` prints.
type waitEnded struct {
	Result    string      `json:"result"`
	Work      client.Work `json:"work"`
	LatestRun *client.Run `json:"latest_run"`
}

// waitDrill is a composed daemon with a shell binding for each script, whose
// failures are retried after an hour. A script finds the drill's root, for
// files that say how far it is, in WAIT_DIR.
type waitDrill struct{ *drill }

func newWaitDrill(t *testing.T, scripts map[string]string) waitDrill {
	t.Helper()
	d := waitDrill{newDrill(t)}
	ops := []string{"read_context", "declare_outcome"}
	var bindings []any
	for name, script := range scripts {
		bindings = append(bindings, map[string]any{"name": name, "executor": "shell", "requires": map[string]any{"toolbelt": "cli"}, "operations": ops, "secret_names": []any{},
			"config": map[string]any{"command": script, "env": map[string]string{"WAIT_DIR": d.root}}})
	}
	cfg, _ := json.Marshal(map[string]any{"version": 1, "settings": map[string]any{"retry_delays_seconds": []int{3600}}, "connections": []any{},
		"scopes": []any{map[string]any{"id": "tasks", "name": "Tasks",
			"authorization": map[string]any{"connections": []any{}, "operations": ops, "read_scopes": []any{}},
			"bindings":      bindings, "routes": []any{}, "secret_refs": map[string]any{}}}})
	if err := os.WriteFile(d.config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start("")
	return d
}

// operate runs an operator's command and returns what it printed.
func (d waitDrill) operate(e cli.Env, args ...string) (out, errOut bytes.Buffer, code int) {
	env := map[string]string{"HOME": d.root, "OPEN_CONDUIT_DATA_DIR": d.state}
	e.Getenv, e.Cwd = func(k string) string { return env[k] }, d.root
	code = cli.RunOperator("test", "abc", args, e, &out, &errOut)
	return out, errOut, code
}

// run runs a `work` command that waits.
func (d waitDrill) run(e cli.Env, args ...string) (waitEnded, int) {
	d.t.Helper()
	out, errOut, code := d.operate(e, append([]string{"work"}, args...)...)
	var ended waitEnded
	if err := json.Unmarshal(out.Bytes(), &ended); err != nil {
		d.t.Fatalf("work %v exited %d: %v: %s%s", args, code, err, out.String(), errOut.String())
	}
	return ended, code
}

// inProgress polls the Work for ten seconds on a clock of its own, and
// expects the wait to time out with the Work ready.
func (d waitDrill) inProgress(why, id string) {
	d.t.Helper()
	now := time.Now()
	ended, code := d.run(cli.Env{Now: func() time.Time { return now }, Sleep: func(d time.Duration) { now = now.Add(d) }}, "wait", id, "--timeout", "10s")
	if code != 3 || ended.Result != "timed_out" || ended.Work.State != "ready" {
		d.t.Fatalf("%s: the wait exited %d with %+v, want 3 with the Work ready", why, code, ended)
	}
}

func (d waitDrill) create(binding string) string {
	d.t.Helper()
	made, err := d.c.CreateWork(context.Background(), client.WorkRequest{ScopeID: "tasks", Kind: extension.KindOperatorTask, Binding: binding,
		Context: &client.Payload{Schema: extension.SchemaOperatorTask, Data: []byte(`{"title":"Look"}`)}}, "create-"+binding)
	if err != nil {
		d.t.Fatal(err)
	}
	return made.Work.ID
}

// latest is the Work's latest run, or the daemon's when id is "".
func (d waitDrill) latest(id string) client.Run {
	q := url.Values{"sort": {"-created"}, "limit": {"1"}}
	if id != "" {
		q.Set("work_id", id)
	}
	page, err := d.c.Runs(context.Background(), q)
	if err != nil || len(page.Items) == 0 {
		return client.Run{}
	}
	return page.Items[0]
}

// exists says whether a script has made the file name in WAIT_DIR.
func (d waitDrill) exists(name string) bool {
	_, err := os.Stat(filepath.Join(d.root, name))
	return err == nil
}

// touch makes the file name in WAIT_DIR, for a script to find.
func (d waitDrill) touch(name string) {
	d.t.Helper()
	if err := os.WriteFile(filepath.Join(d.root, name), nil, 0o600); err != nil {
		d.t.Fatal(err)
	}
}

// inputBetweenTurns accepts input for the Work while its turn runs, and
// drains the daemon so that the input doesn't start the next turn until
// EndDrain.
func (d waitDrill) inputBetweenTurns(id string) {
	d.t.Helper()
	ctx := context.Background()
	if _, err := d.c.BeginDrain(ctx, "the test looks between turns"); err != nil {
		d.t.Fatal(err)
	}
	if _, err := d.c.SubmitEvent(ctx, client.EventRequest{ScopeID: "tasks", WorkID: id, Type: "drill.more", DeliveryID: "more"}, "more"); err != nil {
		d.t.Fatal(err)
	}
}

// TestDaemonWorkWaitHandedBack (#1786): against the composed daemon, a wait
// ends when a run hands its Work back, whether it made the Work or came to it
// later. Work in the same state (ready) because its retry isn't due yet, or
// because input arrived while the run that handed back was going, is still
// in progress.
func TestDaemonWorkWaitHandedBack(t *testing.T) {
	const handBack = `os outcome handoff --summary "over to you" --request-id done >/dev/null`
	d := newWaitDrill(t, map[string]string{
		"back":  handBack,
		"fails": "exit 1",
		// The first turn hands back once the test lets it, and the next one,
		// which the input that came meanwhile starts, completes.
		"twice": `if [ -e "$WAIT_DIR/started" ]; then exec os outcome completed --summary read --request-id read >/dev/null; fi
: > "$WAIT_DIR/started"
while [ ! -e "$WAIT_DIR/go" ]; do sleep 0.05; done
` + handBack,
	})

	ended, code := d.run(cli.Env{}, "create", "--scope", "tasks", "--binding", "back", "--title", "Look", "--wait", "--timeout", "1m")
	if code != 4 || ended.Result != "handed_back" || ended.LatestRun == nil || ended.LatestRun.Outcome.Summary != "over to you" {
		t.Fatalf("work create --wait exited %d with %+v, want 4, handed back", code, ended)
	}
	for _, c := range []struct {
		code int
		args []string
	}{{4, nil}, {0, []string{"--accept-handoff"}}} {
		if again, code := d.run(cli.Env{}, append([]string{"wait", ended.Work.ID, "--timeout", "1m"}, c.args...)...); code != c.code || again.Result != "handed_back" {
			t.Errorf("work wait %v exited %d with %+v, want %d, handed back", c.args, code, again, c.code)
		}
	}
	if ended, code = d.run(cli.Env{}, "create", "--scope", "tasks", "--binding", "back", "--title", "Look again", "--wait", "--timeout", "1m", "--accept-handoff"); code != 0 || ended.Result != "handed_back" {
		t.Errorf("work create --wait --accept-handoff exited %d with %+v, want 0, handed back", code, ended)
	}

	failing := d.create("fails")
	d.until("the first attempt to fail", 30*time.Second, func() bool { return d.latest(failing).State == "failed" })
	d.inProgress("a retry is due in an hour", failing)

	twice := d.create("twice")
	d.until("the first turn", 30*time.Second, func() bool { return d.exists("started") })
	d.inputBetweenTurns(twice)
	d.touch("go")
	d.until("the first turn handed back", 30*time.Second, func() bool { o := d.latest(twice).Outcome; return o != nil && o.Kind == "handoff" })
	d.inProgress("input arrived during the turn", twice)
	if _, err := d.c.EndDrain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ended, code = d.run(cli.Env{}, "wait", twice, "--timeout", "1m"); code != 0 || ended.Result != "completed" || ended.LatestRun.Attempt != 2 {
		t.Errorf("the wait past the first turn exited %d with %+v, want 0, completed by the second", code, ended)
	}
}

// TestDaemonWorkWaitCancelledRun (#1794): against the composed daemon, a wait
// ends when an operator cancels the Work's run, which nothing but an
// operator's retry follows, whether the wait made the Work or came to it
// later. An interrupted turn's run is cancelled too, but input queued for the
// Work starts the next one, so it is still in progress.
func TestDaemonWorkWaitCancelledRun(t *testing.T) {
	// A turn runs until it is stopped, unless the test lets it complete.
	const script = `if [ -e "$WAIT_DIR/go" ]; then exec os outcome completed --summary done --request-id done >/dev/null; fi
: > "$WAIT_DIR/$OC_WAIT_NAME"
exec sleep 300`
	d := newWaitDrill(t, map[string]string{"cancelled": "OC_WAIT_NAME=cancelled; " + script, "interrupted": "OC_WAIT_NAME=interrupted; " + script})

	// The wait's first pause between polls, on a clock of its own, is where the
	// operator cancels the run it is waiting for.
	var stopped string
	now := time.Now()
	cancelling := cli.Env{Now: func() time.Time { return now }, Sleep: func(pause time.Duration) {
		now = now.Add(pause)
		if stopped != "" {
			return
		}
		d.until("the run to cancel", 30*time.Second, func() bool { return d.exists("cancelled") })
		stopped = d.latest("").ID
		if out, errOut, code := d.operate(cli.Env{}, "executions", "cancel", stopped, "--reason", "try it"); code != 0 {
			t.Fatalf("executions cancel exited %d: %s%s", code, out.String(), errOut.String())
		}
	}}
	ended, code := d.run(cancelling, "create", "--scope", "tasks", "--binding", "cancelled", "--title", "Look", "--wait", "--timeout", "1m")
	if code != 1 || ended.Result != "failed" || ended.Work.State != "ready" || ended.LatestRun == nil || ended.LatestRun.ID != stopped || ended.LatestRun.State != "cancelled" {
		t.Fatalf("work create --wait exited %d with %+v, want 1 with the Work ready and run %s cancelled", code, ended, stopped)
	}
	if again, code := d.run(cli.Env{}, "wait", ended.Work.ID, "--timeout", "1m"); code != 1 || again.Result != "failed" {
		t.Errorf("work wait exited %d with %+v, want 1, failed", code, again)
	}

	interrupted := d.create("interrupted")
	d.until("the turn to interrupt", 30*time.Second, func() bool { return d.exists("interrupted") })
	d.inputBetweenTurns(interrupted)
	if out, errOut, code := d.operate(cli.Env{}, "work", "interrupt", interrupted, "--reason", "read this"); code != 0 {
		t.Fatalf("work interrupt exited %d: %s%s", code, out.String(), errOut.String())
	}
	d.until("the turn interrupted", 30*time.Second, func() bool { return d.latest(interrupted).State == "cancelled" })
	d.inProgress("input is queued for the turn after the interrupted one", interrupted)

	d.touch("go")
	if _, err := d.c.EndDrain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if out, errOut, code := d.operate(cli.Env{}, "work", "retry", ended.Work.ID, "--reason", "again"); code != 0 {
		t.Fatalf("work retry exited %d: %s%s", code, out.String(), errOut.String())
	}
	for _, id := range []string{interrupted, ended.Work.ID} {
		if ended, code := d.run(cli.Env{}, "wait", id, "--timeout", "1m"); code != 0 || ended.Result != "completed" || ended.LatestRun.Attempt != 2 {
			t.Errorf("the wait past the stopped run exited %d with %+v, want 0, completed by the second", code, ended)
		}
	}
}

// Input counts from when it is accepted, not from when it is routed: Work that
// handed back and is about to start on something new isn't idle in between.
func TestWorkCountsInputBeforeItIsRouted(t *testing.T) {
	ctx := context.Background()
	state, bin := shellState(t, shellConfig(t, map[string]any{"command": `os outcome handoff --summary "over to you" --request-id done >/dev/null`}))
	clock := conformance.NewClock()
	h := newShellHost(t, state, bin, clock, "daemon-1", false)
	id := h.submit("operator.order", "first", "order").RoutedWorkID
	h.runOnce(id)
	inputs := func(when string, want int) {
		t.Helper()
		if w, err := h.operator().Work(ctx, id); err != nil || w.State != "ready" || w.Inputs == nil || *w.Inputs != want {
			t.Fatalf("%s: %+v (%v), want ready with %d to read", when, w, err, want)
		}
	}
	inputs("handed back", 0)
	if err := h.coord.Transact(ctx, storage.Guard{Now: clock.Now()}, func(tx storage.Tx) error {
		_, _, err := runtime.AcceptInTx(tx, "ops", domain.Event{ID: "second", Type: "operator.order", Source: "ops", DeliveryID: "second",
			CorrelationKey: &domain.CorrelationKey{Source: "ops", ExternalID: "order"}, OccurredAt: clock.Now(), ReceivedAt: clock.Now()})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	inputs("accepted", 1)
	h.routeAll()
	inputs("routed", 1)
}
