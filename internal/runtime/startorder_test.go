package runtime

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// TestStartOrder: ready Work starts by its oldest unread input, after what
// StartFirst names by scope (descendants included), binding or both. Idle
// Work and Work that isn't ready are kept out, as is held Work and Work with
// an open terminal, though the oldest input of all is theirs. Those are in the
// same order among themselves.
func TestStartOrder(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC)
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	put := func(tx storage.Tx, id, scope domain.ID, binding string, state domain.WorkState, inputs ...uint64) error {
		if err := tx.PutWork(domain.Work{ID: id, ScopeID: scope, Kind: "fixture.work", State: domain.WorkReady}, 0); err != nil {
			return err
		}
		if state != domain.WorkReady {
			w, err := tx.Work(id)
			if err != nil {
				return err
			}
			w.State = state
			if err = tx.PutWork(w, w.Revision); err != nil {
				return err
			}
		}
		for _, seq := range inputs {
			if err := putJSON(tx, queueNamespace, queueKey(id, seq), QueuedInput{EventID: "e", Sequence: seq, Binding: binding}); err != nil {
				return err
			}
		}
		return nil
	}
	if err = db.Transact(ctx, storage.Guard{Now: now}, func(tx storage.Tx) error {
		for _, s := range []domain.Scope{{ID: "app", Name: "app"}, {ID: "bot", Name: "bot"}, {ID: "bot-app", Name: "bot-app", ParentID: "bot"}, {ID: "off", Name: "off"}} {
			if err := tx.PutScope(s, 0); err != nil {
				return err
			}
		}
		for _, w := range []struct {
			id, scope domain.ID
			binding   string
			state     domain.WorkState
			inputs    []uint64
		}{
			{"a-new", "app", "coder", domain.WorkReady, []uint64{9}},
			{"b-review", "app", "reviewer", domain.WorkReady, []uint64{8}},
			{"c-bot", "bot-app", "reviewer", domain.WorkReady, []uint64{7}},
			{"d-idle", "app", "coder", domain.WorkReady, nil},
			{"e-running", "app", "coder", domain.WorkRunning, []uint64{1}},
			// Its newest input is the newest of all; its oldest decides.
			{"z-old", "app", "coder", domain.WorkReady, []uint64{10, 2}},
			{"f-held", "bot", "reviewer", domain.WorkReady, []uint64{1}},
			{"g-terminal", "app", "coder", domain.WorkReady, []uint64{1}},
			{"h-held-idle", "app", "coder", domain.WorkReady, nil},
			{"i-held-first", "app", "reviewer", domain.WorkReady, []uint64{0}},
			{"j-off", "off", "coder", domain.WorkReady, []uint64{0}},
			{"k-off-held", "off", "coder", domain.WorkReady, []uint64{0}},
		} {
			if err := put(tx, w.id, w.scope, w.binding, w.state, w.inputs...); err != nil {
				return err
			}
		}
		for _, id := range []string{"f-held", "h-held-idle", "i-held-first", "k-off-held"} {
			if err := putJSON(tx, holdNamespace, identity(id), Hold{Reason: "held", Kind: HoldKindCapacity}); err != nil {
				return err
			}
		}
		if err := SyncScopeStatesInTx(tx, map[domain.ID]bool{"app": true, "bot": true, "bot-app": true, "off": false}); err != nil {
			return err
		}
		return putJSON(tx, terminalNamespace, identity("g-terminal"), TerminalSession{})
	}); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		first []StartFirst
		want  []domain.ID
		held  []domain.ID
	}{
		"oldest first":       {nil, []domain.ID{"z-old", "c-bot", "b-review", "a-new"}, []domain.ID{"i-held-first", "f-held", "g-terminal"}},
		"a scope's tree":     {[]StartFirst{{Scope: "bot"}}, []domain.ID{"c-bot", "z-old", "b-review", "a-new"}, []domain.ID{"f-held", "i-held-first", "g-terminal"}},
		"a binding":          {[]StartFirst{{Binding: "reviewer"}}, []domain.ID{"c-bot", "b-review", "z-old", "a-new"}, []domain.ID{"i-held-first", "f-held", "g-terminal"}},
		"both must match":    {[]StartFirst{{Scope: "app", Binding: "reviewer"}}, []domain.ID{"b-review", "z-old", "c-bot", "a-new"}, []domain.ID{"i-held-first", "f-held", "g-terminal"}},
		"entries are ranked": {[]StartFirst{{Scope: "app", Binding: "reviewer"}, {Scope: "bot"}}, []domain.ID{"b-review", "c-bot", "z-old", "a-new"}, []domain.ID{"i-held-first", "f-held", "g-terminal"}},
	} {
		s := &Scheduler{store: db, now: func() time.Time { return now }, options: SchedulerOptions{StartFirst: c.first}}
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
		if want := []domain.ID{"j-off", "k-off-held"}; !slices.Equal(order.Inactive, want) {
			t.Errorf("%s: in a disabled scope %v, want %v", name, order.Inactive, want)
		}
		if !slices.Equal(order.Ready, c.want) || !slices.Equal(order.Idle, []domain.ID{"d-idle", "h-held-idle"}) || !slices.Equal(order.Held, c.held) {
			t.Errorf("%s: ready %v, want %v; idle %v; held %v, want %v", name, order.Ready, c.want, order.Idle, order.Held, c.held)
		}
	}
}
