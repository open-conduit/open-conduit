package sqlite

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Text SQLite stored before identifiers had to be valid (#935) stays
// usable: the Work that carries it can still be finished, new Events,
// Waits and Timers can copy its key, the Event that carries it can be
// redelivered, and the KV namespace named by it read and written. Only new
// text is refused.
func TestStoredInvalidTextStaysUsable(t *testing.T) {
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	g := storage.Guard{Now: now}
	key := domain.CorrelationKey{Source: "test", ExternalID: "thread\x00one"}
	const ns = "ext.checkpoints\x00a"
	legacy := domain.Event{ID: "legacy", Type: "test.changed.v1", Source: "test", DeliveryID: "delivery\x00one", CorrelationKey: &key, OccurredAt: now, ReceivedAt: now}
	// Written as an older build did: past storage.CheckText.
	if err := s.transactOwn(ctx, g, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "scope", Name: "scope"}, 0); err != nil {
			return err
		}
		if err := tx.PutWork(domain.Work{ID: "work", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady, CorrelationKeys: []domain.CorrelationKey{key}}, 0); err != nil {
			return err
		}
		if _, _, err := tx.AcceptEvent(legacy); err != nil {
			return err
		}
		if err := tx.PutExecution(domain.Execution{ID: "execution", WorkID: "work", ExecutorBinding: "shell", Attempt: 1, State: domain.ExecutionPending, TriggerID: "legacy"}, 0); err != nil {
			return err
		}
		return tx.Put(ns, "cursor", []byte("1"))
	}); err != nil {
		t.Fatal(err)
	}
	var lease domain.LeaseRef
	if err := s.transactOwn(ctx, g, func(tx storage.Tx) error {
		var err error
		lease, err = tx.Claim("execution", "owner", time.Hour)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Parked, so the Work can wait on its key.
	if err := s.transactOwn(ctx, storage.Guard{Now: now, Lease: &lease}, func(tx storage.Tx) error {
		x, err := tx.Execution("execution")
		if err != nil {
			return err
		}
		x.State, x.Outcome = domain.ExecutionParked, &domain.Outcome{Kind: domain.OutcomeWaiting}
		if err := tx.PutExecution(x, x.Revision); err != nil {
			return fmt.Errorf("park: %w", err)
		}
		for _, state := range []domain.WorkState{domain.WorkRunning, domain.WorkWaiting} {
			w, err := tx.Work("work")
			if err != nil {
				return err
			}
			w.State = state
			if err := tx.PutWork(w, w.Revision); err != nil {
				return fmt.Errorf("%s: %w", state, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Transact(ctx, g, func(tx storage.Tx) error {
		w, err := tx.WorkByCorrelation(key)
		if err != nil {
			return err
		}
		added := w
		added.CorrelationKeys = append(added.CorrelationKeys, domain.CorrelationKey{Source: "test", ExternalID: "thread\x00two"})
		if err := tx.PutWork(added, w.Revision); !errors.Is(err, storage.ErrInvalid) {
			t.Errorf("a new key with a NUL on a stored Work: %v, want ErrInvalid", err)
		}
		// What the runtime writes for the Work copies its stored key: a
		// turn's turn.ended Event (turnEndedInTx), a Wait on the Work's
		// own key and a Timer whose Event names it.
		ended := domain.Event{ID: "turn-ended", Type: "core.execution.turn.ended", Source: "core.execution", DeliveryID: "turn/1", CorrelationKey: &key, WorkID: "work", ExecutionID: "execution", OccurredAt: now, ReceivedAt: now}
		if _, _, err := tx.AcceptEvent(ended); err != nil {
			t.Errorf("a new Event with the Work's stored key: %v", err)
		}
		if err := tx.PutWait(domain.Wait{State: domain.WaitActive, ID: "wait", WorkID: "work", ExecutionID: "execution", Match: domain.EventMatch{Keys: []domain.CorrelationKey{key}}, AfterSequence: 1}, 0); err != nil {
			t.Errorf("a new Wait on the Work's stored key: %v", err)
		}
		due := ended
		due.ID, due.DeliveryID = "due", "due/1"
		if err := tx.PutTimer(domain.Timer{ID: "timer", FireAt: now.Add(time.Hour), Event: due}, 0); err != nil {
			t.Errorf("a new Timer whose Event has the Work's stored key: %v", err)
		}
		other := ended
		other.ID, other.DeliveryID = "other", "other/1"
		other.CorrelationKey = &domain.CorrelationKey{Source: "test", ExternalID: "thread\x00two"}
		if _, _, err := tx.AcceptEvent(other); !errors.Is(err, storage.ErrInvalid) {
			t.Errorf("a new Event with a key no Work carries: %v, want ErrInvalid", err)
		}
		w.State = domain.WorkCancelled
		if err := tx.PutWork(w, w.Revision); err != nil {
			t.Errorf("cancel a Work whose stored key has a NUL: %v", err)
		}
		if _, added, err := tx.AcceptEvent(legacy); err != nil || added {
			t.Errorf("redelivery of a stored Event with a NUL: added %v, %v; want a duplicate", added, err)
		}
		if v, err := tx.Get(ns, "cursor"); err != nil || string(v) != "1" {
			t.Errorf("read a stored namespace with a NUL: %q, %v", v, err)
		}
		if err := tx.Put(ns, "cursor", []byte("2")); err != nil {
			t.Errorf("write a stored namespace with a NUL: %v", err)
		}
		if err := tx.Put(ns+"b", "cursor", []byte("1")); !errors.Is(err, storage.ErrInvalid) {
			t.Errorf("a new namespace with a NUL: %v, want ErrInvalid", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
