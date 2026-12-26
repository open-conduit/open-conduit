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

// TestDaemonWorkWaitHandedBack (#1786): against the composed daemon, a wait
// ends when a run hands its Work back, whether it made the Work or came to it
// later. Work in the same state (ready) because its retry isn't due yet, or
// because input arrived while the run that handed back was going, is still
// in progress.
func TestDaemonWorkWaitHandedBack(t *testing.T) {
	d := newDrill(t)
	const handBack = `os outcome handoff --summary "over to you" --request-id done >/dev/null`
	ops := []string{"read_context", "declare_outcome"}
	var bindings []any
	for name, script := range map[string]string{
		"back":  handBack,
		"fails": "exit 1",
		// The first turn hands back once the test lets it, and the next one,
		// which the input that came meanwhile starts, completes.
		"twice": `if [ -e "$WAIT_DIR/started" ]; then exec os outcome completed --summary read --request-id read >/dev/null; fi
: > "$WAIT_DIR/started"
while [ ! -e "$WAIT_DIR/go" ]; do sleep 0.05; done
` + handBack,
	} {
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
	ctx := context.Background()

	run := func(e cli.Env, args ...string) (waitEnded, int) {
		t.Helper()
		env := map[string]string{"HOME": d.root, "OPEN_CONDUIT_DATA_DIR": d.state}
		e.Getenv, e.Cwd = func(k string) string { return env[k] }, d.root
		var out, errOut bytes.Buffer
		code := cli.RunOperator("test", "abc", append([]string{"work"}, args...), e, &out, &errOut)
		var ended waitEnded
		if err := json.Unmarshal(out.Bytes(), &ended); err != nil {
			t.Fatalf("work %v exited %d: %v: %s%s", args, code, err, out.String(), errOut.String())
		}
		return ended, code
	}
	// inProgress polls the Work for ten seconds on a clock of its own, and
	// expects the wait to time out with the Work ready.
	inProgress := func(why, id string) {
		t.Helper()
		now := time.Now()
		ended, code := run(cli.Env{Now: func() time.Time { return now }, Sleep: func(d time.Duration) { now = now.Add(d) }}, "wait", id, "--timeout", "10s")
		if code != 3 || ended.Result != "timed_out" || ended.Work.State != "ready" {
			t.Fatalf("%s: the wait exited %d with %+v, want 3 with the Work ready", why, code, ended)
		}
	}
	create := func(binding string) string {
		t.Helper()
		made, err := d.c.CreateWork(ctx, client.WorkRequest{ScopeID: "tasks", Kind: extension.KindOperatorTask, Binding: binding,
			Context: &client.Payload{Schema: extension.SchemaOperatorTask, Data: []byte(`{"title":"Look"}`)}}, "create-"+binding)
		if err != nil {
			t.Fatal(err)
		}
		return made.Work.ID
	}
	latest := func(id string) client.Run {
		page, err := d.c.Runs(ctx, url.Values{"work_id": {id}, "sort": {"-created"}, "limit": {"1"}})
		if err != nil || len(page.Items) == 0 {
			return client.Run{}
		}
		return page.Items[0]
	}

	ended, code := run(cli.Env{}, "create", "--scope", "tasks", "--binding", "back", "--title", "Look", "--wait", "--timeout", "1m")
	if code != 4 || ended.Result != "handed_back" || ended.LatestRun == nil || ended.LatestRun.Outcome.Summary != "over to you" {
		t.Fatalf("work create --wait exited %d with %+v, want 4, handed back", code, ended)
	}
	for _, c := range []struct {
		code int
		args []string
	}{{4, nil}, {0, []string{"--accept-handoff"}}} {
		if again, code := run(cli.Env{}, append([]string{"wait", ended.Work.ID, "--timeout", "1m"}, c.args...)...); code != c.code || again.Result != "handed_back" {
			t.Errorf("work wait %v exited %d with %+v, want %d, handed back", c.args, code, again, c.code)
		}
	}
	if ended, code = run(cli.Env{}, "create", "--scope", "tasks", "--binding", "back", "--title", "Look again", "--wait", "--timeout", "1m", "--accept-handoff"); code != 0 || ended.Result != "handed_back" {
		t.Errorf("work create --wait --accept-handoff exited %d with %+v, want 0, handed back", code, ended)
	}

	failing := create("fails")
	d.until("the first attempt to fail", 30*time.Second, func() bool { return latest(failing).State == "failed" })
	inProgress("a retry is due in an hour", failing)

	// A drain keeps the input that came during the first turn from starting
	// the next, for as long as the wait looks.
	twice := create("twice")
	d.until("the first turn", 30*time.Second, func() bool { _, err := os.Stat(filepath.Join(d.root, "started")); return err == nil })
	if _, err := d.c.BeginDrain(ctx, "the test looks between turns"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.c.SubmitEvent(ctx, client.EventRequest{ScopeID: "tasks", WorkID: twice, Type: "drill.more", DeliveryID: "more"}, "more"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.root, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.until("the first turn handed back", 30*time.Second, func() bool { o := latest(twice).Outcome; return o != nil && o.Kind == "handoff" })
	inProgress("input arrived during the turn", twice)
	if _, err := d.c.EndDrain(ctx); err != nil {
		t.Fatal(err)
	}
	if ended, code = run(cli.Env{}, "wait", twice, "--timeout", "1m"); code != 0 || ended.Result != "completed" || ended.LatestRun.Attempt != 2 {
		t.Errorf("the wait past the first turn exited %d with %+v, want 0, completed by the second", code, ended)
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
