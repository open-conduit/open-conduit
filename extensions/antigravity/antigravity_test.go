package antigravity_test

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
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/conformance"
	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/antigravity"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
	"github.com/open-conduit/open-conduit/storage"
)

// osDir holds an `os`, the toolbelt's client, that does nothing: the driver
// looks for one before it starts a turn. agyBin is fakeAgy. Both are written
// before any test starts a process, which could otherwise hold one open for
// writing as another runs it.
var osDir, agyBin string

func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "oc-agy-bin-")
	if err != nil {
		panic(err)
	}
	osDir, agyBin = filepath.Join(root, "toolbelt"), filepath.Join(root, "agy")
	err = errors.Join(os.Mkdir(osDir, 0o755), os.WriteFile(filepath.Join(osDir, "os"), []byte("#!/bin/sh\n"), 0o755), os.WriteFile(agyBin, []byte(fakeAgy), 0o755))
	if err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(root)
	os.Exit(code)
}

// fakeAgy plays the Antigravity CLI's headless mode as 1.6.4 was seen to
// behave. `login --status` says it is signed in, or with FAKE_SIGNED_OUT that it
// isn't. Any other launch records its arguments, stdin and environment as
// call-N, stdin-N and env-N and is a turn: on the conversation --conversation
// names, or else on a new one, the conversation file's (conversation-1 by
// default). A new one waits for FAKE_BARRIER when it is set (or for its folder's
// removal, when a test ended without making it).
//
// It says it has started, saves the message in the conversation and says that
// too, makes a tool call, and ends with "done" and, when it was given a schema,
// the state FAKE_STATE (default review) with the handoff "note N" and, when the
// schema asks for one, FAKE_RESULT as the result. The tidy
// file, when there is one, is run before that, the run directory in $RUN and the
// turn in $n. FAKE_DENIED is an action the turn ends at because nobody
// approved it, and FAKE_FAIL an error the model's API answers it with.
// FAKE_DIES "early", "started" or "saved" ends it before it has started, once
// it has, or once its message is saved too; FAKE_RESUMED_DIES does for a resumed
// one. The says file, when there is one, is run once its message is saved.
//
// Each turn uses FAKE_USAGE ("input cached output", 10 4 3 by default) and
// reports the conversation's running total, as the CLI does, kept in
// total-CONVERSATION; the context file, when there is one, is what its last
// model call read instead. A conversation is a file beneath HOME, and the
// fake refuses to resume one that isn't there or is empty; with the HOME the
// tests give it by default there are none, and it resumes any.
const fakeAgy = `#!/bin/sh
d="$FAKE_DIR"
for a in "$@"; do
  [ "$a" = login ] || continue
  [ -n "$FAKE_SIGNED_OUT" ] || { echo "Signed in via Gemini API key (GEMINI_API_KEY)."; exit 0; }
  echo "Error: not signed in; run 'agy login' to sign in" >&2; exit 1
done
n=1; while [ -e "$d/call-$n" ]; do n=$((n+1)); done
printf '%s\n' "$@" > "$d/call-$n"
cat > "$d/stdin-$n"
env > "$d/env-$n"
resume=0; structured=0; result=; RUN=; prev=
conv=$(cat "$d/conversation" 2>/dev/null || echo conversation-1)
for a in "$@"; do
  case $prev in
    --conversation) resume=1; conv=$a ;;
    --json-schema) structured=1; case $a in *'"result":'*) result=',"result":"'$FAKE_RESULT'"' ;; esac ;;
    --add-dir) RUN=${a%/toolbelt} ;;
  esac
  prev=$a
done
dies=$FAKE_DIES; [ $resume = 0 ] || dies=${FAKE_RESUMED_DIES:-$dies}
[ "$dies" != early ] || { echo "could not start" >&2; exit 1; }
step() { printf '{"event":"step_update","step_update":{"conversation_id":"%s",%s}}\n' "$conv" "$1"; }
db=
if [ "$HOME" != /nonexistent ]; then
  db="$HOME/.gemini/antigravity-cli/conversations/$conv.db"
  if [ $resume = 1 ] && [ ! -s "$db" ]; then
    echo "error: conversation \"$conv\" not found" >&2
    printf '{"event":"result","result":{"conversation_id":"%s","status":"ERROR","error":"conversation \\"%s\\" not found","usage":{"input_tokens":0,"output_tokens":0,"cache_read_tokens":0}}}\n' "$conv" "$conv"
    exit 1
  fi
  mkdir -p "$(dirname "$db")"
fi
printf '{"event":"init","conversation_id":"%s","init":{"cwd":"/","tools":["view_file"]}}\n' "$conv"
[ "$dies" != started ] || { echo "stream closed" >&2; exit 1; }
[ -z "$db" ] || cat "$d/stdin-$n" >> "$db"
step '"step_index":'"$n"0',"state":"DONE","step_type":"user_input"'
[ "$dies" != saved ] || { echo "stream closed" >&2; exit 1; }
: > "$d/started-$n"
[ ! -e "$d/says" ] || . "$d/says"
if [ $resume = 0 ] && [ -n "$FAKE_BARRIER" ]; then
  while [ ! -e "$FAKE_BARRIER" ]; do [ -d "$d" ] || exit 1; sleep 0.02; done
fi
if [ -n "$FAKE_FAIL" ]; then
  printf '{"event":"result","result":{"conversation_id":"%s","status":"ERROR","error":"%s","usage":{"input_tokens":0,"output_tokens":0,"cache_read_tokens":0}}}\n' "$conv" "$FAKE_FAIL"
  echo "AGY_ERROR: {}" >&2
  exit 3
fi
step '"step_index":'"$n"1',"state":"ACTIVE","step_type":"tool","tool_name":"view_file","tool_info":{"name":"view_file","parameters":{}}'
step '"step_index":'"$n"1',"state":"DONE","step_type":"tool","tool_name":"view_file","tool_info":{"name":"view_file","parameters":{}}'
[ ! -e "$d/tidy" ] || . "$d/tidy"
[ $resume = 1 ] || rm -f "$d/total-$conv"
read -r in cached out 2>/dev/null < "$d/total-$conv" || { in=0; cached=0; out=0; }
set -- ${FAKE_USAGE:-10 4 3}
in=$((in+$1)); cached=$((cached+$2)); out=$((out+$3))
echo "$in $cached $out" > "$d/total-$conv"
last="\"input_tokens\":$(($1-$2)),\"output_tokens\":$3,\"cache_read_tokens\":$2"
[ ! -e "$d/context" ] || last="\"input_tokens\":$(cat "$d/context"),\"output_tokens\":0,\"cache_read_tokens\":0"
step '"step_index":'"$n"2',"state":"DONE","step_type":"agent_response","text_delta":"done","usage":{'"$last"'}'
extra=
[ $structured = 0 ] || extra=',"structured_output":{"state":"'"${FAKE_STATE:-review}"'","summary":"turn '$n'","handoff":"note '$n'","report":""'"$result"'}'
[ -z "$FAKE_DENIED" ] || extra=',"denied_actions":[{"action":"'"$FAKE_DENIED"'","display_name":"Run it"}]'
printf '{"event":"result","result":{"conversation_id":"%s","status":"SUCCESS","response":"done"%s,"usage":{"input_tokens":%s,"output_tokens":%s,"cache_read_tokens":%s}}}\n' "$conv" "$extra" $((in-cached)) $out $cached
`

// resumes is the conversation a recorded launch resumed, "" for a new one.
// The driver names it last.
func resumes(call string) string {
	_, id, _ := strings.Cut(call, "\n--conversation\n")
	return strings.TrimSuffix(id, "\n")
}

// conversationsIn makes the CLI's folder of conversations beneath home.
func conversationsIn(t *testing.T, home string) string {
	t.Helper()
	dir := filepath.Join(home, ".gemini", "antigravity-cli", "conversations")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

type fixture struct {
	t     *testing.T
	state string
	fake  string
	art   *memoryArtifacts
	// store is the shared store, which outlives a state directory.
	store storage.Store
	// clock, when set, is the executor's wall clock.
	clock *time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root, err := os.MkdirTemp("", "oc-agy-")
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
	return f
}

func (f *fixture) executor() *antigravity.Executor {
	f.t.Helper()
	return f.executorWith(func(*antigravity.Options) {})
}

// executorWith is executor with the options changed by set.
func (f *fixture) executorWith(set func(*antigravity.Options)) *antigravity.Executor {
	f.t.Helper()
	var now func() time.Time
	if f.clock != nil {
		now = func() time.Time { return *f.clock }
	}
	o := antigravity.Options{StateDir: f.state, Store: f.store, Artifacts: f.art, Now: now,
		PollInterval: 20 * time.Millisecond, Grace: 200 * time.Millisecond,
		Environ: func() []string {
			return []string{"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "GEMINI_API_KEY=leak", "OS_TOKEN=leak"}
		}}
	set(&o)
	e, err := antigravity.New(o)
	if err != nil {
		f.t.Fatal(err)
	}
	return e
}

// config is a binding config running the fake, with env added.
func (f *fixture) config(extra map[string]any, env map[string]string) domain.Payload {
	vars := map[string]string{"FAKE_DIR": f.fake}
	for k, v := range env {
		vars[k] = v
	}
	c := map[string]any{"binary": agyBin, "env": vars}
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

func (f *fixture) read(name string) string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.fake, name))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

// set writes one of the fake's files.
func (f *fixture) set(name, value string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.fake, name), []byte(value), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func run(t *testing.T, e *antigravity.Executor, r extension.RunRequest) extension.Result {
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

// TestLargeConversationHandsOff: a conversation whose last turn ended with
// more than handoff_tokens of context (what its last model call read and wrote)
// is left for a new one started from the turn's handoff note; a smaller one
// resumes, and handoff_tokens 0 always resumes.
func TestLargeConversationHandsOff(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	e := f.executor()
	extra := map[string]any{}
	type handedOff struct {
		Context       int64  `json:"context_tokens"`
		HandoffReason string `json:"handoff_reason"`
	}
	turn := func(n int) handedOff {
		t.Helper()
		res := run(t, e, request("work-h", "exec-h-"+strconv.Itoa(n), f.config(extra, nil)))
		var x handedOff
		if err := json.Unmarshal(res.Outcome.Data.Data, &x); err != nil {
			t.Fatal(err)
		}
		return x
	}

	f.set("context", "150000")
	if x := turn(1); x.Context != 150000 {
		t.Fatalf("context %+v", x)
	}
	f.set("context", "250000")
	turn(2)
	if call := f.read("call-2"); resumes(call) != "conversation-1" {
		t.Fatalf("a small conversation didn't resume:\n%s", call)
	}
	// Over the default 200000: a new one from the note.
	f.set("conversation", "conversation-2")
	f.set("context", "1000")
	if x := turn(3); x.HandoffReason != "size" {
		t.Fatalf("handoff reason %+v", x)
	}
	if call := f.read("call-3"); resumes(call) != "" {
		t.Fatalf("a large conversation was resumed:\n%s", call)
	}
	if in := f.read("stdin-3"); !strings.Contains(in, "42 handoff\n\n## Handoff from your last session\n\nnote 2\n\n## Since your last turn") {
		t.Fatalf("handoff prompt:\n%s", in)
	}
	// The new conversation is the one resumed next.
	turn(4)
	if call := f.read("call-4"); resumes(call) != "conversation-2" {
		t.Fatalf("the new conversation wasn't resumed:\n%s", call)
	}
	extra["handoff_tokens"] = 0
	f.set("context", "900000")
	turn(5)
	turn(6)
	if call := f.read("call-6"); resumes(call) != "conversation-2" {
		t.Fatalf("handoff_tokens 0 ignored:\n%s", call)
	}
}

// TestColdConversationHandsOff: a conversation whose last turn ended more than
// handoff_minutes ago (55 by default) is left for a new one from the note,
// as Claude Code's cold session is; cold_turns: resume resumes it.
func TestColdConversationHandsOff(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	clock := time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)
	f.clock = &clock
	e := f.executor()
	extra := map[string]any{}
	turn := func(n int) string {
		t.Helper()
		return handoffReason(t, run(t, e, request("work-cold", "exec-cold-"+strconv.Itoa(n), f.config(extra, nil))).Outcome.Data.Data)
	}

	turn(1)
	clock = clock.Add(30 * time.Minute)
	if turn(2) != "" || resumes(f.read("call-2")) != "conversation-1" {
		t.Fatalf("a warm conversation didn't resume:\n%s", f.read("call-2"))
	}
	clock = clock.Add(2 * time.Hour)
	f.set("conversation", "conversation-2")
	if r := turn(3); r != "cold" || resumes(f.read("call-3")) != "" {
		t.Fatalf("a cold conversation wasn't handed off (%q):\n%s", r, f.read("call-3"))
	}
	if in := f.read("stdin-3"); !strings.Contains(in, "42 handoff\n\n## Handoff from your last session\n\nnote 2") {
		t.Fatalf("handoff prompt:\n%s", in)
	}
	extra["cold_turns"] = "resume"
	clock = clock.Add(2 * time.Hour)
	if turn(4) != "" || resumes(f.read("call-4")) != "conversation-2" {
		t.Fatalf("cold_turns: resume didn't resume:\n%s", f.read("call-4"))
	}
}

func TestExecutorConformance(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	conformance.RunExecutor(t, func() extension.Executor { return f.executor() }, request("work-c", "exec-c", f.config(nil, nil)))
}

// TestUsageConformance: the shared usage case, each turn from an executor
// on a state directory of its own, as after a move to another host.
func TestUsageConformance(t *testing.T) {
	t.Parallel()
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

// TestConversationUsageIsEachTurnsOwn: the CLI reports a conversation's running
// total, whichever process ran the turns before, and each turn is charged what
// it added to it: three equal turns on one conversation, the last after a
// restart, add up to its total. A total that went down starts again.
func TestConversationUsageIsEachTurnsOwn(t *testing.T) {
	t.Parallel()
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
	if in != 3000 || out != 30 || strings.TrimSpace(f.read("total-conversation-1")) != "3000 0 30" {
		t.Fatalf("recorded %d and %d for a conversation of %s", in, out, f.read("total-conversation-1"))
	}
	if call := f.read("call-3"); resumes(call) != "conversation-1" {
		t.Fatalf("the third turn didn't resume the conversation:\n%s", call)
	}
	f.set("total-conversation-1", "5 0 1\n")
	turn("exec-u-4", 1005, 11)
	turn("exec-u-5", 1000, 10)
}

// TestProviderRefusals: what the CLI says when the model's API refuses a turn.
// A brief limit is retried on the runtime's delays, a used-up plan waits, a
// provider that didn't answer is an outage, and what only a person can fix says
// so and spends no retries.
func TestProviderRefusals(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	e := f.executor()
	// As 1.6.4 words an answer with an HTTP status.
	status := func(code int, message, name string) string {
		return fmt.Sprintf("agent executor error: generating and executing: Error %d, Message: %s, Status: %s, Details: []", code, message, name)
	}
	for i, c := range []struct {
		name, says, reason string
		hint, permanent    bool
	}{
		{"brief rate limit", status(429, "Resource has been exhausted", "RESOURCE_EXHAUSTED"), "rate_limit", false, false},
		{"bad key", status(400, "API key not valid. Please pass a valid API key.", "INVALID_ARGUMENT"), "auth", false, true},
		{"refused key", status(401, "Request had invalid authentication credentials: key=AIzaSyabcd1234abcd1234abcd1234abcd1234", "UNAUTHENTICATED"), "auth", false, true},
		{"sign-in that ran out", "authentication failed or timed out", "auth", false, true},
		{"used-up plan", "You have exhausted your capacity on this model. Your quota will reset after 3h12m.", "usage_limit", true, false},
		{"overloaded", status(503, "The model is overloaded", "UNAVAILABLE"), "provider_unavailable", false, false},
		{"server error", status(500, "An internal error has occurred", "INTERNAL"), "provider_unavailable", false, false},
		{"no connection, or one cut off", awayText, "provider_unavailable", false, false},
		{"timed out", "The request timed out waiting for a response from the server. Please try again.", "provider_unavailable", false, false},
		{"no such model", status(404, "The model does not exist", "NOT_FOUND"), "error", false, false},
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
				t.Fatalf("%+v %+v, hint %v, permanent %v", res.Outcome, d, res.RetryHint, res.Permanent)
			}
			if limited := c.reason == "usage_limit"; (res.Limit != nil) != limited || data(t, res).Limited != limited {
				t.Fatalf("limit %+v, limited %v", res.Limit, data(t, res).Limited)
			}
			if (res.Outage != nil) != (c.reason == "provider_unavailable") || res.Outage != nil && res.Outage.Service != "Google" {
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

// TestSignedOut: a CLI that isn't signed in starts no turn, which would wait a
// minute for a browser. The run fails with what to do and isn't tried again,
// and the message is still the next run's, once someone has signed in.
func TestSignedOut(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	e := f.executor()
	asked := domain.Event{ID: "asked", Type: "github.comment.human", Data: domain.Payload{Data: json.RawMessage(`{"author":"alice","body":"please fix"}`)}}
	res := run(t, e, request("work-o", "exec-o1", f.config(nil, map[string]string{"FAKE_SIGNED_OUT": "1"}), asked))
	var d struct{ Reason, Detail, Remedy string }
	if err := json.Unmarshal(res.Outcome.Data.Data, &d); err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Kind != domain.OutcomeFailed || d.Reason != "auth" || !res.Permanent || res.Outcome.Summary != "The Antigravity CLI isn't signed in" ||
		!strings.Contains(d.Remedy, "agy login") || !strings.Contains(d.Remedy, "GEMINI_API_KEY") || !strings.Contains(d.Detail, "not signed in") {
		t.Fatalf("signed out: %+v %+v, permanent %v", res.Outcome, d, res.Permanent)
	}
	if len(res.ConsumedInputs) != 0 || res.Usage.InputTokens != nil {
		t.Fatalf("a run that never started took in %v and used %+v", res.ConsumedInputs, res.Usage)
	}
	if _, err := os.Stat(filepath.Join(f.fake, "call-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a turn was started")
	}
	if res = run(t, e, request("work-o", "exec-o2", f.config(nil, nil), asked)); res.Outcome.Kind != domain.OutcomeHandoff || !strings.Contains(f.read("stdin-1"), "please fix") {
		t.Fatalf("once signed in: %+v\n%s", res.Outcome, f.read("stdin-1"))
	}
}

// TestDeniedAction: nobody is there to approve an action the permission mode
// asks about, so the CLI ends the turn at it and calls that a success. The run
// fails instead, naming the action and what allows it.
func TestDeniedAction(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, structured := range []bool{true, false} {
		cfg := f.config(map[string]any{"permission_mode": "accept-edits", "structured": structured}, map[string]string{"FAKE_DENIED": "command"})
		id := strconv.FormatBool(structured)
		res := run(t, f.executor(), request("work-d-"+id, "exec-d-"+id, cfg))
		if res.Outcome.Kind != domain.OutcomeFailed || data(t, res).Reason != "action_refused" || !strings.Contains(res.Outcome.Summary, "(command)") || !strings.Contains(res.Outcome.Summary, "allow") {
			t.Fatalf("structured %v: %+v", structured, res.Outcome)
		}
	}
}

// TestPermissions: what the binding lets the agent do reaches the CLI: every
// action by default, or a mode with its allow rules and the toolbelt's.
func TestPermissions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	toolbelt := func(r extension.RunRequest) extension.RunRequest {
		r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken, r.Context.ToolbeltDir = "unix:///tmp/toolbelt.sock", "tok-1", osDir
		return r
	}
	run(t, f.executor(), toolbelt(request("work-p", "exec-p1", f.config(nil, nil))))
	if call := f.read("call-1"); !strings.Contains(call, "\n--dangerously-skip-permissions\n") || strings.Contains(call, "--mode") || !strings.HasPrefix(call, "--settings\n{}\n") {
		t.Fatalf("by default:\n%s", call)
	}
	run(t, f.executor(), toolbelt(request("work-p", "exec-p2", f.config(map[string]any{"permission_mode": "accept-edits", "allow": []string{"command(git)"}}, nil))))
	if call := f.read("call-2"); strings.Contains(call, "--dangerously-skip-permissions") || !strings.Contains(call, "\n--mode\naccept-edits\n") ||
		!strings.HasPrefix(call, `--settings`+"\n"+`{"permissions":{"allow":["command(git)","mcp(open-conduit/*)"]}}`+"\n") {
		t.Fatalf("with a mode:\n%s", call)
	}
}

// TestStateSweeperConformance: a run directory of an execution the host
// doesn't know is released, and a known one is kept.
func TestStateSweeperConformance(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	conformance.RunStateSweeper(t, func() conformance.StateSweepFixture {
		return conformance.StateSweepFixture{Executor: f.executor(), Known: request("work-sk", "exec-sk", f.config(nil, nil)), Unknown: request("work-su", "exec-su", f.config(nil, nil))}
	})
}

// TestInjectConformance: an Event injected while the first turn runs is taken
// in by a follow-up turn on the same conversation, in the same segment, and
// proved consumed.
func TestInjectConformance(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	barrier := filepath.Join(f.fake, "go")
	conformance.RunInjectExecutor(t, func() conformance.InjectFixture {
		return conformance.InjectFixture{Executor: f.executor(), Request: request("work-i", "exec-i", f.config(nil, map[string]string{"FAKE_BARRIER": barrier})),
			Ready:  func() error { return waitFile(filepath.Join(f.fake, "started-1")) },
			Finish: func() error { return os.WriteFile(barrier, nil, 0o600) }}
	})
	if follow := f.read("call-2"); resumes(follow) != "conversation-1" {
		t.Fatalf("follow-up turn:\n%s", follow)
	}
	if in := f.read("stdin-2"); !strings.Contains(in, "## Arrived during this turn") || !strings.Contains(in, "also this") {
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
	f.set("says", `step '"step_index":5,"state":"DONE","step_type":"agent_response","text_delta":"Looking."'
step '"step_index":6,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"parameters":{"CommandLine":"make"}}'
: > "$d/said"
`)
	e := f.executor()
	if _, err := e.Live(context.Background(), "exec-l", 0); !errors.Is(err, extension.ErrNotLive) {
		t.Fatalf("live before launch: %v", err)
	}
	handle, err := e.Run(context.Background(), request("work-l", "exec-l", f.config(nil, map[string]string{"FAKE_BARRIER": barrier})))
	if err != nil {
		t.Fatal(err)
	}
	if err := waitFile(filepath.Join(f.fake, "said")); err != nil {
		t.Fatal(err)
	}
	// What the CLI writes passes through the driver before it is the host's.
	const said = "session started\nassistant: Looking.\n  tool run_command {\"CommandLine\":\"make\"}\n"
	var out []extension.LiveOutput
	for range 1000 {
		if out, err = e.Live(context.Background(), "exec-l", 0); err != nil {
			t.Fatal(err)
		}
		if len(out) == 4 && string(out[0].Content) == said {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var shape []string
	for _, o := range out {
		shape = append(shape, o.Name+" "+o.MediaType)
		if o.Size != int64(len(o.Content)) {
			t.Errorf("%s: %d bytes of %d", o.Name, len(o.Content), o.Size)
		}
	}
	if want := []string{"activity " + modelprovider.ActivityMediaType, "transcript " + antigravity.TranscriptMediaType, "conversation " + extension.ConversationMediaType, "stderr " + antigravity.LogMediaType}; !slices.Equal(shape, want) {
		t.Fatalf("live outputs %q, want %q", shape, want)
	}
	if string(out[0].Content) != said || !strings.Contains(string(out[1].Content), `"event":"init"`) || !strings.Contains(string(out[2].Content), `"text":"Looking."`) {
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
	if log := string(f.art.data[d.Activity]); !strings.HasPrefix(log, said) || !strings.HasSuffix(log, "assistant: done\nturn ended (success)\n") {
		t.Fatalf("the kept log:\n%s", log)
	}
	if raw := string(f.art.data[d.Transcript]); !strings.HasPrefix(raw, `{"event":"init"`) || !strings.Contains(raw, `"event":"result"`) {
		t.Fatalf("the kept transcript:\n%s", raw)
	}
	if _, err := e.Live(context.Background(), "exec-l", 0); !errors.Is(err, extension.ErrNotLive) {
		t.Fatalf("live after the turn: %v", err)
	}
}

// TestTurnsOnTheWorksConversation: a Work's first turn starts a conversation
// on the playbook, its status hands the Work back with core.turn.v1 data, and
// the next turn resumes that conversation on the events since.
func TestTurnsOnTheWorksConversation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	plugin := filepath.Join(f.fake, "plugin")
	if err := os.MkdirAll(filepath.Join(plugin, "skills", "work-issue"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugin, "skills", "work-issue", "SKILL.md"), []byte("---\nname: work-issue\n---\n# Work an issue\n\nDo the work."), 0o600); err != nil {
		t.Fatal(err)
	}
	e := f.executor()
	cfg := f.config(map[string]any{"playbook": "work-issue", "plugin_dir": plugin, "model": "gemini-test", "effort": "high", "asks": map[string]string{"review": "a sign-off"}}, nil)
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
	for _, want := range []string{"\n--model\ngemini-test\n", "\n--effort\nhigh\n", "\n--disable-slash-commands\n", "\n--output-format\nstream-json\n", "\n--json-schema\n"} {
		if !strings.Contains(first, want) {
			t.Fatalf("first launch lacks %q:\n%s", want, first)
		}
	}
	if resumes(first) != "" || strings.Contains(first, "--add-dir") {
		t.Fatalf("first launch resumed or had a toolbelt without one:\n%s", first)
	}
	in := f.read("stdin-1")
	if !strings.HasPrefix(in, "# Work an issue\n\nDo the work.\n\nARGUMENTS: 42\n\n## Already waiting\n\n### github.issue.comment by alex") || !strings.Contains(in, "please fix") {
		t.Fatalf("first message:\n%s", in)
	}

	res = run(t, e, request("work-1", "exec-2", cfg, domain.Event{ID: "ev-2", Type: "checks", Data: domain.Payload{Data: []byte(`{"state":"passed"}`)}}))
	if d := data(t, res); d.Kind != "events" || res.Outcome.Kind != domain.OutcomeHandoff {
		t.Fatalf("second turn: %+v %+v", res.Outcome, d)
	}
	if second := f.read("call-2"); resumes(second) != "conversation-1" {
		t.Fatalf("second launch:\n%s", second)
	}
	if in := f.read("stdin-2"); !strings.Contains(in, "ARGUMENTS: 42 events\n\n## Since your last turn") || !strings.Contains(in, "State: passed") {
		t.Fatalf("second message:\n%s", in)
	}

	// A finished status completes the Work. Without plugin_dir the playbook
	// comes from the host's directory.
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

// TestToolbeltOverMCP: with a toolbelt, the CLI is given a folder of the run's
// own whose MCP configuration names `os mcp` with the endpoint and token file,
// and the token reaches neither its arguments, its environment nor that file. A
// key makes the CLI use the Gemini API, whose settings otherwise stay the
// operator's.
func TestToolbeltOverMCP(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set("tidy", `cat "$RUN/toolbelt/.agents/mcp_config.json" > "$d/mcp"`+"\n")
	r := request("work-t", "exec-t", f.config(map[string]any{"secret_env": map[string]string{"gemini": "GEMINI_API_KEY"}}, nil))
	r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken, r.Context.ToolbeltDir = "unix:///tmp/toolbelt.sock", "secret-token", osDir
	r.Context.Secrets = map[string]string{"gemini": "key-test"}
	run(t, f.executor(), r)
	args, env, mcp := f.read("call-1"), f.read("env-1"), f.read("mcp")
	var got struct {
		Servers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
			Timeout int               `json:"timeoutSeconds"`
			Tools   map[string]struct{ Eager bool }
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(mcp), &got); err != nil {
		t.Fatalf("%v in %s", err, mcp)
	}
	s := got.Servers["open-conduit"]
	if len(got.Servers) != 1 || s.Command != filepath.Join(osDir, "os") || len(s.Args) != 1 || s.Args[0] != "mcp" || s.Env["OS_ENDPOINT"] != "unix:///tmp/toolbelt.sock" ||
		filepath.Base(s.Env["OS_TOKEN_FILE"]) != "token" || s.Timeout != int(extension.MaxToolCall.Seconds()) || !s.Tools["call"].Eager || !s.Tools["wait"].Eager {
		t.Fatalf("the toolbelt's server: %s", mcp)
	}
	if strings.Contains(args+env+mcp, "secret-token") || strings.Contains(args+env, "leak") || strings.Contains(env, "OS_ENDPOINT") {
		t.Fatalf("credential leaked:\n%s\n%s\n%s", args, env, mcp)
	}
	if !strings.Contains(env, "GEMINI_API_KEY=key-test") || !strings.Contains(env, "OS_WORK_ID=work-t") || !strings.HasPrefix(args, "--settings\n"+`{"modelProvider":"gemini"}`+"\n") {
		t.Fatalf("args and environment:\n%s\n%s", args, env)
	}
}

// TestMissingToolbeltClient: the CLI carries on without an MCP server it can't
// start and says nothing of it, so a run whose `os` isn't there is refused
// before a turn starts.
func TestMissingToolbeltClient(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := request("work-t", "exec-t", f.config(nil, nil))
	r.Context.ToolbeltEndpoint, r.Context.ToolbeltToken, r.Context.ToolbeltDir = "unix:///tmp/toolbelt.sock", "tok-1", filepath.Join(f.fake, "nowhere")
	res := run(t, f.executor(), r)
	if res.Outcome.Kind != domain.OutcomeFailed || data(t, res).Reason != "start_failed" || !strings.Contains(res.Outcome.Summary, "os command") {
		t.Fatalf("%+v", res.Outcome)
	}
	if _, err := os.Stat(filepath.Join(f.fake, "call-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a turn was started")
	}
}

// TestHostEnv: the binding's pass_env (ExecutionContext.HostEnv) reaches the
// CLI, over the executor's own sanitized process, but never sets an OS_*
// variable; an executor-config pass_env is valid but warned about.
func TestHostEnv(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	home := filepath.Join(f.fake, "daemon-home")
	r := request("work-h", "exec-h", f.config(nil, nil))
	r.Context.HostEnv = map[string]string{"HTTPS_PROXY": "http://proxy:3128", "GEMINI_API_KEY": "daemons", "HOME": home, "OS_WORK_ID": "forged"}
	run(t, f.executor(), r)
	env := f.read("env-1")
	for _, want := range []string{"HTTPS_PROXY=http://proxy:3128", "GEMINI_API_KEY=daemons", "HOME=" + home + "\n", "OS_WORK_ID=work-h"} {
		if !strings.Contains(env, want) {
			t.Fatalf("environment lacks %q:\n%s", want, env)
		}
	}
	if strings.Contains(env, "forged") {
		t.Fatalf("HostEnv set an OS_* variable:\n%s", env)
	}
	if w := antigravity.ConfigWarnings([]byte(`{"pass_env":["HTTPS_PROXY"]}`)); len(w) != 1 || !strings.Contains(w[0], "binding's pass_env") {
		t.Fatalf("pass_env warning: %v", w)
	}
	if w := antigravity.ConfigWarnings([]byte(`{}`)); len(w) != 0 {
		t.Fatalf("warned without pass_env: %v", w)
	}
}

func TestFailuresAndLimits(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	e := f.executor()
	res := run(t, e, request("work-f", "exec-f", f.config(nil, map[string]string{"FAKE_FAIL": "model refused"})))
	if res.Outcome.Kind != domain.OutcomeFailed || res.Outcome.Summary != "model refused" || res.RetryHint != nil || data(t, res).Log == "" {
		t.Fatalf("failure: %+v %+v", res.Outcome, res.RetryHint)
	}
	res = run(t, e, request("work-m", "exec-m", f.config(map[string]any{"binary": filepath.Join(f.fake, "missing")}, nil)))
	if res.Outcome.Kind != domain.OutcomeFailed || data(t, res).Reason != "start_failed" || !strings.Contains(res.Outcome.Summary, "is it installed?") {
		t.Fatalf("missing binary: %+v", res.Outcome)
	}
	res = run(t, e, request("work-s", "exec-s", f.config(map[string]any{"structured": true}, map[string]string{"FAKE_STATE": "bogus"})))
	if res.Outcome.Kind != domain.OutcomeFailed || data(t, res).Reason != "no_status" {
		t.Fatalf("no status: %+v", res.Outcome)
	}
	routed := request("work-u", "exec-u", f.config(map[string]any{"structured": false}, nil))
	routed.Work.Route = "issues"
	res = run(t, e, routed)
	if res.Outcome.Kind != domain.OutcomeCompleted || res.Outcome.Summary != "done" || res.Outcome.Data.Schema != antigravity.ResultSchema {
		t.Fatalf("unstructured: %+v", res.Outcome)
	}
}

// TestInterruptAndAdoption: a second executor instance adopts a running
// segment without launching again, and an interrupt fails the turn.
func TestInterruptAndAdoption(t *testing.T) {
	t.Parallel()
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
		t.Fatal("adoption launched the CLI again")
	}
	r.Execution.Lease.Epoch = 1
	if _, err := f.executor().Recover(context.Background(), r, state); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("lower epoch recovered: %v", err)
	}
}

// TestConfigValidation: a config the executor can't honour is refused, and one
// moved over from another coding agent's binding with a setting this CLI has no
// equal of is told which and what to do instead.
func TestConfigValidation(t *testing.T) {
	for config, says := range map[string]string{
		`{}`: "",
		`{"playbook":"work-issue","plugin_dir":"/p","extra_args":["--add-dir","/srv/docs"]}`: "",
		`{"permission_mode":"accept-edits","allow":["command(git)"]}`:                        "",
		`{"model":"gemini-4-neon-high","effort":"low"}`:                                      "",

		`{"deny":["command(git push)","command(regex:rm -r.*)","command(*)","mcp(linear/*)","read_file(/etc)","write_file(/srv/my files)","read_url(example.com)","execute_url(*)","download_url(*)"]}`: "",
		`{"permission_mode":"auto","allow":["command(git)"],"deny":["command(git push)"]}`:                                                                                                              "",

		`{"playbook":"Work Issue"}`:                        "playbook must be a skill name",
		`{"env":{"OS_TOKEN":"x"}}`:                         "env names must be valid",
		`{"dir":"relative"}`:                               "clean absolute paths",
		`{"unknown":1}`:                                    "unknown field",
		`{"permission_mode":"plan"}`:                       "permission_mode must be",
		`{"allow":["command(git)"]}`:                       "allow does nothing with permission_mode always-proceed",
		`{"extra_args":["--conversation"]}`:                "extra_args may not set",
		`{"extra_args":["--mode=auto"]}`:                   "extra_args may not set",
		`{"extra_args":["-p"]}`:                            "extra_args may not set",
		`{"extra_args":["-dangerously-skip-permissions"]}`: "extra_args may not set",
		`{"extra_args":["--settings","{}"]}`:               "extra_args may not set",
		`{"extra_args":["--remote-agent"]}`:                "extra_args may not set",

		`{"sandbox":"workspace-write"}`:    "own sandbox isn't supported",
		`{"extra_args":["--sandbox"]}`:     "own sandbox isn't supported",
		`{"provider":{"id":"router"}}`:     "provider isn't supported",
		`{"auto_compact_tokens":100000}`:   "auto_compact_tokens isn't supported",
		`{"usage":true}`:                   "usage isn't supported",
		`{"builtin_tools":["Read"]}`:       "builtin_tools isn't supported",
		`{"models":["gemini-4-neon-low"]}`: "models isn't supported",
		`{"reply":true}`:                   "reply isn't supported",
		`{"status_schema":"core.turn.v1"}`: "status_schema isn't supported",
	} {
		err := antigravity.ValidateConfig(json.RawMessage(config), nil)
		if says == "" && err != nil || says != "" && (err == nil || !strings.Contains(err.Error(), says)) {
			t.Errorf("%s: %v, want %q", config, err, says)
		}
		// Only its diagnostics are shown to a person, within the host's limits.
		if told := extension.ConfigDiagnostics(err); says != "" && (len(told) != 1 || !strings.Contains(told[0].Message, says)) {
			t.Errorf("%s: a person is told %+v, want %q", config, told, says)
		}
	}
	if err := antigravity.ValidateConfig(json.RawMessage(`{"secret_env":{"gemini":"GEMINI_API_KEY"}}`), nil); err == nil {
		t.Error("secret_env for a secret the binding doesn't select passed")
	}
	if antigravity.ResourceMode(json.RawMessage(`{}`)) != "work" || antigravity.ResourceMode(json.RawMessage(`{"workspace_mode":"clone"}`)) != "clone" {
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

// A turn cut off at its time limit is told so in the next turn's prompt
// (#564); another core Event is not.
func TestRenderTurnLimit(t *testing.T) {
	e := domain.Event{Type: "core.execution.timeout", Data: domain.Payload{Schema: "core.execution.timeout.v1", Data: []byte(`{"TimeoutSeconds":1800}`)}}
	if got := antigravity.RenderEvents([]domain.Event{e}); !strings.HasPrefix(got, "### Your last turn ended at its time limit") || !strings.Contains(got, "30 minutes") {
		t.Fatalf("turn limit rendered as %q", got)
	}
	if got := antigravity.RenderEvents([]domain.Event{{Type: "core.retry.due"}}); strings.Contains(got, "time limit") {
		t.Fatalf("another Event rendered as a turn limit: %q", got)
	}
}

// An Event whose payload has no body or text shows the rest of its data, not
// the heading alone (#574); the common fields the heading shows are not
// repeated, and those it can't show are kept.
func TestRenderUnknownPayload(t *testing.T) {
	e := domain.Event{Type: "chat.message", Data: domain.Payload{Schema: "chat.v1", Data: []byte(`{"message": "ship it & tell <me>", "author": "sam"}`)}}
	if got := antigravity.RenderEvents([]domain.Event{e}); got != "### chat.message by sam\n\n{\"message\":\"ship it & tell <me>\"}" {
		t.Fatalf("rendered as %q", got)
	}
	kept := domain.Event{Type: "chat.message", Data: domain.Payload{Data: []byte(`{"body": {"md": "hi"}, "line": 12}`)}}
	if got := antigravity.RenderEvents([]domain.Event{kept}); got != "### chat.message\n\n{\"body\":{\"md\":\"hi\"},\"line\":12}" {
		t.Fatalf("common fields the heading can't word rendered as %q", got)
	}
	if got := antigravity.RenderEvents([]domain.Event{{Type: "core.retry.due"}}); got != "### core.retry.due" {
		t.Fatalf("an empty payload rendered as %q", got)
	}
}

// What an agent asked to have made is told in words, not as its payload.
func TestRenderResourceSettled(t *testing.T) {
	got := antigravity.RenderEvents([]domain.Event{{Type: domain.TypeResourceSettled, Data: domain.Payload{Schema: domain.SchemaResourceSettled, Data: []byte(`{"resource":"db","access":"connect","state":"ready"}`)}}})
	if !strings.Contains(got, "Your resource `db` is ready") || strings.Contains(got, "{") {
		t.Errorf("rendered as %q", got)
	}
}

// An agent is told in words that an event for its Work never reached it.
func TestRenderInputFailed(t *testing.T) {
	got := antigravity.RenderEvents([]domain.Event{{Type: domain.TypeInputFailed, Source: domain.LineageSource, Data: domain.Payload{Schema: domain.SchemaInputFailed, Data: []byte(`{"type":"core.work.child.ended","sequence":12,"reason":"handler_failed"}`)}}})
	if !strings.Contains(got, "An event didn't reach you: `core.work.child.ended`") || strings.Contains(got, "{") {
		t.Errorf("rendered as %q", got)
	}
}
