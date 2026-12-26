package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
)

// trialSetup is a setup that needs no service, for an agent named typ.
type trialSetup struct {
	typ  string
	err  error
	args []string
}

func (s *trialSetup) SetupInfo() extension.SetupInfo {
	return extension.SetupInfo{Type: s.typ, Trial: true}
}

func (s *trialSetup) Setup(_ context.Context, _ extension.SetupHost, args []string) (extension.SetupResult, error) {
	s.args = args
	return extension.SetupResult{Scope: json.RawMessage(`{"id":"tasks","bindings":[{"name":"` + s.typ + `"}]}`),
		Summary: []string{s.typ + " may do anything"}}, s.err
}

// tryRun is one `open-conduit try` with fakes for the daemon and the agents.
type tryRun struct {
	in     string
	args   []string
	trials []Trial
	// faulty are the bindings whose offline check fails.
	faulty []string
	// daemon is what the throwaway daemon does.
	daemon func(ThrowawayRequest) error

	out, errOut string
	code        int
	started     []ThrowawayRequest
	home        string
}

func (r *tryRun) run(t *testing.T) *tryRun {
	t.Helper()
	r.home = t.TempDir()
	var out, errOut bytes.Buffer
	e := Env{Cwd: r.home, Stdin: strings.NewReader(r.in),
		Getenv: func(k string) string { return map[string]string{"HOME": r.home}[k] },
		OfflineChecks: func(_ context.Context, _ string, config []byte) []client.Check {
			for _, f := range r.faulty {
				if strings.Contains(string(config), `"`+f+`"`) {
					return []client.Check{{Name: "ok", Status: "ok"}, {Name: f, Status: "fail", Items: []string{"install " + f}}}
				}
			}
			return []client.Check{{Name: "ok", Status: "ok"}}
		},
		Extensions: &ExtensionOps{
			Trials: func(string, string) []Trial { return r.trials },
			Throwaway: func(_ context.Context, req ThrowawayRequest, _ func(context.Context, ThrowawayDaemon) error) error {
				if _, err := os.Stat(req.Root); err != nil {
					t.Errorf("the daemon has no directory: %v", err)
				}
				r.started = append(r.started, req)
				if r.daemon != nil {
					return r.daemon(req)
				}
				return nil
			}}}
	r.code = RunOperator("test", "abc", append([]string{"try"}, r.args...), e, &out, &errOut)
	r.out, r.errOut = out.String(), errOut.String()
	for _, req := range r.started {
		if _, err := os.Stat(req.Root); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was left behind: %v", req.Root, err)
		}
	}
	if left, _ := os.ReadDir(r.home); len(left) != 0 {
		t.Errorf("try wrote to the home directory: %v", left)
	}
	return r
}

func twoAgents() (*trialSetup, *trialSetup, []Trial) {
	a, b := &trialSetup{typ: "ant"}, &trialSetup{typ: "bee"}
	return a, b, []Trial{{Setup: a, Names: []string{"ant", "ant-cli"}}, {Setup: b, Names: []string{"bee"}, Package: "/pkgs/bee"}}
}

// try runs the first agent whose checks pass, or the one it is told to, and
// says what each lacks when none is ready.
func TestTryChoosesAnAgent(t *testing.T) {
	_, _, all := twoAgents()
	for _, c := range []struct {
		name   string
		args   []string
		faulty []string
		want   string
	}{
		{"the first", nil, nil, "ant"},
		{"the first that is ready", nil, []string{"ant"}, "bee"},
		{"by type", []string{"--with", "bee"}, nil, "bee"},
		{"by another name", []string{"--with", "ant-cli"}, nil, "ant"},
	} {
		r := (&tryRun{in: "\n", args: c.args, trials: all, faulty: c.faulty}).run(t)
		if r.code != 0 || len(r.started) != 1 || !strings.Contains(string(r.started[0].Config), `"`+c.want+`"`) {
			t.Errorf("%s: exit %d, started %d\n%s%s", c.name, r.code, len(r.started), r.out, r.errOut)
			continue
		}
		// An installed package goes with its agent; a bundled one is there.
		if got := r.started[0].Packages; (c.want == "bee") != slices.Equal(got, []string{"/pkgs/bee"}) {
			t.Errorf("%s: packages %v", c.name, got)
		}
		if i, j := strings.Index(r.out, c.want+" may do anything"), strings.Index(r.out, "Press Enter"); i < 0 || j < i {
			t.Errorf("%s: it doesn't say what the agent may do before it asks:\n%s", c.name, r.out)
		}
	}
	for _, c := range []struct {
		args, faulty []string
		want         []string
	}{
		{nil, []string{"ant", "bee"}, []string{"ant: install ant", "bee: install bee"}},
		{[]string{"--with", "ant"}, []string{"ant"}, []string{"ant: install ant"}},
		{[]string{"--with", "wasp"}, nil, []string{`"wasp"`, "ant or ant-cli, bee"}},
	} {
		r := (&tryRun{in: "\n", args: c.args, trials: all, faulty: c.faulty}).run(t)
		if r.code != 1 || len(r.started) != 0 {
			t.Errorf("%q with %q faulty: exit %d, started %d", c.args, c.faulty, r.code, len(r.started))
		}
		for _, want := range c.want {
			if !strings.Contains(r.errOut, want) {
				t.Errorf("%q with %q faulty doesn't say %q: %s", c.args, c.faulty, want, r.errOut)
			}
		}
	}
	broken := &trialSetup{typ: "ant", err: errors.New("no nest")}
	if r := (&tryRun{trials: []Trial{{Setup: broken, Names: []string{"ant"}}}}).run(t); r.code != 1 || !strings.Contains(r.errOut, "ant: no nest") {
		t.Errorf("a setup that fails: exit %d %s", r.code, r.errOut)
	}
}

// Nothing starts until the person says so. With nobody to ask, running the
// command was the answer.
func TestTryAsksFirst(t *testing.T) {
	_, _, all := twoAgents()
	for in, starts := range map[string]bool{"\n": true, "y\n": true, "YES\n": true, "": true, "n\n": false, "no\n": false, "what?\n": false} {
		r := (&tryRun{in: in, trials: all}).run(t)
		if (len(r.started) == 1) != starts || (r.code == 0) != starts || strings.Contains(r.out, "Nothing was started") == starts {
			t.Errorf("answering %q: exit %d, started %d\n%s", in, r.code, len(r.started), r.out)
		}
	}
}

// The agent works in the folder named, which stays, or in an empty one that
// goes with the daemon. Nobody is told of the trial and it is never backed up.
func TestTryFolder(t *testing.T) {
	a, _, all := twoAgents()
	mine := t.TempDir()
	r := (&tryRun{args: []string{"--dir", mine, "--web-addr", "127.0.0.1:9100"}, trials: all}).run(t)
	if r.code != 0 || !slices.Equal(a.args, []string{"--dir", mine}) || r.started[0].WebAddr != "127.0.0.1:9100" || !strings.Contains(r.out, "Change nothing.") {
		t.Errorf("--dir: exit %d, setup given %q, %+v\n%s", r.code, a.args, r.started, r.out)
	}
	if _, err := os.Stat(mine); err != nil {
		t.Errorf("the named folder is gone: %v", err)
	}
	var made []os.DirEntry
	r = (&tryRun{trials: all, daemon: func(req ThrowawayRequest) (err error) {
		if a.args[1] != filepath.Join(req.Root, "folder") {
			t.Errorf("the agent's folder is %s, outside %s", a.args[1], req.Root)
		}
		made, err = os.ReadDir(a.args[1])
		return err
	}}).run(t)
	if args := strings.Join(r.started[0].ServeArgs, " "); r.code != 0 || len(made) != 0 || !strings.Contains(args, "--no-telemetry") || !strings.Contains(args, "--backup-interval 0") {
		t.Errorf("no --dir: exit %d, holding %v, serve %s", r.code, made, args)
	}
	for _, args := range [][]string{{"--dir", filepath.Join(mine, "missing")}, {"two", "words"}, {"  "}, {"--nope"}} {
		if r := (&tryRun{args: args, trials: all}).run(t); r.code != 2 || len(r.started) != 0 {
			t.Errorf("%q: exit %d, started %d", args, r.code, len(r.started))
		}
	}
	r = (&tryRun{trials: all, daemon: func(ThrowawayRequest) error { return errors.New("no port") }}).run(t)
	if r.code != 1 || !strings.Contains(r.errOut, "no port") {
		t.Errorf("a daemon that can't start: exit %d %s", r.code, r.errOut)
	}
}

// A task typed as one argument is its own title, and the text too when the
// title can't hold it all.
func TestAskedTask(t *testing.T) {
	long := strings.Repeat("count the bees ", 10)
	for in, want := range map[string]extension.OperatorTask{
		" Count the bees ":       {Title: "Count the bees"},
		"Count\nthen feed them.": {Title: "Count", Body: "Count\nthen feed them."},
	} {
		if got := askedTask(in); got != want {
			t.Errorf("askedTask(%q) = %+v, want %+v", in, got, want)
		}
	}
	if got := askedTask(long); len(got.Title) > taskTitle || got.Body != strings.TrimSpace(long) {
		t.Errorf("a long task: %+v", got)
	}
}

// Whatever sizes the output comes in, each line is printed once and whole.
func TestLineLog(t *testing.T) {
	const text = "one\ntwo\nthree"
	var got []string
	l := lineLog{out: func(s string) { got = append(got, s) }}
	for n := 1; n <= len(text); n++ {
		l.add(int64(n), text[max(0, n-6):n])
		l.add(int64(n), text[max(0, n-6):n])
	}
	if want := []string{"one", "two"}; !slices.Equal(got, want) {
		t.Fatalf("before the end: %q", got)
	}
	l.end()
	l.end()
	if want := []string{"one", "two", "three"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A title and some text are all a task takes: the kind and the schema are what
// the web view's Start Work form sends.
func TestWorkCreateTask(t *testing.T) {
	create := func(args ...string) (*client.WorkRequest, int, string) {
		d := &waitDaemon{t: t, steps: []waitStep{{work: "ready"}}}
		_, errOut, code, _ := runWait(t, d, append([]string{"work", "create", "--scope", "tasks", "--binding", "agent"}, args...)...)
		if len(d.requests) != 1 {
			return nil, code, errOut
		}
		return &d.requests[0], code, errOut
	}
	for _, c := range []struct {
		args               []string
		kind, schema, data string
	}{
		{[]string{"--title", " Check the build ", "--text", "Run it.\n"}, "manual.task", "operator.task.v1", `{"title":"Check the build","body":"Run it."}`},
		{[]string{"--title", "Check the build"}, "manual.task", "operator.task.v1", `{"title":"Check the build"}`},
		{[]string{"--text", "Run it.", "--kind", "manual.review"}, "manual.review", "operator.task.v1", `{"body":"Run it."}`},
		// Without either, the payload is the caller's own.
		{[]string{"--kind", "acme.job", "--schema", "acme.job.v1", "--data", `{"n":1}`}, "acme.job", "acme.job.v1", `{"n":1}`},
	} {
		got, code, errOut := create(c.args...)
		if got == nil || code != 0 {
			t.Errorf("%q: exit %d %s", c.args, code, errOut)
			continue
		}
		if got.ScopeID != "tasks" || got.Binding != "agent" || got.Kind != c.kind || got.Context == nil || got.Context.Schema != c.schema || string(got.Context.Data) != c.data {
			t.Errorf("%q sent %+v %+v", c.args, got, got.Context)
		}
	}
	for _, args := range [][]string{{"--title", "x", "--schema", "a.b", "--data", "{}"}, {"--text", "x", "--schema", "a.b"}, {"--title", "  "}} {
		if got, code, errOut := create(args...); code != 2 || got != nil {
			t.Errorf("%q: exit %d %s, sent %+v", args, code, errOut, got)
		}
	}
}

// What a turn hands back to the person is its result, whatever JSON value it
// is, else its report. Only a turn's own schema has a result to give.
func TestTurnAnswer(t *testing.T) {
	for name, c := range map[string]struct{ schema, data, want string }{
		"a result":              {"core.turn.v1", `{"result":" Two bees.\n\nBoth asleep. "}`, "Two bees.\n\nBoth asleep."},
		"a result and a report": {"core.turn.v1", `{"result":"Two bees.","report":"How I counted."}`, "Two bees."},
		"a report":              {"core.turn.v1", `{"report":" How I counted. "}`, "How I counted."},
		"an empty result":       {"core.turn.v1", `{"result":" ","report":"How I counted."}`, "How I counted."},
		"an object":             {"core.turn.v1", `{"result":{"bees":2,"of":"a \u003c b"}}`, "{\n  \"bees\": 2,\n  \"of\": \"a < b\"\n}"},
		"another schema's":      {"acme.result.v1", `{"result":"Not a turn's.","report":"How I counted."}`, "How I counted."},
		"neither":               {"core.turn.v1", `{"status":"done"}`, ""},
		"no object":             {"core.turn.v1", `[1]`, ""},
	} {
		run := client.Run{Execution: client.Execution{Outcome: &client.Outcome{Kind: "completed", Data: &client.Payload{Schema: c.schema, Data: []byte(c.data)}}}}
		if got := turnAnswer(run); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	if got := turnAnswer(client.Run{}); got != "" {
		t.Errorf("a run without an outcome: %q", got)
	}
}

// A turn that hands back ends the task as far as try can tell (#1786), unless
// the agent has more to read, which starts its next turn.
func TestTrySaysTheAgentHandedBack(t *testing.T) {
	back := client.Run{Execution: client.Execution{ID: "x1", State: "handoff", Outcome: &client.Outcome{Kind: "handoff", Summary: "Which bees?"}}}
	for inputs, want := range map[int]bool{0: true, 1: false} {
		c, err := client.New((&waitDaemon{t: t, steps: []waitStep{{work: "ready", inputs: inputs}}}).serve(), "token")
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		w := &follower{trial: &trial{o: &operator{out: &out}}, c: c, work: "w1", begun: time.Now(), turn: "x1#0"}
		if err := w.stands(context.Background(), back); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(out.String(), "The agent handed back after") && strings.Contains(out.String(), "Which bees?"); got != want {
			t.Errorf("with %d to read, try says it handed back: %v, want %v: %q", inputs, got, want, out.String())
		}
	}
}

// A run an operator cancels, from the browser say, isn't the agent failing
// (#1794): try says who stopped it and how to start it again, not to check
// that the agent is signed in. Nor is an interrupted turn (#1798), whose Work
// has nothing to retry: its next input starts the next turn, so try says
// nothing of it when some is queued already.
func TestTrySaysTheRunWasCancelled(t *testing.T) {
	stands := func(last *client.Run, inputs int) (string, bool) {
		t.Helper()
		c, err := client.New((&waitDaemon{t: t, steps: []waitStep{{work: "ready", inputs: inputs}}}).serve(), "token")
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		w := &follower{trial: &trial{o: &operator{out: &out}, commandPrefix: "open-conduit --data-dir /d"}, c: c, work: "w1", begun: time.Now(), turn: "x1#0"}
		if err := w.stands(context.Background(), *last); err != nil {
			t.Fatal(err)
		}
		return out.String(), w.failed
	}
	said, failed := stands(cancelledRun(&client.RetryStatus{Blocked: true, BlockedReason: "operator_cancelled"}, ""), 1)
	if !strings.Contains(said, "An operator cancelled the run after") || !strings.Contains(said, "open-conduit --data-dir /d work retry w1\n") || !strings.Contains(said, "The daemon is still running") {
		t.Errorf("a cancelled run: %q, want who stopped it, how to start it again and what to do next", said)
	}
	if failed || strings.Contains(said, "failed") || strings.Contains(said, "signed in") {
		t.Errorf("a cancelled run counts as the agent failing (%v): %q", failed, said)
	}
	interrupted := cancelledRun(nil, "core.manual.interrupt")
	if said, failed = stands(interrupted, 1); said != "" || failed {
		t.Errorf("an interrupted turn with input queued: failed %v, %q, want nothing said", failed, said)
	}
	if said, failed = stands(interrupted, 0); failed || !strings.Contains(said, "The turn was interrupted after") || !strings.Contains(said, "starts the next turn") || !strings.Contains(said, "The daemon is still running") {
		t.Errorf("an interrupted turn: failed %v, %q, want what happened, what starts the next turn and what to do next", failed, said)
	}
	if strings.Contains(said, "work retry") || strings.Contains(said, "signed in") {
		t.Errorf("an interrupted turn: %q, want no retry, which would be refused, and no advice to sign in", said)
	}
}
