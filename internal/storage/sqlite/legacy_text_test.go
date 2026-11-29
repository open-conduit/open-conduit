package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Text SQLite stored before identifiers had to be valid (#935) stays
// usable: the Work that carries it can still be finished, the Event that
// carries it redelivered, and the KV namespace named by it read and
// written. Only new text is refused.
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
		return tx.Put(ns, "cursor", []byte("1"))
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
