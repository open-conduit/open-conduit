package codex_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// memoryStore is the KV of a store, which is all the executor writes: its
// transactions run one at a time and commit only when they succeed.
type memoryStore struct {
	mu sync.Mutex
	kv map[string][]byte
}

type memoryTx struct {
	storage.Tx
	kv map[string][]byte
}

func (s *memoryStore) Transact(_ context.Context, _ storage.Guard, fn func(storage.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx := memoryTx{kv: maps.Clone(s.kv)}
	if err := fn(tx); err != nil {
		return err
	}
	s.kv = tx.kv
	return nil
}

func (t memoryTx) Get(ns, key string) ([]byte, error) {
	if v, ok := t.kv[ns+"\x00"+key]; ok {
		return v, nil
	}
	return nil, storage.ErrNotFound
}

func (t memoryTx) Put(ns, key string, value []byte) error {
	t.kv[ns+"\x00"+key] = value
	return nil
}

// record is the Work's continuity record in the store; ok is false
// without one.
func (f *fixture) record(work string) (rec struct{ Scope, Thread, Handoff string }, ok bool) {
	f.t.Helper()
	err := f.store.Transact(context.Background(), storage.Guard{Now: time.Now()}, func(tx storage.Tx) error {
		b, err := tx.Get("codex", "work/"+work)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		ok = true
		return json.Unmarshal(b, &rec)
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return rec, ok
}

func handoffReason(t *testing.T, data []byte) string {
	t.Helper()
	var x struct {
		HandoffReason string `json:"handoff_reason"`
	}
	if err := json.Unmarshal(data, &x); err != nil {
		t.Fatal(err)
	}
	return x.HandoffReason
}

// TestNoteOutlivesTheStateDirectory (#1107): on an empty state directory
// over the same store, a Work whose session is still in codex's home
// resumes it (the control), and one whose session is gone starts a new
// thread from the last turn's note, or over when that turn left none.
func TestNoteOutlivesTheStateDirectory(t *testing.T) {
	for _, c := range []struct {
		name     string
		noted    bool
		homeGone bool
	}{{"session kept", true, false}, {"session gone", true, true}, {"session gone without a note", false, true}} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			if err := os.WriteFile(filepath.Join(f.fake, "context"), []byte("1000"), 0o600); err != nil {
				t.Fatal(err)
			}
			home := filepath.Join(f.fake, "home")
			cfg := f.config(nil, map[string]string{"CODEX_HOME": home})
			first := cfg
			if !c.noted {
				// A turn that fails leaves its thread and no note.
				first = f.config(nil, map[string]string{"CODEX_HOME": home, "FAKE_FAIL": "stream lost"})
			}
			run(t, f.executor(), request("work-n", "exec-n-1", first))

			if rec, _ := f.record("work-n"); rec.Scope != "scope" {
				t.Fatalf("the record names scope %q, want the Work's", rec.Scope)
			}

			f.state = filepath.Join(filepath.Dir(f.state), "state-b")
			if c.homeGone {
				if err := os.RemoveAll(home); err != nil {
					t.Fatal(err)
				}
			}
			res := run(t, f.executor(), request("work-n", "exec-n-2", cfg))
			reason := handoffReason(t, res.Outcome.Data.Data)
			resumed := strings.HasPrefix(f.read("call-2"), "exec\nresume\n")
			in := f.told("stdin-2")
			switch {
			case !c.homeGone:
				if !resumed || reason != "" {
					t.Fatalf("a kept session wasn't resumed (%q):\n%s", reason, f.read("call-2"))
				}
			case c.noted:
				if resumed || reason != "missing" || !strings.Contains(in, "42 handoff\n\n## Handoff from your last session\n\nnote 1") {
					t.Fatalf("resumed %v, reason %q, prompt:\n%s", resumed, reason, in)
				}
			default:
				if resumed || reason != "" || strings.Contains(in, "handoff") || strings.Contains(in, "events") {
					t.Fatalf("resumed %v, reason %q, prompt:\n%s", resumed, reason, in)
				}
			}
		})
	}
}

// putRecord makes the store's record of the Work one that an earlier version
// wrote, with fields after the ones every such record has.
func (f *fixture) putRecord(work, fields string) {
	f.t.Helper()
	b := []byte(`{"work":"` + work + `","scope":"scope","thread":"thread-0","at":"2026-12-25T21:00:00Z",` + fields + `"by":{"attempt":1,"epoch":1}}`)
	if !json.Valid(b) {
		f.t.Fatalf("not a record: %s", b)
	}
	if err := f.store.Transact(context.Background(), storage.Guard{Now: time.Now()}, func(tx storage.Tx) error { return tx.Put("codex", "work/"+work, b) }); err != nil {
		f.t.Fatal(err)
	}
}

// TestThreadCodexNeverSavedIsLeft (#1603): Work whose record, as the version
// before #1597 wrote it, names a thread that codex died without saving starts
// a new one with its message, which core still presents (given) or the record
// has. codex would refuse to resume it on every attempt. The controls are
// threads that had a message, of a codex that keeps its sessions elsewhere.
func TestThreadCodexNeverSavedIsLeft(t *testing.T) {
	const none, taken = `"total":{"input":0,"output":0,"cache_read":0},`, `"taken":[{"ID":"asked","Type":"github.comment.human","Source":"","DeliveryID":"","OccurredAt":"0001-01-01T00:00:00Z","ReceivedAt":"0001-01-01T00:00:00Z","CorrelationKey":null,"CausationID":"","WorkID":"","ExecutionID":"","Data":{"Schema":"","Data":{"author":"alice","body":"please fix"}}}],`
	asked := domain.Event{ID: "asked", Type: "github.comment.human", Data: domain.Payload{Data: json.RawMessage(`{"author":"alice","body":"please fix"}`)}}
	for _, c := range []struct {
		name, record string
		// given says core presents the message again, and empty that codex left
		// a session file with nothing in it.
		given, empty bool
		// elsewhere says codex's sessions aren't in the home the host reads,
		// and so that the thread is resumed.
		elsewhere bool
		reason    string
	}{
		{name: "codex died once it had a thread", record: none, given: true},
		{name: "codex died as it began the turn", record: none + taken},
		{name: "codex died with its file still empty", record: `"filed":true,` + none, given: true, empty: true},
		{name: "codex died in a thread started from a note", record: `"handoff":"old note",` + none, given: true, reason: "missing"},
		{name: "a turn completed", record: `"handoff":"note 0","total":{"input":10,"output":3,"cache_read":4},`, given: true, elsewhere: true},
		{name: "a turn completed without a note", record: `"total":{"input":10,"output":3,"cache_read":4},`, given: true, elsewhere: true},
		{name: "a usage limit stopped the turn", record: `"limited":true,` + none + taken, elsewhere: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			now := time.Date(2026, 12, 25, 21, 5, 0, 0, time.UTC)
			f.clock = &now
			env := map[string]string{}
			if !c.elsewhere {
				env["CODEX_HOME"] = filepath.Join(f.fake, "home")
			}
			if c.empty {
				day := filepath.Join(env["CODEX_HOME"], "sessions", "2026", "11", "03")
				if err := os.MkdirAll(day, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(day, "rollout-2026-11-03T00-00-00-thread-0.jsonl"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			f.putRecord("work-u", c.record)
			inputs := []domain.Event{{ID: "retry", Type: extension.TypeRetryDue, Source: extension.RetrySource}}
			if c.given {
				inputs = append(inputs, asked)
			}
			r := request("work-u", "exec-u-2", f.config(nil, env), inputs...)
			r.Execution.Attempt = 2
			res := run(t, f.executor(), r)
			if res.Outcome.Kind != domain.OutcomeHandoff || handoffReason(t, res.Outcome.Data.Data) != c.reason {
				t.Fatalf("the attempt ended %+v, want one handed off for %q", res.Outcome, c.reason)
			}
			thread, shown := "thread-1", 1
			if c.elsewhere {
				thread = "thread-0"
				if !c.given {
					shown = 0 // The thread has it.
				}
			}
			if resumed := strings.HasPrefix(f.read("call-1"), "exec\nresume\n"); resumed != c.elsewhere {
				t.Fatalf("resumed %t:\n%s", resumed, f.read("call-1"))
			}
			in := f.read("stdin-1")
			if n := strings.Count(in, "please fix"); n != shown {
				t.Fatalf("the prompt has the message %d times, want %d:\n%s", n, shown, in)
			}
			if noted := strings.Contains(in, "old note"); noted != (c.reason != "") {
				t.Fatalf("the prompt has the note: %t\n%s", noted, in)
			}
			if rec, _ := f.record("work-u"); rec.Thread != thread {
				t.Fatalf("the Work is on %s, want %s", rec.Thread, thread)
			}
		})
	}
}

// TestThreadKeptElsewhereOutlivesFailedTurns (#1603): a thread that has had a
// message is resumed, though codex's home never had its file and no turn of it
// completed, and still is after a turn that failed before it took anything in.
func TestThreadKeptElsewhereOutlivesFailedTurns(t *testing.T) {
	for name, start := range map[string]func(*testing.T, *fixture){
		"the model answered, then codex died": func(t *testing.T, f *fixture) {
			tidy := filepath.Join(f.fake, "tidy")
			if err := os.WriteFile(tidy, []byte("exit 1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(f.fake, "thread"), []byte("thread-0"), 0o600); err != nil {
				t.Fatal(err)
			}
			if res := run(t, f.executor(), request("work-e", "exec-e-1", f.config(nil, nil))); res.Outcome.Kind != domain.OutcomeFailed {
				t.Fatalf("the first turn ended %+v", res.Outcome)
			}
			if err := os.Remove(tidy); err != nil {
				t.Fatal(err)
			}
		},
		"a record from before totals": func(_ *testing.T, f *fixture) { f.putRecord("work-e", "") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			start(t, f)
			calls, _ := filepath.Glob(filepath.Join(f.fake, "call-*"))
			for i, env := range []map[string]string{{"FAKE_FAIL_RESUMED": "early"}, nil} {
				run(t, f.executor(), request("work-e", "exec-e-"+strconv.Itoa(i+2), f.config(nil, env)))
				if call := f.read("call-" + strconv.Itoa(len(calls)+i+1)); !strings.HasPrefix(call, "exec\nresume\n") || !strings.Contains(call, "\nthread-0\n-\n") {
					t.Fatalf("attempt %d left the thread:\n%s", i+2, call)
				}
			}
		})
	}
}

// TestThreadOnDiskIsImported: a thread an earlier version kept in the
// state directory moves to the store on the Work's next turn, which
// resumes it; one the store already has wins over the file.
func TestThreadOnDiskIsImported(t *testing.T) {
	f := newFixture(t)
	e := f.executor()
	sum := sha256.Sum256([]byte("work-i"))
	path := filepath.Join(f.state, "work", hex.EncodeToString(sum[:16])+".json")
	write := func(thread string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"thread": thread, "at": time.Now(), "handoff": "old note"})
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("thread-old")
	run(t, e, request("work-i", "exec-i-1", f.config(nil, nil)))
	if call := f.read("call-1"); !strings.HasPrefix(call, "exec\nresume\n") || !strings.Contains(call, "\nthread-old\n-\n") {
		t.Fatalf("the thread on disk wasn't resumed:\n%s", call)
	}
	if rec, ok := f.record("work-i"); !ok || rec.Thread != "thread-old" || rec.Handoff != "note 1" {
		t.Fatalf("the store has %+v (%v)", rec, ok)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the file on disk is still there: %v", err)
	}
	write("thread-stale")
	run(t, e, request("work-i", "exec-i-2", f.config(nil, nil)))
	if call := f.read("call-2"); !strings.Contains(call, "\nthread-old\n-\n") {
		t.Fatalf("the file on disk won over the store:\n%s", call)
	}
}

// TestSupersededTurnKeepsTheNewerThread: a turn that ends after a later
// attempt, or a later epoch of its own attempt on another host, recorded
// the Work's thread leaves that record alone and still has its result. The
// control: with nothing newer it records its own.
func TestSupersededTurnKeepsTheNewerThread(t *testing.T) {
	for _, c := range []struct {
		name    string
		id      string
		attempt uint32
		epoch   uint64
		want    string
	}{{"nothing newer", "", 0, 0, "thread-1"}, {"a later attempt", "exec-s-2", 2, 1, "thread-2"}, {"a later epoch", "exec-s-1", 1, 2, "thread-2"}} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			cfg := f.config(nil, nil)
			h, err := f.executor().Run(context.Background(), request("work-s", "exec-s-1", cfg))
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(20 * time.Second)
			for {
				if ended, _ := filepath.Glob(filepath.Join(f.state, "runs", "*", "*", "exit")); len(ended) == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the first turn never ended")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if c.id != "" {
				if err := os.WriteFile(filepath.Join(f.fake, "thread"), []byte("thread-2"), 0o600); err != nil {
					t.Fatal(err)
				}
				f.state = filepath.Join(filepath.Dir(f.state), "state-b")
				r := request("work-s", c.id, cfg)
				r.Execution.Attempt, r.Execution.Lease.Epoch = c.attempt, c.epoch
				run(t, f.executor(), r)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			res, err := h.Wait(ctx)
			if err != nil || res.Outcome.Summary != "turn 1" {
				t.Fatalf("the first turn's own result: %+v %v", res.Outcome, err)
			}
			note := "note 1"
			if c.id != "" {
				note = "note 2"
			}
			if rec, ok := f.record("work-s"); !ok || rec.Thread != c.want || rec.Handoff != note {
				t.Fatalf("the store has %+v (%v), want %s and %s", rec, ok, c.want, note)
			}
		})
	}
}
