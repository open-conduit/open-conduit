package chatcompletions_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/chatcompletions"
	"github.com/open-conduit/open-conduit/storage"
)

var (
	waits     = [3]string{"w", "wait", `{"match":{"types":["drill.more"]},"description":"more"}`}
	completes = [3]string{"d", "declare_outcome", `{"kind":"completed","summary":"done"}`}
)

func (h *harness) transact(fn func(storage.Tx) error) {
	h.t.Helper()
	if err := h.store.Transact(context.Background(), storage.Guard{Now: time.Now()}, fn); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) putWork(id, scope domain.ID, state domain.WorkState) {
	h.store.works[id] = domain.Work{ID: id, ScopeID: scope, Kind: "drill.work", State: state}
}

// abandon starts an attempt whose host then goes: nothing waits for it, and
// its request is let go when the test ends.
func (h *harness) abandon(r extension.RunRequest) {
	h.t.Helper()
	e := h.e
	if _, err := e.Run(context.Background(), r); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = e.Stop(context.Background(), r.Execution.ID, r.Execution.Lease.Epoch) })
}

// keys are the executor's KV keys under prefix.
func (h *harness) keys(prefix string) []string {
	h.t.Helper()
	var out []string
	h.transact(func(tx storage.Tx) error {
		out = nil
		entries, err := tx.List(chatcompletions.Name, prefix)
		for _, e := range entries {
			out = append(out, e.Key)
		}
		return err
	})
	return out
}

// TestAnotherHostCarriesOn: a Work parked by one host is woken by another
// that shares only the store, and its next request has the conversation; so
// has that of an attempt the first host was cut off partway through.
func TestAnotherHostCarriesOn(t *testing.T) {
	h := newHarness(t,
		calls([3]string{"c1", "notes_lookup", `{"id":"a"}`}),
		calls(waits),
		answer{gate: make(chan struct{})},
		calls(completes))
	h.run(h.request(nil, event("one", "drill.start", `{"text":"hello"}`)))
	parked := thread(t, h.e)

	h.e = h.host(t.TempDir())
	cut := h.request(nil, event("two", "drill.more", `{"text":"again"}`))
	h.abandon(cut)
	for range 3 {
		<-h.ep.seen
	}
	woken := h.ep.requests()[2].Messages[1:]
	if len(woken) != len(parked)+1 || !strings.Contains(fmt.Sprint(woken[0]["content"]), "hello") || !strings.Contains(fmt.Sprint(woken[len(woken)-1]["content"]), "## Since your last turn") {
		t.Fatalf("the wake on another host: %d messages after %d: %v", len(woken), len(parked), woken)
	}

	// The second host goes too, its request unanswered.
	h.e = h.host(t.TempDir())
	res := h.run(h.request(nil, cut.Inputs...))
	if res.Outcome.Kind != domain.OutcomeCompleted || resultData(t, res)["kind"] != "continue" {
		t.Fatalf("the attempt after the cut-off one: %+v %s", res.Outcome, res.Outcome.Data.Data)
	}
	if got := h.ep.requests()[3].Messages[1:]; fmt.Sprint(got) != fmt.Sprint(woken) {
		t.Fatalf("the cut-off turn's conversation changed:\n%v\n%v", woken, got)
	}
}

// TestSupersededAttemptWritesNothing: once a later attempt holds the
// conversation, an earlier one's save is refused and it fails, rather than
// overwrite what the later one has written.
func TestSupersededAttemptWritesNothing(t *testing.T) {
	gate := make(chan struct{})
	h := newHarness(t,
		answer{body: calls([3]string{"late", "notes_lookup", `{"id":"late"}`}).body, gate: gate},
		calls(completes))
	old := h.request(nil)
	stale, err := h.e.Run(context.Background(), old)
	if err != nil {
		t.Fatal(err)
	}
	<-h.ep.seen
	h.e = h.host("")
	h.run(h.request(nil, old.Inputs...))
	want := thread(t, h.e)
	close(gate)
	res, err := stale.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if d := resultData(t, res); d["reason"] != "state_unavailable" || !strings.Contains(fmt.Sprint(d["detail"]), "another attempt") {
		t.Fatalf("the superseded attempt: %v", d)
	}
	if got := thread(t, h.e); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("the superseded attempt changed the conversation:\n%v\n%v", want, got)
	}
	if n := len(h.belt.recorded()); n != 1 {
		t.Fatalf("toolbelt calls: %+v, want the later attempt's alone", h.belt.recorded())
	}
}

// TestFencedAttemptTakesNothing: an attempt the host has fenced (its lease
// has moved on, or it has ended) can't take the conversation over.
func TestFencedAttemptTakesNothing(t *testing.T) {
	h := newHarness(t, calls(waits))
	h.run(h.request(nil))
	r := h.request(nil)
	h.store.executions[r.Execution.ID] = domain.Execution{ID: r.Execution.ID, State: domain.ExecutionRunning, Lease: domain.Lease{Epoch: r.Execution.Lease.Epoch + 1}}
	if d := resultData(t, h.run(r)); d["reason"] != "state_unavailable" {
		t.Fatalf("a fenced attempt: %v", d)
	}
	if n := len(h.ep.requests()); n != 1 {
		t.Fatalf("%d requests, want none from the fenced attempt", n)
	}
}

// TestUnreadableConversationFails: a conversation with a message missing
// fails the attempt, which makes no request, rather than starting afresh.
// Clearing it lets the next start.
func TestUnreadableConversationFails(t *testing.T) {
	h := newHarness(t, calls(waits), calls(completes))
	h.run(h.request(nil))
	h.transact(func(tx storage.Tx) error { return tx.Delete(chatcompletions.Name, h.keysIn(tx, "message/")[1]) })
	if d := resultData(t, h.run(h.request(nil))); d["reason"] != "state_unavailable" || !strings.Contains(fmt.Sprint(d["remedy"]), "--clear") {
		t.Fatalf("data: %v", d)
	}
	if n := len(h.ep.requests()); n != 1 {
		t.Fatalf("%d requests, want none on an unreadable conversation", n)
	}
	if err := h.e.ClearContinuity(context.Background(), "work/one"); err != nil {
		t.Fatal(err)
	}
	if d := resultData(t, h.run(h.request(nil))); d["kind"] != "start" || d["reason"] != "declared" {
		t.Fatalf("after clearing: %v", d)
	}
}

func (h *harness) keysIn(tx storage.Tx, prefix string) []string {
	entries, err := tx.List(chatcompletions.Name, prefix)
	if err != nil {
		h.t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Key)
	}
	return out
}

// TestClear shows a Work's conversation and clears it: nothing of it is
// left, and the next turn starts as a first one. The woken attempt keeps
// its execution, within which the host replays a request ID it has seen, so
// its first call must not repeat the cleared turn's.
func TestClear(t *testing.T) {
	gate := make(chan struct{})
	h := newHarness(t, calls(waits), answer{body: calls(waits).body, gate: gate})
	ctx := context.Background()
	if _, err := h.e.Continuity(ctx, "work/one", 0); !errors.Is(err, extension.ErrNoContinuity) {
		t.Fatalf("before the first turn: %v", err)
	}
	if err := h.e.ClearContinuity(ctx, "work/one"); err != nil {
		t.Fatalf("clearing nothing: %v", err)
	}
	r := h.request(nil, event("one", "drill.start", `{"text":"a secret"}`))
	h.run(r)
	out, err := h.e.Continuity(ctx, "work/one", 0)
	if err != nil || !strings.Contains(string(out[1].Content), "a secret") || !strings.Contains(string(out[0].Content), `"messages":3,"turns":1,"turn_open":false,"note":"more"`) {
		t.Fatalf("%v %+v", err, out)
	}
	if cut, err := h.e.Continuity(ctx, "work/one", 5); err != nil || len(cut[1].Content) != 5 || cut[1].Size != out[1].Size {
		t.Fatalf("tailed: %+v %v", cut, err)
	}

	if err := h.e.ClearContinuity(ctx, "work/one"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.Continuity(ctx, "work/one", 0); !errors.Is(err, extension.ErrNoContinuity) {
		t.Fatalf("after clearing: %v", err)
	}
	if keys := h.keys("message/"); len(keys) != 0 {
		t.Fatalf("messages left: %v", keys)
	}

	again := h.request(nil, event("two", "drill.more", `{}`))
	again.Execution = r.Execution
	again.Execution.Lease.Epoch++
	handle, err := h.e.Resume(ctx, again, domain.Payload{})
	if err != nil {
		t.Fatal(err)
	}
	<-h.ep.seen
	<-h.ep.seen
	if err := h.e.ClearContinuity(ctx, "work/one"); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("clearing under a running attempt: %v", err)
	}
	close(gate)
	res, err := handle.Wait(ctx)
	if err != nil || resultData(t, res)["kind"] != "start" {
		t.Fatalf("%v %s", err, res.Outcome.Data.Data)
	}
	if msgs := h.ep.requests()[1].Messages; len(msgs) != 2 || strings.Contains(fmt.Sprint(msgs), "a secret") {
		t.Fatalf("the cleared conversation came back: %v", msgs)
	}
	if belt := h.belt.recorded(); len(belt) != 2 || belt[0].RequestID == belt[1].RequestID {
		t.Fatalf("request IDs repeat within the execution: %+v", belt)
	}
}

// TestResultOnAnotherHost: a result recorded before its host went is
// recovered by the next, and forgotten with the attempt. An attempt with
// none is not adoptable.
func TestResultOnAnotherHost(t *testing.T) {
	h := newHarness(t, calls(completes), answer{gate: make(chan struct{})})
	r := h.request(nil)
	var state domain.Payload
	r.PersistRecovery = func(p domain.Payload) error { state = p; return nil }
	want := h.run(r)
	other := h.host("")
	handle, err := other.Recover(context.Background(), r, state)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := handle.Wait(context.Background())
	a, _ := json.Marshal(want)
	b, _ := json.Marshal(got)
	if string(a) != string(b) {
		t.Fatalf("recovered\n%s\nwant\n%s", b, a)
	}
	if err := other.Forget(context.Background(), r.Execution.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.host("").Recover(context.Background(), r, state); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("a forgotten attempt: %v", err)
	}

	cut := h.request(nil)
	cut.PersistRecovery = r.PersistRecovery
	h.abandon(cut)
	if _, err := h.host("").Recover(context.Background(), cut, state); !errors.Is(err, extension.ErrNotAdoptable) {
		t.Fatalf("an attempt cut off: %v", err)
	}
}

// TestSavesWriteOnlyWhatIsNew: each message is written once however long
// the conversation, and one too large for a single request to the host is
// moved and read in parts.
func TestSavesWriteOnlyWhatIsNew(t *testing.T) {
	h := newHarness(t, calls([3]string{"c1", "notes_lookup", `{"id":"a"}`}), calls([3]string{"c2", "notes_lookup", `{"id":"b"}`}), calls(waits), calls(completes))
	h.run(h.request(nil))
	n := 0
	for k, puts := range h.store.puts {
		if strings.HasPrefix(k, "message/") {
			if n++; puts != 1 {
				t.Errorf("%s written %d times", k, puts)
			}
		}
	}
	if n != 7 {
		t.Fatalf("%d messages written, want 7: %v", n, h.store.puts)
	}

	// 12 KiB of conversation, moved from a file 4 KiB at a time.
	defer chatcompletions.SetBatchBytes(4 << 10)()
	state := t.TempDir()
	h.ep.script = []answer{calls(completes)}
	big := strings.Repeat("x", 1<<10)
	var messages []chatcompletions.Message
	for range 12 {
		messages = append(messages, chatcompletions.Message{Role: "user", Content: big})
	}
	writeFile(t, state, "work", "work/big", map[string]any{"messages": messages, "turns": 1, "note": "big"})
	h.store.most = 0
	h.e = h.host(state)
	r := h.request(nil)
	r.Work.ID = "work/big"
	h.run(r)
	if got := h.ep.requests(); len(got[len(got)-1].Messages) != 14 {
		t.Fatalf("%d messages, want the system message, the 12 moved and the turn's", len(got[len(got)-1].Messages))
	}
	if h.store.most > 5<<10 {
		t.Fatalf("one transaction wrote %d bytes", h.store.most)
	}
}

// writeFile writes a record as earlier versions kept it.
func writeFile(t *testing.T, state, dir string, id domain.ID, v any) string {
	t.Helper()
	sum := sha256.Sum256([]byte(id))
	path := filepath.Join(state, dir, hex.EncodeToString(sum[:16])+".json")
	raw, _ := json.Marshal(v)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func gone(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, os.ErrNotExist)
}

// TestFilesTakenOver: a conversation an earlier version left in a file is
// carried on from KV, by the Work's next attempt or by the housekeeping
// before it has one, and the file goes. A result left in one is recovered.
func TestFilesTakenOver(t *testing.T) {
	h := newHarness(t, calls(completes), calls(completes))
	state := t.TempDir()
	old := map[string]any{"messages": []map[string]any{{"role": "user", "content": "from the file"}, {"role": "assistant", "content": "noted"}}, "turns": 4, "note": "so far"}
	one := writeFile(t, state, "work", "work/one", old)
	parked := writeFile(t, state, "work", "work/parked", old)
	finished := writeFile(t, state, "work", "work/finished", old)
	unknown := writeFile(t, state, "work", "work/unknown", old)
	h.e = h.host(state)
	if out, err := h.e.Continuity(context.Background(), "work/one", 0); err != nil || !strings.Contains(string(out[1].Content), "from the file") {
		t.Fatalf("shown from the file: %+v %v", out, err)
	}
	h.run(h.request(nil))
	if msgs := h.ep.requests()[0].Messages; len(msgs) != 4 || msgs[1]["content"] != "from the file" {
		t.Fatalf("messages: %v", msgs)
	}
	if !gone(one) {
		t.Fatal("the file is still there")
	}

	h.store.scopes["scope"] = true
	h.putWork("work/parked", "scope", domain.WorkWaiting)
	h.putWork("work/finished", "scope", domain.WorkCompleted)
	if err := h.e.Maintain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !gone(parked) || !gone(finished) || gone(unknown) {
		t.Fatalf("files gone: parked %v, finished %v, unknown %v; want the first two", gone(parked), gone(finished), gone(unknown))
	}
	h.e = h.host("")
	r := h.request(nil)
	r.Work.ID = "work/parked"
	h.run(r)
	if msgs := h.ep.requests()[1].Messages; len(msgs) != 4 || msgs[1]["content"] != "from the file" {
		t.Fatalf("the parked Work's messages: %v", msgs)
	}

	writeFile(t, state, "runs", "exec-old", extension.Result{Outcome: domain.Outcome{Kind: domain.OutcomeCompleted, Summary: "before the upgrade"}})
	r.Execution.ID = "exec-old"
	handle, err := h.host(state).Recover(context.Background(), r, domain.Payload{Schema: chatcompletions.RecoverySchema, Data: json.RawMessage(`{"execution":"exec-old"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := handle.Wait(context.Background()); res.Outcome.Summary != "before the upgrade" {
		t.Fatalf("recovered: %+v", res)
	}
}

// TestMaintain releases the conversations of Work that has finished or is
// gone, and keeps those of Work that may run again, one the host only hides
// for now included.
func TestMaintain(t *testing.T) {
	h := newHarness(t, calls(waits), calls(waits), calls(waits), calls(waits))
	h.store.scopes["scope"] = true
	h.putWork("live", "scope", domain.WorkWaiting)
	h.putWork("finished", "scope", domain.WorkCompleted)
	h.putWork("moved", "elsewhere", domain.WorkWaiting)
	for id, scope := range map[domain.ID]domain.ID{"live": "scope", "finished": "scope", "gone": "scope", "moved": "elsewhere"} {
		r := h.request(nil)
		r.Work.ID, r.Work.ScopeID = id, scope
		h.run(r)
	}
	if n := len(h.keys("message/")); n != 12 {
		t.Fatalf("%d messages kept, want 12", n)
	}
	for range 2 {
		if err := h.e.Maintain(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(h.keys("work/"), ","); got != "work/live,work/moved" {
			t.Fatalf("kept %s", got)
		}
		if n := len(h.keys("message/")); n != 6 {
			t.Fatalf("%d messages kept, want 6", n)
		}
	}
}

// TestMaintainReads: the Work that may still run is read once, together,
// so a Work changing doesn't cost a read for every conversation parked.
func TestMaintainReads(t *testing.T) {
	const parked = 5
	h := newHarness(t, slices.Repeat([]answer{calls(waits)}, parked+1)...)
	h.store.scopes["scope"] = true
	for i := range parked + 1 {
		id := domain.ID(fmt.Sprintf("parked-%d", i))
		h.putWork(id, "scope", domain.WorkWaiting)
		r := h.request(nil)
		r.Work.ID = id
		h.run(r)
	}
	h.putWork("parked-0", "scope", domain.WorkCompleted)
	h.store.workReads = 0
	if err := h.e.Maintain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := h.store.workReads; n != 1 {
		t.Fatalf("%d Work read one by one, want only the one that finished", n)
	}
	if n := len(h.keys("work/")); n != parked {
		t.Fatalf("%d conversations kept, want %d", n, parked)
	}
}
