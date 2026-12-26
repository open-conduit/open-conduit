package runtime

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// TestFinishingTurn: a turn is a finishing one only where a scope has slots
// for it, every unread input is finishing news, and the latest attempt handed
// back. Work that has never had a turn, or whose last one failed or was
// stopped with its work undone, has more to do whatever the news.
func TestFinishingTurn(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC)
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	news, more := QueuedInput{Finishing: true}, QueuedInput{}
	type ran struct {
		executor string
		state    domain.ExecutionState
	}
	handed := []ran{{"agent", domain.ExecutionHandoff}}
	cases := []struct {
		name   domain.ID
		ran    []ran
		inputs []QueuedInput
		want   bool
	}{
		{"handed-back", handed, []QueuedInput{news}, true},
		{"two-news", handed, []QueuedInput{news, news}, true},
		{"completed", []ran{{"agent", domain.ExecutionCompleted}}, []QueuedInput{news}, true},
		{"parked", []ran{{"agent", domain.ExecutionParked}}, []QueuedInput{news}, true},
		{"handed-back-since", []ran{{"agent", domain.ExecutionFailed}, {"agent", domain.ExecutionHandoff}}, []QueuedInput{news}, true},
		{"new", nil, []QueuedInput{news}, false},
		{"after-its-hold", []ran{{"shell", domain.ExecutionCompleted}}, []QueuedInput{news}, false},
		{"more-to-do", handed, []QueuedInput{more}, false},
		{"more-as-well", handed, []QueuedInput{news, more}, false},
		{"nothing-unread", handed, nil, false},
		{"failed", []ran{{"agent", domain.ExecutionHandoff}, {"agent", domain.ExecutionFailed}}, []QueuedInput{news}, false},
		{"stopped", []ran{{"agent", domain.ExecutionCancelled}}, []QueuedInput{news}, false},
	}
	if err = db.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "app", Name: "app"}, 0); err != nil {
			return err
		}
		if _, _, err := tx.AcceptEvent(domain.Event{ID: "e", Type: "fixture.changed", Source: "fixture", DeliveryID: "e", OccurredAt: now, ReceivedAt: now}); err != nil {
			return err
		}
		for _, c := range cases {
			if err := tx.PutWork(domain.Work{ID: c.name, ScopeID: "app", Kind: "fixture.work", State: domain.WorkReady}, 0); err != nil {
				return err
			}
			for i, r := range c.ran {
				id := c.name + "/attempt/" + domain.ID(rune('1'+i))
				if err := tx.PutExecution(domain.Execution{ID: id, WorkID: c.name, Attempt: uint32(i + 1), State: domain.ExecutionPending, Executor: r.executor, ExecutorBinding: "coder", TriggerID: "e"}, 0); err != nil {
					return err
				}
				if r.state != domain.ExecutionCancelled {
					if _, err := tx.Claim(id, "test", time.Hour); err != nil {
						return err
					}
				}
				x, err := tx.Execution(id)
				if err != nil {
					return err
				}
				x.State = r.state
				switch x.State {
				case domain.ExecutionCancelled:
				case domain.ExecutionParked:
					x.Outcome = &domain.Outcome{Kind: domain.OutcomeWaiting}
				default:
					x.Outcome = &domain.Outcome{Kind: domain.OutcomeKind(x.State)}
				}
				if err = tx.PutExecution(x, x.Revision); err != nil {
					return err
				}
				w, err := tx.Work(c.name)
				if err != nil {
					return err
				}
				w.State = domain.WorkReady
				if err = tx.PutWork(w, w.Revision); err != nil {
					return err
				}
			}
			for i, in := range c.inputs {
				in.EventID, in.Sequence, in.Binding = "e", uint64(i+1), "coder"
				if err := putJSON(tx, queueNamespace, queueKey(c.name, in.Sequence), in); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, slots := range []map[domain.ID]int{{"app": 1}, {"parent": 1}, {"other": 1}, nil} {
		s := &Scheduler{store: db, now: func() time.Time { return now }, options: SchedulerOptions{FinishingSlots: slots, ExecutorPools: map[string]string{"shell": "jobs"}}}
		if err := storage.View(ctx, db, now, func(tx storage.Tx) error {
			for _, c := range cases {
				w, err := tx.Work(c.name)
				if err != nil {
					return err
				}
				got, err := s.finishingTurnInTx(tx, w, []domain.ID{"app", "parent"})
				if err != nil {
					return err
				}
				if want := c.want && (slots["app"] > 0 || slots["parent"] > 0); got != want {
					t.Errorf("%s with slots %v: %v, want %v", c.name, slots, got, want)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// TestFinishingSlotsOfNestedScopes: each scope's limit holds with its own
// slots, so a child's hard limit isn't loosened by its parent's.
func TestFinishingSlotsOfNestedScopes(t *testing.T) {
	s := &Scheduler{options: SchedulerOptions{GlobalLimit: 8, ScopeLimits: map[domain.ID]int{"parent": 2, "hard": 1}, FinishingSlots: map[domain.ID]int{"parent": 1}}}
	slots := func(chains ...[]domain.ID) map[domain.ID]heldSlot {
		out := map[domain.ID]heldSlot{}
		for i, chain := range chains {
			id := domain.ID(rune('a' + i))
			out[id] = heldSlot{work: "work/" + id, executor: "agent", chain: chain}
		}
		return out
	}
	hard, open := []domain.ID{"hard", "parent"}, []domain.ID{"open", "parent"}
	for _, c := range []struct {
		name      string
		held      map[domain.ID]heldSlot
		chain     []domain.ID
		finishing bool
		used      domain.ID
		full      domain.ID
	}{
		{"room", slots(open), open, true, "", ""},
		{"the parent is full", slots(open, open), open, false, "", "parent"},
		{"to finish, past the parent's limit", slots(open, open), open, true, "parent", ""},
		{"its slots are taken too", slots(open, open, open), open, true, "", "parent"},
		{"a child with no slots is full", slots(hard), hard, true, "", "hard"},
	} {
		used, err := s.capacityFor(c.held, "work/new", c.chain, "agent", "", c.finishing)
		var full domain.ID
		if e, ok := err.(*CapacityError); ok {
			full = e.Scope
		} else if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if used != c.used || full != c.full {
			t.Errorf("%s: slot of %q, full %q, want %q and %q", c.name, used, full, c.used, c.full)
		}
	}
}
