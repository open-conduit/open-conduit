package conformance

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// longText is n bytes of text that doesn't compress, as an index that
// compresses its entries would otherwise hold more of it.
func longText(seed string, n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		sum := sha256.Sum256(fmt.Appendf(nil, "%s/%d", seed, i))
		b.WriteString(hex.EncodeToString(sum[:]))
	}
	return b.String()[:n]
}

// nested is a payload of depth arrays.
func nested(depth int) domain.Payload {
	return domain.Payload{Schema: "test.nested.v1", Data: []byte(strings.Repeat("[", depth) + strings.Repeat("]", depth))}
}

// boundedInput: every backend takes identifiers, keys and payloads up to
// the same bounds (storage.MaxTextBytes, MaxWorkIDBytes, MaxPayloadDepth,
// #1162) and refuses what is past them with ErrInvalid, before it could
// abort the transaction. The widest records a bound allows fit every index.
func boundedInput(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	long := func(seed string, over int) string { return longText(seed, storage.MaxTextBytes+over) }
	deep := func(over int) domain.Payload { return nested(storage.MaxPayloadDepth + over) }
	// Each write is made at its bound and one past it.
	writes := []struct {
		what  string
		write func(tx storage.Tx, over int) error
	}{
		{"an event source and delivery ID", func(tx storage.Tx, over int) error {
			e := event("long-delivery", c.Now())
			e.Source, e.DeliveryID = long("source", 0), long("delivery", over)
			_, _, err := tx.AcceptEvent(e)
			return err
		}},
		{"an event ID", func(tx storage.Tx, over int) error {
			_, _, err := tx.AcceptEvent(event(domain.ID(long("event", over)), c.Now()))
			return err
		}},
		{"an event's correlation key", func(tx storage.Tx, over int) error {
			e := event("long-key", c.Now())
			e.CorrelationKey = &domain.CorrelationKey{Source: long("key source", 0), ExternalID: long("key", over)}
			_, _, err := tx.AcceptEvent(e)
			return err
		}},
		{"a Work's correlation key", func(tx storage.Tx, over int) error {
			return tx.PutWork(domain.Work{ID: "long-key", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady,
				CorrelationKeys: []domain.CorrelationKey{{Source: long("work key source", 0), ExternalID: long("work key", over)}}}, 0)
		}},
		{"a Work ID, with an attempt's made from it", func(tx storage.Tx, over int) error {
			id := domain.ID(longText("work", storage.MaxWorkIDBytes+over))
			if err := tx.PutWork(domain.Work{ID: id, Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady}, 0); err != nil {
				return err
			}
			return tx.PutExecution(domain.Execution{ID: id + "/attempt/1", WorkID: id, ExecutorBinding: "shell", Attempt: 1, State: domain.ExecutionPending, TriggerID: "trigger"}, 0)
		}},
		{"a timer ID", func(tx storage.Tx, over int) error {
			return tx.PutTimer(domain.Timer{ID: domain.ID(long("timer", over)), FireAt: c.Now().Add(time.Hour), Event: event("long-timer", c.Now())}, 0)
		}},
		{"a KV namespace", func(tx storage.Tx, over int) error {
			return tx.Put(long("namespace", over), long("kv", 0), []byte("v"))
		}},
		{"a KV key", func(tx storage.Tx, over int) error {
			return tx.Put(long("key namespace", 0), long("kv key", over), []byte("v"))
		}},
		{"an event payload's depth", func(tx storage.Tx, over int) error {
			e := event("deep", c.Now())
			e.Data = deep(over)
			_, _, err := tx.AcceptEvent(e)
			return err
		}},
		{"a Work context's depth", func(tx storage.Tx, over int) error {
			return tx.PutWork(domain.Work{ID: "deep", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady, Context: deep(over)}, 0)
		}},
		{"a timer payload's depth", func(tx storage.Tx, over int) error {
			e := event("deep-timer", c.Now())
			e.Data = deep(over)
			return tx.PutTimer(domain.Timer{ID: "deep", FireAt: c.Now().Add(time.Hour), Event: e}, 0)
		}},
		{"a Scope config's depth", func(tx storage.Tx, over int) error {
			return tx.PutScope(domain.Scope{ID: "deep", Name: "deep", Config: deep(over)}, 0)
		}},
		{"a binding config's depth", func(tx storage.Tx, over int) error {
			return tx.PutScope(domain.Scope{ID: "deep-binding", Name: "deep", Bindings: []domain.Binding{{Name: "shell", Executor: "shell", Config: deep(over)}}}, 0)
		}},
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		for _, w := range writes {
			if err := w.write(tx, 1); !errors.Is(err, storage.ErrInvalid) {
				return fmt.Errorf("%s past its bound: got %v, want %v", w.what, err, storage.ErrInvalid)
			}
		}
		// Brackets in a string nest nothing.
		e := event("quoted", c.Now())
		e.Data = domain.Payload{Schema: "test.quoted.v1", Data: []byte(`{"text":"\"` + strings.Repeat("[{", storage.MaxPayloadDepth) + `"}`)}
		if _, _, err := tx.AcceptEvent(e); err != nil {
			return fmt.Errorf("a payload with brackets in its text: %w", err)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("bounded input: %w", err)
	}
	// The refusals left the transaction to commit, and each bound itself is
	// taken, in a transaction of its own so a failure names its write.
	for _, w := range writes {
		if err := transact(s, c, func(tx storage.Tx) error { return w.write(tx, 0) }); err != nil {
			return fmt.Errorf("bounded input: %s at its bound: %w", w.what, err)
		}
	}
	return transact(s, c, func(tx storage.Tx) error {
		if _, err := tx.Event("quoted"); err != nil {
			return fmt.Errorf("bounded input: a write after the refusals was not kept: %w", err)
		}
		// What is stored can be written again.
		w, err := tx.Work("deep")
		if err != nil {
			return err
		}
		w.State = domain.WorkCancelled
		return tx.PutWork(w, w.Revision)
	})
}
