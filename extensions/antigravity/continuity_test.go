package antigravity_test

import (
	"context"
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
		b, err := tx.Get("antigravity", "work/"+work)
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
// over the same store, a Work whose conversation is still in the CLI's home
// resumes it (the control), and one whose conversation is gone starts a new
// one from the last turn's note, or over when that turn left none.
func TestNoteOutlivesTheStateDirectory(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		noted    bool
		homeGone bool
	}{{"conversation kept", true, false}, {"conversation gone", true, true}, {"conversation gone without a note", false, true}} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			home := filepath.Join(f.fake, "home")
			cfg := f.config(nil, map[string]string{"HOME": home})
			first := cfg
			if !c.noted {
				// A turn that fails leaves its conversation and no note.
				first = f.config(nil, map[string]string{"HOME": home, "FAKE_FAIL": "stream lost"})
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
			resumed := resumes(f.read("call-2")) != ""
			in := f.read("stdin-2")
			switch {
			case !c.homeGone:
				if !resumed || reason != "" {
					t.Fatalf("a kept conversation wasn't resumed (%q):\n%s", reason, f.read("call-2"))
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

// TestConversationTheCLINoLongerHas: the file is the CLI's own, so a
// conversation whose file isn't where 1.6.4 keeps it is resumed all the same.
// When the CLI then says it has no such conversation, the Work's next turn
// starts a new one: from the note, or, with none, with what the conversation
// had been told. It doesn't ask for the same one again on every attempt.
func TestConversationTheCLINoLongerHas(t *testing.T) {
	t.Parallel()
	asked := domain.Event{ID: "asked", Type: "github.comment.human", Data: domain.Payload{Data: json.RawMessage(`{"author":"alice","body":"please fix"}`)}}
	for name, noted := range map[string]bool{"with a note": true, "without one": false} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			env := map[string]string{}
			if !noted {
				env["FAKE_FAIL"] = "stream lost"
			}
			// The home it is kept in isn't one the fake writes files in.
			run(t, f.executor(), request("work-g", "exec-g-1", f.config(nil, env), asked))
			home := f.config(nil, map[string]string{"HOME": filepath.Join(f.fake, "home")})
			res := run(t, f.executor(), request("work-g", "exec-g-2", home, domain.Event{ID: "retry", Type: extension.TypeRetryDue, Source: extension.RetrySource}))
			if res.Outcome.Kind != domain.OutcomeFailed || resumes(f.read("call-2")) != "conversation-1" || !strings.Contains(res.Outcome.Summary, "not found") || res.Permanent {
				t.Fatalf("resuming a conversation the CLI lost: %+v\n%s", res.Outcome, f.read("call-2"))
			}
			f.set("conversation", "conversation-2")
			res = run(t, f.executor(), request("work-g", "exec-g-3", home, domain.Event{ID: "retry-2", Type: extension.TypeRetryDue, Source: extension.RetrySource}))
			in := f.read("stdin-3")
			if res.Outcome.Kind != domain.OutcomeHandoff || resumes(f.read("call-3")) != "" || strings.Contains(in, "note 1") != noted || strings.Contains(in, "please fix") == noted {
				t.Fatalf("the turn after: %+v, told:\n%s", res.Outcome, in)
			}
			if rec, _ := f.record("work-g"); rec.Thread != "conversation-2" {
				t.Fatalf("the Work is on %s", rec.Thread)
			}
		})
	}
}

// TestConversationOutlivesFailedTurns (#1603): a conversation that has had a
// message is resumed, though its file isn't where the host looks and no turn
// of it completed, and still is after a turn that failed before it took
// anything in.
func TestConversationOutlivesFailedTurns(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.set("tidy", "exit 1\n")
	if res := run(t, f.executor(), request("work-e", "exec-e-1", f.config(nil, nil))); res.Outcome.Kind != domain.OutcomeFailed {
		t.Fatalf("the first turn ended %+v", res.Outcome)
	}
	if err := os.Remove(filepath.Join(f.fake, "tidy")); err != nil {
		t.Fatal(err)
	}
	for i, env := range []map[string]string{{"FAKE_RESUMED_DIES": "early"}, nil} {
		n := strconv.Itoa(i + 2)
		run(t, f.executor(), request("work-e", "exec-e-"+n, f.config(nil, env)))
		if call := f.read("call-" + n); resumes(call) != "conversation-1" {
			t.Fatalf("attempt %s left the conversation:\n%s", n, call)
		}
	}
}

// TestEmptyConversationFileIsNone: the CLI refuses to resume a conversation
// whose file is empty, so one that is by the next turn counts as gone.
func TestEmptyConversationFileIsNone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	home := filepath.Join(f.fake, "home")
	cfg := f.config(nil, map[string]string{"HOME": home})
	run(t, f.executor(), request("work-z", "exec-z-1", cfg))
	if err := os.Truncate(filepath.Join(conversationsIn(t, home), "conversation-1.db"), 0); err != nil {
		t.Fatal(err)
	}
	res := run(t, f.executor(), request("work-z", "exec-z-2", cfg))
	if res.Outcome.Kind != domain.OutcomeHandoff || handoffReason(t, res.Outcome.Data.Data) != "missing" || resumes(f.read("call-2")) != "" {
		t.Fatalf("%+v\n%s", res.Outcome, f.read("call-2"))
	}
}

// TestSupersededTurnKeepsTheNewerThread: a turn that ends after a later
// attempt, or a later epoch of its own attempt on another host, recorded
// the Work's thread leaves that record alone and still has its result. The
// control: with nothing newer it records its own.
func TestSupersededTurnKeepsTheNewerThread(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		id      string
		attempt uint32
		epoch   uint64
		want    string
	}{{"nothing newer", "", 0, 0, "conversation-1"}, {"a later attempt", "exec-s-2", 2, 1, "conversation-2"}, {"a later epoch", "exec-s-1", 1, 2, "conversation-2"}} {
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
				f.set("conversation", "conversation-2")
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
