package sqlite

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

func deepPayload(depth int) domain.Payload {
	return domain.Payload{Schema: "test.deep.v1", Data: []byte(strings.Repeat("[", depth) + strings.Repeat("]", depth))}
}

// What SQLite stored past the bounds before writes had any (#1162) stays
// usable: the Work that carries it can be updated, its Event redelivered
// and its KV entry written. Only new input is refused.
func TestStoredInputPastTheBoundsStaysUsable(t *testing.T) {
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "conduit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	g := storage.Guard{Now: now}
	long, deep := strings.Repeat("k", storage.MaxTextBytes+1), deepPayload(storage.MaxPayloadDepth+1)
	key := domain.CorrelationKey{Source: "test", ExternalID: long}
	legacy := domain.Event{ID: "legacy", Type: "test.changed.v1", Source: "test", DeliveryID: long, CorrelationKey: &key, OccurredAt: now, ReceivedAt: now, Data: deep}
	id := domain.ID(long)
	// Written as an older build did: past storage.CheckText.
	if err := s.transactOwn(ctx, g, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "scope", Name: "scope", Config: deep}, 0); err != nil {
			return err
		}
		if err := tx.PutWork(domain.Work{ID: id, Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady, Context: deep, CorrelationKeys: []domain.CorrelationKey{key}}, 0); err != nil {
			return err
		}
		if _, _, err := tx.AcceptEvent(legacy); err != nil {
			return err
		}
		return tx.Put("test.kv", long, []byte("1"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Transact(ctx, g, func(tx storage.Tx) error {
		w, err := tx.WorkByCorrelation(key)
		if err != nil {
			return err
		}
		changed := w
		changed.Context = deepPayload(storage.MaxPayloadDepth + 2)
		if err := tx.PutWork(changed, w.Revision); !errors.Is(err, storage.ErrInvalid) {
			t.Errorf("a new context too deep on a stored Work: %v, want ErrInvalid", err)
		}
		w.State = domain.WorkCancelled
		if err := tx.PutWork(w, w.Revision); err != nil {
			t.Errorf("cancel a Work stored past the bounds: %v", err)
		}
		if _, added, err := tx.AcceptEvent(legacy); err != nil || added {
			t.Errorf("redelivery of an Event stored past the bounds: added %v, %v; want a duplicate", added, err)
		}
		if err := tx.Put("test.kv", long, []byte("2")); err != nil {
			t.Errorf("write a stored key past the bound: %v", err)
		}
		scope, err := tx.Scope("scope")
		if err != nil {
			return err
		}
		scope.Name = "renamed"
		if err := tx.PutScope(scope, scope.Revision); err != nil {
			t.Errorf("rename a Scope stored past the bounds: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A record another backend stored deeper than SQLite's JSON functions can
// read is refused, named, before the import leaves anything; one at the
// limit of what they read is imported.
func TestImportRefusesJSONDeeperThanSQLiteReads(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	dump := func(depth int) storage.Dump {
		e := domain.AcceptedEvent{Sequence: 1, Event: domain.Event{ID: "deep", Type: "test.changed.v1", Source: "test", DeliveryID: "deep", OccurredAt: now, ReceivedAt: now, Data: deepPayload(depth)}}
		return func(emit func(storage.Record) error) error {
			if err := emit(storage.Record{Counters: &storage.Counters{Sequence: 1}}); err != nil {
				return err
			}
			return emit(storage.Record{Event: &e})
		}
	}
	// The record nests its payload three deep.
	const most = maxJSONDepth - 3
	destination := filepath.Join(t.TempDir(), "conduit.db")
	err := Backend.(storage.Importer).Import(context.Background(), destination, now, dump(most+1))
	if !errors.Is(err, storage.ErrInvalid) || !strings.Contains(err.Error(), `event "deep"`) {
		t.Fatalf("import of an Event too deep: %v; want ErrInvalid naming it", err)
	}
	if _, err := os.Stat(destination); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the refused import left state: %v", err)
	}
	if err := Backend.(storage.Importer).Import(context.Background(), destination, now, dump(most)); err != nil {
		t.Fatalf("import of the deepest Event SQLite reads: %v", err)
	}
}
