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

// TestFinishFirstCounts: which Work counts as started and which waits, over
// child scopes, child Work, standing Work and jobs; and what the claim of
// each started Work leaves counted.
func TestFinishFirstCounts(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC)
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	seq := uint64(0)
	put := func(tx storage.Tx, w domain.Work, binding string, ran ...string) error {
		w.State = domain.WorkReady
		if w.Kind == "" {
			w.Kind = "fixture.work"
		}
		if err := tx.PutWork(w, 0); err != nil {
			return err
		}
		for i, executor := range ran {
			x := domain.Execution{ID: w.ID + "/attempt/" + domain.ID(rune('1'+i)), WorkID: w.ID, Attempt: uint32(i + 1), State: domain.ExecutionPending, Executor: executor, ExecutorBinding: binding, TriggerID: "e"}
			if err := tx.PutExecution(x, 0); err != nil {
				return err
			}
			x, err := tx.Execution(x.ID)
			if err != nil {
				return err
			}
			x.State = domain.ExecutionCancelled
			if err = tx.PutExecution(x, x.Revision); err != nil {
				return err
			}
		}
		seq++
		return putJSON(tx, queueNamespace, queueKey(w.ID, seq), QueuedInput{EventID: "e", Sequence: seq, Binding: binding})
	}
	if err = db.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		bindings := []domain.Binding{{Name: "coder", Executor: "agent"}, {Name: "job", Executor: "shell"}}
		for _, s := range []domain.Scope{{ID: "app", Name: "app", Bindings: bindings}, {ID: "app-a", Name: "a", ParentID: "app"}, {ID: "app-b", Name: "b", ParentID: "app"}, {ID: "app-off", Name: "off", ParentID: "app"}, {ID: "other", Name: "other", Bindings: bindings}} {
			if err := tx.PutScope(s, 0); err != nil {
				return err
			}
		}
		if _, _, err := tx.AcceptEvent(domain.Event{ID: "e", Type: "fixture.changed", Source: "fixture", DeliveryID: "e", OccurredAt: now, ReceivedAt: now}); err != nil {
			return err
		}
		for _, w := range []struct {
			work    domain.Work
			binding string
			ran     []string
		}{
			{domain.Work{ID: "new", ScopeID: "app"}, "coder", nil},
			{domain.Work{ID: "new-a", ScopeID: "app-a"}, "coder", nil},
			{domain.Work{ID: "new-b", ScopeID: "app-b"}, "coder", nil},
			{domain.Work{ID: "new-other", ScopeID: "other"}, "coder", nil},
			{domain.Work{ID: "new-job", ScopeID: "app"}, "job", nil},
			{domain.Work{ID: "new-standing", ScopeID: "app", Kind: "fixture.standing"}, "coder", nil},
			{domain.Work{ID: "new-gone", ScopeID: "app"}, "gone", nil},
			{domain.Work{ID: "new-held", ScopeID: "app"}, "coder", nil},
			// Its hold job ran; its first turn hasn't.
			{domain.Work{ID: "after-job", ScopeID: "app"}, "coder", []string{"shell"}},
			{domain.Work{ID: "started", ScopeID: "app-a"}, "coder", []string{"agent"}},
			{domain.Work{ID: "started-then-job", ScopeID: "app"}, "coder", []string{"agent", "shell"}},
			{domain.Work{ID: "child", ScopeID: "app", ParentID: "started"}, "coder", nil},
			{domain.Work{ID: "standing-child", ScopeID: "app", ParentID: "new-standing"}, "coder", nil},
			{domain.Work{ID: "started-other", ScopeID: "other"}, "coder", []string{"agent"}},
			// Its scope is disabled, so it can't catch up and holds nothing up.
			{domain.Work{ID: "started-off", ScopeID: "app-off"}, "coder", []string{"agent"}},
		} {
			if err := put(tx, w.work, w.binding, w.ran...); err != nil {
				return err
			}
		}
		if err := SyncScopeStatesInTx(tx, map[domain.ID]bool{"app": true, "app-a": true, "app-b": true, "app-off": false, "other": true}); err != nil {
			return err
		}
		return putJSON(tx, holdNamespace, identity("new-held"), Hold{Reason: "held"})
	}); err != nil {
		t.Fatal(err)
	}
	read := func(scopes map[domain.ID]bool) *StartOrder {
		t.Helper()
		s := &Scheduler{store: db, now: func() time.Time { return now }, options: SchedulerOptions{FinishFirst: scopes, ExecutorPools: map[string]string{"shell": "jobs"}, WorkKinds: map[string]WorkKindPolicy{"fixture.standing": {Standing: true}}}}
		var order *StartOrder
		if err := storage.View(ctx, db, now, func(tx storage.Tx) error {
			works, err := tx.LiveWorks()
			if err != nil {
				return err
			}
			order, err = s.StartOrderInTx(tx, works)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return order
	}
	want := func(when string, o *StartOrder, behind map[domain.ID]int) {
		t.Helper()
		for _, id := range o.Ready {
			if got := o.Behind(id); got != behind[id] {
				t.Errorf("%s: %s is behind %d, want %d", when, id, got, behind[id])
			}
		}
	}
	want("off", read(nil), nil)
	// Three started: "started", "started-then-job" and "child".
	o := read(map[domain.ID]bool{"app": true, "app-a": true})
	want("on", o, map[domain.ID]int{"new": 3, "new-a": 3, "new-b": 3, "after-job": 3})
	want("in one child scope", read(map[domain.ID]bool{"app-a": true}), map[domain.ID]int{"new-a": 1})

	o.Settle("started-then-job", nil)
	o.Settle("child", ErrNotEligible)
	want("one claimed, one refused", o, map[domain.ID]int{"new": 1, "new-a": 1, "new-b": 1, "after-job": 1})
	o.Settle("new", nil) // New Work's own claim counts for nothing.
	// The full scope keeps out only what is in it.
	o.Settle("started", &CapacityError{Pool: "scope", Scope: "app-a", Running: 1, Max: 1})
	want("one behind its own scope's limit", o, map[domain.ID]int{"new-a": 1})

	o = read(map[domain.ID]bool{"app": true})
	o.Settle("started", &CapacityError{Pool: GlobalPool, Running: 1, Max: 1})
	o.Settle("started", nil) // Each claim counts once.
	want("no slot free", o, map[domain.ID]int{"new": 3, "new-a": 3, "new-b": 3, "after-job": 3})
}
