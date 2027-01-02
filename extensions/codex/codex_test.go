package codex_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/codex"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/storage"
)

// The test binary is also the segment driver: the executor runs it as
// `<test binary> segment <run dir> <records>`.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == codex.SegmentCommand {
		os.Exit(codex.RunSegment(os.Args[2:]))
	}
	os.Exit(m.Run())
}

// fakeCodex plays `codex exec --json`: it records each launch's arguments,
// stdin and environment as call-N, stdin-N and env-N, starts thread-1 on a
// fresh launch, waits on a fresh launch for FAKE_BARRIER when it is set (or
// for its own removal, when a test ended without making it),
// writes FAKE_SAYS among its events first, fails with FAKE_FAIL when set, fails a
// resumed launch before its turn starts,
// once it has, or once its message is saved too with FAKE_FAIL_RESUMED "early",
// "started" or "saved", and otherwise ends with FAKE_STATE (default
// review) as the status its last message is, with the handoff "note N", or none
// with FAKE_NO_NOTE. It gives
// one when the thread's message asks for it, unless FAKE_FORGETS is set. Held to
// an --output-schema it answers in it at once and calls no tool, as the model of
// a provider that enforces one does (#1970). It opens --output-last-message as it
// starts, as codex 0.180.0 does. The
// tidy file, when there is one, is run before a turn's last message, the
// directory of --output-last-message in $RUN and the turn in $n. A
// fresh launch's thread is the thread file's (thread-1 by default); when
// the context file is there, the thread's session file under CODEX_HOME
// ends with a token_count of that context. A turn that fails first writes
// FAKE_LIMITS there as a token_count's rate_limits, when set, and every turn
// writes FAKE_ROLLOUT there. Each turn uses FAKE_USAGE ("input
// cached output", 10 4 3 by default) and reports the thread's running total,
// as codex does, kept in total-THREAD. As codex does too, it says that a turn
// started before it saves the turn's message in the thread's session file, and
// refuses to resume a thread without one, or with an empty one; FAKE_DIES "announced" or "started"
// ends a fresh launch once it has said that of its thread or its turn. Without
// a CODEX_HOME it does neither.
const fakeCodex = `#!/bin/sh
d="$FAKE_DIR"
n=1; while [ -e "$d/call-$n" ]; do n=$((n+1)); done
printf '%s\n' "$@" > "$d/call-$n"
cat > "$d/stdin-$n"
env > "$d/env-$n"
note="note $n"; [ -z "$FAKE_NO_NOTE" ] || note=
resume=0; structured=0; schema=; RUN=; prev=; penult=; ult=
for a in "$@"; do
  [ "$a" = resume ] && resume=1
  [ "$prev" = --output-schema ] && schema=$a
  [ "$prev" = --output-last-message ] && { RUN=$(dirname "$a"); exec 6>"$a"; }
  prev=$a
  penult=$ult; ult=$a
done
[ $resume = 0 ] && rm -f "$d/structured"
grep -q '^## How to end this turn$' "$d/stdin-$n" && : > "$d/structured"
[ -e "$d/structured" ] && [ -z "$FAKE_FORGETS" ] && structured=1
[ -n "$schema" ] && structured=1
thread=$penult
[ $resume = 0 ] && thread=$(cat "$d/thread" 2>/dev/null || echo thread-1)
session="$CODEX_HOME/sessions/2026/11/03/rollout-2026-11-03T00-00-00-$thread.jsonl"
[ $resume = 1 ] && [ -n "$CODEX_HOME" ] && [ ! -s "$session" ] && { echo "Error: no rollout found for thread id $thread" >&2; exit 1; }
[ $resume = 0 ] && echo '{"type":"thread.started","thread_id":"'"$thread"'"}'
[ $resume = 0 ] && [ "$FAKE_DIES" = announced ] && exit 1
if [ -e "$d/context" ] && [ -n "$CODEX_HOME" ]; then
  mkdir -p "$CODEX_HOME/sessions/2026/11/03"
  printf '{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1,"total_tokens":%s}}}}\n' "$(cat "$d/context")" >> "$CODEX_HOME/sessions/2026/11/03/rollout-2026-11-03T00-00-00-$thread.jsonl"
fi
[ $resume = 1 ] && [ "$FAKE_FAIL_RESUMED" = early ] && { echo "not signed in" >&2; exit 1; }
echo '{"type":"turn.started"}'
[ $resume = 0 ] && [ "$FAKE_DIES" = started ] && exit 1
[ $resume = 1 ] && [ "$FAKE_FAIL_RESUMED" = started ] && { echo "stream closed" >&2; exit 1; }
if [ -n "$CODEX_HOME" ]; then
  mkdir -p "$(dirname "$session")"
  printf '{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"%s"}]}}\n' "$(sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' "$d/stdin-$n" | awk '{printf "%s\\n", $0}')" >> "$session"
fi
[ $resume = 1 ] && [ "$FAKE_FAIL_RESUMED" = saved ] && { echo "stream closed" >&2; exit 1; }
[ -n "$FAKE_SAYS" ] && printf '%s\n' "$FAKE_SAYS"
: > "$d/started-$n"
if [ $resume = 0 ] && [ -n "$FAKE_BARRIER" ]; then
  while [ ! -e "$FAKE_BARRIER" ]; do [ -e "$0" ] || exit 1; sleep 0.02; done
fi
if [ -n "$FAKE_ROLLOUT" ]; then
  mkdir -p "$CODEX_HOME/sessions/2026/11/03"
  printf '%s\n' "$FAKE_ROLLOUT" >> "$CODEX_HOME/sessions/2026/11/03/rollout-2026-11-03T00-00-00-$thread.jsonl"
fi
if [ -n "$FAKE_FAIL" ]; then
  if [ -n "$FAKE_LIMITS" ]; then
    mkdir -p "$CODEX_HOME/sessions/2026/11/03"
    printf '{"type":"event_msg","payload":{"type":"token_count","info":null,"rate_limits":%s}}\n' "$FAKE_LIMITS" >> "$CODEX_HOME/sessions/2026/11/03/rollout-2026-11-03T00-00-00-$thread.jsonl"
  fi
  printf '{"type":"turn.failed","error":{"message":"%s"}}\n' "$FAKE_FAIL"
  echo "codex failed" >&2
  exit 1
fi
if [ -z "$schema" ]; then
  echo '{"type":"item.completed","item":{"type":"mcp_tool_call"}}'
  [ -e "$d/tidy" ] && . "$d/tidy"
  echo '{"type":"item.completed","item":{"type":"agent_message","text":"done"}}'
fi
[ -n "$RUN" ] && [ $structured = 1 ] && printf '{"state":"%s","summary":"turn %s","handoff":"%s","report":""}' "${FAKE_STATE:-review}" "$n" "$note" >&6
[ $structured = 1 ] && printf '{"type":"item.completed","item":{"type":"agent_message","text":"{\\"state\\":\\"%s\\",\\"summary\\":\\"turn %s\\",\\"handoff\\":\\"%s\\",\\"report\\":\\"\\"}"}}\n' "${FAKE_STATE:-review}" "$n" "$note"
[ $resume = 0 ] && rm -f "$d/total-$thread"
read -r in cached out 2>/dev/null < "$d/total-$thread" || { in=0; cached=0; out=0; }
set -- ${FAKE_USAGE:-10 4 3}
in=$((in+$1)); cached=$((cached+$2)); out=$((out+$3))
echo "$in $cached $out" > "$d/total-$thread"
printf '{"type":"turn.completed","usage":{"input_tokens":%s,"cached_input_tokens":%s,"output_tokens":%s}}\n' $in $cached $out
`

type fixture struct {
	t     *testing.T
	state string
	fake  string
	bin   string
	art   *memoryArtifacts
	// store is the shared store, which outlives a state directory.
	store storage.Store
	// clock, when set, is the executor's wall clock.
	clock *time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root, err := os.MkdirTemp("", "oc-codex-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// A run still waiting ends as this goes, and its wrapper may write
		// that into a folder being removed.
		for i := 0; i < 100 && os.RemoveAll(root) != nil; i++ {
			time.Sleep(10 * time.Millisecond)
		}
	})
	f := &fixture{t: t, state: filepath.Join(root, "state"), fake: filepath.Join(root, "fake"), art: &memoryArtifacts{data: map[string][]byte{}}, store: &memoryStore{kv: map[string][]byte{}}}
	if err := os.MkdirAll(f.fake, 0o700); err != nil {
		t.Fatal(err)
	}
	f.bin = filepath.Join(root, "codex")
	if err := os.WriteFile(f.bin, []byte(fakeCodex), 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) executor() *codex.Executor {
	f.t.Helper()
	return f.executorWith(func(*codex.Options) {})
}

// executorWith is executor with the options changed by set.
func (f *fixture) executorWith(set func(*codex.Options)) *codex.Executor {
	f.t.Helper()
	self, err := os.Executable()
	if err != nil {
		f.t.Fatal(err)
	}
	var now func() time.Time
	if f.clock != nil {
		now = func() time.Time { return *f.clock }
	}
	o := codex.Options{StateDir: f.state, Store: f.store, Artifacts: f.art, Driver: []string{self, codex.SegmentCommand}, Now: now,
		PollInterval: 20 * time.Millisecond, Grace: 200 * time.Millisecond,
		Environ: func() []string {
			return []string{"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "OPENAI_API_KEY=leak", "OS_TOKEN=leak"}
		}}
	set(&o)
	e, err := codex.New(o)
	if err != nil {
		f.t.Fatal(err)
	}
	return e
}

// config is a binding config running the fake, with env added.
func (f *fixture) config(extra map[string]any, env map[string]string) domain.Payload {
	vars := map[string]string{"FAKE_DIR": f.fake}
	// The segment driver is this test binary, so in a race run it is
	// race-built, and it gets the run's race detector settings the way a
	// run gets any variable. Without them the driver sleeps a second as it
	// exits (the race runtime's default), which a test waited out for
	// every turn it ran.
	if gorace := os.Getenv("GORACE"); gorace != "" {
		vars["GORACE"] = gorace
	}
	for k, v := range env {
		vars[k] = v
	}
	c := map[string]any{"binary": f.bin, "env": vars}
	for k, v := range extra {
		c[k] = v
	}
	b, _ := json.Marshal(c)
	return domain.Payload{Data: b}
}

func request(work, execution string, config domain.Payload, inputs ...domain.Event) extension.RunRequest {
	w := domain.Work{ID: domain.ID(work), ScopeID: "scope", CorrelationKeys: []domain.CorrelationKey{{Source: "fixture", ExternalID: "issue-42"}}}
	return extension.RunRequest{Work: w, Execution: domain.Execution{ID: domain.ID(execution), Attempt: 1, Lease: domain.Lease{Epoch: 1}},
		Trigger: domain.Event{ID: "trigger"}, Inputs: inputs, Context: extension.ExecutionContext{Config: config},
		PersistRecovery: func(domain.Payload) error { return nil }}
}

// told is a turn's message up to where it asks for the turn's status, which ends
// a structured one.
func (f *fixture) told(name string) string {
	f.t.Helper()
	told, _, _ := strings.Cut(f.read(name), "\n\n## How to end this turn\n\n")
	return strings.TrimSpace(told)
}

func (f *fixture) read(name string) string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.fake, name))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func run(t *testing.T, e *codex.Executor, r extension.RunRequest) extension.Result {
	t.Helper()
	h, err := e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := h.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := extension.ValidateResult(res); err != nil {
		t.Fatal(err)
	}
	return res
}

type fields struct {
	Status, Reason, Kind, Log          string
	Activity, Transcript, Conversation string
	Turns                              int
	ToolCalls                          int `json:"tool_calls"`
	Limited                            bool
	Injected                           *struct{ Accepted, Consumed int }
}

func data(t *testing.T, res extension.Result) fields {
	t.Helper()
	var f fields
	if err := json.Unmarshal(res.Outcome.Data.Data, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

// TestLargeThreadHandsOff: a thread whose last turn ended with more than
// handoff_tokens of context (codex's session file says how much) is left
// for a new one started from the turn's handoff note; a smaller one
// resumes, and handoff_tokens 0 always resumes. auto_compact_tokens reaches
// codex as -c model_auto_compact_token_limit, 250000 by default.
func TestLargeThreadHandsOff(t *testing.T) {
	f := newFixture(t)
	e := f.executor()
	extra := map[string]any{}
	env := map[string]string{"CODEX_HOME": filepath.Join(f.fake, "home")}
	set := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(f.fake, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	type extra2 struct {
		Context       int64  `json:"context_tokens"`
		HandoffReason string `json:"handoff_reason"`
	}
	turn := func(n int) extra2 {
		t.Helper()
		res := run(t, e, request("work-h", "exec-h-"+strconv.Itoa(n), f.config(extra, env)))
		var x extra2
		if err := json.Unmarshal(res.Outcome.Data.Data, &x); err != nil {
			t.Fatal(err)
		}
		return x
	}

	set("context", "150000")
	if x := turn(1); x.Context != 150000 {
		t.Fatalf("context %+v", x)
	}
	if call := f.read("call-1"); !strings.Contains(call, "\nmodel_auto_compact_token_limit=250000\n") {
		t.Fatalf("the default auto-compact limit isn't passed:\n%s", call)
	}
	set("context", "250000")
	turn(2)
	if call := f.read("call-2"); !strings.HasPrefix(call, "exec\nresume\n") || !strings.Contains(call, "\nthread-1\n-\n") {
		t.Fatalf("a small thread didn't resume:\n%s", call)
	}
	// Over the default 200000: a new thread from the note.
	set("thread", "thread-2")
	set("context", "1000")
	if x := turn(3); x.HandoffReason != "size" {
		t.Fatalf("handoff reason %+v", x)
	}
	if call := f.read("call-3"); strings.Contains(call, "\nresume\n") {
		t.Fatalf("a large thread was resumed:\n%s", call)
	}
	if in := f.read("stdin-3"); !strings.Contains(in, "42 handoff\n\n## Handoff from your last session\n\nnote 2\n\n## Since your last turn") {
		t.Fatalf("handoff prompt:\n%s", in)
	}
	// The new thread is the one resumed next.
	turn(4)
	if call := f.read("call-4"); !strings.Contains(call, "\nthread-2\n-\n") {
		t.Fatalf("the new thread wasn't resumed:\n%s", call)
	}
	// handoff_tokens 0 always resumes; auto_compact_tokens 0 passes nothing.
	extra["handoff_tokens"], extra["auto_compact_tokens"] = 0, 0
	set("context", "900000")
	turn(5)
	turn(6)
	if call := f.read("call-6"); !strings.Contains(call, "\nthread-2\n-\n") || strings.Contains(call, "model_auto_compact_token_limit") {
		t.Fatalf("handoff_tokens 0 or auto_compact_tokens 0 ignored:\n%s", call)
	}
}

// TestColdThreadHandsOff: a thread whose last turn ended more than
// handoff_minutes ago (55 by default) is left for a new one from the note,
// as Claude Code's cold session is; cold_turns: resume resumes it.
func TestColdThreadHandsOff(t *testing.T) {
	f := newFixture(t)
	clock := time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)
	f.clock = &clock
	e := f.executor()
	extra := map[string]any{}
	turn := func(n int) string {
		t.Helper()
		res := run(t, e, request("work-cold", "exec-cold-"+strconv.Itoa(n), f.config(extra, nil)))
		var x struct {
			HandoffReason string `json:"handoff_reason"`
		}
		if err := json.Unmarshal(res.Outcome.Data.Data, &x); err != nil {
			t.Fatal(err)
		}
		return x.HandoffReason
	}
	set := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(f.fake, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	turn(1)
	clock = clock.Add(30 * time.Minute)
	if turn(2) != "" || !strings.Contains(f.read("call-2"), "\nthread-1\n-\n") {
		t.Fatalf("a warm thread didn't resume:\n%s", f.read("call-2"))
	}
	clock = clock.Add(2 * time.Hour)
	set("thread", "thread-2")
	if r := turn(3); r != "cold" || strings.Contains(f.read("call-3"), "\nresume\n") {
		t.Fatalf("a cold thread wasn't handed off (%q):\n%s", r, f.read("call-3"))
	}
	if in := f.read("stdin-3"); !strings.Contains(in, "42 handoff\n\n## Handoff from your last session\n\nnote 2") {
		t.Fatalf("handoff prompt:\n%s", in)
	}
	extra["cold_turns"] = "resume"
	clock = clock.Add(2 * time.Hour)
	if turn(4) != "" || !strings.Contains(f.read("call-4"), "\nthread-2\n-\n") {
		t.Fatalf("cold_turns: resume didn't resume:\n%s", f.read("call-4"))
	}
}

// TestColdThreadWithoutANote (#1986): a cold thread whose last turn left no note is
// left for a new one if that turn left nothing pending, and resumed otherwise.
func TestColdThreadWithoutANote(t *testing.T) {
	for state, want := range map[string]string{"finished": "cold", "done": "cold", "review": ""} {
		t.Run(state, func(t *testing.T) {
			f := newFixture(t)
			clock := time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)
			f.clock = &clock
			e := f.executor()
			cfg := f.config(nil, map[string]string{"FAKE_STATE": state, "FAKE_NO_NOTE": "1"})
			run(t, e, request("work-daily", "exec-daily-1", cfg))
			clock = clock.Add(24 * time.Hour)
			res := run(t, e, request("work-daily", "exec-daily-2", cfg))
			var x struct {
				HandoffReason string `json:"handoff_reason"`
			}
			if err := json.Unmarshal(res.Outcome.Data.Data, &x); err != nil {
				t.Fatal(err)
			}
			if x.HandoffReason != want {
				t.Fatalf("handoff reason %q, want %q", x.HandoffReason, want)
			}
			const note = "42 handoff\n\n## Handoff from your last session\n\n(Your last session finished what it had to do and left no note.)\n\n## Since your last turn"
			if in := f.read("stdin-2"); strings.Contains(in, note) != (want != "") {
				t.Fatalf("prompt:\n%s", in)
			}
		})
	}
}

func TestExecutorConformance(t *testing.T) {
	f := newFixture(t)
	conformance.RunExecutor(t, func() extension.Executor { return f.executor() }, request("work-c", "exec-c", f.config(nil, nil)))
}

// TestUsageConformance: the shared usage case, each turn from an executor
// on a state directory of its own, as after a move to another host.
func TestUsageConformance(t *testing.T) {
	f := newFixture(t)
	cfg := f.config(nil, map[string]string{"FAKE_USAGE": fmt.Sprint(conformance.UsageInput, conformance.UsageCacheRead, conformance.UsageOutput)})
	n := 0
	conformance.RunExecutorUsage(t, conformance.UsageFixture{
		Executor: func() extension.Executor {
			n++
			f.state = filepath.Join(filepath.Dir(f.state), "state-"+strconv.Itoa(n))
			return f.executor()
		},
		Requests: []extension.RunRequest{request("work-t", "exec-t-1", cfg), request("work-t", "exec-t-2", cfg), request("work-t", "exec-t-3", cfg)},
	})
}

// TestThreadUsageIsEachTurnsOwn: codex reports a thread's running total, and
// each turn is charged what it added to it: three equal turns on one thread,
// the last after a restart, add up to the thread's total. A segment with a
// follow-up turn is charged both turns; a total that went down starts again.
func TestThreadUsageIsEachTurnsOwn(t *testing.T) {
	f := newFixture(t)
	cfg := f.config(nil, map[string]string{"FAKE_USAGE": "1000 0 10"})
	e := f.executor()
	var in, out uint64
	turn := func(id string, wantIn, wantOut uint64) {
		t.Helper()
		u := run(t, e, request("work-u", id, cfg)).Usage
		if u.InputTokens == nil || *u.InputTokens != wantIn || *u.OutputTokens != wantOut {
			t.Fatalf("%s: usage %+v, want %d and %d", id, u, wantIn, wantOut)
		}
		in, out = in+*u.InputTokens, out+*u.OutputTokens
	}
	turn("exec-u-1", 1000, 10)
	turn("exec-u-2", 1000, 10)
	e = f.executor()
	turn("exec-u-3", 1000, 10)
	if in != 3000 || out != 30 || strings.TrimSpace(f.read("total-thread-1")) != "3000 0 30" {
		t.Fatalf("recorded %d and %d for a thread of %s", in, out, f.read("total-thread-1"))
	}
	if n := strings.Count(f.read("call-3"), "resume"); n != 1 {
		t.Fatalf("the third turn didn't resume the thread:\n%s", f.read("call-3"))
	}
	// The thread's total starts again.
	if err := os.WriteFile(filepath.Join(f.fake, "total-thread-1"), []byte("5 0 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	turn("exec-u-4", 1005, 11)
	turn("exec-u-5", 1000, 10)
}

// TestThreadWithoutATotal: a thread an earlier version recorded has no
// total, so the next turn is measured from the one in codex's session file.
func TestThreadWithoutATotal(t *testing.T) {
	f := newFixture(t)
	home := filepath.Join(f.fake, "home")
	cfg := f.config(nil, map[string]string{"CODEX_HOME": home, "FAKE_USAGE": "1000 0 10"})
	run(t, f.executor(), request("work-o", "exec-o-1", cfg))
	if err := f.store.Transact(context.Background(), storage.Guard{Now: time.Now()}, func(tx storage.Tx) error {
		return tx.Put("codex", "work/work-o", []byte(`{"work":"work-o","thread":"thread-1"}`))
	}); err != nil {
		t.Fatal(err)
	}
	day := filepath.Join(home, "sessions", "2026", "11", "03")
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1000,"cached_input_tokens":0,"output_tokens":10,"total_tokens":1010},"last_token_usage":{"total_tokens":1010}}}}` + "\n"
	if err := os.WriteFile(filepath.Join(day, "rollout-2026-11-03T00-00-00-thread-1.jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if u := run(t, f.executor(), request("work-o", "exec-o-2", cfg)).Usage; *u.InputTokens != 1000 || *u.OutputTokens != 10 {
		t.Fatalf("usage %d and %d, want the turn's own 1000 and 10", *u.InputTokens, *u.OutputTokens)
	}
}

// TestProviderRefusals: what codex 0.164.0 says for each refusal. A brief
// limit is retried on the runtime's delays, a usage limit waits, a provider that
// didn't answer is an outage, and what only a person can fix says so and spends
// no retries.
func TestProviderRefusals(t *testing.T) {
	f := newFixture(t)
	e := f.executor()
	for i, c := range []struct {
		name, says, reason string
		hint, permanent    bool
	}{
		{"brief rate limit", "exceeded retry limit, last status: 429 Too Many Requests", "rate_limit", false, false},
		{"brief rate limit mid-stream", "stream disconnected before completion: Rate limit reached for gpt-5 on tokens per min", "rate_limit", false, false},
		{"out of quota", "Quota exceeded. Check your plan and billing details.", "no_credit", false, true},
		{"out of credit", "unexpected status 402 Payment Required: Insufficient credits, url: http://127.0.0.1/v1/responses", "no_credit", false, true},
		{"bad key", "unexpected status 401 Unauthorized: Incorrect API key provided: sk-proj-abcd1234., url: http://127.0.0.1/v1/responses", "auth", false, true},
		{"blocked by the sandbox", "unexpected status 403 Forbidden: Connection to models.test blocked: resolved to a loopback address, url: http://models.test/v1/responses", "endpoint_blocked", false, true},
		{"usage limit", "You’ve hit your usage limit. Visit https://chatgpt.com/settings/usage to purchase more credits or try again at 5:46 PM.", "usage_limit", true, false},
		{"server error", "unexpected status 503 Service Unavailable: billing is down, url: http://127.0.0.1/v1/responses", "provider_unavailable", false, false},
		{"overloaded", "unexpected status 529 <unknown status code>: Overloaded, url: http://127.0.0.1/v1/responses", "provider_unavailable", false, false},
		{"timed out", "unexpected status 408 Request Timeout: slow, url: http://127.0.0.1/v1/responses", "provider_unavailable", false, false},
		{"cut off", "stream disconnected before completion: error sending request", "provider_unavailable", false, false},
		{"cut off mid-answer", "stream disconnected before completion: Transport error: network error: error decoding response body", "provider_unavailable", false, false},
		{"at capacity", "Selected model is at capacity. Please try a different model.", "provider_unavailable", false, false},
		{"stopped short", "stream disconnected before completion: Incomplete response returned, reason: content_filter", "error", false, false},
		{"no such model", "unexpected status 404 Not Found: The model does not exist, url: http://127.0.0.1/v1/responses", "error", false, false},
		{"another service's outage", "curl: (22) The requested URL returned error: 503", "error", false, false},
		{"another error", "could not read billing/quota.go", "error", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			res := run(t, e, request("work-r-"+strconv.Itoa(i), "exec-r-"+strconv.Itoa(i), f.config(nil, map[string]string{"FAKE_FAIL": c.says})))
			var d struct{ Reason, Detail, Remedy string }
			if err := json.Unmarshal(res.Outcome.Data.Data, &d); err != nil {
				t.Fatal(err)
			}
			if res.Outcome.Kind != domain.OutcomeFailed || d.Reason != c.reason || (res.RetryHint != nil) != c.hint || res.Permanent != c.permanent {
				t.Fatalf("%+v, hint %v, permanent %v", res.Outcome, res.RetryHint, res.Permanent)
			}
			if (res.Outage != nil) != (c.reason == "provider_unavailable") || res.Outage != nil && res.Outage.Service != "OpenAI" {
				t.Fatalf("outage %+v for %s", res.Outage, c.reason)
			}
			if explained := c.reason != "error" && c.reason != "usage_limit"; (d.Remedy != "") != explained || (d.Detail != "") != explained {
				t.Fatalf("detail %q, remedy %q", d.Detail, d.Remedy)
			}
			if strings.Contains(string(res.Outcome.Data.Data)+res.Outcome.Summary, "abcd1234") {
				t.Fatalf("the outcome holds the key: %+v", res.Outcome)
			}
		})
	}
}

// steppedClock moves on by step each time it is read.
func steppedClock(step time.Duration) func() time.Time {
	var reads atomic.Int64
	start := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	return func() time.Time { return start.Add(time.Duration(reads.Add(1)) * step) }
}

const waitingForNetwork = `{"type":"error","message":"Reconnecting... waiting for network (Connection failed: error sending request)"}`

// TestCodexWaitingForTheNetwork: codex waits for a provider it can't connect to
// without end, so its turn is ended as an outage, and the next goes on in its
// thread. One that got through meanwhile is left to finish.
func TestCodexWaitingForTheNetwork(t *testing.T) {
	f := newFixture(t)
	barrier := filepath.Join(f.fake, "go")
	env := map[string]string{"CODEX_HOME": filepath.Join(f.fake, "home"), "FAKE_SAYS": waitingForNetwork, "FAKE_BARRIER": barrier}
	e := f.executorWith(func(o *codex.Options) { o.Now = steppedClock(5 * time.Second) })
	r := request("work-n", "exec-n-1", f.config(nil, env))
	r.Answered = func() { t.Error("it said the provider answered") }
	res := run(t, e, r)
	if d := data(t, res); res.Outcome.Kind != domain.OutcomeFailed || d.Reason != "provider_unavailable" || res.Outage == nil || res.Outage.Service != "OpenAI" {
		t.Fatalf("%+v %s outage %+v", res.Outcome, res.Outcome.Data.Data, res.Outage)
	}
	if err := os.WriteFile(barrier, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if res = run(t, e, request("work-n", "exec-n-2", f.config(nil, env))); res.Outcome.Kind != domain.OutcomeHandoff || res.Outage != nil {
		t.Fatalf("one that got through: %+v outage %+v", res.Outcome, res.Outage)
	}
	if call := f.read("call-2"); !strings.HasPrefix(call, "exec\nresume\n") {
		t.Fatalf("the next turn didn't go on in the thread:\n%s", call)
	}
}

// TestCodexAnswered: the host hears that the provider answered while the turn
// goes on, and a command that met another service's 503 is no outage of it.
func TestCodexAnswered(t *testing.T) {
	f := newFixture(t)
	barrier := filepath.Join(f.fake, "go")
	r := request("work-a", "exec-a", f.config(nil, map[string]string{"FAKE_BARRIER": barrier,
		"FAKE_SAYS": `{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"curl: (22) The requested URL returned error: 503","exit_code":22}}`}))
	answered := make(chan struct{}, 4)
	r.Answered = func() { answered <- struct{}{} }
	h, err := f.executor().Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	type ended struct {
		res extension.Result
		err error
	}
	done := make(chan ended, 1)
	go func() {
		res, err := h.Wait(context.Background())
		done <- ended{res, err}
	}()
	select {
	case <-answered:
	case got := <-done:
		t.Fatalf("the turn ended first: %+v (%v)", got.res.Outcome, got.err)
	case <-time.After(20 * time.Second):
		t.Fatal("the host never heard")
	}
	if err = os.WriteFile(barrier, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.err != nil || got.res.Outcome.Kind != domain.OutcomeHandoff || got.res.Outage != nil {
		t.Fatalf("%+v outage %+v (%v)", got.res.Outcome, got.res.Outage, got.err)
	}
	if len(answered) != 0 {
		t.Fatal("it said so again")
	}
}

// TestStateSweeperConformance: a run directory of an execution the host
// doesn't know is released, and a known one is kept.
func TestStateSweeperConformance(t *testing.T) {
	f := newFixture(t)
	conformance.RunStateSweeper(t, func() conformance.StateSweepFixture {
		return conformance.StateSweepFixture{Executor: f.executor(), Known: request("work-sk", "exec-sk", f.config(nil, nil)), Unknown: request("work-su", "exec-su", f.config(nil, nil))}
	})
}

// owner words an Event as the extension that owns it would.
func owner(_ context.Context, e domain.Event) (string, bool) {
	return "### In its owner's words: " + string(e.Data.Data), true
}

// TestInjectConformance: an Event injected while the first turn runs is
// taken in by a follow-up `codex exec resume` turn on the same thread, in
// the same segment, and proved consumed. Both turns are told their Events in the
// words of the extension that owns them (#1891).
func TestInjectConformance(t *testing.T) {
	f := newFixture(t)
	barrier := filepath.Join(f.fake, "go")
	conformance.RunInjectExecutor(t, func() conformance.InjectFixture {
		r := request("work-i", "exec-i", f.config(nil, map[string]string{"FAKE_BARRIER": barrier}), domain.Event{ID: "first", Type: "x.note", Data: domain.Payload{Data: []byte(`{"body":"first"}`)}})
		r.Render = owner
		return conformance.InjectFixture{Executor: f.executor(), Request: r,
			Ready:  func() error { return waitFile(filepath.Join(f.fake, "started-1")) },
			Finish: func() error { return os.WriteFile(barrier, nil, 0o600) }}
	})
	follow := f.read("call-2")
	if !strings.HasPrefix(follow, "exec\nresume\n") || !strings.Contains(follow, "\nthread-1\n-\n") {
		t.Fatalf("follow-up turn:\n%s", follow)
	}
	if in := f.told("stdin-1"); !strings.HasSuffix(in, "## Already waiting\n\n### In its owner's words: {\"body\":\"first\"}") {
		t.Fatalf("first message:\n%s", in)
	}
	if in := f.read("stdin-2"); !strings.HasPrefix(in, "## Arrived during this turn") || !strings.Contains(in, "\n\n### In its owner's words: {") || !strings.Contains(in, "also this") {
		t.Fatalf("follow-up message:\n%s", in)
	}
	if _, err := os.Stat(filepath.Join(f.fake, "call-3")); err == nil {
		t.Fatal("the segment ran a third turn with nothing pending")
	}
}

func waitFile(path string) error {
	for i := 0; i < 1000; i++ {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("%s never appeared", path)
}

// TestLiveOutput: a running turn shows what its agent has said and done so far,
// in the order its artifacts will have, and is not live once it ends. The log
// that is kept goes on from the one that was shown.
func TestLiveOutput(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	barrier := filepath.Join(f.fake, "go")
	const says = `{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"Looking."}}
{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"make","aggregated_output":"","exit_code":null,"status":"in_progress"}}`
	e := f.executor()
	if _, err := e.Live(context.Background(), "exec-l", 0); !errors.Is(err, extension.ErrNotLive) {
		t.Fatalf("live before launch: %v", err)
	}
	handle, err := e.Run(context.Background(), request("work-l", "exec-l", f.config(nil, map[string]string{"FAKE_BARRIER": barrier, "FAKE_SAYS": says})))
	if err != nil {
		t.Fatal(err)
	}
	if err := waitFile(filepath.Join(f.fake, "started-1")); err != nil {
		t.Fatal(err)
	}
	const said = "session started\nassistant: Looking.\n  tool command_execution {\"command\":\"make\"}\n"
	out, err := e.Live(context.Background(), "exec-l", 0)
	if err != nil {
		t.Fatal(err)
	}
	var shape []string
	for _, o := range out {
		shape = append(shape, o.Name+" "+o.MediaType)
		if o.Size != int64(len(o.Content)) {
			t.Errorf("%s: %d bytes of %d", o.Name, len(o.Content), o.Size)
		}
	}
	if want := []string{"activity " + modelprovider.ActivityMediaType, "transcript " + codex.TranscriptMediaType, "conversation " + extension.ConversationMediaType, "stderr " + codex.LogMediaType}; !slices.Equal(shape, want) {
		t.Fatalf("live outputs %q, want %q", shape, want)
	}
	if string(out[0].Content) != said || !strings.Contains(string(out[1].Content), `"type":"thread.started"`) || !strings.Contains(string(out[2].Content), `"text":"Looking."`) {
		t.Fatalf("live activity %q, transcript %q, conversation %q", out[0].Content, out[1].Content, out[2].Content)
	}
	if tail, err := e.Live(context.Background(), "exec-l", 5); err != nil || string(tail[0].Content) != "ke\"}\n" || tail[1].Size != out[1].Size || len(tail[1].Content) != 5 || len(tail[2].Content) != 5 {
		t.Fatalf("tailed %+v %v", tail, err)
	}
	if err := os.WriteFile(barrier, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := handle.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d := data(t, res)
	if len(res.Artifacts) != 3 || res.Artifacts[0].ID != d.Activity || res.Artifacts[1].ID != d.Transcript || res.Artifacts[2].ID != d.Conversation || res.Artifacts[2].MediaType != extension.ConversationMediaType {
		t.Fatalf("artifacts %+v for %s", res.Artifacts, res.Outcome.Data.Data)
	}
	if log := string(f.art.data[d.Activity]); !strings.HasPrefix(log, said) || !strings.HasSuffix(log, "assistant: done\n  tool status {\"state\":\"review\",\"summary\":\"turn 1\",\"handoff\":\"note 1\"}\n  result \nturn ended (success)\n") {
		t.Fatalf("the kept log:\n%s", log)
	}
	if raw := string(f.art.data[d.Transcript]); !strings.HasPrefix(raw, `{"type":"thread.started"`) || !strings.Contains(raw, `"type":"turn.completed"`) {
		t.Fatalf("the kept transcript:\n%s", raw)
	}
	if _, err := e.Live(context.Background(), "exec-l", 0); !errors.Is(err, extension.ErrNotLive) {
		t.Fatalf("live after the turn: %v", err)
	}
}

// TestTurnsOnTheWorksThread: a Work's first turn starts a thread on the
// playbook, its status hands the Work back with core.turn.v1 data, and the
// next turn resumes that thread on the events since.
func TestTurnsOnTheWorksThread(t *testing.T) {
	f := newFixture(t)
	plugin := filepath.Join(f.fake, "plugin")
	if err := os.MkdirAll(filepath.Join(plugin, "skills", "work-issue"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugin, "skills", "work-issue", "SKILL.md"), []byte("---\nname: work-issue\n---\n# Work an issue\n\nDo the work."), 0o600); err != nil {
		t.Fatal(err)
	}
	e := f.executor()
	cfg := f.config(map[string]any{"playbook": "work-issue", "plugin_dir": plugin, "model": "gpt-test", "asks": map[string]string{"review": "a sign-off"}}, nil)
	comment := domain.Event{ID: "ev-1", Type: "github.issue.comment", Data: domain.Payload{Data: []byte(`{"author":"alex","body":"please fix"}`)}}
	res := run(t, e, request("work-1", "exec-1", cfg, comment))
	if turn, _ := domain.TurnOf(&res.Outcome); turn.Asked() != "a sign-off" {
		t.Fatalf("the turn asks for %q", turn.Asked())
	}
	if res.Outcome.Kind != domain.OutcomeHandoff || res.Outcome.Summary != "turn 1" || res.Outcome.Data.Schema != domain.TurnSchema {
		t.Fatalf("first turn: %+v", res.Outcome)
	}
	d := data(t, res)
	if d.Status != "review" || d.Kind != "start" || d.Turns != 1 || d.ToolCalls != 1 || d.Transcript == "" {
		t.Fatalf("first turn data: %+v", d)
	}
	if res.Usage.InputTokens == nil || *res.Usage.InputTokens != 10 || *res.Usage.CachedTokens != 4 || *res.Usage.OutputTokens != 3 {
		t.Fatalf("usage: %+v", res.Usage)
	}
	first := f.read("call-1")
	for _, want := range []string{"exec\n", "--model\ngpt-test\n", `sandbox_mode="danger-full-access"`, `approval_policy="never"`, "--json\n", "\n-\n"} {
		if !strings.Contains(first, want) {
			t.Fatalf("first launch lacks %q:\n%s", want, first)
		}
	}
	if strings.Contains(first, "resume") || strings.Contains(first, "mcp_servers") {
		t.Fatalf("first launch resumed or had a toolbelt without one:\n%s", first)
	}
	in := f.read("stdin-1")
	if !strings.HasPrefix(in, "# Work an issue\n\nDo the work.\n\nARGUMENTS: 42\n\n## Already waiting\n\n### github.issue.comment by alex") || !strings.Contains(in, "please fix") {
		t.Fatalf("first message:\n%s", in)
	}

	res = run(t, e, request("work-1", "exec-2", cfg, domain.Event{ID: "ev-2", Type: "checks", Data: domain.Payload{Data: []byte(`{"state":"passed"}`)}}))
	if d := data(t, res); d.Kind != "events" || d.Turns != 1 || res.Outcome.Kind != domain.OutcomeHandoff {
		t.Fatalf("second turn: %+v %+v", res.Outcome, d)
	}
	if second := f.read("call-2"); !strings.HasPrefix(second, "exec\nresume\n") || !strings.HasSuffix(second, "\nthread-1\n-\n") {
		t.Fatalf("second launch:\n%s", second)
	}
	if in := f.read("stdin-2"); !strings.Contains(in, "ARGUMENTS: 42 events\n\n## Since your last turn") || !strings.Contains(in, "State: passed") {
		t.Fatalf("second message:\n%s", in)
	}

	// A finished status completes the Work.
	// A finished status completes the Work. Without plugin_dir the
	// playbook comes from the host's directory.
	finished := f.config(map[string]any{"playbook": "work-issue"}, map[string]string{"FAKE_STATE": "finished"})
	r := request("work-1", "exec-3", finished)
	r.Context.PlaybookDir = plugin
	if res = run(t, e, r); res.Outcome.Kind != domain.OutcomeCompleted {
		t.Fatalf("finished: %+v", res.Outcome)
	}
	if in := f.read("stdin-3"); !strings.HasPrefix(in, "# Work an issue") {
		t.Fatalf("host playbook:\n%s", in)
	}
	if res = run(t, e, request("work-2", "exec-4", finished)); res.Outcome.Kind != domain.OutcomeFailed || data(t, res).Reason != "invalid_config" {
		t.Fatalf("no playbook dir: %+v", res.Outcome)
	}
}

// TestStatusLeavesTheTurnItsTools (#1970): a turn that is to end with a status is
// asked for it in its message and never held to its schema, which some providers
// enforce so that the model can call no tool. One that ends without its status
// is followed by a turn that is asked for that alone, on the same thread, and
// only that one is held to the schema. An unstructured turn is asked for none.
func TestStatusLeavesTheTurnItsTools(t *testing.T) {
	for name, confine := range map[string]func(*fixture, *extension.RunRequest){"host": func(*fixture, *extension.RunRequest) {}, "sandbox": confined["sandbox"], "container": confined["container"]} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, c := range []struct {
				name                string
				structured, forgets bool
				turns               int
			}{{"gives its status", true, false, 1}, {"forgets its status", true, true, 2}, {"unstructured", false, true, 1}} {
				f := newFixture(t)
				home := filepath.Join(f.fake, "home")
				if err := os.MkdirAll(home, 0o700); err != nil {
					t.Fatal(err)
				}
				env := map[string]string{"CODEX_HOME": home}
				if c.forgets {
					env["FAKE_FORGETS"] = "1"
				}
				r := request("work-tools", "exec-tools", f.config(map[string]any{"structured": c.structured}, env), domain.Event{ID: "ev-1", Type: "fixture.asked"})
				confine(f, &r)
				res := run(t, f.executor(), r)
				d := data(t, res)
				if d.ToolCalls != 1 || d.Turns != c.turns || *res.Usage.InputTokens != uint64(10*c.turns) || !slices.Equal(res.ConsumedInputs, []domain.ID{"ev-1"}) {
					t.Errorf("%s: %+v, usage %+v, inputs %v, want one tool call in %d turns", c.name, d, res.Usage, res.ConsumedInputs, c.turns)
				}
				if c.structured && (res.Outcome.Kind != domain.OutcomeHandoff || d.Status != "review") || !c.structured && res.Outcome.Kind != domain.OutcomeCompleted {
					t.Errorf("%s: settled as %+v", c.name, res.Outcome)
				}
				first, in := f.read("call-1"), f.read("stdin-1")
				if strings.Contains(first, "--output-schema") || strings.Contains(in, "## How to end this turn") != c.structured || strings.Contains(in, `"enum":["building",`) != c.structured {
					t.Errorf("%s: the turn ran as\n%s\non\n%s", c.name, first, in)
				}
				if c.turns == 1 {
					continue
				}
				second, in := f.read("call-2"), f.read("stdin-2")
				if !strings.HasPrefix(second, "exec\nresume\n") || !strings.HasSuffix(second, "\nthread-1\n-\n") || !strings.Contains(second, "--output-schema\n") || !strings.HasPrefix(in, "## Your status is missing\n") || !strings.Contains(in, `"enum":["building",`) {
					t.Errorf("%s: the status was asked for as\n%s\non\n%s", c.name, second, in)
				}
			}
		})
	}
}

// TestToolbeltOverMCP: with a toolbelt, codex's config names `os mcp`
// with the endpoint and token file, and the token reaches neither codex's
// arguments nor its environment.
func TestToolbeltOverMCP(t *testing.T) {
	f := newFixture(t)
	r := request("work-t", "exec-t", f.config(map[string]any{"secret_env": map[string]string{"openai": "OPENAI_API_KEY"}}, nil))
	r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken, r.Context.ToolbeltDir = "unix:///tmp/toolbelt.sock", "secret-token", "/opt/oc"
	r.Context.Secrets = map[string]string{"openai": "sk-test"}
	run(t, f.executor(), r)
	args, env := f.read("call-1"), f.read("env-1")
	for _, want := range []string{`mcp_servers.open-conduit.command="/opt/oc/os"`, `mcp_servers.open-conduit.args=["mcp"]`, `OS_ENDPOINT="unix:///tmp/toolbelt.sock"`, `OS_TOKEN_FILE="`, `mcp_servers.open-conduit.tool_timeout_sec=900`} {
		if !strings.Contains(args, want) {
			t.Fatalf("args lack %q:\n%s", want, args)
		}
	}
	if strings.Contains(args+env, "secret-token") || strings.Contains(env, "leak") || strings.Contains(env, "OS_ENDPOINT") {
		t.Fatalf("credential leaked:\n%s\n%s", args, env)
	}
	if !strings.Contains(env, "OPENAI_API_KEY=sk-test") || !strings.Contains(env, "OS_WORK_ID=work-t") {
		t.Fatalf("environment:\n%s", env)
	}
}

// TestHostEnv: the binding's pass_env (ExecutionContext.HostEnv) reaches
// codex, over the executor's own sanitized process, but never sets an OS_*
// variable; an executor-config pass_env is valid but warned about.
func TestHostEnv(t *testing.T) {
	f := newFixture(t)
	r := request("work-h", "exec-h", f.config(nil, nil))
	r.Context.HostEnv = map[string]string{"HTTPS_PROXY": "http://proxy:3128", "CODEX_HOME": "/srv/codex", "HOME": "/home/daemon", "OS_WORK_ID": "forged"}
	run(t, f.executor(), r)
	env := f.read("env-1")
	for _, want := range []string{"HTTPS_PROXY=http://proxy:3128", "CODEX_HOME=/srv/codex", "HOME=/home/daemon", "OS_WORK_ID=work-h"} {
		if !strings.Contains(env, want) {
			t.Fatalf("environment lacks %q:\n%s", want, env)
		}
	}
	if strings.Contains(env, "forged") {
		t.Fatalf("HostEnv set an OS_* variable:\n%s", env)
	}
	if w := codex.ConfigWarnings([]byte(`{"pass_env":["HTTPS_PROXY"]}`)); len(w) != 1 || !strings.Contains(w[0], "binding's pass_env") {
		t.Fatalf("pass_env warning: %v", w)
	}
	if w := codex.ConfigWarnings([]byte(`{}`)); len(w) != 0 {
		t.Fatalf("warned without pass_env: %v", w)
	}
}

func TestFailuresAndLimits(t *testing.T) {
	f := newFixture(t)
	e := f.executor()
	res := run(t, e, request("work-f", "exec-f", f.config(nil, map[string]string{"FAKE_FAIL": "model refused"})))
	if res.Outcome.Kind != domain.OutcomeFailed || res.Outcome.Summary != "model refused" || res.RetryHint != nil || data(t, res).Log == "" {
		t.Fatalf("failure: %+v %+v", res.Outcome, res.RetryHint)
	}
	res = run(t, e, request("work-l", "exec-l", f.config(nil, map[string]string{"FAKE_FAIL": "You've hit your usage limit"})))
	if res.Outcome.Kind != domain.OutcomeFailed || res.RetryHint == nil || !data(t, res).Limited {
		t.Fatalf("limit: %+v %+v", res.Outcome, res.RetryHint)
	}
	res = run(t, e, request("work-m", "exec-m", f.config(map[string]any{"binary": filepath.Join(f.fake, "missing")}, nil)))
	if res.Outcome.Kind != domain.OutcomeFailed || data(t, res).Reason != "start_failed" {
		t.Fatalf("missing binary: %+v", res.Outcome)
	}
	res = run(t, e, request("work-s", "exec-s", f.config(map[string]any{"structured": true}, map[string]string{"FAKE_STATE": "bogus"})))
	if res.Outcome.Kind != domain.OutcomeFailed || data(t, res).Reason != "no_status" {
		t.Fatalf("no status: %+v", res.Outcome)
	}
	routed := request("work-u", "exec-u", f.config(map[string]any{"structured": false}, nil))
	routed.Work.Route = "issues"
	res = run(t, e, routed)
	if res.Outcome.Kind != domain.OutcomeCompleted || res.Outcome.Summary != "done" || res.Outcome.Data.Schema != codex.ResultSchema {
		t.Fatalf("unstructured: %+v", res.Outcome)
	}
}

// TestInterruptAndAdoption: a second executor instance adopts a running
// segment without launching again, and an interrupt fails the turn.
func TestInterruptAndAdoption(t *testing.T) {
	f := newFixture(t)
	barrier := filepath.Join(f.fake, "never")
	r := request("work-a", "exec-a", f.config(nil, map[string]string{"FAKE_BARRIER": barrier}))
	var state domain.Payload
	r.PersistRecovery = func(p domain.Payload) error { state = p; return nil }
	if _, err := f.executor().Run(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if err := waitFile(filepath.Join(f.fake, "started-1")); err != nil {
		t.Fatal(err)
	}
	e2 := f.executor()
	r.Execution.Lease.Epoch = 2
	h, err := e2.Recover(context.Background(), r, state)
	if err != nil {
		t.Fatal(err)
	}
	if err := e2.Interrupt(context.Background(), "exec-a"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := h.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Kind != domain.OutcomeFailed || data(t, res).Reason != "interrupted" {
		t.Fatalf("interrupted: %+v", res.Outcome)
	}
	if _, err := os.Stat(filepath.Join(f.fake, "call-2")); err == nil {
		t.Fatal("adoption launched codex again")
	}
	r.Execution.Lease.Epoch = 1
	if _, err := f.executor().Recover(context.Background(), r, state); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("lower epoch recovered: %v", err)
	}
}

func TestConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		config string
		ok     bool
	}{
		{`{}`, true},
		{`{"playbook":"work-issue","plugin_dir":"/p","sandbox":"workspace-write","extra_args":["--search"]}`, true},
		{`{"sandbox":"anything"}`, false},
		{`{"playbook":"Work Issue"}`, false},
		{`{"extra_args":["--json"]}`, false},
		{`{"extra_args":["-c","mcp_servers.open-conduit.command=\"x\""]}`, false},
		{`{"extra_args":["-c","mcp_servers.\"open-conduit\".command=\"x\""]}`, false},
		{`{"extra_args":["-c","mcp_servers.other.command=\"x\""]}`, true},
		{`{"extra_args":["-c","approval_policy=\"on-request\""]}`, false},
		{`{"extra_args":["--config","sandbox_mode=\"danger-full-access\""]}`, false},
		{`{"extra_args":["--config=approval_policy=\"untrusted\""]}`, false},
		{`{"extra_args":["-csandbox_mode=\"read-only\""]}`, false},
		{`{"extra_args":["-c","model=\"o3\""]}`, false},
		{`{"extra_args":["-c"]}`, false},
		{`{"extra_args":["-c","model_reasoning_effort=\"high\""]}`, true},
		{`{"extra_args":["--full-auto"]}`, false},
		{`{"extra_args":["--dangerously-bypass-approvals-and-sandbox"]}`, false},
		{`{"extra_args":["--yolo"]}`, false},
		{`{"env":{"OS_TOKEN":"x"}}`, false},
		{`{"dir":"relative"}`, false},
		{`{"unknown":1}`, false},
	} {
		err := codex.ValidateConfig(json.RawMessage(tc.config), nil)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.config, err)
		}
	}
	if codex.ResourceMode(json.RawMessage(`{}`)) != "work" || codex.ResourceMode(json.RawMessage(`{"workspace_mode":"clone"}`)) != "clone" {
		t.Fatal("resource mode")
	}
}

// memoryArtifacts is a minimal public-contract artifact store.
type memoryArtifacts struct {
	mu   sync.Mutex
	n    int
	data map[string][]byte
}
type memoryWriter struct {
	s     *memoryArtifacts
	media string
	buf   bytes.Buffer
}

func (w *memoryWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *memoryWriter) Close() error                { return nil }
func (w *memoryWriter) Commit(context.Context) (storage.ArtifactRef, error) {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	w.s.n++
	id := fmt.Sprintf("artifact-%d", w.s.n)
	w.s.data[id] = append([]byte(nil), w.buf.Bytes()...)
	return storage.ArtifactRef{ID: id, Size: int64(w.buf.Len()), MediaType: w.media}, nil
}
func (s *memoryArtifacts) Create(_ context.Context, media string) (storage.ArtifactWriter, error) {
	return &memoryWriter{s: s, media: media}, nil
}
func (s *memoryArtifacts) Open(_ context.Context, ref storage.ArtifactRef) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.data[ref.ID]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}
func (s *memoryArtifacts) Delete(context.Context, storage.ArtifactRef) error { return nil }
