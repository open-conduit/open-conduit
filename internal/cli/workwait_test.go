package cli

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/client"
)

// waitDaemon answers GET /v1/work/w1 and GET /v1/runs from a script of
// states, one step per poll (runWait's sleeps count them), and records
// creates and cancels.
type waitDaemon struct {
	t     *testing.T
	steps []waitStep
	// pauses is how many times the wait has slept, each before another poll,
	// and ran the last poll, from 1, to have read the runs. Both are atomic, as
	// a request the wait gave up on can still be looking at them.
	pauses, ran atomic.Int64
	status      int  // answer every request with this status, when set
	hang        bool // never answer GET /v1/runs
	creates     []string
	// requests are the Work each create asked for.
	requests []client.WorkRequest
	cancels  int
}

type waitStep struct {
	work string
	run  *client.Run
	// inputs is how much unread input the Work has, or unsaid for a daemon
	// that doesn't say.
	inputs int
	// then is how much it has once its run has been read, when more came as
	// the wait looked.
	then int
	hold *client.Hold
}

const unsaid = -1

func (d *waitDaemon) serve() string {
	dir, err := os.MkdirTemp("/tmp", "oc-sock")
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		d.t.Fatal(err)
	}
	reply := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d.status != 0 {
			w.WriteHeader(d.status)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "x", "message": "scripted"}})
			return
		}
		pauses := d.pauses.Load()
		step := d.steps[min(int(pauses), len(d.steps)-1)]
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/work":
			d.creates = append(d.creates, r.Header.Get("Idempotency-Key"))
			var asked client.WorkRequest
			if err := json.NewDecoder(r.Body).Decode(&asked); err != nil {
				d.t.Errorf("the create's body: %v", err)
			}
			d.requests = append(d.requests, asked)
			reply(w, map[string]any{"work": client.Work{ID: "w1", State: "ready", Revision: "1"}, "event_id": "e1"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runs" && d.hang:
			<-r.Context().Done()
		case r.Method == http.MethodGet && r.URL.Path == "/v1/work/w1":
			work := client.Work{ID: "w1", State: step.work, Revision: "1", Hold: step.hold}
			if d.ran.Load() > pauses && step.then != 0 {
				step.inputs = step.then
			}
			if step.inputs != unsaid {
				work.Inputs = &step.inputs
			}
			reply(w, work)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runs":
			d.ran.Store(pauses + 1)
			if q := r.URL.Query(); q.Get("sort") != "-created" || q.Get("limit") != "1" || q.Get("work_id") != "w1" {
				d.t.Errorf("runs asked %s, want the latest only", r.URL.RawQuery)
			}
			items := []client.Run{}
			if step.run != nil {
				items = append(items, *step.run)
			}
			reply(w, client.Page[client.Run]{Items: items})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/work/w1/cancel":
			d.cancels++
			reply(w, map[string]any{})
		default:
			http.NotFound(w, r)
		}
	}))
	srv.Listener = l
	srv.Start()
	d.t.Cleanup(srv.Close)
	return "unix://" + l.Addr().String()
}

// runWait runs the CLI against d with a fake clock that each sleep moves on.
func runWait(t *testing.T, d *waitDaemon, args ...string) (string, string, int, time.Duration) {
	t.Helper()
	root := t.TempDir()
	token := filepath.Join(root, "operator.token")
	if err := os.WriteFile(token, []byte(`{"token_id":"otok_x","token":"secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": root, "OPEN_CONDUIT_TOKEN_FILE": token, "OPEN_CONDUIT_ENDPOINT": "unix:///nonexistent-open-conduit/none.sock"}
	if d != nil {
		env["OPEN_CONDUIT_ENDPOINT"] = d.serve()
	}
	start := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	now := start
	var out, errOut bytes.Buffer
	e := Env{Getenv: func(k string) string { return env[k] }, Cwd: root,
		Now: func() time.Time { return now }, Sleep: func(pause time.Duration) {
			if now = now.Add(pause); d != nil {
				d.pauses.Add(1)
			}
		}}
	code := RunOperator("test", "abc", args, e, &out, &errOut)
	return out.String(), errOut.String(), code, now.Sub(start)
}

func failedRun(retry *client.RetryStatus) *client.Run {
	return &client.Run{Execution: client.Execution{ID: "x1", State: "failed", Outcome: &client.Outcome{Kind: "failed"}}, Retry: retry}
}

// cancelledRun is a run that was stopped before it ended: by an operator who
// cancelled it, which leaves a blocked retry, or by the Event interrupt, which
// leaves none (TestDaemonWorkWaitCancelledRun and, for a time limit,
// TestProductionTurnLimitEndsAResumableTurn).
func cancelledRun(retry *client.RetryStatus, interrupt string) *client.Run {
	r := &client.Run{Execution: client.Execution{ID: "x1", State: "cancelled"}, Retry: retry}
	if interrupt != "" {
		r.InterruptEventID, r.Interrupt = "e2", &client.Trigger{ID: "e2", Type: interrupt}
	}
	return r
}

func TestWorkWaitExitCodes(t *testing.T) {
	running := waitStep{work: "running", run: &client.Run{Execution: client.Execution{ID: "x1", State: "running"}}}
	retryDue := waitStep{work: "ready", inputs: 1, run: failedRun(&client.RetryStatus{FailureCount: 1, Blocked: true, EligibleAt: "2026-12-04T09:01:00Z"})}
	waitingOnEvent := waitStep{work: "waiting", run: &client.Run{Execution: client.Execution{ID: "x1", State: "completed", Outcome: &client.Outcome{Kind: "waiting"}}}}
	// A run that hands back leaves its Work ready, as every daemon does
	// (TestDaemonWorkWaitHandedBack).
	handoff := waitStep{work: "ready", run: &client.Run{Execution: client.Execution{ID: "x1", State: "handoff", Outcome: &client.Outcome{Kind: "handoff"}}}}
	moreCame, handoffUnsaid := handoff, handoff
	moreCame.inputs, handoffUnsaid.inputs = 1, unsaid
	limited := waitStep{work: "ready", run: failedRun(nil)}
	limited.run.LaunchState = "usage_limit"
	unanswered := waitStep{work: "ready", run: failedRun(nil)}
	unanswered.run.LaunchState = "outage"
	operatorCancelled := waitStep{work: "ready", inputs: 1, run: cancelledRun(&client.RetryStatus{Blocked: true, BlockedReason: "operator_cancelled"}, "")}
	retried := waitStep{work: "ready", inputs: 1, run: cancelledRun(&client.RetryStatus{}, "")}
	interrupted := waitStep{work: "ready", inputs: 1, run: cancelledRun(nil, "core.manual.interrupt")}
	timeLimit := waitStep{work: "ready", inputs: 1, run: cancelledRun(nil, "core.execution.timeout")}
	// Work left with nothing to start another run (TestDaemonWorkWaitNothingQueued):
	// an interrupted turn's, and standing Work's, which a run that completes
	// doesn't complete and one that fails arms no retry for.
	interruptedIdle, interruptedUnsaid := interrupted, interrupted
	interruptedIdle.inputs, interruptedUnsaid.inputs = 0, unsaid
	standingFailed := waitStep{work: "ready", run: failedRun(&client.RetryStatus{FailureCount: 1})}
	standingCompleted := waitStep{work: "ready", run: &client.Run{Execution: client.Execution{ID: "x1", State: "completed", Outcome: &client.Outcome{Kind: "completed"}}}}
	standingMore, completedMore := standingFailed, standingCompleted
	standingMore.inputs, completedMore.inputs = 1, 1
	// A failure whose executor kept the input leaves none queued while its
	// retry is due, and the retry is the Work's input from when it comes due.
	retryKept, cameDue := retryDue, standingFailed
	retryKept.inputs, cameDue.then = 0, 1
	woken := waitStep{work: "ready", run: &client.Run{Execution: client.Execution{ID: "x1", State: "parked", Outcome: &client.Outcome{Kind: "waiting"}}}}
	cases := []struct {
		name   string
		steps  []waitStep
		args   []string
		code   int
		polls  int
		result string
	}{
		{"completed after running", []waitStep{{work: "ready"}, running, {work: "completed"}}, nil, 0, 3, "completed"},
		{"failed work", []waitStep{{work: "failed"}}, nil, 1, 1, "failed"},
		{"cancelled", []waitStep{running, {work: "cancelled"}}, nil, 2, 2, "cancelled"},
		{"retry due keeps waiting", []waitStep{retryDue, running, {work: "completed"}}, nil, 0, 3, "completed"},
		{"retries exhausted", []waitStep{retryDue, {work: "ready", run: failedRun(&client.RetryStatus{FailureCount: 3, Blocked: true, Exhausted: true})}}, nil, 1, 2, "failed"},
		{"retry blocked with none due", []waitStep{{work: "ready", run: failedRun(&client.RetryStatus{FailureCount: 1, Blocked: true, BlockedReason: "causal_rejection"})}}, nil, 1, 1, "failed"},
		{"run cancelled by an operator", []waitStep{running, operatorCancelled}, nil, 1, 2, "failed"},
		{"cancelled run retried keeps waiting", []waitStep{retried, running, {work: "completed"}}, []string{"--fail-fast"}, 0, 3, "completed"},
		{"interrupted turn keeps waiting", []waitStep{interrupted, running, {work: "completed"}}, []string{"--fail-fast"}, 0, 3, "completed"},
		{"interrupted with nothing queued", []waitStep{running, interruptedIdle}, []string{"--accept-handoff"}, 1, 2, "failed"},
		{"interrupted with its input unsaid keeps waiting", []waitStep{interruptedUnsaid, {work: "completed"}}, nil, 0, 2, "completed"},
		{"standing work's run failed", []waitStep{running, standingFailed}, nil, 1, 2, "failed"},
		{"standing work's run failed with more to read keeps waiting", []waitStep{standingMore, running, standingCompleted}, nil, 0, 3, "completed"},
		{"standing work's run completed", []waitStep{running, standingCompleted}, nil, 0, 2, "completed"},
		{"completed with more to read keeps waiting", []waitStep{completedMore, running, standingFailed}, nil, 1, 3, "failed"},
		{"retry due with nothing queued keeps waiting", []waitStep{retryKept, running, {work: "completed"}}, nil, 0, 3, "completed"},
		{"retry that comes due as the wait looks keeps waiting", []waitStep{cameDue, running, {work: "completed"}}, nil, 0, 3, "completed"},
		{"woken work keeps waiting", []waitStep{woken, running, {work: "completed"}}, nil, 0, 3, "completed"},
		{"turn at its time limit keeps waiting", []waitStep{timeLimit, running, {work: "completed"}}, []string{"--fail-fast"}, 0, 3, "completed"},
		{"fail fast", []waitStep{running, retryDue}, []string{"--fail-fast"}, 1, 2, "failed"},
		{"a usage limit is no failure", []waitStep{limited, running, {work: "completed"}}, []string{"--fail-fast"}, 0, 3, "completed"},
		{"an outage is no failure", []waitStep{unanswered, running, {work: "completed"}}, []string{"--fail-fast"}, 0, 3, "completed"},
		{"waiting on an event keeps waiting", []waitStep{waitingOnEvent, {work: "completed"}}, nil, 0, 2, "completed"},
		{"handed back", []waitStep{running, handoff}, nil, 4, 2, "handed_back"},
		{"handoff accepted", []waitStep{handoff}, []string{"--accept-handoff"}, 0, 1, "handed_back"},
		{"handed back with more to read keeps waiting", []waitStep{moreCame, running, {work: "completed"}}, []string{"--accept-handoff"}, 0, 3, "completed"},
		{"handed back with its input unsaid keeps waiting", []waitStep{handoffUnsaid, {work: "completed"}}, nil, 0, 2, "completed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := &waitDaemon{t: t, steps: c.steps}
			// The timeout is on a fake clock: it ends a wait that misses its end.
			out, errOut, code, _ := runWait(t, d, append([]string{"work", "wait", "w1", "--timeout", "1m"}, c.args...)...)
			if polls := int(d.pauses.Load()) + 1; code != c.code || polls != c.polls {
				t.Fatalf("exit %d after %d polls, want %d after %d: %s%s", code, polls, c.code, c.polls, out, errOut)
			}
			var r waitResult
			if err := json.Unmarshal([]byte(out), &r); err != nil || r.Result != c.result || r.Work.ID != "w1" {
				t.Fatalf("result %+v (%v), want %s: %s", r, err, c.result, out)
			}
		})
	}
}

// Work held for a secret that isn't stored is waited for however long that takes,
// and the wait says once what it is, on stderr.
func TestWorkWaitSaysWhichSecretIsMissing(t *testing.T) {
	refused := client.Run{Execution: client.Execution{ID: "x1", State: "cancelled"}, LaunchState: "no_secret"}
	held := waitStep{work: "ready", inputs: 1, run: &refused, hold: &client.Hold{Kind: client.HoldSecret, Reason: "Waiting for the secret `openrouter` to be stored."}}
	d := &waitDaemon{t: t, steps: []waitStep{{work: "ready", inputs: 1}, held, held, held, {work: "completed"}}}
	out, errOut, code, _ := runWait(t, d, "work", "wait", "w1", "--fail-fast", "--timeout", "1m")
	if want := "open-conduit: w1 is held. Waiting for the secret `openrouter` to be stored.\n"; code != exitCompleted || errOut != want {
		t.Fatalf("exit %d, stderr %q, want %q: %s", code, errOut, want, out)
	}
}

func TestWorkWaitTimeout(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		d := &waitDaemon{t: t, steps: []waitStep{{work: "running", run: &client.Run{Execution: client.Execution{ID: "x1", State: "running"}}}}}
		args := []string{"work", "wait", "w1", "--timeout", "5s"}
		if cancel {
			args = append(args, "--cancel-on-timeout")
		}
		out, errOut, code, took := runWait(t, d, args...)
		if code != exitTimedOut || took != 5*time.Second {
			t.Fatalf("exit %d after %s, want 3 after 5s: %s%s", code, took, out, errOut)
		}
		var r waitResult
		if err := json.Unmarshal([]byte(out), &r); err != nil || r.Result != "timed_out" || r.Cancelled != cancel || d.cancels != map[bool]int{true: 1}[cancel] {
			t.Fatalf("cancel %v: result %+v, %d cancels: %s", cancel, r, d.cancels, out)
		}
	}
}

// A daemon that hangs can't hold the wait past --timeout: each request is
// cut off at the deadline, and the cancel still goes out.
func TestWorkWaitTimeoutBoundsRequests(t *testing.T) {
	d := &waitDaemon{t: t, hang: true, steps: []waitStep{{work: "running"}}}
	began := time.Now()
	_, errOut, code, _ := runWait(t, d, "work", "wait", "w1", "--timeout", "200ms", "--cancel-on-timeout")
	if code != exitTimedOut || d.cancels != 1 || time.Since(began) > 30*time.Second {
		t.Fatalf("exit %d, %d cancels, after %s: %s", code, d.cancels, time.Since(began), errOut)
	}
}

func TestWorkWaitErrors(t *testing.T) {
	cases := []struct {
		status int
		code   int
	}{{404, exitNotFound}, {401, exitRefused}, {403, exitRefused}, {409, exitConflict}, {422, exitInvalid}, {500, exitError}}
	for _, c := range cases {
		d := &waitDaemon{t: t, status: c.status, steps: []waitStep{{work: "ready"}}}
		if _, errOut, code, _ := runWait(t, d, "work", "wait", "w1"); code != c.code {
			t.Fatalf("status %d exited %d, want %d: %s", c.status, code, c.code, errOut)
		}
	}
	// A daemon that stays unavailable is ridden out for the grace, then 7.
	d := &waitDaemon{t: t, status: 503, steps: []waitStep{{work: "ready"}}}
	if _, errOut, code, took := runWait(t, d, "work", "wait", "w1"); code != exitUnavailable || took < waitUnavailableGrace {
		t.Fatalf("unavailable exited %d after %s: %s", code, took, errOut)
	}
	// So is one that isn't running at all, unless --timeout ends it first.
	if _, errOut, code, took := runWait(t, nil, "work", "wait", "w1"); code != exitUnavailable || took < waitUnavailableGrace {
		t.Fatalf("no daemon exited %d after %s: %s", code, took, errOut)
	}
	if _, errOut, code, _ := runWait(t, nil, "work", "wait", "w1", "--timeout", "10s"); code != exitTimedOut {
		t.Fatalf("no daemon with --timeout exited %d: %s", code, errOut)
	}
	for _, args := range [][]string{{"work", "wait"}, {"work", "wait", "w1", "--timeout", "soon"}, {"work", "wait", "w1", "--cancel-on-timeout"}, {"work", "create", "--wait", "--bogus"}, {"work", "create", "--scope", "s", "--wait", "--timeout", "0s"}} {
		if _, errOut, code, _ := runWait(t, nil, args...); code != exitUsage {
			t.Fatalf("%v exited %d, want 64: %s", args, code, errOut)
		}
	}
	// Without --wait, work create keeps its own codes, and the wait flags
	// need --wait.
	if _, errOut, code, _ := runWait(t, nil, "work", "create", "--timeout", "1m"); code != 2 || !strings.Contains(errOut, "need --wait") {
		t.Fatalf("create --timeout without --wait exited %d: %s", code, errOut)
	}
}

// work create --wait creates once under the idempotency key, then waits.
func TestWorkCreateWait(t *testing.T) {
	d := &waitDaemon{t: t, steps: []waitStep{{work: "running"}, {work: "completed"}}}
	out, errOut, code, _ := runWait(t, d, "work", "create", "--scope", "s", "--kind", "k", "--binding", "b", "--idempotency-key", "ci-run-7", "--wait")
	if code != 0 || len(d.creates) != 1 || d.creates[0] != "ci-run-7" || !strings.Contains(out, `"completed"`) {
		t.Fatalf("exit %d, creates %v: %s%s", code, d.creates, out, errOut)
	}
}

// The exit codes are a contract with CI scripts: never renumber one.
func TestWaitExitCodesNeverRenumbered(t *testing.T) {
	got := []int{exitCompleted, exitFailed, exitCancelled, exitTimedOut, exitHandedBack, exitInvalid, exitConflict, exitUnavailable, exitRefused, exitNotFound, exitError, exitUsage}
	want := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 64}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("exit code %d is %d, documented as %d", i, got[i], want[i])
		}
	}
}
