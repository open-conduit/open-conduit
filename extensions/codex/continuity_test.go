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
	"strings"
	"sync"
	"testing"
	"time"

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
			in := f.read("stdin-2")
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
