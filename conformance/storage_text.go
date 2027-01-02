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
// backend (storage.ValidText, #935). A write that would introduce text that
// isn't is refused with ErrInvalid, and a read by it, or a write naming a
// record by it, finds nothing. Neither stops the transaction: a later write
// in it commits, and nothing the refused call carried is kept. A shared
// backend that can't store such text must answer before the server sees
// it, since a failed statement would abort the whole transaction. Free
// text keeps every byte: a name, display text, a payload, a KV key and
// value.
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
			{"a Work routed to by a mark", func(tx storage.Tx) error { return tx.MarkRouted("trigger", "work", bad.text) }},
		}
		// A read by such text finds nothing: no record can carry it.
		notFound := func(_ any, err error) error {
			if !errors.Is(err, storage.ErrNotFound) {
				return fmt.Errorf("got %v, want %v", err, storage.ErrNotFound)
			}
			return nil
		}
		empty := func(n int, err error) error {
			if err != nil || n != 0 {
				return fmt.Errorf("got %d, %v; want none", n, err)
			}
			return nil
		}
		erasing := domain.Erasure{By: "operator:alice", At: c.Now()}
		reads := []struct {
			what string
			read func(storage.Tx) error
		}{
			{"an event by ID", func(tx storage.Tx) error { return notFound(tx.Event(badID)) }},
			{"an event by delivery", func(tx storage.Tx) error { return notFound(tx.EventByDelivery("test", bad.text)) }},
			{"a Work by ID", func(tx storage.Tx) error { return notFound(tx.Work(badID)) }},
			{"a Work by correlation", func(tx storage.Tx) error { return notFound(tx.WorkByCorrelation(*key)) }},
			{"an Execution by ID", func(tx storage.Tx) error { return notFound(tx.Execution(badID)) }},
			{"a Wait by ID", func(tx storage.Tx) error { return notFound(tx.Wait(badID)) }},
			{"a Timer by ID", func(tx storage.Tx) error { return notFound(tx.Timer(badID)) }},
			{"a Scope by ID", func(tx storage.Tx) error { return notFound(tx.Scope(badID)) }},
			{"a KV entry", func(tx storage.Tx) error { return notFound(tx.Get("test.kv."+bad.text, "key")) }},
			{"routing an Event by ID", func(tx storage.Tx) error { return notFound(nil, tx.MarkRouted(badID, "work", "matched")) }},
			{"routing to a Work by ID", func(tx storage.Tx) error { return notFound(nil, tx.MarkRouted("trigger", badID, "matched")) }},
			{"retiring an Event by ID", func(tx storage.Tx) error { return notFound(nil, tx.RetireEvent(badID)) }},
			{"erasing an Event by ID", func(tx storage.Tx) error { return notFound(nil, tx.EraseEvent(badID, erasing)) }},
			{"erasing a Work by ID", func(tx storage.Tx) error { return notFound(nil, tx.EraseWork(badID, erasing)) }},
			{"erasing an Execution by ID", func(tx storage.Tx) error { return notFound(nil, tx.EraseExecution(badID, erasing)) }},
			{"erasing a Wait by ID", func(tx storage.Tx) error { return notFound(nil, tx.EraseWait(badID, erasing)) }},
			{"a Work query by kind", func(tx storage.Tx) error {
				w, err := tx.QueryWorks(storage.WorkQuery{Kind: bad.text})
				return empty(len(w), err)
			}},
			{"a Work query by source", func(tx storage.Tx) error {
				w, err := tx.QueryWorks(storage.WorkQuery{Sources: []string{bad.text}})
				return empty(len(w), err)
			}},
			{"a Work count in a scope", func(tx storage.Tx) error { return empty(tx.CountWorks(storage.WorkQuery{Within: []domain.ID{badID}})) }},
			{"events by type", func(tx storage.Tx) error { e, err := tx.TypeEvents(bad.text, nil, 0, 0); return empty(len(e), err) }},
			{"events of a correlation key", func(tx storage.Tx) error {
				e, err := tx.CorrelationEvents(domain.CorrelationKey{Source: "test", ExternalID: bad.text}, 0, 0)
				return empty(len(e), err)
			}},
			{"an event query by key", func(tx storage.Tx) error {
				e, err := tx.QueryEvents(storage.EventQuery{Key: bad.text})
				return empty(len(e), err)
			}},
			{"an event query by source", func(tx storage.Tx) error {
				e, err := tx.QueryEvents(storage.EventQuery{Source: bad.text})
				return empty(len(e), err)
			}},
			{"an event query by scope", func(tx storage.Tx) error {
				e, err := tx.QueryEvents(storage.EventQuery{Within: []domain.ID{badID}})
				return empty(len(e), err)
			}},
			{"a Work query by key", func(tx storage.Tx) error {
				w, err := tx.QueryWorks(storage.WorkQuery{Key: bad.text})
				return empty(len(w), err)
			}},
			{"a Work query by the start of a key", func(tx storage.Tx) error {
				w, err := tx.QueryWorks(storage.WorkQuery{KeyPrefix: *key})
				return empty(len(w), err)
			}},
			{"events of a Work", func(tx storage.Tx) error { e, err := tx.WorkEvents(badID, 0, 0); return empty(len(e), err) }},
			{"events in a scope", func(tx storage.Tx) error {
				e, err := tx.ScopeEvents([]domain.ID{badID}, 0, 0)
				return empty(len(e), err)
			}},
			{"unrouted events of a type", func(tx storage.Tx) error { e, err := tx.UnroutedOfType([]string{bad.text}); return empty(len(e), err) }},
			{"unrouted input by key", func(tx storage.Tx) error {
				e, err := tx.UnroutedInput(storage.InputTarget{Keys: []domain.CorrelationKey{*key}}, 0, 0)
				return empty(len(e), err)
			}},
			{"an attempt query by scope", func(tx storage.Tx) error {
				x, err := tx.QueryExecutions(storage.ExecutionQuery{ScopeID: badID})
				return empty(len(x), err)
			}},
			{"an attempt query within a scope", func(tx storage.Tx) error {
				x, err := tx.QueryExecutions(storage.ExecutionQuery{Within: []domain.ID{badID}})
				return empty(len(x), err)
			}},
			{"an attempt query by state", func(tx storage.Tx) error {
				x, err := tx.QueryExecutions(storage.ExecutionQuery{States: []domain.ExecutionState{domain.ExecutionState(bad.text)}})
				return empty(len(x), err)
			}},
			{"an attempt query by Work", func(tx storage.Tx) error {
				x, err := tx.QueryExecutions(storage.ExecutionQuery{WorkID: badID})
				return empty(len(x), err)
			}},
			{"attempts of a Work", func(tx storage.Tx) error { x, err := tx.ListExecutions(badID); return empty(len(x), err) }},
			{"waits of a Work", func(tx storage.Tx) error { w, err := tx.ListWaits(badID); return empty(len(w), err) }},
			{"a KV list", func(tx storage.Tx) error { e, err := tx.List("test.kv."+bad.text, ""); return empty(len(e), err) }},
			{"a KV delete", func(tx storage.Tx) error { return tx.Delete("test.kv."+bad.text, "key") }},
			{"artifact holders", func(tx storage.Tx) error { h, err := tx.ArtifactHolders(bad.text); return empty(len(h), err) }},
			{"referenced artifacts", func(tx storage.Tx) error {
				r, err := tx.ReferencedArtifacts([]string{bad.text})
				return empty(len(r), err)
			}},
		}
		if err := transact(s, c, func(tx storage.Tx) error {
			for _, k := range calls {
				if err := k.call(tx); !errors.Is(err, storage.ErrInvalid) {
					return fmt.Errorf("identifier text: %s with %s: got %v, want %v", k.what, bad.name, err, storage.ErrInvalid)
				}
			}
			for _, r := range reads {
				if err := r.read(tx); err != nil {
					return fmt.Errorf("identifier text: %s by %s: %w", r.what, bad.name, err)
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
			// A View finds nothing by it either.
			if _, err := tx.Work(badID); !errors.Is(err, storage.ErrNotFound) {
				return fmt.Errorf("identifier text: a view's read by a Work ID with %s: got %v, want %v", bad.name, err, storage.ErrNotFound)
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
	// them where its encoding can carry them. A payload is JSON, which can
	// escape a NUL and half of a surrogate pair.
	const name, title = "scope\x00name", "title\x00here"
	key, value := "key\x00\xff", []byte("value\x00\xff")
	data := []byte(`{"text":"a\u0000b","half":"\ud800"}`)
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
		fires := event("free-fires", c.Now())
		fires.Data = e.Data
		if err := tx.PutTimer(domain.Timer{ID: "free", FireAt: c.Now().Add(time.Hour), Event: fires}, 0); err != nil {
			return fmt.Errorf("free text: a timer's payload with a NUL: %w", err)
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
		if tm, err := tx.Timer("free"); err != nil || !bytes.Equal(tm.Event.Data.Data, data) {
			return fmt.Errorf("free text: a timer's payload %s, %v; want %s", tm.Event.Data.Data, err, data)
		}
		if v, err := tx.Get("test.kv", key); err != nil || !bytes.Equal(v, value) {
			return fmt.Errorf("free text: KV value %q, %v; want %q", v, err, value)
		}
		return nil
	})
}
