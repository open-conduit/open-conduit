package conformance

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// secretWord is what erasedRecords puts in every field that holds words.
const secretWord = "hunter2"

// erasedRecords: erasing a record of Work that has ended takes its words and
// leaves its place. Every read that listed it still does, with the same
// identity, keys, times and state, and marked with who erased it. A redelivery
// is still a duplicate and brings nothing back. Work that hasn't ended, an
// Event not yet routed, and an erasure by nobody are refused and change
// nothing.
func erasedRecords(s storage.Store) error {
	c := NewClock()
	if err := seed(s, c); err != nil {
		return err
	}
	words := func(schema string) domain.Payload {
		return domain.Payload{Schema: schema, Data: []byte(`{"reason":"timeout","said":"` + secretWord + `"}`)}
	}
	said := func(id domain.ID, actor string) domain.Event {
		e := event(id, c.Now())
		e.WorkID, e.Data, e.Actor = "work", words("test.said.v1"), actor
		return e
	}
	if err := transact(s, c, func(tx storage.Tx) error {
		w, err := tx.Work("work")
		if err != nil {
			return err
		}
		w.Context, w.Display = words("test.context.v1"), &domain.WorkDisplay{Title: secretWord, Requester: secretWord}
		w.RequestedBy = "test:mallory"
		if err = tx.PutWork(w, w.Revision); !errors.Is(err, storage.ErrInvalid) {
			return fmt.Errorf("who asked for stored Work was changed: %v", err)
		}
		w.RequestedBy = "test:alice"
		if err = tx.PutWork(w, w.Revision); err != nil {
			return err
		}
		for _, e := range []domain.Event{said("live", "test:mallory"), said("retired", "operator:bob"), said("unrouted", "")} {
			if _, _, err = tx.AcceptEvent(e); err != nil {
				return err
			}
		}
		usage := said("usage", "")
		usage.Type = domain.TypeExecutionUsage
		if _, _, err = tx.AcceptEvent(usage); err != nil {
			return err
		}
		if err = tx.MarkRouted("trigger", "work", "matched"); err != nil {
			return err
		}
		for _, id := range []domain.ID{"live", "retired"} {
			if err = tx.MarkRouted(id, "work", "matched"); err != nil {
				return err
			}
		}
		return tx.RetireEvent("retired")
	}); err != nil {
		return err
	}
	ref, err := claim(s, c)
	if err != nil {
		return err
	}
	if err = s.Transact(context.Background(), storage.Guard{Now: c.Now(), Lease: &ref}, func(tx storage.Tx) error {
		if err := park(tx); err != nil {
			return err
		}
		said, err := tx.Wait("wait")
		if err != nil {
			return err
		}
		said.ID, said.Description = "said", secretWord
		said.Revision = 0
		return tx.PutWait(said, 0)
	}); err != nil {
		return err
	}
	by := domain.Erasure{By: "operator:alice", At: c.Now().Add(time.Hour)}
	erase := func(tx storage.Tx, by domain.Erasure) error {
		return errors.Join(tx.EraseWork("work", by), tx.EraseExecution("execution", by), tx.EraseWait("said", by))
	}
	if err = transact(s, c, func(tx storage.Tx) error {
		for what, err := range map[string]error{"Work": tx.EraseWork("work", by), "an attempt": tx.EraseExecution("execution", by), "a Wait": tx.EraseWait("said", by)} {
			if err = wantError(err, storage.ErrInvalid); err != nil {
				return fmt.Errorf("erasing %s of open Work: %w", what, err)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	// The attempt fails and the Work with it.
	if err = transact(s, c, func(tx storage.Tx) error {
		x, err := tx.Execution("execution")
		if err != nil {
			return err
		}
		x.State, x.Outcome = domain.ExecutionFailed, &domain.Outcome{Kind: domain.OutcomeFailed, Summary: secretWord, Data: words("test.failed.v1")}
		if err = tx.PutExecution(x, x.Revision); err != nil {
			return err
		}
		w, err := tx.Work("work")
		if err != nil {
			return err
		}
		w.State = domain.WorkFailed
		return tx.PutWork(w, w.Revision)
	}); err != nil {
		return err
	}
	type snapshot struct {
		work   domain.Work
		x      domain.Execution
		wait   domain.Wait
		events []domain.AcceptedEvent
		gone   []domain.AcceptedEvent
		latest uint64
	}
	read := func() (out snapshot, err error) {
		err = transact(s, c, func(tx storage.Tx) (err error) {
			works, err := tx.QueryWorks(storage.WorkQuery{States: []domain.WorkState{domain.WorkFailed}})
			if err != nil {
				return err
			}
			attempts, err := tx.ListExecutions("work")
			if err != nil {
				return err
			}
			if len(works) != 1 || len(attempts) != 1 {
				return fmt.Errorf("listed %d Work and %d attempts, want one of each", len(works), len(attempts))
			}
			out.work, out.x = works[0], attempts[0]
			if out.wait, err = tx.Wait("said"); err != nil {
				return err
			}
			if out.events, err = tx.WorkEvents("work", 0, 0); err != nil {
				return err
			}
			if out.gone, err = tx.Tombstones(0, 0); err != nil {
				return err
			}
			out.latest, err = tx.LatestSequence()
			return err
		})
		return out, err
	}
	before, err := read()
	if err != nil {
		return err
	}
	c.Advance(2 * time.Hour)
	if err = transact(s, c, func(tx storage.Tx) error {
		if err := wantError(tx.EraseWork("work", domain.Erasure{}), storage.ErrInvalid); err != nil {
			return fmt.Errorf("erasing for nobody: %w", err)
		}
		if err := wantError(tx.EraseEvent("unrouted", by), storage.ErrInvalid); err != nil {
			return fmt.Errorf("erasing an unrouted event: %w", err)
		}
		for what, err := range map[string]error{"event": tx.EraseEvent("missing", by), "Work": tx.EraseWork("missing", by), "attempt": tx.EraseExecution("missing", by), "Wait": tx.EraseWait("missing", by)} {
			if err = wantError(err, storage.ErrNotFound); err != nil {
				return fmt.Errorf("erasing an unknown %s: %w", what, err)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if after, err := read(); err != nil || !reflect.DeepEqual(after, before) {
		return fmt.Errorf("a refused erasure changed something: %v", err)
	}
	events := []domain.ID{"live", "retired", "usage"}
	if err = transact(s, c, func(tx storage.Tx) error {
		return errors.Join(tx.MarkRouted("unrouted", "work", "matched"), tx.MarkRouted("usage", "work", "matched"))
	}); err != nil {
		return err
	}
	if before, err = read(); err != nil {
		return err
	}
	events = append(events, "unrouted")
	// Twice, the second time by someone else: the first mark stays.
	for _, by := range []domain.Erasure{by, {By: "operator:carol", At: by.At.Add(time.Hour)}} {
		if err = transact(s, c, func(tx storage.Tx) error {
			for _, id := range events {
				if err := tx.EraseEvent(id, by); err != nil {
					return fmt.Errorf("erasing event %s: %w", id, err)
				}
			}
			return erase(tx, by)
		}); err != nil {
			return err
		}
	}
	after, err := read()
	if err != nil {
		return err
	}
	want := before
	want.work, want.x, want.wait = storage.ErasedWork(before.work, by), storage.ErasedExecution(before.x, by), storage.ErasedWait(before.wait, by)
	want.events, want.gone = nil, nil
	for _, a := range before.events {
		if a.Event.ID != "trigger" {
			a = storage.ErasedEvent(a, by)
		}
		want.events = append(want.events, a)
	}
	for _, a := range before.gone {
		want.gone = append(want.gone, storage.ErasedEvent(a, by))
	}
	if !reflect.DeepEqual(after, want) {
		return fmt.Errorf("after erasing: got %+v, want %+v", after, want)
	}
	if before.work.RequestedBy != "test:alice" || after.work.RequestedBy != "" {
		return fmt.Errorf("the erased Work was asked for by %q, and still says %q", before.work.RequestedBy, after.work.RequestedBy)
	}
	if !after.work.UpdatedAt.Equal(before.work.UpdatedAt) || !after.x.UpdatedAt.Equal(before.x.UpdatedAt) || domain.FailureReason(after.x.Outcome) != "timeout" || after.latest != before.latest {
		return fmt.Errorf("erasing moved a time or lost how the attempt ended: %+v %+v", after.work, after.x)
	}
	for _, a := range after.events {
		if a.Event.Type == domain.TypeExecutionUsage {
			if string(a.Event.Data.Data) != string(words("").Data) {
				return fmt.Errorf("erasing changed a usage count: %s", a.Event.Data.Data)
			}
			continue
		}
		if a.Event.ID == "live" && (a.Event.Actor != "" || a.Erased == nil) {
			return fmt.Errorf("the erased event still names %q", a.Event.Actor)
		}
		a.Erased = nil
		if strings.Contains(string(a.Event.Data.Data), secretWord) {
			return fmt.Errorf("the erased event %s still says %s", a.Event.ID, a.Event.Data.Data)
		}
	}
	if len(after.gone) != 1 || after.gone[0].Event.Actor != "operator:bob" || after.gone[0].Erased == nil {
		return fmt.Errorf("the erased tombstone: got %+v", after.gone)
	}
	return transact(s, c, func(tx storage.Tx) error {
		for _, id := range []domain.ID{"live", "retired"} {
			again := said(id, "test:mallory")
			got, added, err := tx.AcceptEvent(again)
			if err != nil {
				return err
			}
			if added || len(got.Event.Data.Data) > 0 && string(got.Event.Data.Data) != "{}" || got.Event.Actor == "test:mallory" {
				return fmt.Errorf("redelivering an erased event brought it back: added %v, %+v", added, got)
			}
		}
		return nil
	})
}
