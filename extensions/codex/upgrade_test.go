package codex

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// olderDriver is version 8.0.1's shellDriver, which left everything it did in
// the run directory.
const olderDriver = `d=$1 t=$2 s=$3; shift 3
turn() {
  m=$1; shift
  b=$1; shift
  rm -f "$d/last.json"
  if [ -n "$t" ]; then set -- exec resume "$@"; else set -- exec "$@"; fi
  set -- "$@" --json --output-last-message "$d/last.json"
  if [ -n "$s" ]; then set -- "$@" --output-schema "$s"; fi
  if [ -n "$t" ]; then set -- "$@" "$t"; fi
  "$b" "$@" - <"$m" >>"$d/events.jsonl" 2>>"$d/err.log"
}
thread() {
  sed -n 's/.*"type":"thread\.started".*"thread_id":"\([^"]*\)".*/\1/p;s/.*"thread_id":"\([^"]*\)".*"type":"thread\.started".*/\1/p' "$d/events.jsonl" 2>/dev/null | head -n 1
}
started() { sed -n '/"turn\.started"/p' "$d/events.jsonl" 2>/dev/null | wc -l; }
turn "$d/prompt.md" "$@"; c=$?
n=0
while :; do
  [ -n "$t" ] || t=$(thread)
  if [ "$c" -ne 0 ] || [ -z "$t" ] || [ "$n" -ge 20 ]; then exit "$c"; fi
  p= q=
  for f in "$d/inbox"/*.md; do
    [ -e "${f%.md}.json" ] || continue
    b=${f##*/}; b=${b%.md}; g=${b##*-}
    [ -e "$d/inbox/consumed/$g" ] && continue
    case " $q " in *" $g "*) continue ;; esac
    p="$p $b" q="$q $g"
  done
  [ -n "$p" ] || exit 0
  {
    cat "$d/interjection.md"; sep=
    for b in $p; do printf '%s' "$sep"; cat "$d/inbox/$b.md"; sep='

'; done
  } >"$d/follow-up.md"
  mkdir -p "$d/inbox/taken"
  for g in $q; do : >"$d/inbox/taken/$g"; done
  was=$(started)
  turn "$d/follow-up.md" "$@"; c=$?
  if [ "$c" -ne 0 ] && [ "$(started)" = "$was" ]; then exit "$c"; fi
  for g in $q; do : >"$d/inbox/consumed/$g"; done
  n=$((n+1))
done`

// TestSegmentLiveAcrossTheUpgradeSettles: a confined segment an older version
// launched, with its records in its run directory, is adopted by this one, is
// given the Event injected into it by the driver it was launched with, and
// settles from the records where they are. Another that is still running is
// stopped by them.
func TestSegmentLiveAcrossTheUpgradeSettles(t *testing.T) {
	root := t.TempDir()
	state, gate, codex := filepath.Join(root, "state"), filepath.Join(root, "go"), filepath.Join(root, "codex")
	e, err := New(Options{StateDir: state, Store: &kvStore{kv: map[string][]byte{}}, Grace: 300 * time.Millisecond, PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codex, []byte(`#!/bin/sh
cat > '`+root+`/stdin'
for a in "$@"; do [ "$p" = --output-last-message ] && last=$a; p=$a; done
[ "$2" = resume ] && n=2 || { n=1; echo '{"type":"thread.started","thread_id":"thread-1"}'; }
echo '{"type":"turn.started"}'
while [ ! -e '`+gate+`' ]; do [ -e "$0" ] || exit 1; sleep 0.02; done
echo '{"type":"turn.completed","usage":{"input_tokens":'$((n*10))',"output_tokens":1}}'
printf '{"state":"review","summary":"turn %s","handoff":"note","report":""}' "$n" > "$last"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// launch starts a segment as the older version did.
	launch := func(id domain.ID) (extension.RunRequest, domain.Payload, string) {
		t.Helper()
		base := filepath.Join(state, "runs", executionKey(id))
		nonce := testNonce(t)
		dir := filepath.Join(base, nonce)
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(recordExecution(base, id))
		must(os.MkdirAll(filepath.Join(dir, inboxDir, "consumed"), 0o700))
		must(writeLease(dir, 1))
		must(writeJSON(filepath.Join(dir, "intent.json"), intent{ExecutionID: string(id), Nonce: nonce, StartedAt: time.Now()}))
		must(writeJSON(filepath.Join(dir, "turn.json"), turnRecord{Work: "work/1", Scope: "ops", Attempt: 1, Kind: "start", Structured: true, StatusSchema: domain.TurnSchema}))
		must(writeFile(filepath.Join(dir, promptFile), []byte("go")))
		must(writeFile(filepath.Join(dir, "interjection.md"), []byte(interjectionHeader)))
		log, err := os.Create(filepath.Join(dir, errFile))
		must(err)
		defer log.Close()
		cmd := exec.Command("/bin/sh", "-c", wrapper, marker+nonce, dir, "/bin/sh", "-c", olderDriver, "codex-segment", dir, "", "", codex)
		cmd.Env, cmd.Stdout, cmd.Stderr = []string{"PATH=/usr/bin:/bin"}, log, log
		detach(cmd)
		must(cmd.Start())
		go func() { _ = cmd.Wait() }()
		must(writeJSON(filepath.Join(dir, "process.json"), processRecord{PID: cmd.Process.Pid}))
		data, _ := json.Marshal(recovery{Run: executionKey(id) + "/" + nonce})
		r := extension.RunRequest{Work: domain.Work{ID: "work/1", ScopeID: "ops"}, PersistRecovery: func(domain.Payload) error { return nil },
			Execution: domain.Execution{ID: id, WorkID: "work/1", Attempt: 1, Lease: domain.Lease{Owner: "daemon", Epoch: 2}}}
		return r, domain.Payload{Schema: RecoverySchema, Data: data}, dir
	}

	r, saved, dir := launch("exec-old")
	r.Render = owner
	h, err := e.Recover(ctx, r, saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Inject(ctx, r.Execution.ID, domain.Event{ID: "injected-1", Type: "fixture.more"}); err != nil {
		t.Fatal(err)
	}
	if in, err := e.TakenIn(ctx, r.Execution.ID); err != nil || len(in) != 0 {
		t.Fatalf("taken in before a turn was given it: %v %v", in, err)
	}
	if out, err := e.Live(ctx, r.Execution.ID, 0); !errors.Is(err, extension.ErrNotLive) {
		t.Fatalf("shown from files the run can write: %+v %v", out, err)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := h.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Kind != domain.OutcomeHandoff || res.Outcome.Summary != "turn 2" || !slices.Equal(res.ConsumedInputs, []domain.ID{"injected-1"}) || res.Usage.InputTokens == nil || *res.Usage.InputTokens != 20 {
		t.Fatalf("settled %+v, usage %+v, inputs %v", res.Outcome, res.Usage, res.ConsumedInputs)
	}
	if stdin, _ := os.ReadFile(filepath.Join(root, "stdin")); !strings.HasSuffix(string(stdin), "\n\n### fixture.more, in its owner's words") {
		t.Fatalf("the follow-up turn was given %q", stdin)
	}
	if !exists(filepath.Join(dir, "result.json")) || exists(dir+recordsSuffix) {
		t.Fatal("the result isn't with the segment's own records")
	}

	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	r, _, dir = launch("exec-old-stopped")
	if err := e.Stop(ctx, r.Execution.ID, 2); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(dir, "stop.json")) {
		t.Fatal("the segment wasn't stopped by its records")
	}
	if err := e.Forget(ctx, r.Execution.ID); err != nil || exists(filepath.Dir(dir)) {
		t.Fatalf("forget: %v", err)
	}
}

// kvStore is the namespaced KV the executor keeps its threads in.
type kvStore struct{ kv map[string][]byte }

type kvTx struct {
	storage.Tx
	kv map[string][]byte
}

func (s *kvStore) Transact(_ context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	return fn(&kvTx{kv: s.kv})
}
func (tx *kvTx) Get(ns, key string) ([]byte, error) {
	if v, ok := tx.kv[ns+"/"+key]; ok {
		return v, nil
	}
	return nil, storage.ErrNotFound
}
func (tx *kvTx) Put(ns, key string, v []byte) error { tx.kv[ns+"/"+key] = v; return nil }
func (tx *kvTx) Delete(ns, key string) error        { delete(tx.kv, ns+"/"+key); return nil }
