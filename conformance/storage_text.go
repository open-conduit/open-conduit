package conformance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// identifierText: identifiers and keys are UTF-8 with no NUL byte, in every
// backend (storage.ValidText, #935). A call that carries one that isn't,
// whether it writes or reads, is refused with ErrInvalid, and the refusal
// leaves the transaction usable: a later write in it commits, and nothing
// the refused call carried is kept. A shared backend that can't store such
// text must refuse it before the server does, since a failed statement
// would abort the whole transaction. Free text keeps every byte: a name,
// display text, a payload, a KV key and value.
func identifierText(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	for _, bad := range []struct{ name, text string }{{"a NUL byte", "bad\x00text"}, {"bytes that aren't UTF-8", "bad\xfftext"}} {
		badID := domain.ID(bad.text)
		withEvent := func(change func(*domain.Event)) domain.Event {
			e := event("refused", c.Now())
			change(&e)
			return e
		}
		key := &domain.CorrelationKey{Source: "test", ExternalID: bad.text}
		work := domain.Work{ID: "refused", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady}
		calls := []struct {
			what string
			call func(storage.Tx) error
		}{
			{"an event ID", func(tx storage.Tx) error {
				_, _, err := tx.AcceptEvent(withEvent(func(e *domain.Event) { e.ID = badID }))
				return err
			}},
			{"an event source", func(tx storage.Tx) error {
				_, _, err := tx.AcceptEvent(withEvent(func(e *domain.Event) { e.Source = bad.text }))
				return err
			}},
			{"a delivery ID", func(tx storage.Tx) error {
				_, _, err := tx.AcceptEvent(withEvent(func(e *domain.Event) { e.DeliveryID = bad.text }))
				return err
			}},
			{"an event type", func(tx storage.Tx) error {
				_, _, err := tx.AcceptEvent(withEvent(func(e *domain.Event) { e.Type = bad.text }))
				return err
			}},
			{"an event's correlation key", func(tx storage.Tx) error {
				_, _, err := tx.AcceptEvent(withEvent(func(e *domain.Event) { e.CorrelationKey = key }))
				return err
			}},
			{"a Work ID", func(tx storage.Tx) error { w := work; w.ID = badID; return tx.PutWork(w, 0) }},
			{"a Work kind", func(tx storage.Tx) error { w := work; w.Kind = bad.text; return tx.PutWork(w, 0) }},
			{"a Work's correlation key", func(tx storage.Tx) error {
				w := work
				w.CorrelationKeys = []domain.CorrelationKey{*key}
				return tx.PutWork(w, 0)
			}},
			{"a Scope ID", func(tx storage.Tx) error { return tx.PutScope(domain.Scope{ID: badID, Name: "refused"}, 0) }},
			{"a timer's event source", func(tx storage.Tx) error {
				return tx.PutTimer(domain.Timer{ID: "refused", FireAt: c.Now().Add(time.Hour), Event: withEvent(func(e *domain.Event) { e.Source = bad.text })}, 0)
			}},
			{"a KV namespace", func(tx storage.Tx) error { return tx.Put("test.kv."+bad.text, "key", []byte("v")) }},
			{"a lease owner", func(tx storage.Tx) error { _, err := tx.Claim("execution", bad.text, time.Minute); return err }},
			{"a read by event ID", func(tx storage.Tx) error { _, err := tx.Event(badID); return err }},
			{"a read by delivery", func(tx storage.Tx) error { _, err := tx.EventByDelivery("test", bad.text); return err }},
			{"a read by Work ID", func(tx storage.Tx) error { _, err := tx.Work(badID); return err }},
			{"a read by correlation", func(tx storage.Tx) error { _, err := tx.WorkByCorrelation(*key); return err }},
			{"a Work query by kind", func(tx storage.Tx) error { _, err := tx.QueryWorks(storage.WorkQuery{Kind: bad.text}); return err }},
			{"a read of events by type", func(tx storage.Tx) error { _, err := tx.TypeEvents(bad.text, nil, 0, 0); return err }},
			{"a KV read", func(tx storage.Tx) error { _, err := tx.Get("test.kv."+bad.text, "key"); return err }},
			{"a KV list", func(tx storage.Tx) error { _, err := tx.List("test.kv."+bad.text, ""); return err }},
			{"the artifact holders of an ID", func(tx storage.Tx) error { _, err := tx.ArtifactHolders(bad.text); return err }},
		}
		if err := transact(s, c, func(tx storage.Tx) error {
			for _, k := range calls {
				if err := k.call(tx); !errors.Is(err, storage.ErrInvalid) {
					return fmt.Errorf("identifier text: %s with %s: got %v, want %v", k.what, bad.name, err, storage.ErrInvalid)
				}
			}
			// The refusals left the transaction usable.
			return tx.Put("test.kv", "after "+bad.name, []byte("kept"))
		}); err != nil {
			return fmt.Errorf("identifier text: the transaction after refusing %s: %w", bad.name, err)
		}
		if err := storage.View(context.Background(), s, c.Now(), func(tx storage.Tx) error {
			if v, err := tx.Get("test.kv", "after "+bad.name); err != nil || string(v) != "kept" {
				return fmt.Errorf("identifier text: a write after refusing %s was not kept: %q, %v", bad.name, v, err)
			}
			if _, err := tx.Work("refused"); !errors.Is(err, storage.ErrNotFound) {
				return fmt.Errorf("identifier text: a Work refused for %s was kept: %v", bad.name, err)
			}
			if _, err := tx.Event("refused"); !errors.Is(err, storage.ErrNotFound) {
				return fmt.Errorf("identifier text: an Event refused for %s was kept: %v", bad.name, err)
			}
			// A View refuses the same text a Transact does.
			if _, err := tx.Work(badID); !errors.Is(err, storage.ErrInvalid) {
				return fmt.Errorf("identifier text: a view's read by a Work ID with %s: got %v, want %v", bad.name, err, storage.ErrInvalid)
			}
			return nil
		}); err != nil {
			return err
		}
		lease := domain.LeaseRef{ExecutionID: "execution", Owner: bad.text, Epoch: 1}
		if err := s.Transact(context.Background(), storage.Guard{Now: c.Now(), Lease: &lease}, func(storage.Tx) error { return nil }); !errors.Is(err, storage.ErrInvalid) {
			return fmt.Errorf("identifier text: a guard whose lease owner has %s: got %v, want %v", bad.name, err, storage.ErrInvalid)
		}
	}

	// Free text keeps every byte, a NUL and bytes that aren't UTF-8 among
	// them where its encoding can carry them.
	const name, title = "scope\x00name", "title\x00here"
	key, value := "key\x00\xff", []byte("value\x00\xff")
	data := []byte(`{"text":"a\u0000b"}`)
	if err := transact(s, c, func(tx storage.Tx) error {
		if err := tx.PutScope(domain.Scope{ID: "free", Name: name}, 0); err != nil {
			return fmt.Errorf("free text: a scope name with a NUL: %w", err)
		}
		if err := tx.PutWork(domain.Work{ID: "free", Kind: "test.objective", ScopeID: "scope", State: domain.WorkReady, Display: &domain.WorkDisplay{Title: title}}, 0); err != nil {
			return fmt.Errorf("free text: a Work title with a NUL: %w", err)
		}
		e := event("free", c.Now())
		e.Data = domain.Payload{Schema: "test.free.v1", Data: data}
		if _, _, err := tx.AcceptEvent(e); err != nil {
			return fmt.Errorf("free text: a payload with a NUL: %w", err)
		}
		if err := tx.Put("test.kv", key, value); err != nil {
			return fmt.Errorf("free text: a KV key and value with a NUL and bytes that aren't UTF-8: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	return storage.View(context.Background(), s, c.Now(), func(tx storage.Tx) error {
		if sc, err := tx.Scope("free"); err != nil || sc.Name != name {
			return fmt.Errorf("free text: scope name %q, %v; want %q", sc.Name, err, name)
		}
		if w, err := tx.Work("free"); err != nil || w.Display == nil || w.Display.Title != title {
			return fmt.Errorf("free text: Work display %+v, %v; want title %q", w.Display, err, title)
		}
		if a, err := tx.Event("free"); err != nil || !bytes.Equal(a.Event.Data.Data, data) {
			return fmt.Errorf("free text: payload %s, %v; want %s", a.Event.Data.Data, err, data)
		}
		if v, err := tx.Get("test.kv", key); err != nil || !bytes.Equal(v, value) {
			return fmt.Errorf("free text: KV value %q, %v; want %q", v, err, value)
		}
		return nil
	})
}
